// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"testing"

	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseMembershipAndAudit(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	e := &enterprise.Enterprise{Slug: "first", Name: "First", CreatorID: 2}
	require.NoError(t, db.Insert(ctx, e))
	require.NoError(t, db.Insert(ctx, &enterprise.Org{EnterpriseID: e.ID, OrgID: 3}))
	require.NoError(t, db.Insert(ctx, &enterprise.Member{EnterpriseID: e.ID, UserID: 2, Role: enterprise.RoleOwner}))
	other := &enterprise.Enterprise{Slug: "second", Name: "Second"}
	require.NoError(t, db.Insert(ctx, other))
	require.Error(t, db.Insert(ctx, &enterprise.Org{EnterpriseID: other.ID, OrgID: 3}))

	owner, err := enterprise.GetByOrgID(ctx, 3)
	require.NoError(t, err)
	assert.Equal(t, e.ID, owner.ID)
	byName, err := enterprise.GetBySlug(ctx, "FIRST")
	require.NoError(t, err)
	assert.Equal(t, e.ID, byName.ID)
	_, err = enterprise.GetByOrgID(ctx, 99)
	require.ErrorIs(t, err, util.ErrNotExist)
	orgs, err := enterprise.ListOrgIDs(ctx, e.ID)
	require.NoError(t, err)
	assert.Equal(t, []int64{3}, orgs)
	joined, err := enterprise.IsOrgEnterpriseMember(ctx, 3, 2)
	require.NoError(t, err)
	assert.True(t, joined)
	joined, err = enterprise.IsOrgEnterpriseMember(ctx, 3, 4)
	require.NoError(t, err)
	assert.False(t, joined)
	choices, err := enterprise.ListForUser(ctx, 2)
	require.NoError(t, err)
	require.Len(t, choices, 1)
	assert.Equal(t, e.ID, choices[0].ID)
	require.Error(t, enterprise.CheckAccountDeletion(ctx, 3))
	require.Error(t, enterprise.CheckAccountDeactivation(ctx, 2))
	require.NoError(t, enterprise.Log(ctx, other.ID, 2, "org.add", "org=7"))
	require.NoError(t, enterprise.Log(ctx, e.ID, 2, "org.add", "org=3"))
	require.NoError(t, enterprise.LogResult(ctx, e.ID, 4, "org.add", "org=3", "denied"))
	logs, n, err := enterprise.ListAudit(ctx, e.ID, enterprise.AuditFilter{
		Action: "org.add", Keyword: "Org", Result: "success", Page: 1, PageSize: 5,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	require.Len(t, logs, 1)
	assert.Equal(t, "org=3", logs[0].Detail)
}
