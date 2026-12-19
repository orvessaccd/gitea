<script setup lang="ts">
import {computed, onBeforeUnmount, reactive, ref, shallowRef, watch} from 'vue';
import {confirmModal} from '../features/comp/ConfirmModal.ts';
import {POST} from '../modules/fetch.ts';
import SvgIcon from './SvgIcon.vue';

type Draft = {
  egress_cost: string;
  mode: 'site' | 'fixed' | 'markup' | 'aligned';
  spot: string;
  long: string;
  base: string;
  fixed: string;
  markup: string;
  aligned: string;
};
type Estimate = {
  poolHourly: string;
  groupHourly: string;
  siteHourly: string;
  poolCount: number;
  egressPrice: string;
  limitGB: string;
  overLimit: boolean;
  egressCostKnown: boolean;
  computeCost: string;
  computeCharge: string;
  computeDifference: string;
  egressCost: string;
  egressCharge: string;
  egressDifference: string;
  cost: string;
  charge: string;
  difference: string;
};
type Quote = {hourly: string, scope: string};
type SaveResult = {revision: string, draft: Draft};

const props = defineProps<{
  url: string,
  pool: string,
  group: string,
  revision: string,
  canQuote: boolean,
  allowLong: boolean,
  initial: Draft,
  locale: Record<string, string>,
}>();
const {locale} = props;
const revision = ref(props.revision);
const original = shallowRef(props.initial);
const draft = reactive({...props.initial});
const scenario = ref<'spot' | 'long'>('spot');
const task = ref('600');
const instance = ref('720');
const egress = ref('0.2');
const result = shallowRef<Estimate>();
const quote = shallowRef<Quote>();
const calculating = ref(false);
const quoting = ref(false);
const saving = ref(false);
const saved = ref(false);
const conflict = ref(false);
const estimateError = ref('');
const quoteError = ref('');
const actionError = ref('');
const changed = computed(() => {
  const fields: (keyof Draft)[] = ['mode', 'spot', 'long', 'egress_cost'];
  if (draft.mode === 'fixed') fields.push('base');
  if (draft.mode !== 'site') fields.push(draft.mode);
  return fields.some((field) => draft[field] !== original.value[field]);
});
const requestData = computed(() => ({
  ...draft, revision: revision.value,
  extended: scenario.value === 'long' ? '1' : '0', task: task.value, instance: instance.value, egress: egress.value,
}));
const lifecycle = new AbortController();
onBeforeUnmount(() => lifecycle.abort());

class PricingError extends Error {}

async function submit<T>(data: Record<string, string>, signal = lifecycle.signal): Promise<T> {
  const response = await POST(props.url, {data: new URLSearchParams(data), signal});
  const json: T & {errorMessage?: string} = await response.json();
  if (signal.aborted) throw signal.reason;
  if (response.status === 409) conflict.value = true;
  if (!response.ok || json.errorMessage) throw new PricingError(json.errorMessage || locale.failed);
  return json;
}

function message(error: unknown) {
  return error instanceof PricingError ? error.message : locale.failed;
}

watch(requestData, (data, previous, onCleanup) => {
  const controller = new AbortController();
  const {signal} = controller;
  calculating.value = true;
  estimateError.value = '';
  const timer = setTimeout(async () => {
    try {
      result.value = await submit<Estimate>({...data, action: 'estimate'}, signal);
    } catch (err) {
      if (!signal.aborted) {
        estimateError.value = message(err);
        result.value = undefined;
      }
    } finally {
      if (!signal.aborted) calculating.value = false;
    }
  }, previous ? 200 : 0);
  onCleanup(() => {
    clearTimeout(timer);
    controller.abort();
  });
}, {immediate: true});

watch(draft, () => {
  saved.value = false;
  actionError.value = '';
}, {flush: 'sync'});

watch(scenario, () => {
  quote.value = undefined;
  quoteError.value = '';
});

async function fetchQuote() {
  const selected = scenario.value;
  quoteError.value = '';
  quote.value = undefined;
  quoting.value = true;
  try {
    const response = await submit<Quote>({
      action: 'quote', revision: revision.value, extended: selected === 'long' ? '1' : '0',
    });
    if (selected === scenario.value) quote.value = response;
  } catch (err) {
    if (selected === scenario.value) quoteError.value = message(err);
  } finally {
    quoting.value = false;
  }
}

function useQuote() {
  if (!quote.value) return;
  draft[scenario.value] = quote.value.hourly;
  quote.value = undefined;
}

function reset() {
  Object.assign(draft, original.value);
  task.value = '600';
  instance.value = '720';
  egress.value = '0.2';
  scenario.value = 'spot';
  quote.value = undefined;
  quoteError.value = '';
  actionError.value = '';
  saved.value = false;
}

async function save() {
  if (!props.pool || !result.value || saving.value || calculating.value || !changed.value || conflict.value) return;
  const mode = draft.mode;
  const parts = [`${locale.spot} ${draft.spot} ${locale.compute_unit}`];
  if (draft.long || original.value.long) parts.push(`${locale.long} ${draft.long || locale.clear} ${locale.compute_unit}`);
  if (mode === 'fixed' && draft.base) parts.push(`${locale.base} ${draft.base}`);
  const suffix = {fixed: '×', markup: '%', aligned: ` ${locale.compute_unit}`};
  parts.push(
    mode === 'site' ? locale.site : `${locale[mode]} ${draft[mode] || '0'}${suffix[mode]}`,
    `${locale.egress_cost} ${draft.egress_cost || locale.unknown}`,
    `${props.group} · ${locale[scenario.value]} · ${locale.group_highest} ${result.value.groupHourly} ${locale.compute_unit}`,
    locale.future,
  );
  const data = {...draft, revision: revision.value, action: 'save', confirmed: '1'};
  if (!await confirmModal({header: `${locale.confirm} · ${props.pool}`, content: parts.join(' · ')})) return;
  saving.value = true;
  actionError.value = '';
  try {
    const response = await submit<SaveResult>(data);
    revision.value = response.revision;
    original.value = response.draft;
    Object.assign(draft, response.draft);
    saved.value = true;
  } catch (err) {
    actionError.value = message(err);
  } finally {
    saving.value = false;
  }
}
</script>

<template>
  <form class="ui form ignore-dirty" :inert="saving" @submit.prevent>
    <div class="ui attached segment">
      <div class="flex-left-right tw-flex-wrap tw-gap-2">
        <div class="flex-text-block tw-flex-wrap tw-gap-4" role="radiogroup" :aria-label="locale.scenario">
          <label class="flex-text-inline">
            <input v-model="scenario" type="radio" name="scenario" value="spot">
            {{ locale.spot }}
          </label>
          <label class="flex-text-inline">
            <input v-model="scenario" type="radio" name="scenario" value="long">
            {{ locale.long }}
          </label>
        </div>
        <button v-if="pool" type="button" class="ui small button" :class="{loading: quoting}" :disabled="!canQuote || quoting || conflict" @click="fetchQuote">
          <SvgIcon name="octicon-sync" :size="14"/> {{ locale.quote }}
        </button>
      </div>
      <p v-if="pool && scenario === 'long' && !allowLong" class="help">{{ locale.long_preview }}</p>
      <p v-if="pool && !canQuote" class="help">{{ locale.quote_disabled }}</p>
      <p v-if="quoteError" role="alert" class="tw-text-red">{{ quoteError }}</p>
      <div v-if="quote" class="ui small message">
        <div class="flex-text-block tw-flex-wrap">
          <span>{{ locale.quoted }} · {{ locale[scenario] }} · {{ quote.scope === 'compute' ? locale.scope_compute : locale.scope_instance }}</span>
          <strong>{{ quote.hourly }} {{ locale.compute_unit }}</strong>
          <button type="button" class="ui tiny button" @click="useQuote">{{ locale.adopt }}</button>
        </div>
        <p>{{ locale.reference }}</p>
      </div>

      <div class="cloud-pricing-rule tw-mt-4">
        <div class="field">
          <label for="cloud-mode">{{ locale.method }}</label>
          <select id="cloud-mode" v-model="draft.mode">
            <option v-for="mode in ['site', 'fixed', 'markup', 'aligned']" :key="mode" :value="mode">{{ locale[mode] }}</option>
          </select>
        </div>
        <div v-if="draft.mode === 'markup'" class="field">
          <label for="cloud-markup">{{ locale.markup_rate }} (%)</label>
          <input id="cloud-markup" v-model="draft.markup" type="text" inputmode="decimal" maxlength="22" placeholder="0">
        </div>
        <template v-else-if="draft.mode === 'fixed'">
          <div class="field">
            <label for="cloud-base">{{ locale.base }} <span class="muted">{{ locale.optional }}</span></label>
            <input id="cloud-base" v-model="draft.base" type="text" inputmode="decimal" maxlength="24">
          </div>
          <div class="field">
            <label for="cloud-fixed">{{ locale.fixed_rate }} (×)</label>
            <input id="cloud-fixed" v-model="draft.fixed" type="text" inputmode="decimal" maxlength="10" required>
          </div>
        </template>
        <div v-else-if="draft.mode === 'aligned'" class="field">
          <label for="cloud-target">{{ locale.target_hourly }}</label>
          <input id="cloud-target" v-model="draft.aligned" type="text" inputmode="decimal" maxlength="24" required>
        </div>
        <span class="muted">
          {{ locale[`${draft.mode}_help`] }}
          <template v-if="result && (draft.mode === 'site' || draft.mode === 'fixed') && result.siteHourly !== '0'">
            {{ locale.site_price }} {{ result.siteHourly }} {{ locale.compute_unit }}
          </template>
        </span>
      </div>
    </div>

    <table class="ui attached compact celled unstackable table cloud-pricing-inputs" :aria-label="locale.table" :aria-busy="calculating">
      <thead>
        <tr>
          <th scope="col">{{ locale.item }}</th>
          <th scope="col">{{ locale.compute }} <span class="muted">({{ locale.compute_unit }})</span></th>
          <th scope="col">{{ locale.egress }} <span class="muted">({{ locale.egress_unit }})</span></th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <th scope="row">{{ locale.purchase }}</th>
          <td>
            <input id="cloud-hourly" v-model="draft[scenario]" type="text" inputmode="decimal" maxlength="24" autocomplete="off" :aria-label="`${locale[scenario]} · ${locale.hourly}`" required>
          </td>
          <td>
            <input id="cloud-egress-cost" v-model="draft.egress_cost" type="text" inputmode="decimal" maxlength="24" :aria-label="locale.egress_cost" :placeholder="locale.unknown">
            <small class="muted">{{ locale.egress_hint }}</small>
          </td>
        </tr>
        <tr>
          <th scope="row">{{ draft.mode === 'markup' ? locale.after_markup : locale.pool_price }}</th>
          <td>{{ result ? result.poolHourly : '—' }}</td>
          <td rowspan="2">
            <strong>{{ result ? result.egressPrice : '—' }}</strong>
            <small class="muted">{{ locale.site_price }}</small>
          </td>
        </tr>
        <tr>
          <th scope="row">{{ locale.group_price }}</th>
          <td>
            <strong class="tw-text-primary">{{ result ? result.groupHourly : '—' }}</strong>
            <small class="muted">
              {{ locale.group_highest }}
              <template v-if="pool && result"> · {{ locale.group_pools }} {{ result.poolCount }}</template>
            </small>
          </td>
        </tr>
        <tr>
          <th scope="row">{{ locale.used }} ({{ locale.seconds }})</th>
          <td><input id="cloud-instance" v-model="instance" type="text" inputmode="numeric" maxlength="19" :aria-label="locale.used" required></td>
          <td rowspan="2">
            <label class="cloud-pricing-label" for="cloud-egress">{{ locale.traffic }}</label>
            <input id="cloud-egress" v-model="egress" type="text" inputmode="decimal" maxlength="20" placeholder="0">
            <small v-if="result" :class="result.overLimit ? 'tw-text-red' : 'muted'">{{ locale.limit }} {{ result.limitGB }} GB</small>
          </td>
        </tr>
        <tr>
          <th scope="row">{{ locale.charged }} ({{ locale.seconds }})</th>
          <td><input id="cloud-task" v-model="task" type="text" inputmode="numeric" maxlength="19" :aria-label="locale.charged" required></td>
        </tr>
      </tbody>
    </table>
    <div class="ui bottom attached segment">
      <div class="muted">{{ locale.duration_hint }} {{ locale.group_help }}</div>
    </div>

    <h4 class="ui top attached header flex-left-right tw-gap-2 tw-flex-wrap">
      <span>{{ locale.result }}</span>
      <span v-if="calculating" class="muted tw-font-normal" role="status">{{ locale.calculating }}</span>
    </h4>
    <div v-if="estimateError" class="ui attached segment tw-text-red" role="alert">{{ estimateError }}</div>
    <div v-if="result?.overLimit" class="ui attached segment tw-text-orange" role="alert">{{ locale.over_limit }}</div>
    <table class="ui compact attached celled unstackable table cloud-pricing-totals" aria-live="polite" :aria-busy="calculating" :aria-label="locale.result">
      <thead>
        <tr>
          <th scope="col">{{ locale.item }}</th>
          <th scope="col">{{ locale.cost }}</th>
          <th scope="col">{{ locale.charge }}</th>
          <th scope="col">{{ locale.difference }}</th>
        </tr>
      </thead>
      <tbody>
        <tr>
          <th scope="row">{{ locale.compute }}</th>
          <td>{{ result ? result.computeCost : '—' }}</td>
          <td>{{ result ? result.computeCharge : '—' }}</td>
          <td :class="{'tw-text-red': result?.computeDifference.startsWith('-')}">{{ result ? result.computeDifference : '—' }}</td>
        </tr>
        <tr>
          <th scope="row">{{ locale.egress }}</th>
          <td>{{ result ? (result.egressCostKnown ? result.egressCost : locale.unknown) : '—' }}</td>
          <td>{{ result ? result.egressCharge : '—' }}</td>
          <td :class="{'tw-text-red': result?.egressCostKnown && result.egressDifference.startsWith('-')}">{{ result?.egressCostKnown ? result.egressDifference : '—' }}</td>
        </tr>
      </tbody>
      <tfoot>
        <tr>
          <th scope="row">{{ locale.total }}</th>
          <td>{{ result ? result.cost : '—' }}<template v-if="result && !result.egressCostKnown">*</template></td>
          <td class="tw-text-primary">{{ result ? result.charge : '—' }}</td>
          <td :class="{'tw-text-red': result?.difference.startsWith('-')}">{{ result ? result.difference : '—' }}<template v-if="result && !result.egressCostKnown">*</template></td>
        </tr>
      </tfoot>
    </table>
    <div class="ui bottom attached segment">
      <div v-if="result && !result.egressCostKnown" class="tw-text-orange tw-mb-2">* {{ locale.partial }}</div>
      <div class="muted">{{ locale.rounding }}</div>
    </div>
    <div v-if="actionError" role="alert" class="ui negative message">{{ actionError }}</div>
    <div v-if="saved" role="status" class="ui positive message">{{ locale.saved }}</div>
    <div class="flex-left-right tw-flex-wrap tw-gap-3 tw-mt-4">
      <span class="muted">{{ pool ? locale.future : locale.no_pool }}</span>
      <div class="flex-text-block tw-flex-wrap">
        <a v-if="conflict" :href="url" class="ui button">{{ locale.reload }}</a>
        <button v-else type="button" class="ui button" :disabled="quoting" @click="reset">{{ locale.reset }}</button>
        <button v-if="pool" type="button" class="ui primary button" :class="{loading: saving}" :disabled="!changed || saving || quoting || calculating || !result || conflict" @click="save">
          {{ locale.save }}
        </button>
      </div>
    </div>
  </form>
</template>
