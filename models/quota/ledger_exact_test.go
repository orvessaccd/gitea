// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota_test

import (
	"math"
	"strings"
	"testing"
	"time"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaExactInput(t *testing.T) {
	const resource = "storage_byte_seconds"
	for _, raw := range []string{"-", " 2", "1 ", "1.5", "+8", "1e6", "--1", strings.Repeat("9", 49)} {
		_, _, err := quota.ParseExact(resource, 7, raw)
		require.ErrorIs(t, err, util.ErrInvalidArgument)
	}
	_, _, err := quota.ParseExact("runner_seconds", 7, "19")
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	for _, tc := range []struct {
		raw     string
		n       int64
		precise string
	}{
		{"", 7, ""},
		{"000012", 12, ""},
		{"-1", -1, ""},
		{"9223372036854775807", math.MaxInt64, ""},
		{"09223372036854775808", math.MaxInt64, "9223372036854775808"},
		{"-9223372036854775809", math.MinInt64, "-9223372036854775809"},
	} {
		n, precise, err := quota.ParseExact(resource, 7, tc.raw)
		require.NoError(t, err)
		assert.Equal(t, tc.n, n)
		assert.Equal(t, tc.precise, precise)
	}
}

func TestQuotaFiveTerabyteMonth(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	at := time.Date(2026, 3, 7, 1, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(at)()
	const (
		resource = "storage_byte_seconds"
		limit    = "13392000000000000000" // 5 TB * 31 days
		held     = "12000000000000000000"
		free     = int64(1_392_000_000_000_000_000)
	)
	a := quota.Account{OwnerID: 947}
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: a.OwnerID, Resource: resource, Mode: "hard", LimitExact: limit}, "5 TB"))
	e := quota.Event{OwnerID: a.OwnerID, Resource: resource, AmountExact: held, Key: "hold"}
	require.NoError(t, quota.Reserve(ctx, e, at.Add(time.Hour)))
	u := readUsage(t, a, resource, "")
	assert.Equal(t, limit, u.LimitExact)
	assert.Equal(t, held, u.ReservedExact)
	assert.Equal(t, free, u.Remaining)
	assert.Empty(t, u.RemainingExact)
	assert.Equal(t, "hard", u.Mode)
	assert.Zero(t, readUsage(t, a, resource, "2026-02").Reserved)
	require.ErrorIs(t, quota.Check(ctx, a.OwnerID, resource, free+1), quota.ErrExceeded)
	e.AmountExact = "13392000000000000001"
	require.ErrorIs(t, quota.Reserve(ctx, e, at.Add(time.Hour)), quota.ErrExceeded)
	e.AmountExact = held
	require.NoError(t, quota.Settle(ctx, e.Key, e))
	require.NoError(t, quota.Consume(ctx, quota.Event{OwnerID: a.OwnerID, Resource: resource, Amount: free}))
	require.ErrorIs(t, quota.Check(ctx, a.OwnerID, "lfs_bytes", 1), quota.ErrExceeded)
	f := quota.EventFilter{Account: a, Resource: resource, Month: "2026-03"}
	days, err := quota.GroupUsage(ctx, f, "day")
	require.NoError(t, err)
	require.Len(t, days, 1)
	assert.Equal(t, limit, days[0].AmountExact)
	audit, err := quota.AuditBalances(ctx, a, f.Month)
	require.NoError(t, err)
	assert.Equal(t, limit, audit[resource])
	entry, found, err := quota.FindEventByKey(ctx, e.Key)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, held, entry.AmountExact)
	require.NoError(t, quota.Reverse(ctx, 1, a, entry.ID, "credit"))
	require.NoError(t, quota.Recalculate(ctx, a, f.Month))
	u = readUsage(t, a, resource, "")
	assert.Equal(t, held, u.RemainingExact)
	assert.Equal(t, free, u.Used)
	require.NoError(t, quota.Check(ctx, a.OwnerID, "lfs_bytes", 1))
}

func TestQuotaLargeOpenStorageInterval(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(start)()
	const resource = "storage_byte_seconds"
	// Five TB retained through the penultimate second of a 31-day cycle.
	const budget = "13391995000000000000"
	a := quota.Account{OwnerID: 924}
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: a.OwnerID, Resource: resource, Mode: "hard", LimitExact: budget}, "storage duration"))
	require.NoError(t, quota.Consume(ctx, quota.Event{OwnerID: a.OwnerID, Resource: "git_bytes", Amount: 5_000_000_000_000}))
	end := start.AddDate(0, 1, 0)
	timeutil.MockSet(end.Add(-2 * time.Second))
	usage := readUsage(t, a, resource, "")
	assert.Equal(t, int64(5_000_000_000_000), usage.Remaining)
	require.NoError(t, quota.Check(ctx, a.OwnerID, "git_bytes", 1))
	timeutil.MockSet(end.Add(-time.Second))
	require.ErrorIs(t, quota.Check(ctx, a.OwnerID, "git_bytes", 1), quota.ErrExceeded)
	audit, err := quota.AuditBalances(ctx, a, "2026-01")
	require.NoError(t, err)
	assert.Equal(t, "0", audit[resource])
	timeutil.MockSet(end)
	require.NoError(t, quota.Sweep(ctx, end))
	audit, err = quota.AuditBalances(ctx, a, "2026-01")
	require.NoError(t, err)
	assert.Equal(t, "13392000000000000000", audit[resource])
	require.NoError(t, quota.Check(ctx, a.OwnerID, "git_bytes", 1))
}

func TestQuotaProtectedSharesExceedInt64(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	const resource = "storage_byte_seconds"
	pool := &enterprise_model.Enterprise{Slug: "shared-large"}
	require.NoError(t, db.Insert(ctx, pool))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{OrgID: 914, EnterpriseID: pool.ID}, &enterprise_model.Org{OrgID: 915, EnterpriseID: pool.ID}))
	for _, p := range []quota.Policy{
		{EnterpriseID: pool.ID, Resource: resource, Mode: "hard", LimitExact: "36000000000000000000"},
		{EnterpriseID: pool.ID, OwnerID: 914, Resource: resource, Mode: "hard", LimitExact: "14000000000000000000", ShareExact: "14000000000000000000"},
		{EnterpriseID: pool.ID, OwnerID: 915, Resource: resource, Mode: "hard", LimitExact: "26000000000000000000"},
	} {
		require.NoError(t, quota.SetPolicy(ctx, 1, p, "protect"))
	}
	require.NoError(t, quota.Reserve(ctx, quota.Event{OwnerID: 914, Resource: resource, Key: "large", AmountExact: "12000000000000000000"}, time.Now().Add(time.Hour)))
	rows, err := quota.Summary(ctx, quota.Account{OwnerID: 915}, "")
	require.NoError(t, err)
	for _, u := range rows {
		if u.Resource == resource {
			assert.Equal(t, "22000000000000000000", u.SharedRemainingExact)
			assert.Equal(t, u.SharedRemainingExact, u.RemainingExact)
		}
	}
	e := quota.Event{OwnerID: 915, Resource: resource, AmountExact: "22000000000000000001"}
	require.ErrorIs(t, quota.Consume(ctx, e), quota.ErrExceeded)
	e.AmountExact = "22000000000000000000"
	require.NoError(t, quota.Consume(ctx, e))
	require.ErrorIs(t, quota.Check(ctx, 915, "git_bytes", 1), quota.ErrExceeded)
	require.NoError(t, quota.Check(ctx, 914, "git_bytes", 1))
}

func TestQuotaObjectReferences(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	a := quota.Account{OwnerID: 601}
	e := quota.Event{OwnerID: a.OwnerID, TaskID: 55, Attempt: 3, RunnerClass: "self", Resource: "runner_seconds", RawAmount: 7}
	require.NoError(t, quota.Record(ctx, e))
	f := quota.EventFilter{Account: a, ObjectKind: "task", ObjectID: 55}
	entries, total, err := quota.ListEvents(ctx, f)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	assert.EqualValues(t, 3, entries[0].Attempt)
	assert.Equal(t, "self", entries[0].RunnerClass)
	require.NoError(t, quota.Reverse(ctx, 1, a, entries[0].ID, "retry"))
	f.ObjectID = 0
	entries, total, err = quota.ListEvents(ctx, f)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	assert.EqualValues(t, 55, entries[0].ObjectID)
	f.ObjectKind, f.ObjectID = "", 55
	_, _, err = quota.ListEvents(ctx, f)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	e.ObjectKind, e.ObjectID = "task", 54
	require.ErrorIs(t, quota.Record(ctx, e), util.ErrInvalidArgument)
	e.ObjectKind = "invalid"
	require.ErrorIs(t, quota.Record(ctx, e), util.ErrInvalidArgument)
}
