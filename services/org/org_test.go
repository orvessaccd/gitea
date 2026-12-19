// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org

import (
	"context"
	"testing"

	actions_model "gitea.dev/models/actions"
	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	issues_model "gitea.dev/models/issues"
	"gitea.dev/models/organization"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/reqctx"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/test"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web/middleware"
	"gitea.dev/services/audit"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	unittest.MainTest(m)
}

func TestEnterpriseVisibilityAudit(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.Audit.RecordOutput, setting.AuditRecordOutputDisabled)()
	ctx := reqctx.NewRequestContextForTest(t)
	actor := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 5})
	ctx.GetData()[middleware.ContextDataKeySignedUser] = actor
	org := unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: 6})
	require.ErrorIs(t, ChangeOrganizationVisibility(ctx, org, structs.VisibleTypeInternal), util.ErrInvalidArgument)
	assert.Equal(t, structs.VisibleTypePublic, org.Visibility)
	ent := &enterprise_model.Enterprise{Slug: "audit-scope", Name: "Audit scope", CreatorID: actor.ID}
	require.NoError(t, db.Insert(ctx, ent))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: org.ID}))

	// The API wraps the same service used on the settings page in an outer transaction.
	stale := *org
	require.NoError(t, db.WithTx(ctx, func(tx context.Context) error {
		return ChangeOrganizationVisibility(tx, org, structs.VisibleTypeInternal)
	}))
	require.ErrorIs(t, ChangeOrganizationVisibility(ctx, &stale, structs.VisibleTypePrivate), util.ErrInvalidArgument)
	require.NoError(t, ChangeOrganizationVisibility(ctx, org, structs.VisibleTypeInternal))
	require.ErrorIs(t, db.WithTx(ctx, func(tx context.Context) error {
		pending := *org
		if err := ChangeOrganizationVisibility(tx, &pending, structs.VisibleTypeLimited); err != nil {
			return err
		}
		return context.Canceled
	}), context.Canceled)
	unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: org.ID, Visibility: structs.VisibleTypeInternal})
	filter := enterprise_model.AuditFilter{Action: "org.visibility"}
	rows, count, err := enterprise_model.ListAudit(ctx, ent.ID, filter)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.Len(t, rows, 1)
	assert.Equal(t, actor.ID, rows[0].ActorID)
	assert.Equal(t, "org=6 old_visibility=public new_visibility=internal", rows[0].Detail)

	setting.Audit.RecordOutput = setting.AuditRecordOutputDatabase
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	require.NoError(t, ChangeOrganizationVisibility(audit.WithDoer(ctx, admin), org, structs.VisibleTypePrivate))
	filter.ActorID = admin.ID
	rows, count, err = enterprise_model.ListAudit(ctx, ent.ID, filter)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.Len(t, rows, 1)
	assert.Equal(t, "org=6 old_visibility=internal new_visibility=private", rows[0].Detail)
}

func TestOrg(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())

	t.Run("UpdateOrgEmailAddress", func(t *testing.T) {
		org := unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: 3})
		originalEmail := org.Email

		require.NoError(t, UpdateOrgEmailAddress(t.Context(), org, nil))
		unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: 3, Email: originalEmail})

		newEmail := "contact@org3.example.com"
		require.NoError(t, UpdateOrgEmailAddress(t.Context(), org, &newEmail))
		unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: 3, Email: newEmail})

		invalidEmail := "invalid email"
		err := UpdateOrgEmailAddress(t.Context(), org, &invalidEmail)
		require.ErrorIs(t, err, util.ErrInvalidArgument)
		unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: 3, Email: newEmail})

		require.NoError(t, UpdateOrgEmailAddress(t.Context(), org, new("")))
		org = unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: 3, Email: ""})
		assert.Empty(t, org.Email)
	})

	t.Run("DeleteOrganization", func(t *testing.T) {
		require.NoError(t, db.Insert(t.Context(), &issues_model.Review{Type: issues_model.ReviewTypeRequest, IssueID: 20, ReviewerTeamID: 3}))

		org := unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: 6})
		group, err := actions_model.CreateRunnerGroup(t.Context(), org.ID, "gpu")
		require.NoError(t, err)
		require.NoError(t, db.Insert(t.Context(), &actions_model.ActionRunnerAccess{GroupID: group.ID, RepoID: 1}))

		app, err := auth_model.CreateOAuth2Application(t.Context(), auth_model.CreateOAuth2ApplicationOptions{Name: "org-app", UserID: org.ID})
		require.NoError(t, err)
		grant, err := app.CreateGrant(t.Context(), 4, "")
		require.NoError(t, err)

		assert.NoError(t, DeleteOrganization(t.Context(), org, false))
		unittest.AssertNotExistsBean(t, &actions_model.ActionRunnerGroup{ID: group.ID})
		unittest.AssertNotExistsBean(t, &actions_model.ActionRunnerAccess{GroupID: group.ID})
		unittest.AssertNotExistsBean(t, &organization.Organization{ID: 6})
		unittest.AssertNotExistsBean(t, &organization.OrgUser{OrgID: 6})
		unittest.AssertNotExistsBean(t, &organization.Team{OrgID: 6})
		unittest.AssertNotExistsBean(t, &auth_model.OAuth2Grant{ID: grant.ID})
		unittest.AssertNotExistsBean(t, &issues_model.Review{Type: issues_model.ReviewTypeRequest, ReviewerTeamID: 3})
		unittest.AssertExistsAndLoadBean(t, &issues_model.Review{Type: issues_model.ReviewTypeRequest, IssueID: 20, ReviewerTeamID: 5})

		org = unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: 3})
		err = DeleteOrganization(t.Context(), org, false)
		assert.Error(t, err)
		assert.True(t, repo_model.IsErrUserOwnRepos(err))

		user := unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: 5})
		assert.Error(t, DeleteOrganization(t.Context(), user, false))
		unittest.CheckConsistencyFor(t, &user_model.User{}, &organization.Team{})
	})

	t.Run("ChangeVisibilityWithUserFork", func(t *testing.T) {
		// org 19 has a repository 27 which has a forked repository 29 by user 20
		org := unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: 19})
		require.NoError(t, ChangeOrganizationVisibility(t.Context(), org, structs.VisibleTypePrivate))
		unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: org.ID, Visibility: structs.VisibleTypePrivate})
	})

	t.Run("ChangeVisibilityClearsWatchesAndStars", func(t *testing.T) {
		// org3 is a public organization owning the public repo32
		org := unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: 3})
		require.Equal(t, structs.VisibleTypePublic, org.Visibility)
		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 32, OwnerID: org.ID})

		// an outside user watches and stars the repo while the org is still visible
		watcher := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
		require.NoError(t, repo_model.WatchRepoAuto(t.Context(), watcher, repo, true))
		require.NoError(t, repo_model.StarRepo(t.Context(), watcher, repo, true))
		unittest.AssertExistsAndLoadBean(t, &repo_model.Watch{UserID: watcher.ID, RepoID: repo.ID})

		require.NoError(t, ChangeOrganizationVisibility(t.Context(), org, structs.VisibleTypePrivate))

		// making the org private must drop watches, not only stars, from users who can no longer see it
		unittest.AssertNotExistsBean(t, &repo_model.Watch{UserID: watcher.ID, RepoID: repo.ID})
		unittest.AssertNotExistsBean(t, &repo_model.Star{UID: watcher.ID, RepoID: repo.ID})
	})
}
