// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"testing"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	repo_model "gitea.dev/models/repo"
	secret_model "gitea.dev/models/secret"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"
	"gitea.dev/modules/util"
	enterprise_service "gitea.dev/services/enterprise"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseActionShares(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	member := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
	ent := &enterprise_model.Enterprise{Slug: "shared"}
	require.NoError(t, db.Insert(ctx, ent))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: 3}))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Member{EnterpriseID: ent.ID, UserID: member.ID, Role: enterprise_model.RoleMember}))
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})
	run := &actions_model.ActionRun{RepoID: repo.ID, Repo: repo, OwnerID: repo.OwnerID}
	task := &actions_model.ActionTask{Job: &actions_model.ActionRunJob{Run: run}, Token: "job-token"}
	share := enterprise_service.ActionInput{Kind: enterprise_model.ActionSecret, Name: "DEPLOY_KEY", Data: "initial", Targets: "org3/repo3"}
	_, err := enterprise_service.ChangeAction(ctx, member, ent.ID, 0, 0, "create", share)
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	save := func(id int64, op string, input enterprise_service.ActionInput) string {
		t.Helper()
		token, err := enterprise_service.ChangeAction(ctx, admin, ent.ID, id, 0, op, input)
		require.NoError(t, err)
		return token
	}
	share.Targets = "org3/repo3, user2/repo1"
	_, err = enterprise_service.ChangeAction(ctx, admin, ent.ID, 0, 0, "create", share)
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	unittest.AssertNotExistsBean(t, &enterprise_model.Action{EnterpriseID: ent.ID})
	share.Targets = "org3/repo3"
	save(0, "create", share)
	secret := unittest.AssertExistsAndLoadBean(t, &enterprise_model.Action{EnterpriseID: ent.ID, Name: share.Name})
	assert.NotContains(t, secret.Data, share.Data)
	check := func(want string) {
		t.Helper()
		secrets, err := secret_model.GetSecretsOfTask(ctx, task)
		require.NoError(t, err)
		assert.Equal(t, "job-token", secrets["GITEA_TOKEN"])
		assert.Equal(t, want, secrets["DEPLOY_KEY"])
	}
	check("initial")
	run.IsForkPullRequest = true
	check("")
	run.TriggerEvent = "pull_request_target"
	check("")
	run.IsForkPullRequest = false
	run.TriggerEvent = "push"
	repo.IsFork = true
	check("")
	repo.IsFork = false
	share.Data = "rotated"
	save(secret.ID, "rotate", share)
	check("rotated")
	save(secret.ID, "disable", share)
	check("")
	save(secret.ID, "enable", share)
	check("rotated")
	_, err = secret_model.InsertEncryptedSecret(ctx, actions_model.BelongingScopeRepo(repo.ID), share.Name, "override", "")
	require.NoError(t, err)
	check("override")
	_, err = enterprise_service.ChangeAction(ctx, admin, ent.ID+1, secret.ID, 0, "rotate", share)
	require.ErrorIs(t, err, util.ErrNotExist)
	save(0, "create", enterprise_service.ActionInput{Kind: enterprise_model.ActionVariable, Name: "REGION", Data: "shared", Targets: "org3"})
	vars, err := actions_model.GetVariablesOfRun(ctx, run)
	require.NoError(t, err)
	assert.Equal(t, "shared", vars["REGION"])
	_, err = actions_model.InsertVariable(ctx, actions_model.BelongingScopeOwner(3), "REGION", "local", "")
	require.NoError(t, err)
	vars, err = actions_model.GetVariablesOfRun(ctx, run)
	require.NoError(t, err)
	assert.Equal(t, "local", vars["REGION"])

	workflow := enterprise_service.ActionInput{Kind: enterprise_model.ActionWorkflow, Name: "org3/repo3", Targets: "org3/repo3"}
	_, err = enterprise_service.ChangeAction(ctx, admin, ent.ID, 0, 0, "create", workflow)
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	workflow.Name = "org3/repo21"
	save(0, "create", workflow)
	effective, err := actions_model.EffectiveWorkflowSourceForRepo(ctx, repo, 32)
	require.NoError(t, err)
	require.True(t, effective)
	other := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5})
	effective, err = actions_model.EffectiveWorkflowSourceForRepo(ctx, other, 32)
	require.NoError(t, err)
	assert.False(t, effective)
	require.NoError(t, enterprise_model.RemoveRepositoryActions(ctx, 32))
	effective, err = actions_model.EffectiveWorkflowSourceForRepo(ctx, repo, 32)
	require.NoError(t, err)
	assert.False(t, effective)

	group := enterprise_service.ActionInput{Kind: enterprise_model.ActionRunnerGroup, Name: "ci", Targets: "org3", MaxConcurrent: 2}
	save(0, "create", group)
	groups, _, err := enterprise_service.SharedActions(ctx, admin, ent.ID, enterprise_service.ActionListOptions{Kind: group.Kind})
	require.NoError(t, err)
	require.Len(t, groups, 1)
	registration := save(groups[0].ID, "rotate", group)
	assert.NotEmpty(t, registration)
	replacement := save(groups[0].ID, "rotate", group)
	assert.NotEqual(t, registration, replacement)
	previous, err := actions_model.GetRunnerToken(ctx, registration)
	require.NoError(t, err)
	assert.False(t, previous.IsActive)
	save(groups[0].ID, "disable", group)
	allowed, err := enterprise_model.RunnerRegistrationAllowed(ctx, previous.GroupID)
	require.NoError(t, err)
	assert.False(t, allowed)
	save(groups[0].ID, "delete", group)
	unittest.AssertNotExistsBean(t, &actions_model.ActionRunnerGroup{ID: previous.GroupID})
	audit, _, err := enterprise_model.ListAudit(ctx, ent.ID, enterprise_model.AuditFilter{})
	require.NoError(t, err)
	for _, entry := range audit {
		assert.NotContains(t, entry.Detail, "rotated")
		assert.NotContains(t, entry.Detail, registration)
	}
}

func TestEnterpriseActionCleanupWhenSiteDisabled(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.Actions.Enabled, true)()
	ctx := t.Context()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	outsider := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
	ent := &enterprise_model.Enterprise{Slug: "cleanup", Name: "Cleanup"}
	require.NoError(t, enterprise_service.Create(ctx, admin, ent))
	org := &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: 3}
	require.NoError(t, db.Insert(ctx, org))
	input := enterprise_service.ActionInput{Name: "SHARED", Data: "local", Targets: "org3"}
	for _, kind := range []string{enterprise_model.ActionSecret, enterprise_model.ActionVariable, enterprise_model.ActionRunnerGroup} {
		input.Kind = kind
		_, err := enterprise_service.ChangeAction(ctx, admin, ent.ID, 0, 0, "create", input)
		require.NoError(t, err)
	}
	group := unittest.AssertExistsAndLoadBean(t, &enterprise_model.Action{EnterpriseID: ent.ID, Kind: enterprise_model.ActionRunnerGroup})
	runner := &actions_model.ActionRunner{Name: "idle", GroupID: group.RefID, UUID: "cleanup-runner", TokenHash: "cleanup-token"}
	require.NoError(t, actions_model.CreateRunner(ctx, runner))
	setting.Actions.Enabled = false
	visible, err := enterprise_service.HasActionCleanup(ctx, outsider, ent.ID)
	require.NoError(t, err)
	assert.False(t, visible)
	_, err = enterprise_service.ChangeAction(ctx, outsider, ent.ID, group.ID, runner.ID, "runner_delete", input)
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	for _, op := range []string{"create", "enable", "disable", "rotate", "scope", "runner_enable", "runner_disable"} {
		id := group.ID
		if op == "create" {
			id = 0
		}
		token, err := enterprise_service.ChangeAction(ctx, admin, ent.ID, id, runner.ID, op, input)
		require.ErrorIs(t, err, util.ErrPermissionDenied, op)
		assert.Empty(t, token)
	}
	allowed, err := enterprise_model.RunnerRegistrationAllowed(ctx, group.RefID)
	require.NoError(t, err)
	assert.False(t, allowed)
	secrets, err := enterprise_model.EffectiveActions(ctx, enterprise_model.ActionSecret, org.OrgID, 3)
	require.NoError(t, err)
	assert.Empty(t, secrets)
	require.NoError(t, enterprise_model.RemoveOrgActions(ctx, ent.ID, org.OrgID))
	require.NoError(t, db.DeleteBeans(ctx, org))
	require.ErrorIs(t, enterprise_service.Dissolve(ctx, admin, ent.ID), util.ErrInvalidArgument)
	visible, err = enterprise_service.HasActionCleanup(ctx, admin, ent.ID)
	require.NoError(t, err)
	require.True(t, visible)
	_, err = enterprise_service.ChangeAction(ctx, admin, ent.ID, group.ID, runner.ID, "runner_delete", input)
	require.NoError(t, err)
	for _, kind := range []string{enterprise_model.ActionSecret, enterprise_model.ActionVariable, enterprise_model.ActionRunnerGroup} {
		shares, _, err := enterprise_service.SharedActions(ctx, admin, ent.ID, enterprise_service.ActionListOptions{Kind: kind})
		require.NoError(t, err)
		require.Len(t, shares, 1)
		_, err = enterprise_service.ChangeAction(ctx, admin, ent.ID, shares[0].ID, 0, "delete", enterprise_service.ActionInput{Kind: kind})
		require.NoError(t, err)
	}
	visible, err = enterprise_service.HasActionCleanup(ctx, admin, ent.ID)
	require.NoError(t, err)
	assert.False(t, visible)
	require.NoError(t, enterprise_service.Dissolve(ctx, admin, ent.ID))
}
