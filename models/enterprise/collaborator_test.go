// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"testing"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/perm"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseGrantScope(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Now().Truncate(time.Second)
	defer timeutil.MockSet(now)()
	ent := &enterprise.Enterprise{Slug: "scope", Name: "Scope", CreatorID: 2}
	require.NoError(t, db.Insert(ctx, ent))
	org := &enterprise.Org{EnterpriseID: ent.ID, OrgID: 3}
	require.NoError(t, db.Insert(ctx, org))
	team := &enterprise.Team{EnterpriseID: ent.ID, Name: "Readers", LowerName: "readers"}
	require.NoError(t, db.Insert(ctx, team))
	grant := &enterprise.Grant{EnterpriseID: ent.ID, TeamID: team.ID, OrgID: 3, RepoID: 3, AccessMode: perm.AccessModeRead}
	require.NoError(t, enterprise.UpsertGrant(ctx, grant))
	check := func(userID int64, want perm.AccessMode) {
		t.Helper()
		mode, err := enterprise.RepoGrantMode(ctx, 3, 3, userID)
		require.NoError(t, err)
		assert.Equal(t, want, mode)
		listed, err := db.GetEngine(ctx).Table("repository").Where("id = ?", 3).In("id", enterprise.GrantedRepoIDsQuery(userID)).Exist()
		require.NoError(t, err)
		assert.Equal(t, want != perm.AccessModeNone, listed)
	}
	check(0, perm.AccessModeNone)
	check(8, perm.AccessModeNone)
	require.NoError(t, db.Insert(ctx, &enterprise.TeamUser{EnterpriseID: ent.ID, TeamID: team.ID, UserID: 8}))
	check(8, perm.AccessModeNone)
	require.NoError(t, db.Insert(ctx, &enterprise.Member{EnterpriseID: ent.ID, UserID: 8, Role: enterprise.RoleMember}))
	check(8, perm.AccessModeRead)
	mode, err := enterprise.RepoGrantMode(ctx, 3, 6, 8)
	require.NoError(t, err)
	assert.Equal(t, perm.AccessModeNone, mode)

	guest := &enterprise.Grant{
		EnterpriseID: ent.ID, UserID: 8, RepoID: 3, OrgID: 3,
		AccessMode: perm.AccessModeWrite, ExpiresUnix: timeutil.TimeStamp(now.Add(time.Hour).Unix()),
	}
	require.NoError(t, enterprise.UpsertGrant(ctx, guest))
	check(8, perm.AccessModeWrite)
	check(10, perm.AccessModeNone)
	policy := &enterprise.SecurityPolicy{EnterpriseID: ent.ID, BlockExternalCollaborators: true}
	require.NoError(t, enterprise.SaveSecurityPolicy(ctx, policy))
	check(8, perm.AccessModeRead)
	policy.BlockExternalCollaborators = false
	require.NoError(t, enterprise.SaveSecurityPolicy(ctx, policy))
	check(8, perm.AccessModeWrite)
	timeutil.MockSet(now.Add(time.Hour))
	check(8, perm.AccessModeRead)
	assert.True(t, guest.Expired())
	guest.ExpiresUnix = 0
	require.NoError(t, enterprise.UpsertGrant(ctx, guest))
	check(8, perm.AccessModeWrite)
	guest.AccessMode = perm.AccessModeOwner
	require.ErrorIs(t, enterprise.UpsertGrant(ctx, guest), util.ErrInvalidArgument)
	guest.AccessMode, guest.TeamID = perm.AccessModeRead, team.ID
	require.ErrorIs(t, enterprise.UpsertGrant(ctx, guest), util.ErrInvalidArgument)

	block := &user_model.Blocking{BlockerID: 3, BlockeeID: 8}
	require.NoError(t, db.Insert(ctx, block))
	check(8, perm.AccessModeNone)
	_, err = db.DeleteByID[user_model.Blocking](ctx, block.ID)
	require.NoError(t, err)
	check(8, perm.AccessModeWrite)
	_, err = db.GetEngine(ctx).ID(8).Cols("prohibit_login").Update(&user_model.User{ProhibitLogin: true})
	require.NoError(t, err)
	check(8, perm.AccessModeNone)
	_, err = db.GetEngine(ctx).ID(8).Cols("prohibit_login").Update(&user_model.User{})
	require.NoError(t, err)
	check(8, perm.AccessModeWrite)

	// Even a stale grant row cannot follow a repository or organization transfer.
	_, err = db.GetEngine(ctx).Table("repository").Where("id = ?", 3).Update(map[string]any{"owner_id": 6})
	require.NoError(t, err)
	check(8, perm.AccessModeNone)
	_, err = db.GetEngine(ctx).Table("repository").Where("id = ?", 3).Update(map[string]any{"owner_id": 3})
	require.NoError(t, err)
	check(8, perm.AccessModeWrite)
	_, err = db.DeleteByBean(ctx, org)
	require.NoError(t, err)
	check(8, perm.AccessModeNone)
	require.NoError(t, enterprise.RemoveRepositoryGrants(ctx, 3))
	unittest.AssertNotExistsBean(t, &enterprise.Grant{RepoID: 3})
}
