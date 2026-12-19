<script setup lang="ts">
import {computed, onMounted, ref} from 'vue';
import SvgIcon from './SvgIcon.vue';

type EditorRule = {
  Resource: string;
  Mode: string;
  Limit: string;
  ItemLimit: string;
  ItemLabel: string;
  Retention: string;
  Unit: string;
  UnitHelp?: string;
  Share: string;
  Thresholds: string;
  Hook: string;
  Current: string;
  Inherited: string;
  Pool: string;
  Monthly: boolean;
  Custom: boolean;
  Adjusted: boolean;
  SupportsRetention: boolean;
};

const props = defineProps<{
  rule: EditorRule,
  scope: string,
  hooks: {ID: string, Label: string}[],
  maxRetention: number,
  locale: Record<string, string>,
}>();
const {rule, locale} = props;
const choices = ['cap', 'without_limit', 'turn_off'];
if (rule.Custom) choices.push('remove');
const limitedModes = ['hard', 'soft', 'notify'];
const type = ref(limitedModes.includes(rule.Mode) ? 'cap' : rule.Mode === 'disabled' ? 'turn_off' : 'without_limit');
const behavior = ref(limitedModes.includes(rule.Mode) ? rule.Mode : 'hard');
const track = ref(rule.Mode === 'track');
const limit = ref(rule.Limit);
const share = ref(rule.Share);
const item = ref(rule.ItemLimit);
const retention = ref(rule.Retention);
const thresholds = ref(rule.Thresholds);
const hook = ref(rule.Hook);
const limitField = ref<HTMLInputElement>();
const staleHook = computed(() => hook.value && props.hooks.every((opt) => opt.ID !== hook.value));
const hasAdvanced = computed(() => rule.ItemLabel || rule.SupportsRetention || type.value === 'cap');
const advancedOpen = Boolean(rule.ItemLimit || rule.Retention || rule.Hook || (rule.Thresholds && rule.Thresholds !== '80,90,100'));
const mode = computed(() => {
  switch (type.value) {
    case 'remove': return 'inherit';
    case 'turn_off': return 'disabled';
    case 'without_limit': return track.value ? 'track' : 'unlimited';
    default: return behavior.value;
  }
});
const action = computed(() => {
  if (mode.value === 'inherit') return locale.save_remove;
  if (mode.value === 'disabled') return locale.save_disable;
  return locale.save;
});
const preview = computed(() => {
  if (mode.value === 'inherit') return rule.Inherited;
  if (type.value !== 'cap') return locale[`mode.${mode.value}`];
  const value = limit.value.trim();
  if (!value) return locale.missing_limit;
  const unit = /\s/.test(value) ? '' : ` ${rule.Unit}`;
  return `${value}${unit} · ${locale[`mode.${mode.value}`]}`;
});
const zeroCap = computed(() => mode.value === 'hard' && /^0+(?:\.0+)?(?:\s|$)/.test(limit.value.trim()));

onMounted(() => limitField.value?.focus());
</script>

<template>
  <input type="hidden" name="mode" :value="mode">
  <div class="content">
    <dl class="usage-rule-impact">
      <dt>{{ locale.active }}</dt>
      <dd>{{ rule.Current }}</dd>
      <template v-if="rule.Pool">
        <dt>{{ locale.pool }}</dt>
        <dd>{{ rule.Pool }}</dd>
      </template>
    </dl>

    <fieldset class="field usage-rule-choices">
      <legend>{{ locale.base }}</legend>
      <div class="usage-rule-options">
        <label v-for="choice in choices" :key="choice" :class="{selected: type === choice}">
          <input v-model="type" type="radio" name="limit_type" :value="choice">
          <span>{{ locale[choice] }}</span>
        </label>
      </div>
    </fieldset>

    <div v-if="type === 'cap'" class="usage-limit-inputs">
      <div class="required field">
        <label for="usage-rule-limit">{{ rule.Monthly ? locale.month_limit : locale.limit }} ({{ rule.Unit }})</label>
        <input id="usage-rule-limit" ref="limitField" v-model="limit" type="text" name="limit" maxlength="64" inputmode="decimal" autocomplete="off" required>
        <p v-if="rule.UnitHelp" class="help">{{ rule.UnitHelp }}</p>
      </div>
      <div class="field">
        <label for="usage-rule-behavior">{{ locale.on_limit }}</label>
        <select id="usage-rule-behavior" v-model="behavior">
          <option v-for="key in limitedModes" :key="key" :value="key">{{ locale[key] }}</option>
        </select>
      </div>
    </div>
    <div v-else-if="type === 'without_limit'" class="field">
      <label class="flex-text-inline">
        <input v-model="track" type="checkbox">
        {{ locale.track }}
      </label>
      <p class="help">{{ track ? locale.track_help : locale.no_limit_help }}</p>
    </div>
    <div v-else-if="type === 'turn_off'" class="ui warning message">{{ locale.disabled_help }}</div>
    <div v-else class="ui warning message">{{ locale.remove_note }}</div>
    <p v-if="zeroCap" class="tw-text-orange">{{ locale.zero }}</p>
    <p v-if="rule.Adjusted && mode !== 'inherit'" class="help">{{ locale.adjustment_note }}</p>

    <template v-if="mode !== 'inherit'">
      <div v-if="scope === 'child' && mode !== 'disabled'" class="field">
        <label for="usage-rule-share">{{ locale.share }} ({{ rule.Unit }})</label>
        <input id="usage-rule-share" v-model="share" name="share" type="text" inputmode="decimal" maxlength="64" placeholder="0">
        <p class="help">{{ locale.share_help }}</p>
      </div>
      <details v-if="hasAdvanced && mode !== 'disabled'" class="field usage-rule-advanced" :open="advancedOpen">
        <summary>
          {{ locale.more }}
          <span class="muted">{{ [rule.ItemLabel, rule.SupportsRetention && locale.retention_short, type === 'cap' && locale.more_alert].filter(Boolean).join(' · ') }}</span>
        </summary>
        <div v-if="rule.ItemLabel" class="field">
          <label for="usage-rule-item">{{ rule.ItemLabel }} ({{ rule.Unit }})</label>
          <input id="usage-rule-item" v-model="item" type="text" inputmode="decimal" name="item_limit" maxlength="40">
          <p class="help">{{ rule.Resource === 'runner_seconds' ? locale.job_help : locale.item_help }}</p>
        </div>
        <div v-if="rule.SupportsRetention" class="field">
          <label for="usage-rule-retention">{{ locale.retention }}</label>
          <input id="usage-rule-retention" v-model="retention" type="number" name="retention_days" min="0" :max="maxRetention">
          <p class="help">{{ locale.retention_help }}</p>
        </div>
        <template v-if="type === 'cap'">
          <div class="field">
            <label for="usage-rule-thresholds">{{ locale.thresholds }}</label>
            <input id="usage-rule-thresholds" v-model="thresholds" type="text" name="thresholds" maxlength="320" placeholder="80,90,100">
            <p class="help">{{ locale.thresholds_help }}</p>
          </div>
          <div v-if="hooks.length || staleHook" class="field">
            <label for="usage-rule-hook">{{ locale.hook }}</label>
            <select id="usage-rule-hook" v-model="hook" name="webhook_id">
              <option value="">{{ locale.no_hook }}</option>
              <option v-if="staleHook" :value="hook" disabled>{{ locale.invalid_hook }}</option>
              <option v-for="opt in hooks" :key="opt.ID" :value="opt.ID">{{ opt.Label }}</option>
            </select>
          </div>
        </template>
      </details>
    </template>

    <div class="required field">
      <label for="usage-rule-reason">{{ locale.reason }}</label>
      <input id="usage-rule-reason" type="text" name="reason" required maxlength="1024" :placeholder="locale.reason_hint">
    </div>
    <div class="usage-rule-preview" aria-live="polite">
      <SvgIcon name="octicon-chevron-right" :size="16"/>
      <div class="tw-min-w-0">
        <div class="tw-break-anywhere">{{ mode === 'inherit' ? locale.restore_value : locale.change }} · <strong>{{ preview }}</strong></div>
        <div v-if="scope === 'site' || scope === 'plan'" class="text small muted tw-mt-1">{{ scope === 'site' ? locale.site_impact : locale.plan_impact }}</div>
      </div>
    </div>
  </div>
  <div class="actions">
    <button type="button" class="ui cancel button">{{ locale.cancel }}</button>
    <button type="submit" class="ui ok button" :class="mode === 'disabled' || mode === 'inherit' ? 'red' : 'primary'" :disabled="type === 'cap' && Boolean(staleHook)">{{ action }}</button>
  </div>
</template>
