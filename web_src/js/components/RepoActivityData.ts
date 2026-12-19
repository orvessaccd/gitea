import {onBeforeUnmount, onMounted, shallowReactive} from 'vue';
import {GET} from '../modules/fetch.ts';

export type ActivityRange = {from: number, until: number, updated_at: number};
type ActivityCount = {count: number, authors: number};
export type ActivitySummary = ActivityRange & {
  releases?: ActivityCount,
  merged?: ActivityCount,
  opened?: ActivityCount,
  closed?: ActivityCount,
  new?: ActivityCount,
  active_issues?: number,
  unresolved?: number,
};

export type ActivityAuthor = {
  name: string,
  home_link: string,
  avatar_link: string,
  commits: number,
};

export type ActivityCode = ActivityRange & {
  author_count: number,
  commit_count: number,
  commit_count_all: number,
  changed_files: number,
  additions: number,
  deletions: number,
  authors: ActivityAuthor[],
};

export type ActivityPage = ActivityRange & {
  page: number,
  limit: number,
  total: number,
  items: Array<{index: number, title: string, url: string, time: number, tag: string, is_pull: boolean}>,
};

function waitForRetry(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    signal.throwIfAborted();
    const timer = setTimeout(() => {
      signal.removeEventListener('abort', cancel);
      resolve();
    }, ms);
    function cancel() {
      clearTimeout(timer);
      reject(new DOMException('Activity request cancelled', 'AbortError'));
    }
    signal.addEventListener('abort', cancel, {once: true});
  });
}

export async function fetchActivity<T>(url: string, signal: AbortSignal): Promise<T> {
  const maxAttempts = 12;
  for (let attempt = 0; attempt < maxAttempts; attempt++) {
    const response = await GET(url, {signal, headers: {Accept: 'application/json'}});
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    if (response.status !== 202) return response.json();
    if (attempt + 1 === maxAttempts) break;
    const retryAfter = Number(response.headers.get('Retry-After')) || 0;
    const seconds = Math.max(retryAfter, Math.min(2 ** attempt, 8));
    await waitForRetry(seconds * 1000, signal);
  }
  throw new Error('Activity is still being generated');
}

export function useActivityRequest<T>(url: () => string, onData: (result: T) => void, enabled = true) {
  const controller = new AbortController();
  const request = shallowReactive({loading: false, failed: false, load});
  async function load() {
    if (request.loading || controller.signal.aborted) return;
    request.loading = true;
    request.failed = false;
    const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(90000)]);
    try {
      const result = await fetchActivity<T>(url(), signal);
      signal.throwIfAborted();
      onData(result);
    } catch {
      if (!controller.signal.aborted) request.failed = true;
    } finally {
      request.loading = false;
    }
  }
  if (enabled) onMounted(load);
  onBeforeUnmount(() => controller.abort());
  return request;
}
