// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner_test

import (
	"testing"
	"time"

	cloud "gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCloudGroupPricing(t *testing.T) {
	a := prepareCloudAccount(t)
	ctx := t.Context()
	at := time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(at)()
	b := &cloud.Account{Name: "second account", Provider: "aliyun", Enabled: true}
	require.NoError(t, cloud.SaveAccount(ctx, b, testAccess, testSecret))
	p := newCloudPool(a.ID)
	p.BillingGroup = "Cloud-8Core"
	p.PriceMode, p.MarkupBPS = "markup", 1000
	require.NoError(t, cloud.SavePool(ctx, p))
	assert.Equal(t, "cloud-8core", p.BillingGroup)
	other := newCloudPool(b.ID)
	other.Label, other.BillingGroup, other.AllowLong = "cloud-second", p.BillingGroup, false
	other.PriceMode, other.HourlyMicros, other.MarkupBPS = "markup", 7200, 2000
	require.NoError(t, cloud.SavePool(ctx, other))
	draft := newCloudPool(a.ID)
	draft.Enabled, draft.Label, draft.BillingGroup, draft.HourlyMicros = false, "cloud-draft", p.BillingGroup, 99999
	require.NoError(t, cloud.SavePool(ctx, draft))

	prices, err := cloud.GroupPrices(ctx)
	require.NoError(t, err)
	require.Len(t, prices, 2)
	assert.Equal(t, p.BillingGroup, prices[0].Group)
	assert.False(t, prices[0].Extended)
	assert.EqualValues(t, 8640, prices[0].HourlyMicros)
	require.Len(t, prices[0].Pools, 2)
	assert.True(t, prices[1].Extended)
	assert.EqualValues(t, 7920, prices[1].HourlyMicros)
	require.Len(t, prices[1].Pools, 1)
	assert.Equal(t, p.ID, prices[1].Pools[0].ID)

	selected, err := cloud.GetGroupPrice(ctx, "CLOUD-BUILD", false)
	require.NoError(t, err)
	require.Len(t, selected.Pools, 1)
	assert.Equal(t, p.ID, selected.Pools[0].ID)
	assert.EqualValues(t, 8640, selected.HourlyMicros)
	_, err = cloud.GetGroupPrice(ctx, other.Label, true)
	require.ErrorIs(t, err, util.ErrNotExist)
	_, err = cloud.GetGroupPrice(ctx, draft.Label, false)
	require.ErrorIs(t, err, util.ErrNotExist)
	preview, err := cloud.PreviewGroupPrice(ctx, draft, false)
	require.NoError(t, err)
	assert.Len(t, preview.Pools, 3)
	assert.EqualValues(t, 149999, preview.HourlyMicros)
	assert.False(t, draft.Enabled)
	other.HourlyMicros = 1000
	preview, err = cloud.PreviewGroupPrice(ctx, other, false)
	require.NoError(t, err)
	assert.Len(t, preview.Pools, 2)
	assert.EqualValues(t, 3960, preview.HourlyMicros, "preview must replace the old maximum")
	require.NoError(t, cloud.SavePool(ctx, other))

	lease := newCloudLease(p, 42, at, 10)
	lease.Label, lease.BillingGroup, lease.BilledHourlyMicros = p.Label, selected.Group, selected.HourlyMicros
	require.ErrorIs(t, cloud.Reserve(ctx, lease, p.Revision), cloud.ErrConflict, "a price change on a different account invalidates the quote")
	lease.BilledHourlyMicros = preview.HourlyMicros
	lease.Label = other.Label
	require.ErrorIs(t, cloud.Reserve(ctx, lease, p.Revision), cloud.ErrConflict)
	lease.Label = p.BillingGroup
	require.NoError(t, cloud.Reserve(ctx, lease, p.Revision))
	assert.Equal(t, p.BillingGroup, lease.Label)
	assert.EqualValues(t, 3960, lease.BilledHourlyMicros)
	assert.EqualValues(t, 3600, lease.HourlyMicros)
	assert.EqualValues(t, 1000, lease.MultiplierMilli)

	other.HourlyMicros = 7200
	require.NoError(t, cloud.SavePool(ctx, other))
	direct := newCloudLease(p, 43, at, 5)
	direct.Label = p.Label
	require.NoError(t, cloud.Reserve(ctx, direct, p.Revision))
	assert.EqualValues(t, 8640, direct.BilledHourlyMicros)
	assert.Equal(t, p.Label, direct.Label)
	assert.Equal(t, p.BillingGroup, direct.BillingGroup)
	stable, err := cloud.GetLease(ctx, lease.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 3960, stable.BilledHourlyMicros)
	require.NoError(t, cloud.SetAccountEnabled(ctx, b.ID, b.Revision, false))
	after, err := cloud.GetGroupPrice(ctx, p.BillingGroup, false)
	require.NoError(t, err)
	require.Len(t, after.Pools, 1)
	assert.EqualValues(t, 3960, after.HourlyMicros)
}

func TestCloudGroupLabelNamespace(t *testing.T) {
	a := prepareCloudAccount(t)
	ctx := t.Context()
	p := newCloudPool(a.ID)
	p.BillingGroup = "group-a"
	require.NoError(t, cloud.SavePool(ctx, p))
	alias := newCloudPool(a.ID)
	alias.Label, alias.BillingGroup = p.BillingGroup, "group-b"
	require.ErrorIs(t, cloud.SavePool(ctx, alias), util.ErrAlreadyExist)
	alias.Label, alias.BillingGroup = "other", p.Label
	require.ErrorIs(t, cloud.SavePool(ctx, alias), util.ErrAlreadyExist)
	alias.Label, alias.BillingGroup = p.BillingGroup, ""
	require.NoError(t, cloud.SavePool(ctx, alias))
	assert.Equal(t, p.BillingGroup, cloud.GroupName(alias))
	group, err := cloud.GetGroupPrice(ctx, p.BillingGroup, false)
	require.NoError(t, err)
	assert.Len(t, group.Pools, 2)
	alias.BillingGroup = "other"
	require.ErrorIs(t, cloud.SavePool(ctx, alias), util.ErrAlreadyExist)
}

func TestCloudEgressBudgetAndSnapshots(t *testing.T) {
	a := prepareCloudAccount(t)
	ctx := t.Context()
	at := time.Date(2026, 1, 31, 23, 59, 40, 0, time.UTC)
	defer timeutil.MockSet(at)()
	p := newCloudPool(a.ID)
	p.EgressCostMicros, p.MonthlyBudgetMicros = 100, 119
	require.NoError(t, cloud.SavePool(ctx, p))
	l := newCloudLease(p, 901, at, 40)
	_, l.EgressTokenHash = cloud.NewEgressToken()
	l.EgressLimitBytes, l.EgressGBMicros, l.EgressCostMicros = quota.BillingGB, quota.CNYUnit, 100
	l.BillingGroup, l.BilledHourlyMicros = cloud.GroupName(p), 5400
	stale := *l
	stale.EgressLimitBytes--
	require.ErrorIs(t, cloud.Reserve(ctx, &stale, p.Revision), cloud.ErrConflict)
	stale = *l
	stale.EgressGBMicros--
	require.ErrorIs(t, cloud.Reserve(ctx, &stale, p.Revision), cloud.ErrConflict)
	stale = *l
	stale.EgressCostMicros--
	require.ErrorIs(t, cloud.Reserve(ctx, &stale, p.Revision), cloud.ErrConflict)
	require.ErrorIs(t, cloud.Reserve(ctx, l, p.Revision), cloud.ErrUnavailable)
	p.MonthlyBudgetMicros = 120
	require.NoError(t, cloud.SavePool(ctx, p))
	require.NoError(t, cloud.Reserve(ctx, l, p.Revision))
	assert.EqualValues(t, 140, l.ReservedMicros)
	assert.True(t, l.PublicEgress)

	l.EgressBytes, l.EgressReportedUnix = quota.BillingGB/4, at.Unix()+10
	require.NoError(t, cloud.SaveLease(ctx, l))
	jan, err := cloud.GetPoolUsage(ctx, p.ID, at.Add(10*time.Second))
	require.NoError(t, err)
	assert.Equal(t, cloud.PoolUsage{Active: 1, AccruedMicros: 35, ReservedMicros: 85}, jan)
	bad := *l
	bad.EgressBytes--
	require.ErrorIs(t, cloud.SaveLease(ctx, &bad), cloud.ErrConflict)
	rows, total, err := cloud.ListLeases(ctx, cloud.LeaseFilter{Active: true})
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, rows, 1)
	assert.Empty(t, rows[0].EgressTokenHash)
	assert.Empty(t, rows[0].EgressMonthlyJSON)
	view, err := cloud.LeasesByJobIDs(ctx, []int64{l.JobID})
	require.NoError(t, err)
	require.NotNil(t, view[l.JobID])
	assert.Equal(t, l.EgressLimitBytes, view[l.JobID].EgressLimitBytes)
	assert.Equal(t, l.EgressBytes, view[l.JobID].EgressBytes)
	assert.Empty(t, view[l.JobID].EgressTokenHash)
	assert.Empty(t, view[l.JobID].EgressMonthlyJSON)

	// An independent provider sample must survive a stale controller copy and
	// must never be added to the budget a second time.
	_, err = db.GetEngine(ctx).ID(l.ID).Cols("provider_egress_bytes", "egress_monitor_state").Update(&cloud.Lease{ProviderEgressBytes: 999999999, EgressMonitorState: "partial"})
	require.NoError(t, err)
	l.EgressBytes, l.EgressReportedUnix = quota.BillingGB/2, at.Unix()+25
	l.State = cloud.StateReleasing
	require.NoError(t, cloud.SaveLease(ctx, l))
	feb, err := cloud.GetPoolUsage(ctx, p.ID, at.Add(25*time.Second))
	require.NoError(t, err)
	assert.Equal(t, cloud.PoolUsage{Active: 1, AccruedMicros: 30, ReservedMicros: 65, RemainingMicros: 25}, feb)
	l.EgressFinalUnix = l.EgressReportedUnix
	require.NoError(t, cloud.SaveLease(ctx, l))
	feb, err = cloud.GetPoolUsage(ctx, p.ID, at.Add(25*time.Second))
	require.NoError(t, err)
	assert.EqualValues(t, 15, feb.ReservedMicros)
	bad = *l
	bad.EgressBytes++
	require.ErrorIs(t, cloud.SaveLease(ctx, &bad), cloud.ErrConflict)
	l.State, l.ReleasedUnix = cloud.StateReleased, at.Unix()+30
	require.NoError(t, cloud.SaveLease(ctx, l))
	saved, err := cloud.GetLease(ctx, l.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 80, saved.AccruedMicros)
	assert.EqualValues(t, 999999999, saved.ProviderEgressBytes)
	assert.Equal(t, "partial", saved.EgressMonitorState)
	assert.Empty(t, saved.EgressTokenHash)
	assert.JSONEq(t, `{"2026-01":250000000,"2026-02":250000000}`, saved.EgressMonthlyJSON)
	jan, err = cloud.GetPoolUsage(ctx, p.ID, at.Add(19*time.Second))
	require.NoError(t, err)
	assert.EqualValues(t, 44, jan.AccruedMicros)
	feb, err = cloud.GetPoolUsage(ctx, p.ID, at.Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, cloud.PoolUsage{AccruedMicros: 35, RemainingMicros: 85}, feb)
}

func TestCloudEgressMidnightRelease(t *testing.T) {
	a := prepareCloudAccount(t)
	ctx := t.Context()
	at := time.Date(2026, 1, 31, 23, 59, 59, 0, time.UTC)
	defer timeutil.MockSet(at)()
	p := newCloudPool(a.ID)
	require.NoError(t, cloud.SavePool(ctx, p))
	l := newCloudLease(p, 902, at, 10)
	l.EgressCostMicros = 100
	require.ErrorIs(t, cloud.Reserve(ctx, l, p.Revision), cloud.ErrConflict)
	p.EgressCostMicros = 100
	require.NoError(t, cloud.SavePool(ctx, p))
	_, l.EgressTokenHash = cloud.NewEgressToken()
	l.EgressLimitBytes, l.EgressGBMicros = quota.BillingGB, quota.CNYUnit
	require.NoError(t, cloud.Reserve(ctx, l, p.Revision))
	l.EgressBytes, l.EgressReportedUnix = 1, at.Unix()
	require.NoError(t, cloud.SaveLease(ctx, l))
	bad := *l
	bad.EgressBytes = l.EgressLimitBytes + 1
	require.ErrorIs(t, cloud.SaveLease(ctx, &bad), util.ErrInvalidArgument)
	l.EgressBytes, l.EgressReportedUnix = quota.BillingGB/4, at.Unix()+1
	l.EgressFinalUnix, l.ReleasedUnix, l.State = l.EgressReportedUnix, l.EgressReportedUnix, cloud.StateReleased
	require.NoError(t, cloud.SaveLease(ctx, l))
	// A single byte already cost one micro in January. The cumulative
	// quarter-GB charge is 25 micros, leaving 24 for February.
	assert.EqualValues(t, 26, l.AccruedMicros)
	feb, err := cloud.GetPoolUsage(ctx, p.ID, at.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, cloud.PoolUsage{AccruedMicros: 24, RemainingMicros: 976}, feb)
}
