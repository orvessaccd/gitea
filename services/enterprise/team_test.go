// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"testing"
	"time"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/perm"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	"gitea.dev/services/enterprise"
	repo_service "gitea.dev/services/repository"
	user_service "gitea.dev/services/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseTeamRepositoryAccess(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	orgOwner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	manager := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
	member := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 8})
	guest := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 10})
	ent := &enterprise_model.Enterprise{Slug: "shared", Name: "Shared"}
	require.NoError(t, enterprise.Create(ctx, admin, ent))
	for _, id := range []int64{3, 6} {
		require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: id}))
	}
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})
	second := &repo_model.Repository{OwnerID: 6, OwnerName: "org6", Name: "manual", LowerName: "manual", IsPrivate: true}
	require.NoError(t, db.Insert(ctx, second))
	require.NoError(t, enterprise.AddMember(ctx, admin, ent.ID, manager.ID, "admin"))
	require.NoError(t, enterprise.AddMember(ctx, admin, ent.ID, orgOwner.ID, "member"))
	require.NoError(t, enterprise.AddMember(ctx, admin, ent.ID, member.ID, "member"))
	team, err := enterprise.SaveTeam(ctx, admin, ent.ID, 0, "Engineering", "First")
	require.NoError(t, err)
	_, err = enterprise.SaveTeam(ctx, admin, ent.ID, 0, "engineering", "")
	require.ErrorIs(t, err, util.ErrAlreadyExist)
	_, err = enterprise.SaveTeam(ctx, member, ent.ID, 0, "unauthorized", "")
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	_, err = enterprise.SaveTeam(ctx, admin, ent.ID, team.ID, "Platform", "")
	require.NoError(t, err)
	page := db.ListOptions{Page: 1, PageSize: 10}
	teams, count, err := enterprise_model.SearchTeams(ctx, ent.ID, "PLAT", page)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.Len(t, teams, 1)
	assert.Equal(t, "Platform", teams[0].Name)
	require.ErrorIs(t, enterprise.AddTeamMember(ctx, admin, ent.ID, team.ID, guest.Name), util.ErrInvalidArgument)
	require.NoError(t, enterprise.AddTeamMember(ctx, admin, ent.ID, team.ID, orgOwner.Name))
	require.ErrorIs(t, enterprise.AddTeamMember(ctx, admin, ent.ID, team.ID, orgOwner.Name), util.ErrAlreadyExist)

	opts := enterprise.GrantOptions{EnterpriseID: ent.ID, TeamID: team.ID, Repository: "org3/repo3", Mode: perm.AccessModeAdmin}
	require.ErrorIs(t, enterprise.GrantRepository(ctx, admin, opts), util.ErrInvalidArgument)
	opts.Mode = perm.AccessModeWrite
	require.ErrorIs(t, enterprise.GrantRepository(ctx, manager, opts), util.ErrNotExist)
	require.NoError(t, enterprise.GrantRepository(ctx, admin, opts))
	opts.Repository, opts.Mode = "org6/manual", perm.AccessModeRead
	require.NoError(t, enterprise.GrantRepository(ctx, admin, opts))
	opts.Repository = "user2/repo1"
	require.ErrorIs(t, enterprise.GrantRepository(ctx, admin, opts), util.ErrNotExist)
	// A manager may be able to read a grant's repository without administering it.
	limited, n, err := enterprise.VisibleGrants(ctx, manager, ent, team.ID, page)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.Len(t, limited, 1)
	assert.False(t, limited[0].CanRevoke)
	filtered, totalFiltered, err := enterprise.VisibleGrants(ctx, manager, ent, team.ID, page, enterprise_model.AccessFilter{Keyword: "org6/manual"})
	require.NoError(t, err)
	assert.Zero(t, totalFiltered)
	assert.Empty(t, filtered)
	require.ErrorIs(t, enterprise.RevokeRepositoryGrant(ctx, manager, ent.ID, team.ID, limited[0].ID), util.ErrNotExist)
	canManage, err := enterprise.CanManageTeamGrants(ctx, manager, ent.ID, team.ID)
	require.NoError(t, err)
	assert.False(t, canManage)
	require.ErrorIs(t, enterprise.DeleteTeam(ctx, manager, ent.ID, team.ID), util.ErrPermissionDenied)
	_, _, err = enterprise.VisibleGrants(ctx, guest, ent, team.ID, page)
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	visible, total, err := enterprise.VisibleGrants(ctx, member, ent, team.ID, page)
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, visible)
	require.ErrorIs(t, enterprise.AddTeamMember(ctx, manager, ent.ID, team.ID, manager.Name), util.ErrPermissionDenied)
	require.NoError(t, enterprise.AddTeamMember(ctx, admin, ent.ID, team.ID, member.Name))
	sizes, err := enterprise_model.TeamMemberCounts(ctx, ent.ID, []int64{team.ID})
	require.NoError(t, err)
	assert.EqualValues(t, 2, sizes[team.ID])
	members, count, err := enterprise_model.SearchMembers(ctx, ent.ID, team.ID, member.Name, page)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.Len(t, members, 1)
	assert.Equal(t, member.ID, members[0].UserID)
	visible, total, err = enterprise.VisibleGrants(ctx, member, ent, team.ID, page)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Len(t, visible, 2)
	mode, err := enterprise_model.RepoGrantMode(ctx, second.ID, 6, member.ID)
	require.NoError(t, err)
	assert.Equal(t, perm.AccessModeRead, mode)
	permission, err := access_model.GetDoerRepoPermission(ctx, repo, member)
	require.NoError(t, err)
	assert.Equal(t, perm.AccessModeWrite, permission.AccessMode)

	preview, err := enterprise.PreviewMemberRemoval(ctx, admin, ent, orgOwner.ID, page)
	require.NoError(t, err)
	require.Len(t, preview.Teams, 1)
	assert.EqualValues(t, 2, preview.TeamGrants)
	assert.EqualValues(t, 1, preview.DirectGrants)
	assert.EqualValues(t, 1, preview.OrganizationMemberships)
	assert.EqualValues(t, 2, preview.VisibleRepositories)
	assert.Len(t, preview.Access, 3)
	_, err = enterprise.PreviewMemberRemoval(ctx, member, ent, orgOwner.ID, page)
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	// Removing a member drops inherited rights even if the manager cannot
	// directly revoke the repository grants themselves.
	require.NoError(t, enterprise.RemoveMember(ctx, manager, ent.ID, orgOwner.ID))
	unittest.AssertExistsAndLoadBean(t, &repo_model.Collaboration{RepoID: repo.ID, UserID: orgOwner.ID})
	require.NoError(t, enterprise.AddMember(ctx, admin, ent.ID, orgOwner.ID, "member"))
	mode, err = enterprise_model.RepoGrantMode(ctx, second.ID, 6, orgOwner.ID)
	require.NoError(t, err)
	assert.Equal(t, perm.AccessModeNone, mode)
	require.NoError(t, enterprise.RemoveTeamMember(ctx, admin, ent.ID, team.ID, member.ID))
	permission, err = access_model.GetDoerRepoPermission(ctx, repo, member)
	require.NoError(t, err)
	assert.Equal(t, perm.AccessModeNone, permission.AccessMode)
	require.NoError(t, enterprise.AddTeamMember(ctx, admin, ent.ID, team.ID, member.Name))
	one := unittest.AssertExistsAndLoadBean(t, &enterprise_model.Grant{RepoID: repo.ID, TeamID: team.ID})
	require.ErrorIs(t, enterprise.RevokeRepositoryGrant(ctx, admin, ent.ID, 0, one.ID), util.ErrNotExist)
	require.NoError(t, enterprise.RevokeRepositoryGrant(ctx, admin, ent.ID, team.ID, one.ID))
	mode, err = enterprise_model.RepoGrantMode(ctx, repo.ID, 3, member.ID)
	require.NoError(t, err)
	assert.Equal(t, perm.AccessModeNone, mode)
	require.NoError(t, enterprise.DeleteTeam(ctx, admin, ent.ID, team.ID))
	unittest.AssertNotExistsBean(t, &enterprise_model.TeamUser{TeamID: team.ID})
	unittest.AssertNotExistsBean(t, &enterprise_model.Grant{TeamID: team.ID})
}

func TestEnterpriseExternalGrant(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	manager := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
	orgOwner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	guest := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 8})
	ent := &enterprise_model.Enterprise{Slug: "outsiders", Name: "Outsiders"}
	require.NoError(t, enterprise.Create(ctx, admin, ent))
	require.NoError(t, enterprise.AddMember(ctx, admin, ent.ID, manager.ID, "admin"))
	require.NoError(t, enterprise.AddMember(ctx, admin, ent.ID, orgOwner.ID, "admin"))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: 3}))
	opts := enterprise.GrantOptions{
		EnterpriseID: ent.ID, Username: guest.Name, Repository: "org3/repo3",
		Mode: perm.AccessModeRead, ExpiresUnix: timeutil.TimeStampNow().AddDuration(-time.Hour),
	}
	require.ErrorIs(t, enterprise.GrantRepository(ctx, admin, opts), util.ErrInvalidArgument)
	opts.ExpiresUnix = timeutil.TimeStampNow().AddDuration(time.Hour)
	require.NoError(t, enterprise.GrantRepository(ctx, admin, opts))
	page := db.ListOptions{Page: 1, PageSize: 10}
	grants, count, err := enterprise.VisibleGrants(ctx, admin, ent, 0, page)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.Len(t, grants, 1)
	assert.Equal(t, guest.ID, grants[0].User.ID)
	assert.True(t, grants[0].CanRevoke)
	limited, _, err := enterprise.VisibleGrants(ctx, manager, ent, 0, page)
	require.NoError(t, err)
	require.Len(t, limited, 1)
	assert.False(t, limited[0].CanRevoke)
	require.ErrorIs(t, enterprise.RevokeRepositoryGrant(ctx, manager, ent.ID, 0, grants[0].ID), util.ErrNotExist)
	allowed, _, err := enterprise.VisibleGrants(ctx, orgOwner, ent, 0, page)
	require.NoError(t, err)
	require.Len(t, allowed, 1)
	assert.True(t, allowed[0].CanRevoke)
	repo := grants[0].Repository
	permission, err := access_model.GetDoerRepoPermission(ctx, repo, guest)
	require.NoError(t, err)
	assert.Equal(t, perm.AccessModeRead, permission.AccessMode)
	assert.False(t, grants[0].Expired())
	temporary := enterprise_model.AccessFilter{Keyword: "USER8", Status: "expiring"}
	_, count, err = enterprise.VisibleGrants(ctx, admin, ent, 0, page, temporary)
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)
	defer timeutil.MockSet(time.Unix(int64(opts.ExpiresUnix), 0))()
	assert.True(t, grants[0].Expired())
	_, count, err = enterprise.VisibleGrants(ctx, admin, ent, 0, page, temporary)
	require.NoError(t, err)
	assert.Zero(t, count)
	permission, err = access_model.GetDoerRepoPermission(ctx, repo, guest)
	require.NoError(t, err)
	assert.Equal(t, perm.AccessModeNone, permission.AccessMode)
	opts.ExpiresUnix = 0
	require.NoError(t, enterprise.GrantRepository(ctx, admin, opts))
	policy := &enterprise_model.SecurityPolicy{EnterpriseID: ent.ID, BlockExternalCollaborators: true}
	require.NoError(t, enterprise_model.SaveSecurityPolicy(ctx, policy))
	require.ErrorIs(t, enterprise.GrantRepository(ctx, admin, opts), util.ErrPermissionDenied)
	permission, err = access_model.GetDoerRepoPermission(ctx, repo, guest)
	require.NoError(t, err)
	assert.Equal(t, perm.AccessModeNone, permission.AccessMode)
	require.NoError(t, enterprise.RevokeRepositoryGrant(ctx, orgOwner, ent.ID, 0, grants[0].ID))
	unittest.AssertNotExistsBean(t, &enterprise_model.Grant{UserID: guest.ID})
}

func TestEnterpriseGrantCleanup(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	guest := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 8})
	ent := &enterprise_model.Enterprise{Slug: "cleanup", Name: "Cleanup"}
	require.NoError(t, enterprise.Create(ctx, admin, ent))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: 3}))
	repo := &repo_model.Repository{OwnerID: 3, OwnerName: "org3", Name: "retire", LowerName: "retire", IsPrivate: true}
	require.NoError(t, db.Insert(ctx, repo))
	for _, username := range []string{guest.Name, "user10"} {
		require.NoError(t, enterprise.GrantRepository(ctx, admin, enterprise.GrantOptions{
			EnterpriseID: ent.ID, Username: username, Repository: "org3/retire", Mode: perm.AccessModeRead,
		}))
	}
	require.NoError(t, enterprise.InviteMembers(ctx, admin, ent.ID, guest.Name, "member"))
	require.NoError(t, user_service.DeleteUser(ctx, guest, false))
	unittest.AssertNotExistsBean(t, &enterprise_model.Invite{UserID: guest.ID})
	unittest.AssertNotExistsBean(t, &enterprise_model.Grant{UserID: guest.ID})
	unittest.AssertExistsAndLoadBean(t, &enterprise_model.Grant{RepoID: repo.ID, UserID: 10})
	require.NoError(t, repo_service.DeleteRepositoryDirectly(ctx, repo.ID))
	unittest.AssertNotExistsBean(t, &enterprise_model.Grant{RepoID: repo.ID})
}
