// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"cmp"
	"context"
	"hash/fnv"
	"math"
	"slices"
	"strings"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

// GroupLock serializes changes to the public label namespace, including
// adding a pool from an account the group did not previously contain.
type GroupLock db.ResourceIndex

func (GroupLock) TableName() string { return "cloud_runner_group_lock" }

func init() { db.RegisterModel(new(GroupLock)) }

func GroupName(pool *Pool) string {
	if pool == nil {
		return ""
	}
	if pool.BillingGroup != "" {
		return strings.ToLower(pool.BillingGroup)
	}
	return strings.ToLower(pool.Label)
}

type GroupPrice struct {
	Group        string
	Extended     bool
	HourlyMicros int64
	Pools        []*Pool
}

func lockGroups(ctx context.Context, names ...string) error {
	if !db.InTransaction(ctx) {
		return util.ErrInvalidArgument
	}
	keys := make([]int64, 0, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		// Hashes are lock buckets only. Membership and uniqueness always use
		// the exact label, so a collision can only serialize unrelated updates.
		h := fnv.New64a()
		_, _ = h.Write([]byte(strings.ToLower(name)))
		keys = append(keys, int64(h.Sum64()&math.MaxInt64))
	}
	slices.Sort(keys)
	for _, key := range slices.Compact(keys) {
		if _, err := db.GetNextResourceIndex(ctx, GroupLock{}.TableName(), key); err != nil {
			return err
		}
	}
	return nil
}

func checkLabelNamespace(ctx context.Context, pool *Pool) error {
	group := GroupName(pool)
	var peers []Pool
	cond := builder.Neq{"id": pool.ID}.And(builder.In("label", pool.Label, group).Or(builder.Eq{"billing_group": pool.Label}))
	if err := currentRead(ctx, db.GetEngine(ctx).Where(cond).Cols("label", "billing_group")).Find(&peers); err != nil {
		return err
	}
	for i := range peers {
		if peers[i].Label == pool.Label || GroupName(&peers[i]) != group {
			return util.ErrAlreadyExist
		}
	}
	return nil
}

type groupKey struct {
	name     string
	extended bool
}

func groupPricesFor(pools []*Pool, sitePrice int64) ([]GroupPrice, error) {
	index := make(map[groupKey]int)
	var prices []GroupPrice
	for _, pool := range pools {
		if !pool.Enabled || pool.Currency != "CNY" {
			continue
		}
		for _, long := range []bool{false, true} {
			if long && !pool.AllowLong {
				continue
			}
			price, err := RetailHourlyMicrosAt(pool, long, sitePrice)
			if err != nil {
				return nil, err
			}
			key := groupKey{GroupName(pool), long}
			i, ok := index[key]
			if !ok {
				i = len(prices)
				index[key] = i
				prices = append(prices, GroupPrice{Group: key.name, Extended: long})
			}
			prices[i].HourlyMicros = max(prices[i].HourlyMicros, price)
			prices[i].Pools = append(prices[i].Pools, pool)
		}
	}
	slices.SortFunc(prices, func(a, b GroupPrice) int {
		if a.Group != b.Group {
			return cmp.Compare(a.Group, b.Group)
		}
		if a.Extended == b.Extended {
			return 0
		}
		if a.Extended {
			return 1
		}
		return -1
	})
	return prices, nil
}

// GroupPrices returns one quote per dispatch group and duration class. Busy
// pools still contribute their price, so availability cannot alter the tariff.
func GroupPrices(ctx context.Context) ([]GroupPrice, error) {
	pools, err := ListEnabledPools(ctx)
	if err != nil || len(pools) == 0 {
		return nil, err
	}
	card, err := quota.PricesAt(ctx, time.Unix(unixNow(), 0))
	if err != nil {
		return nil, err
	}
	return groupPricesFor(pools, card.RunnerHourlyMicros)
}

func priceForLabel(prices []GroupPrice, label string, extended bool) (*GroupPrice, error) {
	label = strings.ToLower(label)
	for i := range prices {
		g := &prices[i]
		if g.Extended != extended {
			continue
		}
		if g.Group == label {
			return g, nil
		}
		for _, p := range g.Pools {
			if p.Label == label {
				// Selecting one member restricts placement only, never its rate.
				one := *g
				one.Pools = []*Pool{p}
				return &one, nil
			}
		}
	}
	return nil, util.ErrNotExist
}

func GetGroupPrice(ctx context.Context, label string, extended bool) (*GroupPrice, error) {
	if ValidateLabel(label) != nil {
		return nil, util.ErrNotExist
	}
	prices, err := GroupPrices(ctx)
	if err != nil {
		return nil, err
	}
	return priceForLabel(prices, label, extended)
}

// PreviewGroupPrice replaces the saved candidate, including when the old
// candidate was the most expensive one. A draft can be priced before enabling.
func PreviewGroupPrice(ctx context.Context, pool *Pool, extended bool) (*GroupPrice, error) {
	if pool == nil || ValidateLabel(GroupName(pool)) != nil {
		return nil, util.ErrInvalidArgument
	}
	pools, err := ListEnabledPools(ctx)
	if err != nil {
		return nil, err
	}
	group := GroupName(pool)
	pools = slices.DeleteFunc(pools, func(p *Pool) bool { return p.ID == pool.ID || GroupName(p) != group })
	draft := *pool
	draft.Enabled = true
	draft.AllowLong = extended
	if draft.Currency == "" {
		draft.Currency = "CNY"
	}
	if draft.Currency != "CNY" {
		return nil, util.ErrInvalidArgument
	}
	pools = append(pools, &draft)
	card, err := quota.PricesAt(ctx, time.Unix(unixNow(), 0))
	if err != nil {
		return nil, err
	}
	prices, err := groupPricesFor(pools, card.RunnerHourlyMicros)
	if err != nil {
		return nil, err
	}
	return priceForLabel(prices, group, extended)
}

// lockReservationGroup locks the observed accounts in the same order as
// SavePool, then the group. If a new member arrived in between, retry with
// the expanded lock set instead of acquiring an account out of order.
func lockReservationGroup(ctx context.Context, l *Lease) ([]*Pool, error) {
	selected, err := GetPool(ctx, l.PoolID)
	if err != nil {
		return nil, err
	}
	if selected.AccountID != l.AccountID {
		return nil, ErrConflict
	}
	group := GroupName(selected)
	cond := builder.Or(builder.Eq{"billing_group": group}, builder.Eq{"label": group})
	var ids []int64
	if err := db.GetEngine(ctx).Table(new(Pool)).Distinct("account_id").Where(cond).Find(&ids); err != nil {
		return nil, err
	}
	ids = append(ids, l.AccountID)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if err := lockAccounts(ctx, ids...); err != nil {
		return nil, err
	}
	if err := lockGroups(ctx, group, selected.Label); err != nil {
		return nil, err
	}
	if err := lockPool(ctx, l.PoolID); err != nil {
		return nil, err
	}
	accountEnabled := make(map[int64]bool, len(ids))
	for batch := range slices.Chunk(ids, 200) {
		var accounts []Account
		if err := currentRead(ctx, db.GetEngine(ctx).In("id", batch).Cols("id", "enabled")).Find(&accounts); err != nil {
			return nil, err
		}
		for _, a := range accounts {
			accountEnabled[a.ID] = a.Enabled
		}
	}
	var members []*Pool
	if err := currentRead(ctx, db.GetEngine(ctx).Where(cond).And("enabled = ? AND currency = ?", true, "CNY").Asc("id")).Find(&members); err != nil {
		return nil, err
	}
	eligible := members[:0]
	for _, p := range members {
		enabled, ok := accountEnabled[p.AccountID]
		if !ok || GroupName(p) != group {
			return nil, ErrConflict
		}
		if enabled {
			eligible = append(eligible, p)
		}
	}
	return eligible, nil
}
