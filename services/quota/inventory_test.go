// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota_test

import (
	"testing"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	quota_service "gitea.dev/services/quota"

	_ "gitea.dev/models/packages" // register package inventory

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInventoryScheduledReconciliation(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	owner := &user_model.User{Name: "inventory-owner", LowerName: "inventory-owner", Email: "inventory@example.invalid"}
	require.NoError(t, db.Insert(ctx, owner))
	repo := &repo_model.Repository{OwnerID: owner.ID, Name: "repo", LowerName: "repo", GitSize: 123}
	require.NoError(t, db.Insert(ctx, repo))
	require.NoError(t, quota_service.ReconcileInventory(ctx))
	size, err := quota.GetGauge(ctx, owner.ID, repo.ID, "git_bytes")
	require.NoError(t, err)
	assert.EqualValues(t, 123, size)
	// Simulate removal outside the normal service code. Inventory keeps this
	// owner in the next scan even though it now has neither repos nor packages.
	require.NoError(t, db.DeleteByIDs[repo_model.Repository](ctx, repo.ID))
	require.NoError(t, quota_service.ReconcileInventory(ctx))
	size, err = quota.GetGauge(ctx, owner.ID, repo.ID, "git_bytes")
	require.NoError(t, err)
	assert.Zero(t, size)
}
