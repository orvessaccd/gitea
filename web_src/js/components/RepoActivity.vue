<script setup lang="ts">
import {computed, nextTick, shallowRef} from 'vue';
import {trN, trSlots, trString} from '../modules/i18n.ts';
import {useActivityRequest, type ActivityCode, type ActivityRange, type ActivitySummary} from './RepoActivityData.ts';
import RepoActivityList from './RepoActivityList.vue';
import RepoActivityStatus from './RepoActivityStatus.vue';
import RepoActivityTopAuthors from './RepoActivityTopAuthors.vue';
import SvgIcon from './SvgIcon.vue';

const props = defineProps<{
  baseURL: string,
  canReadSummary: boolean,
  canReadCode: boolean,
  defaultBranch: string,
  locale: Record<string, string>,
}>();
const emit = defineEmits<{range: [range: ActivityRange]}>();
const {locale} = props;

const summary = shallowRef<ActivitySummary>();
const code = shallowRef<ActivityCode>();
const summaryRequest = useActivityRequest<ActivitySummary>(() => `${props.baseURL}/summary`, (data) => {
  summary.value = data;
  emit('range', data);
  // The browser cannot scroll to a deep link until the matching heading exists.
  if (window.location.hash) {
    nextTick(() => document.querySelector('.repo-activity h4:target')?.scrollIntoView());
  }
}, props.canReadSummary);
const codeRequest = useActivityRequest<ActivityCode>(() => `${props.baseURL}/code`, (data) => {
  code.value = data;
  if (!summary.value) emit('range', data);
}, props.canReadCode);

function plural(key: string, count: number) {
  return trN(count, locale[`${key}_1`], locale[`${key}_n`]);
}

const sections = {
  releases: {id: 'published-releases', icon: 'octicon-tag', color: 'green', label: 'published_release_label'},
  merged: {id: 'merged-pull-requests', icon: 'octicon-git-pull-request', color: 'purple', label: 'merged_prs_label'},
  opened: {id: 'proposed-pull-requests', icon: 'octicon-git-branch', color: 'green', label: 'opened_prs_label'},
  closed: {id: 'closed-issues', icon: 'octicon-issue-closed', color: 'red', label: 'closed_issue_label'},
  new: {id: 'new-issues', icon: 'octicon-issue-opened', color: 'green', label: 'new_issue_label'},
  unresolved: {id: 'unresolved-conversations', icon: 'octicon-comment-discussion', color: 'green', label: 'unresolved_conv_label'},
} as const;

const groups = computed(() => {
  const data = summary.value;
  if (!data) return [];
  const result = [];
  if (data.merged && data.opened) {
    result.push({
      total: data.merged.count + data.opened.count,
      key: 'active_prs_count',
      first: {section: sections.merged, count: data.merged.count, label: plural('merged_prs_count', data.merged.count), color: 'tw-text-purple'},
      second: {section: sections.opened, count: data.opened.count, label: plural('opened_prs_count', data.opened.count), color: 'tw-text-green'},
      bar: 'tw-bg-purple',
    });
  }
  if (data.closed && data.new) {
    result.push({
      total: data.active_issues!,
      key: 'active_issues_count',
      first: {section: sections.closed, count: data.closed.count, label: plural('closed_issues_count', data.closed.count), color: 'tw-text-red'},
      second: {section: sections.new, count: data.new.count, label: plural('new_issues_count', data.new.count), color: 'tw-text-green'},
      bar: 'tw-bg-red',
    });
  }
  return result;
});

const details = computed(() => {
  const data = summary.value;
  if (!data) return [];
  const result = [];
  for (const [key, noun, verb] of [
    ['releases', 'releases', 'releases_published_by'],
    ['merged', 'prs', 'prs_merged_by'],
    ['opened', 'prs', 'prs_opened_by'],
    ['closed', 'issues', 'issues_closed_from'],
    ['new', 'issues', 'issues_created_by'],
  ] as const) {
    const entry = data[key];
    if (!entry?.count) continue;
    const title = trString(locale[`title.${verb}`], plural(`title.${noun}`, entry.count), plural('title.user', entry.authors));
    result.push({key, section: sections[key], title});
  }
  if (data.unresolved) {
    result.push({key: 'unresolved', section: sections.unresolved, title: plural('title.unresolved_conv', data.unresolved)});
  }
  return result;
});

const updated = computed(() => {
  if (!summary.value) return code.value?.updated_at;
  return Math.min(summary.value.updated_at, code.value?.updated_at ?? Infinity);
});
</script>

<template>
  <div class="repo-activity">
    <h4 class="ui top attached header flex-left-right">
      {{ locale.overview }}
      <small v-if="updated" class="tw-font-normal tw-text-text-light">
        <tr-slots :text="locale.updated">
          <template #1><relative-time :datetime="updated" prefix="" data-tooltip-content data-tooltip-interactive="true"/></template>
        </tr-slots>
      </small>
    </h4>
    <div v-if="canReadSummary && !summary" class="ui attached segment" :aria-busy="summaryRequest.loading">
      <RepoActivityStatus :request="summaryRequest" :label="locale.overview" :locale="locale"/>
    </div>
    <template v-if="groups.length">
      <div class="ui attached segment grid" :class="{'two column': groups.length === 2}">
        <div v-for="group in groups" :key="group.key" class="column">
          <div class="stats-table">
            <span v-if="!group.total || (!group.first.count && !group.second.count)" class="table-cell tiny tw-bg-grey"/>
            <template v-else>
              <a
                v-if="group.first.count" class="table-cell tiny" :class="group.bar"
                :style="{width: `${Math.floor(group.first.count / group.total * 100)}%`}"
                :href="`#${group.first.section.id}`" :aria-label="group.first.label"
              />
              <a v-if="group.second.count" class="table-cell tiny tw-bg-green" :href="`#${group.second.section.id}`" :aria-label="group.second.label"/>
            </template>
          </div>
          <tr-slots :text="plural(group.key, group.total).replace(/<strong>\d+<\/strong>/, '%s')">
            <template #1><strong>{{ group.total }}</strong></template>
          </tr-slots>
        </div>
      </div>
      <div class="ui attached segment horizontal segments activity-counters">
        <template v-for="group in groups" :key="group.key">
          <a
            v-for="item in [group.first, group.second]" :key="item.section.id" class="ui attached segment text center"
            :href="item.count ? `#${item.section.id}` : undefined"
          >
            <SvgIcon :name="item.section.icon" :class="item.color"/> <strong>{{ item.count }}</strong><br>
            {{ item.label }}
          </a>
        </template>
      </div>
    </template>
    <div v-if="summary && !details.length && !groups.length && !canReadCode" class="ui attached segment">{{ locale.empty }}</div>
    <template v-if="canReadCode">
      <div v-if="!code" class="ui attached segment" :aria-busy="codeRequest.loading">
        <RepoActivityStatus :request="codeRequest" :label="locale.code" :locale="locale"/>
      </div>
      <div v-else-if="!code.commit_count_all" class="ui attached segment tw-text-center">
        <h4 class="ui header">{{ locale.no_git_activity }}</h4>
      </div>
      <div v-else class="ui attached segment horizontal segments activity-code">
        <div class="ui attached segment text">
          {{ locale.git_stats_exclude_merges }}
          <strong>{{ plural('git_stats_author', code.author_count) }}</strong>
          {{ plural('git_stats_pushed', code.author_count) }}
          <strong>{{ plural('git_stats_commit', code.commit_count) }}</strong>
          {{ trString(locale.git_stats_push_to_branch, defaultBranch) }}
          <strong>{{ plural('git_stats_commit', code.commit_count_all) }}</strong>
          {{ locale.git_stats_push_to_all_branches }}
          {{ trString(locale.git_stats_on_default_branch, defaultBranch) }}
          <strong>{{ plural('git_stats_file', code.changed_files) }}</strong>
          {{ plural('git_stats_files_changed', code.changed_files) }}
          {{ locale.git_stats_additions }}
          <strong class="tw-text-green">{{ plural('git_stats_addition', code.additions) }}</strong>
          {{ locale.git_stats_and_deletions }}
          <strong class="tw-text-red">{{ plural('git_stats_deletion', code.deletions) }}</strong>.
        </div>
        <div v-if="code.authors.length" class="ui attached segment">
          <RepoActivityTopAuthors id="repo-activity-top-authors-chart" :authors="code.authors"/>
        </div>
      </div>
    </template>
    <RepoActivityList
      v-for="{key, section, title} in details" :id="section.id" :key="key" :url="`${baseURL}/${key}`"
      :title="title" :label="locale[section.label]" :icon="section.icon" :color="section.color" :locale="locale"
      :tooltip="key === 'unresolved' ? locale.unresolved_conv_desc : undefined"
    />
  </div>
</template>

<style scoped>
.activity-code .text,
.activity-counters .segment {
  overflow-wrap: anywhere;
}
@media (max-width: 767.98px) {
  .activity-code.ui.horizontal.segments {
    flex-direction: column;
  }
  .activity-counters.ui.horizontal.segments {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}
</style>
