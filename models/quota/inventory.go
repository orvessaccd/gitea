// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"
	"io"
	"math"
	"slices"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/log"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

// Inventory marks the measured lifetime. Never extrapolate today's bytes into earlier periods.
type Inventory struct {
	OwnerID                  int64 `xorm:"pk"`
	StartedUnix, CheckedUnix int64
}

func (Inventory) TableName() string { return "quota_inventory" }

func init() {
	db.RegisterModel(new(Inventory))
}

func InventoryStatus(ctx context.Context, ownerID int64) (*Inventory, error) {
	info := &Inventory{OwnerID: ownerID}
	_, err := db.GetEngine(ctx).ID(ownerID).Get(info)
	return info, err
}

type InventoryItem struct {
	RepoID int64
	Amount int64
}

// Each model registers the gauges it owns, keeping the ledger independent of optional subsystems.
type InventoryReader func(ctx context.Context, ownerID int64) ([]InventoryItem, error)

var inventoryReaders = map[string]InventoryReader{}

func RegisterInventory(resource string, read InventoryReader) {
	if !validResource(resource) || IsMonthly(resource) || inventoryReaders[resource] != nil {
		panic("invalid quota inventory resource " + resource)
	}
	inventoryReaders[resource] = read
}

type inventoryKey struct {
	repoID   int64
	resource string
}

// LockInventory must run before mutating the inventory. On upgraded installations a
// first write can arrive before the scheduled baseline scan reaches this owner.
func LockInventory(ctx context.Context, ownerID int64) error {
	if err := LockAccount(ctx, Account{OwnerID: ownerID}); err != nil {
		return err
	}
	found, err := db.GetEngine(ctx).ID(ownerID).Exist(new(Inventory))
	if err != nil || found {
		return err
	}
	return reconcileLocked(ctx, Event{OwnerID: ownerID, Source: "inventory:baseline"}, false)
}

// RepositoryOwner resolves the current owner, including for artifacts created before transfer.
func RepositoryOwner(ctx context.Context, repoID int64) (int64, error) {
	var id int64
	has, err := db.GetEngine(ctx).Table("repository").Select("owner_id").Where("id = ?", repoID).Get(&id)
	if err != nil {
		return 0, err
	}
	if !has || id <= 0 {
		return 0, util.ErrNotExist
	}
	return id, nil
}

func LockRepositoryInventory(ctx context.Context, repoID int64) (int64, error) {
	ownerID, err := RepositoryOwner(ctx, repoID)
	if err != nil {
		return 0, err
	}
	if err := LockInventory(ctx, ownerID); err != nil {
		return 0, err
	}
	current, err := RepositoryOwner(ctx, repoID)
	if err != nil {
		return 0, err
	}
	if current != ownerID {
		return 0, util.NewInvalidArgumentErrorf("repository changed owner during upload")
	}
	return ownerID, nil
}

// MutateRepositoryInventory handles a batch selected by repository IDs. Use
// the same row condition for selecting and updating rows in the transaction.
func MutateRepositoryInventory(ctx context.Context, repoIDs *builder.Builder, mutate func(context.Context) (Event, error), enforce bool, resources ...string) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		var owners []int64
		if err := db.GetEngine(ctx).Table("repository").Distinct("owner_id").In("id", repoIDs).Asc("owner_id").Find(&owners); err != nil {
			return err
		}
		for _, id := range owners {
			if err := LockInventory(ctx, id); err != nil {
				return err
			}
		}
		origin, err := mutate(ctx)
		if err != nil {
			return err
		}
		for _, id := range owners {
			origin.OwnerID = id
			if err := RefreshInventoryFor(ctx, origin, enforce, resources...); err != nil {
				return err
			}
		}
		return nil
	})
}

func ReconcileOwner(ctx context.Context, ownerID int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := LockAccount(ctx, Account{OwnerID: ownerID}); err != nil {
			return err
		}
		return reconcileLocked(ctx, Event{OwnerID: ownerID, Source: "inventory:reconcile"}, false)
	})
}

// RefreshInventory applies the net change of a batch after a mutation inside the
// transaction holding LockInventory. Releasing space never needs an admission.
func RefreshInventory(ctx context.Context, ownerID, actorID int64, enforce bool, resources ...string) error {
	return RefreshInventoryFor(ctx, Event{OwnerID: ownerID, ActorID: actorID}, enforce, resources...)
}

// RefreshInventoryFor preserves a known numeric object reference on measured
// changes. A correction belonging to a different repository stays anonymous.
func RefreshInventoryFor(ctx context.Context, origin Event, enforce bool, resources ...string) error {
	if len(resources) == 0 || !db.InTransaction(ctx) {
		return util.ErrInvalidArgument
	}
	if origin.Source == "" {
		origin.Source = "inventory:change"
	}
	return reconcileLocked(ctx, origin, enforce, resources...)
}

func reconcileLocked(ctx context.Context, origin Event, enforce bool, resources ...string) error {
	ownerID := origin.OwnerID
	full := len(resources) == 0
	if full {
		for resource := range inventoryReaders {
			resources = append(resources, resource)
		}
		slices.Sort(resources)
	}
	if len(resources) == 0 {
		return nil
	}
	amounts := make(map[inventoryKey]int64)
	for _, resource := range resources {
		read := inventoryReaders[resource]
		if read == nil {
			return fmt.Errorf("unknown inventory resource %q", resource)
		}
		items, err := read(ctx, ownerID)
		if err != nil {
			return fmt.Errorf("read inventory %s: %w", resource, err)
		}
		for _, item := range items {
			if item.Amount < 0 {
				return fmt.Errorf("invalid %s quantity for repository %d", resource, item.RepoID)
			}
			amounts[inventoryKey{item.RepoID, resource}] = item.Amount
		}
	}
	var previous []Gauge
	if err := db.GetEngine(ctx).Where("group_id = ? AND amount <> 0", ownerID).In("resource", resources).Find(&previous); err != nil {
		return err
	}
	for _, gauge := range previous {
		amounts[inventoryKey{gauge.RepoID, gauge.Resource}] -= gauge.Amount
	}
	now := nowUTC()
	for _, decreasing := range []bool{true, false} {
		for key, delta := range amounts {
			if delta == 0 || (delta < 0) != decreasing {
				continue
			}
			event := Event{OwnerID: ownerID, RepoID: key.repoID, ActorID: max(0, origin.ActorID), Resource: key.resource, Amount: delta, Source: origin.Source, At: now}
			if key.repoID == 0 || key.repoID == origin.RepoID {
				event.ObjectKind, event.ObjectID = origin.ObjectKind, origin.ObjectID
			}
			apply := Record
			if enforce && delta > 0 {
				apply = Consume
			}
			if err := apply(ctx, event); err != nil {
				return err
			}
		}
	}
	if !full {
		return nil
	}
	state, err := InventoryStatus(ctx, ownerID)
	if err != nil {
		return err
	}
	state.CheckedUnix = now.Unix()
	if state.StartedUnix == 0 {
		state.StartedUnix = now.Unix()
		return db.Insert(ctx, state)
	}
	_, err = db.GetEngine(ctx).ID(ownerID).Cols("checked_unix").Update(state)
	return err
}

// WithUpload reserves declared bytes and any item slots while streaming an object. Commit must
// validate and charge the measured quantity before inserting its metadata.
// Failed uploads free their reservation even if the client disconnected.
func WithUpload(ctx context.Context, event Event, save func() error, commit func(context.Context) error, slots ...Event) (err error) {
	holds := slices.DeleteFunc(append([]Event{event}, slots...), func(e Event) bool { return e.Amount <= 0 })
	if len(holds) > 0 {
		err = db.WithTx(ctx, func(ctx context.Context) error {
			if err := LockInventory(ctx, event.OwnerID); err != nil {
				return err
			}
			expiry := nowUTC().Add(time.Hour)
			for _, hold := range holds {
				if hold.OwnerID != event.OwnerID || hold.RepoID != event.RepoID {
					return util.ErrInvalidArgument
				}
				if err := Reserve(ctx, hold, expiry); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		defer func() {
			if err != nil {
				for _, hold := range holds {
					if releaseErr := Release(context.WithoutCancel(ctx), hold.Key); releaseErr != nil {
						log.Error("Release upload quota for %s: %v", hold.Key, releaseErr)
					}
				}
			}
		}()
	}
	if err = save(); err != nil {
		return err
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		for _, hold := range holds {
			if err := Release(ctx, hold.Key); err != nil {
				return err
			}
		}
		return commit(ctx)
	})
}

// LimitItemReader checks known lengths up front. For chunked uploads read at
// most one byte past the remaining allowance so an exact-length file succeeds.
func LimitItemReader(ctx context.Context, ownerID int64, resource string, r io.Reader, offset, size int64) (io.Reader, error) {
	if offset < 0 {
		return nil, util.ErrInvalidArgument
	}
	limit, _, err := ItemPolicy(ctx, ownerID, resource)
	if err != nil {
		return nil, err
	}
	if limit == 0 {
		return r, nil
	}
	if offset > limit || size > limit-offset {
		return nil, ErrExceeded
	}
	if limit-offset == math.MaxInt64 {
		return r, nil
	}
	return &itemReader{io.LimitedReader{R: r, N: limit - offset + 1}}, nil
}

type itemReader struct{ io.LimitedReader }

func (r *itemReader) Read(p []byte) (int, error) {
	n, err := r.LimitedReader.Read(p)
	if r.N == 0 {
		return max(n-1, 0), ErrExceeded
	}
	return n, err
}
