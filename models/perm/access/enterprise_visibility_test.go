// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package access_test

import (
	"slices"
	"testing"

	activities_model "gitea.dev/models/activities"
	"gitea.dev/models/auth"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	issues_model "gitea.dev/models/issues"
	"gitea.dev/models/organization"
	"gitea.dev/models/perm"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/structs"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseOrganizationVisibility(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	org := unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: 3})
	shared := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 32})
	private := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})
	member := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 5})
	other := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 8})
	collaborator := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 10})
	a := &enterprise_model.Enterprise{Slug: "company-a", Name: "Company A"}
	b := &enterprise_model.Enterprise{Slug: "company-b", Name: "Company B"}
	require.NoError(t, db.Insert(ctx, a, b))
	require.NoError(t, db.Insert(ctx,
		&enterprise_model.Org{EnterpriseID: a.ID, OrgID: org.ID},
		&enterprise_model.Member{EnterpriseID: a.ID, UserID: member.ID, Role: enterprise_model.RoleAdmin},
		&enterprise_model.Member{EnterpriseID: b.ID, UserID: other.ID, Role: enterprise_model.RoleOwner},
	))
	org.Visibility = structs.VisibleTypeInternal
	require.NoError(t, user_model.UpdateUserColsNoAutoTime(ctx, org.AsUser(), "visibility"))
	for _, id := range []int64{shared.ID, private.ID} {
		require.NoError(t, repo_model.UpdateRepoUnitPublicAccess(ctx, &repo_model.RepoUnit{
			RepoID: id, Type: unit.TypeIssues, AnonymousAccessMode: perm.AccessModeRead, EveryoneAccessMode: perm.AccessModeRead,
		}))
	}

	check := func(actor *user_model.User, visible, sharedRead, privateRead bool) {
		t.Helper()
		assert.Equal(t, visible, organization.HasOrgOrUserVisible(ctx, org.AsUser(), actor))
		assert.Equal(t, visible, user_model.IsUserVisibleToViewer(ctx, org.AsUser(), actor))
		_, count, err := user_model.SearchUsers(ctx, user_model.SearchUserOptions{
			Actor: actor, UID: org.ID, Types: []user_model.UserType{user_model.UserTypeOrganization},
		})
		require.NoError(t, err)
		assert.Equal(t, visible, count == 1)
		// The owner's public membership must not reveal an internal organization on their profile.
		orgs, err := db.Find[organization.Organization](ctx, organization.FindOrgOptions{
			UserID: 2, IncludeVisibility: structs.VisibleTypeLimited, VisibleTo: organization.OrgViewerCondition(ctx, actor),
		})
		require.NoError(t, err)
		assert.Equal(t, visible, slices.ContainsFunc(orgs, func(item *organization.Organization) bool { return item.ID == org.ID }))
		ids, err := repo_model.FindCodeSearchRepoIDs(ctx, actor, nil, []string{org.Name})
		require.NoError(t, err)
		issues, err := issues_model.GetReadableIssuesByIDs(ctx, []int64{16, 17}, actor)
		require.NoError(t, err)
		assert.Equal(t, sharedRead, len(issues) == 2)
		for repo, allowed := range map[*repo_model.Repository]bool{shared: sharedRead, private: privateRead} {
			p, err := access_model.GetDoerRepoPermission(ctx, repo, actor)
			require.NoError(t, err)
			assert.Equal(t, allowed, p.CanRead(unit.TypeCode), "repo %d", repo.ID)
			assert.Equal(t, allowed, p.CanRead(unit.TypeIssues), "issues in repo %d", repo.ID)
			assert.Equal(t, allowed, slices.Contains(ids, repo.ID), "code search for repo %d", repo.ID)
		}
	}
	check(nil, false, false, false)
	check(other, false, false, false)
	check(member, true, true, false)
	check(collaborator, false, true, false)
	publicOnly := *member
	publicOnly.ExtDoerData = user_model.NewTokenExtDoerData(user_model.CredentialAccessToken, 1, auth.AccessTokenScopePublicOnly)
	check(&publicOnly, false, false, false)

	notification := &activities_model.Notification{
		UserID: member.ID, RepoID: shared.ID, Source: activities_model.NotificationSourceIssue,
		Status: activities_model.NotificationStatusUnread,
	}
	require.NoError(t, db.Insert(ctx, notification))
	canRead, err := activities_model.CanReadNotification(ctx, notification.ID, member)
	require.NoError(t, err)
	assert.True(t, canRead)
	action := &activities_model.Action{UserID: member.ID, ActUserID: member.ID, RepoID: shared.ID, OpType: activities_model.ActionCreateIssue}
	require.NoError(t, db.Insert(ctx, action))
	checkFeed := func(want bool) {
		t.Helper()
		feeds, _, err := activities_model.GetFeeds(ctx, activities_model.GetFeedsOptions{
			Actor: member, RequestedUser: member, IncludePrivate: true,
		})
		require.NoError(t, err)
		assert.Equal(t, want, slices.ContainsFunc(feeds, func(item *activities_model.Action) bool { return item.ID == action.ID }))
	}
	checkFeed(true)

	grant := &enterprise_model.Grant{
		EnterpriseID: a.ID, UserID: other.ID, RepoID: private.ID, OrgID: org.ID, AccessMode: perm.AccessModeRead,
	}
	require.NoError(t, db.Insert(ctx, grant))
	check(other, false, false, true)
	_, err = db.GetEngine(ctx).ID(org.ID).Cols("enterprise_id").Update(&enterprise_model.Org{EnterpriseID: b.ID})
	require.NoError(t, err)
	check(member, false, false, false)
	check(other, true, true, false)
	canRead, err = activities_model.CanReadNotification(ctx, notification.ID, member)
	require.NoError(t, err)
	assert.False(t, canRead)
	checkFeed(false)
	require.NoError(t, db.DeleteBeans(ctx, &enterprise_model.Member{EnterpriseID: b.ID, UserID: other.ID}))
	check(other, false, false, false)

	org.Visibility = structs.VisibleTypePrivate
	require.NoError(t, user_model.UpdateUserColsNoAutoTime(ctx, org.AsUser(), "visibility"))
	shared.Owner, private.Owner = org.AsUser(), org.AsUser()
	check(nil, false, false, false)
	check(other, false, false, false)
	require.NoError(t, db.DeleteBeans(ctx, &enterprise_model.Org{OrgID: org.ID}))
	p, err := access_model.GetDoerRepoPermission(ctx, shared, nil)
	require.NoError(t, err)
	assert.True(t, p.CanRead(unit.TypeIssues), "a standalone private organization keeps configured public unit overrides")
}
