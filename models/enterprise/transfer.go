// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"

	"gitea.dev/models/db"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
)

const (
	TransferPending   = "pending"
	TransferAccepted  = "accepted"
	TransferRejected  = "rejected"
	TransferCancelled = "cancelled"
)

// Transfer records a source administrator's request. Zero on either
// side means the organization is independent on that side of the transfer.
type Transfer struct {
	ID          int64 `xorm:"pk autoincr"`
	OrgID       int64 `xorm:"INDEX(org_state) NOT NULL"`
	FromID      int64 `xorm:"INDEX NOT NULL"`
	ToID        int64 `xorm:"INDEX NOT NULL"`
	RequestedBy int64 `xorm:"NOT NULL"`
	DecidedBy   int64
	Status      string `xorm:"INDEX(org_state) VARCHAR(16) NOT NULL"`
	// Pending requests share an organization key. Completed decisions have unique history keys.
	RequestKey  string             `xorm:"UNIQUE VARCHAR(48) NOT NULL"`
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated"`
}

func (Transfer) TableName() string { return "enterprise_transfer" }

func init() {
	db.RegisterModel(new(Transfer))
}

func GetTransfer(ctx context.Context, id int64) (*Transfer, error) {
	t, ok, err := db.GetByID[Transfer](ctx, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, util.ErrNotExist
	}
	return t, nil
}

func ListTransfers(ctx context.Context, enterpriseID int64) ([]*Transfer, error) {
	if enterpriseID <= 0 {
		return nil, util.ErrInvalidArgument
	}
	var transfers []*Transfer
	err := db.GetEngine(ctx).Where("from_id = ? OR to_id = ?", enterpriseID, enterpriseID).
		Desc("id").Find(&transfers)
	return transfers, err
}

func ListOrgTransfers(ctx context.Context, orgID int64) ([]*Transfer, error) {
	var transfers []*Transfer
	err := db.GetEngine(ctx).Where("org_id = ?", orgID).Desc("id").Find(&transfers)
	return transfers, err
}
