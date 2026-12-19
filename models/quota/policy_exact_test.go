// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota_test

import (
	"math"
	"strings"
	"testing"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaPolicyExactStorage(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	const (
		resource    = "storage_byte_seconds"
		fiveTBMonth = "13392000000000000000" // 5 TB for all 744 hours in January.
		bonus       = "10000000000000000000"
	)
	owner := quota.Account{OwnerID: 2}
	rule := quota.Policy{Plan: "enterprise", Resource: resource, Mode: "hard", Limit: 1, LimitExact: fiveTBMonth}
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "large storage plan"))
	require.NoError(t, quota.AssignPlan(ctx, 1, owner, rule.Plan, 0, "assign"))
	effective := func(at time.Time, want string) {
		t.Helper()
		limit, raw, hard, _, mode, err := quota.EffectiveLimitExact(ctx, owner, resource, at)
		require.NoError(t, err)
		assert.Equal(t, int64(math.MaxInt64), limit)
		assert.Equal(t, want, raw)
		assert.Equal(t, "hard", mode)
		assert.True(t, hard)
	}
	effective(now, fiveTBMonth)
	report := func(raw string) {
		t.Helper()
		require.NoError(t, quota.ObserveUsage(ctx, owner, quota.Usage{Resource: resource, Month: "2026-01", Used: math.MaxInt64, UsedExact: raw}, now))
	}
	report("10713599999999999999") // One byte-second short of 80%.
	alerts, err := quota.ListAlerts(ctx, owner, 10)
	require.NoError(t, err)
	assert.Empty(t, alerts)
	report("10713600000000000000")
	report("12052799999999999999")
	report("12052800000000000000")
	report(fiveTBMonth)
	alerts, err = quota.ListAlerts(ctx, owner, 10)
	require.NoError(t, err)
	require.Len(t, alerts, 3)
	assert.Equal(t, []int64{100, 90, 80}, []int64{alerts[0].Threshold, alerts[1].Threshold, alerts[2].Threshold})
	assert.Equal(t, fiveTBMonth, alerts[2].LimitExact)
	assert.Equal(t, "10713600000000000000", alerts[2].UsedExact)

	timeutil.MockSet(now.AddDate(0, 0, 1))
	g := quota.Grant{OwnerID: 2, Resource: resource, AmountExact: bonus, Reason: "extra capacity"}
	adjustment, err := quota.CreateGrant(ctx, 1, g, true)
	require.NoError(t, err)
	assert.Equal(t, int64(math.MaxInt64), adjustment.Amount)
	assert.Equal(t, bonus, adjustment.AmountExact)
	effective(now.AddDate(0, 0, 1), "23392000000000000000")
	januaryEnd := now.AddDate(0, 1, 0).Add(-time.Second)
	timeutil.MockSet(now.AddDate(0, 1, 0))
	g.AmountExact = "-" + bonus
	_, err = quota.CreateGrant(ctx, 2, g, false)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	_, err = quota.CreateGrant(ctx, 1, g, true)
	require.NoError(t, err)
	effective(now.AddDate(0, 1, 0), fiveTBMonth)
	effective(now, fiveTBMonth)
	effective(januaryEnd, "23392000000000000000")
	usage, err := quota.GetUsage(ctx, owner, resource, "2026-01")
	require.NoError(t, err)
	assert.Equal(t, "23392000000000000000", usage.LimitExact)
	assert.Equal(t, usage.LimitExact, usage.RemainingExact)
	changes, err := quota.ListPolicyChanges(ctx, owner, 1)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.Contains(t, changes[0].After, "amount=-"+bonus)
	assert.Equal(t, changes[0].CreatedUnix, changes[0].EffectiveUnix)
}

func TestQuotaPolicyExactShares(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	e := &enterprise.Enterprise{Slug: "large-pool", Name: "Pool", CreatorID: 1}
	require.NoError(t, db.Insert(ctx, e))
	require.NoError(t, db.Insert(ctx, &enterprise.Org{EnterpriseID: e.ID, OrgID: 3}, &enterprise.Org{EnterpriseID: e.ID, OrgID: 6}))
	const resource = "storage_byte_seconds"
	pool := quota.Policy{Resource: resource, EnterpriseID: e.ID, Mode: "hard", LimitExact: "26000000000000000000"}
	require.NoError(t, quota.SetPolicy(ctx, 1, pool, "pool"))
	child := quota.Policy{Resource: resource, EnterpriseID: e.ID, OwnerID: 3, Mode: "hard", LimitExact: "14000000000000000000", ShareExact: "14000000000000000001"}
	require.ErrorIs(t, quota.SetPolicy(ctx, 1, child, "larger than child limit"), util.ErrInvalidArgument)
	child.ShareExact = "13000000000000000000"
	require.NoError(t, quota.SetPolicy(ctx, 1, child, "first half"))
	child.OwnerID, child.ShareExact = 6, "13000000000000000001"
	require.ErrorIs(t, quota.SetPolicy(ctx, 1, child, "one byte-second too many"), util.ErrInvalidArgument)
	child.ShareExact = "13000000000000000000"
	require.NoError(t, quota.SetPolicy(ctx, 1, child, "second half"))
	shares, err := quota.ProtectedSharesExact(ctx, e.ID, 3, resource, now)
	require.NoError(t, err)
	require.Len(t, shares, 1)
	assert.Equal(t, child.ShareExact, shares[6].String())
	site := quota.Policy{Resource: resource, OwnerID: 3, Mode: "hard", LimitExact: "15000000000000000000"}
	require.NoError(t, quota.SetPolicy(ctx, 1, site, "organization site maximum"))
	got, err := quota.GetUsage(ctx, quota.Account{OwnerID: 3}, resource, "")
	require.NoError(t, err)
	assert.Equal(t, child.LimitExact, got.LimitExact)
	assert.Equal(t, child.ShareExact, got.SharedRemainingExact)
	assert.Equal(t, child.ShareExact, got.RemainingExact)
	_, err = quota.CreateGrant(ctx, 1, quota.Grant{Resource: resource, EnterpriseID: e.ID, Amount: -1, Reason: "would overallocate"}, true)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
}

func TestQuotaPolicyModesAndExactValidation(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	rule := quota.Policy{Resource: "storage_byte_seconds", OwnerID: 2, Mode: "hard"}
	for _, invalid := range []string{"-0", "-10", "1.5", "1e3", "+42", strings.Repeat("1", 49)} {
		rule.LimitExact = invalid
		require.ErrorIs(t, quota.SetPolicy(ctx, 1, rule, "invalid"), util.ErrInvalidArgument)
	}
	rule.Resource, rule.LimitExact = "git_bytes", "100"
	require.ErrorIs(t, quota.SetPolicy(ctx, 1, rule, "invalid units"), util.ErrInvalidArgument)
	_, err := quota.CreateGrant(ctx, 1, quota.Grant{OwnerID: 2, Resource: rule.Resource, AmountExact: "100", Reason: "invalid units"}, true)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	rule.Resource, rule.LimitExact = "storage_byte_seconds", "000042"
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "normalize"))
	owner := quota.Account{OwnerID: rule.OwnerID}
	rows, err := quota.ListPolicies(ctx, owner)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, int64(42), rows[0].Limit)
	assert.Empty(t, rows[0].LimitExact)
	rule.LimitExact = ""
	for _, mode := range []string{"hard", "disabled", "soft", "notify", "track", "unlimited"} {
		rule.Mode = mode
		require.NoError(t, quota.SetPolicy(ctx, 1, rule, "switch mode"))
		usage, err := quota.GetUsage(ctx, owner, rule.Resource, "")
		require.NoError(t, err)
		assert.Equal(t, mode, usage.Mode)
		assert.Equal(t, mode == "hard" || mode == "disabled", usage.Hard)
		assert.Empty(t, usage.LimitExact)
	}
}
