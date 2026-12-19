// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"testing"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInventoryRepositoryAdmission(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	recipient := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	account := quota.Account{OwnerID: recipient.ID}
	require.NoError(t, quota.ReconcileOwner(ctx, recipient.ID))
	before, err := quota.GetUsage(ctx, account, "repositories", "")
	require.NoError(t, err)
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: recipient.ID, Resource: "repositories", Limit: before.Used, Mode: "hard"}, "test"))

	created, err := CreateRepositoryDirectly(ctx, recipient, recipient, CreateRepoOptions{Name: "inventory-creation"}, true)
	require.ErrorIs(t, err, quota.ErrExceeded)
	require.Nil(t, created)
	unittest.AssertNotExistsBean(t, &repo_model.Repository{OwnerID: recipient.ID, Name: "inventory-creation"})

	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})
	oldOwner := repo.OwnerID
	require.ErrorIs(t, AcceptTransferOwnership(ctx, repo, recipient), quota.ErrExceeded)
	assert.Equal(t, oldOwner, repo.OwnerID)
	unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID, OwnerID: oldOwner})
	unittest.AssertExistsAndLoadBean(t, &repo_model.RepoTransfer{RepoID: repo.ID})
	after, err := quota.GetUsage(ctx, account, "repositories", "")
	require.NoError(t, err)
	assert.Equal(t, before.Used, after.Used)

	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: recipient.ID, Resource: "repositories", Mode: "unlimited"}, "test"))
	for _, tc := range []struct {
		resource  string
		releaseID int64
	}{
		{"attachment_count", 0}, {"release_count", 90001},
	} {
		// Count-only files consume a slot even when their stored size is zero.
		file := &repo_model.Attachment{RepoID: repo.ID, ReleaseID: tc.releaseID, UUID: "ec83d673-6713-4438-874c-fd0ccf74dcb4"}
		require.NoError(t, db.Insert(ctx, file))
		used, err := quota.GetUsage(ctx, account, tc.resource, "")
		require.NoError(t, err)
		require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: recipient.ID, Resource: tc.resource, Mode: "hard", Limit: used.Used}, "test"))
		require.ErrorIs(t, AcceptTransferOwnership(ctx, repo, recipient), quota.ErrExceeded)
		assert.Equal(t, oldOwner, repo.OwnerID)
		still, err := quota.GetUsage(ctx, account, tc.resource, "")
		require.NoError(t, err)
		assert.Equal(t, used.Used, still.Used)
		require.NoError(t, db.DeleteByIDs[repo_model.Attachment](ctx, file.ID))
		require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: recipient.ID, Resource: tc.resource, Mode: "unlimited"}, "test"))
	}
}
