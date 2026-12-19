// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"strings"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	"gitea.dev/services/context"
	"gitea.dev/services/cron"
)

func loadCoverage(ctx *context.Context) error {
	var totals struct {
		Accounts    int64
		Inventoried int64
	}
	if _, err := db.GetEngine(ctx).Table("user").Alias("u").
		Join("LEFT", "quota_inventory", "quota_inventory.owner_id = u.id AND quota_inventory.started_unix > 0").
		Select("COUNT(*) AS accounts, COUNT(quota_inventory.owner_id) AS inventoried").
		Get(&totals); err != nil {
		return err
	}
	history, found, err := db.GetByID[actions_model.ActionQuotaHistory](ctx, 1)
	if err != nil {
		return err
	}
	if found {
		ctx.Data["ExecutionHistory"] = history
	}
	var tasks cron.TaskTable
	for _, row := range cron.ListTasks() {
		if strings.HasPrefix(row.Name, "quota_") {
			tasks = append(tasks, row)
		}
	}
	ctx.Data["MeteringTasks"] = tasks
	ctx.Data["InventoryTotals"] = totals
	return nil
}
