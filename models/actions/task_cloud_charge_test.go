// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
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

func TestCloudRunnerFrozenPrice(t *testing.T) {
	for _, tc := range []struct {
		name  string
		group bool
		price int64
	}{
		{"member", false, 3_600_000},
		{"group", true, 3_600_000},
		{"free cloud price", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, time.July, 31, 23, 59, 45, 0, time.UTC)
			defer timeutil.MockSet(now)()
			f := newCloudDispatch(t, tc.price)
			ctx := t.Context()
			if tc.group {
				// The workflow selected the group's label, not the pool's own label.
				_, err := db.GetEngine(ctx).ID(f.pool.ID).Cols("label", "billing_group").
					Update(&cloudrunner.Pool{Label: "member-ubuntu", BillingGroup: f.lease.Label})
				require.NoError(t, err)
			}
			card := quota.RateCard{RunnerHourlyMicros: 36_000_000, EgressLimitBytes: quota.BillingGB}
			require.NoError(t, quota.SavePrices(ctx, 1, card, "unrelated site price"))
			require.NoError(t, quota.SetRunnerRate(ctx, 1, quota.RunnerRate{Label: f.lease.Label, MultiplierMilli: 5000}, "unrelated site multiplier"))
			task := claimQuotaTask(t, f.runner)
			slot, err := quotaSlot(ctx, taskResource, task.ID)
			require.NoError(t, err)
			require.NotNil(t, slot)
			assert.Equal(t, f.lease.ID, slot.CloudLeaseID)
			assert.Equal(t, tc.price, slot.BilledHourlyMicros)
			assert.EqualValues(t, 1000, slot.MultiplierMilli)
			assert.EqualValues(t, 30, executionUsage(t, 2, "runner_seconds").Reserved)
			assert.Equal(t, 30*tc.price/3600, executionUsage(t, 2, quota.CNYMicros).Reserved)
			timeutil.MockSet(now.Add(31 * time.Second))
			_, err = UpdateTaskByState(ctx, f.runner.ID, &runnerv1.TaskState{Id: task.ID})
			require.NoError(t, err)
			timeutil.MockSet(now.Add(35 * time.Second))
			_, err = UpdateTaskByState(ctx, f.runner.ID, &runnerv1.TaskState{Id: task.ID, Result: runnerv1.Result_RESULT_SUCCESS})
			require.NoError(t, err)
			account := quota.Account{OwnerID: 2}
			for month, seconds := range map[string]int64{"2026-07": 15, "2026-08": 20} {
				runtime, err := quota.GetUsage(ctx, account, "runner_seconds", month)
				require.NoError(t, err)
				assert.Equal(t, seconds, runtime.RawUsed)
				assert.Equal(t, seconds, runtime.Used)
				money, err := quota.GetUsage(ctx, account, quota.CNYMicros, month)
				require.NoError(t, err)
				assert.Equal(t, seconds*tc.price/3600, money.Used)
				assert.Zero(t, money.Reserved)
			}
			charges, _, err := quota.ListEvents(ctx, quota.EventFilter{Account: account, Resource: quota.CNYMicros, TaskID: task.ID})
			require.NoError(t, err)
			if tc.price == 0 {
				assert.Empty(t, charges)
			} else {
				require.Len(t, charges, 3)
				for _, entry := range charges {
					assert.Equal(t, tc.price, entry.UnitPriceMicros)
					assert.Equal(t, "runner_seconds", entry.Source)
					assert.EqualValues(t, 1000, entry.MultiplierMilli)
					assert.Equal(t, entry.At-entry.Start, entry.RawAmount)
				}
			}
		})
	}
}

func TestCloudRunnerTimeAndEgressAdmission(t *testing.T) {
	now := time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	f := newCloudDispatch(t, 3_600_000)
	ctx := t.Context()
	_, err := db.GetEngine(ctx).ID(f.lease.ID).Update(&cloudrunner.Lease{EgressGBMicros: 1_000_000})
	require.NoError(t, err)
	// One second costs 1000 microyuan. A non-zero first byte also needs room.
	executionLimit(t, 2, quota.CNYMicros, 1000)
	_, _, err = CreateTaskForRunner(ctx, f.runner)
	require.ErrorIs(t, err, quota.ErrExceeded)
	assert.Equal(t, cloudrunner.StateReady, f.reload(t).State)
	assert.Zero(t, executionUsage(t, 2, quota.CNYMicros).Reserved)
	executionLimit(t, 2, quota.CNYMicros, 1001)
	executionLimit(t, 2, quota.RunnerEgressBytes, 0)
	_, _, err = CreateTaskForRunner(ctx, f.runner)
	require.ErrorIs(t, err, quota.ErrExceeded)
	assert.Zero(t, executionUsage(t, 2, taskResource).Used)
	assert.EqualValues(t, 1, executionUsage(t, 2, queueResource).Used)
	executionLimit(t, 2, quota.RunnerEgressBytes, 1)
	task := claimQuotaTask(t, f.runner)
	assert.EqualValues(t, 1, executionUsage(t, 2, "runner_seconds").Reserved)
	assert.EqualValues(t, 1000, executionUsage(t, 2, quota.CNYMicros).Reserved)
	require.NoError(t, ReleaseTaskForRunner(ctx, task))
	assert.Zero(t, executionUsage(t, 2, quota.CNYMicros).Reserved)
	assert.Zero(t, executionUsage(t, 2, quota.CNYMicros).Used)
}

func TestExecutionQuotaFinalPaidSecond(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, time.May, 12, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	require.NoError(t, quota.SavePrices(ctx, 1, quota.RateCard{RunnerHourlyMicros: 3_600_000, EgressLimitBytes: quota.BillingGB}, "site price"))
	executionLimit(t, 2, quota.CNYMicros, 1000)
	run := quotaRun(t, 1)
	site := quotaRunner("site")
	require.NoError(t, CreateRunner(ctx, site))
	require.NoError(t, InsertRunJob(ctx, quotaJob(run, "build")))
	require.NoError(t, InsertRunJob(ctx, quotaJob(run, "test")))
	task := claimQuotaTask(t, site)
	assert.EqualValues(t, 1, executionUsage(t, 2, "runner_seconds").Reserved)
	assert.EqualValues(t, 1000, executionUsage(t, 2, quota.CNYMicros).Reserved)
	timeutil.MockSet(now.Add(time.Second))
	_, err := UpdateTaskByState(ctx, site.ID, &runnerv1.TaskState{Id: task.ID, Result: runnerv1.Result_RESULT_SUCCESS})
	require.NoError(t, err)
	assert.EqualValues(t, 1000, executionUsage(t, 2, quota.CNYMicros).Used)
	_, _, err = CreateTaskForRunner(ctx, site)
	require.ErrorIs(t, err, quota.ErrExceeded)
	assert.Zero(t, executionUsage(t, 2, taskResource).Used)
	assert.EqualValues(t, 1, executionUsage(t, 2, queueResource).Used)
	// A free self-hosted runner can still execute the queued job.
	self := quotaRunner("self")
	self.RepoID = run.RepoID
	require.NoError(t, CreateRunner(ctx, self))
	task = claimQuotaTask(t, self)
	timeutil.MockSet(now.Add(2 * time.Second))
	_, err = UpdateTaskByState(ctx, self.ID, &runnerv1.TaskState{Id: task.ID, Result: runnerv1.Result_RESULT_SUCCESS})
	require.NoError(t, err)
	assert.EqualValues(t, 1000, executionUsage(t, 2, quota.CNYMicros).Used)
	assert.EqualValues(t, 2, executionUsage(t, 2, "runner_seconds").RawUsed)
}

func TestCloudRunnerEgressTakesPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name          string
		limit, denied bool
		existing      string
		reason        string
		controller    bool
	}{
		{"limit", true, false, "", cloudrunner.ReasonEgressLimit, false},
		{"quota", false, true, "", cloudrunner.ReasonEgressDenied, false},
		{"both", true, true, "", cloudrunner.ReasonEgressLimit, true},
		{"preserve first reason", true, true, cloudrunner.ReasonEgressDenied, cloudrunner.ReasonEgressDenied, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC)
			defer timeutil.MockSet(now)()
			defer test.MockVariableValue(&setting.Actions.EndlessTaskTimeout, 3*time.Hour)()
			f := newCloudDispatch(t, 3_600_000)
			ctx := t.Context()
			task := claimQuotaTask(t, f.runner)
			lease := f.reload(t)
			lease.EgressLimited, lease.EgressDenied, lease.ReleaseReason = tc.limit, tc.denied, tc.existing
			require.NoError(t, cloudrunner.SaveLease(ctx, lease))
			if tc.controller {
				// The controller's egress decision wins even at the platform deadline.
				timeutil.MockSet(now.Add(time.Hour))
				_, err := db.GetEngine(ctx).ID(task.ID).NoAutoTime().Cols("updated").Update(&ActionTask{Updated: task.DeadlineUnix - 2})
				require.NoError(t, err)
				require.NoError(t, StopTask(ctx, task.ID, StatusFailure))
			} else {
				timeutil.MockSet(now.Add(9 * time.Second))
				for range 2 {
					result, err := UpdateTaskByState(ctx, f.runner.ID, &runnerv1.TaskState{Id: task.ID})
					require.NoError(t, err)
					assert.Equal(t, StatusFailure, result.Status)
				}
			}
			lease = f.reload(t)
			assert.Equal(t, cloudrunner.StateReleasing, lease.State)
			assert.Equal(t, tc.reason, lease.ReleaseReason)
			assert.Equal(t, cloudrunner.ResultIgnored, lease.Outcome)
			evidence, ok, err := db.GetByID[cloudrunner.ExtensionResult](ctx, task.ID)
			require.NoError(t, err)
			require.True(t, ok)
			assert.False(t, evidence.Effective)
			assert.False(t, evidence.TimedOut)
			assert.Zero(t, executionUsage(t, 2, taskResource).Used)
			assert.Zero(t, executionUsage(t, 2, quota.CNYMicros).Reserved)
		})
	}
}
