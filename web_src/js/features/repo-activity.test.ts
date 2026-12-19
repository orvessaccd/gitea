import {nextTick} from 'vue';
import en from '../../../options/locale/locale_en-US.json';
import {fetchActivity} from '../components/RepoActivityData.ts';
import {GET} from '../modules/fetch.ts';
import {initRepoActivity} from './repo-activity.ts';

vi.mock('../modules/fetch.ts', () => ({GET: vi.fn()}));

const range = {from: 100, until: 200, updated_at: 200};
const emptyCode = {...range, commit_count_all: 0, authors: []};
const release = (page: number) => Response.json({
  ...range, page, limit: 1, total: 2, items: [{tag: `v${page}`, title: '<em>Release</em>', url: `/v${page}`, time: 100}],
});

async function mountPulse(code = true) {
  const lang = document.documentElement.lang;
  document.documentElement.lang = 'en-US';
  const root = document.createElement('div');
  root.id = 'repo-activity-pulse';
  root.setAttribute('data-period', 'weekly');
  root.setAttribute('data-repo-link', '/user/repo');
  root.setAttribute('data-summary', 'true');
  root.setAttribute('data-code', String(code));
  root.setAttribute('data-locale', JSON.stringify({
    ...Object.fromEntries(Object.entries(en).filter(([key]) => key.startsWith('repo.activity.')).map(([key, val]) => [key.slice('repo.activity.'.length), val])),
    updated: en['repo.wiki.last_updated'], retry: en.retry, failed: en['graphs.component_loading_failed'],
    code: en['repo.code'], loading: en['graphs.component_loading'], more: en['repo.diff.show_more'],
  }));
  root.innerHTML = `<div class="js-activity-range"><relative-time></relative-time><relative-time></relative-time></div>
    <div class="js-activity-range-placeholder"></div>
    <div class="dropdown"><strong>Week</strong>
      <a href="/user/repo/activity/weekly" data-period="weekly">Week</a>
      <a href="/user/repo/activity/monthly" data-period="monthly">Month</a>
    </div>
    <div class="js-activity-content"></div>`;
  document.body.append(root);
  const app = await initRepoActivity();
  onTestFinished(() => {
    app?.unmount();
    root.remove();
    document.documentElement.lang = lang;
    vi.mocked(GET).mockReset();
  });
  expect(app).toBeTruthy();
  return root;
}

test('Pulse can show another page of releases and retry only the failed code section', async () => {
  let failed = true;
  vi.mocked(GET).mockImplementation((url) => {
    if (url.endsWith('/summary')) return Promise.resolve(Response.json({...range, releases: {count: 2, authors: 1}}));
    if (url.endsWith('/code')) return Promise.resolve(failed ? new Response(null, {status: 500}) : Response.json(emptyCode));
    return Promise.resolve(release(url.includes('page=2') ? 2 : 1));
  });
  const root = await mountPulse();
  await vi.waitFor(() => expect(root.querySelector('.list button')).toBeTruthy());
  expect(root.querySelector('#published-releases')!.textContent).toContain('2 Releases published by 1 user');
  expect(root.querySelector('.desc .title')!.textContent).toBe('<em>Release</em>');
  expect(root.querySelector('.desc em')).toBeNull();
  root.querySelector<HTMLButtonElement>('.list button')!.click();
  await vi.waitFor(() => expect(root.querySelectorAll('.desc')).toHaveLength(2));
  expect(root.querySelector('.list button')).toBeNull();
  failed = false;
  root.querySelector<HTMLButtonElement>('[role="alert"] button')!.click();
  await vi.waitFor(() => expect(root.textContent).toContain(en['repo.activity.no_git_activity']));
  expect(root.querySelectorAll('.desc')).toHaveLength(2);
  expect(vi.mocked(GET).mock.calls.filter(([url]) => url.endsWith('/summary'))).toHaveLength(1);
});

test('Pulse renders issues before the Git scan finishes, then uses the returned authors without another request', async () => {
  const code = Promise.withResolvers<Response>();
  vi.mocked(GET)
    .mockResolvedValueOnce(Response.json({...range, active_issues: 1, closed: {count: 0}, new: {count: 1, authors: 1}}))
    .mockReturnValueOnce(code.promise)
    .mockResolvedValueOnce(Response.json({
      ...range, page: 1, limit: 20, total: 1, items: [{index: 8, title: 'Issue', url: '/issues/8', time: 100}],
    }));
  const root = await mountPulse();
  await vi.waitFor(() => expect(root.querySelector('#new-issues + .list .title')!.textContent).toBe('Issue'));
  expect(root.querySelector('#repo-activity-top-authors-chart')).toBeNull();
  code.resolve(Response.json({
    ...range, author_count: 1, commit_count: 1, commit_count_all: 3, changed_files: 1, additions: 5, deletions: 2,
    authors: [{name: 'Alex', avatar_link: '/avatar', home_link: '/alex', commits: 3}],
  }));
  await vi.waitFor(() => expect(root.querySelector('#repo-activity-top-authors-chart title')?.textContent).toBe('Alex'));
  expect(root.textContent).toContain('3 commits');
  expect(GET).toHaveBeenCalledTimes(3);
});

test('Pulse discards late results on period changes and uses weekly for the base URL', async () => {
  const stale = Promise.withResolvers<Response>();
  const push = vi.spyOn(window.history, 'pushState').mockImplementation(() => {});
  onTestFinished(() => { push.mockRestore() });
  vi.mocked(GET).mockReturnValueOnce(stale.promise)
    .mockResolvedValueOnce(Response.json({...range, active_issues: 5, closed: {count: 0}, new: {count: 0}}))
    .mockResolvedValueOnce(Response.json({...range, active_issues: 2, closed: {count: 0}, new: {count: 0}}));
  const root = await mountPulse(false);
  const signal = vi.mocked(GET).mock.calls[0][1]!.signal!;
  root.querySelector<HTMLAnchorElement>('a[data-period="monthly"]')!.click();
  await nextTick();
  expect(signal.aborted).toBe(true);
  expect(push).toHaveBeenCalledWith(null, '', expect.stringContaining('/activity/monthly'));
  await vi.waitFor(() => expect(root.textContent).toContain('5 Active Issues'));
  stale.resolve(Response.json({...range, releases: {count: 999, authors: 1}}));
  window.dispatchEvent(new PopStateEvent('popstate'));
  await vi.waitFor(() => expect(root.textContent).toContain('2 Active Issues'));
  expect(root.querySelector('.dropdown strong')!.textContent).toBe('Week');
  expect(vi.mocked(GET).mock.calls.map(([url]) => url)).toEqual([
    '/user/repo/activity/weekly/data/summary', '/user/repo/activity/monthly/data/summary', '/user/repo/activity/weekly/data/summary',
  ]);
});

test('Pulse waits for Retry-After and cancels a pending retry', async () => {
  vi.useFakeTimers();
  onTestFinished(() => {
    vi.useRealTimers();
    vi.mocked(GET).mockReset();
  });
  const pending = new Response(null, {status: 202, headers: {'Retry-After': '3'}});
  vi.mocked(GET).mockResolvedValue(pending);
  const controller = new AbortController();
  const request = fetchActivity('/code', controller.signal);
  await vi.advanceTimersByTimeAsync(2999);
  expect(GET).toHaveBeenCalledTimes(1);
  await vi.advanceTimersByTimeAsync(1);
  expect(GET).toHaveBeenCalledTimes(2);
  controller.abort();
  await expect(request).rejects.toMatchObject({name: 'AbortError'});
  expect(vi.getTimerCount()).toBe(0);
});
