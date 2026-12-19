// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"
	"time"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	packages_model "gitea.dev/models/packages"
	"gitea.dev/models/quota"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/storage"

	"xorm.io/builder"
)

type physicalStore struct {
	kind    string
	enabled bool
	config  *setting.Storage
	store   storage.ObjectStorage
}

// ReconcilePhysical scans only dedicated storage areas, outside a DB transaction.
func ReconcilePhysical(ctx context.Context) error {
	var options struct {
		ScanObjectStorage bool `ini:"SCAN_OBJECT_STORAGE"`
	}
	if _, err := setting.GetCronSettings("quota_physical", &options); err != nil {
		return err
	}
	start := time.Now().UnixNano()
	git := &quota.Physical{Kind: "git", Backend: "local"}
	wiki := &quota.Physical{Kind: "wiki", Backend: "local"}
	if err := scanRepositories(ctx, git, wiki); err != nil {
		return err
	}
	rows := []*quota.Physical{git, wiki}
	for _, source := range []physicalStore{
		{"lfs", setting.LFS.StartServer, setting.LFS.Storage, storage.LFS},
		{"packages", setting.Packages.Enabled, setting.Packages.Storage, storage.Packages},
		{"attachments", setting.Attachment.Enabled, setting.Attachment.Storage, storage.Attachments},
		{"artifacts", setting.Actions.Enabled, setting.Actions.ArtifactStorage, storage.ActionsArtifacts},
		{"logs", setting.Actions.Enabled, setting.Actions.LogStorage, storage.Actions},
		{"avatars", true, setting.Avatar.Storage, storage.Avatars},
		{"repo_avatars", true, setting.RepoAvatar.Storage, storage.RepoAvatars},
	} {
		if err := ctx.Err(); err != nil {
			return err
		}
		rows = append(rows, source.measure(ctx, options.ScanObjectStorage))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := physicalAccounting(ctx, rows); err != nil {
		return err
	}
	if err := quota.SavePhysical(ctx, start, rows); err != nil {
		return err
	}
	failed := 0
	for _, row := range rows {
		if row.State == "unavailable" {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("could not measure %d storage categories", failed)
	}
	return nil
}

func physicalAccounting(ctx context.Context, rows []*quota.Physical) error {
	totals, err := quota.PhysicalLogicalTotals(ctx)
	if err != nil {
		return err
	}
	// Before the first inventory pass an absent gauge may simply be unmeasured.
	measured := builder.Select("owner_id").From("quota_inventory")
	missingRepos, err := db.GetEngine(ctx).Table("repository").Where(builder.NotIn("owner_id", measured)).Exist()
	if err != nil {
		return err
	}
	missingPackages, err := db.GetEngine(ctx).Table("package").Where(builder.NotIn("owner_id", measured)).Exist()
	if err != nil {
		return err
	}
	for _, row := range rows {
		row.LogicalKnown = !missingRepos
		switch row.Kind {
		case "git", "lfs":
			row.LogicalBytes = totals[row.Kind+"_bytes"]
		case "attachments":
			row.LogicalBytes = totals["attachment_bytes"] + totals["release_bytes"]
		case "packages":
			row.LogicalKnown = !missingPackages
			row.LogicalBytes = totals["package_bytes"]
			row.PendingBytes, err = packages_model.GetTotalUnreferencedBlobSize(ctx)
		case "artifacts":
			row.LogicalBytes = totals["artifact_bytes"]
			err = artifactDetails(ctx, row)
		case "logs":
			row.LogicalBytes = totals["log_bytes"]
			row.DatabaseBytes, err = db.GetEngine(ctx).Where(builder.Eq{"log_expired": false, "log_in_storage": false}).
				SumInt(new(actions_model.ActionTask), "log_size")
		default:
			row.LogicalKnown = false
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func artifactDetails(ctx context.Context, row *quota.Physical) error {
	// Only legacy gzip uploads have both original and compressed sizes.
	var compressed struct{ GzipInput, GzipStored int64 }
	_, err := db.GetEngine(ctx).Table("action_artifact").
		Select("COALESCE(SUM(file_size), 0) AS gzip_input, COALESCE(SUM(file_compressed_size), 0) AS gzip_stored").
		Where(builder.Eq{"status": actions_model.ArtifactStatusUploadConfirmed, "content_encoding": actions_model.ContentEncodingV3Gzip}).
		And("file_compressed_size > 0 AND file_size > 0").Get(&compressed)
	if err != nil {
		return err
	}
	row.GzipInput, row.GzipStored = compressed.GzipInput, compressed.GzipStored
	_, err = db.GetEngine(ctx).Table("action_artifact").
		Select("COALESCE(SUM(CASE WHEN file_compressed_size > 0 THEN file_compressed_size ELSE file_size END), 0) AS pending_bytes").
		In("status", actions_model.ArtifactStatusExpired, actions_model.ArtifactStatusPendingDeletion).
		And("storage_path <> ''").Get(&row.PendingBytes)
	return err
}
