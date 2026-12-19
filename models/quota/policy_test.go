// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota_test

import (
	"math"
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

func TestQuotaPolicyLifecycle(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	account := quota.Account{OwnerID: 2}
	rule := quota.Policy{Resource: "runner_seconds", Limit: 100, Mode: "hard"}
	effective := func(at time.Time, want int64, hard bool) {
		t.Helper()
		limit, enforced, _, err := quota.EffectiveLimit(ctx, account, rule.Resource, at)
		require.NoError(t, err)
		assert.Equal(t, want, limit)
		assert.Equal(t, hard, enforced)
	}
	effective(now, -1, false)
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "standard"))
	effective(now, 100, true)
	rule.Plan = "Trial"
	rule.Limit = 800
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "temporary plan"))
	expires := now.Add(time.Hour)
	require.NoError(t, quota.AssignPlan(ctx, 1, account, "trial", expires.Unix(), "allow trial"))
	effective(now, 800, true)
	effective(expires, 100, true)
	require.ErrorIs(t, quota.SetPolicy(ctx, 1, quota.Policy{Plan: "trial", Resource: rule.Resource, Mode: "inherit"}, "remove assigned plan"), util.ErrAlreadyExist)
	effective(now, 800, true)
	rule.OwnerID = 2
	require.ErrorIs(t, quota.SetPolicy(ctx, 1, rule, "invalid"), util.ErrInvalidArgument)
	rule.Plan = ""
	rule.Mode = "soft"
	rule.Limit = 250
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "alert only"))
	effective(now, 250, false)
	require.NoError(t, quota.Check(ctx, 2, rule.Resource, 251))
	rule.Mode = "hard"
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "enforce"))
	require.ErrorIs(t, quota.Check(ctx, 2, rule.Resource, 251), quota.ErrExceeded)
	increase := quota.Grant{OwnerID: 2, Resource: rule.Resource, Amount: 50, Reason: "extra build", ExpiresUnix: expires.Unix()}
	_, err := quota.CreateGrant(ctx, 2, increase, false)
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	effective(now, 250, true)
	adjustment, err := quota.CreateGrant(ctx, 1, increase, true)
	require.NoError(t, err)
	require.ErrorIs(t, quota.RevokeDirectGrant(ctx, 1, quota.Account{OwnerID: 3}, adjustment.ID, "wrong account"), util.ErrNotExist)
	effective(now, 300, true)
	effective(expires, 250, true)
	require.NoError(t, quota.RevokeDirectGrant(ctx, 1, account, adjustment.ID, "overestimate"))
	effective(now, 250, true)
	_, err = quota.CreateGrant(ctx, 1, quota.Grant{OwnerID: 2, Resource: rule.Resource, Amount: -10, Reason: "adjustment"}, true)
	require.NoError(t, err)
	effective(now, 240, true)
	_, err = quota.CreateGrant(ctx, 1, quota.Grant{OwnerID: 2, Resource: rule.Resource, Exempt: true, Reason: "emergency", ExpiresUnix: expires.Unix()}, true)
	require.NoError(t, err)
	effective(now, -1, false)
	effective(expires, 240, true)
	rule.Mode = "disabled"
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "paused"))
	effective(now, 0, true)
	rule.Mode = "unlimited"
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "remove limits"))
	effective(now, -1, false)
	log, total, err := quota.ListPolicyChangesPage(ctx, account, 1, 1)
	require.NoError(t, err)
	assert.Greater(t, total, int64(5))
	require.Len(t, log, 1)
	assert.Equal(t, "remove limits", log[0].Reason)
	assert.Contains(t, log[0].Before, "mode=disabled")
	assert.Contains(t, log[0].After, "mode=unlimited")
}

func TestQuotaPolicyShares(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	e := &enterprise.Enterprise{Slug: "quota-policy", Name: "Quota tests", CreatorID: 1}
	require.NoError(t, db.Insert(ctx, e))
	require.NoError(t, db.Insert(ctx, &enterprise.Org{EnterpriseID: e.ID, OrgID: 3}, &enterprise.Org{EnterpriseID: e.ID, OrgID: 6}))
	p := quota.Policy{EnterpriseID: e.ID, Resource: "download_bytes", Mode: "hard", Limit: 100}
	require.NoError(t, quota.SetPolicy(ctx, 1, p, "shared pool"))
	p.OwnerID = 3
	p.Limit, p.Share = 80, 60
	require.NoError(t, quota.SetPolicy(ctx, 1, p, "reserve"))
	p.OwnerID = 6
	p.Limit, p.Share = 70, 41
	require.ErrorIs(t, quota.SetPolicy(ctx, 1, p, "overallocate"), util.ErrInvalidArgument)
	require.ErrorIs(t, quota.Check(ctx, 6, p.Resource, 41), quota.ErrExceeded)
	require.NoError(t, quota.Check(ctx, 6, p.Resource, 40))
	p.Share = 40
	require.NoError(t, quota.SetPolicy(ctx, 1, p, "remainder"))
	require.NoError(t, quota.Consume(ctx, quota.Event{OwnerID: 3, Resource: p.Resource, Amount: 20}))
	require.NoError(t, quota.Check(ctx, 6, p.Resource, 40))
	require.ErrorIs(t, quota.Check(ctx, 6, p.Resource, 41), quota.ErrExceeded)
	_, err := quota.CreateGrant(ctx, 1, quota.Grant{OwnerID: 6, EnterpriseID: e.ID, Resource: p.Resource, Exempt: true, ExpiresUnix: time.Now().Add(time.Hour).Unix(), Reason: "temporary"}, true)
	require.NoError(t, err)
	require.ErrorIs(t, quota.Check(ctx, 6, p.Resource, 41), quota.ErrExceeded, "organization exemption cannot bypass pool")
	p.EnterpriseID = 0
	p.Share, p.Limit = 0, 25
	require.NoError(t, quota.SetPolicy(ctx, 1, p, "site ceiling"))
	require.ErrorIs(t, quota.Check(ctx, 6, p.Resource, 26), quota.ErrExceeded, "organization exemption must not bypass the site cap")
	p.EnterpriseID = e.ID + 1
	require.ErrorIs(t, quota.SetPolicy(ctx, 1, p, "wrong parent"), util.ErrNotExist)
	child := quota.Account{EnterpriseID: e.ID, OwnerID: 6}
	request, err := quota.CreateGrant(ctx, 5, quota.Grant{EnterpriseID: e.ID, OwnerID: 6, Resource: p.Resource, Amount: 10, Reason: "more"}, false)
	require.NoError(t, err)
	items, total, err := quota.ListChildGrantsPage(ctx, e.ID, "pending", 1, 10)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	assert.Equal(t, request.ID, items[0].ID)
	require.NoError(t, quota.RemoveChildPolicies(ctx, e.ID, 6, 1))
	policies, err := quota.ListPolicies(ctx, child)
	require.NoError(t, err)
	assert.Empty(t, policies)
	for _, status := range []string{"rejected", "revoked"} {
		rows, total, err := quota.ListGrantsByStatus(ctx, child, status, 1, 10)
		require.NoError(t, err)
		assert.Equal(t, int64(1), total)
		require.Len(t, rows, 1)
	}
}

func TestQuotaPolicyAlerts(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	account := quota.Account{OwnerID: 2}
	p := quota.Policy{OwnerID: account.OwnerID, Resource: "runner_seconds", Limit: 100, Mode: "notify", Thresholds: "x,10"}
	require.ErrorIs(t, quota.SetPolicy(ctx, 1, p, "invalid"), util.ErrInvalidArgument)
	p.Thresholds = "100,90,80,80"
	require.NoError(t, quota.SetPolicy(ctx, 1, p, "initial alerts"))
	for _, units := range []int64{79, 1, 4, 6, 10, 10, -40, 10} {
		require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: 2, Resource: p.Resource, Amount: units}))
	}
	alerts, err := quota.ListAlerts(ctx, account, 10)
	require.NoError(t, err)
	require.Len(t, alerts, 3)
	assert.Equal(t, int64(100), alerts[0].Threshold)
	assert.Equal(t, int64(90), alerts[1].Threshold)
	assert.Equal(t, int64(80), alerts[2].Threshold)
	pending, err := quota.PendingAlerts(ctx)
	require.NoError(t, err)
	require.Len(t, pending, 3)
	claimed, err := quota.ClaimAlert(ctx, alerts[0])
	require.NoError(t, err)
	assert.True(t, claimed)
	claimed, err = quota.ClaimAlert(ctx, alerts[0])
	require.NoError(t, err)
	assert.False(t, claimed)
	require.NoError(t, quota.CompleteAlert(ctx, alerts[0]))
	require.ErrorIs(t, quota.AcknowledgeAlert(ctx, quota.Account{OwnerID: 5}, alerts[0].ID, 2), util.ErrNotExist)
	require.NoError(t, quota.AcknowledgeAlert(ctx, account, alerts[0].ID, 2))
	require.NoError(t, quota.AcknowledgeAlert(ctx, account, alerts[0].ID, 1))
	changes, err := quota.ListPolicyChanges(ctx, account, 2)
	require.NoError(t, err)
	require.Len(t, changes, 2)
	assert.Equal(t, "alert.acknowledge", changes[0].Action)
	assert.Equal(t, "policy.set", changes[1].Action)
	a, err := quota.GetAlert(ctx, alerts[0].ID)
	require.NoError(t, err)
	assert.Equal(t, now.Unix(), a.SentUnix)
	assert.Equal(t, int64(2), a.AcknowledgedBy)
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: 2, Resource: p.Resource, Amount: 80, At: now.AddDate(0, 1, 0)}))
	alerts, err = quota.ListAlerts(ctx, account, 10)
	require.NoError(t, err)
	require.Len(t, alerts, 4)
	assert.Equal(t, "2026-02", alerts[0].Month)
	p.Limit, p.Resource = math.MaxInt64, "storage_byte_seconds"
	require.NoError(t, quota.SetPolicy(ctx, 1, p, "large limit"))
	require.NoError(t, quota.ObserveUsage(ctx, account, quota.Usage{Resource: p.Resource, Month: "2026-01", Used: math.MaxInt64 - 1}, now))
	alerts, err = quota.ListAlerts(ctx, account, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(90), alerts[0].Threshold)
}

func TestQuotaPolicySharedPlan(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	e := &enterprise.Enterprise{Slug: "quota-template", Name: "Quota Pool", CreatorID: 1}
	require.NoError(t, db.Insert(ctx, e))
	require.NoError(t, db.Insert(ctx, &enterprise.Org{EnterpriseID: e.ID, OrgID: 3}))
	pool := quota.Account{EnterpriseID: e.ID}
	plan := quota.Policy{Plan: "pool", Resource: "runner_seconds", Mode: "hard", Limit: 100}
	require.NoError(t, quota.SetPolicy(ctx, 1, plan, "template"))
	require.NoError(t, quota.AssignPlan(ctx, 1, pool, plan.Plan, 0, "assign pool"))
	child := quota.Policy{EnterpriseID: e.ID, OwnerID: 3, Resource: plan.Resource, Mode: "hard", Share: 90, Limit: 95}
	require.NoError(t, quota.SetPolicy(ctx, 1, child, "reserve"))
	plan.Limit = 80
	require.ErrorIs(t, quota.SetPolicy(ctx, 1, plan, "insufficient"), util.ErrInvalidArgument)
	defaults := quota.Policy{Mode: "hard", Resource: plan.Resource, Limit: 75}
	require.NoError(t, quota.SetPolicy(ctx, 1, defaults, "defaults do not affect assigned plan"))
	require.ErrorIs(t, quota.AssignPlan(ctx, 1, pool, "", 0, "would reduce pool"), util.ErrInvalidArgument)
	_, err := quota.CreateGrant(ctx, 1, quota.Grant{EnterpriseID: e.ID, Resource: plan.Resource, Amount: -11, Reason: "overdraw"}, true)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	now := time.Now()
	snapshot, err := quota.WithQuotaPolicies(ctx, pool, now)
	require.NoError(t, err)
	limit, hard, _, err := quota.EffectiveLimit(snapshot, pool, plan.Resource, now)
	require.NoError(t, err)
	assert.True(t, hard)
	assert.Equal(t, int64(100), limit)
	shares, err := quota.ProtectedShares(snapshot, e.ID, 0, plan.Resource, now)
	require.NoError(t, err)
	assert.Equal(t, map[int64]int64{3: 90}, shares)
	shares, err = quota.ProtectedShares(snapshot, e.ID, 3, plan.Resource, now)
	require.NoError(t, err)
	assert.Empty(t, shares)
	plan.Mode = "disabled"
	require.NoError(t, quota.SetPolicy(ctx, 1, plan, "pause service"))
	require.ErrorIs(t, quota.Check(ctx, 3, plan.Resource, 1), quota.ErrExceeded)
	plan.Mode = "hard"
	require.ErrorIs(t, quota.SetPolicy(ctx, 1, plan, "restore below reserved share"), util.ErrInvalidArgument)
	plan.Limit = 100
	require.NoError(t, quota.SetPolicy(ctx, 1, plan, "restore service"))
	require.NoError(t, quota.Check(ctx, 3, plan.Resource, 75))
	require.ErrorIs(t, quota.Check(ctx, 3, plan.Resource, 76), quota.ErrExceeded, "site default still applies to this organization")
}

func TestQuotaPolicyWebhookScope(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	hook := &webhook_model.Webhook{OwnerID: 2, Type: webhook.GITEA, IsActive: true, Events: `{"send_everything":true}`}
	require.NoError(t, db.Insert(ctx, hook))
	rule := quota.Policy{OwnerID: 2, Mode: "notify", Resource: "repositories", Limit: 10, WebhookID: hook.ID}
	require.ErrorIs(t, quota.SetPolicy(ctx, 1, rule, "personal hook"), util.ErrInvalidArgument)
	system := &webhook_model.Webhook{IsSystemWebhook: true, Type: webhook.GITEA, IsActive: true, Events: `{"send_everything":true}`}
	require.NoError(t, db.Insert(ctx, system))
	rule.WebhookID = system.ID
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "admin system hook"))
	rule.EnterpriseID = 5
	require.ErrorIs(t, quota.SetPolicy(ctx, 1, rule, "child cannot bind"), util.ErrPermissionDenied)
}

func TestQuotaPolicyShareExpiry(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	e := &enterprise.Enterprise{Slug: "quota-expiry", Name: "Trial", CreatorID: 1}
	require.NoError(t, db.Insert(ctx, e))
	require.NoError(t, db.Insert(ctx, &enterprise.Org{EnterpriseID: e.ID, OrgID: 3}))
	pool := quota.Account{EnterpriseID: e.ID}
	rule := quota.Policy{Resource: "download_bytes", Mode: "hard", Limit: 100}
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "default"))
	rule.Plan, rule.Limit = "discount", 50
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "trial"))
	end := now.AddDate(0, 0, 5).Unix()
	require.NoError(t, quota.AssignPlan(ctx, 1, pool, rule.Plan, end, "trial period"))
	bonus := quota.Grant{EnterpriseID: e.ID, Resource: rule.Resource, Exempt: true, ExpiresUnix: now.AddDate(0, 0, 2).Unix(), Reason: "waiver"}
	_, err := quota.CreateGrant(ctx, 1, bonus, true)
	require.NoError(t, err)
	bonus.Exempt, bonus.Amount, bonus.ExpiresUnix = false, 100, now.AddDate(0, 0, 3).Unix()
	_, err = quota.CreateGrant(ctx, 1, bonus, true)
	require.NoError(t, err)
	// The intermediate capacity is only 50, even though the pool is currently
	// exempt and returns to 100 after the trial.
	child := quota.Policy{EnterpriseID: e.ID, OwnerID: 3, Resource: rule.Resource, Mode: "hard", Limit: 100, Share: 80}
	require.ErrorIs(t, quota.SetPolicy(ctx, 1, child, "would overallocate"), util.ErrInvalidArgument)
	bonus.Amount, bonus.ExpiresUnix = 30, end
	bridge, err := quota.CreateGrant(ctx, 1, bonus, true)
	require.NoError(t, err)
	require.NoError(t, quota.SetPolicy(ctx, 1, child, "covered through expiry"))
	require.ErrorIs(t, quota.ReviewGrant(ctx, 1, pool, bridge.ID, "revoked", "would overallocate"), util.ErrInvalidArgument)
	stillActive, err := quota.GetGrant(ctx, bridge.ID)
	require.NoError(t, err)
	assert.Equal(t, "approved", stillActive.Status)
}
