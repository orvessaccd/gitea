// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota_test

import (
	"strings"
	"testing"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	webhook_model "gitea.dev/models/webhook"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	"gitea.dev/modules/webhook"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaPolicyPreviewTemplates(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	const resource = "runner_seconds"
	for _, rule := range []quota.Policy{
		{Resource: resource, Mode: "hard", Limit: 100, ItemLimit: 60},
		{Resource: "log_bytes", Mode: "track", RetentionDays: 14},
		{Plan: "starter", Resource: resource, Mode: "soft", Limit: 200, ItemLimit: 120},
		{Plan: "other", Resource: "git_bytes", Mode: "disabled"},
		{OwnerID: 2, Resource: resource, Mode: "hard", Limit: 900},
	} {
		require.NoError(t, quota.SetPolicy(ctx, 1, rule, "initial rules"))
	}
	defaults, err := quota.PreviewTemplatePolicies(ctx, "")
	require.NoError(t, err)
	base := defaults[resource]
	require.NotNil(t, base.Override)
	assert.Empty(t, base.Override.Plan)
	assert.Equal(t, "site", base.Current.Source)
	assert.Equal(t, int64(100), base.Current.Limit)
	assert.Equal(t, int64(60), base.Current.ItemLimit)
	assert.Equal(t, "unlimited", base.Inherited.Mode)
	assert.Equal(t, int64(-1), base.Inherited.Limit)
	assert.Zero(t, base.Inherited.ItemLimit)

	starter, err := quota.PreviewTemplatePolicies(ctx, " Starter  ")
	require.NoError(t, err)
	require.Len(t, starter, len(quota.Resources))
	selected := starter[resource]
	require.NotNil(t, selected.Override)
	assert.Equal(t, "starter", selected.Override.Plan)
	assert.Equal(t, "plan", selected.Current.Source)
	assert.Equal(t, "starter", selected.Current.Plan)
	assert.Equal(t, "soft", selected.Current.Mode)
	assert.Equal(t, int64(200), selected.Current.Limit)
	assert.Equal(t, int64(120), selected.Current.ItemLimit)
	assert.Equal(t, base.Current, selected.Inherited)
	assert.Nil(t, starter["log_bytes"].Override)
	assert.Equal(t, defaults["log_bytes"].Current, starter["log_bytes"].Current)
	assert.Equal(t, "unlimited", starter["git_bytes"].Current.Source)

	newPlan, err := quota.PreviewTemplatePolicies(ctx, "new plan")
	require.NoError(t, err)
	assert.Nil(t, newPlan[resource].Override)
	assert.Equal(t, base.Current, newPlan[resource].Current)
	assert.Equal(t, base.Current, newPlan[resource].Inherited)
	_, err = quota.PreviewTemplatePolicies(ctx, strings.Repeat("x", 65))
	require.ErrorIs(t, err, util.ErrInvalidArgument)
}

func TestQuotaPolicyPreviewFallback(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	owner := quota.Account{OwnerID: 2}
	_, err := quota.PreviewPolicies(ctx, quota.Account{})
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	empty, err := quota.PreviewPolicies(ctx, owner)
	require.NoError(t, err)
	require.Len(t, empty, len(quota.Resources))
	for _, resource := range quota.Resources {
		row := empty[resource]
		assert.Nil(t, row.Override)
		assert.Nil(t, row.Pool)
		assert.Equal(t, resource, row.Current.Resource)
		assert.Equal(t, "unlimited", row.Current.Source)
		assert.Equal(t, "unlimited", row.Current.Mode)
		assert.Equal(t, int64(-1), row.Current.Limit)
		assert.Equal(t, row.Current, row.Inherited)
	}

	const resource = "storage_byte_seconds"
	site := quota.Policy{Resource: resource, Mode: "hard", LimitExact: "13392000000000000000"}
	plan := quota.Policy{Resource: resource, Plan: "trial", Mode: "soft", LimitExact: "17000000000000000000"}
	custom := quota.Policy{Resource: resource, OwnerID: owner.OwnerID, Mode: "hard", LimitExact: "20000000000000000000"}
	require.NoError(t, quota.SetPolicy(ctx, 1, site, "default"))
	require.NoError(t, quota.SetPolicy(ctx, 1, plan, "trial"))
	require.NoError(t, quota.SetPolicy(ctx, 1, custom, "account override"))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{Resource: "log_bytes", Mode: "track", RetentionDays: 14}, "logs"))
	expiry := now.Add(time.Hour)
	require.NoError(t, quota.AssignPlan(ctx, 1, owner, plan.Plan, expiry.Unix(), "temporary plan"))
	_, err = quota.CreateGrant(ctx, 1, quota.Grant{
		OwnerID: owner.OwnerID, Resource: resource, Amount: 20, ExpiresUnix: expiry.Unix(), Reason: "temporary bonus",
	}, true)
	require.NoError(t, err)

	all, err := quota.PreviewPolicies(ctx, owner)
	require.NoError(t, err)
	row := all[resource]
	require.NotNil(t, row.Override)
	assert.Equal(t, custom.LimitExact, row.Override.LimitExact)
	assert.Equal(t, "account", row.Current.Source)
	assert.True(t, row.Current.Adjusted)
	assert.Equal(t, "20000000000000000020", row.Current.LimitExact)
	assert.Equal(t, "plan", row.Inherited.Source)
	assert.Equal(t, plan.Plan, row.Inherited.Plan)
	assert.Equal(t, "soft", row.Inherited.Mode)
	assert.Equal(t, "17000000000000000020", row.Inherited.LimitExact)
	assert.True(t, row.Inherited.Adjusted)
	assert.Equal(t, "site", all["log_bytes"].Current.Source)
	assert.Equal(t, "track", all["log_bytes"].Current.Mode)
	assert.Equal(t, int64(14), all["log_bytes"].Current.RetentionDays)

	custom.Mode = "inherit"
	require.NoError(t, quota.SetPolicy(ctx, 1, custom, "clear account override"))
	cleared, err := quota.PreviewPolicies(ctx, owner)
	require.NoError(t, err)
	assert.Nil(t, cleared[resource].Override)
	assert.Equal(t, row.Inherited, cleared[resource].Current)
	timeutil.MockSet(expiry)
	expired, err := quota.PreviewPolicies(ctx, owner)
	require.NoError(t, err)
	assert.Equal(t, "site", expired[resource].Current.Source)
	assert.Empty(t, expired[resource].Current.Plan)
	assert.Equal(t, site.LimitExact, expired[resource].Current.LimitExact)
	assert.False(t, expired[resource].Current.Adjusted)
}

func TestQuotaPolicyPreviewOrganizationScopes(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	ent := &enterprise.Enterprise{Slug: "preview", Name: "Preview", CreatorID: 1}
	require.NoError(t, db.Insert(ctx, ent))
	require.NoError(t, db.Insert(ctx, &enterprise.Org{OrgID: 3, EnterpriseID: ent.ID}))
	system := &webhook_model.Webhook{IsSystemWebhook: true, Type: webhook.GITEA, IsActive: true, Events: `{"send_everything":true}`}
	require.NoError(t, db.Insert(ctx, system))
	org := quota.Account{OwnerID: 3}
	child := quota.Account{OwnerID: 3, EnterpriseID: ent.ID}
	pool := quota.Account{EnterpriseID: ent.ID}
	_, err := quota.PreviewPolicies(ctx, quota.Account{OwnerID: 3, EnterpriseID: ent.ID + 1})
	require.ErrorIs(t, err, util.ErrNotExist)

	const resource = "artifact_bytes"
	plan := quota.Policy{Plan: "private", Resource: resource, Mode: "hard", Limit: 600, ItemLimit: 70, RetentionDays: 20, Thresholds: "25,100", WebhookID: system.ID}
	site := quota.Policy{OwnerID: 3, Resource: resource, Mode: "hard", Limit: 200, ItemLimit: 80, RetentionDays: 9, Thresholds: "30,100", WebhookID: system.ID}
	shared := quota.Policy{EnterpriseID: ent.ID, Resource: resource, Mode: "hard", Limit: 5000, ItemLimit: 65, RetentionDays: 7, WebhookID: system.ID}
	sub := quota.Policy{OwnerID: 3, EnterpriseID: ent.ID, Resource: resource, Mode: "hard", Limit: 300, Share: 100, ItemLimit: 50, RetentionDays: 16, Thresholds: "60,80"}
	for _, p := range []quota.Policy{plan, site, shared, sub} {
		require.NoError(t, quota.SetPolicy(ctx, 1, p, "initial policy"))
	}
	require.NoError(t, quota.AssignPlan(ctx, 1, org, plan.Plan, 0, "assign"))
	for _, g := range []quota.Grant{
		{OwnerID: 3, Amount: 10},
		{EnterpriseID: ent.ID, Amount: 30},
		{OwnerID: 3, EnterpriseID: ent.ID, Amount: 20},
	} {
		g.Resource, g.Reason = resource, "bonus"
		_, err := quota.CreateGrant(ctx, 1, g, true)
		require.NoError(t, err)
	}
	preview := func(scope quota.Account) quota.PolicyPreview {
		t.Helper()
		rows, err := quota.PreviewPolicies(ctx, scope)
		require.NoError(t, err)
		return rows[resource]
	}
	siteView := preview(org)
	require.NotNil(t, siteView.Override)
	assert.Equal(t, system.ID, siteView.Override.WebhookID)
	assert.Equal(t, "account", siteView.Current.Source)
	assert.Equal(t, int64(210), siteView.Current.Limit)
	assert.True(t, siteView.Current.Adjusted)
	assert.Equal(t, "child", siteView.Inherited.Source)
	assert.Equal(t, int64(320), siteView.Inherited.Limit)
	assert.Equal(t, int64(100), siteView.Inherited.Share)
	poolView := preview(pool)
	require.NotNil(t, siteView.Pool)
	assert.Equal(t, poolView.Current, *siteView.Pool)
	assert.Equal(t, int64(5030), poolView.Current.Limit)
	assert.Nil(t, poolView.Pool)

	childView := preview(child)
	require.NotNil(t, childView.Override)
	assert.Equal(t, sub.Limit, childView.Override.Limit)
	assert.Equal(t, int64(210), childView.Current.Limit)
	assert.Equal(t, int64(50), childView.Current.ItemLimit)
	assert.Equal(t, int64(7), childView.Current.RetentionDays)
	assert.Equal(t, int64(65), childView.Inherited.ItemLimit)
	assert.Zero(t, childView.Inherited.Share)
	require.NotNil(t, childView.Pool)
	for _, rule := range []quota.ResolvedPolicy{childView.Current, childView.Inherited, *childView.Pool} {
		assert.Equal(t, "site", rule.Source)
		assert.False(t, rule.Adjusted)
		assert.Empty(t, rule.Plan)
		assert.Empty(t, rule.Thresholds)
		assert.Zero(t, rule.WebhookID)
		assert.Zero(t, rule.ID)
	}

	site.Mode = "inherit"
	require.NoError(t, quota.SetPolicy(ctx, 1, site, "clear site override"))
	assert.Equal(t, siteView.Inherited, preview(org).Current)
	childView = preview(child)
	assert.Equal(t, "child", childView.Current.Source)
	assert.Equal(t, sub.Thresholds, childView.Current.Thresholds)
	assert.True(t, childView.Current.Adjusted)
	assert.Equal(t, int64(610), childView.Inherited.Limit)
	assert.Empty(t, childView.Inherited.Plan)
	assert.Equal(t, "site", childView.Inherited.Source)
	sub.Mode = "inherit"
	require.NoError(t, quota.SetPolicy(ctx, 1, sub, "clear organization sublimit"))
	assert.Equal(t, childView.Inherited, preview(child).Current)
	assert.Equal(t, plan.Plan, preview(org).Current.Plan)
}
