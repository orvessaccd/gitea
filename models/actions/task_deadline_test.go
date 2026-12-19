// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"testing"
	"time"

	runnerv1 "gitea.dev/actionslib/runner/v1"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"
	"gitea.dev/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecutionQuotaTaskDeadline(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	start := time.Date(2026, time.November, 10, 12, 10, 0, 0, time.UTC)
	defer timeutil.MockSet(start)()
	defer test.MockVariableValue(&setting.Actions.EndlessTaskTimeout, 20*time.Second)()
	run := quotaRun(t, 1)
	runner := quotaRunner("site")
	require.NoError(t, CreateRunner(ctx, runner))
	rule := quota.Policy{OwnerID: 2, Resource: "runner_seconds", Mode: "hard", Limit: 900, ItemLimit: 10}
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "short builds"))
	for _, name := range []string{"build", "lint"} {
		require.NoError(t, InsertRunJob(ctx, quotaJob(run, name)))
	}
	task := claimQuotaTask(t, runner)
	assert.Equal(t, task.Started+10, task.DeadlineUnix)
	rule.ItemLimit = 40
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "allow longer builds"))
	timeutil.MockSet(start.Add(9 * time.Second))
	state := &runnerv1.TaskState{Id: task.ID}
	running, err := UpdateTaskByState(ctx, runner.ID, state)
	require.NoError(t, err)
	require.Equal(t, StatusRunning, running.Status)

	timeutil.MockSet(start.Add(10 * time.Second))
	expired, err := db.Find[ActionTask](ctx, FindTaskOptions{Status: StatusRunning, DeadlineAtOrBefore: timeutil.TimeStampNow()})
	require.NoError(t, err)
	require.Len(t, expired, 1)
	assert.Equal(t, task.ID, expired[0].ID)
	for range 2 {
		stopped, err := UpdateTaskByState(ctx, runner.ID, state)
		require.NoError(t, err)
		assert.Equal(t, StatusFailure, stopped.Status)
	}
	assert.Zero(t, executionUsage(t, 2, taskResource).Used)
	assert.EqualValues(t, 10, executionUsage(t, 2, "runner_seconds").Used)
	next := claimQuotaTask(t, runner)
	assert.Equal(t, next.Started+20, next.DeadlineUnix, "a policy must not extend the site timeout")
}
