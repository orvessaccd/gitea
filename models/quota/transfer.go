// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"
)

// PreviewTransferOwner uses the same inventory readers as the subsequent
// reconciliation, without establishing a baseline or writing ledger entries.
func PreviewTransferOwner(ctx context.Context, orgID, fromID, toID int64, at time.Time) (string, error) {
	if orgID <= 0 || fromID < 0 || toID < 0 || toID == fromID {
		return "", util.ErrInvalidArgument
	}
	if at.IsZero() {
		at = nowUTC()
	}
	_, err := transferUsage(ctx, orgID, fromID, toID, at, true)
	return ExceededResource(err), err
}

func transferUsage(ctx context.Context, orgID, fromID, toID int64, at time.Time, preview bool) ([]*Gauge, error) {
	old, err := currentParent(ctx, Account{OwnerID: orgID})
	if err != nil {
		return nil, err
	}
	if old != fromID {
		return nil, util.NewInvalidArgumentErrorf("organization quota account changed")
	}
	var gauges []*Gauge
	if err := db.GetEngine(ctx).Where("group_id = ? AND amount > 0", orgID).Asc("id").Find(&gauges); err != nil {
		return nil, err
	}
	if toID == 0 {
		return gauges, nil
	}
	if err := checkSuspended(ctx, toID); err != nil {
		return nil, err
	}
	var holds []*Reservation
	if err := db.GetEngine(ctx).Where("owner_id = ? AND expires_unix > ?", orgID, at.Unix()).Find(&holds); err != nil {
		return nil, err
	}
	increase := map[string]*big.Int{"organizations": big.NewInt(1)}
	add := func(r string, n *big.Int) {
		if n.Sign() <= 0 {
			return
		}
		for _, key := range checksFor(r) {
			if increase[key] == nil {
				increase[key] = new(big.Int)
			}
			if key == "storage_byte_seconds" && isStorage(r) {
				if increase[key].Sign() == 0 {
					increase[key].SetInt64(1)
				}
			} else {
				increase[key].Add(increase[key], n)
			}
		}
	}
	for _, g := range gauges {
		if g.AsOf > at.Unix() {
			return nil, util.NewInvalidArgumentErrorf("transfer precedes a current gauge")
		}
		if !preview || inventoryReaders[g.Resource] == nil {
			add(g.Resource, big.NewInt(g.Amount))
		}
	}
	if preview {
		for resource, read := range inventoryReaders {
			rows, err := read(ctx, orgID)
			if err != nil {
				return nil, err
			}
			for _, item := range rows {
				add(resource, big.NewInt(item.Amount))
			}
		}
	}
	for _, h := range holds {
		add(h.Resource, exact(h.AmountExact, h.Amount))
		if h.ChargeMicros > 0 {
			add(CNYMicros, big.NewInt(h.ChargeMicros))
		}
	}
	p, err := periodAt(ctx, -toID, at, false)
	if err != nil {
		return nil, err
	}
	ctx, err = withSummary(ctx, Account{EnterpriseID: toID}, p, at)
	if err != nil {
		return nil, err
	}
	for _, resource := range Resources {
		if n := increase[resource]; n != nil && n.Sign() > 0 {
			if err := checkOne(ctx, Account{EnterpriseID: toID}, orgID, resource, n, p, at, ""); err != nil {
				return nil, err
			}
		}
	}
	return gauges, nil
}

// TransferOwner must be called in the same transaction immediately before the
// organization changes parents. Historical charges keep their original pool.
func TransferOwner(ctx context.Context, orgID, fromID, toID, actorID int64, at time.Time) error {
	if orgID <= 0 || fromID < 0 || toID < 0 || toID == fromID {
		return util.ErrInvalidArgument
	}
	if at.IsZero() {
		at = nowUTC()
	}
	return admission(ctx, func(ctx context.Context) error {
		if err := lockGroup(ctx, orgID); err != nil {
			return err
		}
		pools := []int64{fromID, toID}
		slices.Sort(pools)
		for _, id := range pools {
			if id > 0 {
				if err := lockGroup(ctx, -id); err != nil {
					return err
				}
			}
		}
		gauges, err := transferUsage(ctx, orgID, fromID, toID, at, false)
		if err != nil {
			return err
		}
		tr := &Transfer{OwnerID: orgID, FromID: fromID, ToID: toID, At: at.Unix(), ActorID: actorID}
		if err := db.Insert(ctx, tr); err != nil {
			return err
		}
		for _, g := range gauges {
			if err := accrue(ctx, g, at.Unix()); err != nil {
				return err
			}
			for _, pool := range pools {
				if pool == 0 {
					continue
				}
				n := g.Amount
				if pool == fromID {
					n = -n
				}
				p, err := periodAt(ctx, -pool, at, true)
				if err != nil {
					return err
				}
				key := fmt.Sprintf("transfer:%d:%d:%d", tr.ID, pool, g.ID)
				event := &Entry{
					Key: key, Digest: digest(key, 0), OwnerID: orgID, EnterpriseID: pool, ActorID: actorID,
					ParentOnly: true, RepoID: g.RepoID, Month: p.Month, Resource: g.Resource, Source: "enterprise.transfer",
					Amount: n, RawAmount: n, MultiplierMilli: 1000, AmountExact: strconv.FormatInt(n, 10), At: at.Unix(),
				}
				if err := appendEntry(ctx, event, p); err != nil {
					return err
				}
			}
			g.EnterpriseID, g.AsOf = toID, at.Unix()
			if err := saveGauge(ctx, g); err != nil {
				return err
			}
		}
		_, err = db.GetEngine(ctx).Where("owner_id = ?", orgID).Cols("enterprise_id").Update(&Reservation{EnterpriseID: toID})
		return err
	})
}
