// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"math"
	"slices"
	"time"

	"gitea.dev/models/db"

	"xorm.io/builder"
)

// Settle only completed months. A gauge change posts its own elapsed interval
// so stationary repositories need no hourly ledger writes.
func closeMonth(ctx context.Context, row Gauge, until int64) error {
	const batch = 100
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := db.WithTx2(ctx, func(tx context.Context) (int, error) {
			account := groupAccount(row.GroupID)
			parent, err := lockAccountAndParent(tx, account)
			if err != nil {
				return 0, err
			}
			if max(parent, account.EnterpriseID) != row.EnterpriseID {
				return 0, nil
			}
			var gauges []Gauge
			err = db.GetEngine(tx).Where("group_id = ? AND amount > 0 AND as_of < ?", row.GroupID, until).
				In("resource", storageResources).Asc("id").Limit(batch).Find(&gauges)
			if err != nil {
				return 0, err
			}
			for _, g := range gauges {
				if err := accrue(tx, &g, until); err != nil {
					return 0, err
				}
				g.AsOf = until
				if err := saveGauge(tx, &g); err != nil {
					return 0, err
				}
			}
			return len(gauges), nil
		})
		if err != nil || n < batch {
			return err
		}
	}
}

func observeStorage(ctx context.Context, a Account, p *Period, at time.Time, resource string) error {
	limit, _, _, err := EffectiveLimit(ctx, a, resource, at)
	if err != nil || limit < 0 {
		return err
	}
	return db.WithTx(ctx, func(tx context.Context) error {
		if err := LockAccount(tx, a); err != nil {
			return err
		}
		usage, err := accountUsage(tx, a, resource, p, at, "")
		if err != nil {
			return err
		}
		return ObserveUsage(tx, a, usage, at)
	})
}

// Sweep reclaims expired reservations, closes elapsed storage intervals and
// observes current thresholds even if no files have changed since the last run.
func Sweep(ctx context.Context, at time.Time) error {
	if at.IsZero() {
		at = nowUTC()
	}
	if _, err := db.GetEngine(ctx).Where("expires_unix <= ?", at.Unix()).Delete(new(Reservation)); err != nil {
		return err
	}
	var notify []string
	err := db.GetEngine(ctx).Table(new(Policy)).Where(builder.In("resource", "storage_byte_seconds", CNYMicros)).Distinct("resource").Find(&notify)
	if err != nil {
		return err
	}
	// On sites with free storage there is no open cost to observe per account.
	if slices.Contains(notify, CNYMicros) {
		priced, err := db.Exist[RateCard](ctx, builder.Gt{"storage_gb_hour_micros": 0})
		if err != nil {
			return err
		}
		if !priced {
			notify = slices.DeleteFunc(notify, func(r string) bool { return r == CNYMicros })
		}
	}
	pools := map[int64]*Period{}
	last := int64(math.MinInt64)
	for {
		var items []Gauge
		err := db.GetEngine(ctx).Table(new(Gauge)).Select("group_id, enterprise_id, MIN(as_of) AS as_of").
			Where("group_id > ? AND amount > 0 AND as_of < ?", last, at.Unix()).In("resource", storageResources).
			GroupBy("group_id, enterprise_id").Asc("group_id").Limit(500).Find(&items)
		if err != nil {
			return err
		}
		if len(items) == 0 {
			break
		}
		for _, row := range items {
			if err := ctx.Err(); err != nil {
				return err
			}
			last = row.GroupID
			p := pools[row.EnterpriseID]
			if p == nil {
				if row.EnterpriseID == 0 {
					p = newPeriod(0, at.UTC())
				} else {
					p, err = periodAt(ctx, -row.EnterpriseID, at, false)
					if err != nil {
						return err
					}
				}
				pools[row.EnterpriseID] = p
			}
			if row.AsOf < p.BeginUnix {
				if err := closeMonth(ctx, row, p.BeginUnix); err != nil {
					return err
				}
			}
			if row.GroupID > 0 {
				for _, resource := range notify {
					if err := observeStorage(ctx, groupAccount(row.GroupID), p, at, resource); err != nil {
						return err
					}
				}
			}
		}
	}
	for _, resource := range notify {
		for pool, p := range pools {
			if pool > 0 {
				if err := observeStorage(ctx, Account{EnterpriseID: pool}, p, at, resource); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
