// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"context"
	"uuid"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/modules/lfs"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

func init() {
	// Charge the first live reference to an OID per owner, including after transfers.
	quota.RegisterInventory("lfs_bytes", func(ctx context.Context, ownerID int64) ([]quota.InventoryItem, error) {
		first := builder.Select("MIN(lfs_meta_object.id)").From("lfs_meta_object").
			InnerJoin("repository", "repository.id = lfs_meta_object.repository_id").
			Where(builder.Eq{"repository.owner_id": ownerID}).GroupBy("lfs_meta_object.oid")
		var items []quota.InventoryItem
		err := db.GetEngine(ctx).Table("lfs_meta_object").Select("repository_id AS repo_id, SUM(size) AS amount").
			In("id", first).GroupBy("repository_id").Find(&items)
		return items, err
	})
}

func ownerReferencesOID(ctx context.Context, ownerID int64, oid string) (bool, error) {
	return db.GetEngine(ctx).Where("oid = ?", oid).
		In("repository_id", builder.Select("id").From("repository").Where(builder.Eq{"owner_id": ownerID})).
		Exist(new(LFSMetaObject))
}

// StoreLFSObject reserves the new owner's share while an upload or mirror
// writes verified bytes. Sharing an OID must never skip the content proof.
func StoreLFSObject(ctx context.Context, ownerID, repoID int64, p lfs.Pointer, store func() error) error {
	if !p.IsValid() {
		return util.ErrInvalidArgument
	}
	linked, err := ownerReferencesOID(ctx, ownerID, p.Oid)
	if err != nil {
		return err
	}
	event := quota.Event{Key: "lfs:" + uuid.New().String(), OwnerID: ownerID, RepoID: repoID, Resource: "lfs_bytes", Source: "lfs:upload"}
	if !linked {
		if err := quota.CheckItem(ctx, ownerID, "lfs_bytes", p.Size); err != nil {
			return err
		}
		event.Amount = p.Size
	}
	return quota.WithUpload(ctx, event, store, func(ctx context.Context) error {
		_, err := NewLFSMetaObject(ctx, repoID, p)
		return err
	})
}

// During garbage collection only the first two references can matter. Avoid
// re-reading every LFS object owned by this account for each discarded OID.
func unlinkLFSQuota(ctx context.Context, ownerID, repoID int64, oid string) error {
	var refs []LFSMetaObject
	if err := db.GetEngine(ctx).Where("oid = ?", oid).
		In("repository_id", builder.Select("id").From("repository").Where(builder.Eq{"owner_id": ownerID})).
		Asc("id").Limit(2).Find(&refs); err != nil {
		return err
	}
	if len(refs) == 0 || refs[0].RepositoryID != repoID {
		return nil
	}
	event := quota.Event{OwnerID: ownerID, RepoID: repoID, Source: "lfs:unlink", Resource: "lfs_bytes", Amount: -refs[0].Size, At: timeutil.TimeStampNow().AsTime(), ObjectKind: "lfs", ObjectID: refs[0].ID}
	if err := quota.Record(ctx, event); err != nil {
		return err
	}
	if len(refs) > 1 {
		event.RepoID, event.Amount, event.Source = refs[1].RepositoryID, refs[1].Size, "lfs:shared"
		event.ObjectID = refs[1].ID
		return quota.Record(ctx, event)
	}
	return nil
}
