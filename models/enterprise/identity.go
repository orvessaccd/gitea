// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"

	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/db"
	"gitea.dev/modules/timeutil"

	"xorm.io/builder"
)

// Identity is a reconciliation snapshot. A snapshot is never a login or a grant.
type Identity struct {
	EnterpriseID int64 `xorm:"pk"`
	UserID       int64 `xorm:"pk"`
	SourceID     int64
	Linked       bool
	SyncedUnix   timeutil.TimeStamp
}

func (Identity) TableName() string { return "enterprise_identity" }

func init() {
	db.RegisterModel(new(Identity))
}

func activeIdentityCond(sourceID int64) builder.Cond {
	return builder.And(
		builder.Eq{"login_source_id": sourceID},
		builder.In("login_source_id", builder.Select("id").From("login_source").Where(builder.Eq{"type": auth_model.OAuth2, "is_active": true})),
		builder.In("user_id", builder.Select("id").From("`user`").Where(builder.Eq{"is_active": true, "prohibit_login": false})),
	)
}

func HasActiveIdentity(ctx context.Context, sourceID, userID int64) (bool, error) {
	if sourceID <= 0 || userID <= 0 {
		return false, nil
	}
	return db.GetEngine(ctx).Table("external_login_user").Where(activeIdentityCond(sourceID)).And("user_id = ?", userID).Exist()
}

func DeleteMemberIdentity(ctx context.Context, enterpriseID, userID int64) error {
	_, err := db.GetEngine(ctx).Where("enterprise_id = ? AND user_id = ?", enterpriseID, userID).Delete(new(Identity))
	return err
}

// SyncIdentitySnapshot refreshes only this enterprise's current members, under the enterprise lock.
func SyncIdentitySnapshot(ctx context.Context, enterpriseID, sourceID int64) (int, int, error) {
	_, err := db.GetEngine(ctx).Where("enterprise_id = ?", enterpriseID).Delete(new(Identity))
	if err != nil || sourceID == 0 {
		return 0, 0, err
	}
	cond := builder.Eq{"enterprise_id": enterpriseID}
	members, err := db.FindIDs(ctx, "enterprise_member", "user_id", cond)
	if err != nil || len(members) == 0 {
		return 0, 0, err
	}
	linkedIDs, err := db.FindIDs(ctx, "external_login_user", "user_id", builder.And(
		activeIdentityCond(sourceID),
		builder.In("user_id", builder.Select("user_id").From("enterprise_member").Where(cond)),
	))
	if err != nil {
		return 0, 0, err
	}
	linked := make(map[int64]bool, len(linkedIDs))
	for _, id := range linkedIDs {
		linked[id] = true
	}
	synced := timeutil.TimeStampNow()
	batchSize := db.MaxBatchInsertSize(new(Identity))
	rows := make([]Identity, 0, min(batchSize, len(members)))
	for i, id := range members {
		rows = append(rows, Identity{EnterpriseID: enterpriseID, UserID: id, SourceID: sourceID, Linked: linked[id], SyncedUnix: synced})
		if len(rows) == batchSize || i == len(members)-1 {
			if _, err = db.GetEngine(ctx).Insert(&rows); err != nil {
				return 0, 0, err
			}
			rows = rows[:0]
		}
	}
	return len(members), len(linked), nil
}

func IdentitySummary(ctx context.Context, enterpriseID int64) (total, linked int64, synced timeutil.TimeStamp, err error) {
	total, err = db.GetEngine(ctx).Where("enterprise_id = ?", enterpriseID).Count(new(Member))
	if err != nil || total == 0 {
		return total, 0, 0, err
	}
	linked, err = db.GetEngine(ctx).Where("enterprise_id = ? AND linked = ?", enterpriseID, true).Count(new(Identity))
	if err != nil {
		return total, 0, 0, err
	}
	var row Identity
	_, err = db.GetEngine(ctx).Where("enterprise_id = ?", enterpriseID).Get(&row)
	return total, linked, row.SyncedUnix, err
}

// Include newly added members until their first successful reconciliation.
func UnlinkedMemberIDs(ctx context.Context, enterpriseID int64, page db.ListOptions) ([]int64, error) {
	linked := builder.Select("user_id").From("enterprise_identity").
		Where(builder.Eq{"enterprise_id": enterpriseID, "linked": true})
	sess := db.GetEngine(ctx).Table("enterprise_member").Cols("user_id").
		Where("enterprise_id = ?", enterpriseID).NotIn("user_id", linked).Asc("user_id")
	db.SetSessionPagination(sess, &page)
	var ids []int64
	err := sess.Find(&ids)
	return ids, err
}
