// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota_test

import (
	"testing"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaPolicyHistoricalMonth(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	begin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	next := begin.AddDate(0, 1, 0)
	defer timeutil.MockSet(begin)()
	account := quota.Account{OwnerID: 2}
	rule := quota.Policy{Mode: "hard", Resource: "runner_seconds", Limit: 120}
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "defaults"))
	rule.Plan, rule.Limit = "trial", 240
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "trial"))
	rule.Plan, rule.Limit = "premium", 500
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "premium"))

	timeutil.MockSet(begin.AddDate(0, 0, 1))
	require.NoError(t, quota.AssignPlan(ctx, 1, account, "trial", next.AddDate(0, 0, 3).Unix(), "trial"))
	timeutil.MockSet(begin.AddDate(0, 0, 10))
	adjustment, err := quota.CreateGrant(ctx, 1, quota.Grant{OwnerID: 2, Resource: rule.Resource, Amount: 20, Reason: "increase"}, true)
	require.NoError(t, err)
	expiry := begin.AddDate(0, 0, 20)
	_, err = quota.CreateGrant(ctx, 1, quota.Grant{OwnerID: 2, Resource: rule.Resource, Amount: 100, ExpiresUnix: expiry.Unix(), Reason: "bonus"}, true)
	require.NoError(t, err)
	timeutil.MockSet(next.Add(-time.Second))
	require.NoError(t, quota.Record(ctx, quota.Event{Key: "january", OwnerID: 2, Resource: rule.Resource, Amount: 200}))
	limit, hard, version, err := quota.EffectiveLimit(ctx, account, rule.Resource, next.Add(-time.Second))
	require.NoError(t, err)
	assert.True(t, hard)
	assert.Equal(t, int64(260), limit)
	require.NotEmpty(t, version)

	timeutil.MockSet(next)
	require.NoError(t, quota.RevokeDirectGrant(ctx, 1, account, adjustment.ID, "no longer needed"))
	require.NoError(t, quota.AssignPlan(ctx, 1, account, "premium", 0, "upgrade"))
	timeutil.MockSet(next.AddDate(0, 0, 1))
	rule.Limit = 400
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "reduce"))
	timeutil.MockSet(next.AddDate(0, 0, 2))
	require.NoError(t, quota.AssignPlan(ctx, 1, account, "", 0, "return to defaults"))
	rule.Plan, rule.Mode = "trial", "inherit"
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "remove old trial"))
	timeutil.MockSet(next.AddDate(0, 1, 0))

	for _, tc := range []struct {
		at    time.Time
		limit int64
		plan  string
	}{
		{begin.Add(-time.Second), -1, ""},
		{begin, 120, ""},
		{begin.AddDate(0, 0, 1), 240, "trial"},
		{expiry.Add(-time.Second), 360, "trial"},
		{expiry, 260, "trial"},
		{next.Add(-time.Second), 260, "trial"},
		{next, 500, "premium"},
		{next.AddDate(0, 0, 1), 400, "premium"},
		{next.AddDate(0, 0, 2), 120, ""},
	} {
		got, enforced, _, err := quota.EffectiveLimit(ctx, account, rule.Resource, tc.at)
		require.NoError(t, err)
		assert.Equal(t, tc.limit, got, "at %v", tc.at)
		assert.Equal(t, tc.limit >= 0, enforced)
		plan, err := quota.ActivePlanAt(ctx, account, tc.at)
		require.NoError(t, err)
		if tc.plan == "" {
			assert.Nil(t, plan)
		} else {
			require.NotNil(t, plan)
			assert.Equal(t, tc.plan, plan.Plan)
		}
	}
	usage, err := quota.GetUsage(ctx, account, rule.Resource, "2026-01")
	require.NoError(t, err)
	assert.Equal(t, limit, usage.Limit)
	assert.Equal(t, version, usage.PolicyVersion)
	summary, err := quota.Summary(ctx, account, "2026-01")
	require.NoError(t, err)
	assert.Contains(t, summary, usage)
}

func TestQuotaPolicyHistoricalTransfer(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	at := time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(at)()
	e := &enterprise.Enterprise{Slug: "quota-old", Name: "Enterprise", CreatorID: 1}
	require.NoError(t, db.Insert(ctx, e))
	member := &enterprise.Org{EnterpriseID: e.ID, OrgID: 3}
	require.NoError(t, db.Insert(ctx, member))
	p := quota.Policy{EnterpriseID: e.ID, OwnerID: 3, Resource: "runner_seconds", Mode: "hard", Limit: 90, Share: 75}
	require.NoError(t, quota.SetPolicy(ctx, 1, p, "reserve"))
	detached := at.AddDate(0, 1, 0)
	timeutil.MockSet(detached)
	require.NoError(t, quota.TransferOwner(ctx, 3, e.ID, 0, 1, detached))
	require.NoError(t, quota.RemoveChildPolicies(ctx, e.ID, 3, 1))
	_, err := db.DeleteByBean(ctx, member)
	require.NoError(t, err)
	timeutil.MockSet(detached.AddDate(0, 0, 1))
	for _, instant := range []time.Time{at, detached} {
		historical, err := quota.WithQuotaPolicies(ctx, quota.Account{EnterpriseID: e.ID}, instant)
		require.NoError(t, err)
		shares, err := quota.ProtectedShares(historical, e.ID, 0, p.Resource, instant)
		require.NoError(t, err)
		limit, hard, _, err := quota.EffectiveLimit(historical, quota.Account{OwnerID: 3}, p.Resource, instant)
		require.NoError(t, err)
		if instant == at {
			assert.Equal(t, int64(75), shares[3])
			assert.Equal(t, int64(90), limit)
			assert.True(t, hard)
		} else {
			assert.Empty(t, shares)
			assert.Equal(t, int64(-1), limit)
			assert.False(t, hard)
		}
	}
}
