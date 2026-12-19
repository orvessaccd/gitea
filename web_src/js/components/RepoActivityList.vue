<script setup lang="ts">
import {shallowRef} from 'vue';
import type {SvgName} from '../svg.ts';
import {useActivityRequest, type ActivityPage} from './RepoActivityData.ts';
import RepoActivityStatus from './RepoActivityStatus.vue';
import SvgIcon from './SvgIcon.vue';

const props = defineProps<{
  url: string,
  id: string,
  title: string,
  icon: SvgName,
  label: string,
  color: string,
  locale: Record<string, string>,
  tooltip?: string,
}>();

const items = shallowRef<ActivityPage['items']>([]);
const hasMore = shallowRef(false);
let nextPage = 1;
const request = useActivityRequest<ActivityPage>(
  () => `${props.url}?page=${nextPage}&limit=20`,
  (data) => {
    items.value = items.value.concat(data.items);
    nextPage = data.page + 1;
    hasMore.value = data.page * data.limit < data.total;
  },
);
</script>

<template>
  <h4 :id="id" class="divider divider-text" :data-tooltip-content="tooltip">
    <SvgIcon :name="icon" class="tw-mr-2 tw-shrink-0"/>
    {{ title }}
  </h4>
  <div class="list" :aria-busy="request.loading">
    <p v-for="item in items" :key="item.url || item.tag" class="desc">
      <span class="ui label" :class="color">{{ label }}</span>
      {{ item.tag || `#${item.index}` }}
      <a v-if="item.title" class="title" :href="item.url">{{ item.title }}</a>
      <relative-time prefix="" :datetime="item.time" data-tooltip-content data-tooltip-interactive="true"/>
    </p>
    <RepoActivityStatus :request="request" :label="label" :locale="locale"/>
    <template v-if="!request.loading && !request.failed">
      <p v-if="!items.length" class="tw-text-text-light">{{ locale.empty }}</p>
      <button v-if="hasMore" type="button" class="ui basic small button" @click="request.load()">{{ locale.more }}</button>
    </template>
  </div>
</template>

<style scoped>
.divider.divider-text {
  height: auto;
  margin: 1em 0;
}
.desc {
  overflow-wrap: anywhere;
}
</style>
