// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"math/big"
	"time"
	"uuid"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

func digest(key string, part int) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%d:%s", part, key))))
}

func readGauge(ctx context.Context, a Account, repoID int64, r string) (*Gauge, error) {
	g, ok, err := db.Get[Gauge](ctx, builder.Eq{"group_id": a.group(), "repo_id": repoID, "resource": r})
	if err != nil {
		return nil, err
	}
	if ok {
		return g, nil
	}
	return &Gauge{GroupID: a.group(), RepoID: repoID, Resource: r}, nil
}

func GetGauge(ctx context.Context, ownerID, repoID int64, r string) (int64, error) {
	if ownerID <= 0 || !validResource(r) || IsMonthly(r) {
		return 0, util.ErrInvalidArgument
	}
	g, err := readGauge(ctx, Account{OwnerID: ownerID}, repoID, r)
	if err != nil {
		return 0, err
	}
	return g.Amount, nil
}

func saveGauge(ctx context.Context, g *Gauge) error {
	if g.ID == 0 {
		return db.Insert(ctx, g)
	}
	_, err := db.GetEngine(ctx).ID(g.ID).Cols("amount", "as_of", "enterprise_id").Update(g)
	return err
}

func appendEntry(ctx context.Context, e *Entry, p *Period) error {
	var scopes []Account
	if e.OwnerID > 0 && !e.ParentOnly {
		scopes = append(scopes, Account{OwnerID: e.OwnerID})
	}
	if e.EnterpriseID > 0 {
		scopes = append(scopes, Account{EnterpriseID: e.EnterpriseID})
	}
	when := time.Unix(e.At, 0)
	if e.Start > 0 {
		when = time.Unix(e.Start, 0)
	}
	for _, a := range scopes {
		resources := []string{e.Resource}
		if isStorage(e.Resource) {
			resources = append(resources, "storage_bytes")
		}
		for _, r := range resources {
			b, err := balance(ctx, a.group(), r, e.Month)
			if err != nil {
				return err
			}
			applyDelta(b, e.chargeForBalance(b))
			if err := saveBalance(ctx, b); err != nil {
				return err
			}
			u, err := observedUsage(ctx, a, b, p, when)
			if err != nil {
				return err
			}
			if r == e.Resource && u.PolicyVersion != "" {
				if e.PolicyVersion != "" {
					e.PolicyVersion += "|"
				}
				e.PolicyVersion += u.PolicyVersion
			}
			if u.Limit >= 0 {
				if err := ObserveUsage(ctx, a, u, when); err != nil {
					return err
				}
			}
		}
	}
	return db.Insert(ctx, e)
}

func writeSlices(ctx context.Context, e Event, parent int64, amount *big.Int) error {
	start, end := e.At.Unix(), e.At.Unix()
	if !e.Start.IsZero() {
		start = e.Start.Unix()
	}
	part := 0
	return splitEvent(ctx, e.account(), parent, start, end, func(pool int64, p *Period, from, to int64) error {
		n := portion(amount, from-start, to-start, end-start)
		raw := portion(big.NewInt(e.RawAmount), from-start, to-start, end-start)
		if !amount.IsInt64() && e.Resource == "storage_byte_seconds" {
			raw = n
		}
		item := &Entry{
			Key: e.Key, Digest: digest(e.Key, part), OwnerID: e.OwnerID, EnterpriseID: max(pool, e.EnterpriseID),
			RepoID: e.RepoID, ActorID: e.ActorID, RunnerID: e.RunnerID, TaskID: e.TaskID,
			ObjectKind: e.ObjectKind, ObjectID: e.ObjectID, Attempt: e.Attempt, RunnerClass: e.RunnerClass,
			Resource: e.Resource, Month: p.Month, Source: e.Source,
			RawAmount: saturated(raw), MultiplierMilli: e.MultiplierMilli,
			Amount: saturated(n), AmountExact: n.String(), At: to,
		}
		if start != end {
			item.Start = from
		}
		part++
		if err := appendEntry(ctx, item, p); err != nil {
			return err
		}
		return recordCharge(ctx, item, p, e.UnitPriceMicros)
	})
}

// The old capacity applies until the instant a gauge changes. A sweep advances
// the same cursor, so a restart cannot re-charge a previously settled interval.
func accrue(ctx context.Context, g *Gauge, until int64) error {
	if !isStorage(g.Resource) || g.Amount <= 0 || g.AsOf == 0 || g.AsOf >= until {
		return nil
	}
	a := groupAccount(g.GroupID)
	amount := product(g.Amount, until-g.AsOf)
	e := Event{
		Key:    fmt.Sprintf("storage:%d:%d:%d", g.ID, g.AsOf, until),
		Source: g.Resource, OwnerID: a.OwnerID, EnterpriseID: a.EnterpriseID, RepoID: g.RepoID,
		Start: time.Unix(g.AsOf, 0), At: time.Unix(until, 0),
		Resource: "storage_byte_seconds", Amount: saturated(amount), RawAmount: saturated(amount), MultiplierMilli: 1000,
	}
	parent := g.EnterpriseID
	if a.EnterpriseID != 0 {
		parent = 0
	}
	return writeSlices(ctx, e, parent, amount)
}

func normalizeEvent(e *Event) error {
	if e.UnitPriceMicros != nil && (*e.UnitPriceMicros < 0 || e.Resource != "runner_seconds" && e.Resource != RunnerEgressBytes ||
		e.Amount >= 0 && e.RawAmount < 0 || e.Amount < 0 && e.RawAmount > 0) {
		return util.ErrInvalidArgument
	}
	if e.ObjectKind == "" && e.ObjectID == 0 && e.TaskID > 0 {
		e.ObjectKind, e.ObjectID = "task", e.TaskID
	}
	if !validObject(e.ObjectKind, e.ObjectID, false) || e.Attempt < 0 ||
		(e.RunnerClass != "" && e.RunnerClass != "site" && e.RunnerClass != "self") {
		return util.ErrInvalidArgument
	}
	if e.ObjectKind == "task" {
		if e.TaskID != 0 && e.TaskID != e.ObjectID {
			return util.ErrInvalidArgument
		}
		e.TaskID = e.ObjectID
	}
	if e.AmountExact != "" {
		amount, amountExact, err := ParseExact(e.Resource, e.Amount, e.AmountExact)
		if err != nil || amount <= 0 {
			return util.ErrInvalidArgument
		}
		e.Amount, e.AmountExact = amount, amountExact
	}
	if !e.account().valid() || !validResource(e.Resource) || e.RepoID < 0 || e.ActorID < 0 || e.RunnerID < 0 || e.TaskID < 0 || len(e.Source) > 255 || len(e.Key) > 255 || e.Amount == math.MinInt64 || e.RawAmount == math.MinInt64 || e.MultiplierMilli < 0 {
		return util.ErrInvalidArgument
	}
	if e.At.IsZero() {
		e.At = nowUTC()
	}
	if e.At.Unix() <= 0 || (!e.Start.IsZero() && (e.Start.Unix() <= 0 || e.Start.Unix() > e.At.Unix() || !IsMonthly(e.Resource))) {
		return util.ErrInvalidArgument
	}
	if e.MultiplierMilli == 0 && !(e.RawAmount != 0 && e.Amount == 0) {
		e.MultiplierMilli = 1000
	}
	if e.RawAmount == 0 {
		e.RawAmount = e.Amount
	}
	if e.Key == "" {
		e.Key = uuid.New().String()
	}
	return nil
}

func writeEvent(ctx context.Context, e Event, enforce, absolute bool, settleKey string) error {
	keyed := e.Key != ""
	if err := normalizeEvent(&e); err != nil {
		return err
	}
	if absolute && (IsMonthly(e.Resource) || e.Amount < 0) {
		return util.ErrInvalidArgument
	}
	a := e.account()
	parent, err := lockAccountAndParent(ctx, a)
	if err != nil {
		return err
	}
	if keyed {
		prior, ok, err := db.Get[Entry](ctx, builder.Eq{"digest": digest(e.Key, 0)})
		if err != nil {
			return err
		}
		if ok {
			if prior.OwnerID != e.OwnerID || (e.OwnerID == 0 && prior.EnterpriseID != e.EnterpriseID) || prior.Resource != e.Resource || prior.RepoID != e.RepoID {
				return util.ErrAlreadyExist
			}
			return nil
		}
	}
	var g *Gauge
	if !IsMonthly(e.Resource) {
		g, err = readGauge(ctx, a, e.RepoID, e.Resource)
		if err != nil {
			return err
		}
		if absolute {
			e.Amount -= g.Amount
			e.RawAmount = e.Amount
		}
		if e.Amount < -g.Amount {
			e.Amount, e.RawAmount = -g.Amount, -g.Amount
		}
		if e.Amount > math.MaxInt64-g.Amount {
			return util.ErrInvalidArgument
		}
		if e.Amount == 0 && !keyed && settleKey == "" {
			return nil
		}
		if g.AsOf > e.At.Unix() {
			// Out-of-order snapshots must never replace a more recent measurement.
			if absolute {
				return nil
			}
			e.At = time.Unix(g.AsOf, 0)
		}
	}
	ctx, err = storagePolicies(ctx, a, parent, e.Resource, e.At)
	if err != nil {
		return err
	}
	n := exact(e.AmountExact, e.Amount)
	if enforce && (e.Amount > 0 || e.UnitPriceMicros != nil && e.RawAmount > 0) {
		if err := checkDelta(ctx, a, parent, e.Resource, n, e.At, ""); err != nil {
			return err
		}
		cost, err := estimateCharge(ctx, e)
		if err != nil {
			return err
		}
		if err := checkBudget(ctx, a, parent, cost, e.At, ""); err != nil {
			return err
		}
	}
	if settleKey != "" {
		if err := consumeReservation(ctx, settleKey, e); err != nil {
			return err
		}
	}
	if g != nil {
		if err := accrue(ctx, g, e.At.Unix()); err != nil {
			return err
		}
		g.Amount += e.Amount
		g.EnterpriseID = max(e.EnterpriseID, parent)
		g.AsOf = e.At.Unix()
		if err := saveGauge(ctx, g); err != nil {
			return err
		}
	}
	return writeSlices(ctx, e, parent, n)
}

func Record(ctx context.Context, e Event) error {
	return db.WithTx(ctx, func(ctx context.Context) error { return writeEvent(ctx, e, false, false, "") })
}

func Consume(ctx context.Context, e Event) error {
	return admission(ctx, func(ctx context.Context) error { return writeEvent(ctx, e, true, false, "") })
}

func SetGauge(ctx context.Context, e Event) error {
	return db.WithTx(ctx, func(ctx context.Context) error { return writeEvent(ctx, e, false, true, "") })
}

func Settle(ctx context.Context, key string, e Event) error {
	if key == "" {
		return util.ErrInvalidArgument
	}
	if e.Key == "" {
		e.Key = key
	}
	return db.WithTx(ctx, func(ctx context.Context) error { return writeEvent(ctx, e, false, false, key) })
}
