// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"errors"
	"testing"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func historyFixture(t *testing.T, now time.Time) (*ActionRun, *ActionRunner) {
	t.Helper()
	created := timeutil.TimeStamp(now.AddDate(0, -3, 0).Unix())
	run := &ActionRun{RepoID: 1, OwnerID: 2, TriggerUserID: 2, Index: 9908, Status: StatusSuccess, Created: created}
	runner := quotaRunner("former-site-runner")
	runner.Created = created
	_, err := db.GetEngine(t.Context()).NoAutoTime().Insert(run, runner)
	require.NoError(t, err)
	return run, runner
}

func historyTask(t *testing.T, run *ActionRun, runner *ActionRunner, started, stopped time.Time, status Status) *ActionTask {
	t.Helper()
	ctx := t.Context()
	job := &ActionRunJob{RunID: run.ID, RepoID: run.RepoID, OwnerID: run.OwnerID, Attempt: 1, Status: status, Started: timeutil.TimeStamp(started.Unix()), Stopped: timeutil.TimeStamp(stopped.Unix())}
	require.NoError(t, db.Insert(ctx, job))
	task := &ActionTask{
		JobID: job.ID, RepoID: run.RepoID, OwnerID: run.OwnerID, Attempt: 1, RunnerID: runner.ID, RunnerName: runner.Name,
		Started: job.Started, Stopped: job.Stopped, Created: job.Started, Updated: job.Stopped, Status: status,
	}
	task.GenerateAndFillToken()
	_, err := db.GetEngine(ctx).NoAutoTime().Insert(task)
	require.NoError(t, err)
	_, err = db.GetEngine(ctx).ID(job.ID).Cols("task_id").Update(&ActionRunJob{TaskID: task.ID})
	require.NoError(t, err)
	return task
}

func executionHistoryState(t *testing.T) *ActionQuotaHistory {
	t.Helper()
	return unittest.AssertExistsAndLoadBean(t, &ActionQuotaHistory{ID: 1})
}

func TestExecutionHistoryResumeAndSplit(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, time.February, 10, 12, 30, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	run, runner := historyFixture(t, now)
	boundary := time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)
	first := historyTask(t, run, runner, boundary.Add(-30*time.Second), boundary.Add(15*time.Second), StatusSuccess)
	second := historyTask(t, run, runner, now.Add(-time.Minute), now.Add(-32*time.Second), StatusFailure)
	attempt := &ActionRunAttempt{RepoID: run.RepoID, RunID: run.ID, Attempt: 2, TriggerUserID: 4}
	require.NoError(t, db.Insert(ctx, attempt))
	_, err := db.GetEngine(ctx).ID(second.JobID).Cols("attempt", "run_attempt_id").Update(&ActionRunJob{Attempt: 2, RunAttemptID: attempt.ID})
	require.NoError(t, err)
	_, err = db.GetEngine(ctx).ID(second.ID).Cols("attempt").Update(&ActionTask{Attempt: 2})
	require.NoError(t, err)
	require.NoError(t, InitExecutionHistory(ctx))
	frozen := executionHistoryState(t)
	assert.Equal(t, now.Unix(), frozen.CutoffUnix)
	assert.Equal(t, second.ID, frozen.MaxTaskID)
	// An insert that postdates the snapshot must not become eligible through
	// clock skew or a restart, even with old start and stop timestamps.
	historyTask(t, run, runner, now.Add(-10*time.Second), now.Add(-5*time.Second), StatusSuccess)
	timeutil.MockSet(now.Add(time.Hour))
	require.NoError(t, InitExecutionHistory(ctx))
	assert.Equal(t, frozen, executionHistoryState(t))
	executionLimit(t, run.OwnerID, "runner_seconds", 0)
	require.NoError(t, quota.SetRunnerRate(ctx, 1, quota.RunnerRate{MultiplierMilli: 3500}, "current price"))
	require.NoError(t, backfillExecutionBatch(ctx, 1))
	progress := executionHistoryState(t)
	assert.EqualValues(t, 1, progress.Imported)
	assert.Equal(t, first.ID, progress.LastTaskID)
	assert.Zero(t, progress.FinishedUnix)
	assert.EqualValues(t, 15, executionUsage(t, 2, "runner_seconds").RawUsed)

	interrupt := errors.New("simulate interruption before commit")
	err = db.WithTx(ctx, func(ctx context.Context) error {
		if err := BackfillExecutionHistory(ctx); err != nil {
			return err
		}
		return interrupt
	})
	require.ErrorIs(t, err, interrupt)
	assert.Equal(t, progress, executionHistoryState(t))
	assert.EqualValues(t, 15, executionUsage(t, 2, "runner_seconds").RawUsed)
	for range 2 {
		require.NoError(t, BackfillExecutionHistory(ctx))
	}
	finished := executionHistoryState(t)
	assert.NotZero(t, finished.FinishedUnix)
	assert.EqualValues(t, 2, finished.Imported)
	assert.Zero(t, finished.Skipped)
	assert.Equal(t, second.ID, finished.LastTaskID)
	a := quota.Account{OwnerID: 2}
	jan, err := quota.GetUsage(ctx, a, "runner_seconds", "2026-01")
	require.NoError(t, err)
	feb := executionUsage(t, 2, "runner_seconds")
	assert.EqualValues(t, 30, jan.RawUsed)
	assert.EqualValues(t, 43, feb.RawUsed)
	assert.Zero(t, jan.Used)
	assert.Zero(t, feb.Used)
	assert.Zero(t, feb.Reserved)
	events, count, err := quota.ListEvents(ctx, quota.EventFilter{Account: a, Resource: "runner_seconds", Source: "actions.historical_import"})
	require.NoError(t, err)
	require.EqualValues(t, 3, count)
	for _, event := range events {
		assert.Zero(t, event.Amount)
		assert.Zero(t, event.MultiplierMilli)
		assert.Equal(t, event.At-event.Start, event.RawAmount)
		assert.Equal(t, runner.ID, event.RunnerID)
		assert.Equal(t, run.RepoID, event.RepoID)
		assert.Empty(t, event.RunnerClass)
		assert.Equal(t, "task", event.ObjectKind)
		assert.Equal(t, event.TaskID, event.ObjectID)
		if event.TaskID == second.ID {
			assert.Equal(t, attempt.Attempt, event.Attempt)
			assert.Equal(t, attempt.TriggerUserID, event.ActorID)
		} else {
			assert.Equal(t, first.ID, event.TaskID)
			assert.EqualValues(t, 1, event.Attempt)
			assert.Equal(t, run.TriggerUserID, event.ActorID)
		}
	}
	// A replay of the same range also sees the immutable ledger entries.
	_, err = db.GetEngine(ctx).ID(1).Cols("last_task_id", "finished_unix").Update(&ActionQuotaHistory{})
	require.NoError(t, err)
	require.NoError(t, BackfillExecutionHistory(ctx))
	assert.EqualValues(t, 2, executionHistoryState(t).Skipped)
	assert.EqualValues(t, 43, executionUsage(t, 2, "runner_seconds").RawUsed)
}

func TestExecutionHistoryExcludesAmbiguousAndLiveWork(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, time.April, 8, 11, 30, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	run, runner := historyFixture(t, now)
	start, stop := now.Add(-20*time.Second), now.Add(-5*time.Second)
	valid := historyTask(t, run, runner, start, stop, StatusCancelled)
	historyTask(t, run, runner, stop, start, StatusSuccess)
	historyTask(t, run, runner, start, start, StatusSuccess)
	historyTask(t, run, runner, start, stop, StatusSkipped)
	historyTask(t, run, runner, start, stop, StatusRunning)
	historyTask(t, run, runner, start, now, StatusSuccess)
	historyTask(t, run, runner, start, now.Add(time.Hour), StatusSuccess)
	historyTask(t, run, &ActionRunner{ID: 987654321}, start, stop, StatusSuccess)
	other := quotaRunner("other-org")
	other.OwnerID, other.Created = 3, runner.Created
	_, err := db.GetEngine(ctx).NoAutoTime().Insert(other)
	require.NoError(t, err)
	historyTask(t, run, other, start, stop, StatusSuccess)
	mismatch := historyTask(t, run, runner, start, stop, StatusSuccess)
	_, err = db.GetEngine(ctx).ID(mismatch.ID).Cols("owner_id").Update(&ActionTask{OwnerID: 3})
	require.NoError(t, err)
	missingJob := historyTask(t, run, runner, start, stop, StatusSuccess)
	_, err = db.DeleteByID[ActionRunJob](ctx, missingJob.JobID)
	require.NoError(t, err)
	active := historyTask(t, run, runner, start, stop, StatusSuccess)
	require.NoError(t, db.Insert(ctx, &ActionQuotaSlot{Resource: taskResource, ObjectID: active.ID, OwnerID: run.OwnerID, RepoID: run.RepoID}))
	metered := historyTask(t, run, runner, start, stop, StatusSuccess)
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: 2, RepoID: 1, RunnerID: runner.ID, TaskID: metered.ID, Resource: "runner_seconds", Amount: 7, Source: "actions.hosted"}))
	require.NoError(t, InitExecutionHistory(ctx))
	timeutil.MockSet(now.Add(2 * time.Hour))
	require.NoError(t, BackfillExecutionHistory(ctx))
	state := executionHistoryState(t)
	assert.EqualValues(t, 1, state.Imported)
	assert.EqualValues(t, 12, state.Skipped)
	events, _, err := quota.ListEvents(ctx, quota.EventFilter{Account: quota.Account{OwnerID: 2}, Resource: "runner_seconds", Source: "actions.historical_import"})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, valid.ID, events[0].TaskID)
	usage := executionUsage(t, 2, "runner_seconds")
	assert.EqualValues(t, 22, usage.RawUsed)
	assert.EqualValues(t, 7, usage.Used)
}

func TestExecutionHistoryFreshInstallation(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, time.March, 9, 16, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	require.NoError(t, InitExecutionHistory(ctx))
	assert.NotZero(t, executionHistoryState(t).FinishedUnix)
	run, runner := historyFixture(t, now)
	historyTask(t, run, runner, now.Add(-time.Minute), now.Add(-30*time.Second), StatusSuccess)
	require.NoError(t, InitExecutionHistory(ctx))
	require.NoError(t, BackfillExecutionHistory(ctx))
	assert.Zero(t, executionHistoryState(t).MaxTaskID)
	assert.Zero(t, executionUsage(t, 2, "runner_seconds").RawUsed)
}
