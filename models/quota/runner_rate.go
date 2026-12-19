// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

// RunnerRate is a site rule. A zero group or empty label matches all groups or labels.
type RunnerRate struct {
	ID              int64  `xorm:"pk autoincr"`
	SelfHosted      bool   `xorm:"UNIQUE(selector) NOT NULL"`
	GroupID         int64  `xorm:"UNIQUE(selector) NOT NULL"`
	Label           string `xorm:"VARCHAR(160) UNIQUE(selector) NOT NULL"`
	MultiplierMilli int64  `xorm:"NOT NULL"`
}

func (RunnerRate) TableName() string { return "quota_runner_rate" }

func init() {
	db.RegisterModel(new(RunnerRate))
}

func (rate *RunnerRate) describe() string {
	if rate == nil {
		return ""
	}
	return fmt.Sprintf("self_hosted=%t group=%d label=%q multiplier_milli=%d", rate.SelfHosted, rate.GroupID, rate.Label, rate.MultiplierMilli)
}

func SetRunnerRate(ctx context.Context, actorID int64, rate RunnerRate, reason string) error {
	rate.Label = strings.ToLower(strings.TrimSpace(rate.Label))
	if !validPolicyReason(actorID, reason) || rate.GroupID < 0 || utf8.RuneCountInString(rate.Label) > 160 ||
		strings.IndexFunc(rate.Label, unicode.IsControl) >= 0 || rate.MultiplierMilli < 0 || rate.MultiplierMilli > 1_000_000 {
		return util.ErrInvalidArgument
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockPolicyScope(ctx, Account{}); err != nil {
			return err
		}
		old, exists, err := db.Get[RunnerRate](ctx, builder.Eq{"self_hosted": rate.SelfHosted, "group_id": rate.GroupID, "label": rate.Label})
		if err != nil {
			return err
		}
		if exists {
			if old.MultiplierMilli == rate.MultiplierMilli {
				return nil
			}
			rate.ID = old.ID
			if _, err := db.GetEngine(ctx).ID(old.ID).Cols("multiplier_milli").Update(&rate); err != nil {
				return err
			}
		} else {
			rate.ID = 0
			if err := db.Insert(ctx, &rate); err != nil {
				return err
			}
		}
		return RecordPolicyChange(ctx, PolicyChange{
			ActorID: actorID, Action: "set_runner_rate", Resource: "runner_seconds",
			Before: old.describe(), After: rate.describe(), Reason: reason,
		})
	})
}

func DeleteRunnerRate(ctx context.Context, actorID, id int64, reason string) error {
	if !validPolicyReason(actorID, reason) || id <= 0 {
		return util.ErrInvalidArgument
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockPolicyScope(ctx, Account{}); err != nil {
			return err
		}
		old, found, err := db.GetByID[RunnerRate](ctx, id)
		if err != nil {
			return err
		}
		if !found {
			return util.ErrNotExist
		}
		if _, err := db.DeleteByID[RunnerRate](ctx, id); err != nil {
			return err
		}
		return RecordPolicyChange(ctx, PolicyChange{
			ActorID: actorID, Action: "delete_runner_rate", Resource: "runner_seconds",
			Before: old.describe(), Reason: reason,
		})
	})
}

func ListRunnerRates(ctx context.Context) ([]*RunnerRate, error) {
	var rates []*RunnerRate
	return rates, db.GetEngine(ctx).Asc("self_hosted", "group_id", "label").Find(&rates)
}

func ListRunnerRatesPage(ctx context.Context, opts db.ListOptions) ([]*RunnerRate, int64, error) {
	var rows []*RunnerRate
	sess := db.GetEngine(ctx).Asc("self_hosted", "group_id", "label", "id")
	db.SetSessionPagination(sess, &opts)
	total, err := sess.FindAndCount(&rows)
	return rows, total, err
}

// ResolveRunnerRate chooses an exact group before a generic one, then a matching label.
// When several labels apply, the highest rate wins regardless of the runner's label order.
func ResolveRunnerRate(ctx context.Context, selfHosted bool, groupID int64, labels []string) (int64, error) {
	var rates []*RunnerRate
	if err := db.GetEngine(ctx).Where("self_hosted = ?", selfHosted).
		In("group_id", int64(0), groupID).Find(&rates); err != nil {
		return 0, err
	}
	best, multiplier := -1, util.Iif(selfHosted, int64(0), int64(1000))
	for _, rule := range rates {
		specificity := 0
		if rule.GroupID != 0 {
			specificity += 2
		}
		if rule.Label != "" {
			if !util.SliceContainsString(labels, rule.Label, true) {
				continue
			}
			specificity++
		}
		if specificity > best || (specificity == best && rule.MultiplierMilli > multiplier) {
			best, multiplier = specificity, rule.MultiplierMilli
		}
	}
	return multiplier, nil
}
