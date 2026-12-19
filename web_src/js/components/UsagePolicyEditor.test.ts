import {createApp, nextTick} from 'vue';
import UsagePolicyEditor from './UsagePolicyEditor.vue';

test('editing a resource switches the submitted fields and previews the inherited limit', async () => {
  const form = document.createElement('form');
  document.body.append(form);
  const app = createApp(UsagePolicyEditor, {
    scope: 'child',
    hooks: [],
    locale: {restore_value: 'After removal', hard: 'Hard limit', cap: 'Set limit', remove: 'Remove'},
    maxRetention: 90,
    rule: {
      Resource: 'artifact_bytes', Mode: 'hard', Current: '5 GB', Inherited: '2 GB', Pool: '20 GB',
      Limit: '5', ItemLimit: '1', ItemLabel: 'Per file', Retention: '30', Share: '2', Unit: 'GB',
      Thresholds: '80,100', Hook: '', Custom: true, Monthly: false, Adjusted: false, SupportsRetention: true,
    },
  });
  app.mount(form);
  try {
    const select = async (choice: string) => {
      form.querySelector<HTMLInputElement>(`input[type=radio][value="${CSS.escape(choice)}"]`)!.click();
      await nextTick();
      return new FormData(form);
    };
    const current = new FormData(form);
    expect(current.get('mode')).toBe('hard');
    expect(current.get('limit')).toBe('5');
    expect(current.get('item_limit')).toBe('1');
    expect(current.get('retention_days')).toBe('30');
    expect(current.get('share')).toBe('2');

    const unlimited = await select('without_limit');
    expect(unlimited.get('mode')).toBe('unlimited');
    expect(unlimited.has('limit')).toBe(false);
    expect(unlimited.get('item_limit')).toBe('1');
    const inherit = await select('remove');
    expect(inherit.get('mode')).toBe('inherit');
    expect(inherit.has('item_limit')).toBe(false);
    expect(inherit.has('share')).toBe(false);
    expect(form.textContent).toContain('2 GB');
    expect((await select('cap')).get('limit')).toBe('5');
    expect((await select('turn_off')).get('mode')).toBe('disabled');
    expect(form.checkValidity()).toBe(false);
  } finally {
    app.unmount();
    form.remove();
  }
});
