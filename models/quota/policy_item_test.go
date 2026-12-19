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
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaPolicyItemLimits(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	e := &enterprise.Enterprise{Slug: "quota-items", Name: "Quota", CreatorID: 1}
	require.NoError(t, db.Insert(ctx, e))
	require.NoError(t, db.Insert(ctx, &enterprise.Org{EnterpriseID: e.ID, OrgID: 3}))
	org := quota.Account{OwnerID: 3}
	pool := quota.Account{EnterpriseID: e.ID}
	const resource = "artifact_bytes"
	item := func(size, days int64) {
		t.Helper()
		limit, retention, err := quota.ItemPolicy(ctx, 3, resource)
		require.NoError(t, err)
		assert.Equal(t, size, limit)
		assert.Equal(t, days, retention)
		rules, err := quota.ItemPolicies(ctx, org)
		require.NoError(t, err)
		assert.Equal(t, quota.ItemLimits{ItemLimit: size, RetentionDays: days}, rules[resource])
	}
	item(0, 0)
	defaults := quota.Policy{Resource: resource, Mode: "track", ItemLimit: 400, RetentionDays: 20}
	require.NoError(t, quota.SetPolicy(ctx, 1, defaults, "site"))
	item(400, 20)
	defaults.Plan, defaults.ItemLimit, defaults.RetentionDays = "trial", 300, 15
	require.NoError(t, quota.SetPolicy(ctx, 1, defaults, "trial template"))
	expires := now.AddDate(0, 1, 0)
	require.NoError(t, quota.AssignPlan(ctx, 1, org, defaults.Plan, expires.Unix(), "start trial"))
	item(300, 15)
	p := quota.Policy{Resource: resource, EnterpriseID: e.ID, Mode: "soft", Limit: 1000, ItemLimit: 180, RetentionDays: 10}
	require.NoError(t, quota.SetPolicy(ctx, 1, p, "pool"))
	child := quota.Policy{Resource: resource, EnterpriseID: e.ID, OwnerID: 3, Mode: "unlimited", ItemLimit: 130, RetentionDays: 18}
	require.NoError(t, quota.SetPolicy(ctx, 1, child, "organization"))
	item(130, 10)
	_, err := quota.CreateGrant(ctx, 1, quota.Grant{EnterpriseID: e.ID, Resource: resource, ExpiresUnix: expires.Unix(), Exempt: true, Reason: "waive total"}, true)
	require.NoError(t, err)
	item(130, 10)
	require.NoError(t, quota.CheckItem(ctx, 3, resource, 130))
	err = quota.CheckItem(ctx, 3, resource, 131)
	require.ErrorIs(t, err, quota.ErrExceeded)
	assert.ErrorContains(t, err, resource)
	assert.ErrorContains(t, err, "130")

	timeutil.MockSet(now.AddDate(0, 0, 1))
	child.Mode = "inherit"
	require.NoError(t, quota.SetPolicy(ctx, 1, child, "drop override"))
	item(180, 10)
	p.Mode, p.ItemLimit, p.RetentionDays = "track", 0, 0
	require.NoError(t, quota.SetPolicyOptions(ctx, 1, p, "omitted", nil, nil))
	item(180, 10)
	zero := int64(0)
	require.NoError(t, quota.SetPolicyOptions(ctx, 1, p, "clear retention", nil, &zero))
	item(180, 15)
	audit, err := quota.ListPolicyChanges(ctx, pool, 1)
	require.NoError(t, err)
	require.Len(t, audit, 1)
	assert.Contains(t, audit[0].Before, "retention_days=10")
	assert.Contains(t, audit[0].After, "item_limit=180 retention_days=0")
	require.NoError(t, quota.SetPolicyOptions(ctx, 1, p, "clear size", &zero, nil))
	item(300, 15)
	timeutil.MockSet(expires)
	item(400, 20)
	history, err := quota.ItemPoliciesAt(ctx, org, now)
	require.NoError(t, err)
	assert.Equal(t, quota.ItemLimits{ItemLimit: 130, RetentionDays: 10}, history[resource])
	history, err = quota.ItemPoliciesAt(ctx, pool, now)
	require.NoError(t, err)
	assert.Equal(t, quota.ItemLimits{ItemLimit: 180, RetentionDays: 10}, history[resource])
}

func TestQuotaPolicyItemResources(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	for _, resource := range []string{"git_bytes", "lfs_bytes", "package_bytes", "attachment_bytes", "release_bytes", "artifact_bytes", "runner_seconds"} {
		assert.True(t, quota.SupportsItemLimit(resource))
		p := quota.Policy{OwnerID: 2, Resource: resource, Mode: "unlimited", ItemLimit: 900}
		require.NoError(t, quota.SetPolicy(ctx, 1, p, "per object"))
		limit, _, err := quota.ItemPolicy(ctx, 2, resource)
		require.NoError(t, err)
		assert.Equal(t, int64(900), limit)
	}
	assert.False(t, quota.SupportsItemLimit("log_bytes"))
	assert.False(t, quota.SupportsRetention("git_bytes"))
	assert.True(t, quota.SupportsRetention("log_bytes"))
	assert.True(t, quota.SupportsRetention("artifact_bytes"))
	logs := quota.Policy{OwnerID: 2, Resource: "log_bytes", Mode: "track", RetentionDays: 30}
	require.NoError(t, quota.SetPolicy(ctx, 1, logs, "log retention"))
	limit, retention, err := quota.ItemPolicy(ctx, 2, "log_bytes")
	require.NoError(t, err)
	assert.Zero(t, limit)
	assert.Equal(t, int64(30), retention)
	for _, p := range []quota.Policy{
		{Resource: "cache_bytes", ItemLimit: 100},
		{Resource: "log_bytes", ItemLimit: 100},
		{Resource: "git_bytes", RetentionDays: 1},
		{Resource: "artifact_bytes", RetentionDays: -1},
		{Resource: "artifact_bytes", RetentionDays: quota.MaxRetentionDays + 1},
		{Resource: "runner_seconds", ItemLimit: quota.MaxJobDurationSeconds + 1},
		{Resource: "package_bytes", ItemLimit: -1},
	} {
		p.Mode = "track"
		require.ErrorIs(t, quota.SetPolicy(ctx, 1, p, "invalid"), util.ErrInvalidArgument)
	}
	require.ErrorIs(t, quota.CheckItem(ctx, 2, "git_bytes", -1), util.ErrInvalidArgument)
	require.ErrorIs(t, quota.CheckItem(ctx, 0, "git_bytes", 1), util.ErrInvalidArgument)
	require.ErrorIs(t, quota.CheckItem(ctx, 2, "storage_bytes", 1), util.ErrInvalidArgument)
}
