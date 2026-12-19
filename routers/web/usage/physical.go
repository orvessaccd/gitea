// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"net/http"

	"gitea.dev/models/quota"
	"gitea.dev/services/context"
)

type physicalRow struct {
	*quota.Physical
	Difference int64
}

// Physical reads the last completed scan. Only the scheduled task contacts storage.
func Physical(ctx *context.Context) {
	if ctx.Doer == nil || !ctx.Doer.IsAdmin || !ctx.Doer.IsActive || ctx.Doer.ProhibitLogin {
		ctx.NotFound()
		return
	}
	snapshot, err := quota.LatestPhysical(ctx)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	rows := make([]physicalRow, 0, len(snapshot))
	for _, row := range snapshot {
		diff := row.StoredBytes - row.LogicalBytes
		if diff < 0 {
			diff = -diff
		}
		rows = append(rows, physicalRow{Physical: row, Difference: diff})
	}
	if len(rows) > 0 {
		ctx.Data["CollectedUnix"] = rows[0].CollectedUnix
	}
	ctx.Data["PhysicalRows"] = rows
	ctx.Data["PageIsAdminQuotas"] = true
	ctx.Data["Title"] = ctx.Tr("usage.physical.title")
	ctx.HTML(http.StatusOK, "usage/physical")
}
