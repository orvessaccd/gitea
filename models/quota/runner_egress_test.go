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

func TestRunnerEgressAdmission(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	const resource = quota.RunnerEgressBytes
	account := quota.Account{OwnerID: 2}
	rule := quota.Policy{OwnerID: account.OwnerID, Resource: resource, Mode: "hard", Limit: 100}
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "public egress"))
	require.NoError(t, quota.Check(ctx, account.OwnerID, resource, 1))
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: account.OwnerID, Resource: resource, Amount: 100}))
	require.ErrorIs(t, quota.Check(ctx, account.OwnerID, resource, 1), quota.ErrExceeded)

	// The final sample for a running instance is billable even after exhaustion.
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: account.OwnerID, Resource: resource, Amount: 20}))
	assert.Equal(t, int64(120), readUsage(t, account, resource, "").Used)
	alerts, err := quota.ListAlerts(ctx, account, 10)
	require.NoError(t, err)
	require.Len(t, alerts, 1)
	assert.Equal(t, resource, alerts[0].Resource)
	assert.Equal(t, int64(100), alerts[0].Threshold)
	grant, err := quota.CreateGrant(ctx, 1, quota.Grant{OwnerID: account.OwnerID, Resource: resource, Amount: 21, Reason: "extra egress"}, true)
	require.NoError(t, err)
	require.NoError(t, quota.Check(ctx, account.OwnerID, resource, 1))
	require.NoError(t, quota.RevokeDirectGrant(ctx, 1, account, grant.ID, "end adjustment"))
	require.ErrorIs(t, quota.Check(ctx, account.OwnerID, resource, 1), quota.ErrExceeded)
	rule.Mode = "soft"
	require.NoError(t, quota.SetPolicy(ctx, 1, rule, "notify only"))
	require.NoError(t, quota.Check(ctx, account.OwnerID, resource, 1))

	assert.True(t, quota.IsMonthly(resource))
	assert.False(t, quota.IsInventoryResource(resource))
	for _, other := range []string{"upload_bytes", "download_bytes", "storage_bytes", "storage_byte_seconds", "runner_seconds"} {
		assert.Zero(t, readUsage(t, account, other, "").Used)
	}
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: account.OwnerID, Resource: "repositories", Amount: 1}))
	timeutil.MockSet(now.AddDate(0, 1, 0))
	assert.Zero(t, readUsage(t, account, resource, "").Used)
	balances, count, err := quota.ListBalances(ctx, "2026-02", "", 1, 10)
	require.NoError(t, err)
	require.Equal(t, int64(1), count)
	assert.Equal(t, "repositories", balances[0].Resource)
}

func TestRunnerEgressLateSample(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	const resource = quota.RunnerEgressBytes
	reset := time.Date(2026, 2, 28, 16, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(reset.Add(-time.Hour))()
	ent := &enterprise.Enterprise{Slug: "egress", TimeZone: "Asia/Shanghai"}
	require.NoError(t, db.Insert(ctx, ent))
	pool, org := quota.Account{EnterpriseID: ent.ID}, quota.Account{OwnerID: 3}
	require.NoError(t, db.Insert(ctx, &enterprise.Org{EnterpriseID: ent.ID, OrgID: org.OwnerID}, &enterprise.Org{EnterpriseID: ent.ID, OrgID: 6}))
	for _, rule := range []quota.Policy{
		{EnterpriseID: ent.ID, Resource: resource, Mode: "hard", Limit: 100},
		{EnterpriseID: ent.ID, OwnerID: 6, Resource: resource, Mode: "hard", Limit: 50, Share: 32},
	} {
		require.NoError(t, quota.SetPolicy(ctx, 1, rule, "shared egress"))
	}
	timeutil.MockSet(reset.Add(time.Hour))
	sample := quota.Event{
		OwnerID: org.OwnerID, RepoID: 3, TaskID: 42, RunnerID: 11, RunnerClass: "site",
		Key: "egress:12:1", Source: "actions.cloud_egress", Resource: resource, Amount: 101,
		Start: reset.Add(-time.Minute), At: reset.Add(2 * time.Minute),
	}
	for range 2 {
		require.NoError(t, quota.Record(ctx, sample))
	}
	for _, account := range []quota.Account{pool, org} {
		assert.Equal(t, int64(33), readUsage(t, account, resource, "2026-02").Used)
		assert.Equal(t, int64(68), readUsage(t, account, resource, "").Used)
	}
	require.ErrorIs(t, quota.Check(ctx, org.OwnerID, resource, 1), quota.ErrExceeded)
	require.NoError(t, quota.Check(ctx, 6, resource, 1))
	filter := quota.EventFilter{Account: pool, Resource: resource, TaskID: sample.TaskID, RunnerID: sample.RunnerID, Month: "2026-03"}
	rows, total, err := quota.ListEvents(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, rows, 1)
	assert.Equal(t, reset.Unix(), rows[0].Start)
	assert.Equal(t, int64(68), rows[0].RawAmount)
	require.NoError(t, quota.Reverse(ctx, 1, org, rows[0].ID, "correct sample"))
	require.NoError(t, quota.Recalculate(ctx, pool, "2026-03"))
	assert.Zero(t, readUsage(t, pool, resource, "").Used)
	assert.Equal(t, int64(33), readUsage(t, pool, resource, "2026-02").Used)
	require.NoError(t, quota.Check(ctx, org.OwnerID, resource, 1))
}
