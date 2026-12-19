// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"context"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"

	"xorm.io/builder"
)

func init() {
	quota.RegisterInventory("repositories", func(ctx context.Context, ownerID int64) ([]quota.InventoryItem, error) {
		count, err := db.GetEngine(ctx).Where("owner_id = ?", ownerID).Count(new(Repository))
		return []quota.InventoryItem{{Amount: count}}, err
	})
	quota.RegisterInventory("git_bytes", func(ctx context.Context, ownerID int64) ([]quota.InventoryItem, error) {
		var items []quota.InventoryItem
		err := db.GetEngine(ctx).Table("repository").Select("id AS repo_id, git_size AS amount").Where("owner_id = ? AND git_size > 0", ownerID).Find(&items)
		return items, err
	})
	for prefix, condition := range map[string]string{"attachment": "(release_id = 0 OR release_id IS NULL)", "release": "release_id > 0"} {
		quota.RegisterInventory(prefix+"_bytes", attachmentInventory(condition, "SUM(size)"))
		quota.RegisterInventory(prefix+"_count", attachmentInventory(condition, "COUNT(*)"))
	}
}

func attachmentInventory(cond, aggregate string) quota.InventoryReader {
	return func(ctx context.Context, ownerID int64) ([]quota.InventoryItem, error) {
		var items []quota.InventoryItem
		err := db.GetEngine(ctx).Table("attachment").Select("repo_id, "+aggregate+" AS amount").
			In("repo_id", builder.Select("id").From("repository").Where(builder.Eq{"owner_id": ownerID})).
			And(cond).GroupBy("repo_id").Find(&items)
		return items, err
	}
}
