// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"math/big"
	"strconv"
	"strings"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

// Alert is both the on-site inbox entry and the transactional outbox for optional notifications.
type Alert struct {
	ID                               int64  `xorm:"pk autoincr"`
	OwnerID                          int64  `xorm:"UNIQUE(crossing) NOT NULL"`
	EnterpriseID                     int64  `xorm:"UNIQUE(crossing) NOT NULL"`
	Resource                         string `xorm:"VARCHAR(48) UNIQUE(crossing) NOT NULL"`
	Month                            string `xorm:"'cycle_month' VARCHAR(7) UNIQUE(crossing) NOT NULL"`
	Threshold                        int64  `xorm:"UNIQUE(crossing) NOT NULL"`
	Limit                            int64  `xorm:"'cap_value'"`
	LimitExact                       string `xorm:"VARCHAR(64)"`
	UsedExact                        string `xorm:"VARCHAR(64)"`
	Used, CreatedUnix                int64
	WebhookID                        int64
	SentUnix                         int64 `xorm:"INDEX(queue)"`
	RetryUnix                        int64 `xorm:"INDEX(queue)"`
	AcknowledgedUnix, AcknowledgedBy int64
}

func (Alert) TableName() string { return "quota_alert" }

func init() { db.RegisterModel(new(Alert)) }

func crossedThreshold(rule *policyRule, used *big.Int) int64 {
	if rule == nil || rule.Limit < 0 || used.Sign() <= 0 {
		return 0
	}
	if rule.Limit == 0 {
		return 100
	}
	// Whole percentages rounded down preserve the exact crossing, even for
	// multi-terabyte months where both operands exceed a signed 64-bit integer.
	percent := new(big.Int).Mul(used, big.NewInt(100))
	percent.Quo(percent, exact(rule.LimitExact, rule.Limit))
	var highest int64
	for item := range strings.SplitSeq(rule.Thresholds, ",") {
		threshold, err := strconv.ParseInt(item, 10, 64)
		if err != nil || threshold < 1 || threshold > 100 {
			continue
		}
		if percent.Cmp(big.NewInt(threshold)) >= 0 {
			highest = max(highest, threshold)
		}
	}
	return highest
}

// ObserveUsage emits only the highest newly crossed threshold when a single upload spans several.
func ObserveUsage(ctx context.Context, account Account, usage Usage, at time.Time) error {
	if !account.valid() || !validResource(usage.Resource) {
		return util.ErrInvalidArgument
	}
	used := big.NewInt(usage.Used)
	if usage.Resource == "storage_byte_seconds" || usage.Resource == CNYMicros {
		used = exact(usage.UsedExact, usage.Used)
	}
	if used.Sign() <= 0 {
		return nil
	}
	if _, err := time.Parse(monthFormat, usage.Month); err != nil {
		return util.ErrInvalidArgument
	}
	if !db.InTransaction(ctx) {
		return db.WithTx(ctx, func(ctx context.Context) error {
			if err := LockAccount(ctx, account); err != nil {
				return err
			}
			return ObserveUsage(ctx, account, usage, at)
		})
	}
	rules, err := readRules(ctx, account, usage.Resource, at)
	if err != nil {
		return err
	}
	value, raw := exactPair(used)
	for _, r := range []*policyRule{rules.site, rules.child} {
		threshold := crossedThreshold(r, used)
		if threshold == 0 {
			continue
		}
		scope := account
		if r == rules.child {
			scope.EnterpriseID = r.EnterpriseID
		}
		cond := policyScope(scope).And(builder.Eq{"resource": usage.Resource, "cycle_month": usage.Month}, builder.Gte{"threshold": threshold})
		exists, err := db.Exist[Alert](ctx, cond)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if err = db.Insert(ctx, &Alert{
			OwnerID: scope.OwnerID, EnterpriseID: scope.EnterpriseID, Resource: usage.Resource,
			Month: usage.Month, Threshold: threshold, Limit: r.Limit, LimitExact: r.LimitExact,
			Used: value, UsedExact: raw, CreatedUnix: nowUTC().Unix(), WebhookID: r.WebhookID,
		}); err != nil {
			return err
		}
	}
	return nil
}

func ListAlertsPage(ctx context.Context, account Account, page, pageSize int) ([]*Alert, int64, error) {
	return listPolicyRows[Alert](ctx, scopeOrAll(account), page, pageSize)
}

func ListAlerts(ctx context.Context, account Account, limit int) ([]*Alert, error) {
	rows, _, err := ListAlertsPage(ctx, account, 1, limit)
	return rows, err
}

func GetAlert(ctx context.Context, id int64) (*Alert, error) {
	alert, ok, err := db.GetByID[Alert](ctx, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, util.ErrNotExist
	}
	return alert, nil
}

func AcknowledgeAlert(ctx context.Context, account Account, alertID, actorID int64) error {
	if (!account.valid() && !account.isChild()) || alertID <= 0 || actorID <= 0 {
		return util.ErrInvalidArgument
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		a, ok, err := db.Get[Alert](ctx, policyScope(account).And(builder.Eq{"id": alertID}))
		if err != nil {
			return err
		}
		if !ok {
			return util.ErrNotExist
		}
		if a.AcknowledgedUnix != 0 {
			return nil
		}
		n, err := db.GetEngine(ctx).ID(alertID).Where("acknowledged_unix=0").
			Cols("acknowledged_by", "acknowledged_unix").Update(&Alert{AcknowledgedBy: actorID, AcknowledgedUnix: nowUTC().Unix()})
		if err != nil || n == 0 {
			return err
		}
		return RecordPolicyChange(ctx, PolicyChange{
			OwnerID: account.OwnerID, EnterpriseID: account.EnterpriseID, ActorID: actorID,
			Action: "alert.acknowledge", Resource: a.Resource, After: "alert=" + strconv.FormatInt(alertID, 10), Reason: "Usage alert acknowledged",
		})
	})
}

// UsesCurrentHook prevents delivery to a webhook that was detached while the alert was queued.
func (a *Alert) UsesCurrentHook(ctx context.Context) (bool, error) {
	account := Account{OwnerID: a.OwnerID, EnterpriseID: a.EnterpriseID}
	if a.WebhookID <= 0 || !account.valid() {
		return false, nil
	}
	rules, err := readRules(ctx, account, a.Resource, nowUTC())
	if err != nil {
		return false, err
	}
	return rules.site != nil && rules.site.WebhookID == a.WebhookID, nil
}

func PendingAlerts(ctx context.Context) ([]*Alert, error) {
	var alerts []*Alert
	err := db.GetEngine(ctx).Where("sent_unix = 0 AND retry_unix <= ?", nowUTC().Unix()).Asc("id").Limit(100).Find(&alerts)
	return alerts, err
}

// ClaimAlert leases an outbox row so a worker restart cannot strand it indefinitely.
func ClaimAlert(ctx context.Context, alert *Alert) (bool, error) {
	now := nowUTC()
	lease := now.Add(5 * time.Minute).Unix()
	n, err := db.GetEngine(ctx).ID(alert.ID).Where("sent_unix = 0 AND retry_unix <= ?", now.Unix()).
		Cols("retry_unix").Update(&Alert{RetryUnix: lease})
	if err == nil && n == 1 {
		alert.RetryUnix = lease
		return true, nil
	}
	return false, err
}

func CompleteAlert(ctx context.Context, alert *Alert) error {
	n, err := db.GetEngine(ctx).ID(alert.ID).Where("sent_unix = 0 AND retry_unix = ?", alert.RetryUnix).
		Cols("sent_unix", "retry_unix").Update(&Alert{SentUnix: nowUTC().Unix()})
	if err == nil && n != 1 {
		return util.ErrAlreadyExist
	}
	return err
}
