// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"context"
	"strings"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

func GetPool(ctx context.Context, id int64) (*Pool, error) {
	return readPool(ctx, id, false)
}

func readPool(ctx context.Context, id int64, locked bool) (*Pool, error) {
	if id <= 0 {
		return nil, util.ErrNotExist
	}
	p := new(Pool)
	q := db.GetEngine(ctx).ID(id)
	if locked {
		q = currentRead(ctx, q)
	}
	found, err := q.Get(p)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, util.ErrNotExist
	}
	return p, nil
}

func GetPoolByLabel(ctx context.Context, label string) (*Pool, error) {
	p, found, err := db.Get[Pool](ctx, builder.Eq{"label": strings.ToLower(label)})
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, util.ErrNotExist
	}
	return p, nil
}

func ListPools(ctx context.Context, page, pageSize int) ([]*Pool, int64, error) {
	limit, offset, err := pageBounds(page, pageSize, true)
	if err != nil {
		return nil, 0, err
	}
	var pools []*Pool
	q := db.GetEngine(ctx).Table(new(Pool)).Asc("name", "id")
	if limit > 0 {
		q.Limit(limit, offset)
	}
	total, err := q.FindAndCount(&pools)
	return pools, total, err
}

func ListEnabledPools(ctx context.Context) ([]*Pool, error) {
	var pools []*Pool
	enabledAccounts := builder.Select("id").From("cloud_runner_account").Where(builder.Eq{"enabled": true})
	err := db.GetEngine(ctx).Where("enabled = ? AND currency = ?", true, "CNY").In("account_id", enabledAccounts).Asc("id").Find(&pools)
	return pools, err
}

func lockPool(ctx context.Context, id int64) error {
	if id <= 0 || !db.InTransaction(ctx) {
		return util.ErrInvalidArgument
	}
	_, err := db.Exec(ctx, "UPDATE cloud_runner_pool SET revision = revision WHERE id = ?", id)
	return err
}

func monthStart(at time.Time) time.Time {
	at = at.UTC()
	return time.Date(at.Year(), at.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func SavePool(ctx context.Context, pool *Pool) error {
	if pool == nil || pool.ID < 0 || pool.AccountID <= 0 || pool.ID == 0 && pool.Revision != 0 {
		return util.ErrInvalidArgument
	}
	next := *pool
	next.Name = strings.TrimSpace(next.Name)
	next.Label = strings.ToLower(next.Label)
	next.BillingGroup = strings.ToLower(next.BillingGroup)
	if err := ValidateLabel(next.Label); err != nil {
		return err
	}
	if err := ValidateLabel(GroupName(&next)); err != nil {
		return err
	}
	if !next.Enabled && next.PriceMode == "" {
		next.PriceMode = "site"
	}
	if !next.Enabled && next.Currency == "" {
		next.Currency = "CNY"
	}
	ids := []int64{next.AccountID}
	names := []string{next.Label, GroupName(&next)}
	if next.ID != 0 {
		prev, err := GetPool(ctx, next.ID)
		if err != nil {
			return err
		}
		if prev.Revision != next.Revision {
			return ErrConflict
		}
		ids = append(ids, prev.AccountID)
		names = append(names, prev.Label, GroupName(prev))
	}
	err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockAccounts(ctx, ids...); err != nil {
			return err
		}
		if err := lockGroups(ctx, names...); err != nil {
			return err
		}
		if next.ID != 0 {
			if err := lockPool(ctx, next.ID); err != nil {
				return err
			}
		}
		account, err := GetAccount(ctx, next.AccountID)
		if err != nil {
			return err
		}
		if next.Enabled && !account.Enabled {
			return ErrUnavailable
		}
		if err := ValidatePool(&next, account.Provider); err != nil {
			return err
		}
		now := unixNow()
		if next.ID != 0 {
			old, err := readPool(ctx, next.ID, true)
			if err != nil {
				return err
			}
			if old.Revision != next.Revision {
				return ErrConflict
			}
			next.CreatedUnix = old.CreatedUnix
			if old.AccountID != next.AccountID {
				used, err := hasActiveLeases(ctx, builder.Eq{"pool_id": next.ID})
				if err != nil {
					return err
				}
				if used {
					return ErrInUse
				}
			}
			if old.Currency != next.Currency {
				// Never sum costs denominated in two currencies in a single month.
				start := monthStart(time.Unix(now, 0)).Unix()
				cond := builder.Eq{"pool_id": next.ID}.And(builder.Or(activeLeaseCondition(), builder.Gt{"released_unix": start}, builder.Gte{"created_unix": start}))
				used, err := currentRead(ctx, db.GetEngine(ctx).Where(cond).Cols("id")).Get(new(Lease))
				if err != nil {
					return err
				}
				if used {
					return ErrInUse
				}
			}
		}
		if err := checkLabelNamespace(ctx, &next); err != nil {
			return err
		}
		next.UpdatedUnix = now
		next.Revision++
		if next.ID == 0 {
			next.CreatedUnix = now
			return db.Insert(ctx, &next)
		}
		n, err := db.GetEngine(ctx).ID(next.ID).Where("revision = ?", next.Revision-1).AllCols().Omit("id").Update(&next)
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrConflict
		}
		return nil
	})
	if err != nil {
		return err
	}
	*pool = next
	return nil
}

func SetPoolEnabled(ctx context.Context, id, revision int64, enabled bool) error {
	p, err := GetPool(ctx, id)
	if err != nil {
		return err
	}
	if p.Revision != revision {
		return ErrConflict
	}
	if enabled {
		p.Enabled = true
		return SavePool(ctx, p)
	}
	// Always allow pausing an existing pool, including after a provider
	// changes its supported configuration. This never touches live leases.
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockAccounts(ctx, p.AccountID); err != nil {
			return err
		}
		if err := lockGroups(ctx, p.Label, GroupName(p)); err != nil {
			return err
		}
		n, err := db.GetEngine(ctx).ID(id).Where("revision = ?", revision).Cols("enabled", "updated_unix", "revision").Update(&Pool{Enabled: false, UpdatedUnix: unixNow(), Revision: revision + 1})
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrConflict
		}
		return nil
	})
}

func DeletePool(ctx context.Context, id, revision int64) error {
	p, err := GetPool(ctx, id)
	if err != nil {
		return err
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockAccounts(ctx, p.AccountID); err != nil {
			return err
		}
		if err := lockGroups(ctx, p.Label, GroupName(p)); err != nil {
			return err
		}
		if err := lockPool(ctx, id); err != nil {
			return err
		}
		old, err := readPool(ctx, id, true)
		if err != nil {
			return err
		}
		if old.Revision != revision || old.AccountID != p.AccountID {
			return ErrConflict
		}
		used, err := hasActiveLeases(ctx, builder.Eq{"pool_id": id})
		if err != nil {
			return err
		}
		if used {
			return ErrInUse
		}
		n, err := db.GetEngine(ctx).ID(id).Where("revision = ?", revision).Delete(new(Pool))
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrConflict
		}
		return nil
	})
}
