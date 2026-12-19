<script setup lang="ts">
import {trString} from '../modules/i18n.ts';
import type {useActivityRequest} from './RepoActivityData.ts';
import SvgIcon from './SvgIcon.vue';

defineProps<{
  request: ReturnType<typeof useActivityRequest>,
  locale: Record<string, string>,
  label: string,
}>();
</script>

<template>
  <div v-if="request.loading" role="status" class="flex-text-inline tw-py-2 tw-text-text-light">
    <SvgIcon name="gitea-running" class="rotate-clockwise"/>
    {{ trString(locale.loading, label) }}
  </div>
  <div v-else-if="request.failed" role="alert" class="ui warning message">
    <div class="flex-text-inline tw-flex-wrap">
      <SvgIcon name="octicon-x-circle-fill"/>
      {{ trString(locale.failed, label) }}
      <button type="button" class="ui small basic compact button" @click="request.load()">{{ locale.retry }}</button>
    </div>
  </div>
</template>
