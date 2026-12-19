// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"gitea.dev/models/db"
)

// The remainder is a signed delta so replay and reversal work in any order.
func wholeMicros(units *big.Int, carry int64) (*big.Int, int64) {
	total := new(big.Int).Add(units, big.NewInt(carry))
	q, r := new(big.Int).DivMod(total, big.NewInt(chargeDivisor), new(big.Int))
	return q, r.Int64() - carry
}

// An enterprise combines fractions from all its organizations. Its whole
// microyuan delta may differ from the originating organization's by one.
func (e *Entry) chargeForBalance(b *Balance) *Entry {
	if e.Resource != CNYMicros || e.QuantityExact == "" {
		return e
	}
	units := chargeUnits(e.Source, exact(e.QuantityExact, e.RawAmount), e.UnitPriceMicros)
	micros, remainder := wholeMicros(units, b.ChargeRemainder)
	if b.GroupID < 0 && e.OwnerID > 0 {
		e.PoolAdjustment = new(big.Int).Sub(micros, exact(e.AmountExact, e.Amount)).Int64()
		pool := *e
		pool.forAccount(groupAccount(b.GroupID))
		return &pool
	}
	e.Amount, e.AmountExact, e.ChargeRemainder = saturated(micros), micros.String(), remainder
	return e
}

func (e *Entry) forAccount(a Account) {
	if a.EnterpriseID > 0 && e.PoolAdjustment != 0 {
		n := exact(e.AmountExact, e.Amount)
		n.Add(n, big.NewInt(e.PoolAdjustment))
		e.Amount, e.AmountExact = saturated(n), n.String()
		e.ChargeRemainder -= e.PoolAdjustment * chargeDivisor
		e.PoolAdjustment = 0
	}
}

func priceSlices(cards []*RateCard, start, end int64, visit func(*RateCard, int64, int64) error) error {
	for i, card := range cards {
		from, to := max(start, card.EffectiveUnix), end
		if i+1 < len(cards) {
			to = min(to, cards[i+1].EffectiveUnix)
		}
		if from < to || start == end && from == start && to == end {
			if err := visit(card, from, to); err != nil {
				return err
			}
		}
	}
	return nil
}

func chargeEntry(origin *Entry, key string, quantity *big.Int, price, from, to int64) *Entry {
	e := *origin
	e.ID, e.Key, e.Digest, e.PolicyVersion = 0, key, digest(key, 0), ""
	e.ChargeOfID, e.Source, e.Resource = origin.ID, origin.Resource, CNYMicros
	e.QuantityExact, e.RawAmount, e.UnitPriceMicros = quantity.String(), saturated(quantity), price
	e.Amount, e.AmountExact = 0, ""
	e.At = to
	if from < to {
		e.Start = from
	}
	return &e
}

func recordCharge(ctx context.Context, origin *Entry, p *Period, snapshot *int64) error {
	if chargeFactor(origin.Resource) == 0 {
		return nil
	}
	quantity := exact(origin.AmountExact, origin.Amount)
	if snapshot != nil && origin.Resource == "runner_seconds" {
		quantity.SetInt64(origin.RawAmount)
	}
	if quantity.Sign() == 0 {
		return nil
	}
	start, end := origin.Start, origin.At
	if start == 0 {
		start = end
	}
	post := func(price, from, to int64) error {
		if price == 0 {
			return nil
		}
		n := portion(quantity, from-start, to-start, end-start)
		if n.Sign() == 0 {
			return nil
		}
		key := fmt.Sprintf("charge:%d:%d", origin.ID, from)
		return appendEntry(ctx, chargeEntry(origin, key, n, price, from, to), p)
	}
	if snapshot != nil {
		return post(*snapshot, start, end)
	}
	cards, err := PriceIntervals(ctx, time.Unix(start, 0), time.Unix(end, 0))
	if err != nil {
		return err
	}
	return priceSlices(cards, start, end, func(card *RateCard, from, to int64) error {
		return post(card.UnitPrice(origin.Resource), from, to)
	})
}

func reverseCharges(ctx context.Context, originalID, reversalID int64, p *Period) error {
	var charges []*Entry
	if err := db.GetEngine(ctx).Where("charge_of_id = ?", originalID).Asc("id").Find(&charges); err != nil {
		return err
	}
	for _, e := range charges {
		key := fmt.Sprintf("reverse:charge:%d", e.ID)
		n := exact(e.QuantityExact, e.RawAmount)
		n.Neg(n)
		e.ID, e.ChargeOfID, e.PolicyVersion = 0, reversalID, ""
		e.Key, e.Digest = key, digest(key, 0)
		e.QuantityExact, e.RawAmount = n.String(), saturated(n)
		if err := appendEntry(ctx, e, p); err != nil {
			return err
		}
	}
	return nil
}
