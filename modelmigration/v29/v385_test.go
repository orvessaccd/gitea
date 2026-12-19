// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package v29

import (
	"strings"
	"testing"

	"gitea.dev/modelmigration/migrationtest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseAndQuotaMigrations(t *testing.T) {
	type EnterpriseOrg struct {
		OrgID        int64 `xorm:"pk"`
		EnterpriseID int64
	}
	type QuotaEvent struct {
		OwnerID      int64
		EnterpriseID int64
		Digest       string
		AmountExact  string
	}

	type ActionTask struct {
		ID     int64 `xorm:"pk"`
		RepoID int64 `xorm:"INDEX"`
	}
	type ActionRunner struct {
		ID   int64 `xorm:"pk"`
		Name string
	}
	x, cleanup := migrationtest.PrepareTestEnv(t, 0, new(ActionTask), new(ActionRunner))
	defer cleanup()
	if x == nil || t.Failed() {
		return
	}
	ctx := t.Context()
	_, err := x.Insert(&ActionTask{ID: 27, RepoID: 3})
	require.NoError(t, err)
	_, err = x.Insert(&ActionRunner{ID: 29, Name: "self-hosted"})
	require.NoError(t, err)
	require.NoError(t, AddEnterpriseManagement(ctx, x))
	require.NoError(t, AddResourceMetering(ctx, x))
	require.NoError(t, AddTaskLimits(ctx, x))
	require.NoError(t, AddCloudRunners(ctx, x))
	require.NoError(t, AddUsagePricing(ctx, x))

	org := EnterpriseOrg{OrgID: 3, EnterpriseID: 17}
	event := QuotaEvent{
		OwnerID: org.OrgID, EnterpriseID: org.EnterpriseID,
		Digest: strings.Repeat("a", 64), AmountExact: "12000000000000000000",
	}
	_, err = x.Insert(&org)
	require.NoError(t, err)
	_, err = x.Insert(&event)
	require.NoError(t, err)

	// Retrying an interrupted upgrade must not reset membership or usage history.
	require.NoError(t, AddEnterpriseManagement(ctx, x))
	require.NoError(t, AddResourceMetering(ctx, x))
	require.NoError(t, AddTaskLimits(ctx, x))
	require.NoError(t, AddCloudRunners(ctx, x))
	require.NoError(t, AddUsagePricing(ctx, x))
	var runner struct {
		Name         string
		CloudLeaseID int64
	}
	foundRunner, err := x.Table("action_runner").Select("name, cloud_lease_id").Where("id = ?", 29).Get(&runner)
	require.NoError(t, err)
	require.True(t, foundRunner)
	assert.Equal(t, "self-hosted", runner.Name)
	assert.Zero(t, runner.CloudLeaseID)
	var legacy struct {
		RepoID           int64
		DeadlineUnix     int64
		LogRetentionDays int64
	}
	found, err := x.Table("action_task").Select("repo_id, deadline_unix, log_retention_days").Where("id = ?", 27).Get(&legacy)
	require.NoError(t, err)
	require.True(t, found)
	assert.EqualValues(t, 3, legacy.RepoID)
	assert.Zero(t, legacy.DeadlineUnix)
	assert.Zero(t, legacy.LogRetentionDays)
	var stored QuotaEvent
	found, err = x.Where("digest = ?", event.Digest).Get(&stored)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, event, stored)
	var linked EnterpriseOrg
	found, err = x.Where("org_id = ?", org.OrgID).Get(&linked)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, org, linked)

	_, err = x.Insert(&EnterpriseOrg{OrgID: org.OrgID, EnterpriseID: 18})
	require.Error(t, err, "an organization can belong to only one enterprise")
	_, err = x.Insert(&event)
	require.Error(t, err, "a retried usage event cannot be charged twice")
}
