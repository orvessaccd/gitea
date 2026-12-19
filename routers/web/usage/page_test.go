// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"fmt"
	"net/url"
	"testing"
	"time"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	org_model "gitea.dev/models/organization"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/test"
	"gitea.dev/modules/web/middleware"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	unittest.MainTest(m, &unittest.TestOptions{SkipRepoFixtures: true})
}

func TestQuotaPages(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, _ := contexttest.MockContext(t, "/")
	ent := &enterprise_model.Enterprise{Slug: "company", Name: "Company", TimeZone: "UTC", CreatorID: 2}
	require.NoError(t, db.Insert(ctx, ent))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Enterprise{Slug: "paused", Name: "Paused", TimeZone: "UTC", CreatorID: 2, Suspended: true}))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: 3}))
	org, err := org_model.GetOrgByID(ctx, 3)
	require.NoError(t, err)
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 2, Resource: "runner_seconds", Limit: 60, Mode: "hard"}, "quota"))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 2, Resource: "artifact_bytes", Mode: "track", ItemLimit: 50_000_000, RetentionDays: 12}, "artifact retention"))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{Plan: "trial", Resource: "repositories", Limit: 3, Mode: "soft"}, "trial"))
	require.NoError(t, quota.AssignPlan(ctx, 1, quota.Account{OwnerID: 2}, "trial", 0, "test"))
	require.NoError(t, quota.SetRunnerRate(ctx, 1, quota.RunnerRate{MultiplierMilli: 1500, Label: "test"}, "test"))
	_, err = quota.CreateGrant(ctx, 1, quota.Grant{OwnerID: 2, Resource: "repositories", Amount: 2, Reason: "admin-adjustment"}, true)
	require.NoError(t, err)
	_, err = quota.CreateGrant(ctx, 1, quota.Grant{OwnerID: 3, EnterpriseID: ent.ID, Resource: "runner_seconds", Amount: 120, Reason: "org-request"}, false)
	require.NoError(t, err)
	require.NoError(t, quota.Record(ctx, quota.Event{
		Key: "usage-page", OwnerID: 2, RepoID: 1, ActorID: 2, Resource: "runner_seconds", Source: "runner",
		TaskID: 66, ObjectKind: "task", ObjectID: 66, Attempt: 2, RunnerClass: "site", Amount: 59, RawAmount: 59, MultiplierMilli: 1000, At: time.Now(),
	}))
	for _, tc := range []struct{ area, query, want string }{
		{personal, "summary", "data-fetch-trigger="},
		{personal, "summary&resource=artifact_bytes", "50 MB"},
		{personal, "summary&resource=runner_seconds&breakdown=1", "initUsageChart"},
		{personal, "events", "format=csv"},
		{personal, "events&resource=runner_seconds&object_kind=task&object_id=66", "usage.attempt"},
		{personal, "alerts", `value="ack"`},
		{organization, "requests", "org-request"},
		{organization, "requests&compose=1", `value="request"`},
		{organization, "alerts&audience=site", "audience=site"},
		{enterprise, "summary", "usage.admin"},
		{enterpriseQuotas, "policies", "org3"},
		{enterpriseQuotas, "policies&org=3", `data-scope="child"`},
		{enterpriseQuotas, "requests", `value="approved"`},
		{enterpriseQuotas, "requests&inbox=pool", "org-request"},
		{enterpriseQuotas, "requests&org=3", `value="adjust"`},
		{site, "accounts", "user2"},
		{site, "accounts&kind=enterprise&status=inactive", "Paused"},
		{site, "accounts&kind=organization", "org3"},
		{site, "balances&resource=runner_seconds", "owner=2"},
		{site, "policies", "trial"},
		{site, "adjustments", "admin-adjustment"},
		{site, "rates", `value="delete_rate"`},
		{site, "alerts", `value="ack"`},
		{site, "history", "usage.before"},
		{site, "health", "usage.traffic"},
		{site, "policies&owner=2", `value="assign"`},
		{site, "policies&owner=2&resource=artifact_bytes", `usage.retained`},
		{site, "policies&resource=lfs_bytes", "usage.item.lfs_bytes"},
		{site, "policies&owner=2&assignment_preview=trial", "data-plan-rules"},
		{site, "policies&owner=2&category=custom", "limit-artifact_bytes"},
		{site, "policies&plan=trial", "usage.policy.from_plan"},
		{site, "operations&owner=2", `value="inventory"`},
		{site, "adjustments&owner=2", `value="adjust"`},
		{site, fmt.Sprintf("adjustments&enterprise=%d", ent.ID), `value="adjust"`},
	} {
		t.Run(tc.area+"/"+tc.query, func(t *testing.T) {
			ctx, response := contexttest.MockContext(t, "/usage?tab="+tc.query)
			ctx.Link = "/usage"
			ctx.Data["Link"] = ctx.Link
			if tc.area == site {
				contexttest.LoadUser(t, ctx, 1)
			} else {
				contexttest.LoadUser(t, ctx, 2)
			}
			if tc.area == organization {
				ctx.Org.Organization = org
				ctx.Org.IsOwner = true
			}
			if tc.area == enterprise || tc.area == enterpriseQuotas {
				ctx.Data["CanManageEnterprise"] = true
				ctx.Data["Enterprise"] = ent
			}
			show(ctx, tc.area)
			require.Equal(t, 200, response.Code)
			ctx.Render = templates.PageRenderer()
			name := templates.TplName("usage/content")
			if ctx.FormBool("breakdown") {
				name = "usage/trend"
			} else if ctx.FormString("assignment_preview") != "" {
				name = "usage/assignment"
			}
			page, err := ctx.RenderToHTML(name, ctx.Data)
			require.NoError(t, err)
			assert.Contains(t, string(page), tc.want)
			assert.NotContains(t, string(page), "#ZgotmplZ")
			if tc.query == "policies&owner=2" {
				assert.Contains(t, string(page), `data-modal="#usage-edit-rule"`)
				assert.Contains(t, string(page), "usage.policy.source.account")
				assert.Contains(t, string(page), "usage.policy.from_plan")
				assert.NotContains(t, string(page), `id="usage-mode"`)
			}
			if tc.query == "policies&owner=2&category=custom" {
				assert.NotContains(t, string(page), "limit-repositories")
			}
			if tc.area == enterpriseQuotas && tc.query == "policies" {
				assert.NotContains(t, string(page), `data-modal="#usage-edit-rule"`)
			}
			if tc.area != organization {
				assert.NotContains(t, string(page), `value="request"`)
				assert.NotContains(t, string(page), "inbox=pool")
			}
			if tc.area == site {
				assert.NotContains(t, string(page), `name="decision" value="approved"`)
				assert.NotContains(t, string(page), "usage.review_queue")
				assert.NotContains(t, string(page), "tab=requests")
			}
		})
	}
}

func TestQuotaOrganizationPicker(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, resp := contexttest.MockContext(t, "/usage?tab=policies&org=3&org_page=2")
	contexttest.LoadUser(t, ctx, 1)
	ent := &enterprise_model.Enterprise{Slug: "picker", Name: "Picker", TimeZone: "UTC", CreatorID: 1}
	require.NoError(t, db.Insert(ctx, ent))
	for _, id := range []int64{3, 6} {
		require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: id}))
	}
	defer test.MockVariableValue(&setting.API.MaxResponseItems, 1)()
	ctx.Link = "/usage"
	ctx.Data["Link"] = ctx.Link
	ctx.Data["CanManageEnterprise"] = true
	ctx.Data["Enterprise"] = ent
	EnterpriseQuotas(ctx)
	require.Equal(t, 200, resp.Code)
	ctx.Render = templates.PageRenderer()
	body, err := ctx.RenderToHTML("usage/content", ctx.Data)
	require.NoError(t, err)
	assert.Contains(t, string(body), `value="3" selected`)
	assert.Contains(t, string(body), "org6")
	assert.Contains(t, string(body), "org_page=1")
}

func TestQuotaHistoryPagination(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, _ := contexttest.MockContext(t, "/")
	ent := &enterprise_model.Enterprise{Slug: "history", Name: "History", TimeZone: "UTC", CreatorID: 2}
	require.NoError(t, db.Insert(ctx, ent))
	for i := range 11 {
		require.NoError(t, quota.RecordPolicyChange(ctx, quota.PolicyChange{
			EnterpriseID: ent.ID, ActorID: 1, Resource: "runner_seconds", Action: "quota.test", Reason: fmt.Sprintf("change-%02d", i),
		}))
	}
	for _, tc := range []struct {
		params      string
		first, last int
	}{
		{"", 10, 6},
		{"&page=2", 5, 1},
		{"&page=3", 0, 0},
		{"&page=2&page_size=10", 0, 0},
	} {
		ctx, resp := contexttest.MockContext(t, "/usage?tab=history&resource=runner_seconds"+tc.params)
		contexttest.LoadUser(t, ctx, 2)
		ctx.Link = "/usage"
		ctx.Data["Link"] = ctx.Link
		ctx.Data["CanManageEnterprise"] = true
		ctx.Data["Enterprise"] = ent
		EnterpriseQuotas(ctx)
		require.Equal(t, 200, resp.Code)
		assert.EqualValues(t, 11, ctx.Data["Total"])
		rows := ctx.Data["Changes"].([]*quota.PolicyChange)
		require.Len(t, rows, tc.first-tc.last+1)
		for i, row := range rows {
			assert.Equal(t, fmt.Sprintf("change-%02d", tc.first-i), row.Reason)
		}
		ctx.Render = templates.PageRenderer()
		body, err := ctx.RenderToHTML("usage/content", ctx.Data)
		require.NoError(t, err)
		assert.Contains(t, string(body), `aria-current="page"`)
		assert.Contains(t, string(body), "page_size=10")
		assert.Contains(t, string(body), "resource=runner_seconds")
	}
}

func TestLargeQuotaForms(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	const resource = "storage_byte_seconds"
	const large = "13392000000000000000"
	account := quota.Account{OwnerID: 2}
	s := scope{Area: site, Account: account, Policy: account}
	now := time.Now().UTC()
	ctx, _ := contexttest.MockContext(t, "POST /-/AdminTools/quotas?owner=2")
	contexttest.LoadUser(t, ctx, 1)
	contexttest.MockRequestPostForm(ctx.Req, url.Values{
		"mode": {"hard"}, "limit": {"3720000"}, "amount": {"3720000"}, "key": {"late-entry"},
		"at": {now.Format("2006-01-02T15:04")}, "consumer_id": {"2"},
	})
	require.NoError(t, apply(ctx, s, "policy", resource, "test"))
	require.NoError(t, apply(ctx, s, "adjust", resource, "test"))
	require.NoError(t, apply(ctx, s, "add_usage", resource, "test"))
	rules, err := quota.ListPolicies(ctx, account)
	require.NoError(t, err)
	require.Len(t, rules, 1)
	assert.Equal(t, large, rules[0].LimitExact)
	grants, _, err := quota.ListGrantsByStatus(ctx, account, "approved", 1, 10)
	require.NoError(t, err)
	require.Len(t, grants, 1)
	assert.Equal(t, large, grants[0].AmountExact)
	events, _, err := quota.ListEvents(ctx, quota.EventFilter{Account: account, Resource: resource, Month: now.Format(monthFormat), Page: 1, PageSize: 10})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, large, events[0].AmountExact)
	assert.EqualValues(t, 2, events[0].ActorID)
}

func TestQuotaPostTarget(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	for _, target := range []string{"admin/3/0", "admin/2/0"} {
		ctx, resp := contexttest.MockContext(t, "POST /-/AdminTools/quotas?owner=2")
		contexttest.LoadUser(t, ctx, 1)
		ctx.Flash = &middleware.Flash{}
		contexttest.MockRequestPostForm(ctx.Req, url.Values{
			"tab": {"policies"}, "operation": {"policy"}, "resource": {"runner_seconds"}, "target": {target},
			"mode": {"hard"}, "limit": {"1.5"}, "item_limit": {"30 s"}, "reason": {"test"}, "thresholds": {"75%， 90％,100"},
		})
		AdminPost(ctx)
		rules, err := quota.ListPolicies(ctx, quota.Account{OwnerID: 2})
		require.NoError(t, err)
		if target == "admin/3/0" {
			assert.Equal(t, 404, resp.Code)
			assert.Empty(t, rules)
			continue
		}
		require.Equal(t, 200, resp.Code)
		require.Len(t, rules, 1)
		assert.EqualValues(t, 90, rules[0].Limit)
		assert.EqualValues(t, 30, rules[0].ItemLimit)
		assert.Equal(t, "75,90,100", rules[0].Thresholds)
		assert.Contains(t, resp.Body.String(), "owner=2")
	}
}
