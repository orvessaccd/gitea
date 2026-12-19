// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/modules/log"

	"xorm.io/builder"
)

// ReconcileInventory walks active accounts by primary key. An empty account
// that once had files still needs a final scan to clear any stale gauges.
func ReconcileInventory(ctx context.Context) error {
	const batch = 100
	var last int64
	failures := 0
	for {
		var ids []int64
		active := builder.Or(
			builder.In("id", builder.Select("owner_id").From("repository")),
			builder.In("id", builder.Select("owner_id").From("package")),
			// Record a coverage start for accounts with no files too. Later
			// scans can skip them unless a live gauge still needs clearing.
			builder.NotIn("id", builder.Select("owner_id").From("quota_inventory")),
			builder.In("id", builder.Select("group_id").From("quota_gauge").Where(builder.Gt{"amount": 0})),
		)
		if err := db.GetEngine(ctx).Table("user").Select("id").Where("id > ?", last).And(active).Asc("id").Limit(batch).Find(&ids); err != nil {
			return err
		}
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := quota.ReconcileOwner(ctx, id); err != nil {
				failures++
				log.Error("Quota inventory reconciliation for owner %d: %v", id, err)
			}
			last = id
		}
		if len(ids) < batch {
			break
		}
	}
	if failures > 0 {
		return fmt.Errorf("could not reconcile inventory for %d account(s)", failures)
	}
	return nil
}
