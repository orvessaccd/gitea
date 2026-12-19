// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package packages

import (
	"context"
	"errors"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

var (
	ErrQuotaTotalSize  = util.ErrorWrap(quota.ErrExceeded, "maximum allowed package storage quota exceeded")
	ErrQuotaTotalCount = util.ErrorWrap(quota.ErrExceeded, "maximum allowed package count exceeded")
)

func init() {
	quota.RegisterInventory("package_count", func(ctx context.Context, ownerID int64) ([]quota.InventoryItem, error) {
		total, err := db.GetEngine(ctx).Table("package_version").
			Join("INNER", "package", "package.id = package_version.package_id").
			Where("package.owner_id = ? AND package_version.is_internal = ?", ownerID, false).Count(new(PackageVersion))
		return []quota.InventoryItem{{Amount: total}}, err
	})
	quota.RegisterInventory("package_bytes", func(ctx context.Context, ownerID int64) ([]quota.InventoryItem, error) {
		total, err := db.GetEngine(ctx).In("id", chargedBlobs(ownerID)).SumInt(new(PackageBlob), "size")
		return []quota.InventoryItem{{Amount: total}}, err
	})
}

// Include staged container layers until cleanup, but not generated package indexes.
// Selecting blob IDs counts a layer shared by multiple versions only once.
func chargedBlobs(ownerID int64, filters ...builder.Cond) *builder.Builder {
	return builder.Select("package_file.blob_id").From("package_file").
		InnerJoin("package_version", "package_version.id = package_file.version_id").
		InnerJoin("package", "package.id = package_version.package_id").
		Where(builder.Eq{"package.owner_id": ownerID}.And(chargedVersion()).And(filters...))
}

func chargedVersion() builder.Cond {
	return builder.Or(builder.Eq{"package_version.is_internal": false}, builder.Eq{"package.type": TypeContainer})
}

func ownerHasBlob(ctx context.Context, ownerID, blobID int64) (bool, error) {
	ids := chargedBlobs(ownerID, builder.Eq{"package_file.blob_id": blobID})
	return db.GetEngine(ctx).ID(blobID).In("id", ids).Exist(new(PackageBlob))
}

// CheckBlobGrowth runs in the transaction which stores the blob and creates
// its first reference. The ledger lock protects this admission until commit.
func CheckBlobGrowth(ctx context.Context, ownerID int64, blob *PackageBlob) error {
	if blob.Size <= 0 {
		return nil
	}
	if err := quota.LockInventory(ctx, ownerID); err != nil {
		return err
	}
	var id int64
	exists, err := db.GetEngine(ctx).Table("package_blob").Select("id").Where("hash_sha256 = ?", blob.HashSHA256).Get(&id)
	if err != nil {
		return err
	}
	if exists {
		charged, err := ownerHasBlob(ctx, ownerID, id)
		if err != nil || charged {
			return err
		}
	}
	err = quota.Check(ctx, ownerID, "package_bytes", blob.Size)
	if errors.Is(err, quota.ErrExceeded) {
		return ErrQuotaTotalSize
	}
	return err
}

func insertVersion(ctx context.Context, v *PackageVersion) error {
	if v.IsInternal {
		return db.Insert(ctx, v)
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		p, found, err := db.GetByID[Package](ctx, v.PackageID)
		if err != nil {
			return err
		}
		if !found {
			return db.Insert(ctx, v)
		}
		if err := quota.LockInventory(ctx, p.OwnerID); err != nil {
			return err
		}
		if err := db.Insert(ctx, v); err != nil {
			return err
		}
		err = quota.Consume(ctx, quota.Event{OwnerID: p.OwnerID, ActorID: max(0, v.CreatorID), Source: "packages:version", Resource: "package_count", Amount: 1, ObjectKind: "package_version", ObjectID: v.ID})
		if errors.Is(err, quota.ErrExceeded) {
			return ErrQuotaTotalCount
		}
		return err
	})
}

func insertFile(ctx context.Context, f *PackageFile, actorID int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		v, err := GetVersionByID(ctx, f.VersionID)
		if err != nil {
			return err
		}
		p, err := GetPackageByID(ctx, v.PackageID)
		if err != nil {
			return err
		}
		if !v.IsInternal || p.Type == TypeContainer {
			if err := quota.LockInventory(ctx, p.OwnerID); err != nil {
				return err
			}
			blob, err := GetBlobByID(ctx, f.BlobID)
			if err != nil {
				return err
			}
			if err := quota.CheckItem(ctx, p.OwnerID, "package_bytes", blob.Size); err != nil {
				if errors.Is(err, quota.ErrExceeded) {
					return ErrQuotaTotalSize
				}
				return err
			}
			used, err := ownerHasBlob(ctx, p.OwnerID, f.BlobID)
			if err != nil {
				return err
			}
			if !used {
				if err := quota.Consume(ctx, quota.Event{OwnerID: p.OwnerID, ActorID: max(0, actorID), Source: "packages:blob", Resource: "package_bytes", Amount: blob.Size, ObjectKind: "package_blob", ObjectID: blob.ID}); err != nil {
					if errors.Is(err, quota.ErrExceeded) {
						return ErrQuotaTotalSize
					}
					return err
				}
			}
		}
		return db.Insert(ctx, f)
	})
}

func deleteFile(ctx context.Context, fileID int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		var ref struct{ OwnerID, BlobID, Size int64 }
		found, err := db.GetEngine(ctx).Table("package_file").Select("package.owner_id, package_file.blob_id, package_blob.size").
			Join("INNER", "package_version", "package_version.id = package_file.version_id").
			Join("INNER", "package", "package.id = package_version.package_id").
			Join("INNER", "package_blob", "package_blob.id = package_file.blob_id").
			Where("package_file.id = ?", fileID).And(chargedVersion()).Get(&ref)
		if err != nil {
			return err
		}
		if found {
			if err := quota.LockInventory(ctx, ref.OwnerID); err != nil {
				return err
			}
		}
		deleted, err := db.GetEngine(ctx).ID(fileID).Delete(new(PackageFile))
		if err != nil || !found || deleted == 0 {
			return err
		}
		used, err := ownerHasBlob(ctx, ref.OwnerID, ref.BlobID)
		if err != nil || used {
			return err
		}
		return quota.Record(ctx, quota.Event{OwnerID: ref.OwnerID, Resource: "package_bytes", Source: "packages:delete", Amount: -ref.Size, ObjectKind: "package_blob", ObjectID: ref.BlobID})
	})
}
