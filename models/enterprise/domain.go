// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"

	"gitea.dev/models/db"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

// Unverified challenges do not reserve a hostname or replace a working route.
type DomainChallenge struct {
	EnterpriseID int64  `xorm:"pk"`
	Host         string `xorm:"VARCHAR(253) NOT NULL"`
	Challenge    string `xorm:"VARCHAR(64) NOT NULL"`
	ExpiresUnix  timeutil.TimeStamp
}

func (DomainChallenge) TableName() string { return "enterprise_domain_challenge" }

type Domain struct {
	EnterpriseID int64  `xorm:"pk"`
	Host         string `xorm:"VARCHAR(253) UNIQUE NOT NULL"`
	VerifiedUnix timeutil.TimeStamp
}

func (Domain) TableName() string { return "enterprise_domain" }

func init() {
	db.RegisterModel(new(DomainChallenge))
	db.RegisterModel(new(Domain))
}

func GetVerifiedDomain(ctx context.Context, host string) (*Enterprise, error) {
	return get(ctx, builder.In("id", builder.Select("enterprise_id").From("enterprise_domain").
		Where(builder.Eq{"host": host}).And(builder.Gt{"verified_unix": 0})))
}

func SetDomainChallenge(ctx context.Context, pending *DomainChallenge) error {
	if _, err := db.DeleteByID[DomainChallenge](ctx, pending.EnterpriseID); err != nil {
		return err
	}
	return db.Insert(ctx, pending)
}

// BindVerifiedDomain consumes the exact challenge that was verified, inside the caller's transaction.
func BindVerifiedDomain(ctx context.Context, pending *DomainChallenge) error {
	now := timeutil.TimeStampNow()
	n, err := db.GetEngine(ctx).Where("enterprise_id = ? AND host = ? AND challenge = ? AND expires_unix > ?",
		pending.EnterpriseID, pending.Host, pending.Challenge, now).Delete(new(DomainChallenge))
	if err != nil {
		return err
	}
	if n != 1 {
		return util.ErrNotExist
	}
	if _, err = db.DeleteByID[Domain](ctx, pending.EnterpriseID); err != nil {
		return err
	}
	return db.Insert(ctx, &Domain{EnterpriseID: pending.EnterpriseID, Host: pending.Host, VerifiedUnix: now})
}
