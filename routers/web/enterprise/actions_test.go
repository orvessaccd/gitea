// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"
	"gitea.dev/routers/web/enterprise"
	"gitea.dev/services/context"
	"gitea.dev/services/contexttest"
	enterprise_service "gitea.dev/services/enterprise"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseActionsCleanupPage(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.Actions.Enabled, false)()
	ent := &enterprise_model.Enterprise{Slug: "cleanup-page", Name: "Cleanup"}
	require.NoError(t, db.Insert(t.Context(), ent))
	share := &enterprise_model.Action{EnterpriseID: ent.ID, Kind: enterprise_model.ActionSecret, Name: "DEPLOY_KEY"}
	require.NoError(t, db.Insert(t.Context(), share))
	link := ent.Link() + "/actions"
	ctx, resp := contexttest.MockContext(t, link)
	contexttest.LoadUser(t, ctx, 1)
	ctx.SetPathParam("enterprise", ent.Slug)
	enterprise.Load(ctx)
	require.Equal(t, true, ctx.Data["HasEnterpriseActionCleanup"])
	enterprise.Actions(ctx)
	require.Equal(t, http.StatusOK, resp.Code)
	assert.Equal(t, true, ctx.Data["ActionsCleanup"])
	assert.Equal(t, "secret", ctx.Data["ActionKind"])
	assert.Equal(t, false, ctx.Data["CanConfigureActions"])
	assert.Len(t, ctx.Data["Shares"], 1)

	for _, op := range []string{"rotate", "create", "delete"} {
		ctx, resp = contexttest.MockContext(t, "POST "+link)
		contexttest.LoadUser(t, ctx, 1)
		ctx.SetPathParam("enterprise", ent.Slug)
		enterprise.Load(ctx)
		contexttest.MockRequestPostForm(ctx.Req, url.Values{"operation": {op}, "share_id": {strconv.FormatInt(share.ID, 10)}, "kind": {"secret"}, "value": {"invalid"}})
		enterprise.ActionsPost(ctx)
		if op == "delete" {
			require.Equal(t, http.StatusSeeOther, resp.Code)
			assert.Equal(t, ent.Link(), resp.Header().Get("Location"))
		} else {
			require.Equal(t, http.StatusNotFound, resp.Code)
		}
	}
	ctx, resp = contexttest.MockContext(t, link)
	contexttest.LoadUser(t, ctx, 1)
	ctx.SetPathParam("enterprise", ent.Slug)
	enterprise.Load(ctx)
	assert.NotEqual(t, true, ctx.Data["HasEnterpriseActionCleanup"])
	enterprise.Actions(ctx)
	assert.Equal(t, http.StatusNotFound, resp.Code)
}

func TestEnterpriseActionsPagination(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.Actions.Enabled, true)()
	defer test.MockVariableValue(&setting.UI.MembersPagingNum, 1)()
	ent := &enterprise_model.Enterprise{Slug: "actions-pages", Name: "Pages"}
	require.NoError(t, db.Insert(t.Context(), ent))
	require.NoError(t, db.Insert(t.Context(), &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: 3}))
	add := func(name string) *enterprise_model.Action {
		a := &enterprise_model.Action{EnterpriseID: ent.ID, Kind: enterprise_model.ActionSecret, Name: name}
		require.NoError(t, db.Insert(t.Context(), a))
		return a
	}
	hidden := add("A_KEY")
	require.NoError(t, db.Insert(t.Context(), &enterprise_model.ActionGrant{ActionID: hidden.ID, OrgID: 99}))
	for i := range db.DefaultMaxInSize {
		add(fmt.Sprintf("B_OTHER_%03d", i))
	}
	first, second := add("C_KEY"), add("D_KEY")
	require.NoError(t, db.Insert(t.Context(), &enterprise_model.ActionGrant{ActionID: second.ID, OrgID: 3}))
	require.NoError(t, db.Insert(t.Context(), &enterprise_model.ActionGrant{ActionID: second.ID, OrgID: 3, RepoID: 3}))
	base := ent.Link() + "/actions"
	load := func(query string) (*context.Context, enterprise_service.SharedAction) {
		t.Helper()
		ctx, resp := contexttest.MockContext(t, base+query)
		contexttest.LoadUser(t, ctx, 1)
		ctx.Data["Enterprise"] = ent
		enterprise.Actions(ctx)
		require.Equal(t, http.StatusOK, resp.Code)
		shares := ctx.Data["Shares"].([]enterprise_service.SharedAction)
		require.Len(t, shares, 1)
		return ctx, shares[0]
	}

	ctx, share := load("?kind=secret&q=key")
	assert.Equal(t, first.ID, share.ID)
	assert.True(t, ctx.Data["Page"].(*context.Pagination).Paginator.HasNext())
	ctx, share = load("?kind=secret&q=key&page=2")
	assert.Equal(t, second.ID, share.ID)
	assert.False(t, ctx.Data["Page"].(*context.Pagination).Paginator.HasNext())
	assert.Equal(t, []string{"org3"}, share.VisibleTargets)
	assert.Equal(t, []string{"org3", "org3/repo3"}, share.Targets)
	ctx, share = load(fmt.Sprintf("?kind=secret&q=key&list_page=2&view=targets&share=%d&page=2", second.ID))
	assert.Equal(t, []string{"org3/repo3"}, share.VisibleTargets)
	assert.Equal(t, base+"?kind=secret&page=2&q=key", ctx.Data["ActionParent"])

	group, err := actions_model.CreateRunnerGroup(t.Context(), 0, "pages-test")
	require.NoError(t, err)
	resource := &enterprise_model.Action{EnterpriseID: ent.ID, Kind: enterprise_model.ActionRunnerGroup, Name: group.Name, RefID: group.ID}
	require.NoError(t, db.Insert(t.Context(), resource))
	for _, name := range []string{"runner-a", "runner-b"} {
		require.NoError(t, db.Insert(t.Context(), &actions_model.ActionRunner{Name: name, GroupID: group.ID, UUID: name, TokenHash: name}))
	}
	ctx, share = load(fmt.Sprintf("?kind=runner_group&q=test&page=2&view=runners&share=%d", resource.ID))
	require.Len(t, share.Runners, 1)
	assert.EqualValues(t, 2, share.RunnerTotal)
	assert.Equal(t, "runner-b", share.Runners[0].Name)
	target := ctx.Data["ActionReturn"].(string)
	post, resp := contexttest.MockContext(t, "POST "+target)
	contexttest.LoadUser(t, post, 1)
	post.Data["Enterprise"] = ent
	contexttest.MockRequestPostForm(post.Req, url.Values{"kind": {"runner_group"}, "operation": {"runner_disable"},
		"share_id": {strconv.FormatInt(resource.ID, 10)}, "runner_id": {strconv.FormatInt(share.Runners[0].ID, 10)}})
	enterprise.ActionsPost(post)
	require.Equal(t, http.StatusSeeOther, resp.Code)
	assert.Equal(t, target, resp.Header().Get("Location"))
}

func TestEnterpriseActionQueueFilters(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.Actions.Enabled, true)()
	defer test.MockVariableValue(&setting.UI.User.RepoPagingNum, 1)()
	ent := &enterprise_model.Enterprise{Slug: "queue-pages", Name: "Queue"}
	require.NoError(t, db.Insert(t.Context(), ent))
	require.NoError(t, db.Insert(t.Context(), &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: 3}))
	for _, repoID := range []int64{1, 3, 5} {
		require.NoError(t, db.Insert(t.Context(), &actions_model.ActionRunJob{RepoID: repoID, Status: actions_model.StatusWaiting}))
	}
	base := ent.Link() + "/actions/queue"
	load := func(query string) *context.Context {
		t.Helper()
		ctx, resp := contexttest.MockContext(t, base+query)
		contexttest.LoadUser(t, ctx, 1)
		ctx.Data["Enterprise"] = ent
		enterprise.ActionsQueue(ctx)
		require.Equal(t, http.StatusOK, resp.Code)
		return ctx
	}
	ctx := load("?pick=owner")
	assert.EqualValues(t, 1, ctx.Data["Total"])
	ctx = load("?pick=repo&owner_id=3&queue_page=4&q=org3%2Frepo&status=waiting&page=2")
	repos := ctx.Data["QueueRepos"].([]*repo_model.Repository)
	require.Len(t, repos, 1)
	assert.Equal(t, "org3", repos[0].OwnerName)
	assert.Equal(t, base+"?owner_id=3&page=4&status=waiting", ctx.Data["QueueReturn"])
	assert.Contains(t, string(ctx.Data["Page"].(*context.Pagination).GetParams()), "q=org3%2Frepo")

	ctx = load("?owner_id=3&repo_id=3&status=running&refresh=1")
	assert.EqualValues(t, 3, ctx.Data["JobQueueFilterOwnerID"])
	assert.EqualValues(t, 3, ctx.Data["JobQueueFilterRepoID"])
	assert.Contains(t, ctx.Data["JobQueueRefreshLink"], "repo_id=3")
	ctx, resp := contexttest.MockContext(t, base+"?repo_id=1")
	contexttest.LoadUser(t, ctx, 1)
	ctx.Data["Enterprise"] = ent
	enterprise.ActionsQueue(ctx)
	assert.Equal(t, http.StatusNotFound, resp.Code)
}
