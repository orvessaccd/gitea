// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"cmp"
	"context"
	"math/big"
	"slices"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

type (
	summaryKey      struct{ group int64 }
	summarySnapshot struct {
		balances     map[string]Balance
		reservations map[string]*big.Int
		storage      *openStorage
	}
)

func balanceSnapshot(ctx context.Context, a Account, month string) (map[string]Balance, error) {
	var rows []Balance
	err := db.GetEngine(ctx).SQL(`SELECT b.group_id, b.resource, b.cycle_month, b.peak, b.used, b.raw_used, b.used_exact, b.charge_remainder, s.first_unix
        FROM quota_balance b JOIN (
            SELECT resource, MAX(cycle_month) AS last_month, MIN(first_unix) AS first_unix
            FROM quota_balance WHERE group_id = ? AND cycle_month <= ? GROUP BY resource
        ) s ON s.resource = b.resource AND s.last_month = b.cycle_month
        WHERE b.group_id = ?`, a.group(), month, a.group()).Find(&rows)
	if err != nil {
		return nil, err
	}
	balances := make(map[string]Balance, len(rows))
	for _, b := range rows {
		if b.Month != month {
			if IsMonthly(b.Resource) {
				b.Used, b.RawUsed, b.UsedExact, b.ChargeRemainder = 0, 0, "0", 0
			}
			b.Month, b.Peak, b.Opening = month, b.Used, b.Used
		}
		balances[b.Resource] = b
	}
	return balances, nil
}

// AuditBalances excludes live intervals and pending reservations so a change
// log can show the ledger entry's exact effect independently of elapsed time.
func AuditBalances(ctx context.Context, a Account, month string) (map[string]string, error) {
	if !a.valid() || !validMonth(month) {
		return nil, util.ErrInvalidArgument
	}
	rows, err := balanceSnapshot(ctx, a, month)
	if err != nil {
		return nil, err
	}
	totals := make(map[string]string, len(Resources))
	for _, resource := range Resources {
		b := rows[resource]
		totals[resource] = exact(b.UsedExact, b.Used).String()
	}
	return totals, nil
}

// A dashboard reads all resources in one round trip per table. Admission and
// settlement deliberately use fresh rows inside the account transaction.
func withSummary(ctx context.Context, a Account, p *Period, at time.Time) (context.Context, error) {
	ctx, err := WithQuotaPolicies(ctx, a, time.Unix(min(at.Unix(), p.EndUnix-1), 0))
	if err != nil {
		return nil, err
	}
	balances, err := balanceSnapshot(ctx, a, p.Month)
	if err != nil {
		return nil, err
	}
	storage, err := pendingStorage(ctx, a, p, at, "")
	if err != nil {
		return nil, err
	}
	snap := &summarySnapshot{balances: balances, reservations: make(map[string]*big.Int), storage: storage}
	if p.BeginUnix <= at.Unix() && at.Unix() < p.EndUnix {
		var active []Reservation
		if err := db.GetEngine(ctx).Where(a.filter().And(builder.Gt{"expires_unix": at.Unix()})).Cols("resource", "amount", "amount_exact", "charge_micros").Find(&active); err != nil {
			return nil, err
		}
		add := func(resource string, amount *big.Int) {
			if snap.reservations[resource] == nil {
				snap.reservations[resource] = new(big.Int)
			}
			snap.reservations[resource].Add(snap.reservations[resource], amount)
		}
		for _, r := range active {
			n := exact(r.AmountExact, r.Amount)
			add(r.Resource, n)
			if r.ChargeMicros > 0 {
				add(CNYMicros, big.NewInt(r.ChargeMicros))
			}
			if isStorage(r.Resource) {
				add("storage_bytes", n)
			}
		}
	}
	return context.WithValue(ctx, summaryKey{a.group()}, snap), nil
}

// Live byte-seconds and their cost cannot be ordered in SQL by their persisted part alone.
// Stream the active gauges once and keep one exact total per billed account.
func storageBalances(ctx context.Context, month, resource string, page, pageSize int) ([]*Balance, int64, error) {
	now := nowUTC()
	base, _ := time.Parse(monthFormat, month)
	periods := map[int64]*Period{0: newPeriod(0, base)}
	latest := min(now.Unix(), base.AddDate(0, 1, 0).Add(24*time.Hour).Unix())
	var cards []*RateCard
	if resource == CNYMicros {
		var err error
		cards, err = storageRates(ctx, base.Add(-24*time.Hour).Unix(), latest)
		if err != nil {
			return nil, 0, err
		}
		if len(cards) == 0 {
			return persistedBalances(ctx, month, resource, page, pageSize)
		}
	}
	var rows []*Balance
	if err := db.GetEngine(ctx).Where("resource = ? AND cycle_month = ?", resource, month).Find(&rows); err != nil {
		return nil, 0, err
	}
	byGroup := make(map[int64]*Balance, len(rows))
	for _, row := range rows {
		byGroup[row.GroupID] = row
	}
	var lastID int64
	for {
		var items []Gauge
		err := db.GetEngine(ctx).Where("id > ? AND amount > 0 AND as_of < ?", lastID, latest).In("resource", storageResources).Asc("id").Limit(1000).Find(&items)
		if err != nil {
			return nil, 0, err
		}
		if len(items) == 0 {
			break
		}
		for _, g := range items {
			lastID = g.ID
			p := periods[g.EnterpriseID]
			if p == nil {
				p, err = periodByMonth(ctx, -g.EnterpriseID, month, now)
				if err != nil {
					return nil, 0, err
				}
				periods[g.EnterpriseID] = p
			}
			var live openStorage
			live.add(&g, p.BeginUnix, min(now.Unix(), p.EndUnix), cards)
			if live.first == 0 || resource == CNYMicros && live.chargedSince == 0 {
				continue
			}
			for _, id := range []int64{g.GroupID, -g.EnterpriseID} {
				if id == 0 {
					continue
				}
				b := byGroup[id]
				if b == nil {
					b = &Balance{GroupID: id, Resource: resource, Month: month}
					rows = append(rows, b)
					byGroup[id] = b
				}
				b.addOpen(&live)
				if g.GroupID < 0 {
					break
				}
			}
		}
	}
	slices.SortFunc(rows, func(a, b *Balance) int {
		if c := exact(b.UsedExact, b.Used).Cmp(exact(a.UsedExact, a.Used)); c != 0 {
			return c
		}
		return cmp.Compare(a.GroupID, b.GroupID)
	})
	size, offset := pageBounds(page, pageSize)
	start := min(offset, len(rows))
	return rows[start:min(start+size, len(rows))], int64(len(rows)), nil
}
