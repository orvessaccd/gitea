import {createApp} from 'vue';
import {registerGlobalInitFunc} from '../modules/observer.ts';
import UsagePolicyEditor from '../components/UsagePolicyEditor.vue';

function initUsagePolicy(container: HTMLElement) {
  const form = container.closest('form')!;
  const rule = JSON.parse(form.querySelector<HTMLInputElement>('.usage-rule-info')!.value);
  const app = createApp(UsagePolicyEditor, {
    rule,
    locale: JSON.parse(container.getAttribute('data-locale')!),
    scope: container.getAttribute('data-scope')!,
    maxRetention: Number(container.getAttribute('data-max-retention')),
    hooks: JSON.parse(container.getAttribute('data-hooks')!) ?? [],
  });
  app.mount(container);
  form.closest('dialog')!.addEventListener('close', () => app.unmount(), {once: true});
}

export function initUsagePolicies() {
  registerGlobalInitFunc('initUsagePolicy', initUsagePolicy);
  registerGlobalInitFunc('initUsageScope', (form: HTMLFormElement) => {
    const select = form.querySelector('select')!;
    const initial = select.value;
    select.addEventListener('change', () => {
      if (select.value !== initial) form.requestSubmit();
    });
  });
}
