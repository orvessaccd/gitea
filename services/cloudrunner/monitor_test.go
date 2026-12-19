// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	cloud_model "gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/runnercloud"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeEgressProvider struct {
	runnercloud.Provider
	points []runnercloud.EgressPoint
	err    error
	query  func(context.Context, string, string, time.Time, time.Time)
}

func (p *fakeEgressProvider) Egress(ctx context.Context, region, id string, from, until time.Time) ([]runnercloud.EgressPoint, error) {
	if p.query != nil {
		p.query(ctx, region, id, from, until)
	}
	return p.points, p.err
}

func TestEgressMonitorPoints(t *testing.T) {
	type point = runnercloud.EgressPoint
	from := time.Unix(120, 0).UTC()
	for _, tc := range []struct {
		name   string
		points []point
		err    error
		bytes  int64
		state  string
	}{
		{"empty", nil, nil, 0, "missing"},
		{"outside", []point{{StartUnix: 60, Bytes: 3}, {StartUnix: 240, Bytes: 5}}, nil, 0, "missing"},
		{"zero", []point{{StartUnix: 120}, {StartUnix: 180}}, nil, 0, "complete"},
		{"gap", []point{{StartUnix: 120, Bytes: 5}, {StartUnix: 120, Bytes: 5}}, nil, 5, "partial"},
		{"repeat", []point{{StartUnix: 180, Bytes: 5}, {StartUnix: 120, Bytes: 4}, {StartUnix: 180, Bytes: 5}}, nil, 9, "complete"},
		{"conflict", []point{{StartUnix: 120, Bytes: 5}, {StartUnix: 120, Bytes: 4}}, nil, 0, "unavailable"},
		{"unaligned", []point{{StartUnix: 121}}, nil, 0, "unavailable"},
		{"negative", []point{{StartUnix: 120, Bytes: -1}}, nil, 0, "unavailable"},
		{"overflow", []point{{StartUnix: 120, Bytes: math.MaxInt64}, {StartUnix: 180, Bytes: 1}}, nil, 0, "unavailable"},
		{"denied", nil, runnercloud.ErrEgressDenied, 0, "denied"},
		{"provider error", nil, errors.New("private request details"), 0, "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &fakeEgressProvider{points: tc.points, err: tc.err}
			total, state := readEgress(t.Context(), p, "ap-shanghai", "ins-123", from, from.Add(2*time.Minute))
			assert.Equal(t, tc.bytes, total)
			assert.Equal(t, tc.state, state)
		})
	}
}

func TestEgressMonitorLifecycle(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	start := time.Date(2026, 7, 31, 23, 59, 0, 0, time.UTC)
	now := start.Add(4*time.Minute + 35*time.Second).In(time.FixedZone("UTC+8", 8*3600))
	account := &cloud_model.Account{Name: "monitor", Provider: runnercloud.Aliyun, Enabled: true}
	require.NoError(t, db.Insert(ctx, account))
	l := cloud_model.Lease{
		JobID: 1, AccountID: account.ID, Provider: account.Provider, Region: "cn-shanghai", InstanceID: "i-abc", PublicEgress: true,
		State: cloud_model.StateRunning, CreatedUnix: start.Unix() + 17, Revision: 7, EgressBytes: 345, AccruedMicros: 123,
	}
	require.NoError(t, db.Insert(ctx, &l))
	for i, change := range []func(*cloud_model.Lease){
		func(other *cloud_model.Lease) { other.PublicEgress = false },
		func(other *cloud_model.Lease) { other.InstanceID = "" },
		func(other *cloud_model.Lease) { other.CreatedUnix = start.Add(time.Hour).Unix() },
		func(other *cloud_model.Lease) {
			other.State = cloud_model.StateFailed
			other.CreatedUnix, other.ReleasedUnix = start.Add(-3*time.Hour).Unix(), start.Add(-2*time.Hour).Unix()
		},
	} {
		other := l
		other.ID, other.JobID = 0, int64(i+2)
		change(&other)
		require.NoError(t, db.Insert(ctx, &other))
	}
	expectedEnd := start.Add(2 * time.Minute)
	calls := 0
	p := &fakeEgressProvider{query: func(ctx context.Context, region, id string, from, until time.Time) {
		calls++
		assert.False(t, db.InTransaction(ctx))
		assert.Equal(t, l.Region, region)
		assert.Equal(t, l.InstanceID, id)
		assert.Equal(t, start, from)
		assert.Equal(t, expectedEnd, until)
	}}
	c := controller{now: func() time.Time { return now }, provider: func(context.Context, *cloud_model.Account) (runnercloud.Provider, error) { return p, nil }}
	tick := func(at time.Duration, wantCalls int, state string, total int64) {
		t.Helper()
		now = start.Add(at + 35*time.Second).In(now.Location())
		require.NoError(t, c.reconcileEgress(ctx))
		assert.Equal(t, wantCalls, calls)
		got, err := cloud_model.GetLease(ctx, l.ID)
		require.NoError(t, err)
		assert.Equal(t, state, got.EgressMonitorState)
		assert.Equal(t, total, got.ProviderEgressBytes)
		assert.Equal(t, l.Revision, got.Revision)
		assert.Equal(t, l.EgressBytes, got.EgressBytes)
		assert.Equal(t, l.AccruedMicros, got.AccruedMicros)
	}
	p.points = []runnercloud.EgressPoint{{StartUnix: start.Unix(), Bytes: 10}, {StartUnix: start.Unix() + 60, Bytes: 20}}
	tick(4*time.Minute, 1, "complete", 30)
	tick(8*time.Minute, 1, "complete", 30)

	l.State, l.ReleasedUnix = cloud_model.StateReleased, start.Add(6*time.Minute+17*time.Second).Unix()
	_, err := db.GetEngine(ctx).ID(l.ID).Cols("state", "released_unix").Update(&l)
	require.NoError(t, err)
	expectedEnd = start.Add(7 * time.Minute)
	p.points = p.points[:1]
	tick(9*time.Minute, 2, "partial", 30)
	stale, err := cloud_model.GetLease(ctx, l.ID)
	require.NoError(t, err)
	for i := 1; i < 7; i++ {
		p.points = append(p.points, runnercloud.EgressPoint{StartUnix: start.Unix() + int64(i)*60, Bytes: 10})
	}
	tick(14*time.Minute, 3, "complete", 70)
	p.points = []runnercloud.EgressPoint{{StartUnix: start.Unix(), Bytes: 99}}
	tick(19*time.Minute, 4, "complete", 70)
	tick(24*time.Minute, 4, "complete", 70)

	// A second process started from an earlier snapshot and finished last.
	require.NoError(t, sampleEgress(ctx, stale, p, now, expectedEnd))
	got, err := cloud_model.GetLease(ctx, l.ID)
	require.NoError(t, err)
	assert.Equal(t, "complete", got.EgressMonitorState)
	assert.EqualValues(t, 70, got.ProviderEgressBytes)
	assert.Equal(t, start.Add(19*time.Minute+35*time.Second).Unix(), got.EgressMonitorUnix)
}

func TestEgressMonitorBackfill(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	end := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	account := &cloud_model.Account{Name: "monitor", Provider: runnercloud.Tencent, Enabled: true}
	require.NoError(t, db.Insert(ctx, account))
	l := &cloud_model.Lease{
		JobID: 1, AccountID: account.ID, Provider: account.Provider, Region: "ap-shanghai", InstanceID: "ins-abc", PublicEgress: true,
		State: cloud_model.StateFailed, CreatedUnix: end.Unix() - 20, ReleasedUnix: end.Unix(),
	}
	require.NoError(t, db.Insert(ctx, l))
	p := &fakeEgressProvider{query: func(_ context.Context, _, _ string, from, until time.Time) {
		assert.Equal(t, end.Add(-time.Minute), from)
		assert.Equal(t, end, until)
	}}
	now := end.Add(time.Minute)
	c := controller{now: func() time.Time { return now }, provider: func(context.Context, *cloud_model.Account) (runnercloud.Provider, error) { return p, nil }}
	check := func(state string) {
		t.Helper()
		require.NoError(t, c.reconcileEgress(ctx))
		got, err := cloud_model.GetLease(ctx, l.ID)
		require.NoError(t, err)
		assert.Equal(t, state, got.EgressMonitorState)
		assert.Zero(t, got.ProviderEgressBytes)
	}
	check("")
	now = end.Add(2 * time.Minute)
	check("missing")
	p.err = runnercloud.ErrEgressDenied
	now = end.Add(7 * time.Minute)
	check("denied")
	p.err = errors.New("private request details")
	now = end.Add(12 * time.Minute)
	check("unavailable")
	p.err = nil
	p.points = []runnercloud.EgressPoint{{StartUnix: l.CreatedUnix - 40}}
	now = end.Add(17 * time.Minute)
	check("complete")
}

func TestEgressMonitorBatch(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	account := &cloud_model.Account{Name: "disabled", Provider: runnercloud.Tencent}
	require.NoError(t, db.Insert(ctx, account))
	require.NoError(t, db.WithTx(ctx, func(tx context.Context) error {
		for i := range monitorBatch + 1 {
			l := &cloud_model.Lease{
				JobID: int64(i + 1), AccountID: account.ID, Provider: account.Provider, PublicEgress: true,
				InstanceID: "ins-abc", State: cloud_model.StateRunning, CreatedUnix: now.Add(-time.Hour).Unix(),
			}
			if err := db.Insert(tx, l); err != nil {
				return err
			}
		}
		return nil
	}))
	c := controller{now: func() time.Time { return now }, provider: func(context.Context, *cloud_model.Account) (runnercloud.Provider, error) {
		t.Error("disabled account should not fetch credentials")
		return nil, nil
	}}
	require.NoError(t, c.reconcileEgress(ctx))
	n, err := db.GetEngine(ctx).Where("egress_monitor_unix = ? AND egress_monitor_state = ?", now.Unix(), "unavailable").Count(new(cloud_model.Lease))
	require.NoError(t, err)
	assert.EqualValues(t, monitorBatch+1, n)
}
