import {createApp} from 'vue';
import {GET} from '../modules/fetch.ts';
import {registerGlobalInitFunc} from '../modules/observer.ts';
import {parseDom} from '../utils.ts';
import {chartJsColor} from '../utils/color.ts';
import {initUsageAdjustment} from './usage-adjustment.ts';
import {initUsagePlan} from './usage-plan.ts';
import {initUsagePolicies} from './usage-policies.ts';

async function mountUsageChart(el: HTMLElement) {
  const [{default: ChartCanvas}, {Chart, BarElement, CategoryScale, Tooltip}] = await Promise.all([
    import('../components/ChartCanvas.vue'),
    import('chart.js'),
  ]);
  Chart.register(BarElement, CategoryScale, Tooltip);
  const days = JSON.parse(el.getAttribute('data-days')!) as {day: string, value: number}[];
  const label = el.getAttribute('data-label')!;
  createApp(ChartCanvas, {
    type: 'bar',
    data: {
      labels: days.map((p) => p.day),
      datasets: [{data: days.map((p) => p.value), label, backgroundColor: chartJsColor('commits')}],
    },
    options: {
      responsive: true,
      maintainAspectRatio: false,
      plugins: {legend: {display: false}},
      scales: {
        x: {grid: {display: false}, ticks: {maxRotation: 0, maxTicksLimit: el.clientWidth < 500 ? 3 : 6}},
        y: {beginAtZero: true, ticks: {maxTicksLimit: 5}},
      },
    },
  }).mount(el);
  el.querySelector('canvas')!.setAttribute('aria-label', label);
}

function initUsageRanking(el: HTMLElement) {
  let pending: AbortController | undefined;
  const load = async (url: URL, push: boolean) => {
    pending?.abort();
    pending = new AbortController();
    const {signal} = pending;
    const partial = new URL(el.getAttribute('data-url')!, window.location.href);
    partial.searchParams.set('page', url.searchParams.get('page') || '1');
    partial.searchParams.set('breakdown', '1');
    partial.searchParams.set('ranking_only', '1');
    el.classList.add('is-loading');
    try {
      const response = await GET(partial.href, {signal});
      const ranking = parseDom(await response.text(), 'text/html').querySelector('[data-usage-ranking]');
      if (signal.aborted) return;
      if (!response.ok || !ranking) {
        window.location.assign(url.href);
        return;
      }
      el.replaceChildren(...ranking.childNodes);
      if (push) window.history.pushState(null, '', url.href);
    } catch {
      if (!signal.aborted) window.location.assign(url.href);
    } finally {
      if (!signal.aborted) el.classList.remove('is-loading');
    }
  };
  el.addEventListener('click', async (e) => {
    if (e.button !== 0 || e.ctrlKey || e.altKey || e.metaKey || e.shiftKey) return;
    const link = (e.target as Element).closest<HTMLAnchorElement>('.pagination a[href]');
    if (!link) return;
    e.preventDefault();
    await load(new URL(link.href), true);
  });
  window.addEventListener('popstate', () => load(new URL(window.location.href), false));
}

export function initUsage() {
  registerGlobalInitFunc('initUsageChart', mountUsageChart);
  registerGlobalInitFunc('initUsageRanking', initUsageRanking);
  initUsagePlan();
  initUsagePolicies();
  initUsageAdjustment();
}
