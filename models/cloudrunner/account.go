// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"gitea.dev/models/db"
	"gitea.dev/modules/secret"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
	"xorm.io/xorm"
)

var (
	ErrConflict    = errors.New("cloud runner record changed since it was loaded")
	ErrInUse       = errors.New("cloud runner configuration is still in use")
	ErrUnavailable = errors.New("cloud runner pool is disabled, full or outside budget")
	ErrCredentials = errors.New("cloud runner credentials are unavailable")
)

var accountColumns = []string{"id", "name", "provider", "enabled", "revision", "created_unix", "updated_unix"}

func unixNow() int64 { return int64(timeutil.TimeStampNow()) }

func pageBounds(page, size int, allowAll bool) (limit, offset int, err error) {
	if allowAll && size == -1 {
		return 0, 0, nil
	}
	if page < 0 || size < 0 {
		return 0, 0, util.ErrInvalidArgument
	}
	if page == 0 {
		page = 1
	}
	if size == 0 {
		size = 30
	}
	size = min(size, 200)
	if page-1 > math.MaxInt/size {
		return 0, 0, util.ErrInvalidArgument
	}
	return size, (page - 1) * size, nil
}

func validName(name string) bool {
	return name != "" && utf8.ValidString(name) && utf8.RuneCountInString(name) <= 100 && strings.IndexFunc(name, unicode.IsControl) < 0
}

func validKey(value string) bool {
	return value != "" && len(value) <= 4096 && strings.IndexFunc(value, func(r rune) bool { return r < 33 || r > 126 }) < 0
}

// All configuration mutations and lease admissions acquire account rows in
// ascending order, then the pool. A no-op write is portable to SQLite too.
func lockAccounts(ctx context.Context, ids ...int64) error {
	if !db.InTransaction(ctx) {
		return util.ErrInvalidArgument
	}
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		if id <= 0 {
			return util.ErrInvalidArgument
		}
		if _, err := db.Exec(ctx, "UPDATE cloud_runner_account SET revision = revision WHERE id = ?", id); err != nil {
			return err
		}
	}
	return nil
}

// An enclosing job or admin transaction can take a MySQL repeatable-read
// snapshot before it waits for a configuration lock. Admission and deletion
// must inspect the current rows after taking that lock, not the old snapshot.
func currentRead(ctx context.Context, q *xorm.Session) *xorm.Session {
	if db.InTransaction(ctx) && setting.Database.Type.IsMySQL() {
		return q.ForUpdate()
	}
	return q
}

// GetAccount and all list endpoints select only display columns. No secret
// material is attached to a value used by a template, error or audit log.
func GetAccount(ctx context.Context, id int64) (*Account, error) {
	if id <= 0 {
		return nil, util.ErrNotExist
	}
	var account Account
	ok, err := currentRead(ctx, db.GetEngine(ctx).ID(id).Cols(accountColumns...)).Get(&account)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, util.ErrNotExist
	}
	return &account, nil
}

func GetAccountsByIDs(ctx context.Context, ids []int64) (map[int64]*Account, error) {
	out := make(map[int64]*Account, len(ids))
	for chunk := range slices.Chunk(ids, 200) {
		var items []*Account
		if err := db.GetEngine(ctx).In("id", chunk).Cols(accountColumns...).Find(&items); err != nil {
			return nil, err
		}
		for _, a := range items {
			out[a.ID] = a
		}
	}
	return out, nil
}

func ListAccounts(ctx context.Context, page, pageSize int) ([]*Account, int64, error) {
	limit, offset, err := pageBounds(page, pageSize, true)
	if err != nil {
		return nil, 0, err
	}
	var rows []*Account
	q := db.GetEngine(ctx).Cols(accountColumns...).Asc("name", "id")
	if limit > 0 {
		q.Limit(limit, offset)
	}
	total, err := q.FindAndCount(&rows)
	return rows, total, err
}

// GetCredentials is reserved for provider calls. A disabled account must
// still be able to find and release its existing machines.
func GetCredentials(ctx context.Context, id int64) (access, secretKey string, err error) {
	if id <= 0 {
		return "", "", util.ErrNotExist
	}
	var stored Account
	ok, err := db.GetEngine(ctx).ID(id).Cols("encrypted_access", "encrypted_secret").Get(&stored)
	if err != nil {
		return "", "", ErrCredentials
	}
	if !ok {
		return "", "", util.ErrNotExist
	}
	if setting.SecretKey == "" {
		return "", "", ErrCredentials
	}
	access, err = secret.DecryptSecret(setting.SecretKey, stored.EncryptedAccess)
	if err != nil || !validKey(access) {
		return "", "", ErrCredentials
	}
	secretKey, err = secret.DecryptSecret(setting.SecretKey, stored.EncryptedSecret)
	if err != nil || !validKey(secretKey) {
		return "", "", ErrCredentials
	}
	return access, secretKey, nil
}

func accountReferenced(ctx context.Context, id int64) (bool, error) {
	return currentRead(ctx, db.GetEngine(ctx).Where("account_id = ?", id).Cols("id")).Get(new(Pool))
}

func SaveAccount(ctx context.Context, account *Account, access, secretKey string) error {
	if account == nil {
		return util.ErrInvalidArgument
	}
	next := *account
	account.EncryptedAccess, account.EncryptedSecret = "", ""
	next.EncryptedAccess, next.EncryptedSecret = "", ""
	next.Name = strings.TrimSpace(next.Name)
	if !validName(next.Name) || next.ID < 0 || (next.ID == 0 && next.Revision != 0) {
		return util.NewInvalidArgumentErrorf("invalid cloud account name or revision")
	}
	if next.Provider != "aliyun" && next.Provider != "tencent" {
		return util.NewInvalidArgumentErrorf("unsupported cloud provider")
	}
	rotate := access != "" || secretKey != ""
	if next.ID == 0 || rotate {
		if !validKey(access) || !validKey(secretKey) {
			return util.NewInvalidArgumentErrorf("supply both cloud credentials or leave both blank when editing")
		}
		if setting.SecretKey == "" {
			return ErrCredentials
		}
		var err error
		if next.EncryptedAccess, err = secret.EncryptSecret(setting.SecretKey, access); err != nil {
			return ErrCredentials
		}
		if next.EncryptedSecret, err = secret.EncryptSecret(setting.SecretKey, secretKey); err != nil {
			return ErrCredentials
		}
	}
	err := db.WithTx(ctx, func(ctx context.Context) error {
		if next.ID != 0 {
			if err := lockAccounts(ctx, next.ID); err != nil {
				return err
			}
			old, err := GetAccount(ctx, next.ID)
			if err != nil {
				return err
			}
			if old.Revision != next.Revision {
				return ErrConflict
			}
			next.CreatedUnix = old.CreatedUnix
			if old.Provider != next.Provider {
				used, err := accountReferenced(ctx, next.ID)
				if err != nil {
					return err
				}
				if used {
					return ErrInUse
				}
				if !rotate {
					return util.NewInvalidArgumentErrorf("provider changes require both new credentials")
				}
			}
			if rotate {
				active, err := hasActiveLeases(ctx, builder.Eq{"account_id": next.ID})
				if err != nil {
					return err
				}
				if active {
					return ErrInUse
				}
			}
		}
		dup, err := db.Exist[Account](ctx, builder.Eq{"name": next.Name}.And(builder.Neq{"id": next.ID}))
		if err != nil {
			return err
		}
		if dup {
			return util.ErrAlreadyExist
		}
		next.UpdatedUnix = unixNow()
		next.Revision++
		if next.ID == 0 {
			next.CreatedUnix = next.UpdatedUnix
			return db.Insert(ctx, &next)
		}
		cols := []string{"name", "provider", "enabled", "revision", "updated_unix"}
		if rotate {
			cols = append(cols, "encrypted_access", "encrypted_secret")
		}
		n, err := db.GetEngine(ctx).ID(next.ID).Where("revision = ?", next.Revision-1).Cols(cols...).Update(&next)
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
	next.EncryptedAccess, next.EncryptedSecret = "", ""
	*account = next
	return nil
}

func SetAccountEnabled(ctx context.Context, id, revision int64, enabled bool) error {
	account, err := GetAccount(ctx, id)
	if err != nil {
		return err
	}
	if account.Revision != revision {
		return ErrConflict
	}
	account.Enabled = enabled
	return SaveAccount(ctx, account, "", "")
}

func DeleteAccount(ctx context.Context, id, revision int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockAccounts(ctx, id); err != nil {
			return err
		}
		account, err := GetAccount(ctx, id)
		if err != nil {
			return err
		}
		if account.Revision != revision {
			return ErrConflict
		}
		used, err := accountReferenced(ctx, id)
		if err != nil {
			return err
		}
		if used {
			return ErrInUse
		}
		active, err := hasActiveLeases(ctx, builder.Eq{"account_id": id})
		if err != nil {
			return err
		}
		if active {
			return ErrInUse
		}
		n, err := db.GetEngine(ctx).ID(id).Where("revision = ?", revision).Delete(new(Account))
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrConflict
		}
		return nil
	})
}
