// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"
	"math/big"
	"time"
)

type openStorage struct {
	quantity, units     big.Int
	first, chargedSince int64
}

func storageRates(ctx context.Context, start, end int64) ([]*RateCard, error) {
	if start >= end {
		return nil, nil
	}
	cards, err := PriceIntervals(ctx, time.Unix(start, 0), time.Unix(end, 0))
	if err != nil {
		return nil, err
	}
	for _, card := range cards {
		if card.StorageGBHourMicros > 0 {
			return cards, nil
		}
	}
	return nil, nil
}

func (s *openStorage) add(g *Gauge, begin, end int64, cards []*RateCard) {
	start := max(begin, g.AsOf)
	if start >= end {
		return
	}
	if s.first == 0 || s.first > g.AsOf {
		s.first = g.AsOf
	}
	s.quantity.Add(&s.quantity, product(g.Amount, end-start))
	for i, card := range cards {
		if card.StorageGBHourMicros <= 0 {
			continue
		}
		from, to := max(start, card.EffectiveUnix), end
		if i+1 < len(cards) {
			to = min(to, cards[i+1].EffectiveUnix)
		}
		if from < to {
			if s.chargedSince == 0 || from < s.chargedSince {
				s.chargedSince = from
			}
			n := product(g.Amount, to-from)
			s.units.Add(&s.units, n.Mul(n, big.NewInt(card.StorageGBHourMicros)))
		}
	}
}

func (b *Balance) addOpen(s *openStorage) {
	n, first := &s.quantity, s.first
	if b.Resource == CNYMicros {
		var delta int64
		n, delta = wholeMicros(&s.units, b.ChargeRemainder)
		b.ChargeRemainder += delta
		first = s.chargedSince
	}
	total := exact(b.UsedExact, b.Used)
	total.Add(total, n)
	b.Used, b.UsedExact = saturated(total), total.String()
	b.RawUsed, b.Peak = b.Used, max(b.Peak, b.Used)
	if first != 0 && (b.FirstUnix == 0 || first < b.FirstUnix) {
		b.FirstUnix = first
	}
}

type openChargeMonth struct {
	cards     []*RateCard
	remainder int64
}

func openChargePrices(ctx context.Context, a Account, p *Period, end int64) (*openChargeMonth, error) {
	cards, err := storageRates(ctx, p.BeginUnix, min(end, p.EndUnix))
	if err != nil || len(cards) == 0 {
		return &openChargeMonth{}, err
	}
	b, err := balance(ctx, a.group(), CNYMicros, p.Month)
	if err != nil {
		return nil, err
	}
	return &openChargeMonth{cards: cards, remainder: b.ChargeRemainder}, nil
}

func (m *openChargeMonth) visit(origin *Entry, bytes int64, include bool, visit func(*Entry) error) error {
	return priceSlices(m.cards, origin.Start, origin.At, func(card *RateCard, from, to int64) error {
		if card.StorageGBHourMicros == 0 {
			return nil
		}
		quantity := product(bytes, to-from)
		units := chargeUnits(origin.Resource, quantity, card.StorageGBHourMicros)
		micros, delta := wholeMicros(units, m.remainder)
		m.remainder += delta
		if !include {
			return nil
		}
		key := fmt.Sprintf("%s:charge:%d", origin.Key, from)
		item := chargeEntry(origin, key, quantity, card.StorageGBHourMicros, from, to)
		item.Amount, item.AmountExact, item.ChargeRemainder = saturated(micros), micros.String(), delta
		return visit(item)
	})
}
