// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"errors"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

// Legacy v3 artifacts may be gzip compressed, and old records may have
// only a logical size. Prefer bytes actually written to object storage.
const artifactSizeSQL = "CASE WHEN file_compressed_size > 0 THEN file_compressed_size ELSE file_size END"

func init() {
	quota.RegisterInventory("artifact_bytes", actionInventory("action_artifact", artifactSizeSQL, builder.Eq{"status": ArtifactStatusUploadConfirmed}))
	quota.RegisterInventory("log_bytes", actionInventory("action_task", "log_size", builder.Eq{"log_expired": false}))
}

func artifactStorage(art *ActionArtifact) int64 {
	if art.Status != ArtifactStatusUploadConfirmed {
		return 0
	}
	if art.FileCompressedSize > 0 {
		return art.FileCompressedSize
	}
	return art.FileSize
}

// An unconfirmed chunk has no permanent path yet. Charge the difference
// on confirmation, including retries and replacements of the same artifact.
func updateArtifactStorage(ctx context.Context, art *ActionArtifact, cols []string) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		repoID := art.RepoID
		if repoID == 0 {
			before, found, err := db.GetByID[ActionArtifact](ctx, art.ID)
			if err != nil {
				return err
			}
			if !found {
				return util.ErrNotExist
			}
			repoID = before.RepoID
		}
		ownerID, err := quota.LockRepositoryInventory(ctx, repoID)
		if err != nil {
			return err
		}
		before, found, err := db.GetByID[ActionArtifact](ctx, art.ID)
		if err != nil {
			return err
		}
		if !found || before.RepoID != repoID {
			return util.ErrNotExist
		}
		if _, err := db.GetEngine(ctx).ID(art.ID).Cols(cols...).Update(art); err != nil {
			return err
		}
		after, found, err := db.GetByID[ActionArtifact](ctx, art.ID)
		if err != nil || !found {
			return err
		}
		delta := artifactStorage(after) - artifactStorage(before)
		if delta > 0 {
			if err := checkArtifactItem(ctx, ownerID, after); err != nil {
				return err
			}
		}
		if delta == 0 {
			return nil
		}
		return quota.Consume(ctx, quota.Event{
			OwnerID: ownerID, RepoID: before.RepoID, RunnerID: before.RunnerID,
			ObjectKind: "artifact", ObjectID: before.ID,
			Resource: "artifact_bytes", Source: "actions:artifact", Amount: delta,
		})
	})
}

// In the v3 protocol a single named artifact spans multiple file records.
// Their combined stored size must fit even if each file passes in isolation.
func checkArtifactItem(ctx context.Context, ownerID int64, art *ActionArtifact) error {
	limit, _, err := quota.ItemPolicy(ctx, ownerID, "artifact_bytes")
	if err != nil || limit == 0 {
		return err
	}
	var size int64
	_, err = db.GetEngine(ctx).Table("action_artifact").Select("COALESCE(SUM(" + artifactSizeSQL + "),0)").
		Where(builder.Eq{"repo_id": art.RepoID, "run_id": art.RunID, "run_attempt_id": art.RunAttemptID, "artifact_name": art.ArtifactName, "status": ArtifactStatusUploadConfirmed}).Get(&size)
	if err != nil {
		return err
	}
	if size > limit {
		return quota.CheckItem(ctx, ownerID, "artifact_bytes", size)
	}
	return nil
}

// The selector targets a single artifact or the files in a single run.
// Restrict cleanup to those rows so expiring a batch never scans the entire
// owner's historical artifact set for each file.
func releaseArtifactStorage(ctx context.Context, status ArtifactStatus, cond builder.Cond) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		var repoID int64
		ok, err := db.GetEngine(ctx).Table("action_artifact").Select("repo_id").Where(cond).Get(&repoID)
		if err != nil || !ok {
			return err
		}
		ownerID, err := quota.LockRepositoryInventory(ctx, repoID)
		if err != nil && !errors.Is(err, util.ErrNotExist) {
			return err
		}
		cond = cond.And(builder.Eq{"repo_id": repoID})
		var result struct{ ID, Amount, RunnerID int64 }
		if _, err := db.GetEngine(ctx).Table("action_artifact").Select("COALESCE(MIN(id),0) AS id, COALESCE(MIN(runner_id),0) AS runner_id, COALESCE(SUM(" + artifactSizeSQL + "),0) AS amount").Where(cond).Get(&result); err != nil {
			return err
		}
		n, err := db.GetEngine(ctx).Where(cond).Cols("status").Update(&ActionArtifact{Status: status})
		if err != nil || n == 0 || ownerID == 0 || result.Amount <= 0 {
			return err
		}
		source := "actions:artifact-delete"
		if status == ArtifactStatusExpired {
			source = "actions:artifact-expire"
		}
		event := quota.Event{OwnerID: ownerID, RepoID: repoID, Source: source, Resource: "artifact_bytes", Amount: -result.Amount}
		if n == 1 {
			event.ObjectKind, event.ObjectID, event.RunnerID = "artifact", result.ID, result.RunnerID
		}
		return quota.Record(ctx, event)
	})
}

// ExpireTaskLog atomically releases the bytes previously charged for this
// task. A retried cleanup never subtracts another task's storage.
func ExpireTaskLog(ctx context.Context, task *ActionTask) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		ownerID, err := quota.LockRepositoryInventory(ctx, task.RepoID)
		if err != nil {
			return err
		}
		var previous ActionTask
		ok, err := db.GetEngine(ctx).ID(task.ID).Cols("log_size", "log_expired").Get(&previous)
		if err != nil || !ok || previous.LogExpired {
			return err
		}
		task.LogIndexes = nil
		task.LogExpired = true
		if err := UpdateTask(ctx, task, "log_indexes", "log_expired"); err != nil {
			return err
		}
		return quota.Record(ctx, quota.Event{OwnerID: ownerID, RepoID: task.RepoID, TaskID: task.ID, RunnerID: task.RunnerID, Attempt: task.Attempt, ObjectKind: "task", ObjectID: task.ID, Resource: "log_bytes", Source: "actions:log-expire", Amount: -previous.LogSize})
	})
}

func actionInventory(table, column string, condition builder.Cond) quota.InventoryReader {
	return func(ctx context.Context, ownerID int64) ([]quota.InventoryItem, error) {
		var items []quota.InventoryItem
		err := db.GetEngine(ctx).Table(table).Select("repo_id, SUM("+column+") AS amount").
			In("repo_id", builder.Select("id").From("repository").Where(builder.Eq{"owner_id": ownerID})).
			And(condition).GroupBy("repo_id").Find(&items)
		return items, err
	}
}
