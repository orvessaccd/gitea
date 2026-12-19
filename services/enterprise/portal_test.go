// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"testing"
	"time"

	activities_model "gitea.dev/models/activities"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/perm"
	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	secret_model "gitea.dev/models/secret"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	"gitea.dev/services/enterprise"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterprisePortalVisibility(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	manager := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 24})
	orgMember := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 5})
	other := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
	ent := &enterprise_model.Enterprise{Slug: "studio", Name: "软件研发", TimeZone: "UTC"}
	require.NoError(t, db.Insert(ctx, ent))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Enterprise{Slug: "other", Name: "软件研发"}))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Member{
		EnterpriseID: ent.ID, UserID: manager.ID, Role: enterprise_model.RoleAdmin,
	}))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Member{
		EnterpriseID: ent.ID, UserID: orgMember.ID, Role: enterprise_model.RoleMember,
	}))
	// Inactive and login-prohibited accounts retain their membership records.
	for _, userID := range []int64{9, 37} {
		require.NoError(t, db.Insert(ctx, &enterprise_model.Member{
			EnterpriseID: ent.ID, UserID: userID, Role: enterprise_model.RoleMember,
		}))
	}
	active, err := enterprise.CountActiveMembers(ctx, ent.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), active)
	page := db.ListOptions{Page: 1, PageSize: 1}
	entries, count, err := enterprise.PortalEnterprises(ctx, manager, "研发", page)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, int64(1), count)
	assert.Equal(t, ent.ID, entries[0].ID)
	entries, count, err = enterprise.PortalEnterprises(ctx, admin, "研发", page)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, int64(2), count)

	for _, orgID := range []int64{3, 23} {
		require.NoError(t, db.Insert(ctx, &enterprise_model.Org{OrgID: orgID, EnterpriseID: ent.ID}))
	}
	org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	org.Visibility = structs.VisibleTypeInternal
	require.NoError(t, user_model.UpdateUserCols(ctx, org, "visibility"))
	// An enterprise admin is not automatically a member of either organization.
	visible, count, err := enterprise.PortalOrganizations(ctx, manager, ent, "", "", page)
	require.NoError(t, err)
	require.Len(t, visible, 1)
	assert.Equal(t, int64(1), count)
	assert.Equal(t, ent.Link()+"/orgs/org3", visible[0].HomeLink())
	_, count, err = enterprise.PortalOrganizations(ctx, manager, ent, "org", "private", page)
	require.NoError(t, err)
	assert.Zero(t, count)
	visible, count, err = enterprise.PortalOrganizations(ctx, orgMember, ent, "org", "private", page)
	require.NoError(t, err)
	require.Len(t, visible, 1)
	assert.Equal(t, int64(1), count)
	assert.Equal(t, ent.Link()+"/orgs/privated_org", visible[0].HomeLink())
	_, count, err = enterprise.PortalOrganizations(ctx, manager, ent, "ORG", "internal", page)
	require.NoError(t, err)
	assert.Equal(t, int64(1), count)
	repos, count, err := enterprise.PortalRepositories(ctx, manager, ent, repo_model.SearchRepoOptions{
		ListOptions: page, OrderBy: db.SearchOrderByRecentUpdated + ", id DESC",
	})
	require.NoError(t, err)
	require.Len(t, repos, 1)
	assert.Equal(t, int64(1), count)
	assert.Equal(t, ent.Link()+"/orgs/org3/repo21", repos[0].Link())
	total, err := enterprise.CountPortalRepositories(ctx, manager, ent.ID)
	require.NoError(t, err)
	assert.Equal(t, count, total)
	directory, err := enterprise.PortalDirectory(ctx, manager, []*enterprise_model.Enterprise{ent})
	require.NoError(t, err)
	require.Len(t, directory, 1)
	assert.Equal(t, enterprise_model.RoleAdmin, directory[0].Role)
	assert.True(t, directory[0].CanManage)
	assert.Equal(t, int64(1), directory[0].OrgCount)
	assert.Equal(t, total, directory[0].RepoCount)
	assert.Equal(t, active, directory[0].MemberCount)
	_, count, err = enterprise.PortalRepositories(ctx, manager, ent, repo_model.SearchRepoOptions{ListOptions: page, Keyword: "repo3"})
	require.NoError(t, err)
	assert.Zero(t, count)

	now := timeutil.TimeStampNow()
	require.NoError(t, db.Insert(ctx, &enterprise_model.Invite{EnterpriseID: ent.ID, UserID: 4, ExpiresUnix: now.AddDuration(time.Hour)}))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Invite{EnterpriseID: ent.ID, UserID: 2, ExpiresUnix: now.AddDuration(-time.Hour)}))
	for _, repoID := range []int64{32, 3} {
		require.NoError(t, db.Insert(ctx, &enterprise_model.Grant{
			EnterpriseID: ent.ID, OrgID: 3, RepoID: repoID, UserID: 10,
			AccessMode: perm.AccessModeRead, ExpiresUnix: now.AddDuration(time.Hour),
		}))
	}
	require.NoError(t, enterprise_model.LogResult(ctx, ent.ID, 4, "enterprise.access", "owner", "denied"))
	notices, err := enterprise.GetPortalNotices(ctx, manager, ent.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), notices.ExpiringGrants)
	assert.Equal(t, int64(1), notices.ExpiringInvites)
	assert.Equal(t, int64(1), notices.DeniedRequests)
	_, err = enterprise.GetPortalNotices(ctx, other, ent.ID)
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	require.NoError(t, db.Insert(ctx, &enterprise_model.SecurityPolicy{EnterpriseID: ent.ID, AllowedNetworks: "192.0.2.0/24"}))
	_, count, err = enterprise.PortalEnterprises(ctx, manager, "", page)
	require.NoError(t, err)
	assert.Zero(t, count)
	_, count, err = enterprise.PortalOrganizations(ctx, manager, ent, "", "", page)
	require.NoError(t, err)
	assert.Zero(t, count)
	_, count, err = enterprise.PortalRepositories(ctx, manager, ent, repo_model.SearchRepoOptions{ListOptions: page})
	require.NoError(t, err)
	assert.Zero(t, count)
}

func TestEnterprisePortalActivity(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	viewer := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 24})
	ent := &enterprise_model.Enterprise{Slug: "studio", Name: "Studio"}
	require.NoError(t, db.Insert(ctx, ent))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{OrgID: 3, EnterpriseID: ent.ID}))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Member{
		EnterpriseID: ent.ID, UserID: viewer.ID, Role: enterprise_model.RoleMember,
	}))
	org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	org.Visibility = structs.VisibleTypeInternal
	require.NoError(t, user_model.UpdateUserCols(ctx, org, "visibility"))
	hidden := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
	hidden.KeepActivityPrivate = true
	require.NoError(t, user_model.UpdateUserCols(ctx, hidden, "keep_activity_private"))
	for _, action := range []*activities_model.Action{
		{RepoID: 32, UserID: 2, ActUserID: 2, OpType: activities_model.ActionCreateIssue, Content: "1|Visible issue"},
		{RepoID: 32, UserID: 3, ActUserID: 2, OpType: activities_model.ActionCreateIssue, Content: "1|Subscriber copy"},
		{RepoID: 32, UserID: 2, ActUserID: 2, OpType: activities_model.ActionCommitRepo, RefName: "refs/heads/main"},
		{RepoID: 32, UserID: 4, ActUserID: 4, OpType: activities_model.ActionCreateIssue, Content: "2|Private activity"},
		{RepoID: 3, UserID: 2, ActUserID: 2, OpType: activities_model.ActionCreateIssue, Content: "1|Private repository"},
		{RepoID: 32, UserID: 2, ActUserID: 2, OpType: activities_model.ActionCreateIssue, Content: "3|Deleted", IsDeleted: true},
		{RepoID: 1, UserID: 2, ActUserID: 2, OpType: activities_model.ActionCreateIssue, Content: "1|Other organization"},
		{RepoID: 32, UserID: 2, ActUserID: 2, OpType: activities_model.ActionCreatePullRequest, Content: "4|Disabled unit"},
	} {
		require.NoError(t, db.Insert(ctx, action))
	}
	actions, err := enterprise.PortalActivity(ctx, viewer, ent)
	require.NoError(t, err)
	require.Len(t, actions, 2)
	assert.Equal(t, activities_model.ActionCommitRepo, actions[0].OpType)
	assert.Equal(t, "1|Visible issue", actions[1].Content)
	assert.Equal(t, "user2", actions[0].ActUser.Name)
	assert.Equal(t, ent.Link()+"/orgs/org3/repo21", actions[0].Repo.Link())
	assert.Equal(t, ent.Link()+"/orgs/org3/repo21", actions[0].GetRepoLink(ctx))
	require.NoError(t, db.Insert(ctx, &enterprise_model.SecurityPolicy{EnterpriseID: ent.ID, AllowedNetworks: "192.0.2.0/24"}))
	actions, err = enterprise.PortalActivity(ctx, viewer, ent)
	require.NoError(t, err)
	assert.Empty(t, actions)
}

func TestEnterprisePortalTransfers(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	writer := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
	recipient := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 5})
	target := &enterprise_model.Enterprise{Slug: "recipient", Name: "Recipient", TimeZone: "UTC"}
	require.NoError(t, db.Insert(ctx, target))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Member{
		EnterpriseID: target.ID, UserID: recipient.ID, Role: enterprise_model.RoleOwner,
	}))
	_, err := db.GetEngine(ctx).Where("owner_id = ?", 3).Cols("size").Update(&repo_model.Repository{Size: 200})
	require.NoError(t, err)
	require.NoError(t, db.Insert(ctx, &secret_model.Secret{OwnerID: 3, Name: "ORGANIZATION_SECRET"}))
	require.NoError(t, db.Insert(ctx, &secret_model.Secret{RepoID: 3, Name: "REPOSITORY_SECRET"}))
	require.NoError(t, db.Insert(ctx, &secret_model.Secret{RepoID: 1, Name: "OTHER_SECRET"}))
	require.NoError(t, quota.SetPolicy(ctx, admin.ID, quota.Policy{
		EnterpriseID: target.ID, Resource: "organizations", Mode: "hard", Limit: 0,
	}, "block new organizations"))

	_, err = enterprise.PreviewTransfer(ctx, recipient, 3, target.ID)
	require.ErrorIs(t, err, util.ErrNotExist)
	preview, err := enterprise.PreviewTransfer(ctx, owner, 3, target.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(3), preview.Members)
	assert.Equal(t, int64(3), preview.Repositories)
	assert.Equal(t, int64(600), preview.StorageBytes)
	assert.Equal(t, int64(1), preview.Collaborators)
	assert.Equal(t, int64(2), preview.Secrets)
	assert.False(t, preview.TargetOverQuota, "the source cannot inspect the receiving account")
	request, err := enterprise.RequestTransfer(ctx, owner, 3, target.ID, preview.FromID)
	require.NoError(t, err)
	pending, err := enterprise.PendingPortalTransfer(ctx, recipient, 3, target.ID)
	require.NoError(t, err)
	require.NotNil(t, pending)
	assert.Equal(t, request.ID, pending.ID)
	pending, err = enterprise.PendingPortalTransfer(ctx, writer, 3, target.ID)
	require.NoError(t, err)
	assert.Nil(t, pending)
	preview, err = enterprise.PreviewTransfer(ctx, recipient, 3, target.ID)
	require.NoError(t, err)
	assert.True(t, preview.TargetOverQuota)
	_, err = enterprise.PreviewTransfer(ctx, writer, 3, target.ID)
	require.Error(t, err)
	_, err = enterprise.GetPortalTransfer(ctx, writer, request.ID)
	require.ErrorIs(t, err, util.ErrNotExist)
	source, err := enterprise.GetPortalTransfer(ctx, owner, request.ID)
	require.NoError(t, err)
	assert.True(t, source.CanRequest)
	assert.False(t, source.CanDecide)
	destination, err := enterprise.GetPortalTransfer(ctx, recipient, request.ID)
	require.NoError(t, err)
	assert.False(t, destination.CanRequest)
	assert.True(t, destination.CanDecide)
	page := db.ListOptions{Page: 1, PageSize: 10}
	for _, actor := range []*user_model.User{admin, owner, recipient} {
		count, err := enterprise.CountPortalTransfers(ctx, actor, target.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(1), count)
		entries, count, err := enterprise.PortalTransfers(ctx, actor, false, page)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, int64(1), count)
		parties, err := enterprise.PortalTransferNames(ctx, entries)
		require.NoError(t, err)
		assert.Equal(t, "org3", parties.OrgNames[3])
		assert.Equal(t, target.Slug, parties.Slugs[target.ID])
		assert.False(t, parties.Suspended(request))
	}
	count, err := enterprise.CountPortalTransfers(ctx, writer, 0)
	require.NoError(t, err)
	assert.Zero(t, count)
	require.NoError(t, enterprise.SetSuspended(ctx, admin, target.ID, true))
	parties, err := enterprise.PortalTransferNames(ctx, []*enterprise_model.Transfer{request})
	require.NoError(t, err)
	assert.True(t, parties.Suspended(request))
	require.Error(t, enterprise.DecideTransfer(ctx, recipient, request.ID, true))
	require.NoError(t, enterprise.CancelTransfer(ctx, owner, request.ID))
	count, err = enterprise.CountPortalTransfers(ctx, recipient, 0)
	require.NoError(t, err)
	assert.Zero(t, count)
	history, count, err := enterprise.PortalTransfers(ctx, recipient, true, page)
	require.NoError(t, err)
	require.Len(t, history, 1)
	assert.Equal(t, int64(1), count)
	assert.Equal(t, enterprise_model.TransferCancelled, history[0].Status)
	_, err = enterprise.PreviewTransfer(ctx, recipient, 3, target.ID)
	require.ErrorIs(t, err, util.ErrNotExist)
}
