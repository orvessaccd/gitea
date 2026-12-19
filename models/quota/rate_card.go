// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"
)

// RateCard versions are append-only. All prices use millionths of one yuan
// and decimal gigabytes. A zero rate records usage without debiting the budget.
type RateCard struct {
	ID                  int64 `xorm:"pk autoincr"`
	PreviousID          int64 `xorm:"UNIQUE NOT NULL"`
	EffectiveUnix       int64 `xorm:"INDEX NOT NULL"`
	ActorID             int64
	RunnerHourlyMicros  int64
	EgressGBMicros      int64
	StorageGBHourMicros int64
	UploadGBMicros      int64
	DownloadGBMicros    int64
	EgressLimitBytes    int64
}

func (RateCard) TableName() string { return "quota_rate_card" }

func init() {
	db.RegisterModel(new(RateCard))
}

const (
	CNYUnit   = 1_000_000
	BillingGB = 1_000_000_000
)

func (card *RateCard) UnitPrice(resource string) int64 {
	switch resource {
	case "runner_seconds":
		return card.RunnerHourlyMicros
	case RunnerEgressBytes:
		return card.EgressGBMicros
	case "storage_byte_seconds":
		return card.StorageGBHourMicros
	case "upload_bytes":
		return card.UploadGBMicros
	case "download_bytes":
		return card.DownloadGBMicros
	}
	return 0
}

func PricesAt(ctx context.Context, at time.Time) (*RateCard, error) {
	var card RateCard
	ok, err := db.GetEngine(ctx).Where("effective_unix <= ?", at.Unix()).Desc("effective_unix", "id").Get(&card)
	if err != nil {
		return nil, err
	}
	if !ok {
		card.EgressGBMicros = CNYUnit
		card.EgressLimitBytes = BillingGB
	}
	return &card, nil
}

// PriceIntervals includes the version in effect at start and each change
// inside [start,end). For a single timestamp, the last revision wins.
func PriceIntervals(ctx context.Context, start, end time.Time) ([]*RateCard, error) {
	first, err := PricesAt(ctx, start)
	if err != nil {
		return nil, err
	}
	out := []*RateCard{first}
	if end.Unix() <= start.Unix()+1 {
		return out, nil
	}
	var cards []*RateCard
	if err = db.GetEngine(ctx).Where("effective_unix > ? AND effective_unix < ?", start.Unix(), end.Unix()).Asc("effective_unix", "id").Find(&cards); err != nil {
		return nil, err
	}
	for _, card := range cards {
		if last := len(out) - 1; out[last].EffectiveUnix == card.EffectiveUnix {
			out[last] = card
		} else {
			out = append(out, card)
		}
	}
	return out, nil
}

var ErrPriceConflict = errors.New("the rate card has changed")

func (card RateCard) snapshot() string {
	return fmt.Sprintf("version=%d runner_hour=%d egress_gb=%d storage_gb_hour=%d upload_gb=%d download_gb=%d cap_bytes=%d",
		card.ID, card.RunnerHourlyMicros, card.EgressGBMicros, card.StorageGBHourMicros, card.UploadGBMicros, card.DownloadGBMicros, card.EgressLimitBytes)
}

// SavePrices uses the submitted version as a unique predecessor so two
// operators cannot silently replace one another's changes.
func SavePrices(ctx context.Context, actorID int64, card RateCard, reason string) error {
	if card.ID < 0 || card.EgressLimitBytes < 1 || !validPolicyReason(actorID, reason) {
		return util.ErrInvalidArgument
	}
	for _, rate := range []int64{card.RunnerHourlyMicros, card.EgressGBMicros, card.StorageGBHourMicros, card.UploadGBMicros, card.DownloadGBMicros} {
		if rate < 0 {
			return util.ErrInvalidArgument
		}
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		now := nowUTC()
		prev, err := PricesAt(ctx, now)
		if err != nil {
			return err
		}
		if prev.ID != card.ID {
			return ErrPriceConflict
		}
		card.ID, card.PreviousID, card.ActorID, card.EffectiveUnix = 0, prev.ID, actorID, now.Unix()
		if err := db.Insert(ctx, &card); err != nil {
			return err
		}
		return RecordPolicyChange(ctx, PolicyChange{
			ActorID: actorID, Action: "pricing.update", Resource: CNYMicros,
			Before: prev.snapshot(), After: card.snapshot(), Reason: reason,
		})
	})
}
