// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"testing"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/test"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCloudRunnerProvisioningFailure(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	run, attempt := createRunAttempt(t, 99655, "", actions_model.StatusWaiting)
	job := &actions_model.ActionRunJob{
		RunID: run.ID, RunAttemptID: attempt.ID, AttemptJobID: 1, Attempt: 1, RepoID: run.RepoID, OwnerID: run.OwnerID,
		Name: "compile", JobID: "compile", Status: actions_model.StatusWaiting,
	}
	require.NoError(t, actions_model.InsertRunJob(ctx, job))
	lease := &cloudrunner.Lease{JobID: job.ID, RepoID: run.RepoID, OwnerID: run.OwnerID, State: cloudrunner.StateReady, LastError: "provider_detail"}
	require.NoError(t, db.Insert(ctx, lease))
	emitted := 0
	defer test.MockVariableValue(&EmitJobsIfReadyByRun, func(id int64) error {
		assert.Equal(t, run.ID, id)
		emitted++
		return nil
	})()
	require.ErrorIs(t, FailCloudRunnerJob(ctx, lease.ID, job.ID+1), util.ErrInvalidArgument)
	require.NoError(t, FailCloudRunnerJob(ctx, lease.ID, job.ID))
	assert.Zero(t, emitted)
	lease.State = cloudrunner.StateReleasing
	lease.EgressDenied = true
	require.NoError(t, cloudrunner.SaveLease(ctx, lease))
	for range 2 {
		require.NoError(t, FailCloudRunnerJob(ctx, lease.ID, job.ID))
	}
	assert.EqualValues(t, 1, emitted)
	assert.Equal(t, actions_model.StatusFailure, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: job.ID}).Status)
	summary, err := actions_model.GetActionRunJobSummary(ctx, run.RepoID, run.ID, attempt.ID, job.ID, 0)
	require.NoError(t, err)
	assert.NotContains(t, summary.Content, "provider_detail")
	assert.Contains(t, summary.Content, "quota")
}

func TestCloudRunnerControllerInterrupt(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	run, attempt := createRunAttempt(t, 99656, "", actions_model.StatusRunning)
	job := &actions_model.ActionRunJob{
		RunID: run.ID, RunAttemptID: attempt.ID, AttemptJobID: 1, Attempt: 1, RepoID: run.RepoID, OwnerID: run.OwnerID,
		Name: "compile", JobID: "compile", Status: actions_model.StatusRunning,
	}
	require.NoError(t, db.Insert(ctx, job))
	now := timeutil.TimeStampNow()
	task := &actions_model.ActionTask{
		JobID: job.ID, RunnerID: 78636, RepoID: run.RepoID, OwnerID: run.OwnerID, Attempt: 1, Started: now - 15,
		DeadlineUnix: now - 15 + 3600, Status: actions_model.StatusRunning, TokenHash: "test-interrupted-cloud-runner",
	}
	require.NoError(t, db.Insert(ctx, task))
	_, err := db.GetEngine(ctx).ID(job.ID).Cols("task_id").Update(&actions_model.ActionRunJob{TaskID: task.ID})
	require.NoError(t, err)
	lease := &cloudrunner.Lease{
		JobID: job.ID, TaskID: task.ID, RunnerID: task.RunnerID, RepoID: run.RepoID, OwnerID: run.OwnerID,
		State: cloudrunner.StateRunning, StartedUnix: int64(task.Started), DeadlineUnix: int64(task.DeadlineUnix), CreatedUnix: int64(task.Started),
		PlatformDeadline: true, ReleaseReason: cloudrunner.ReasonLost,
	}
	require.NoError(t, db.Insert(ctx, lease))
	emitted := 0
	defer test.MockVariableValue(&EmitJobsIfReadyByRun, func(id int64) error { emitted++; return nil })()
	require.ErrorIs(t, StopCloudRunnerTask(ctx, lease.ID, task.ID+1, false), util.ErrInvalidArgument)
	require.NoError(t, StopCloudRunnerTask(ctx, lease.ID, task.ID, true))
	assert.Zero(t, emitted)
	for range 2 {
		require.NoError(t, StopCloudRunnerTask(ctx, lease.ID, task.ID, false))
	}
	assert.EqualValues(t, 1, emitted)
	assert.Equal(t, actions_model.StatusFailure, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: task.ID}).Status)
	stopped, err := cloudrunner.GetLease(ctx, lease.ID)
	require.NoError(t, err)
	assert.Equal(t, cloudrunner.StateReleasing, stopped.State)
	assert.Equal(t, cloudrunner.ResultIgnored, stopped.Outcome)
	assert.Equal(t, cloudrunner.ReasonLost, stopped.ReleaseReason)
}
