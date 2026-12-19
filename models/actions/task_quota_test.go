// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"testing"
	"time"

	runnerv1 "gitea.dev/actionslib/runner/v1"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func quotaRun(t *testing.T, repoID int64) *ActionRun {
	t.Helper()
	ownerID := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repoID}).OwnerID
	run := &ActionRun{
		Title: "metered workflow", RepoID: repoID, OwnerID: ownerID, WorkflowID: "test.yaml", Index: 9912,
		TriggerUserID: 2, Ref: "refs/heads/main", CommitSHA: "c2d72f548424103f01ee1dc02889c1e2bff816b0",
		Event: "push", TriggerEvent: "push", Status: StatusWaiting,
	}
	require.NoError(t, db.Insert(t.Context(), run, &repo_model.RepoUnit{RepoID: repoID, Type: unit.TypeActions}))
	return run
}

func quotaJob(run *ActionRun, name string) *ActionRunJob {
	return &ActionRunJob{
		RunID: run.ID, RepoID: run.RepoID, OwnerID: run.OwnerID, CommitSHA: run.CommitSHA,
		Name: name, JobID: name, Attempt: 1, Status: StatusWaiting, RunsOn: []string{"ubuntu-latest"},
		WorkflowPayload: []byte("on: push\njobs:\n  " + name + ":\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo hello\n"),
	}
}

func quotaRunner(name string) *ActionRunner {
	runner := &ActionRunner{UUID: name, Name: name, AgentLabels: []string{"ubuntu-latest"}}
	runner.GenerateAndFillToken()
	return runner
}

func claimQuotaTask(t *testing.T, runner *ActionRunner) *ActionTask {
	t.Helper()
	task, _, err := CreateTaskForRunner(t.Context(), runner)
	require.NoError(t, err)
	require.NotNil(t, task)
	return task
}

func executionLimit(t *testing.T, owner int64, resource string, limit int64) {
	t.Helper()
	require.NoError(t, quota.SetPolicy(t.Context(), 1, quota.Policy{OwnerID: owner, Resource: resource, Mode: "hard", Limit: limit}, "set test limit"))
}

func executionUsage(t *testing.T, owner int64, resource string) quota.Usage {
	t.Helper()
	u, err := quota.GetUsage(t.Context(), quota.Account{OwnerID: owner}, resource, "")
	require.NoError(t, err)
	return u
}

func TestExecutionQuotaAdmission(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, time.January, 10, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	run := quotaRun(t, 1)
	runner := quotaRunner("site")
	require.NoError(t, CreateRunner(ctx, runner))
	executionLimit(t, 2, queueResource, 2)
	executionLimit(t, 2, taskResource, 1)
	executionLimit(t, 2, "runner_seconds", 12)
	for _, name := range []string{"build", "test"} {
		require.NoError(t, InsertRunJob(ctx, quotaJob(run, name)))
	}
	rejected := quotaJob(run, "deploy")
	require.NoError(t, InsertRunJob(ctx, rejected))
	require.Equal(t, StatusFailure, rejected.Status)
	summary, err := GetActionRunJobSummary(ctx, run.RepoID, run.ID, 0, rejected.ID, 0)
	require.NoError(t, err)
	assert.Contains(t, summary.Content, "queue limit")
	assert.EqualValues(t, 2, executionUsage(t, 2, queueResource).Used)
	first := claimQuotaTask(t, runner)
	assert.EqualValues(t, 12, executionUsage(t, 2, "runner_seconds").Reserved)
	assert.EqualValues(t, 1, executionUsage(t, 2, taskResource).Used)
	assert.EqualValues(t, 1, executionUsage(t, 2, queueResource).Used)
	_, _, err = CreateTaskForRunner(ctx, runner)
	require.ErrorIs(t, err, quota.ErrExceeded)
	assert.EqualValues(t, 1, executionUsage(t, 2, queueResource).Used)
	wait, err := runner.ExecutionQuotaWait(ctx, 2)
	require.NoError(t, err)
	assert.True(t, wait.Concurrent)

	// Failure while assembling the response returns the claim without charging.
	timeutil.MockSet(now.Add(7 * time.Second))
	require.NoError(t, ReleaseTaskForRunner(ctx, first))
	assert.Zero(t, executionUsage(t, 2, "runner_seconds").Reserved)
	assert.Zero(t, executionUsage(t, 2, "runner_seconds").Used)
	assert.Zero(t, executionUsage(t, 2, taskResource).Used)
	assert.EqualValues(t, 2, executionUsage(t, 2, queueResource).Used)

	first = claimQuotaTask(t, runner)
	timeutil.MockSet(now.Add(38 * time.Second))
	_, err = UpdateTaskByState(ctx, runner.ID, &runnerv1.TaskState{Id: first.ID})
	require.NoError(t, err)
	assert.EqualValues(t, 31, executionUsage(t, 2, "runner_seconds").Used)
	assert.Zero(t, executionUsage(t, 2, "runner_seconds").Reserved)
	timeutil.MockSet(now.Add(40 * time.Second))
	for range 2 {
		_, err = UpdateTaskByState(ctx, runner.ID, &runnerv1.TaskState{Id: first.ID, Result: runnerv1.Result_RESULT_FAILURE})
		require.NoError(t, err)
	}
	assert.EqualValues(t, 33, executionUsage(t, 2, "runner_seconds").Used)
	_, _, err = CreateTaskForRunner(ctx, runner)
	require.ErrorIs(t, err, quota.ErrExceeded)
	wait, err = runner.ExecutionQuotaWait(ctx, 2)
	require.NoError(t, err)
	assert.False(t, wait.Concurrent)
	assert.Equal(t, time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC), wait.ResetAt)
	assert.Zero(t, executionUsage(t, 2, taskResource).Used)
	assert.EqualValues(t, 1, executionUsage(t, 2, queueResource).Used)

	timeutil.MockSet(now.AddDate(0, 1, 0))
	second := claimQuotaTask(t, runner)
	assert.NotEqual(t, first.JobID, second.JobID)
	assert.Zero(t, executionUsage(t, 2, "runner_seconds").Used)
	assert.EqualValues(t, 12, executionUsage(t, 2, "runner_seconds").Reserved)
}

func TestExecutionQuotaRateSnapshotAndMonthBoundary(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, time.January, 31, 23, 59, 45, 0, time.UTC)
	defer timeutil.MockSet(now)()
	run := quotaRun(t, 1)
	job := quotaJob(run, "build")
	require.NoError(t, InsertRunJob(ctx, job))
	runner := quotaRunner("site")
	require.NoError(t, CreateRunner(ctx, runner))
	rate := quota.RunnerRate{Label: "ubuntu-latest", MultiplierMilli: 1500}
	require.NoError(t, quota.SetRunnerRate(ctx, 1, rate, "initial rate"))
	task := claimQuotaTask(t, runner)
	assert.EqualValues(t, 45, executionUsage(t, 2, "runner_seconds").Reserved)
	rate.MultiplierMilli = 2000
	require.NoError(t, quota.SetRunnerRate(ctx, 1, rate, "change while running"))
	for _, seconds := range []int{5, 31, 31, 62} {
		timeutil.MockSet(now.Add(time.Duration(seconds) * time.Second))
		_, err := UpdateTaskByState(ctx, runner.ID, &runnerv1.TaskState{Id: task.ID})
		require.NoError(t, err)
		assert.EqualValues(t, 45, executionUsage(t, 2, "runner_seconds").Reserved)
	}
	timeutil.MockSet(now.Add(65 * time.Second))
	_, err := UpdateTaskByState(ctx, runner.ID, &runnerv1.TaskState{Id: task.ID, Result: runnerv1.Result_RESULT_SUCCESS})
	require.NoError(t, err)
	account := quota.Account{OwnerID: 2}
	jan, err := quota.GetUsage(ctx, account, "runner_seconds", "2026-01")
	require.NoError(t, err)
	feb := executionUsage(t, 2, "runner_seconds")
	assert.EqualValues(t, 15, jan.RawUsed)
	assert.EqualValues(t, 50, feb.RawUsed)
	assert.EqualValues(t, 97, jan.Used+feb.Used)
	assert.Zero(t, feb.Reserved)
	events, count, err := quota.ListEvents(ctx, quota.EventFilter{Account: account, Resource: "runner_seconds", TaskID: task.ID})
	require.NoError(t, err)
	require.EqualValues(t, 4, count)
	for _, event := range events {
		assert.EqualValues(t, 1500, event.MultiplierMilli)
		assert.Equal(t, "task", event.ObjectKind)
		assert.Equal(t, task.ID, event.ObjectID)
		assert.EqualValues(t, 1, event.Attempt)
		assert.Equal(t, "site", event.RunnerClass)
		assert.Equal(t, runner.ID, event.RunnerID)
		assert.Equal(t, run.TriggerUserID, event.ActorID)
		assert.Equal(t, run.RepoID, event.RepoID)
		assert.Equal(t, event.At-event.Start, event.RawAmount)
	}
}

func TestExecutionQuotaSelfHosted(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, time.May, 7, 13, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	run := quotaRun(t, 1)
	executionLimit(t, 2, runnerResource, 1)
	executionLimit(t, 2, "runner_seconds", 0)
	runner := quotaRunner("ephemeral")
	runner.RepoID, runner.Ephemeral = run.RepoID, true
	require.NoError(t, CreateRunner(ctx, runner))
	other := quotaRunner("account")
	other.OwnerID = 2
	require.ErrorIs(t, CreateRunner(ctx, other), quota.ErrExceeded)
	unittest.AssertNotExistsBean(t, &ActionRunner{UUID: other.UUID})
	assert.EqualValues(t, 1, executionUsage(t, 2, runnerResource).Used)
	require.NoError(t, InsertRunJob(ctx, quotaJob(run, "build")))
	wait, err := runner.ExecutionQuotaWait(ctx, 2)
	require.NoError(t, err)
	assert.Zero(t, wait)
	task := claimQuotaTask(t, runner)
	assert.Zero(t, executionUsage(t, 2, "runner_seconds").Reserved)
	timeutil.MockSet(now.Add(13 * time.Second))
	_, err = UpdateTaskByState(ctx, runner.ID, &runnerv1.TaskState{Id: task.ID, Result: runnerv1.Result_RESULT_SUCCESS})
	require.NoError(t, err)
	assert.Zero(t, executionUsage(t, 2, runnerResource).Used)
	u := executionUsage(t, 2, "runner_seconds")
	assert.EqualValues(t, 13, u.RawUsed)
	assert.Zero(t, u.Used)
	events, _, err := quota.ListEvents(ctx, quota.EventFilter{Account: quota.Account{OwnerID: 2}, Resource: "runner_seconds", TaskID: task.ID})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, "actions.self_hosted", events[0].Source)
	assert.Equal(t, "self", events[0].RunnerClass)
	assert.EqualValues(t, 1, events[0].Attempt)
	assert.Equal(t, task.ID, events[0].ObjectID)
	assert.Zero(t, events[0].MultiplierMilli)
}

func TestExecutionQuotaCancellation(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(map[bool]string{false: "confirmed", true: "lost"}[lost], func(t *testing.T) {
			require.NoError(t, unittest.PrepareTestDatabase())
			ctx := t.Context()
			now := time.Date(2026, time.May, 7, 13, 0, 0, 0, time.UTC)
			defer timeutil.MockSet(now)()
			run := quotaRun(t, 1)
			runner := quotaRunner("site")
			runner.HasCancellingSupport = true
			require.NoError(t, CreateRunner(ctx, runner))
			require.NoError(t, InsertRunJob(ctx, quotaJob(run, "build")))
			task := claimQuotaTask(t, runner)
			_, err := db.GetEngine(ctx).ID(task.ID).NoAutoTime().Cols("updated").Update(&ActionTask{Updated: task.Started + 10})
			require.NoError(t, err)
			if lost {
				timeutil.MockSet(now.Add(3 * time.Minute))
			} else {
				timeutil.MockSet(now.Add(11 * time.Second))
			}
			require.NoError(t, StopTask(ctx, task.ID, StatusCancelling))
			if lost {
				assert.EqualValues(t, 10, executionUsage(t, 2, "runner_seconds").Used)
			} else {
				assert.EqualValues(t, 1, executionUsage(t, 2, taskResource).Used)
				timeutil.MockSet(now.Add(14 * time.Second))
				final, err := UpdateTaskByState(ctx, runner.ID, &runnerv1.TaskState{Id: task.ID, Result: runnerv1.Result_RESULT_SUCCESS})
				require.NoError(t, err)
				assert.Equal(t, StatusCancelled, final.Status)
				assert.EqualValues(t, 14, executionUsage(t, 2, "runner_seconds").Used)
			}
			assert.Zero(t, executionUsage(t, 2, taskResource).Used)
			assert.Zero(t, executionUsage(t, 2, "runner_seconds").Reserved)
		})
	}
}

func TestExecutionQuotaTransfer(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, time.May, 7, 13, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	run := quotaRun(t, 1)
	runner := quotaRunner("site")
	require.NoError(t, CreateRunner(ctx, runner))
	require.NoError(t, InsertRunJob(ctx, quotaJob(run, "build")))
	require.NoError(t, InsertRunJob(ctx, quotaJob(run, "test")))
	task := claimQuotaTask(t, runner)
	timeutil.MockSet(now.Add(12 * time.Second))
	transfer := func() error {
		return db.WithTx(ctx, func(ctx context.Context) error {
			if _, err := db.GetEngine(ctx).ID(run.RepoID).Cols("owner_id").Update(&repo_model.Repository{OwnerID: 3}); err != nil {
				return err
			}
			return MoveExecutionQuota(ctx, run.RepoID, 3)
		})
	}
	executionLimit(t, 3, taskResource, 0)
	require.ErrorIs(t, transfer(), quota.ErrExceeded)
	assert.EqualValues(t, 1, executionUsage(t, 2, taskResource).Used)
	assert.EqualValues(t, 1, executionUsage(t, 2, queueResource).Used)
	assert.Zero(t, executionUsage(t, 2, "runner_seconds").Used)
	executionLimit(t, 3, taskResource, 1)
	require.NoError(t, transfer())
	assert.EqualValues(t, 3, unittest.AssertExistsAndLoadBean(t, &ActionTask{ID: task.ID}).OwnerID)
	assert.Zero(t, executionUsage(t, 2, taskResource).Used)
	assert.Zero(t, executionUsage(t, 2, queueResource).Used)
	assert.EqualValues(t, 12, executionUsage(t, 2, "runner_seconds").Used)
	assert.EqualValues(t, 1, executionUsage(t, 3, queueResource).Used)
	assert.EqualValues(t, 1, executionUsage(t, 3, taskResource).Used)
	timeutil.MockSet(now.Add(31 * time.Second))
	_, err := UpdateTaskByState(ctx, runner.ID, &runnerv1.TaskState{Id: task.ID, Result: runnerv1.Result_RESULT_SUCCESS})
	require.NoError(t, err)
	assert.EqualValues(t, 19, executionUsage(t, 3, "runner_seconds").Used)
	require.NoError(t, MoveExecutionQuota(ctx, 1, 0))
	assert.Zero(t, executionUsage(t, 3, queueResource).Used)
	assert.Zero(t, executionUsage(t, 3, taskResource).Used)
}

func TestExecutionQuotaReconciliation(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	run := quotaRun(t, 1)
	runner := quotaRunner("legacy")
	runner.OwnerID = 2
	waiting, running := quotaJob(run, "test"), quotaJob(run, "build")
	running.Status = StatusRunning
	require.NoError(t, db.Insert(ctx, runner, waiting, running))
	task := &ActionTask{RepoID: 1, OwnerID: 2, RunnerID: runner.ID, JobID: running.ID, Status: StatusRunning, Started: timeutil.TimeStampNow() - 45}
	task.GenerateAndFillToken()
	require.NoError(t, db.Insert(ctx, task))
	for range 2 {
		require.NoError(t, ReconcileExecutionQuota(ctx))
		for _, resource := range []string{taskResource, queueResource, runnerResource} {
			assert.EqualValues(t, 1, executionUsage(t, 2, resource).Used)
		}
	}
	_, err := db.DeleteByID[ActionTask](ctx, task.ID)
	require.NoError(t, err)
	_, err = db.DeleteByID[ActionRunner](ctx, runner.ID)
	require.NoError(t, err)
	_, err = db.DeleteByID[ActionRunJob](ctx, waiting.ID)
	require.NoError(t, err)
	require.NoError(t, ReconcileExecutionQuota(ctx))
	for _, resource := range []string{taskResource, queueResource, runnerResource} {
		assert.Zero(t, executionUsage(t, 2, resource).Used)
	}
}

func TestExecutionQuotaSharedRunnerCanServeOtherAccounts(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	runner := quotaRunner("site")
	require.NoError(t, CreateRunner(ctx, runner))
	executionLimit(t, 2, "runner_seconds", 0)
	require.NoError(t, InsertRunJob(ctx, quotaJob(quotaRun(t, 1), "held")))
	require.NoError(t, InsertRunJob(ctx, quotaJob(quotaRun(t, 3), "available")))
	task := claimQuotaTask(t, runner)
	assert.EqualValues(t, 3, task.RepoID)
	assert.EqualValues(t, 1, executionUsage(t, 2, queueResource).Used)
	assert.Zero(t, executionUsage(t, 2, taskResource).Used)
	assert.EqualValues(t, 1, executionUsage(t, 3, taskResource).Used)
}

func TestExecutionQuotaRerunAndLogHeartbeat(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, time.April, 9, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	run := quotaRun(t, 1)
	runner := quotaRunner("site")
	require.NoError(t, CreateRunner(ctx, runner))
	require.NoError(t, InsertRunJob(ctx, quotaJob(run, "build")))
	first := claimQuotaTask(t, runner)
	timeutil.MockSet(now.Add(4 * time.Second))
	_, err := UpdateTaskByState(ctx, runner.ID, &runnerv1.TaskState{Id: first.ID, Result: runnerv1.Result_RESULT_FAILURE})
	require.NoError(t, err)

	attempt := &ActionRunAttempt{RunID: run.ID, RepoID: run.RepoID, Attempt: 2, TriggerUserID: 4, Status: StatusWaiting}
	require.NoError(t, db.Insert(ctx, attempt))
	rerun := quotaJob(run, "build")
	rerun.Attempt, rerun.RunAttemptID = 2, attempt.ID
	require.NoError(t, InsertRunJob(ctx, rerun))
	timeutil.MockSet(now.Add(2 * time.Minute))
	retry := claimQuotaTask(t, runner)
	assert.NotEqual(t, first.ID, retry.ID)

	// A log-only heartbeat settles the interval once. The subsequent state
	// report must neither duplicate it nor charge the wait between attempts.
	timeutil.MockSet(now.Add(2*time.Minute + 31*time.Second))
	retry.Updated, retry.LogLength = retry.Started+25, 7
	require.NoError(t, UpdateTask(ctx, retry, "log_length"))
	assert.EqualValues(t, 35, executionUsage(t, 2, "runner_seconds").Used)
	_, err = UpdateTaskByState(ctx, runner.ID, &runnerv1.TaskState{Id: retry.ID, Result: runnerv1.Result_RESULT_SUCCESS})
	require.NoError(t, err)
	assert.EqualValues(t, 35, executionUsage(t, 2, "runner_seconds").Used)
	events, _, err := quota.ListEvents(ctx, quota.EventFilter{Account: quota.Account{OwnerID: 2}, Resource: "runner_seconds", ObjectKind: "task", ObjectID: retry.ID})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, retry.ID, events[0].TaskID)
	assert.Equal(t, "site", events[0].RunnerClass)
	assert.Equal(t, attempt.Attempt, events[0].Attempt)
	assert.Equal(t, attempt.TriggerUserID, events[0].ActorID)
	assert.EqualValues(t, 31, events[0].RawAmount)
}

func TestExecutionQuotaDeferredJobAndReusableCaller(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	run := quotaRun(t, 1)
	caller := quotaJob(run, "reusable")
	caller.IsReusableCaller = true
	require.NoError(t, InsertRunJob(ctx, caller))
	blocked := quotaJob(run, "blocked")
	blocked.Status = StatusBlocked
	require.NoError(t, InsertRunJob(ctx, blocked))
	assert.Zero(t, executionUsage(t, 2, queueResource).Used)
	blocked.Status = StatusWaiting
	for range 2 {
		_, err := UpdateRunJob(ctx, blocked, nil, "status")
		require.NoError(t, err)
	}
	assert.EqualValues(t, 1, executionUsage(t, 2, queueResource).Used)
	blocked.Status = StatusCancelled
	_, err := UpdateRunJob(ctx, blocked, nil, "status")
	require.NoError(t, err)
	assert.Zero(t, executionUsage(t, 2, queueResource).Used)
	assert.Zero(t, executionUsage(t, 2, "runner_seconds").Used)
}

func TestExecutionQuotaEnterprise(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	ent := &enterprise_model.Enterprise{Slug: "shared"}
	require.NoError(t, db.Insert(ctx, ent))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: 3}))
	account := quota.Account{EnterpriseID: ent.ID}
	group, err := CreateRunnerGroup(ctx, 0, "shared-executors")
	require.NoError(t, err)
	require.NoError(t, db.Insert(ctx, &enterprise_model.Action{EnterpriseID: ent.ID, Kind: enterprise_model.ActionRunnerGroup, Name: group.Name, RefID: group.ID}))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{EnterpriseID: ent.ID, Resource: runnerResource, Mode: "hard", Limit: 1}, "one shared runner"))
	first, second := quotaRunner("first"), quotaRunner("second")
	first.GroupID, second.GroupID = group.ID, group.ID
	require.NoError(t, CreateRunner(ctx, first))
	require.ErrorIs(t, CreateRunner(ctx, second), quota.ErrExceeded)
	usage, err := quota.GetUsage(ctx, account, runnerResource, "")
	require.NoError(t, err)
	assert.EqualValues(t, 1, usage.Used)
	require.NoError(t, DeleteRunner(ctx, first.ID))
	usage, err = quota.GetUsage(ctx, account, runnerResource, "")
	require.NoError(t, err)
	assert.Zero(t, usage.Used)

	run := quotaRun(t, 3)
	runner := quotaRunner("site")
	require.NoError(t, CreateRunner(ctx, runner))
	require.NoError(t, InsertRunJob(ctx, quotaJob(run, "before")))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{EnterpriseID: ent.ID, Resource: "runner_seconds", Mode: "hard", Limit: 10}, "partial interval"))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 3, Resource: "runner_seconds", Mode: "soft", Limit: 0}, "warn the organization"))
	task := claimQuotaTask(t, runner)
	assert.EqualValues(t, 10, executionUsage(t, 3, "runner_seconds").Reserved)
	require.NoError(t, ReleaseTaskForRunner(ctx, task))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{EnterpriseID: ent.ID, Resource: taskResource, Mode: "hard", Limit: 0}, "pause all concurrent jobs"))
	_, _, err = CreateTaskForRunner(ctx, runner)
	require.ErrorIs(t, err, quota.ErrExceeded)
	wait, err := runner.ExecutionQuotaWait(ctx, 3)
	require.NoError(t, err)
	assert.True(t, wait.Concurrent)
	_, err = db.GetEngine(ctx).ID(ent.ID).Cols("suspended").Update(&enterprise_model.Enterprise{Suspended: true})
	require.NoError(t, err)
	wait, err = runner.ExecutionQuotaWait(ctx, 3)
	require.NoError(t, err)
	assert.True(t, wait.Paused)
	rejected := quotaJob(run, "after")
	require.NoError(t, InsertRunJob(ctx, rejected))
	require.Equal(t, StatusFailure, rejected.Status)
	summary, err := GetActionRunJobSummary(ctx, run.RepoID, run.ID, 0, rejected.ID, 0)
	require.NoError(t, err)
	assert.Contains(t, summary.Content, "account policy")
}

func TestExecutionQuotaParallelTime(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, time.May, 8, 9, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	run := quotaRun(t, 1)
	var tasks []*ActionTask
	for _, name := range []string{"build", "test", "lint"} {
		runner := quotaRunner(name)
		require.NoError(t, CreateRunner(ctx, runner))
		require.NoError(t, InsertRunJob(ctx, quotaJob(run, name)))
		tasks = append(tasks, claimQuotaTask(t, runner))
	}
	assert.EqualValues(t, 3, executionUsage(t, 2, taskResource).Used)
	timeutil.MockSet(now.Add(10 * time.Minute))
	require.NoError(t, quota.Sweep(ctx, now.Add(10*time.Minute)))
	for _, task := range tasks {
		_, err := UpdateTaskByState(ctx, task.RunnerID, &runnerv1.TaskState{Id: task.ID, Result: runnerv1.Result_RESULT_SUCCESS})
		require.NoError(t, err)
	}
	assert.Zero(t, executionUsage(t, 2, taskResource).Used)
	u := executionUsage(t, 2, "runner_seconds")
	assert.EqualValues(t, 1800, u.RawUsed)
	assert.EqualValues(t, 1800, u.Used)
	assert.Zero(t, u.Reserved)
}
