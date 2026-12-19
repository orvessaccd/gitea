import {createApp} from 'vue';
import {registerGlobalInitFunc} from '../modules/observer.ts';

export function initCloudPricing() {
  registerGlobalInitFunc('mountCloudPricing', async (el: HTMLElement) => {
    const {default: CloudPricing} = await import('../components/CloudPricing.vue');
    createApp(CloudPricing, {
      url: el.getAttribute('data-url')!,
      pool: el.getAttribute('data-pool')!,
      group: el.getAttribute('data-group')!,
      revision: el.getAttribute('data-revision')!,
      canQuote: el.getAttribute('data-quote') === 'true',
      allowLong: el.getAttribute('data-long') === 'true',
      initial: JSON.parse(el.getAttribute('data-initial')!),
      locale: JSON.parse(el.getAttribute('data-locale')!),
    }).mount(el);
  });
}
