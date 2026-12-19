// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"context"
	"maps"
	"math"
	"slices"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

type PoolUsage struct {
	Active                                         int64
	AccruedMicros, ReservedMicros, RemainingMicros int64
}

// Sum differences of the rounded cumulative price so splitting an instance
// over month boundaries or into elapsed and reserved time never rounds twice.
func intervalCost(l *Lease, from, until int64) (int64, error) {
	from = max(from, l.CreatedUnix)
	if until <= from {
		return 0, nil
	}
	end, err := CostMicros(l.HourlyMicros, until-l.CreatedUnix)
	if err != nil {
		return 0, err
	}
	if from == l.CreatedUnix {
		return end, nil
	}
	start, err := CostMicros(l.HourlyMicros, from-l.CreatedUnix)
	return end - start, err
}

func addCost(total, amount int64) int64 {
	if amount > math.MaxInt64-total {
		return math.MaxInt64
	}
	return total + amount
}

func usageInMonth(ctx context.Context, pools []*Pool, start time.Time, at int64) (map[int64]PoolUsage, error) {
	out := make(map[int64]PoolUsage, len(pools))
	ids := make([]int64, 0, len(pools))
	for _, pool := range pools {
		ids = append(ids, pool.ID)
	}
	if len(ids) == 0 {
		return out, nil
	}
	beg, end := start.Unix(), start.AddDate(0, 1, 0).Unix()
	const batch = 500
	var after int64
	for {
		var rows []Lease
		// A release at midnight has no compute time in the new month, but
		// can include a final outbound traffic report at that exact second.
		q := db.GetEngine(ctx).In("pool_id", ids).And("id > ? AND created_unix < ?", after, end).
			And(builder.Or(activeLeaseCondition(), builder.Gte{"released_unix": beg})).
			Cols("id", "pool_id", "state", "hourly_micros", "created_unix", "released_unix", "reserved_until_unix", "accrued_micros",
				"egress_cost_micros", "egress_bytes", "egress_limit_bytes", "egress_final_unix", "egress_reported_unix", "egress_monthly_json").
			Asc("id").Limit(batch)
		err := currentRead(ctx, q).Find(&rows)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			l := &rows[i]
			after = l.ID
			u := out[l.PoolID]
			stop := min(end, at)
			if terminal(l.State) {
				// A completed lease wholly inside this period already has
				// an exact total. Only straddling intervals need re-pricing.
				if l.CreatedUnix >= beg && l.ReleasedUnix <= stop && l.AccruedMicros > 0 {
					u.AccruedMicros = addCost(u.AccruedMicros, l.AccruedMicros)
					out[l.PoolID] = u
					continue
				}
				stop = min(stop, l.ReleasedUnix)
			} else {
				u.Active++
				reserved, err := intervalCost(l, max(beg, stop), min(end, l.ReservedUntilUnix))
				if err != nil {
					return nil, err
				}
				u.ReservedMicros = addCost(u.ReservedMicros, reserved)
			}
			accrued, err := intervalCost(l, beg, stop)
			if err != nil {
				return nil, err
			}
			u.AccruedMicros = addCost(u.AccruedMicros, accrued)
			egress, held, err := monthEgressCost(l, beg, !terminal(l.State) && (l.ReservedUntilUnix > beg || at >= beg))
			if err != nil {
				return nil, err
			}
			u.AccruedMicros = addCost(u.AccruedMicros, egress)
			u.ReservedMicros = addCost(u.ReservedMicros, held)
			out[l.PoolID] = u
		}
		if len(rows) < batch {
			break
		}
	}
	for _, pool := range pools {
		u := out[pool.ID]
		u.RemainingMicros = -1
		if pool.MonthlyBudgetMicros > 0 {
			u.RemainingMicros = max(0, pool.MonthlyBudgetMicros-addCost(u.AccruedMicros, u.ReservedMicros))
		}
		out[pool.ID] = u
	}
	return out, nil
}

// GetPoolsUsage batches the administrator's pool list without fetching tokens,
// bootstrap state or the entire instance history.
func GetPoolsUsage(ctx context.Context, poolIDs []int64, at time.Time) (map[int64]PoolUsage, error) {
	if at.IsZero() {
		at = time.Unix(unixNow(), 0)
	}
	out := make(map[int64]PoolUsage, len(poolIDs))
	for ids := range slices.Chunk(poolIDs, 200) {
		var pools []*Pool
		if err := db.GetEngine(ctx).In("id", ids).Cols("id", "monthly_budget_micros").Find(&pools); err != nil {
			return nil, err
		}
		totals, err := usageInMonth(ctx, pools, monthStart(at), at.Unix())
		if err != nil {
			return nil, err
		}
		maps.Copy(out, totals)
	}
	return out, nil
}

func GetPoolUsage(ctx context.Context, poolID int64, at time.Time) (PoolUsage, error) {
	out, err := GetPoolsUsage(ctx, []int64{poolID}, at)
	if err != nil {
		return PoolUsage{}, err
	}
	u, ok := out[poolID]
	if !ok {
		return PoolUsage{}, util.ErrNotExist
	}
	return u, nil
}

// All launches for a given pool hold its row lock while checking capacity,
// including any budget already committed for the following month.
func admitLease(ctx context.Context, pool *Pool, l *Lease) error {
	n, err := currentRead(ctx, db.GetEngine(ctx).Where("pool_id = ?", pool.ID).And(activeLeaseCondition())).Count(new(Lease))
	if err != nil {
		return err
	}
	if n >= int64(pool.MaxConcurrent) {
		return ErrUnavailable
	}
	if pool.MonthlyBudgetMicros == 0 {
		return nil
	}
	egress, err := EgressMicros(l.EgressCostMicros, l.EgressLimitBytes)
	if err != nil {
		return err
	}
	start := monthStart(time.Unix(l.CreatedUnix, 0))
	for start.Unix() < l.ReservedUntilUnix {
		next := start.AddDate(0, 1, 0)
		cost, err := intervalCost(l, start.Unix(), min(next.Unix(), l.ReservedUntilUnix))
		if err != nil {
			return err
		}
		cost = addCost(cost, egress)
		if cost > pool.MonthlyBudgetMicros {
			return ErrUnavailable
		}
		usage, err := usageInMonth(ctx, []*Pool{pool}, start, l.CreatedUnix)
		if err != nil {
			return err
		}
		if cost > usage[pool.ID].RemainingMicros {
			return ErrUnavailable
		}
		start = next
	}
	return nil
}
