import {GET} from '../modules/fetch.ts';
import {registerGlobalInitFunc} from '../modules/observer.ts';
import {parseDom} from '../utils.ts';
import {hideElem, showElem} from '../utils/dom.ts';

// The native modal clones its template on open. No preview request is needed
// while the administrator is viewing the account's existing rules.
function initUsagePlanForm(form: HTMLFormElement) {
  const select = form.querySelector<HTMLSelectElement>('select[name="plan"]')!;
  const expires = form.querySelector<HTMLInputElement>('input[name="expires"]')!;
  const submit = form.querySelector<HTMLButtonElement>('button[type="submit"]')!;
  const preview = form.querySelector<HTMLElement>('[data-plan-preview]')!;
  const loading = form.querySelector<HTMLElement>('[data-plan-loading]')!;
  const failure = form.querySelector<HTMLElement>('[data-plan-error]')!;
  const current = select.value;
  let pending: AbortController | undefined;
  let reviewed = '';
  let editedDate = false;

  expires.min = new Date().toISOString().slice(0, 10);
  expires.addEventListener('input', () => { editedDate = true });

  async function updatePreview() {
    pending?.abort();
    const plan = select.value;
    if (!editedDate) expires.value = plan === current ? expires.defaultValue : '';
    reviewed = '';
    submit.disabled = true;
    hideElem(preview);
    hideElem(loading);
    hideElem(failure);
    preview.replaceChildren();
    if (!plan) return;

    const url = new URL(form.action);
    url.searchParams.set('tab', 'policies');
    url.searchParams.set('assignment_preview', plan);
    pending = new AbortController();
    const {signal} = pending;
    showElem(loading);
    try {
      const response = await GET(url.href, {signal, cache: 'no-store'});
      const rules = response.ok && parseDom(await response.text(), 'text/html').querySelector('[data-plan-rules]');
      if (signal.aborted) return;
      if (!rules) {
        showElem(failure);
        return;
      }
      preview.replaceChildren(...rules.childNodes);
      showElem(preview);
      reviewed = plan;
      submit.disabled = false;
    } catch {
      if (!signal.aborted) showElem(failure);
    } finally {
      if (!signal.aborted) hideElem(loading);
    }
  }

  select.addEventListener('change', updatePreview);
  form.querySelector('[data-plan-retry]')!.addEventListener('click', updatePreview);
  form.addEventListener('reset', () => pending?.abort());
  form.addEventListener('submit', (event) => {
    if (!reviewed || reviewed !== select.value) {
      event.preventDefault();
      event.stopPropagation();
    }
  });
  return updatePreview();
}

export function initUsagePlan() {
  registerGlobalInitFunc('initUsagePlanForm', initUsagePlanForm);
}
