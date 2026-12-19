// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"
)

type eventSnapshot struct {
	scope EventFilter
	upper int64
	open  []*Entry
}

func eventScope(f EventFilter) EventFilter {
	f.snapshot = nil
	f.Page, f.PageSize, f.MaxID = 0, 0, 0
	return f
}

func hasOpenIntervals(f EventFilter) bool {
	return (f.Resource == "" || f.Resource == "storage_byte_seconds" || f.Resource == CNYMicros) && f.TaskID == 0 && f.RunnerID == 0 && f.ActorID == 0 &&
		f.ObjectKind == "" && f.ObjectID == 0 &&
		(f.Source == "" || isStorage(f.Source) || f.Source == "storage_byte_seconds") &&
		(f.OwnerID == 0 || f.Account.OwnerID == 0 || f.OwnerID == f.Account.OwnerID)
}

func withOpenIntervals(ctx context.Context, f EventFilter) (EventFilter, error) {
	if f.snapshot == nil && f.MaxID == 0 && hasOpenIntervals(f) {
		return FreezeEvents(ctx, f)
	}
	return f, nil
}

// Unsettled intervals have no ledger ID and cannot be reversed. A file retained
// throughout the month needs just one permanent entry at the next boundary.
func openIntervals(ctx context.Context, f EventFilter, at time.Time, visit func(*Entry) error) error {
	if !hasOpenIntervals(f) {
		return nil
	}
	parent, cycle, err := billingPeriod(ctx, f.Account, f.Month, at)
	if err != nil {
		return err
	}
	group := clockGroup(f.Account, parent)
	end := min(at.Unix(), cycle.EndUnix)
	wantCharges := f.Resource != "storage_byte_seconds" && (f.Source == "" || f.Source == "storage_byte_seconds")
	wantStorage := f.Resource != CNYMicros && (f.Source == "" || isStorage(f.Source))
	if !wantCharges && !wantStorage {
		return nil
	}
	q := db.GetEngine(ctx).Where(pendingCondition(f.Account, end))
	// Monetary fractions from other repositories affect the integer part.
	// Filter the resulting charges only after calculating their running carry.
	if !wantCharges && f.OwnerID > 0 {
		q = q.And("group_id = ?", f.OwnerID)
	}
	if !wantCharges && f.RepoID > 0 {
		q = q.And("repo_id = ?", f.RepoID)
	}
	if !wantCharges && f.Source != "" {
		q = q.And("resource = ?", f.Source)
	}
	var items []Gauge
	if err := q.Desc("id").Find(&items); err != nil {
		return err
	}
	pricing := make(map[string]*openChargeMonth)
	for _, g := range items {
		owner := groupAccount(g.GroupID).OwnerID
		include := (f.OwnerID == 0 || owner == f.OwnerID) && (f.RepoID == 0 || f.RepoID == g.RepoID)
		start := g.AsOf
		if f.Month != "" {
			start = max(start, cycle.BeginUnix)
		}
		for start < end {
			part := cycle
			if start < part.BeginUnix {
				part, err = periodAt(ctx, group, time.Unix(start, 0), false)
				if err != nil {
					return err
				}
			}
			until := min(end, part.EndUnix)
			if until <= start {
				return util.ErrInvalidArgument
			}
			amount := product(g.Amount, until-start)
			origin := &Entry{
				Key:     fmt.Sprintf("open:%d:%d:%d", g.ID, start, until),
				OwnerID: owner, EnterpriseID: g.EnterpriseID, RepoID: g.RepoID,
				Resource: "storage_byte_seconds", Source: g.Resource, Month: part.Month,
				Amount: saturated(amount), RawAmount: saturated(amount), AmountExact: amount.String(), MultiplierMilli: 1000,
				Start: start, At: until,
			}
			if wantStorage && include {
				if err := visit(origin); err != nil {
					return err
				}
			}
			if wantCharges {
				prices := pricing[part.Month]
				if prices == nil {
					prices, err = openChargePrices(ctx, f.Account, part, end)
					if err != nil {
						return err
					}
					pricing[part.Month] = prices
				}
				if err := prices.visit(origin, g.Amount, include, visit); err != nil {
					return err
				}
			}
			start = until
		}
	}
	return nil
}

func captureEvents(ctx context.Context, f EventFilter) (EventFilter, error) {
	cond, err := eventCond(f)
	if err != nil {
		return f, err
	}
	snap := &eventSnapshot{scope: eventScope(f)}
	var last Entry
	if _, err := db.GetEngine(ctx).Where(cond).Desc("id").Cols("id").Get(&last); err != nil {
		return f, err
	}
	snap.upper = last.ID
	if f.MaxID == 0 {
		err = openIntervals(ctx, f, nowUTC(), func(entry *Entry) error {
			snap.open = append(snap.open, entry)
			return nil
		})
		if err != nil {
			return f, err
		}
	}
	f.snapshot = snap
	return f, nil
}

func accountRevision(ctx context.Context, a Account) (int64, error) {
	var rev int64
	_, err := db.GetEngine(ctx).Table(new(AccountLock)).Select("max_index").Where("group_id = ?", a.group()).Get(&rev)
	return rev, err
}

// FreezeEvents binds paginated exports to both an append-only high-water mark
// and the current open intervals. Retry under lock only after a concurrent write.
func FreezeEvents(ctx context.Context, f EventFilter) (EventFilter, error) {
	if !f.Account.valid() {
		return f, util.ErrInvalidArgument
	}
	if !hasOpenIntervals(f) || f.MaxID > 0 {
		return captureEvents(ctx, f)
	}
	before, err := accountRevision(ctx, f.Account)
	if err != nil {
		return f, err
	}
	saved, err := captureEvents(ctx, f)
	if err != nil {
		return f, err
	}
	after, err := accountRevision(ctx, f.Account)
	if err != nil {
		return f, err
	}
	if before == after {
		return saved, nil
	}
	return db.WithTx2(ctx, func(tx context.Context) (EventFilter, error) {
		if err := LockAccount(tx, f.Account); err != nil {
			return f, err
		}
		return captureEvents(tx, f)
	})
}
