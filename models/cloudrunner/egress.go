// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/modules/base"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

// EgressReport carries an absolute counter. The host has no control over
// attribution, unit price, effective time or other leases.
type EgressReport struct {
	Bytes          int64
	Final, Limited bool
}

// ReportEgress persists the newly observed bytes and their charge in the
// same transaction. The bool tells the host to stop the job immediately.
func ReportEgress(ctx context.Context, token string, report EgressReport) (bool, error) {
	if len(token) != 64 {
		return false, util.ErrPermissionDenied
	}
	if _, err := hex.DecodeString(token); err != nil {
		return false, util.ErrPermissionDenied
	}
	if report.Bytes < 0 {
		return false, util.ErrInvalidArgument
	}
	hash := base.EncodeSha256(token)
	lease, found, err := db.Get[Lease](ctx, builder.Eq{"egress_token_hash": hash})
	if err != nil {
		return false, err
	}
	if !found || terminal(lease.State) || lease.EgressLimitBytes <= 0 || lease.OwnerID <= 0 {
		return false, util.ErrPermissionDenied
	}

	var stop bool
	err = db.WithTx(ctx, func(ctx context.Context) error {
		// Keep the same account -> lease locking order as admission.
		if err := quota.LockAccount(ctx, quota.Account{OwnerID: lease.OwnerID}); err != nil {
			return err
		}
		current, err := GetLease(ctx, lease.ID)
		if err != nil {
			return err
		}
		if current.EgressTokenHash != hash || current.OwnerID != lease.OwnerID || terminal(current.State) {
			return util.ErrPermissionDenied
		}
		now := unixNow()
		if current.ReservedUntilUnix > 0 && now > current.ReservedUntilUnix+60 {
			return util.ErrPermissionDenied
		}
		stop = current.EgressLimited || current.EgressDenied
		if current.EgressFinalUnix > 0 {
			if report.Bytes > current.EgressBytes {
				return util.ErrPermissionDenied
			}
			return nil
		}
		// A delayed retry cannot roll the high-water mark back or finish
		// a later report. Startup and pre-registration checks carry zero.
		if report.Bytes < current.EgressBytes {
			return nil
		}
		if report.Bytes > 0 && (current.TaskID <= 0 || current.StartedUnix <= 0) {
			return util.ErrInvalidArgument
		}
		observed := min(report.Bytes, current.EgressLimitBytes)
		delta := observed - current.EgressBytes
		if delta > 0 {
			end := now
			if current.StoppedUnix > 0 {
				end = min(end, current.StoppedUnix)
			}
			start := min(end, max(current.StartedUnix, current.EgressReportedUnix))
			if err := quota.Record(ctx, quota.Event{
				Key:     fmt.Sprintf("cloud-egress:%d:%d", current.ID, observed),
				OwnerID: current.OwnerID, RepoID: current.RepoID, TaskID: current.TaskID,
				RunnerID: current.RunnerID, RunnerClass: "site",
				Source: "actions.cloud_egress", Resource: quota.RunnerEgressBytes,
				Amount: delta, RawAmount: delta, UnitPriceMicros: &current.EgressGBMicros,
				Start: time.Unix(start, 0), At: time.Unix(end, 0),
			}); err != nil {
				return err
			}
		}
		current.EgressReportedUnix = max(now, current.EgressReportedUnix)
		current.EgressBytes = observed
		current.EgressLimited = current.EgressLimited || report.Limited || observed >= current.EgressLimitBytes
		if report.Final {
			current.EgressFinalUnix = current.EgressReportedUnix
		} else if !current.EgressLimited && !current.EgressDenied && current.State != StateReleasing {
			// The bytes have already gone out. Always keep their debit, then
			// refuse more traffic when the account or its shared pool is full.
			err := quota.CheckCharge(ctx, current.OwnerID, quota.RunnerEgressBytes, 1, current.EgressGBMicros)
			if errors.Is(err, quota.ErrExceeded) {
				current.EgressDenied = true
			} else if err != nil {
				return err
			}
		}
		stop = current.EgressLimited || current.EgressDenied
		return SaveLease(ctx, current)
	})
	return stop, err
}
