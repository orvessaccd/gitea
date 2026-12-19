// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota_test

import (
	"fmt"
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

func setChargePrices(t *testing.T, at time.Time, edit func(*quota.RateCard)) {
	t.Helper()
	timeutil.MockSet(at)
	card, err := quota.PricesAt(t.Context(), at)
	require.NoError(t, err)
	edit(card)
	require.NoError(t, quota.SavePrices(t.Context(), 1, *card, "new tariff"))
}

func TestCNYChargeByUsageTime(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	a := quota.Account{OwnerID: 2}
	end := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	start := end.Add(-2 * time.Second)
	defer timeutil.MockSet(start)()
	setChargePrices(t, start, func(c *quota.RateCard) { c.UploadGBMicros = quota.CNYUnit })
	setChargePrices(t, start.Add(time.Second), func(c *quota.RateCard) { c.UploadGBMicros = 2 * quota.CNYUnit })
	setChargePrices(t, end.Add(time.Hour), func(c *quota.RateCard) { c.UploadGBMicros = 10 * quota.CNYUnit })
	event := quota.Event{OwnerID: 2, RepoID: 1, Resource: "upload_bytes", Amount: 4000, Start: start, At: end.Add(2 * time.Second), Key: "backfill"}
	for range 2 {
		require.NoError(t, quota.Record(ctx, event))
	}
	assert.Equal(t, int64(3), readUsage(t, a, quota.CNYMicros, "2026-01").Used)
	assert.Equal(t, int64(4), readUsage(t, a, quota.CNYMicros, "").Used)
	f := quota.EventFilter{Account: a, Resource: quota.CNYMicros, Month: "2026-01", Source: "upload_bytes"}
	rows, count, err := quota.ListEvents(ctx, f)
	require.NoError(t, err)
	require.Equal(t, int64(2), count)
	require.Len(t, rows, 2)
	assert.Equal(t, rows[0].ChargeOfID, rows[1].ChargeOfID)
	assert.Equal(t, "1000", rows[0].QuantityExact)
	assert.Equal(t, int64(2*quota.CNYUnit), rows[0].UnitPriceMicros)
	assert.Equal(t, int64(quota.CNYUnit), rows[1].UnitPriceMicros)
	require.ErrorIs(t, quota.Reverse(ctx, 1, a, rows[0].ID, "unlinked"), util.ErrInvalidArgument)
	for range 2 {
		require.NoError(t, quota.Reverse(ctx, 1, a, rows[0].ChargeOfID, "correct the first interval"))
	}
	require.NoError(t, quota.Recalculate(ctx, a, f.Month))
	assert.Zero(t, readUsage(t, a, quota.CNYMicros, f.Month).Used)
	assert.Zero(t, readUsage(t, a, event.Resource, f.Month).Used)
	assert.Equal(t, int64(4), readUsage(t, a, quota.CNYMicros, "").Used)
	rows, count, err = quota.ListEvents(ctx, f)
	require.NoError(t, err)
	require.Equal(t, int64(4), count)
	assert.Equal(t, int64(-2), rows[0].Amount)
	assert.Equal(t, "-1000", rows[0].QuantityExact)
}

func TestCNYChargeLateTransfer(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	at := time.Date(2026, 1, 12, 12, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(at)()
	before, after := &enterprise.Enterprise{Slug: "before"}, &enterprise.Enterprise{Slug: "after"}
	require.NoError(t, db.Insert(ctx, before, after))
	member := &enterprise.Org{EnterpriseID: before.ID, OrgID: 3}
	require.NoError(t, db.Insert(ctx, member))
	require.NoError(t, quota.TransferOwner(ctx, member.OrgID, before.ID, after.ID, 1, at))
	_, err := db.GetEngine(ctx).ID(member.OrgID).Cols("enterprise_id").Update(&enterprise.Org{EnterpriseID: after.ID})
	require.NoError(t, err)
	timeutil.MockSet(at.Add(time.Hour))
	price := int64(1750000)
	e := quota.Event{
		Key: "late:transfer", Resource: quota.RunnerEgressBytes, OwnerID: member.OrgID, UnitPriceMicros: &price,
		Amount: 2 * quota.BillingGB, Start: at.Add(-time.Minute), At: at.Add(time.Minute),
	}
	require.NoError(t, quota.Record(ctx, e))
	oldPool, newPool := quota.Account{EnterpriseID: before.ID}, quota.Account{EnterpriseID: after.ID}
	assert.Equal(t, price, readUsage(t, oldPool, quota.CNYMicros, "").Used)
	assert.Equal(t, price, readUsage(t, newPool, quota.CNYMicros, "").Used)
	original, ok, err := quota.FindEventByKey(ctx, e.Key)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, quota.Reverse(ctx, 1, oldPool, original.ID, "correct pre-transfer usage"))
	assert.Zero(t, readUsage(t, oldPool, quota.CNYMicros, "").Used)
	assert.Equal(t, price, readUsage(t, newPool, quota.CNYMicros, "").Used)
	assert.Equal(t, price, readUsage(t, quota.Account{OwnerID: member.OrgID}, quota.CNYMicros, "").Used)
}

func TestCNYChargePoolRemainders(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	ent := &enterprise.Enterprise{Slug: "currency", TimeZone: "UTC"}
	require.NoError(t, db.Insert(ctx, ent))
	require.NoError(t, db.Insert(ctx, &enterprise.Org{EnterpriseID: ent.ID, OrgID: 3}, &enterprise.Org{EnterpriseID: ent.ID, OrgID: 6}))
	pool, first, second := quota.Account{EnterpriseID: ent.ID}, quota.Account{OwnerID: 3}, quota.Account{OwnerID: 6}
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{EnterpriseID: ent.ID, Resource: quota.CNYMicros, Limit: 1, Mode: "hard"}, "shared budget"))
	for _, org := range []quota.Account{first, second} {
		require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: org.OwnerID, Resource: quota.RunnerEgressBytes, Amount: 600}))
		assert.Zero(t, readUsage(t, org, quota.CNYMicros, "").Used)
	}
	assert.Equal(t, int64(1), readUsage(t, pool, quota.CNYMicros, "").Used)
	require.ErrorIs(t, quota.Check(ctx, first.OwnerID, quota.RunnerEgressBytes, 1), quota.ErrExceeded)
	require.NoError(t, quota.Recalculate(ctx, pool, "2026-01"))
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: first.OwnerID, Resource: quota.RunnerEgressBytes, Amount: 400}))
	assert.Equal(t, int64(1), readUsage(t, first, quota.CNYMicros, "").Used)
	assert.Equal(t, int64(1), readUsage(t, pool, quota.CNYMicros, "").Used)
	f := quota.EventFilter{Account: pool, Resource: quota.CNYMicros}
	rows, _, err := quota.ListEvents(ctx, f)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	assert.Equal(t, int64(0), rows[0].Amount)
	assert.Equal(t, int64(1), rows[1].Amount)
	ownerEntry, err := quota.GetEvent(ctx, first, rows[0].ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), ownerEntry.Amount)
	groups, err := quota.GroupUsage(ctx, f, "source")
	require.NoError(t, err)
	require.Len(t, groups, 1)
	assert.Equal(t, int64(1), groups[0].Amount)
	require.NoError(t, quota.Reverse(ctx, 1, pool, rows[0].ChargeOfID, "correct owner"))
	assert.Zero(t, readUsage(t, first, quota.CNYMicros, "").Used)
	assert.Equal(t, int64(1), readUsage(t, pool, quota.CNYMicros, "").Used)
	timeutil.MockSet(now.AddDate(0, 1, 0))
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: first.OwnerID, Resource: quota.RunnerEgressBytes, Amount: 800}))
	assert.Zero(t, readUsage(t, first, quota.CNYMicros, "").Used)
	assert.Zero(t, readUsage(t, pool, quota.CNYMicros, "").Used)
}

func TestCNYChargeAdmission(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, 2, 3, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	setChargePrices(t, now, func(c *quota.RateCard) {
		c.RunnerHourlyMicros, c.UploadGBMicros = 3600, quota.CNYUnit
	})
	a := quota.Account{OwnerID: 2}
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 2, Resource: quota.CNYMicros, Limit: 2, Mode: "hard"}, "budget"))
	hourly := int64(7200)
	require.NoError(t, quota.CheckCharge(ctx, 2, "runner_seconds", 1, hourly))
	require.ErrorIs(t, quota.CheckCloudCharges(ctx, 2, hourly, quota.CNYUnit), quota.ErrExceeded)
	event := quota.Event{OwnerID: 2, Resource: "runner_seconds", Amount: 3, RawAmount: 1, UnitPriceMicros: &hourly, Key: "claim:1"}
	for range 2 {
		require.NoError(t, quota.Reserve(ctx, event, now.Add(time.Hour)))
	}
	u := readUsage(t, a, quota.CNYMicros, "")
	assert.Equal(t, int64(2), u.Reserved)
	assert.Zero(t, u.Used)
	summary, err := quota.Summary(ctx, a, "")
	require.NoError(t, err)
	assert.Equal(t, u, summary[0])
	hard, err := quota.HasHardLimit(ctx, 2, "upload_bytes")
	require.NoError(t, err)
	assert.True(t, hard)
	err = quota.Consume(ctx, quota.Event{OwnerID: 2, Resource: "upload_bytes", Amount: 1})
	require.ErrorIs(t, err, quota.ErrExceeded)
	assert.Equal(t, quota.CNYMicros, quota.ExceededResource(fmt.Errorf("upload: %w", err)))
	assert.Empty(t, quota.ExceededResource(quota.ErrSuspended))
	require.NoError(t, quota.Check(ctx, 2, "download_bytes", 1))
	require.NoError(t, quota.CheckCloudCharges(ctx, 2, 0, 0))
	event.Amount, event.RawAmount = 9, 3
	for range 2 {
		require.NoError(t, quota.Settle(ctx, event.Key, event))
	}
	u = readUsage(t, a, quota.CNYMicros, "")
	assert.Zero(t, u.Reserved)
	assert.Equal(t, int64(6), u.Used)
	assert.Equal(t, int64(9), readUsage(t, a, event.Resource, "").Used)
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: 2, Resource: event.Resource, RawAmount: 100, RunnerClass: "self"}))
	assert.Equal(t, int64(6), readUsage(t, a, quota.CNYMicros, "").Used)
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: 2, Resource: event.Resource, RawAmount: 2, Amount: 4, MultiplierMilli: 2000}))
	assert.Equal(t, int64(10), readUsage(t, a, quota.CNYMicros, "").Used)
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 2, Resource: quota.RunnerEgressBytes, Mode: "disabled"}, "no egress"))
	err = quota.CheckCloudCharges(ctx, 2, 0, 0)
	require.ErrorIs(t, err, quota.ErrExceeded)
	assert.Equal(t, quota.RunnerEgressBytes, quota.ExceededResource(err))
}

func TestCNYChargeOpenStorage(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	a := quota.Account{OwnerID: 2}
	end := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	start := end.Add(-time.Hour)
	defer timeutil.MockSet(start)()
	setChargePrices(t, start, func(c *quota.RateCard) { c.StorageGBHourMicros = quota.CNYUnit })
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 2, Resource: quota.CNYMicros, Limit: 750000, Mode: "hard"}, "budget"))
	file := quota.Event{OwnerID: a.OwnerID, RepoID: 1, Resource: "git_bytes", Amount: quota.BillingGB}
	require.NoError(t, quota.SetGauge(ctx, file))
	setChargePrices(t, start.Add(30*time.Minute), func(c *quota.RateCard) { c.StorageGBHourMicros = 3 * quota.CNYUnit })
	now := end.Add(15 * time.Minute)
	timeutil.MockSet(now)
	assert.Equal(t, int64(2*quota.CNYUnit), readUsage(t, a, quota.CNYMicros, "2026-01").Used)
	live := readUsage(t, a, quota.CNYMicros, "")
	assert.Equal(t, int64(750000), live.Used)
	require.ErrorIs(t, quota.Check(ctx, a.OwnerID, file.Resource, 1), quota.ErrExceeded)
	summary, err := quota.Summary(ctx, a, "")
	require.NoError(t, err)
	assert.Equal(t, live, summary[0])
	balances, count, err := quota.ListBalances(ctx, "2026-02", quota.CNYMicros, 1, 10)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	assert.Equal(t, live.Used, balances[0].Used)
	filter := quota.EventFilter{Account: a, Month: "2026-01", Resource: quota.CNYMicros, Source: "storage_byte_seconds"}
	frozen, err := quota.FreezeEvents(ctx, filter)
	require.NoError(t, err)
	rows, count, err := quota.ListEvents(ctx, frozen)
	require.NoError(t, err)
	require.Equal(t, int64(2), count)
	assert.Zero(t, rows[0].ID)
	assert.Equal(t, int64(2*quota.CNYUnit), rows[0].Amount+rows[1].Amount)
	for range 2 {
		require.NoError(t, quota.Sweep(ctx, now))
	}
	alerts, err := quota.ListAlerts(ctx, a, 10)
	require.NoError(t, err)
	require.Len(t, alerts, 2)
	assert.Equal(t, quota.CNYMicros, alerts[0].Resource)
	rows, _, err = quota.ListEvents(ctx, filter)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	assert.Positive(t, rows[0].ID)
	assert.Equal(t, int64(2*quota.CNYUnit), rows[0].Amount+rows[1].Amount)
	rows, _, err = quota.ListEvents(ctx, frozen)
	require.NoError(t, err)
	assert.Zero(t, rows[0].ID)
	file.Amount = 0
	require.NoError(t, quota.SetGauge(ctx, file))
	assert.Equal(t, live.Used, readUsage(t, a, quota.CNYMicros, "").Used)
	require.NoError(t, quota.Record(ctx, quota.Event{
		OwnerID: 2, Resource: "storage_byte_seconds", AmountExact: "13392000000000000000",
	}))
	assert.Equal(t, live.Used+3_720_000*3*quota.CNYUnit, readUsage(t, a, quota.CNYMicros, "").Used)
}
