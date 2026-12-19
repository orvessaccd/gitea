import {GET} from '../modules/fetch.ts';
import {registerGlobalInitFunc} from '../modules/observer.ts';
import {showElem, toggleElem} from '../utils/dom.ts';
import {debounce} from '../utils/func.ts';

export function initEnterpriseActions() {
  registerGlobalInitFunc('initEnterpriseActionPicker', initEnterpriseActionPicker);
}

function initEnterpriseActionPicker(field: HTMLElement) {
  const form = field.closest('form')!;
  const manual = field.querySelector('details')!;
  const source = manual.querySelector<HTMLInputElement | HTMLTextAreaElement>('[name]')!;
  const single = source.name === 'name';
  const picked = field.querySelector<HTMLElement>('.enterprise-picked')!;
  const open = field.querySelector<HTMLButtonElement>('.js-choose')!;
  const panel = field.querySelector<HTMLElement>('.js-choices')!;
  const kind = panel.querySelector('select');
  const search = panel.querySelector<HTMLInputElement>('input[type="search"]')!;
  const results = panel.querySelector<HTMLElement>('.js-results')!;
  const previous = panel.querySelector<HTMLButtonElement>('.js-previous')!;
  const next = panel.querySelector<HTMLButtonElement>('.js-next')!;
  const number = panel.querySelector<HTMLElement>('.js-page')!;
  let page = 1;
  let pending: AbortController | undefined;

  function selection() {
    const names = single ? [source.value.trim()] : source.value.split(/[\s,]+/);
    return names.filter(Boolean);
  }

  function setSelection(names: string[]) {
    source.value = names.join('\n');
    source.dispatchEvent(new Event('input', {bubbles: true}));
  }

  function updateSelection() {
    const names = selection();
    const keys = new Set(names.map((name) => name.toLowerCase()));
    picked.replaceChildren(...names.map((name) => {
      const chip = document.createElement('button');
      chip.type = 'button';
      chip.className = 'ui basic label';
      const prefix = !single && !name.includes('/') ? `${field.getAttribute('data-organization')!} · ` : '';
      chip.textContent = `${prefix}${name} ×`;
      chip.setAttribute('aria-label', `${field.getAttribute('data-deselect')!} ${name}`);
      chip.addEventListener('click', () => {
        setSelection(names.filter((item) => item.toLowerCase() !== name.toLowerCase()));
        open.focus();
      });
      return chip;
    }));
    for (const choice of results.querySelectorAll('input')) {
      choice.checked = keys.has(choice.value.toLowerCase());
      choice.disabled = !single && !choice.checked && names.length >= 100;
    }
    if (!single) {
      field.querySelector('output')!.value = String(names.length);
      toggleElem(field.querySelectorAll('.js-org-scope'), names.some((name) => !name.includes('/')) || (kind?.value === 'org' && open.getAttribute('aria-expanded') === 'true'));
      toggleElem(field.querySelectorAll('.js-too-many'), names.length > 100);
      toggleElem(field.querySelectorAll('.js-empty'), !names.length);
    }
    field.classList.toggle('enterprise-selection-invalid', !names.length || names.length > 100);
    form.querySelector<HTMLButtonElement>('.actions .ok')!.disabled = Boolean(form.querySelector('.enterprise-selection-invalid'));
  }

  function makeChoice(name: string) {
    const label = document.createElement('label');
    const input = document.createElement('input');
    input.type = single ? 'radio' : 'checkbox';
    input.value = name;
    input.addEventListener('change', () => {
      if (single) {
        setSelection([name]);
        closePicker();
        return;
      }
      const names = selection().filter((item) => item.toLowerCase() !== name.toLowerCase());
      if (input.checked) names.push(name);
      setSelection(names);
    });
    label.append(input, name);
    return label;
  }

  async function load(requestedPage: number) {
    pending?.abort();
    const controller = new AbortController();
    pending = controller;
    previous.disabled = true;
    next.disabled = true;
    const url = new URL(field.getAttribute('data-url')!, document.baseURI);
    url.searchParams.set('choose', kind?.value ?? 'workflow');
    url.searchParams.set('q', search.value.trim());
    url.searchParams.set('page', String(requestedPage));
    results.textContent = field.getAttribute('data-loading');
    try {
      const response = await GET(url.href, {signal: controller.signal});
      if (!response.ok) throw new Error(response.statusText);
      const data: {names: string[]; more: boolean} = await response.json();
      if (controller.signal.aborted) return;
      page = requestedPage;
      number.textContent = String(page);
      previous.disabled = page <= 1;
      next.disabled = !data.more;
      toggleElem(previous.parentElement!, page > 1 || data.more);
      results.replaceChildren(...data.names.map(makeChoice));
      if (!data.names.length) results.textContent = field.getAttribute('data-empty');
      updateSelection();
    } catch {
      if (!controller.signal.aborted) results.textContent = field.getAttribute('data-error');
    }
  }

  const delayedSearch = debounce(() => load(1), 200);
  function togglePicker(visible: boolean) {
    delayedSearch.cancel();
    pending?.abort();
    if (visible) form.querySelector<HTMLButtonElement>('.js-choose[aria-expanded="true"]')?.click();
    open.setAttribute('aria-expanded', String(visible));
    toggleElem(panel, visible);
    updateSelection();
    if (visible) {
      manual.open = false;
      search.value = '';
      search.focus();
      load(1);
    }
  }

  function closePicker() {
    togglePicker(false);
    open.focus();
  }

  open.addEventListener('click', () => togglePicker(open.getAttribute('aria-expanded') !== 'true'));
  panel.querySelector('.js-done')!.addEventListener('click', closePicker);
  previous.addEventListener('click', () => load(page - 1));
  next.addEventListener('click', () => load(page + 1));
  kind?.addEventListener('change', () => {
    delayedSearch.cancel();
    search.value = '';
    load(1);
  });
  search.addEventListener('input', () => {
    pending?.abort();
    previous.disabled = true;
    next.disabled = true;
    results.textContent = field.getAttribute('data-loading');
    delayedSearch();
  });
  panel.addEventListener('keydown', (event) => {
    if (event.isComposing) return;
    if (event.key === 'Escape') {
      event.preventDefault();
      closePicker();
    } else if (event.target === search && event.key === 'Enter') {
      event.preventDefault();
      delayedSearch.cancel();
      load(1);
    } else if (event.key === 'Enter' && event.target instanceof HTMLInputElement) {
      event.preventDefault();
      event.target.click();
    }
  });
  manual.addEventListener('toggle', () => {
    if (manual.open) togglePicker(false);
  });
  if (source instanceof HTMLInputElement) {
    source.addEventListener('keydown', (event) => {
      if (event.key !== 'Enter' || event.isComposing) return;
      event.preventDefault();
      manual.open = false;
      open.focus();
    });
  }
  source.addEventListener('input', updateSelection);
  form.addEventListener('reset', () => queueMicrotask(() => {
    manual.open = false;
    togglePicker(false);
  }));
  manual.open = false;
  showElem(field.querySelector<HTMLElement>('.js-picker-controls')!);
  updateSelection();
}
