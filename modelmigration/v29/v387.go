// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package v29

import (
	"context"

	"gitea.dev/modelmigration/base"

	"xorm.io/xorm"
)

func AddTaskLimits(_ context.Context, x base.EngineMigration) error {
	type ActionTask struct {
		DeadlineUnix     int64 `xorm:"INDEX NOT NULL DEFAULT 0"`
		LogRetentionDays int64 `xorm:"NOT NULL DEFAULT 0"`
	}
	_, err := x.SyncWithOptions(xorm.SyncOptions{
		IgnoreConstrains:  true,
		IgnoreDropIndices: true,
	}, new(ActionTask))
	return err
}
