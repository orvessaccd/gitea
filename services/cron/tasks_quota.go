// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cron

import (
	"context"
	"time"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/quota"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	actions_service "gitea.dev/services/actions"
	"gitea.dev/services/cloudrunner"
	enterprise_service "gitea.dev/services/enterprise"
	quota_service "gitea.dev/services/quota"
	quota_alerts "gitea.dev/services/quota/alerts"
)

func registerEnterpriseTasks() {
	register := func(name, schedule string, atStart bool, run func(context.Context) error) {
		RegisterTaskFatal(name, &BaseConfig{
			Enabled:    true,
			RunAtStart: atStart,
			Schedule:   schedule,
		}, func(ctx context.Context, _ *user_model.User, _ *BaseConfig) error {
			return run(ctx)
		})
	}
	register("enterprise_identities", "@every 24h", false, enterprise_service.SyncAllIdentities)
	register("quota_inventory", "@every 24h", true, quota_service.ReconcileInventory)
	register("quota_physical", "@every 24h", false, quota_service.ReconcilePhysical)
	// Keep reconciling existing machines even when Actions is disabled.
	register("cloud_runners", "@every 20s", true, cloudrunner.Reconcile)
	register("cloud_runner_egress", "@every 5m", true, cloudrunner.ReconcileEgress)
	if setting.Actions.Enabled {
		register("quota_execution", "@every 5m", true, actions_model.ReconcileExecutionQuota)
		register("quota_history", "@every 1m", true, actions_model.BackfillExecutionHistory)
		register("quota_task_deadlines", "@every 1m", true, actions_service.StopOverdueTasks)
	}
	register("quota_settlement", "@every 1h", false, func(ctx context.Context) error {
		return quota.Sweep(ctx, time.Now())
	})
	register("quota_alerts", "@every 5m", false, quota_alerts.DispatchAlerts)
}
