// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"encoding/csv"
	"math"
	"net/url"
	"strings"
	"testing"
	"time"

	"gitea.dev/models/quota"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/json"
	"gitea.dev/modules/util"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaInput(t *testing.T) {
	for _, resource := range []string{"storage_byte_seconds", "runner_seconds", "git_bytes", "runners"} {
		for _, n := range []int64{1, -1, 0, 10, 90, math.MaxInt64} {
			value, _, err := parseQuantity(resource, editAmount(resource, n, ""))
			require.NoError(t, err)
			assert.Equal(t, n, value)
		}
	}
	for _, tc := range []struct {
		resource, input string
		want            int64
	}{
		{"runner_seconds", "1.5", 90},
		{"runner_seconds", "3 s", 3},
		{"git_bytes", ".01", 10_000_000},
		{"artifact_bytes", "7.5 MB", 7_500_000},
		{"storage_byte_seconds", "2.25", 8_100_000_000_000},
		{"storage_byte_seconds", "-3 B·s", -3},
	} {
		value, _, err := parseQuantity(tc.resource, tc.input)
		require.NoError(t, err)
		assert.Equal(t, tc.want, value)
	}
	for _, s := range []string{"", "-", "1/2", "1e12", "NaN", "2 days", "0.001", "10.99 s", "9223372036854775808 s"} {
		_, _, err := parseQuantity("runner_seconds", s)
		assert.ErrorIs(t, err, util.ErrInvalidArgument, s)
	}
	until, err := expiry("2028-02-29")
	require.NoError(t, err)
	assert.Equal(t, time.Date(2028, 3, 1, 0, 0, 0, 0, time.UTC).Unix(), until)
	_, err = expiry("2027-02-29")
	assert.ErrorIs(t, err, util.ErrInvalidArgument)
}

func TestUsageBoundaries(t *testing.T) {
	ctx, _ := contexttest.MockContext(t, "/usage")
	u := quota.Usage{Resource: "storage_byte_seconds", Limit: 100_000_000, Used: 1, Remaining: 99_999_999, SharedRemaining: -1, MeteredSince: time.Unix(1, 0)}
	row := makeRow(ctx, u)
	assert.Equal(t, "<0.01%", row.Percent)
	assert.Contains(t, row.Used, "<0.01")
	assert.Equal(t, "1 B·s", row.UsedExact)
	u.Used, u.Remaining = 99_999_999, 1
	row = makeRow(ctx, u)
	assert.Equal(t, "<100%", row.Percent)
	assert.False(t, row.Exhausted)
	u.Used, u.Remaining = 100_000_000, 0
	row = makeRow(ctx, u)
	assert.Equal(t, "100%", row.Percent)
	assert.True(t, row.Exhausted)
	assert.False(t, row.Blocked)
	u.SharedRemaining, u.SharedHard = 0, true
	assert.True(t, makeRow(ctx, u).Blocked)
	u.SharedHard, u.Hard = false, true
	assert.True(t, makeRow(ctx, u).Blocked)
	u.Used = 100_000_001
	assert.Equal(t, ">100%", makeRow(ctx, u).Percent)
	points := []trendPoint{{Value: 0.000003}}
	assert.Equal(t, "kB", scaleChart(ctx, "git_bytes", points))
	assert.InDelta(t, 3, points[0].Value, 0.001)
}

func TestLargeStorageQuota(t *testing.T) {
	const resource = "storage_byte_seconds"
	const limit = "13392000000000000000" // 5 TB for 744 hours
	value, raw, err := parseQuantity(resource, "3720000")
	require.NoError(t, err)
	assert.EqualValues(t, math.MaxInt64, value)
	assert.Equal(t, limit, raw)
	assert.Equal(t, "3720000", editAmount(resource, value, raw))
	for _, raw := range []string{limit, "-" + limit, "13392000000000000001", strings.Repeat("9", 48)} {
		_, roundTrip, err := parseQuantity(resource, editAmount(resource, 0, raw))
		require.NoError(t, err)
		assert.Equal(t, raw, roundTrip)
	}
	_, _, err = parseQuantity(resource, strings.Repeat("9", 49)+" B·s")
	assert.ErrorIs(t, err, util.ErrInvalidArgument)
	_, _, err = parseQuantity("git_bytes", limit)
	assert.ErrorIs(t, err, util.ErrInvalidArgument)

	ctx, _ := contexttest.MockContext(t, "/")
	u := quota.Usage{
		Resource: resource, Mode: "hard", Hard: true, Limit: value, LimitExact: limit, Used: value,
		Reserved: value, ReservedExact: limit, Remaining: 1, SharedRemaining: -1, MeteredSince: time.Unix(1, 0),
	}
	ranking, err := ranked(ctx, scope{}, []quota.Breakdown{
		{Label: "a", Amount: value, AmountExact: limit},
		{Label: "b", Amount: value, AmountExact: "13392000000000000001"},
		{Label: "c", Amount: 35},
	}, "source", resource)
	require.NoError(t, err)
	require.Len(t, ranking, 3)
	assert.Equal(t, "b", ranking[0].Label)
	assert.Equal(t, "35 B·s", ranking[2].Value)
	for amount, percent := range map[string]string{
		"13391999999999999999": "<100%", limit: "100%", "13392000000000000001": ">100%",
	} {
		u.UsedExact = amount
		row := makeRow(ctx, u)
		assert.Equal(t, percent, row.Percent)
		assert.Equal(t, limit+" B·s", row.LimitExact)
		assert.Equal(t, limit+" B·s", row.ReservedExact)
		assert.Equal(t, "hard", row.Mode)
	}
	for _, kind := range []string{"json", "csv"} {
		ctx, resp := contexttest.MockContext(t, "/usage")
		event := &quota.Entry{Resource: resource, Amount: math.MaxInt64, AmountExact: limit}
		require.NoError(t, writeEvents(ctx, scope{Area: personal}, quota.EventFilter{}, []*quota.Entry{event}, 1, kind))
		assert.Equal(t, 2, strings.Count(resp.Body.String(), limit))
	}
}

func TestUnmeasuredCache(t *testing.T) {
	ctx, _ := contexttest.MockContext(t, "/")
	row := makeRow(ctx, quota.Usage{Resource: "cache_bytes", Limit: 0, Hard: true, Mode: "disabled"})
	assert.True(t, row.Unmeasured)
	assert.False(t, row.Blocked)
	assert.Empty(t, row.Mode)
	assert.Empty(t, row.Remaining)
}

func TestStorageCoverage(t *testing.T) {
	ctx, _ := contexttest.MockContext(t, "/usage")
	start := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	u := quota.Usage{Resource: "storage_byte_seconds", PeriodStart: start, ResetAt: end, Used: 1_000_000_000 * 14 * 86400}
	assert.Empty(t, meanStorage(ctx, u, end))
	assert.Empty(t, trend(u, nil, end))
	u.MeteredSince = start
	assert.Equal(t, "500 MB", meanStorage(ctx, u, end.AddDate(0, 0, 1)))
	u.MeteredSince = start.AddDate(0, 0, 14)
	assert.Equal(t, "1 GB", meanStorage(ctx, u, end))
	u.Used = 0
	assert.Equal(t, "0 GB", meanStorage(ctx, u, end))
	assert.Len(t, trend(u, nil, end), 14)
}

func TestUsageScope(t *testing.T) {
	ctx, _ := contexttest.MockContext(t, "/user/settings/usage?owner=23&enterprise=2")
	ctx.IsSigned = true
	ctx.Doer = &user_model.User{ID: 7, IsActive: true}
	s, err := resolveScope(ctx, personal)
	require.NoError(t, err)
	assert.Equal(t, quota.Account{OwnerID: 7}, s.Account)
	assert.Equal(t, s.Account, s.Policy)
	assert.False(t, s.CanEditPolicy())
	_, err = resolveScope(ctx, site)
	assert.ErrorIs(t, err, util.ErrNotExist)
	_, err = resolveScope(ctx, enterpriseQuotas)
	assert.ErrorIs(t, err, util.ErrNotExist)
	for _, op := range []string{"policy", "assign", "request", "adjust", "review", "rate", "delete_rate", "inventory", "add_usage", "reverse", "recalculate"} {
		assert.ErrorIs(t, apply(ctx, s, op, "runner_seconds", "test"), util.ErrPermissionDenied, op)
	}

	pool := quota.Account{EnterpriseID: 20}
	child := quota.Account{OwnerID: 17, EnterpriseID: 20}
	ent := scope{Area: enterpriseQuotas, Account: pool, Policy: pool}
	for _, origin := range []scope{
		ent,
		{Area: enterprise, Account: pool, Policy: pool},
		{Area: site, Account: pool, Policy: pool},
		{Area: organization, Policy: quota.Account{OwnerID: 17}},
		{Area: organization, Linked: true, Direct: true, Policy: quota.Account{OwnerID: 17}},
		{Area: enterpriseQuotas, Account: pool, Policy: child, Child: 17},
	} {
		assert.False(t, origin.CanRequest())
		assert.ErrorIs(t, apply(ctx, origin, "request", "runner_seconds", "test"), util.ErrPermissionDenied)
	}
	org := scope{Area: organization, Linked: true, Account: quota.Account{OwnerID: 17}, Policy: child}
	assert.True(t, org.CanRequest())
	assert.False(t, org.CanAdjust())
	admin := scope{Area: site}
	assert.False(t, admin.canReview(child))
	assert.False(t, admin.canRevoke(child))
	assert.True(t, admin.canRevoke(pool))
	assert.ErrorIs(t, apply(ctx, admin, "review", "runner_seconds", "test"), util.ErrPermissionDenied)
	assert.False(t, ent.CanEditPolicy())
	assert.False(t, ent.canReview(pool))
	assert.True(t, ent.canReview(child))
	assert.False(t, ent.canReview(quota.Account{OwnerID: 17, EnterpriseID: 21}))
	assert.False(t, ent.canReview(quota.Account{OwnerID: 17}))
	previous := ent.Target()
	ent.Child, ent.Policy = 17, child
	assert.NotEqual(t, previous, ent.Target())
	assert.Equal(t, url.Values{"org": {"17"}}, targetValues(ent))
	assert.True(t, ent.CanEditPolicy())
	assert.False(t, ent.canReview(quota.Account{OwnerID: 18, EnterpriseID: 20}))
	assert.True(t, ent.canReview(child))
}

func TestUsageExports(t *testing.T) {
	e := &quota.Entry{
		ID: 4, OwnerID: 10, EnterpriseID: 3, RepoID: 1, ActorID: 7, TaskID: 23, RunnerID: 9,
		ObjectKind: "task", ObjectID: 23, RunnerClass: "self", Attempt: 2,
		Source: "  +formula", Key: "=key", PolicyVersion: "v", Resource: "runner_seconds", Amount: 45, RawAmount: 30, MultiplierMilli: 1500,
	}
	events := []*quota.Entry{e}
	ctx, resp := contexttest.MockContext(t, "/usage")
	require.NoError(t, writeEvents(ctx, scope{Area: enterprise}, quota.EventFilter{}, events, 1, "json"))
	var results []eventRow
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &results))
	require.Len(t, results, 1)
	only := results[0]
	assert.EqualValues(t, 10, only.OwnerID)
	assert.Empty(t, only.ActorID)
	assert.Empty(t, only.RunnerID)
	assert.Empty(t, only.RepoID)
	assert.Empty(t, only.TaskID)
	assert.Empty(t, only.ObjectKind)
	assert.Empty(t, only.ObjectID)
	assert.Empty(t, only.RunnerClass)
	assert.Empty(t, only.Attempt)
	assert.Empty(t, only.Source)
	assert.Empty(t, only.PolicyVersion)
	assert.Empty(t, only.Key)
	assert.Equal(t, "45", only.Amount)
	assert.Equal(t, "30", only.RawAmount)

	ctx, resp = contexttest.MockContext(t, "/usage")
	require.NoError(t, writeEvents(ctx, scope{Area: site}, quota.EventFilter{}, events, 1, "csv"))
	rows, err := csv.NewReader(resp.Body).ReadAll()
	require.NoError(t, err)
	require.Len(t, rows, 2)
	assert.Equal(t, "'  +formula", rows[1][14])
	assert.Equal(t, "'=key", rows[1][15])
	assert.Equal(t, "v", rows[1][16])
	assert.Equal(t, "1500", rows[1][13])
	assert.Equal(t, []string{"task", "23", "2", "self"}, rows[1][18:])
}

func TestBillingDaysAndForecast(t *testing.T) {
	start := time.Date(2026, 1, 31, 16, 0, 0, 0, time.UTC)
	u := quota.Usage{
		Resource: "runner_seconds", Month: "2026-02", Zone: "Asia/Shanghai",
		PeriodStart: start, ResetAt: start.AddDate(0, 0, 28), MeteredSince: start,
		Used: 60, Limit: 180, Remaining: 120,
	}
	now := start.Add(48 * time.Hour)
	days := trend(u, []quota.Breakdown{{Label: "2026-02-01", Amount: 60}}, now)
	require.Len(t, days, 3)
	assert.Equal(t, trendPoint{Day: "2026-02-01", Value: 1}, days[0])
	assert.Equal(t, trendPoint{Day: "2026-02-03"}, days[2])
	assert.Equal(t, now.Add(96*time.Hour), forecast(u, now))
	assert.True(t, forecast(u, start.Add(5*time.Minute)).IsZero())
	assert.True(t, forecast(u, u.ResetAt.Add(-time.Minute)).IsZero())
	assert.True(t, forecast(u, u.ResetAt).IsZero())
	assert.Len(t, trend(u, []quota.Breakdown{{Label: "2026-02-01", Amount: 60}}, u.ResetAt), 28)
}
