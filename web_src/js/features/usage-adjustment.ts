import {fomanticQuery} from '../modules/fomantic/base.ts';
import {registerGlobalInitFunc} from '../modules/observer.ts';
import {toggleElem} from '../utils/dom.ts';

function initAmount(form: HTMLFormElement, submit: HTMLButtonElement) {
  const resource = form.querySelector<HTMLSelectElement>('select[name="resource"]')!;
  const amount = form.querySelector<HTMLInputElement>('input[name="amount"]')!;
  const sign = form.querySelector<HTMLElement>('[data-amount-sign]')!;
  const unit = form.querySelector<HTMLElement>('[data-amount-unit]')!;
  const expires = form.querySelector<HTMLInputElement>('input[name="expires"]');
  const policy = form.closest('details')!.querySelector<HTMLAnchorElement>('[data-rule-link]');
  const direct = form.querySelector('input[name="operation"][value="adjust"]');
  if (expires) expires.min = new Date().toISOString().slice(0, 10);

  function update() {
    submit.disabled = !resource.value;
    unit.textContent = resource.selectedOptions[0]?.getAttribute('data-unit') ?? '';
    if (policy && resource.value) {
      const url = new URL(policy.href);
      url.searchParams.set('resource', resource.value);
      policy.href = url.href;
    }
    if (!expires) return;
    const direction = form.querySelector<HTMLInputElement>('input[name="direction"]:checked')!;
    const exempt = direction.value === 'exempt';
    const decrease = direction.value === 'decrease';
    const risky = Boolean(direct) && (exempt || decrease);
    for (const help of form.querySelectorAll('[data-direction]')) {
      toggleElem(help, help.getAttribute('data-direction') === direction.value);
    }
    toggleElem(form.querySelector('[data-amount-field]')!, !exempt);
    amount.required = !exempt;
    amount.disabled = exempt;
    sign.textContent = decrease ? '−' : '+';
    sign.classList.toggle('red', decrease);
    expires.required = exempt;
    expires.closest('.field')!.classList.toggle('required', exempt);
    toggleElem(form.querySelector('[data-optional-expiry]')!, !exempt);
    submit.textContent = direction.getAttribute('data-submit-label')!;
    submit.classList.toggle('red', risky);
    submit.classList.toggle('primary', !risky);
  }

  form.addEventListener('submit', () => {
    // Keep the original decimal string, including any explicit base unit.
    const value = amount.value.trim();
    const suffix = value.includes(' ') ? '' : ` ${unit.textContent}`;
    const delta = amount.disabled ? form.querySelector('label[for="usage-exempt"]')!.textContent : `${sign.textContent}${value}${suffix}`;
    const parts = [resource.selectedOptions[0].text, delta];
    if (expires) {
      parts.push(expires.value ? `${form.getAttribute('data-expires-label')} ${expires.value}` : form.getAttribute('data-until')!);
    } else {
      const at = form.querySelector<HTMLInputElement>('[name="at"]')!.value.replace('T', ' ');
      parts.push(`${at} UTC`, form.querySelector<HTMLInputElement>('[name="key"]')!.value);
      const consumer = form.querySelector<HTMLInputElement>('[name="consumer_id"]')!;
      if (consumer.value) parts.push(`${consumer.labels![0].textContent} ${consumer.value}`);
    }
    submit.setAttribute('data-modal-confirm-content', parts.join(' · '));
  });
  form.addEventListener('change', update);
  update();
  return update;
}

function initRate(form: HTMLFormElement, submit: HTMLButtonElement) {
  const host = form.querySelector<HTMLSelectElement | HTMLInputElement>('[name="host"]')!;
  const rate = form.querySelector<HTMLInputElement>('[name="multiplier"]')!;
  const example = form.querySelector('[data-rate-example]')!;
  const minutes = new Intl.NumberFormat(document.documentElement.lang || undefined, {maximumFractionDigits: 3});
  let edited = false;
  function update() {
    example.textContent = rate.validity.valid ? minutes.format(rate.valueAsNumber * 10) : '—';
  }
  rate.addEventListener('input', () => {
    edited = true;
    update();
  });
  host.addEventListener('change', () => {
    if (edited) return;
    rate.value = host.value === 'self' ? '0' : '1';
    update();
  });
  form.addEventListener('submit', () => {
    const title = host instanceof HTMLSelectElement ? host.selectedOptions[0].text : host.getAttribute('data-title');
    const any = form.getAttribute('data-any');
    const group = form.querySelector<HTMLInputElement>('[name="group_id"]')!.value || any;
    const label = form.querySelector<HTMLInputElement>('[name="label"]')!.value.trim() || any;
    submit.setAttribute('data-modal-confirm-content', [
      title, `${form.getAttribute('data-group-label')} ${group}`,
      `${form.getAttribute('data-runner-label')} ${label}`, `${rate.value}×`,
    ].join(' · '));
  });
  update();
  return () => {
    edited = false;
    update();
  };
}

function initUsageAdjustmentForm(form: HTMLFormElement) {
  const panel = form.closest('details')!;
  const submit = form.querySelector<HTMLButtonElement>('button[type="submit"]')!;
  let update: (() => void) | undefined;
  switch (form.getAttribute('data-flow')!) {
    case 'grant':
    case 'add':
      update = initAmount(form, submit);
      break;
    case 'rate':
      update = initRate(form, submit);
      break;
    case 'month':
      form.addEventListener('submit', () => {
        submit.setAttribute('data-modal-confirm-content', form.querySelector<HTMLInputElement>('[name="month"]')!.value);
      });
      break;
  }

  form.addEventListener('reset', () => {
    panel.open = false;
    panel.querySelector('summary')!.focus();
    // Native reset restores form controls after this event. Sync Fomantic's visible selection too.
    requestAnimationFrame(() => {
      for (const dropdown of form.querySelectorAll('div.ui.dropdown')) {
        fomanticQuery(dropdown).dropdown('restore defaults');
      }
      for (const details of form.querySelectorAll('details')) details.open = false;
      update?.();
    });
  });
}

export function initUsageAdjustment() {
  registerGlobalInitFunc('initUsageAdjustmentForm', initUsageAdjustmentForm);
}
