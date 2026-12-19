// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"context"
	"math"
	"strings"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

// Reserve durably admits exactly one launch per job. No provider call should
// occur before this transaction commits. Re-read the policy under the lock:
// another controller or an administrator may have changed it since selection.
func Reserve(ctx context.Context, lease *Lease, poolRevision int64) error {
	if lease == nil || lease.ID != 0 || lease.Revision != 0 || lease.JobID <= 0 || lease.RepoID <= 0 || lease.OwnerID <= 0 || lease.PoolID <= 0 || lease.AccountID <= 0 ||
		lease.State != "" && lease.State != StateCreating || lease.RunnerID != 0 || lease.TaskID != 0 || lease.InstanceID != "" || lease.ReleasedUnix != 0 {
		return util.ErrInvalidArgument
	}
	next := *lease
	if next.CreatedUnix == 0 {
		next.CreatedUnix = unixNow()
	}
	if next.CreatedUnix <= 0 || next.ReservedUntilUnix <= next.CreatedUnix || next.ReservedUntilUnix-next.CreatedUnix > int64(math.MaxInt64/1_000_000_000) {
		return util.NewInvalidArgumentErrorf("invalid cloud runner reservation interval")
	}
	next.UpdatedUnix = next.CreatedUnix
	next.State = StateCreating
	next.Revision = 1
	next.AccruedMicros = 0
	next.LastError = ""
	attempted := false
	err := db.WithTx(ctx, func(ctx context.Context) error {
		members, err := lockReservationGroup(ctx, &next)
		if err != nil {
			return err
		}
		a, err := GetAccount(ctx, next.AccountID)
		if err != nil {
			return err
		}
		p, err := readPool(ctx, next.PoolID, true)
		if err != nil {
			return err
		}
		if p.AccountID != a.ID || p.Revision != poolRevision {
			return ErrConflict
		}
		if !a.Enabled || !p.Enabled || next.Extended && !p.AllowLong {
			return ErrUnavailable
		}
		if err := ValidatePool(p, a.Provider); err != nil {
			return err
		}
		exists, err := db.Exist[Lease](ctx, builder.Eq{"job_id": next.JobID})
		if err != nil {
			return err
		}
		if exists {
			return util.ErrAlreadyExist
		}
		buy, err := ProcurementHourlyMicros(p, next.Extended)
		if err != nil {
			return err
		}
		card, err := quota.PricesAt(ctx, time.Unix(next.CreatedUnix, 0))
		if err != nil {
			return err
		}
		prices, err := groupPricesFor(members, card.RunnerHourlyMicros)
		if err != nil {
			return err
		}
		next.Label = strings.ToLower(next.Label)
		if next.Label == "" {
			next.Label = p.Label
		}
		if next.Label != p.Label && next.Label != GroupName(p) {
			return ErrConflict
		}
		quote, err := priceForLabel(prices, next.Label, next.Extended)
		if err != nil {
			return ErrUnavailable
		}
		if next.BillingGroup != "" && next.BillingGroup != quote.Group ||
			(next.BillingGroup != "" || next.BilledHourlyMicros != 0) && next.BilledHourlyMicros != quote.HourlyMicros {
			return ErrConflict
		}
		if next.Currency != "" && next.Currency != "CNY" || next.EgressCostMicros != p.EgressCostMicros {
			return ErrConflict
		}
		if next.EgressTokenHash != "" || next.EgressLimitBytes != 0 || next.EgressGBMicros != 0 || p.EgressCostMicros > 0 {
			if next.EgressLimitBytes <= 0 || next.EgressLimitBytes != card.EgressLimitBytes || next.EgressGBMicros != card.EgressGBMicros {
				return ErrConflict
			}
		}
		if next.EgressBytes != 0 || next.EgressMonthlyJSON != "" || next.EgressFinalUnix != 0 || next.EgressReportedUnix != 0 ||
			next.EgressLimited || next.EgressDenied || next.ProviderEgressBytes != 0 || next.EgressMonitorUnix != 0 || next.EgressMonitorState != "" {
			return util.ErrInvalidArgument
		}
		next.BillingGroup, next.BilledHourlyMicros = quote.Group, quote.HourlyMicros
		next.EgressCostMicros, next.PublicEgress = p.EgressCostMicros, p.BandwidthMbps > 0
		next.MultiplierMilli = 1000
		next.AccountID, next.Provider, next.Region = a.ID, a.Provider, p.Region
		next.JobImage, next.InstanceType = p.JobImage, p.InstanceType
		next.Currency, next.PriceMode, next.HourlyMicros = "CNY", p.PriceMode, buy
		next.ReservedMicros, err = leaseCost(&next, next.ReservedUntilUnix, next.EgressLimitBytes)
		if err != nil {
			return err
		}
		if err := admitLease(ctx, p, &next); err != nil {
			return err
		}
		attempted = true
		return db.Insert(ctx, &next)
	})
	if err != nil {
		// Different pools can compete for one job. The unique constraint is
		// the final arbiter even when their account/pool locks do not overlap.
		if attempted && !db.InTransaction(ctx) {
			if exists, _ := db.Exist[Lease](ctx, builder.Eq{"job_id": next.JobID}); exists {
				return util.ErrAlreadyExist
			}
		}
		return err
	}
	*lease = next
	return nil
}

func allowedTransition(from, to string) bool {
	if !validState(to) || terminal(from) {
		return false
	}
	if from == to || to == StateReleasing || terminal(to) {
		return true
	}
	switch from {
	case StateCreating:
		return to == StateBooting || to == StateReady
	case StateBooting:
		return to == StateReady
	case StateReady:
		return to == StateRunning
	case StateRunning:
		return to == StateReady // a task returned without being delivered
	}
	return false
}

// SaveLease changes only runtime columns. Preserving the immutable price,
// pool, ownership, provider and idempotency key keeps recovery independent of
// later edits. The revision guard also covers concurrent runner registration.
func SaveLease(ctx context.Context, lease *Lease) error {
	if lease == nil || lease.ID <= 0 || lease.Revision < 0 {
		return util.ErrInvalidArgument
	}
	old, err := GetLease(ctx, lease.ID)
	if err != nil {
		return err
	}
	if old.Revision != lease.Revision || terminal(old.State) {
		return ErrConflict
	}
	if !allowedTransition(old.State, lease.State) || old.InstanceID != "" && old.InstanceID != lease.InstanceID ||
		lease.Attempts < 0 || lease.TaskID < 0 || lease.RunnerID < 0 || len(lease.Outcome) > 48 || len(lease.ReleaseReason) > 48 {
		return util.ErrInvalidArgument
	}
	next := *old
	if err := applyEgress(&next, lease); err != nil {
		return err
	}
	next.Revision++
	next.State, next.InstanceID = lease.State, lease.InstanceID
	next.RunnerID, next.TaskID = lease.RunnerID, lease.TaskID
	next.RegistrationHash, next.RegistrationExpiresUnix = lease.RegistrationHash, lease.RegistrationExpiresUnix
	next.PlatformDeadline = lease.PlatformDeadline
	next.ReadyUnix, next.StartedUnix, next.DeadlineUnix = lease.ReadyUnix, lease.StartedUnix, lease.DeadlineUnix
	next.ReleaseUnix, next.StoppedUnix, next.ReleasedUnix = lease.ReleaseUnix, lease.StoppedUnix, lease.ReleasedUnix
	next.LastSeenUnix, next.MissingSinceUnix = lease.LastSeenUnix, lease.MissingSinceUnix
	next.NextTryUnix, next.Attempts = lease.NextTryUnix, lease.Attempts
	next.Outcome, next.ReleaseReason, next.LastError = lease.Outcome, lease.ReleaseReason, safeLeaseError(lease.LastError)
	next.UpdatedUnix = unixNow()
	end := next.UpdatedUnix
	if terminal(next.State) {
		if next.ReleasedUnix < next.CreatedUnix || next.ReleasedUnix == 0 {
			return util.NewInvalidArgumentErrorf("missing confirmed release time")
		}
		end = next.ReleasedUnix
		next.RegistrationHash, next.RegistrationExpiresUnix = "", 0
		next.EgressTokenHash = ""
	} else if next.ReleasedUnix != 0 {
		return util.ErrInvalidArgument
	}
	next.AccruedMicros, err = leaseCost(&next, end, next.EgressBytes)
	if err != nil {
		return err
	}
	n, err := db.GetEngine(ctx).ID(next.ID).Where("revision = ? AND state = ?", old.Revision, old.State).
		Cols("revision", "state", "instance_id", "runner_id", "task_id", "registration_hash", "registration_expires_unix", "platform_deadline",
			"egress_bytes", "egress_reported_unix", "egress_final_unix", "egress_limited", "egress_denied", "egress_token_hash", "egress_monthly_json",
			"ready_unix", "started_unix", "deadline_unix", "release_unix", "stopped_unix", "released_unix",
			"last_seen_unix", "missing_since_unix", "next_try_unix", "attempts", "outcome", "release_reason", "last_error", "updated_unix", "accrued_micros").Update(&next)
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	*lease = next
	return nil
}
