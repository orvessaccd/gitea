// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	quota_model "gitea.dev/models/quota"
	user_model "gitea.dev/models/user"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
)

// Admin is a validated site administrator and a specific quota management scope.
type Admin struct {
	adminID int64
	account quota_model.Account
	isOrg   bool
}

func isQuotaAdmin(actor *user_model.User) bool {
	return actor != nil && actor.ID > 0 && actor.IsAdmin && actor.IsActive && !actor.ProhibitLogin
}

// NewAdmin requires an explicit site scope so an omitted ID can never modify the site defaults.
func NewAdmin(ctx context.Context, actor *user_model.User, account quota_model.Account, site bool) (*Admin, error) {
	if !isQuotaAdmin(actor) {
		return nil, util.ErrPermissionDenied
	}
	if account.OwnerID < 0 || account.EnterpriseID < 0 || site != (account == (quota_model.Account{})) {
		return nil, util.NewInvalidArgumentErrorf("select an owner, an enterprise or the site explicitly")
	}
	admin := &Admin{adminID: actor.ID, account: account}
	if account.OwnerID != 0 {
		user, err := user_model.GetUserByID(ctx, account.OwnerID)
		if err != nil {
			return nil, err
		}
		admin.isOrg = user.IsOrganization()
		if account.EnterpriseID != 0 {
			if !admin.isOrg {
				return nil, util.NewInvalidArgumentErrorf("only an organization can have an enterprise sublimit")
			}
			parent, err := enterprise_model.GetByOrgID(ctx, account.OwnerID)
			if err != nil {
				return nil, err
			}
			if parent.ID != account.EnterpriseID {
				return nil, util.ErrNotExist
			}
		}
	} else if account.EnterpriseID != 0 {
		if _, err := enterprise_model.GetByID(ctx, account.EnterpriseID); err != nil {
			return nil, err
		}
	}
	return admin, nil
}

func (a *Admin) requireLedger() error {
	if (a.account.OwnerID == 0) == (a.account.EnterpriseID == 0) {
		return util.NewInvalidArgumentErrorf("select exactly one owner or enterprise for a ledger operation")
	}
	return nil
}

func (a *Admin) recordChange(ctx context.Context, change quota_model.PolicyChange) error {
	change.ActorID, change.OwnerID, change.EnterpriseID = a.adminID, a.account.OwnerID, a.account.EnterpriseID
	return quota_model.RecordPolicyChange(ctx, change)
}

// The caller holds the account lock. Compare persisted balances in the same
// transaction so outstanding reservations and open storage intervals cannot
// appear as changes made by the administrator.
func (a *Admin) changeUsage(ctx context.Context, month, key string, change quota_model.PolicyChange, apply func() error) error {
	before, err := quota_model.AuditBalances(ctx, a.account, month)
	if err != nil {
		return err
	}
	if err := apply(); err != nil {
		return err
	}
	after, err := quota_model.AuditBalances(ctx, a.account, month)
	if err != nil {
		return err
	}
	oldValues, newValues := []string{"month=" + month}, []string{"month=" + month}
	for _, resource := range quota_model.Resources {
		// Rebuilds include all nonzero balances, even when no correction was needed.
		if resource != change.Resource && before[resource] == after[resource] && (change.Resource != "" || before[resource] == "0") {
			continue
		}
		oldValues = append(oldValues, resource+"="+before[resource])
		newValues = append(newValues, resource+"="+after[resource])
	}
	if len(oldValues) == 1 {
		oldValues = append(oldValues, "all=0")
		newValues = append(newValues, "all=0")
	}
	change.Before, change.After = strings.Join(oldValues, " "), strings.Join(newValues, " ")
	if key != "" {
		event, found, err := quota_model.FindEventByKey(ctx, key)
		if err != nil {
			return err
		}
		if !found {
			return util.ErrNotExist
		}
		if event.Month != month {
			return util.NewAlreadyExistErrorf("billing month changed during the adjustment, please retry")
		}
		change.EffectiveUnix = event.At
		change.After += fmt.Sprintf(" event=%d key=%s consumer=%d amount=%s", event.ID, key, event.ActorID, exactAmount(event.Amount, event.AmountExact))
	}
	return a.recordChange(ctx, change)
}

func validateReason(reason string) error {
	if strings.TrimSpace(reason) == "" || utf8.RuneCountInString(reason) > 255 {
		return util.NewInvalidArgumentErrorf("provide a reason of 1 to 255 characters")
	}
	return nil
}

// AdminRecalculate runs a site administrator's requested balance rebuild.
func AdminRecalculate(ctx context.Context, actor *user_model.User, account quota_model.Account, month, reason string) error {
	a, err := NewAdmin(ctx, actor, account, false)
	if err != nil {
		return err
	}
	return a.Recalculate(ctx, month, reason)
}

func (a *Admin) Recalculate(ctx context.Context, month, reason string) error {
	if err := a.requireLedger(); err != nil {
		return err
	}
	if err := validateReason(reason); err != nil {
		return err
	}
	if _, err := time.Parse("2006-01", month); err != nil {
		return util.NewInvalidArgumentErrorf("provide a billing month in YYYY-MM format")
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := quota_model.LockAccount(ctx, a.account); err != nil {
			return err
		}
		change := quota_model.PolicyChange{Action: "usage.recalculate", Reason: reason}
		return a.changeUsage(ctx, month, "", change, func() error {
			return quota_model.Recalculate(ctx, a.account, month)
		})
	})
}

var manualUsageKey = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,128}$`)

// AdminAddUsage backfills missing consumption. The optional consumer ID is independent of the administrator.
func AdminAddUsage(ctx context.Context, actor *user_model.User, account quota_model.Account, key, resource string, amount int64, at time.Time, reason string, consumerID ...int64) error {
	return AdminAddUsageExact(ctx, actor, account, key, resource, amount, "", at, reason, util.OptionalArg(consumerID))
}

// AdminAddUsageExact also accepts storage byte-seconds that exceed a signed 64-bit value.
func AdminAddUsageExact(ctx context.Context, actor *user_model.User, account quota_model.Account, key, resource string, amount int64, exact string, at time.Time, reason string, consumerID int64) error {
	a, err := NewAdmin(ctx, actor, account, false)
	if err != nil {
		return err
	}
	return a.AddUsage(ctx, api.AddQuotaEventOption{
		Key: key, Resource: resource, Amount: amount, AmountExact: exact, At: at, Reason: reason, ActorID: consumerID,
	})
}

func (a *Admin) validateConsumer(ctx context.Context, id int64) error {
	if id == 0 {
		return nil
	}
	if id < 0 {
		return util.ErrInvalidArgument
	}
	if _, err := user_model.GetValidDoerUserByID(ctx, id); err != nil {
		return err
	}
	var err error
	belongs := a.account.OwnerID == id
	if a.isOrg {
		belongs, err = organization.IsOrganizationMember(ctx, a.account.OwnerID, id)
	} else if a.account.EnterpriseID != 0 {
		belongs, err = enterprise_model.IsMember(ctx, a.account.EnterpriseID, id)
	}
	if err != nil {
		return err
	}
	if !belongs {
		return util.NewInvalidArgumentErrorf("the consumer must belong to the selected account")
	}
	return nil
}

func (a *Admin) AddUsage(ctx context.Context, opt api.AddQuotaEventOption) error {
	if err := a.requireLedger(); err != nil {
		return err
	}
	if err := validateReason(opt.Reason); err != nil {
		return err
	}
	amount, normalized, err := quota_model.ParseExact(opt.Resource, opt.Amount, opt.AmountExact)
	if err != nil {
		return err
	}
	if !manualUsageKey.MatchString(opt.Key) || !quota_model.IsMonthly(opt.Resource) || amount <= 0 || opt.At.Unix() <= 0 || opt.At.After(time.Now()) {
		return util.NewInvalidArgumentErrorf("usage requires a stable key, monthly resource, positive amount and past timestamp")
	}
	event := quota_model.Event{
		Key:     fmt.Sprintf("manual:%d:%d:%s", a.account.OwnerID, a.account.EnterpriseID, opt.Key),
		OwnerID: a.account.OwnerID, EnterpriseID: a.account.EnterpriseID, ActorID: opt.ActorID,
		Resource: opt.Resource, Amount: amount, AmountExact: normalized, At: opt.At, Source: "manual",
	}
	total := exactAmount(amount, normalized)
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := quota_model.LockAccount(ctx, a.account); err != nil {
			return err
		}
		prev, ok, err := quota_model.FindEventByKey(ctx, event.Key)
		if err != nil {
			return err
		}
		if ok {
			if exactAmount(prev.Amount, prev.AmountExact) != total || prev.At != opt.At.Unix() || prev.Resource != opt.Resource || prev.ActorID != opt.ActorID {
				return util.NewAlreadyExistErrorf("this usage key was already used with different data")
			}
			return nil
		}
		if err := a.validateConsumer(ctx, event.ActorID); err != nil {
			return err
		}
		month, err := quota_model.BillingMonthAt(ctx, a.account, event.At)
		if err != nil {
			return err
		}
		change := quota_model.PolicyChange{Action: "usage.add", Resource: event.Resource, Reason: opt.Reason}
		return a.changeUsage(ctx, month, event.Key, change, func() error {
			return quota_model.Record(ctx, event)
		})
	})
}

// AdminReverseUsage records a compensating event and retains the original.
func AdminReverseUsage(ctx context.Context, actor *user_model.User, account quota_model.Account, eventID int64, reason string) error {
	a, err := NewAdmin(ctx, actor, account, false)
	if err != nil {
		return err
	}
	return a.ReverseUsage(ctx, eventID, reason)
}

func (a *Admin) ReverseUsage(ctx context.Context, eventID int64, reason string) error {
	if err := a.requireLedger(); err != nil {
		return err
	}
	if err := validateReason(reason); err != nil {
		return err
	}
	if eventID <= 0 {
		return util.ErrInvalidArgument
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		event, err := quota_model.GetEvent(ctx, a.account, eventID)
		if err != nil {
			return err
		}
		target := a.account
		if event.OwnerID != 0 {
			target = quota_model.Account{OwnerID: event.OwnerID}
		}
		if err := quota_model.LockAccount(ctx, target); err != nil {
			return err
		}
		key := fmt.Sprintf("reverse:%d", eventID)
		if _, ok, err := quota_model.FindEventByKey(ctx, key); err != nil || ok {
			return err
		}
		if target != a.account {
			if err := quota_model.LockAccount(ctx, a.account); err != nil {
				return err
			}
		}
		month := event.Month
		if !quota_model.IsMonthly(event.Resource) {
			// A gauge reversal changes today's balance, so an old pool must
			// never adjust an organization that has since been transferred.
			if target != a.account {
				parent, err := enterprise_model.GetByOrgID(ctx, event.OwnerID)
				if err != nil {
					return err
				}
				if parent.ID != a.account.EnterpriseID {
					return util.ErrNotExist
				}
			}
			month, err = quota_model.BillingMonthAt(ctx, target, time.Now())
			if err != nil {
				return err
			}
		}
		change := quota_model.PolicyChange{Action: "usage.reverse", Resource: event.Resource, Reason: reason}
		return a.changeUsage(ctx, month, key, change, func() error {
			return quota_model.Reverse(ctx, a.adminID, a.account, eventID, reason)
		})
	})
}

// AdminHealth reports real ledger and metering state. Zero timestamps indicate no observations.
func AdminHealth(ctx context.Context, actor *user_model.User) (*api.QuotaHealth, error) {
	if !isQuotaAdmin(actor) {
		return nil, util.ErrPermissionDenied
	}
	var latest quota_model.Entry
	if _, err := db.GetEngine(ctx).Cols("at_unix").Desc("at_unix").Get(&latest); err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	active, err := db.GetEngine(ctx).Where("expires_unix > ?", now).Count(new(quota_model.Reservation))
	if err != nil {
		return nil, err
	}
	expired, err := db.GetEngine(ctx).Where("expires_unix <= ?", now).Count(new(quota_model.Reservation))
	if err != nil {
		return nil, err
	}
	pending, err := db.GetEngine(ctx).Where("sent_unix = 0").Count(new(quota_model.Alert))
	if err != nil {
		return nil, err
	}
	traffic := TrafficHealth()
	return &api.QuotaHealth{
		LastEventUnix: latest.At, ActiveReservations: active, ExpiredReservations: expired, PendingAlerts: pending,
		ExternalTraffic: traffic.External, TrafficFailures: traffic.Failures,
		LastTrafficImportUnix: traffic.LastImport, LastTrafficRecordUnix: traffic.LastRecorded,
	}, nil
}
