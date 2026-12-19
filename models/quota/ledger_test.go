// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readUsage(t *testing.T, a quota.Account, resource, month string) quota.Usage {
	t.Helper()
	u, err := quota.GetUsage(t.Context(), a, resource, month)
	require.NoError(t, err)
	return u
}

func TestQuotaStorageIntegration(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	a := quota.Account{OwnerID: 50}
	at := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(at.Add(time.Hour))()
	e := quota.Event{Key: "upload", OwnerID: 50, RepoID: 12, Resource: "git_bytes", Amount: 10_000_000_000, At: at.Add(-24 * time.Hour)}
	require.NoError(t, quota.SetGauge(ctx, e))
	require.NoError(t, quota.SetGauge(ctx, e))
	assert.Equal(t, int64(864_000_000_000_000), readUsage(t, a, "storage_byte_seconds", "2026-01").Used)
	assert.Equal(t, int64(36_000_000_000_000), readUsage(t, a, "storage_byte_seconds", "").Used)
	days, err := quota.GroupUsage(ctx, quota.EventFilter{Account: a, Resource: "storage_byte_seconds", Month: "2026-02"}, "day")
	require.NoError(t, err)
	require.Len(t, days, 1)
	assert.Equal(t, int64(36_000_000_000_000), days[0].Amount)
	for range 2 {
		require.NoError(t, quota.Sweep(ctx, at.Add(time.Hour)))
	}
	assert.Equal(t, int64(864_000_000_000_000), readUsage(t, a, "storage_byte_seconds", "2026-01").Used)
	assert.Equal(t, e.Amount, readUsage(t, a, "storage_bytes", "").Used)
	carried, count, err := quota.ListBalances(ctx, "2026-02", "storage_bytes", 1, 16)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	assert.Equal(t, e.Amount, carried[0].Used)
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 50, Resource: "storage_byte_seconds", Mode: "hard", Limit: 36_000_000_000_000}, "cap"))
	require.ErrorIs(t, quota.Check(ctx, 50, "attachment_bytes", 1), quota.ErrExceeded)
	e.Key, e.Amount, e.At = "delete", 0, at.Add(time.Hour)
	require.NoError(t, quota.SetGauge(ctx, e))
	require.NoError(t, quota.Sweep(ctx, at.Add(24*time.Hour)))
	assert.Equal(t, int64(0), readUsage(t, a, "storage_bytes", "").Used)
	assert.Equal(t, int64(10_000_000_000), readUsage(t, a, "storage_bytes", "").Peak)
	carried, count, err = quota.ListBalances(ctx, "2026-02", "storage_bytes", 1, 16)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	assert.Zero(t, carried[0].Used)
	require.NoError(t, quota.Recalculate(ctx, a, "2026-02"))
	assert.Equal(t, int64(36_000_000_000_000), readUsage(t, a, "storage_byte_seconds", "").Used)
	assert.Equal(t, int64(0), readUsage(t, a, "storage_bytes", "").Used)
	e.Key, e.Amount, e.At = "huge", 5_000_000_000_000, at
	e.RepoID = 13
	require.NoError(t, quota.SetGauge(ctx, e))
	require.NoError(t, quota.Sweep(ctx, at.Add(28*24*time.Hour)))
	u := readUsage(t, a, "storage_byte_seconds", "2026-02")
	assert.Equal(t, int64(math.MaxInt64), u.Used)
	assert.Equal(t, "12096036000000000000", u.UsedExact)
}

func TestQuotaReservationsAndSettlement(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(at.Add(2 * time.Minute))()
	a := quota.Account{OwnerID: 102}
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 102, Resource: "runner_seconds", Limit: 100, Mode: "hard"}, "budget"))
	e := quota.Event{Key: "claim", OwnerID: 102, ActorID: 7, Resource: "runner_seconds", Amount: 90, TaskID: 42}
	require.NoError(t, quota.Reserve(ctx, e, at.Add(time.Hour)))
	require.NoError(t, quota.Reserve(ctx, e, at.Add(time.Hour)))
	assert.Equal(t, int64(90), readUsage(t, a, "runner_seconds", "").Reserved)
	require.NoError(t, db.WithTx(ctx, func(ctx context.Context) error {
		other := e
		other.Key = "rejected"
		if !errors.Is(quota.Reserve(ctx, other, at.Add(time.Hour)), quota.ErrExceeded) {
			return errors.New("double booking")
		}
		return quota.Record(ctx, quota.Event{OwnerID: 102, Resource: "queued", Amount: 1})
	}))
	assert.Equal(t, int64(1), readUsage(t, a, "queued", "").Used)
	e.Start, e.At, e.Amount = at.Add(-time.Minute), at.Add(2*time.Minute), 180
	for range 2 {
		require.NoError(t, quota.Settle(ctx, "claim", e))
	}
	assert.Equal(t, int64(60), readUsage(t, a, "runner_seconds", "2025-12").Used)
	u := readUsage(t, a, "runner_seconds", "")
	assert.Equal(t, int64(120), u.Used)
	assert.Zero(t, u.Reserved)
	require.ErrorIs(t, quota.Check(ctx, 102, "runner_seconds", 1), quota.ErrExceeded)
	f := quota.EventFilter{Account: a, Resource: "runner_seconds", Month: "2026-01"}
	entries, count, err := quota.ListEvents(ctx, f)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	tasks, err := quota.GroupUsage(ctx, f, "task")
	require.NoError(t, err)
	require.Equal(t, []quota.Breakdown{{ID: 42, Label: "42", Amount: 120, AmountExact: "120"}}, tasks)
	for range 2 {
		require.NoError(t, quota.Reverse(ctx, 1, a, entries[0].ID, "adjust"))
	}
	actors, err := quota.GroupUsage(ctx, f, "actor")
	require.NoError(t, err)
	require.Equal(t, []quota.Breakdown{{ID: 7, Label: "7", Amount: 0, AmountExact: "0"}}, actors)
	e.Key, e.Amount, e.RawAmount, e.MultiplierMilli = "self", 0, 180, 0
	require.NoError(t, quota.Record(ctx, e))
	u = readUsage(t, a, "runner_seconds", "")
	assert.Zero(t, u.Used)
	assert.Equal(t, int64(120), u.RawUsed)
	days, err := quota.GroupUsage(ctx, f, "day")
	require.NoError(t, err)
	require.Len(t, days, 1)
	assert.Equal(t, "2026-01-01", days[0].Label)
	assert.Zero(t, days[0].Amount)
}

func TestQuotaCountGaugesDoNotResetOrAccrueStorage(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	a := quota.Account{OwnerID: 872}
	at := time.Date(2026, 1, 31, 23, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(at)()
	for _, resource := range []string{"attachment_count", "release_count"} {
		require.False(t, quota.IsMonthly(resource))
		require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: a.OwnerID, Resource: resource, Mode: "hard", Limit: 1}, "one"))
		require.NoError(t, quota.Consume(ctx, quota.Event{OwnerID: a.OwnerID, Resource: resource, Amount: 1}))
	}
	timeutil.MockSet(at.Add(2 * time.Hour))
	for _, resource := range []string{"attachment_count", "release_count"} {
		assert.Equal(t, int64(1), readUsage(t, a, resource, "").Used)
		require.ErrorIs(t, quota.Check(ctx, a.OwnerID, resource, 1), quota.ErrExceeded)
		require.NoError(t, quota.Consume(ctx, quota.Event{OwnerID: a.OwnerID, Resource: resource, Amount: -1}))
		assert.Zero(t, readUsage(t, a, resource, "").Used)
	}
	assert.Zero(t, readUsage(t, a, "storage_bytes", "").Used)
	assert.Zero(t, readUsage(t, a, "storage_byte_seconds", "").Used)
}

func TestQuotaStorageCoverageIncludesEmptyTime(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	start := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	baseline := start.Add(24 * time.Hour)
	now := baseline.Add(14 * 24 * time.Hour)
	defer timeutil.MockSet(now)()
	a := quota.Account{OwnerID: 910}
	require.NoError(t, db.Insert(ctx, &quota.Inventory{OwnerID: a.OwnerID, StartedUnix: baseline.Unix(), CheckedUnix: baseline.Unix()}))
	assert.False(t, quota.IsInventoryResource("cache_bytes"))
	assert.False(t, quota.IsInventoryResource("runner_seconds"))
	for _, resource := range []string{"git_bytes", "storage_bytes", "storage_byte_seconds", "repositories", "attachment_count", "release_count"} {
		assert.True(t, quota.IsInventoryResource(resource))
		assert.True(t, readUsage(t, a, resource, "2026-01").MeteredSince.IsZero())
		assert.Equal(t, baseline, readUsage(t, a, resource, "").MeteredSince)
	}
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: a.OwnerID, Resource: "git_bytes", Amount: 12, At: now.Add(-time.Hour)}))
	future := readUsage(t, a, "storage_byte_seconds", "2026-03")
	assert.Zero(t, future.Used)
	assert.True(t, future.MeteredSince.IsZero())
	rows, err := quota.Summary(ctx, a, "")
	require.NoError(t, err)
	for _, u := range rows {
		if quota.IsInventoryResource(u.Resource) {
			assert.Equal(t, baseline, u.MeteredSince)
		}
		if u.Resource == "storage_byte_seconds" {
			assert.Equal(t, int64(12*3600), u.Used)
		}
	}
	ent := &enterprise_model.Enterprise{Slug: "empty", CreatedUnix: timeutil.TimeStamp(baseline.Unix())}
	_, err = db.GetEngine(ctx).NoAutoTime().Insert(ent)
	require.NoError(t, err)
	pool := quota.Account{EnterpriseID: ent.ID}
	assert.Equal(t, baseline, readUsage(t, pool, "storage_byte_seconds", "").MeteredSince)
	next := start.AddDate(0, 1, 0)
	timeutil.MockSet(next.Add(time.Hour))
	assert.Equal(t, next, readUsage(t, a, "storage_byte_seconds", "").MeteredSince)
	assert.Equal(t, next, readUsage(t, pool, "storage_byte_seconds", "").MeteredSince)
}

func TestQuotaEnterpriseTransfer(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	at := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(at)()
	before := &enterprise_model.Enterprise{Slug: "before", TimeZone: "UTC"}
	after := &enterprise_model.Enterprise{Slug: "after", TimeZone: "UTC"}
	require.NoError(t, db.Insert(ctx, before, after))
	member := &enterprise_model.Org{OrgID: 101, EnterpriseID: before.ID}
	require.NoError(t, db.Insert(ctx, member))
	old := quota.Account{EnterpriseID: before.ID}
	dest := quota.Account{EnterpriseID: after.ID}
	e := quota.Event{OwnerID: 101, RepoID: 4, Resource: "lfs_bytes", Amount: 100, At: at.Add(-time.Hour)}
	require.NoError(t, quota.Consume(ctx, e))
	h := quota.Event{OwnerID: 101, Resource: "package_bytes", Amount: 40, At: e.At, Key: "pending"}
	require.NoError(t, quota.Reserve(ctx, h, at.Add(2*time.Hour)))
	capRule := quota.Policy{EnterpriseID: after.ID, Resource: "storage_bytes", Mode: "hard", Limit: 139}
	require.NoError(t, quota.SetPolicy(ctx, 1, capRule, "cap"))
	require.ErrorIs(t, quota.TransferOwner(ctx, 101, before.ID, after.ID, 1, at), quota.ErrExceeded)
	capRule.Limit = 150
	require.NoError(t, quota.SetPolicy(ctx, 1, capRule, "raise"))
	require.NoError(t, db.WithTx(ctx, func(ctx context.Context) error {
		if err := quota.TransferOwner(ctx, 101, before.ID, after.ID, 1, at); err != nil {
			return err
		}
		_, err := db.GetEngine(ctx).ID(101).Cols("enterprise_id").Update(&enterprise_model.Org{EnterpriseID: after.ID})
		return err
	}))
	defer timeutil.MockSet(at.Add(time.Hour))()
	assert.Zero(t, readUsage(t, old, "storage_bytes", "").Used)
	assert.Equal(t, int64(100), readUsage(t, dest, "storage_bytes", "").Used)
	assert.Equal(t, int64(40), readUsage(t, dest, "storage_bytes", "").Reserved)
	assert.Equal(t, int64(360000), readUsage(t, old, "storage_byte_seconds", "").Used)
	assert.Equal(t, int64(360000), readUsage(t, dest, "storage_byte_seconds", "").Used)
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: 101, Resource: "download_bytes", Amount: 21, Start: at.Add(-time.Minute), At: at.Add(time.Minute)}))
	assert.Equal(t, int64(10), readUsage(t, old, "download_bytes", "").Used)
	assert.Equal(t, int64(11), readUsage(t, dest, "download_bytes", "").Used)
	assert.Equal(t, int64(21), readUsage(t, quota.Account{OwnerID: 101}, "download_bytes", "").Used)
	require.ErrorIs(t, quota.Check(ctx, 101, "git_bytes", 11), quota.ErrExceeded)
	require.NoError(t, quota.Release(ctx, h.Key))
	require.NoError(t, quota.Check(ctx, 101, "git_bytes", 11))
}

func TestQuotaParallelAdmission(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 81, Resource: "concurrent", Mode: "hard", Limit: 1}, "one at a time"))
	results := make(chan error, 4)
	for i := range 4 {
		go func() {
			results <- quota.Consume(ctx, quota.Event{OwnerID: 81, Key: fmt.Sprintf("concurrent:%d", i), Resource: "concurrent", Amount: 1})
		}()
	}
	accepted := 0
	for range 4 {
		if err := <-results; err == nil {
			accepted++
		} else {
			assert.ErrorIs(t, err, quota.ErrExceeded)
		}
	}
	assert.Equal(t, 1, accepted)
}

func TestQuotaOpenIntervalsAndSnapshot(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	a := quota.Account{OwnerID: 813}
	at := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(at.Add(time.Hour))()
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: a.OwnerID, Mode: "notify", Resource: "storage_byte_seconds", Limit: 72000}, "watch"))
	for i := int64(1); i <= 2; i++ {
		require.NoError(t, quota.SetGauge(ctx, quota.Event{OwnerID: a.OwnerID, RepoID: i, Amount: 10, At: at, Resource: "git_bytes"}))
	}
	require.NoError(t, quota.Sweep(ctx, at.Add(time.Hour)))
	require.NoError(t, quota.Sweep(ctx, at.Add(time.Hour)))
	alerts, err := quota.ListAlerts(ctx, a, 10)
	require.NoError(t, err)
	require.Len(t, alerts, 1)
	assert.Equal(t, int64(72000), alerts[0].Used)
	live, total, err := quota.ListBalances(ctx, "2026-02", "storage_byte_seconds", 1, 30)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	assert.Equal(t, int64(72000), live[0].Used)
	f := quota.EventFilter{Account: a, Resource: "storage_byte_seconds", Month: "2026-02", Page: 1, PageSize: 1}
	frozen, err := quota.FreezeEvents(ctx, f)
	require.NoError(t, err)
	rows, count, err := quota.ListEvents(ctx, frozen)
	require.NoError(t, err)
	require.Equal(t, int64(2), count)
	require.Len(t, rows, 1)
	assert.Zero(t, rows[0].ID)
	assert.Equal(t, int64(36000), rows[0].Amount)
	// Changing the repo on the second page must not alter an in-progress export.
	timeutil.MockSet(at.Add(2 * time.Hour))
	require.NoError(t, quota.SetGauge(ctx, quota.Event{OwnerID: a.OwnerID, RepoID: 1, Amount: 0, Resource: "git_bytes"}))
	frozen.Page++
	rows, count, err = quota.ListEvents(ctx, frozen)
	require.NoError(t, err)
	require.Equal(t, int64(2), count)
	require.Len(t, rows, 1)
	assert.Zero(t, rows[0].ID)
	assert.Equal(t, int64(36000), rows[0].Amount)
	days, err := quota.GroupUsage(ctx, frozen, "day")
	require.NoError(t, err)
	require.Len(t, days, 1)
	assert.Equal(t, int64(72000), days[0].Amount)
	f.PageSize = 50
	rows, _, err = quota.ListEvents(ctx, f)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	assert.Positive(t, rows[0].ID)
	assert.Zero(t, rows[1].ID)
	assert.Equal(t, int64(144000), rows[0].Amount+rows[1].Amount)
	timeutil.MockSet(at.AddDate(0, 2, 0))
	require.NoError(t, quota.Sweep(ctx, at.AddDate(0, 2, 0)))
	rows, count, err = quota.ListEvents(ctx, f)
	require.NoError(t, err)
	assert.Equal(t, int64(2), count)
	for _, row := range rows {
		assert.Positive(t, row.ID)
	}
	assert.Equal(t, int64((28*24+2)*36000), readUsage(t, a, "storage_byte_seconds", "2026-02").Used)
	assert.Equal(t, int64(31*24*36000), readUsage(t, a, "storage_byte_seconds", "2026-03").Used)
	assert.Zero(t, readUsage(t, a, "storage_byte_seconds", "").Used)
}

func TestQuotaTimeZone(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	ent := &enterprise_model.Enterprise{Slug: "zoned", TimeZone: "Asia/Shanghai"}
	require.NoError(t, db.Insert(ctx, ent))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{OrgID: 502, EnterpriseID: ent.ID}))
	a := quota.Account{OwnerID: 502}
	end := time.Date(2026, 2, 28, 16, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(end.Add(-time.Minute))()
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: 502, Amount: 20, Resource: "runner_seconds"}))
	u := readUsage(t, a, "runner_seconds", "")
	assert.Equal(t, end, u.ResetAt)
	_, err := db.GetEngine(ctx).ID(ent.ID).Cols("time_zone").Update(&enterprise_model.Enterprise{TimeZone: "UTC"})
	require.NoError(t, err)
	assert.Equal(t, end, readUsage(t, a, "runner_seconds", "").ResetAt)
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: 502, Key: "across", Amount: 180, Resource: "runner_seconds", Start: end.Add(-time.Minute), At: end.Add(2 * time.Minute)}))
	timeutil.MockSet(end.Add(2 * time.Minute))
	u = readUsage(t, a, "runner_seconds", "")
	assert.Equal(t, "2026-03", u.Month)
	assert.Equal(t, end, u.PeriodStart)
	assert.Equal(t, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC), u.ResetAt)
	assert.Equal(t, int64(120), u.Used)
	assert.Equal(t, int64(80), readUsage(t, a, "runner_seconds", "2026-02").Used)
}

func TestQuotaQuietMonthsKeepTimeZone(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	ent := &enterprise_model.Enterprise{Slug: "quiet", TimeZone: "Asia/Shanghai"}
	require.NoError(t, db.Insert(ctx, ent))
	a := quota.Account{EnterpriseID: ent.ID}
	first := time.Date(2026, 1, 25, 8, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(first)()
	require.NoError(t, quota.Record(ctx, quota.Event{EnterpriseID: ent.ID, Resource: "seats", Amount: 1}))
	timeutil.MockSet(first.AddDate(0, 2, 0))
	require.NoError(t, db.WithTx(ctx, func(ctx context.Context) error {
		if err := quota.FreezeEnterprisePeriod(ctx, ent.ID); err != nil {
			return err
		}
		_, err := db.GetEngine(ctx).ID(ent.ID).Cols("time_zone").Update(&enterprise_model.Enterprise{TimeZone: "UTC"})
		return err
	}))
	assert.Equal(t, "Asia/Shanghai", readUsage(t, a, "seats", "2026-02").Zone)
	u := readUsage(t, a, "seats", "")
	assert.Equal(t, "Asia/Shanghai", u.Zone)
	assert.Equal(t, time.Date(2026, 3, 31, 16, 0, 0, 0, time.UTC), u.ResetAt)
	before, err := quota.BillingMonthAt(ctx, a, u.ResetAt.Add(-time.Second))
	require.NoError(t, err)
	assert.Equal(t, "2026-03", before)
	after, err := quota.BillingMonthAt(ctx, a, u.ResetAt)
	require.NoError(t, err)
	assert.Equal(t, "2026-04", after)
	timeutil.MockSet(u.ResetAt)
	next := readUsage(t, a, "seats", "")
	assert.Equal(t, "UTC", next.Zone)
	assert.Equal(t, "2026-04", next.Month)
	assert.Equal(t, u.ResetAt, next.PeriodStart)
}

func TestQuotaSharedDashboard(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	ent := &enterprise_model.Enterprise{Slug: "pool"}
	require.NoError(t, db.Insert(ctx, ent))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{OrgID: 102, EnterpriseID: ent.ID}, &enterprise_model.Org{OrgID: 103, EnterpriseID: ent.ID}))
	for _, rule := range []quota.Policy{
		{EnterpriseID: ent.ID, Resource: "storage_bytes", Limit: 500, Mode: "hard"},
		{EnterpriseID: ent.ID, OwnerID: 102, Resource: "storage_bytes", Limit: 250, Share: 150, Mode: "hard"},
		{EnterpriseID: ent.ID, OwnerID: 103, Resource: "storage_bytes", Limit: 450, Share: 100, Mode: "hard"},
	} {
		require.NoError(t, quota.SetPolicy(ctx, 1, rule, "shared budget"))
	}
	now := time.Date(2026, 2, 20, 10, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	require.NoError(t, quota.Consume(ctx, quota.Event{OwnerID: 102, Resource: "git_bytes", RepoID: 37, Amount: 40}))
	require.NoError(t, quota.Reserve(ctx, quota.Event{OwnerID: 102, Resource: "attachment_bytes", Amount: 50, Key: "attachment"}, now.Add(time.Hour)))
	require.NoError(t, quota.Consume(ctx, quota.Event{OwnerID: 103, Resource: "package_bytes", Amount: 250}))
	require.NoError(t, quota.Reserve(ctx, quota.Event{OwnerID: 103, Resource: "log_bytes", Amount: 60, Key: "logs"}, now.Add(time.Hour)))
	a := quota.Account{OwnerID: 103}
	u := readUsage(t, a, "storage_bytes", "")
	assert.True(t, u.SharedHard)
	assert.Equal(t, int64(40), u.SharedRemaining)
	assert.Equal(t, int64(40), u.Remaining)
	rows, err := quota.Summary(ctx, a, "")
	require.NoError(t, err)
	require.Len(t, rows, len(quota.Resources))
	for _, r := range rows {
		if r.Resource == "storage_bytes" {
			assert.Equal(t, u, r)
		}
	}
	require.ErrorIs(t, quota.Consume(ctx, quota.Event{OwnerID: 103, Resource: "git_bytes", Amount: 41}), quota.ErrExceeded)
	require.NoError(t, quota.Consume(ctx, quota.Event{OwnerID: 103, Resource: "git_bytes", Amount: 40}))
	require.NoError(t, quota.Check(ctx, 102, "artifact_bytes", 60))
	require.ErrorIs(t, quota.Check(ctx, 102, "artifact_bytes", 61), quota.ErrExceeded)
	timeutil.MockSet(now.Add(2 * time.Hour))
	require.NoError(t, quota.Sweep(ctx, now.Add(2*time.Hour)))
	assert.Zero(t, readUsage(t, a, "storage_bytes", "").Reserved)
	_, err = db.GetEngine(ctx).ID(ent.ID).Cols("suspended").Update(&enterprise_model.Enterprise{Suspended: true})
	require.NoError(t, err)
	err = quota.Consume(ctx, quota.Event{OwnerID: 103, Resource: "queued", Amount: 1})
	require.ErrorIs(t, err, quota.ErrExceeded)
	require.ErrorIs(t, err, quota.ErrSuspended)
	require.NoError(t, quota.Consume(ctx, quota.Event{OwnerID: 103, Resource: "git_bytes", Amount: -1}))
	require.NoError(t, quota.Check(ctx, 103, "download_bytes", 1))
}

func TestQuotaTransferPreview(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	dest := &enterprise_model.Enterprise{Slug: "destination"}
	require.NoError(t, db.Insert(ctx, dest))
	const orgID = 921068
	require.NoError(t, db.Insert(ctx, &repo_model.Repository{OwnerID: orgID, Name: "pending", LowerName: "pending", GitSize: 100}))
	at := time.Date(2026, 2, 4, 7, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(at)()
	require.NoError(t, quota.Reserve(ctx, quota.Event{Key: "offered", Resource: "attachment_bytes", Amount: 12, OwnerID: orgID}, at.Add(time.Hour)))
	setLimit := func(resource string, n int64) {
		t.Helper()
		require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{EnterpriseID: dest.ID, Resource: resource, Limit: n, Mode: "hard"}, "preview"))
	}
	preview := func(want string) {
		t.Helper()
		resource, err := quota.PreviewTransferOwner(ctx, orgID, 0, dest.ID, at)
		if want == "" {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, quota.ErrExceeded)
		}
		assert.Equal(t, want, resource)
	}
	setLimit("storage_bytes", 111)
	preview("storage_bytes")
	setLimit("storage_bytes", 112)
	setLimit("organizations", 0)
	preview("organizations")
	setLimit("organizations", 1)
	preview("")
	inventory, err := quota.InventoryStatus(ctx, orgID)
	require.NoError(t, err)
	assert.Zero(t, inventory.StartedUnix)
	assert.Zero(t, readUsage(t, quota.Account{OwnerID: orgID}, "storage_bytes", "").Used)
	assert.Zero(t, readUsage(t, quota.Account{EnterpriseID: dest.ID}, "storage_bytes", "").Reserved)
}

func TestQuotaConcurrentPoolReservations(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	pool := &enterprise_model.Enterprise{Slug: "shared-concurrency"}
	require.NoError(t, db.Insert(ctx, pool))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: pool.ID, OrgID: 782}, &enterprise_model.Org{EnterpriseID: pool.ID, OrgID: 783}))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{EnterpriseID: pool.ID, Resource: "download_bytes", Limit: 60, Mode: "hard"}, "cap"))
	type result struct {
		event quota.Event
		err   error
	}
	claims := make(chan result, 6)
	for i := range 6 {
		go func() {
			e := quota.Event{OwnerID: int64(782 + i%2), Resource: "download_bytes", Amount: 50, Key: fmt.Sprintf("reserve-%d", i)}
			claims <- result{e, quota.Reserve(ctx, e, time.Now().Add(time.Hour))}
		}()
	}
	var admitted []quota.Event
	for range 6 {
		claim := <-claims
		if claim.err == nil {
			admitted = append(admitted, claim.event)
		} else {
			assert.ErrorIs(t, claim.err, quota.ErrExceeded)
		}
	}
	require.Len(t, admitted, 1)
	a := quota.Account{EnterpriseID: pool.ID}
	claim := admitted[0]
	claim.Amount = 33
	stop := errors.New("rollback")
	err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := quota.Settle(ctx, claim.Key, claim); err != nil {
			return err
		}
		return stop
	})
	require.ErrorIs(t, err, stop)
	assert.Equal(t, int64(50), readUsage(t, a, claim.Resource, "").Reserved)
	for range 2 {
		require.NoError(t, quota.Settle(ctx, claim.Key, claim))
	}
	u := readUsage(t, a, claim.Resource, "")
	assert.Zero(t, u.Reserved)
	assert.Equal(t, int64(33), u.Used)
	assert.Equal(t, int64(27), u.Remaining)
}
