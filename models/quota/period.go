// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"errors"
	"math"
	"math/big"
	"time"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
)

const monthFormat = "2006-01"

func nowUTC() time.Time { return time.Unix(int64(timeutil.TimeStampNow()), 0).UTC() }

func currentParent(ctx context.Context, a Account) (int64, error) {
	if a.OwnerID == 0 {
		return 0, nil
	}
	org, ok, err := db.GetByID[enterprise_model.Org](ctx, a.OwnerID)
	if err != nil || !ok {
		return 0, err
	}
	return org.EnterpriseID, nil
}

func parentAt(ctx context.Context, a Account, at time.Time) (int64, error) {
	if a.OwnerID == 0 {
		return 0, nil
	}
	var transfer Transfer
	found, err := db.GetEngine(ctx).Where("owner_id = ? AND at_unix > ?", a.OwnerID, at.Unix()).Asc("at_unix", "id").Get(&transfer)
	if err != nil {
		return 0, err
	}
	if found {
		return transfer.FromID, nil
	}
	return currentParent(ctx, a)
}

// BillingMonthAt resolves the historical pool and its billing clock at the
// instant of a backfilled event, without opening a period on a read.
func BillingMonthAt(ctx context.Context, a Account, at time.Time) (string, error) {
	if !a.valid() || at.Unix() <= 0 {
		return "", util.ErrInvalidArgument
	}
	parent, err := parentAt(ctx, a, at)
	if err != nil {
		return "", err
	}
	p, err := periodAt(ctx, clockGroup(a, parent), at, false)
	if err != nil {
		return "", err
	}
	return p.Month, nil
}

func billingPeriod(ctx context.Context, a Account, month string, at time.Time) (int64, *Period, error) {
	parent, err := currentParent(ctx, a)
	if err != nil {
		return 0, nil, err
	}
	p, err := periodByMonth(ctx, clockGroup(a, parent), month, at)
	if err != nil {
		return 0, nil, err
	}
	if a.OwnerID > 0 && month != "" && p.EndUnix <= at.Unix() {
		last, err := parentAt(ctx, a, time.Unix(p.EndUnix-1, 0))
		if err != nil {
			return 0, nil, err
		}
		if last != parent {
			p, err = periodByMonth(ctx, clockGroup(a, last), month, at)
			if err != nil {
				return 0, nil, err
			}
			parent = last
		}
	}
	return parent, p, nil
}

func clockGroup(a Account, parent int64) int64 {
	if parent > 0 {
		return -parent
	}
	return a.group()
}

func groupZone(ctx context.Context, group int64) (*time.Location, error) {
	if group >= 0 {
		return time.UTC, nil
	}
	ent, err := enterprise_model.GetByID(ctx, -group)
	if errors.Is(err, util.ErrNotExist) {
		return time.UTC, nil
	}
	if err != nil {
		return nil, err
	}
	if ent.TimeZone == "" {
		return time.UTC, nil
	}
	return time.LoadLocation(ent.TimeZone)
}

func newPeriod(group int64, t time.Time) *Period {
	start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
	return &Period{GroupID: group, Month: t.Format(monthFormat), Zone: t.Location().String(), BeginUnix: start.Unix(), EndUnix: start.AddDate(0, 1, 0).Unix()}
}

// FreezeEnterprisePeriod runs before the enterprise changes its time zone.
// Quiet months can still have storage usage and late runner reports.
func FreezeEnterprisePeriod(ctx context.Context, enterpriseID int64) error {
	if err := LockAccount(ctx, Account{EnterpriseID: enterpriseID}); err != nil {
		return err
	}
	now := nowUTC()
	var previous Period
	found, err := db.GetEngine(ctx).Where("group_id = ? AND end_unix <= ?", -enterpriseID, now.Unix()).Desc("end_unix").Get(&previous)
	if err != nil {
		return err
	}
	cursor := now
	if found {
		cursor = time.Unix(previous.EndUnix, 0)
	}
	for cursor.Unix() <= now.Unix() {
		p, err := periodAt(ctx, -enterpriseID, cursor, true)
		if err != nil {
			return err
		}
		if p.EndUnix <= cursor.Unix() {
			return util.NewInvalidArgumentErrorf("invalid quota period boundary")
		}
		cursor = time.Unix(p.EndUnix, 0)
	}
	return nil
}

// Persist a cycle's boundaries only while holding its account lock. A change of
// billing time zone takes effect at the previously established reset instant.
func periodAt(ctx context.Context, group int64, at time.Time, persist bool) (*Period, error) {
	var p Period
	ok, err := db.GetEngine(ctx).Where("group_id = ? AND begin_unix <= ? AND end_unix > ?", group, at.Unix(), at.Unix()).Get(&p)
	if err != nil || ok {
		return &p, err
	}
	zone, err := groupZone(ctx, group)
	if err != nil {
		return nil, err
	}
	next := newPeriod(group, at.In(zone))
	var before, after Period
	found, err := db.GetEngine(ctx).Where("group_id = ? AND end_unix <= ?", group, at.Unix()).Desc("end_unix").Get(&before)
	if err != nil {
		return nil, err
	}
	if found {
		if before.Month == next.Month {
			next = newPeriod(group, time.Unix(next.EndUnix, 0).In(zone))
		}
		if d := before.EndUnix - next.BeginUnix; d >= -48*3600 && d <= 48*3600 {
			next.BeginUnix = before.EndUnix
		}
	}
	found, err = db.GetEngine(ctx).Where("group_id = ? AND begin_unix > ?", group, at.Unix()).Asc("begin_unix").Get(&after)
	if err != nil {
		return nil, err
	}
	if found {
		if after.Month == next.Month {
			next = newPeriod(group, time.Unix(next.BeginUnix-1, 0).In(zone))
		}
		if d := after.BeginUnix - next.EndUnix; d >= -48*3600 && d <= 48*3600 {
			next.EndUnix = after.BeginUnix
		}
	}
	if persist {
		err = db.Insert(ctx, next)
	}
	return next, err
}

func periodByMonth(ctx context.Context, group int64, month string, now time.Time) (*Period, error) {
	if month == "" {
		return periodAt(ctx, group, now, false)
	}
	t, err := time.Parse(monthFormat, month)
	if err != nil {
		return nil, util.ErrInvalidArgument
	}
	return periodAt(ctx, group, t.AddDate(0, 0, 14), false)
}

// byte-seconds exceed int64 for a few terabytes over a month. Keep the exact
// decimal alongside a saturating column for clients that only handle int64.
func saturated(n *big.Int) int64 {
	if n.IsInt64() {
		return n.Int64()
	}
	if n.Sign() < 0 {
		return math.MinInt64
	}
	return math.MaxInt64
}

func exact(s string, fallback int64) *big.Int {
	if s != "" {
		if n, ok := new(big.Int).SetString(s, 10); ok {
			return n
		}
	}
	return big.NewInt(fallback)
}

func product(a, b int64) *big.Int { return new(big.Int).Mul(big.NewInt(a), big.NewInt(b)) }

// Use cumulative fractions so that rounding never creates or loses a unit.
func portion(n *big.Int, from, to, total int64) *big.Int {
	if total <= 0 || (from == 0 && to == total) {
		return new(big.Int).Set(n)
	}
	fraction := func(x int64) *big.Int {
		v := new(big.Int).Mul(n, big.NewInt(x))
		return v.Quo(v, big.NewInt(total))
	}
	return new(big.Int).Sub(fraction(to), fraction(from))
}

// Charge late task and transfer reports to the owner of each half-open slice.
func splitEvent(ctx context.Context, a Account, parent, start, end int64, visit func(int64, *Period, int64, int64) error) error {
	var transfers []*Transfer
	if a.OwnerID > 0 {
		if err := db.GetEngine(ctx).Where("owner_id = ? AND at_unix > ?", a.OwnerID, start).Asc("at_unix", "id").Find(&transfers); err != nil {
			return err
		}
		if len(transfers) > 0 {
			parent = transfers[0].FromID
		}
	}
	for {
		if parent > 0 && a.OwnerID > 0 && len(transfers) > 0 {
			if err := lockGroup(ctx, -parent); err != nil {
				return err
			}
		}
		p, err := periodAt(ctx, clockGroup(a, parent), time.Unix(start, 0), true)
		if err != nil {
			return err
		}
		until := min(end, p.EndUnix)
		if len(transfers) > 0 {
			until = min(until, transfers[0].At)
		}
		if err := visit(parent, p, start, until); err != nil {
			return err
		}
		if until >= end {
			return nil
		}
		if until <= start {
			return util.NewInvalidArgumentErrorf("invalid quota period boundary")
		}
		start = until
		for len(transfers) > 0 && transfers[0].At <= start {
			parent = transfers[0].ToID
			transfers = transfers[1:]
		}
	}
}
