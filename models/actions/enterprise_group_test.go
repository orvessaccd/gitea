// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"testing"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseRunnerGroupDispatch(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	ent := &enterprise_model.Enterprise{Slug: "example"}
	require.NoError(t, db.Insert(ctx, ent))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: 3}))
	group, err := CreateRunnerGroup(ctx, 0, "example-gpu")
	require.NoError(t, err)
	a := &enterprise_model.Action{EnterpriseID: ent.ID, Kind: enterprise_model.ActionRunnerGroup, Name: group.Name, RefID: group.ID, MaxConcurrent: 1}
	require.NoError(t, db.Insert(ctx, a))
	require.NoError(t, db.Insert(ctx, &enterprise_model.ActionGrant{ActionID: a.ID, OrgID: 3}))
	runner := &ActionRunner{UUID: "shared-runner", GroupID: group.ID, TokenHash: "shared-runner"}
	require.NoError(t, db.Insert(ctx, runner))
	require.ErrorIs(t, UpdateRunnerGroup(ctx, group, true, nil, nil, []int64{runner.ID}), util.ErrPermissionDenied)
	insertWaitingJob(t, &ActionRunJob{RepoID: 1, RunsOnGroup: "ent/example-gpu"})
	insertWaitingJob(t, &ActionRunJob{RepoID: 5, OwnerID: 3, RunsOnGroup: "ent/example-gpu", IsForkPullRequest: true})
	job := &ActionRunJob{RepoID: 3, OwnerID: 3, RunsOnGroup: "ent/example-gpu"}
	insertWaitingJob(t, job)
	available, err := FindVisibleRunnerGroups(ctx, 3, 3, group.ID)
	require.NoError(t, err)
	require.Len(t, available, 1)
	available, err = FindVisibleRunnerGroups(ctx, 2, 1, group.ID)
	require.NoError(t, err)
	require.Empty(t, available)
	task, _, err := CreateTaskForRunner(ctx, runner)
	require.NoError(t, err)
	require.NotNil(t, task)
	assert.Equal(t, job.ID, task.JobID)
	insertWaitingJob(t, &ActionRunJob{RepoID: 32, OwnerID: 3, RunsOnGroup: "ent/example-gpu"})
	blocked, _, err := CreateTaskForRunner(ctx, runner)
	require.ErrorIs(t, err, quota.ErrExceeded)
	assert.Nil(t, blocked)
	require.NoError(t, ReleaseTaskForRunner(ctx, task))
	t.Run("disabled site cannot dispatch", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Actions.Enabled, false)()
		denied, _, err := CreateTaskForRunner(ctx, runner)
		require.NoError(t, err)
		assert.Nil(t, denied)
	})
	require.NoError(t, enterprise_model.RemoveOrgActions(ctx, ent.ID, 3))
	task, _, err = CreateTaskForRunner(ctx, runner)
	require.NoError(t, err)
	assert.Nil(t, task)
}
