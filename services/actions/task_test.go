// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"testing"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/actions/jobparser"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTryPickTaskThrottled(t *testing.T) {
	sem := taskPickLimiter()

	// Saturate every assignment slot so the next attempt must be throttled.
	for range cap(sem) {
		sem <- struct{}{}
	}
	defer func() {
		for range cap(sem) {
			<-sem
		}
	}()

	// No DB access happens on the throttled path, so this is safe without fixtures.
	task, ok, throttled, err := TryPickTask(t.Context(), &actions_model.ActionRunner{})
	require.NoError(t, err)
	assert.Nil(t, task)
	assert.False(t, ok)
	assert.True(t, throttled)
}

// TestReleaseTaskForRunnerCleanup verifies the cleanup used by PickTask releases a claimed task through a
// fresh context. PickTask reaches this path when the request context is already canceled, and on
// PostgreSQL/MySQL a DB transaction on a canceled context fails immediately; reusing it would strand the
// claimed job in running state, so the cleanup must not use the request context.
func TestReleaseTaskForRunnerCleanup(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())

	run := &actions_model.ActionRun{
		Title: "cleanup-run", RepoID: 1, OwnerID: 2, WorkflowID: "test.yaml",
		TriggerUserID: 2, Ref: "refs/heads/main",
		CommitSHA: "c2d72f548424103f01ee1dc02889c1e2bff816b0", Event: "push", TriggerEvent: "push",
		Status: actions_model.StatusWaiting,
	}
	require.NoError(t, db.Insert(t.Context(), run))
	job := &actions_model.ActionRunJob{
		RunID: run.ID, RepoID: run.RepoID, OwnerID: run.OwnerID, CommitSHA: run.CommitSHA,
		Name: "cleanup-job", Attempt: 1, JobID: "cleanup-job", Status: actions_model.StatusWaiting,
		RunsOn:          []string{"ubuntu-latest"},
		WorkflowPayload: []byte("on: push\njobs:\n  cleanup-job:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo hi\n"),
	}
	require.NoError(t, db.Insert(t.Context(), job))
	runner := &actions_model.ActionRunner{Name: "cleanup-runner", AgentLabels: []string{"ubuntu-latest"}}
	runner.GenerateAndFillToken()
	require.NoError(t, db.Insert(t.Context(), runner))

	task, _, err := actions_model.CreateTaskForRunner(t.Context(), runner)
	require.NoError(t, err)
	require.NotNil(t, task)
	require.Equal(t, actions_model.StatusRunning, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: job.ID}).Status)

	// the cleanup helper uses its own context, so the claimed job is returned to the waiting queue
	releaseTaskForRunnerCleanup(task)
	released := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: job.ID})
	assert.Equal(t, actions_model.StatusWaiting, released.Status)
	assert.Zero(t, released.TaskID)
	unittest.AssertNotExistsBean(t, &actions_model.ActionTask{ID: task.ID})

	// A released job remains queued when a new quota blocks dispatch. The
	// runner must poll again even if its task version does not change.
	require.NoError(t, quota.SetPolicy(t.Context(), 1, quota.Policy{OwnerID: run.OwnerID, Resource: "runner_seconds", Limit: 0, Mode: "hard"}, "pause dispatch"))
	payload, ok, throttled, err := TryPickTask(t.Context(), runner)
	require.NoError(t, err)
	assert.Nil(t, payload)
	assert.False(t, ok)
	assert.True(t, throttled)
	usage, err := quota.GetUsage(t.Context(), quota.Account{OwnerID: run.OwnerID}, "runner_seconds", "")
	require.NoError(t, err)
	assert.Zero(t, usage.Reserved)
	assert.Zero(t, usage.Used)
}

func TestRunnerWorkflowPayload(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	for _, tc := range []struct {
		repoID, sourceRepoID int64
		sha, want            string
	}{
		{1, 1, "abc", "$/.gitea/actions/build"},
		{1, 1, "def", "self:user2/repo1/.gitea/actions/build@abc"},
		{2, 1, "abc", "self:user2/repo1/.gitea/actions/build@abc"},
		{2, 0, "abc", "$/.gitea/actions/build"},
	} {
		payload, err := runnerWorkflowPayload(t.Context(), &actions_model.ActionRunJob{
			JobID:                   "build",
			RepoID:                  tc.repoID,
			Run:                     &actions_model.ActionRun{RepoID: tc.repoID, CommitSHA: tc.sha},
			WorkflowSourceRepoID:    tc.sourceRepoID,
			WorkflowSourceCommitSHA: "abc",
			WorkflowPayload:         []byte("name: ci\njobs:\n  build:\n    if: false\n    steps:\n      - uses: $/${{ inputs.action }}\n      - uses: $/.gitea/actions/build\n"),
		})
		require.NoError(t, err)

		swf, parsedJob, err := jobparser.ParseRawSingleWorkflow(payload)
		require.NoError(t, err)
		assert.Equal(t, "ci", swf.Name)
		assert.Equal(t, "always()", parsedJob.If.Value)
		assert.Equal(t, "$/${{ inputs.action }}", parsedJob.Steps[0].Uses)
		assert.Equal(t, tc.want, parsedJob.Steps[1].Uses)
	}
}

func TestEphemeralRunnerBatchQuota(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	check := func(want int64) {
		t.Helper()
		u, err := quota.GetUsage(ctx, quota.Account{OwnerID: 2}, "runners", "")
		require.NoError(t, err)
		assert.Equal(t, want, u.Used)
	}
	for _, status := range []actions_model.Status{actions_model.StatusRunning, actions_model.StatusSuccess} {
		runner := &actions_model.ActionRunner{OwnerID: 2, Name: status.String(), UUID: "cleanup-" + status.String(), Ephemeral: true}
		runner.GenerateAndFillToken()
		require.NoError(t, actions_model.CreateRunner(ctx, runner))
		task := &actions_model.ActionTask{RepoID: 1, OwnerID: 2, RunnerID: runner.ID, Status: status}
		task.GenerateAndFillToken()
		require.NoError(t, db.Insert(ctx, task))
	}
	check(2)
	require.NoError(t, CleanupEphemeralRunners(ctx))
	check(1)
	require.NoError(t, CleanupEphemeralRunnersByPickedTaskOfRepo(ctx, 1))
	check(0)
}
