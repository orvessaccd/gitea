// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

func balance(ctx context.Context, group int64, resource, month string) (*Balance, error) {
	if snap, ok := ctx.Value(summaryKey{group}).(*summarySnapshot); ok {
		if b, has := snap.balances[resource]; has {
			return &b, nil
		}
		return &Balance{GroupID: group, Resource: resource, Month: month, UsedExact: "0"}, nil
	}
	var b Balance
	cond := db.GetEngine(ctx).Where("group_id = ? AND resource = ?", group, resource)
	if IsMonthly(resource) {
		cond = cond.And("cycle_month = ?", month)
	} else {
		cond = cond.And("cycle_month <= ?", month).Desc("cycle_month")
	}
	ok, err := cond.Get(&b)
	if err != nil {
		return nil, err
	}
	if !ok {
		return &Balance{GroupID: group, Resource: resource, Month: month, UsedExact: "0"}, nil
	}
	if b.Month != month {
		b.ID, b.Month = 0, month
		b.Opening, b.Peak = b.Used, b.Used
	}
	return &b, nil
}

func applyDelta(b *Balance, e *Entry) {
	n := exact(b.UsedExact, b.Used)
	n.Add(n, exact(e.AmountExact, e.Amount))
	b.Used, b.UsedExact = saturated(n), n.String()
	b.RawUsed = saturated(new(big.Int).Add(big.NewInt(b.RawUsed), big.NewInt(e.RawAmount)))
	if b.Resource == "storage_byte_seconds" || b.Resource == CNYMicros {
		b.RawUsed = b.Used
	}
	b.ChargeRemainder += e.ChargeRemainder
	b.Peak = max(b.Peak, b.Used)
	t := e.Start
	if t == 0 {
		t = e.At
	}
	if b.FirstUnix == 0 || b.FirstUnix > t {
		b.FirstUnix = t
	}
}

func saveBalance(ctx context.Context, b *Balance) error {
	if b.ID == 0 {
		return db.Insert(ctx, b)
	}
	_, err := db.GetEngine(ctx).ID(b.ID).Cols("used", "used_exact", "peak", "raw_used", "first_unix", "opening", "charge_remainder").Update(b)
	return err
}

func (a Account) filter() builder.Cond {
	if a.OwnerID > 0 {
		return builder.Eq{"owner_id": a.OwnerID}
	}
	return builder.Eq{"enterprise_id": a.EnterpriseID}
}

var storageResources = func() []string {
	var keys []string
	for _, resource := range Resources {
		if isStorage(resource) {
			keys = append(keys, resource)
		}
	}
	return keys
}()

func reserved(ctx context.Context, a Account, resource string, at time.Time, omit string) (*big.Int, error) {
	if snap, ok := ctx.Value(summaryKey{a.group()}).(*summarySnapshot); ok && omit == "" {
		if n := snap.reservations[resource]; n != nil {
			return n, nil
		}
		return new(big.Int), nil
	}
	cond := a.filter().And(builder.Gt{"expires_unix": at.Unix()})
	if omit != "" {
		cond = cond.And(builder.Neq{"digest": digest(omit, 0)})
	}
	if resource == CNYMicros {
		total := new(big.Int)
		err := db.GetEngine(ctx).Where(cond).And("(resource = ? OR charge_micros > 0)", CNYMicros).
			Cols("resource", "amount", "charge_micros").Iterate(new(Reservation), func(_ int, bean any) error {
			r, ok := bean.(*Reservation)
			if !ok {
				return fmt.Errorf("unexpected quota reservation row %T", bean)
			}
			if r.Resource == CNYMicros {
				total.Add(total, big.NewInt(r.Amount))
			} else {
				total.Add(total, big.NewInt(r.ChargeMicros))
			}
			return nil
		})
		return total, err
	}
	if resource == "storage_bytes" {
		cond = cond.And(builder.In("resource", storageResources).Or(builder.Eq{"resource": "storage_bytes"}))
	} else {
		cond = cond.And(builder.Eq{"resource": resource})
	}
	if resource != "storage_byte_seconds" {
		n, err := db.GetEngine(ctx).Where(cond).SumInt(new(Reservation), "amount")
		return big.NewInt(n), err
	}
	total := new(big.Int)
	err := db.GetEngine(ctx).Where(cond).Cols("amount", "amount_exact").Iterate(new(Reservation), func(_ int, bean any) error {
		r, ok := bean.(*Reservation)
		if !ok {
			return fmt.Errorf("unexpected quota reservation row %T", bean)
		}
		total.Add(total, exact(r.AmountExact, r.Amount))
		return nil
	})
	return total, err
}

// Include open storage intervals without writing to the ledger on every page view.
func pendingCondition(a Account, end int64) builder.Cond {
	cond := builder.Eq{"group_id": a.group()}
	if a.EnterpriseID > 0 {
		cond = builder.Eq{"enterprise_id": a.EnterpriseID}
	}
	return cond.And(builder.Gt{"amount": 0}, builder.Lt{"as_of": end}, builder.In("resource", storageResources))
}

func pendingStorage(ctx context.Context, a Account, p *Period, at time.Time, resource string) (*openStorage, error) {
	if snap, ok := ctx.Value(summaryKey{a.group()}).(*summarySnapshot); ok {
		return snap.storage, nil
	}
	end := min(at.Unix(), p.EndUnix)
	total := new(openStorage)
	if end <= p.BeginUnix {
		return total, nil
	}
	var cards []*RateCard
	if resource != "storage_byte_seconds" {
		var err error
		cards, err = storageRates(ctx, p.BeginUnix, end)
		if err != nil || resource == CNYMicros && len(cards) == 0 {
			return total, err
		}
	}
	// Admission can cover every repository in an enterprise. Stream just the
	// two required columns and keep the product exact outside the SQL engine.
	err := db.GetEngine(ctx).Where(pendingCondition(a, end)).Cols("amount", "as_of").Iterate(new(Gauge), func(_ int, bean any) error {
		g, ok := bean.(*Gauge)
		if !ok {
			return fmt.Errorf("unexpected quota gauge row %T", bean)
		}
		total.add(g, p.BeginUnix, end, cards)
		return nil
	})
	return total, err
}

func observedUsage(ctx context.Context, a Account, b *Balance, p *Period, at time.Time) (Usage, error) {
	limit, limitExact, hard, version, mode, err := EffectiveLimitExact(ctx, a, b.Resource, time.Unix(min(at.Unix(), p.EndUnix-1), 0))
	if err != nil {
		return Usage{}, err
	}
	u := Usage{
		Resource: b.Resource, Month: p.Month, Zone: p.Zone, Used: b.Used, UsedExact: b.UsedExact, RawUsed: b.RawUsed, Peak: b.Peak,
		Limit: limit, LimitExact: limitExact, Mode: mode, Hard: hard, PolicyVersion: version,
		ResetAt: time.Unix(p.EndUnix, 0).UTC(), PeriodStart: time.Unix(p.BeginUnix, 0).UTC(),
		Remaining: limit, RemainingExact: limitExact, SharedRemaining: -1,
	}
	if b.FirstUnix != 0 {
		u.MeteredSince = time.Unix(b.FirstUnix, 0).UTC()
	}
	u.deduct(exact(b.UsedExact, b.Used))
	return u, nil
}

func accountUsage(ctx context.Context, a Account, resource string, p *Period, at time.Time, omit string) (Usage, error) {
	b, err := balance(ctx, a.group(), resource, p.Month)
	if err != nil {
		return Usage{}, err
	}
	if resource == "storage_byte_seconds" || resource == CNYMicros {
		pending, err := pendingStorage(ctx, a, p, at, resource)
		if err != nil {
			return Usage{}, err
		}
		b.addOpen(pending)
	}
	u, err := observedUsage(ctx, a, b, p, at)
	if err != nil {
		return Usage{}, err
	}
	if at.Unix() >= p.BeginUnix && at.Unix() < p.EndUnix {
		held, err := reserved(ctx, a, resource, at, omit)
		if err != nil {
			return Usage{}, err
		}
		u.Reserved, u.ReservedExact = exactPair(held)
		u.deduct(held)
	}
	return u, nil
}

func poolAvailable(ctx context.Context, pool, except int64, resource string, p *Period, at time.Time, omit string) (Usage, error) {
	u, err := accountUsage(ctx, Account{EnterpriseID: pool}, resource, p, at, omit)
	if err != nil || u.Limit < 0 {
		return u, err
	}
	shares, err := ProtectedSharesExact(ctx, pool, except, resource, time.Unix(min(at.Unix(), p.EndUnix-1), 0))
	if err != nil {
		return Usage{}, err
	}
	for id, share := range shares {
		child, err := accountUsage(ctx, Account{OwnerID: id}, resource, p, at, omit)
		if err != nil {
			return Usage{}, err
		}
		hold := new(big.Int).Set(share)
		if child.Hard && child.Limit >= 0 {
			if ceiling := exact(child.LimitExact, child.Limit); ceiling.Cmp(hold) < 0 {
				hold = ceiling
			}
		}
		hold.Sub(hold, exact(child.UsedExact, child.Used))
		hold.Sub(hold, exact(child.ReservedExact, child.Reserved))
		u.deduct(hold)
	}
	return u, nil
}

// The mean occupied bytes include time spent empty after the first inventory.
// Enterprise metering starts at creation, even before its first organization.
func inventoryStart(ctx context.Context, a Account) (int64, error) {
	if a.OwnerID != 0 {
		status, err := InventoryStatus(ctx, a.OwnerID)
		if err != nil {
			return 0, err
		}
		return status.StartedUnix, nil
	}
	var since int64
	_, err := db.GetEngine(ctx).Table(new(enterprise_model.Enterprise)).Select("created_unix").Where("id = ?", a.EnterpriseID).Get(&since)
	return since, err
}

func (u *Usage) setCoverage(since int64, at time.Time) {
	if !u.MeteredSince.IsZero() && (since == 0 || u.MeteredSince.Unix() < since) {
		since = u.MeteredSince.Unix()
	}
	u.MeteredSince = time.Time{}
	if since > 0 {
		since = max(since, u.PeriodStart.Unix())
		if since <= at.Unix() && since < u.ResetAt.Unix() {
			u.MeteredSince = time.Unix(since, 0).UTC()
		}
	}
}

func combinedUsage(ctx context.Context, a Account, parent int64, resource string, p *Period, now time.Time) (Usage, error) {
	u, err := accountUsage(ctx, a, resource, p, now, "")
	if err != nil || parent == 0 {
		return u, err
	}
	pool, err := poolAvailable(ctx, parent, a.OwnerID, resource, p, now, "")
	if err != nil {
		return Usage{}, err
	}
	u.SharedRemaining, u.SharedRemainingExact = pool.Remaining, pool.RemainingExact
	u.SharedHard = pool.Hard
	if pool.Hard && pool.Remaining >= 0 && (u.Remaining < 0 || u.remaining().Cmp(pool.remaining()) > 0) {
		u.Remaining, u.RemainingExact = pool.Remaining, pool.RemainingExact
	}
	return u, nil
}

func Summary(ctx context.Context, a Account, month string) ([]Usage, error) {
	if !a.valid() {
		return nil, util.ErrInvalidArgument
	}
	now := nowUTC()
	parent, p, err := billingPeriod(ctx, a, month, now)
	if err != nil {
		return nil, err
	}
	for _, scope := range accounts(a, parent) {
		ctx, err = withSummary(ctx, scope, p, now)
		if err != nil {
			return nil, err
		}
	}
	since, err := inventoryStart(ctx, a)
	if err != nil {
		return nil, err
	}
	rows := make([]Usage, 0, len(Resources))
	for _, r := range Resources {
		u, err := combinedUsage(ctx, a, parent, r, p, now)
		if err != nil {
			return nil, err
		}
		if IsInventoryResource(r) {
			u.setCoverage(since, now)
		}
		rows = append(rows, u)
	}
	return rows, nil
}

func GetUsage(ctx context.Context, a Account, resource, month string) (Usage, error) {
	if !a.valid() || !validResource(resource) {
		return Usage{}, util.ErrInvalidArgument
	}
	now := nowUTC()
	parent, p, err := billingPeriod(ctx, a, month, now)
	if err != nil {
		return Usage{}, err
	}
	u, err := combinedUsage(ctx, a, parent, resource, p, now)
	if err == nil && IsInventoryResource(resource) {
		since, err := inventoryStart(ctx, a)
		if err != nil {
			return Usage{}, err
		}
		u.setCoverage(since, now)
	}
	return u, err
}

func HasHardLimit(ctx context.Context, ownerID int64, resource string) (bool, error) {
	if ownerID <= 0 || !validResource(resource) {
		return false, util.ErrInvalidArgument
	}
	now := nowUTC()
	a := Account{OwnerID: ownerID}
	parent, err := currentParent(ctx, a)
	if err != nil {
		return false, err
	}
	ctx, err = storagePolicies(ctx, a, parent, resource, now)
	if err != nil {
		return false, err
	}
	resources := checksFor(resource)
	cost, err := estimateCharge(ctx, Event{Resource: resource, Amount: 1, At: now})
	if err != nil {
		return false, err
	}
	if cost.Sign() > 0 {
		resources = append(resources, CNYMicros)
	}
	for _, acct := range accounts(a, parent) {
		for _, r := range resources {
			limit, hard, _, err := EffectiveLimit(ctx, acct, r, now)
			if err != nil {
				return false, err
			}
			if hard && limit >= 0 {
				return true, nil
			}
		}
	}
	return false, nil
}

func accounts(a Account, parent int64) []Account {
	if parent == 0 {
		return []Account{a}
	}
	return []Account{a, {EnterpriseID: parent}}
}

func checksFor(resource string) []string {
	if isStorage(resource) {
		return []string{resource, "storage_bytes", "storage_byte_seconds"}
	}
	return []string{resource}
}

// Resolve policies once under the transaction's account lock, without caching
// balances or reservations that the mutation itself is about to change.
func storagePolicies(ctx context.Context, a Account, parent int64, resource string, at time.Time) (context.Context, error) {
	if !isStorage(resource) {
		return ctx, nil
	}
	for _, scope := range accounts(a, parent) {
		var err error
		ctx, err = WithQuotaPolicies(ctx, scope, at)
		if err != nil {
			return nil, err
		}
	}
	return ctx, nil
}

type limitError struct{ resource string }

func (e limitError) Error() string { return "quota exceeded: " + e.resource }
func (e limitError) Unwrap() error { return ErrExceeded }

func checkOne(ctx context.Context, a Account, except int64, resource string, amount *big.Int, p *Period, at time.Time, omit string) error {
	var err error
	var u Usage
	if a.EnterpriseID > 0 {
		u, err = poolAvailable(ctx, a.EnterpriseID, except, resource, p, at, omit)
	} else {
		u, err = accountUsage(ctx, a, resource, p, at, omit)
	}
	if err != nil {
		return err
	}
	if u.Hard && u.Remaining >= 0 && amount.Cmp(u.remaining()) > 0 {
		return limitError{resource: resource}
	}
	return nil
}

var ErrSuspended = fmt.Errorf("%w: enterprise suspended", ErrExceeded)

func checkSuspended(ctx context.Context, id int64) error {
	if id == 0 {
		return nil
	}
	suspended, err := db.Exist[enterprise_model.Enterprise](ctx, builder.Eq{"id": id, "suspended": true})
	if err != nil {
		return err
	}
	if suspended {
		return ErrSuspended
	}
	return nil
}

func checkDelta(ctx context.Context, a Account, parent int64, resource string, amount *big.Int, at time.Time, omit string) error {
	if resource != "download_bytes" && resource != "upload_bytes" {
		if err := checkSuspended(ctx, max(parent, a.EnterpriseID)); err != nil {
			return err
		}
	}
	var p *Period
	for _, acct := range accounts(a, parent) {
		for _, r := range checksFor(resource) {
			limit, hard, _, err := EffectiveLimit(ctx, acct, r, at)
			if err != nil {
				return err
			}
			if !hard || limit < 0 {
				continue
			}
			if p == nil {
				p, err = periodAt(ctx, clockGroup(a, parent), at, false)
				if err != nil {
					return err
				}
			}
			n := amount
			if r == "storage_byte_seconds" && isStorage(resource) {
				n = big.NewInt(1)
			}
			if err := checkOne(ctx, acct, a.OwnerID, r, n, p, at, omit); err != nil {
				return err
			}
		}
	}
	return nil
}

func Check(ctx context.Context, ownerID int64, resource string, amount int64) error {
	return CheckAccount(ctx, Account{OwnerID: ownerID}, resource, amount)
}

func CheckAccount(ctx context.Context, a Account, resource string, amount int64) error {
	return checkAccount(ctx, a, resource, amount, nil)
}

func checkAccount(ctx context.Context, a Account, resource string, amount int64, price *int64) error {
	if !a.valid() || !validResource(resource) {
		return util.ErrInvalidArgument
	}
	if amount <= 0 {
		return nil
	}
	parent, err := currentParent(ctx, a)
	if err != nil {
		return err
	}
	at := nowUTC()
	ctx, err = storagePolicies(ctx, a, parent, resource, at)
	if err != nil {
		return err
	}
	if err := checkDelta(ctx, a, parent, resource, big.NewInt(amount), at, ""); err != nil {
		return err
	}
	cost, err := estimateCharge(ctx, Event{Resource: resource, Amount: amount, RawAmount: amount, UnitPriceMicros: price, At: at})
	if err != nil {
		return err
	}
	return checkBudget(ctx, a, parent, cost, at, "")
}
