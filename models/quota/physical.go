// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"

	"gitea.dev/models/db"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
)

// Physical contains one storage category. No object keys or paths are retained.
type Physical struct {
	ID            int64 `xorm:"pk autoincr"`
	StartedNano   int64 `xorm:"INDEX"`
	CollectedUnix timeutil.TimeStamp
	Kind          string `xorm:"VARCHAR(32)"`
	Backend       string `xorm:"VARCHAR(16)"`
	State         string `xorm:"VARCHAR(16)"`
	Objects       int64
	StoredBytes   int64
	LogicalBytes  int64
	LogicalKnown  bool
	PendingBytes  int64
	GzipInput     int64
	GzipStored    int64
	DatabaseBytes int64
	Skipped       int64
}

func (Physical) TableName() string { return "quota_physical" }

func init() {
	db.RegisterModel(new(Physical))
}

// SavePhysical publishes all categories together. A slow node must not overwrite a newer result.
func SavePhysical(ctx context.Context, startedNano int64, rows []*Physical) error {
	if len(rows) == 0 || startedNano <= 0 {
		return util.ErrInvalidArgument
	}
	now := timeutil.TimeStampNow()
	for _, row := range rows {
		row.StartedNano, row.CollectedUnix = startedNano, now
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.Insert(ctx, rows); err != nil {
			return err
		}
		_, err := db.GetEngine(ctx).Where("started_nano < ?", startedNano).Delete(new(Physical))
		return err
	})
}

func LatestPhysical(ctx context.Context) ([]*Physical, error) {
	var rows []*Physical
	err := db.GetEngine(ctx).Where("started_nano = (SELECT MAX(started_nano) FROM quota_physical)").Asc("id").Find(&rows)
	return rows, err
}

// PhysicalLogicalTotals excludes shared pools, which already contain the same owner charges.
func PhysicalLogicalTotals(ctx context.Context) (map[string]int64, error) {
	var sums []struct {
		Resource string
		Amount   int64
	}
	err := db.GetEngine(ctx).Table(new(Gauge)).
		Select("resource, SUM(amount) AS amount").Where("group_id > 0 AND amount > 0").
		GroupBy("resource").Find(&sums)
	if err != nil {
		return nil, err
	}
	totals := make(map[string]int64)
	for _, sum := range sums {
		if isStorage(sum.Resource) {
			totals[sum.Resource] = sum.Amount
		}
	}
	return totals, nil
}
