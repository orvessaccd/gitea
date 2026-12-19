// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

func getReservation(ctx context.Context, key string) (*Reservation, bool, error) {
	return db.Get[Reservation](ctx, builder.Eq{"digest": digest(key, 0)})
}

func (r *Reservation) matches(e Event) bool {
	return r.OwnerID == e.OwnerID && (r.OwnerID > 0 || r.EnterpriseID == e.EnterpriseID) && r.Resource == e.Resource && r.RepoID == e.RepoID
}

func Reserve(ctx context.Context, e Event, expires time.Time) error {
	if e.Key == "" {
		return util.ErrInvalidArgument
	}
	if err := normalizeEvent(&e); err != nil {
		return err
	}
	if e.Amount <= 0 || expires.Unix() <= e.At.Unix() {
		return util.ErrInvalidArgument
	}
	return admission(ctx, func(ctx context.Context) error {
		parent, err := lockAccountAndParent(ctx, e.account())
		if err != nil {
			return err
		}
		prior, ok, err := getReservation(ctx, e.Key)
		if err != nil {
			return err
		}
		if ok && !prior.matches(e) {
			return util.ErrAlreadyExist
		}
		if !ok {
			used, err := db.Exist[Entry](ctx, builder.Eq{"digest": digest(e.Key, 0)})
			if err != nil {
				return err
			}
			if used {
				return util.ErrAlreadyExist
			}
		}
		n := exact(e.AmountExact, e.Amount)
		charge, err := estimateCharge(ctx, e)
		if err != nil {
			return err
		}
		if !ok || prior.ExpiresUnix <= e.At.Unix() || n.Cmp(exact(prior.AmountExact, prior.Amount)) > 0 || saturated(charge) > prior.ChargeMicros {
			ctx, err = storagePolicies(ctx, e.account(), parent, e.Resource, e.At)
			if err != nil {
				return err
			}
			if err := checkDelta(ctx, e.account(), parent, e.Resource, n, e.At, e.Key); err != nil {
				return err
			}
			if err := checkBudget(ctx, e.account(), parent, charge, e.At, e.Key); err != nil {
				return err
			}
		}
		if ok {
			prior.Amount, prior.AmountExact, prior.ExpiresUnix = e.Amount, e.AmountExact, expires.Unix()
			prior.ChargeMicros = saturated(charge)
			_, err := db.GetEngine(ctx).ID(prior.ID).Cols("amount", "amount_exact", "expires_unix", "charge_micros").Update(prior)
			return err
		}
		return db.Insert(ctx, &Reservation{
			Key: e.Key, Digest: digest(e.Key, 0), Resource: e.Resource, OwnerID: e.OwnerID,
			EnterpriseID: max(e.EnterpriseID, parent), RepoID: e.RepoID, ActorID: e.ActorID, Amount: e.Amount, AmountExact: e.AmountExact, ExpiresUnix: expires.Unix(),
			ChargeMicros: saturated(charge),
		})
	})
}

func consumeReservation(ctx context.Context, key string, e Event) error {
	r, ok, err := getReservation(ctx, key)
	if err != nil || !ok {
		return err
	}
	if !r.matches(e) {
		return util.ErrInvalidArgument
	}
	_, err = db.DeleteByID[Reservation](ctx, r.ID)
	return err
}

func Release(ctx context.Context, key string) error {
	if key == "" {
		return util.ErrInvalidArgument
	}
	_, err := db.GetEngine(ctx).Where("digest = ?", digest(key, 0)).Delete(new(Reservation))
	return err
}

func CloseEnterprise(ctx context.Context, enterpriseID int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := LockAccount(ctx, Account{EnterpriseID: enterpriseID}); err != nil {
			return err
		}
		now := nowUTC()
		open, err := db.Exist[Reservation](ctx, builder.Eq{"enterprise_id": enterpriseID}.And(builder.Gt{"expires_unix": now.Unix()}))
		if err != nil {
			return err
		}
		if open {
			return util.NewInvalidArgumentErrorf("enterprise has active quota reservations")
		}
		var gauges []*Gauge
		if err := db.GetEngine(ctx).Where("enterprise_id = ? AND amount > 0", enterpriseID).Find(&gauges); err != nil {
			return err
		}
		for _, g := range gauges {
			if g.GroupID != -enterpriseID || (g.Resource != "seats" && g.Resource != "organizations") {
				return util.NewInvalidArgumentErrorf("enterprise still uses %s", g.Resource)
			}
			if err := Record(ctx, Event{EnterpriseID: enterpriseID, Resource: g.Resource, RepoID: g.RepoID, Source: "enterprise.close", Amount: -g.Amount, At: now}); err != nil {
				return err
			}
		}
		return nil
	})
}
