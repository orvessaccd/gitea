// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/auth"
	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	org_model "gitea.dev/models/organization"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/test"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web/middleware"
	"gitea.dev/services/context"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runtimeTimeout(t *testing.T, task, owner, repo, enterpriseID int64) {
	t.Helper()
	start := 1_700_000_000 + task*5000
	r := cloudrunner.TaskResult{
		Cloud: true, TaskID: task, OwnerID: owner, RepoID: repo, EnterpriseID: enterpriseID, WorkflowID: "ci.yml", JobKey: "compile-release",
		RunID: task + 300, Attempt: 2, StartedUnix: start, DeadlineUnix: start + 3600, StoppedUnix: start + 3600, Outcome: cloudrunner.ResultPlatformTimeout,
	}
	require.NoError(t, db.Insert(t.Context(), &cloudrunner.Lease{
		JobID: task, TaskID: task, OwnerID: owner, RepoID: repo, EnterpriseID: enterpriseID, State: cloudrunner.StateReleased,
		StartedUnix: start, DeadlineUnix: r.DeadlineUnix, StoppedUnix: r.StoppedUnix, Outcome: r.Outcome,
		PlatformDeadline: true, ReleaseReason: cloudrunner.ReasonPlatformTimeout,
	}))
	require.NoError(t, cloudrunner.RecordResult(t.Context(), r))
}

type runtimeViewer struct {
	id   int64
	area string
	ent  *enterprise_model.Enterprise
}

func (v runtimeViewer) prepare(t *testing.T, ctx *context.Context) {
	t.Helper()
	contexttest.LoadUser(t, ctx, v.id)
	ctx.Link = "/usage"
	ctx.Data["Link"] = ctx.Link
	ctx.Flash = &middleware.Flash{}
	switch v.area {
	case enterprise:
		ctx.Data["Enterprise"] = v.ent
		ctx.Data["CanManageEnterprise"] = true
	case organization:
		org, err := org_model.GetOrgByID(ctx, 3)
		require.NoError(t, err)
		ctx.Org.Organization, ctx.Org.IsOwner = org, true
	}
}

func (v runtimeViewer) page(t *testing.T, query string) (*runtimeInfo, string) {
	t.Helper()
	ctx, resp := contexttest.MockContext(t, "/usage?tab=runtime"+query)
	v.prepare(t, ctx)
	show(ctx, v.area)
	require.Equal(t, http.StatusOK, resp.Code)
	ctx.Render = templates.PageRenderer()
	html, err := ctx.RenderToHTML("usage/content", ctx.Data)
	require.NoError(t, err)
	assert.NotContains(t, string(html), "#ZgotmplZ")
	assert.NotContains(t, string(html), `value="adjust"`)
	require.IsType(t, &runtimeInfo{}, ctx.Data["Runtime"])
	return ctx.Data["Runtime"].(*runtimeInfo), string(html)
}

func (v runtimeViewer) post(t *testing.T, operation string, id int64, reason string, ok bool) {
	t.Helper()
	ctx, resp := contexttest.MockContext(t, "POST /usage")
	v.prepare(t, ctx)
	s, err := resolveScope(ctx, v.area)
	require.NoError(t, err)
	contexttest.MockRequestPostForm(ctx.Req, url.Values{
		"target": {s.Target()}, "tab": {"runtime"}, "operation": {operation},
		"id": {strconv.FormatInt(id, 10)}, "reason": {reason},
	})
	if v.area == enterprise {
		EnterpriseRuntimePost(ctx)
	} else {
		update(ctx, v.area)
	}
	if ok {
		require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	} else {
		require.GreaterOrEqual(t, resp.Code, 400, resp.Body.String())
		require.Less(t, resp.Code, 500, resp.Body.String())
	}
}

func TestRuntimeExtensionReview(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.Actions.Enabled, true)()
	defer test.MockVariableValue(&setting.Actions.EndlessTaskTimeout, 3*time.Hour)()
	owner := runtimeViewer{id: 2, area: personal}
	admin := runtimeViewer{id: 1, area: site}
	for task := int64(1); task < cloudrunner.RequiredTimeouts; task++ {
		runtimeTimeout(t, task, 2, 1, 0)
	}
	data, html := owner.page(t, "")
	require.Len(t, data.Rows, 1)
	candidateID := data.Rows[0].ID
	assert.NotContains(t, html, "runtime-request")
	owner.post(t, "runtime-request", candidateID, "too early", false)
	runtimeTimeout(t, 5, 2, 1, 0)
	require.NoError(t, db.Insert(t.Context(), &actions_model.ActionRunAttempt{RepoID: 1, RunID: 305, Attempt: 2}))
	data, html = owner.page(t, "")
	require.Len(t, data.Rows[0].Evidence, cloudrunner.RequiredTimeouts)
	assert.Contains(t, html, "/user2/repo1/actions/runs/305/attempts/2")
	assert.NotContains(t, html, "/runs/304/")
	assert.Contains(t, html, `data-modal-operation="runtime-request"`)
	assert.NotContains(t, html, "runtime-approve")
	owner.post(t, "runtime-request", candidateID, " ", false)
	owner.post(t, "runtime-request", candidateID, strings.Repeat("界", 1025), false)
	owner.post(t, "runtime-request", candidateID, "compile <release>", true)
	owner.post(t, "runtime-request", candidateID, "duplicate", false)
	data, html = owner.page(t, "")
	assert.True(t, data.Pending)
	assert.NotContains(t, html, "runtime-request")
	data, html = owner.page(t, "&view=history&status=pending")
	require.Len(t, data.Rows, 1)
	assert.Contains(t, html, "runtime-withdraw")
	assert.Contains(t, html, "compile &lt;release&gt;")
	requestID := data.Rows[0].ID
	owner.post(t, "runtime-approve", requestID, "self", false)
	owner.post(t, "runtime-withdraw", requestID, "fixed", true)
	owner.post(t, "runtime-request", candidateID, "new build", true)
	data, html = admin.page(t, "")
	require.Len(t, data.Rows, 1)
	assert.Contains(t, html, "runtime-approve")
	assert.Contains(t, html, "runtime-reject")
	assert.NotContains(t, html, "runtime-withdraw")
	assert.Contains(t, data.Rows[0].Author, "user2")
	admin.post(t, "runtime-reject", data.Rows[0].ID, "optimize first", true)
	owner.post(t, "runtime-request", candidateID, "optimized", true)
	data, _ = admin.page(t, "")
	require.Len(t, data.Rows, 1)
	requestID = data.Rows[0].ID
	admin.post(t, "runtime-approve", requestID, "verified", true)
	data, html = owner.page(t, "")
	assert.True(t, data.Extended)
	assert.Equal(t, data.Ceiling, data.Current)
	assert.NotContains(t, html, "runtime-request")
	data, html = admin.page(t, "&view=approved")
	require.Len(t, data.Rows, 1)
	assert.Contains(t, html, "runtime-revoke")
	admin.post(t, "runtime-revoke", requestID, "no longer needed", true)
	data, html = admin.page(t, "&view=history&status=revoked")
	require.Len(t, data.Rows, 1)
	assert.Contains(t, html, "verified")
	assert.Contains(t, html, "no longer needed")
	assert.NotContains(t, html, "runtime-revoke")
	data, _ = owner.page(t, "&view=history&status=revoked")
	require.Len(t, data.Rows, 1)
	assert.False(t, data.Extended)
	assert.NotContains(t, data.Rows[0].Reviewer, "user1")
	grants, _, err := quota.ListGrantsByStatus(t.Context(), quota.Account{OwnerID: 2}, "approved", 1, 10)
	require.NoError(t, err)
	assert.Empty(t, grants)
}

func TestRuntimeExtensionVisibility(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.Actions.Enabled, true)()
	defer test.MockVariableValue(&setting.Actions.EndlessTaskTimeout, 3*time.Hour)()
	ent := &enterprise_model.Enterprise{Slug: "runtime", Name: "Compiler", CreatorID: 2}
	require.NoError(t, db.Insert(t.Context(), ent))
	require.NoError(t, db.Insert(t.Context(), &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: 3}))
	require.NoError(t, db.Insert(t.Context(),
		&enterprise_model.Member{EnterpriseID: ent.ID, UserID: 2, Role: enterprise_model.RoleOwner},
		&enterprise_model.Member{EnterpriseID: ent.ID, UserID: 5, Role: enterprise_model.RoleAdmin},
	))
	owner := runtimeViewer{id: 2, area: enterprise, ent: ent}
	other := runtimeViewer{id: 5, area: enterprise, ent: ent}
	org := runtimeViewer{id: 2, area: organization}
	admin := runtimeViewer{id: 1, area: site}
	for task := int64(1); task <= cloudrunner.RequiredTimeouts; task++ {
		runtimeTimeout(t, task, 3, 3, ent.ID)
	}
	data, html := owner.page(t, "")
	require.Len(t, data.Rows, 1)
	assert.Contains(t, html, "org3/repo3")
	candidateID := data.Rows[0].ID
	other.post(t, "runtime-request", candidateID, "private evidence", false)
	owner.post(t, "adjust", candidateID, "not a quota route", false)
	owner.post(t, "runtime-request", candidateID, "private build", true)
	for _, view := range []string{"", "&view=history"} {
		data, html = other.page(t, view)
		assert.Empty(t, data.Rows)
		assert.NotContains(t, html, "repo3")
		assert.NotContains(t, html, "compile-release")
		assert.NotContains(t, html, "private build")
		assert.NotContains(t, html, "user2")
	}
	data, _ = admin.page(t, "")
	require.Len(t, data.Rows, 1)
	requestID := data.Rows[0].ID
	org.post(t, "runtime-withdraw", requestID, "wrong scope", false)
	admin.post(t, "runtime-approve", requestID, "for enterprise", true)
	data, html = org.page(t, "")
	assert.True(t, data.Inherited)
	assert.True(t, data.Extended)
	assert.NotContains(t, html, "runtime-request")
	org.post(t, "runtime-request", candidateID, "already approved", false)
}

func TestRuntimeExtensionScope(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, _ := contexttest.MockContext(t, "/usage?tab=runtime")
	contexttest.LoadUser(t, ctx, 2)
	s, err := resolveScope(ctx, personal)
	require.NoError(t, err)
	defer test.MockVariableValue(&setting.Actions.EndlessTaskTimeout, time.Hour)()
	data, err := runtimeScope(ctx, s)
	require.NoError(t, err)
	assert.True(t, data.Limited)
	assert.Equal(t, data.Current, data.Ceiling)
	setting.Actions.EndlessTaskTimeout = 0
	data, err = runtimeScope(ctx, s)
	require.NoError(t, err)
	assert.False(t, data.Limited)
	assert.Equal(t, runtimeDuration(ctx, 10800), data.Ceiling)
	for _, wrong := range []scope{
		{Area: personal, Account: quota.Account{OwnerID: 1}},
		{Area: organization, Account: quota.Account{OwnerID: 3}},
		{Area: site},
		{Area: enterpriseQuotas},
	} {
		_, err = runtimeScope(ctx, wrong)
		require.ErrorIs(t, err, util.ErrNotExist)
	}
	ctx.Doer.ExtDoerData = user_model.NewTokenExtDoerData("token", 1, auth.AccessTokenScopeReadRepository)
	_, err = runtimeScope(ctx, s)
	require.ErrorIs(t, err, util.ErrNotExist)
}
