// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"fmt"
	"testing"
	"time"

	runnerv1 "gitea.dev/actionslib/runner/v1"
	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"
	"gitea.dev/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cloudDispatchFixture struct {
	run    *ActionRun
	job    *ActionRunJob
	runner *ActionRunner
	pool   *cloudrunner.Pool
	lease  *cloudrunner.Lease
}

func newCloudDispatch(t *testing.T, hourlyMicros int64) *cloudDispatchFixture {
	t.Helper()
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	run := quotaRun(t, 1)
	job := quotaJob(run, "build")
	require.NoError(t, InsertRunJob(ctx, job))
	account := &cloudrunner.Account{Name: "test-account", Provider: "aliyun", Enabled: true, Revision: 1}
	require.NoError(t, db.Insert(ctx, account))
	pool := &cloudrunner.Pool{AccountID: account.ID, Name: "test-pool", Enabled: true, Label: job.RunsOn[0], AllowLong: true, Revision: 1}
	require.NoError(t, db.Insert(ctx, pool))
	now := int64(timeutil.TimeStampNow())
	lease := &cloudrunner.Lease{
		Revision: 1, JobID: job.ID, RepoID: job.RepoID, OwnerID: job.OwnerID, PoolID: pool.ID, AccountID: account.ID,
		State: cloudrunner.StateReady, Provider: account.Provider, Label: pool.Label, InstanceID: "test-vm", MultiplierMilli: 1000,
		BilledHourlyMicros: hourlyMicros, Currency: "CNY",
		CreatedUnix: now - 20, ReadyUnix: now - 5, Attempts: 2, NextTryUnix: now + 60,
	}
	require.NoError(t, db.Insert(ctx, lease))
	runner := quotaRunner("cloud")
	runner.CloudLeaseID, runner.Ephemeral = lease.ID, true
	require.NoError(t, db.Insert(ctx, runner))
	lease.RunnerID = runner.ID
	_, err := db.GetEngine(ctx).ID(lease.ID).Cols("runner_id").Update(lease)
	require.NoError(t, err)
	return &cloudDispatchFixture{run, job, runner, pool, lease}
}

func (f *cloudDispatchFixture) reload(t *testing.T) *cloudrunner.Lease {
	t.Helper()
	lease, err := cloudrunner.GetLease(t.Context(), f.lease.ID)
	require.NoError(t, err)
	return lease
}

func assertNoCloudClaim(t *testing.T, runner *ActionRunner) {
	t.Helper()
	task, _, err := CreateTaskForRunner(t.Context(), runner)
	require.NoError(t, err)
	assert.Nil(t, task)
}

func TestCloudRunnerExclusiveClaim(t *testing.T) {
	now := time.Date(2026, time.June, 10, 7, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	defer test.MockVariableValue(&setting.Actions.EndlessTaskTimeout, 3*time.Hour)()
	f := newCloudDispatch(t, 3_600_000)
	ctx := t.Context()
	ordinary := quotaRunner("ordinary")
	require.NoError(t, CreateRunner(ctx, ordinary))
	// The site runner cannot steal a leased job, even by calling the claim
	// with a row read before the lease was created.
	assertNoCloudClaim(t, ordinary)
	stale := *f.job
	task, _, err := claimJobForRunner(ctx, ordinary, &stale)
	require.NoError(t, err)
	assert.Nil(t, task)
	other := quotaRunner("other-cloud")
	other.CloudLeaseID, other.Ephemeral = f.lease.ID, true
	require.NoError(t, db.Insert(ctx, other))
	assertNoCloudClaim(t, other)
	second := quotaJob(f.run, "lint")
	require.NoError(t, InsertRunJob(ctx, second))
	forged := *f.runner
	forged.CloudLeaseID = 0
	assertNoCloudClaim(t, &forged)
	regularTask := claimQuotaTask(t, ordinary)
	require.Equal(t, second.ID, regularTask.JobID)
	require.Zero(t, regularTask.DeadlineUnix)
	require.NoError(t, ReleaseTaskForRunner(ctx, regularTask))

	executionLimit(t, 2, "runner_seconds", 0)
	require.ErrorIs(t, quota.CheckCloudCharges(ctx, 2, 0, 0), quota.ErrExceeded)
	_, _, err = CreateTaskForRunner(ctx, f.runner)
	require.ErrorIs(t, err, quota.ErrExceeded)
	assert.Equal(t, cloudrunner.StateReady, f.reload(t).State)
	assert.Zero(t, f.reload(t).TaskID)
	assert.Zero(t, executionUsage(t, 2, taskResource).Used)
	executionLimit(t, 2, "runner_seconds", 7200)
	task = claimQuotaTask(t, f.runner)
	assert.Equal(t, f.job.ID, task.JobID)
	assert.EqualValues(t, 30, executionUsage(t, 2, "runner_seconds").Reserved)
	assert.EqualValues(t, 30_000, executionUsage(t, 2, quota.CNYMicros).Reserved)
	assigned := f.reload(t)
	assert.Equal(t, cloudrunner.StateRunning, assigned.State)
	assert.Equal(t, task.ID, assigned.TaskID)
	assert.Equal(t, now.Unix(), assigned.StartedUnix)
	assert.Equal(t, now.Unix()+3600, assigned.DeadlineUnix)
	assert.True(t, assigned.PlatformDeadline)
	assertNoCloudClaim(t, f.runner)

	// Runner response assembly failed. Only this runner can retry this job.
	timeutil.MockSet(now.Add(12 * time.Second))
	require.NoError(t, ReleaseTaskForRunner(ctx, task))
	released := f.reload(t)
	assert.Equal(t, cloudrunner.StateReady, released.State)
	assert.Zero(t, released.TaskID)
	assert.Zero(t, released.StartedUnix)
	assert.Zero(t, released.DeadlineUnix)
	assert.False(t, released.PlatformDeadline)
	assert.Zero(t, executionUsage(t, 2, "runner_seconds").Reserved)
	assert.Zero(t, executionUsage(t, 2, "runner_seconds").Used)
	retry := claimQuotaTask(t, f.runner)
	require.Equal(t, f.job.ID, retry.JobID)
	timeutil.MockSet(now.Add(17 * time.Second))
	for range 2 {
		_, err = UpdateTaskByState(ctx, f.runner.ID, &runnerv1.TaskState{Id: retry.ID, Result: runnerv1.Result_RESULT_SUCCESS})
		require.NoError(t, err)
	}
	ended := f.reload(t)
	assert.Equal(t, cloudrunner.StateReleasing, ended.State)
	assert.Equal(t, cloudrunner.ResultSuccess, ended.Outcome)
	assert.Equal(t, cloudrunner.ReasonCompleted, ended.ReleaseReason)
	assert.Zero(t, ended.Attempts)
	assert.Zero(t, ended.NextTryUnix)
	assert.Equal(t, now.Unix()+17, ended.StoppedUnix)
	u := executionUsage(t, 2, "runner_seconds")
	assert.EqualValues(t, 5, u.RawUsed)
	assert.EqualValues(t, 5, u.Used)
	assert.EqualValues(t, 5000, executionUsage(t, 2, quota.CNYMicros).Used)
	assert.Zero(t, u.Reserved)
	unittest.AssertNotExistsBean(t, &ActionRunner{ID: f.runner.ID})
	result, found, err := db.GetByID[cloudrunner.ExtensionResult](ctx, retry.ID)
	require.NoError(t, err)
	require.True(t, found)
	assert.False(t, result.TimedOut)
	assert.True(t, result.Effective)
}

func TestCloudRunnerRejectsInvalidLease(t *testing.T) {
	for _, field := range []string{"account", "pool", "repo", "owner", "enterprise", "label", "state", "missing", "extended", "egress-limit", "egress-denied"} {
		t.Run(field, func(t *testing.T) {
			f := newCloudDispatch(t, 1000)
			ctx := t.Context()
			var err error
			switch field {
			case "account":
				_, err = db.GetEngine(ctx).ID(f.lease.AccountID).Cols("enabled").Update(&cloudrunner.Account{})
			case "pool":
				_, err = db.GetEngine(ctx).ID(f.pool.ID).Cols("enabled").Update(&cloudrunner.Pool{})
			case "repo":
				_, err = db.GetEngine(ctx).ID(f.lease.ID).Cols("repo_id").Update(&cloudrunner.Lease{RepoID: 2})
			case "owner":
				_, err = db.GetEngine(ctx).ID(f.lease.ID).Cols("owner_id").Update(&cloudrunner.Lease{OwnerID: 3})
			case "enterprise":
				_, err = db.GetEngine(ctx).ID(f.lease.ID).Cols("enterprise_id").Update(&cloudrunner.Lease{EnterpriseID: 1})
			case "label":
				_, err = db.GetEngine(ctx).ID(f.lease.ID).Cols("label").Update(&cloudrunner.Lease{Label: "different"})
			case "state":
				_, err = db.GetEngine(ctx).ID(f.lease.ID).Cols("state").Update(&cloudrunner.Lease{State: cloudrunner.StateReleasing})
			case "missing":
				_, err = db.DeleteByID[cloudrunner.Lease](ctx, f.lease.ID)
			case "extended":
				_, err = db.GetEngine(ctx).ID(f.lease.ID).Cols("extended").Update(&cloudrunner.Lease{Extended: true})
			case "egress-limit":
				_, err = db.GetEngine(ctx).ID(f.lease.ID).Cols("egress_limited").Update(&cloudrunner.Lease{EgressLimited: true})
			case "egress-denied":
				_, err = db.GetEngine(ctx).ID(f.lease.ID).Cols("egress_denied").Update(&cloudrunner.Lease{EgressDenied: true})
			}
			require.NoError(t, err)
			assertNoCloudClaim(t, f.runner)
			assert.EqualValues(t, 1, executionUsage(t, 2, queueResource).Used)
			assert.Zero(t, executionUsage(t, 2, taskResource).Used)
		})
	}
}

func TestCloudRunnerDeadlineEvidence(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		site                  time.Duration
		item, workflowMinutes int64
		extended              bool
		limit                 int64
		outcome, reason       string
	}{
		{"platform-heartbeat", 3 * time.Hour, 0, 0, false, 3600, cloudrunner.ResultPlatformTimeout, cloudrunner.ReasonPlatformTimeout},
		{"platform-scan", 3 * time.Hour, 0, 0, false, 3600, cloudrunner.ResultPlatformTimeout, cloudrunner.ReasonPlatformTimeout},
		{"site", time.Hour, 0, 0, false, 3600, cloudrunner.ResultIgnored, cloudrunner.ReasonTaskTimeout},
		{"item", 3 * time.Hour, 300, 0, false, 300, cloudrunner.ResultIgnored, cloudrunner.ReasonTaskTimeout},
		{"workflow", 3 * time.Hour, 0, 15, false, 900, cloudrunner.ResultIgnored, cloudrunner.ReasonTaskTimeout},
		{"workflow-tie", 3 * time.Hour, 0, 60, false, 3600, cloudrunner.ResultIgnored, cloudrunner.ReasonTaskTimeout},
		{"approved", 3 * time.Hour, 0, 0, true, 10800, cloudrunner.ResultIgnored, cloudrunner.ReasonTaskTimeout},
		{"approved-item", 3 * time.Hour, 7200, 0, true, 7200, cloudrunner.ResultIgnored, cloudrunner.ReasonTaskTimeout},
		{"cancelled", 3 * time.Hour, 0, 0, false, 3600, cloudrunner.ResultIgnored, cloudrunner.ReasonCancelled},
		{"interrupted", 3 * time.Hour, 0, 0, false, 3600, cloudrunner.ResultIgnored, cloudrunner.ReasonInterrupted},
		{"lost", 3 * time.Hour, 0, 0, false, 3600, cloudrunner.ResultIgnored, cloudrunner.ReasonLost},
		{"late-report", 3 * time.Hour, 0, 0, false, 3600, cloudrunner.ResultIgnored, cloudrunner.ReasonTaskTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, time.June, 9, 2, 0, 0, 0, time.UTC)
			defer timeutil.MockSet(now)()
			defer test.MockVariableValue(&setting.Actions.EndlessTaskTimeout, tc.site)()
			f := newCloudDispatch(t, 3_600_000)
			ctx := t.Context()
			require.NoError(t, quota.SetRunnerRate(ctx, 1, quota.RunnerRate{Label: f.pool.Label, MultiplierMilli: 1250}, "current rate"))
			if tc.item > 0 {
				require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 2, Resource: "runner_seconds", Mode: "track", ItemLimit: tc.item}, "item limit"))
			}
			if tc.workflowMinutes > 0 {
				f.job.WorkflowPayload = fmt.Appendf(nil, "jobs:\n  build:\n    runs-on: ubuntu-latest\n    timeout-minutes: %d\n    steps:\n      - run: echo ok\n", tc.workflowMinutes)
				_, err := db.GetEngine(ctx).ID(f.job.ID).Cols("workflow_payload").Update(f.job)
				require.NoError(t, err)
			}
			if tc.extended {
				require.NoError(t, db.Insert(ctx, &cloudrunner.Extension{OwnerID: 2, RepoID: f.run.RepoID, EvidenceOwnerID: 2, Status: "approved"}))
				_, err := db.GetEngine(ctx).ID(f.lease.ID).Cols("extended").Update(&cloudrunner.Lease{Extended: true})
				require.NoError(t, err)
			}
			task := claimQuotaTask(t, f.runner)
			require.Equal(t, tc.limit, int64(task.DeadlineUnix-task.Started))
			assert.Equal(t, tc.limit, f.reload(t).DeadlineUnix-now.Unix())
			last := task.DeadlineUnix - 2
			seconds := tc.limit
			if tc.name == "lost" {
				last = task.Started + 12
				seconds = 12
			}
			_, err := db.GetEngine(ctx).ID(task.ID).NoAutoTime().Cols("updated").Update(&ActionTask{Updated: last})
			require.NoError(t, err)
			timeutil.MockSet(now.Add(time.Duration(tc.limit+2) * time.Second))
			switch tc.name {
			case "cancelled":
				err = StopTask(ctx, task.ID, StatusCancelled)
			case "interrupted":
				err = StopTask(ctx, task.ID, StatusFailure)
			case "late-report":
				_, err = UpdateTaskByState(ctx, f.runner.ID, &runnerv1.TaskState{Id: task.ID, Result: runnerv1.Result_RESULT_FAILURE})
			case "platform-heartbeat":
				_, err = UpdateTaskByState(ctx, f.runner.ID, &runnerv1.TaskState{Id: task.ID})
			default:
				err = StopTimedOutTask(ctx, task.ID, true)
			}
			require.NoError(t, err)
			done := f.reload(t)
			assert.Equal(t, cloudrunner.StateReleasing, done.State)
			assert.Equal(t, tc.outcome, done.Outcome)
			assert.Equal(t, tc.reason, done.ReleaseReason)
			assert.Equal(t, task.ID, done.TaskID)
			evidence, found, err := db.GetByID[cloudrunner.ExtensionResult](ctx, task.ID)
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, tc.outcome == cloudrunner.ResultPlatformTimeout, evidence.TimedOut)
			assert.Equal(t, tc.outcome == cloudrunner.ResultPlatformTimeout, evidence.Effective)
			usage := executionUsage(t, 2, "runner_seconds")
			assert.Equal(t, seconds, usage.RawUsed)
			assert.Equal(t, seconds, usage.Used)
			assert.Equal(t, seconds*1000, executionUsage(t, 2, quota.CNYMicros).Used)
			assert.Zero(t, usage.Reserved)
		})
	}
}
