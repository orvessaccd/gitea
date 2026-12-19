// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"

	runnerv1 "gitea.dev/actionslib/runner/v1"
	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	actions_module "gitea.dev/modules/actions"
	"gitea.dev/modules/util"
)

// AppendTaskLog commits the DBFS bytes, storage charge and acknowledgement
// together. Archiving the file in object storage happens after commit.
func AppendTaskLog(ctx context.Context, task *actions_model.ActionTask, rows []*runnerv1.LogRow) error {
	next := *task
	err := db.WithTx(ctx, func(ctx context.Context) error {
		ownerID, err := quota.LockRepositoryInventory(ctx, task.RepoID)
		if err != nil {
			return err
		}
		var prev actions_model.ActionTask
		ok, err := db.GetEngine(ctx).ID(task.ID).Cols("log_length", "log_size", "log_in_storage", "log_expired").Get(&prev)
		if err != nil {
			return err
		}
		if !ok || prev.LogExpired || prev.LogInStorage || prev.LogLength != task.LogLength || prev.LogSize != task.LogSize {
			return util.ErrAlreadyExist
		}
		ns, err := actions_module.WriteLogs(ctx, task.LogFilename, task.LogSize, rows)
		if err != nil {
			return err
		}
		next.LogLength += int64(len(rows))
		for _, n := range ns {
			next.LogIndexes = append(next.LogIndexes, next.LogSize)
			next.LogSize += int64(n)
		}
		if next.LogSize > task.LogSize {
			if err := quota.Consume(ctx, quota.Event{
				OwnerID: ownerID, RepoID: task.RepoID, TaskID: task.ID, RunnerID: task.RunnerID,
				ObjectKind: "task", ObjectID: task.ID, Attempt: task.Attempt,
				Resource: "log_bytes", Source: "actions:log", Amount: next.LogSize - task.LogSize,
			}); err != nil {
				return err
			}
		}
		return actions_model.UpdateTask(ctx, &next, "log_indexes", "log_length", "log_size")
	})
	if err == nil {
		*task = next
	}
	return err
}
