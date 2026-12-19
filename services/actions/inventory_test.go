// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"io"
	"testing"

	runnerv1 "gitea.dev/actionslib/runner/v1"
	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	actions_module "gitea.dev/modules/actions"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestInventoryLogAppendRollback(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	task := &actions_model.ActionTask{RepoID: repo.ID, OwnerID: repo.OwnerID, Attempt: 2, TokenHash: "inventory-log", LogFilename: "inventory-log.txt"}
	require.NoError(t, db.Insert(ctx, task))
	require.NoError(t, quota.ReconcileOwner(ctx, repo.OwnerID))
	before, err := quota.GetUsage(ctx, quota.Account{OwnerID: repo.OwnerID}, "log_bytes", "")
	require.NoError(t, err)
	row := &runnerv1.LogRow{Time: timestamppb.Now(), Content: "first line\nsecond line"}
	encoded := actions_module.FormatLog(row.Time.AsTime(), row.Content) + "\n"
	limit := before.Used + int64(len(encoded))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: repo.OwnerID, Resource: "log_bytes", Mode: "hard", Limit: limit}, "test"))
	stale := *task
	rows := []*runnerv1.LogRow{row}
	require.NoError(t, AppendTaskLog(ctx, task, rows))
	require.ErrorIs(t, AppendTaskLog(ctx, &stale, rows), util.ErrAlreadyExist)
	require.ErrorIs(t, AppendTaskLog(ctx, task, rows), quota.ErrExceeded)
	assert.EqualValues(t, 1, task.LogLength)
	file, err := actions_module.OpenLogs(ctx, false, task.LogFilename)
	require.NoError(t, err)
	data, err := io.ReadAll(file)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	assert.Equal(t, encoded, string(data))
	after, err := quota.GetUsage(ctx, quota.Account{OwnerID: repo.OwnerID}, "log_bytes", "")
	require.NoError(t, err)
	assert.Equal(t, limit, after.Used)
	events, total, err := quota.ListEvents(ctx, quota.EventFilter{Account: quota.Account{OwnerID: repo.OwnerID}, Resource: "log_bytes", ObjectKind: "task", ObjectID: task.ID})
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, events, 1)
	assert.Equal(t, task.Attempt, events[0].Attempt)
}
