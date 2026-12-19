import {createApp, h, onBeforeUnmount, shallowRef} from 'vue';
import {toggleElem} from '../utils/dom.ts';
import {trString} from '../modules/i18n.ts';
import type {ActivityRange} from '../components/RepoActivityData.ts';

export async function initRepoActivity() {
  const root = document.querySelector<HTMLElement>('#repo-activity-pulse');
  if (!root) return;

  const content = root.querySelector('.js-activity-content')!;
  const locale = JSON.parse(root.getAttribute('data-locale')!);
  const repoLink = root.getAttribute('data-repo-link')!;
  const period = shallowRef(root.getAttribute('data-period')!);
  const options = Array.from(root.querySelectorAll<HTMLAnchorElement>('a[data-period]'));
  const selectedLabel = root.querySelector('.dropdown strong')!;
  const range = root.querySelector('.js-activity-range')!;
  const placeholder = root.querySelector('.js-activity-range-placeholder')!;
  const [from, until] = range.querySelectorAll('relative-time');

  function updateRange(data: ActivityRange) {
    from.setAttribute('datetime', String(data.from));
    until.setAttribute('datetime', String(data.until));
    toggleElem(range, true);
    toggleElem(placeholder, false);
  }

  function selectPeriod(next: string) {
    if (next === period.value) return;
    period.value = next;
    root!.setAttribute('data-period', next);
    toggleElem(range, false);
    toggleElem(placeholder, true);
    for (const option of options) {
      const active = option.getAttribute('data-period') === next;
      option.classList.toggle('active', active);
      if (active) selectedLabel.textContent = option.textContent;
    }
  }

  function onPeriodClick(e: MouseEvent) {
    if (e.button !== 0 || e.ctrlKey || e.altKey || e.metaKey || e.shiftKey) return;
    e.preventDefault();
    const option = e.currentTarget as HTMLAnchorElement;
    if (window.location.pathname !== option.pathname) window.history.pushState(null, '', option.href);
    selectPeriod(option.getAttribute('data-period')!);
  }

  function onPopState() {
    const option = options.find((item) => item.pathname === window.location.pathname);
    selectPeriod(option?.getAttribute('data-period') ?? 'weekly');
  }

  try {
    const {default: RepoActivity} = await import('../components/RepoActivity.vue');
    const props = {
      locale,
      defaultBranch: root.getAttribute('data-default-branch')!,
      canReadCode: root.getAttribute('data-code') === 'true',
      canReadSummary: root.getAttribute('data-summary') === 'true',
      onRange: updateRange,
    };
    const app = createApp({
      setup() {
        for (const option of options) option.addEventListener('click', onPeriodClick);
        window.addEventListener('popstate', onPopState);
        onBeforeUnmount(() => {
          for (const option of options) option.removeEventListener('click', onPeriodClick);
          window.removeEventListener('popstate', onPopState);
        });
        // A new period gets fresh panels. Unmounting cancels the old requests and pending retries.
        return () => h(RepoActivity, {...props, key: period.value, baseURL: `${repoLink}/activity/${period.value}/data`});
      },
    });
    app.mount(content);
    return app;
  } catch (err) {
    console.error('RepoActivity failed to load', err);
    content.textContent = trString(locale.failed, locale.overview);
    return undefined;
  }
}
