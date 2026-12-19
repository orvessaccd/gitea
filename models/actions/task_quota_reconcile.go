// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"errors"

	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	"gitea.dev/modules/timeutil"

	"xorm.io/builder"
)

// MoveExecutionQuota is part of repository transfer/deletion. Settle work up to
// the handover against its original account, then admit only still-active slots
// to the new one. A zero destination releases all resources without readmission.
func MoveExecutionQuota(ctx context.Context, repoID, ownerID int64) error {
	if repoID <= 0 || ownerID < 0 {
		return errors.New("invalid Actions quota transfer")
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		var slots []*ActionQuotaSlot
		if err := db.GetEngine(ctx).Where("repo_id = ?", repoID).Asc("id").Find(&slots); err != nil {
			return err
		}
		now := timeutil.TimeStampNow()
		hasWaiting := false
		for _, slot := range slots {
			if slot.OwnerID == ownerID && ownerID > 0 {
				continue
			}
			if slot.Resource == taskResource {
				task, found, err := db.GetByID[ActionTask](ctx, slot.ObjectID)
				if err != nil {
					return err
				}
				if err := slot.finish(ctx, task, now); err != nil {
					return err
				}
				if !found || task.Status.IsDone() {
					continue
				}
				if slot.CloudLeaseID != 0 && ownerID > 0 {
					lease, err := runningCloudLease(ctx, task)
					if err != nil {
						return err
					}
					if lease == nil || lease.ID != slot.CloudLeaseID {
						return errors.New("cloud lease changed during repository transfer")
					}
					if err := quota.CheckCloudCharges(ctx, ownerID, slot.BilledHourlyMicros, lease.EgressGBMicros); err != nil {
						return err
					}
				}
				slot.Accounted = now
			} else if err := slot.release(ctx); err != nil {
				return err
			}
			if ownerID == 0 {
				continue
			}
			slot.ID, slot.OwnerID, slot.EnterpriseID = 0, ownerID, 0
			if err := slot.acquire(ctx, true); err != nil {
				return err
			}
			hasWaiting = hasWaiting || slot.Resource == queueResource
			if slot.Resource == taskResource {
				if err := slot.reserve(ctx); err != nil {
					return err
				}
			}
		}
		if ownerID > 0 {
			// Live task tokens also attribute log and artifact traffic. Keep
			// historical tasks unchanged, and preserve the last heartbeat.
			if _, err := db.GetEngine(ctx).Where("repo_id = ?", repoID).In("status", StatusRunning, StatusCancelling).
				NoAutoTime().Cols("owner_id").Update(&ActionTask{OwnerID: ownerID}); err != nil {
				return err
			}
			if hasWaiting {
				return IncreaseTaskVersion(ctx, ownerID, repoID)
			}
		}
		return nil
	})
}

func (slot *ActionQuotaSlot) finish(ctx context.Context, task *ActionTask, now timeutil.TimeStamp) error {
	through := now
	switch {
	case task == nil:
		through = slot.Accounted
	case task.Stopped > 0:
		through = task.Stopped
	case task.Updated > 0 && task.Updated.AddDuration(taskReportTimeout) < now:
		through = task.Updated
	}
	if task != nil {
		return slot.accountProgress(ctx, task, through, true)
	}
	return slot.settle(ctx, through, true)
}

// DeleteEphemeralRunnerBatch handles the hard deletion used for completed
// ephemeral runners and for a repository's in-flight ephemeral runners.
func DeleteEphemeralRunnerBatch(ctx context.Context, ids *builder.Builder) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		var slots []*ActionQuotaSlot
		e := db.GetEngine(ctx)
		if err := e.Where(builder.Eq{"resource": runnerResource}.And(builder.In("object_id", ids))).
			Asc("owner_id", "enterprise_id", "id").Find(&slots); err != nil {
			return err
		}
		if _, err := e.Exec(builder.Delete(builder.In("id", ids)).From("`action_runner`")); err != nil {
			return err
		}
		for _, slot := range slots {
			if err := slot.release(ctx); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReconcileExecutionQuota adopts live objects created before metering was
// enabled and releases slots orphaned by bulk cleanup. Completed historical
// jobs must never be billed retroactively.
func ReconcileExecutionQuota(ctx context.Context) error {
	runnerGroups := builder.Select("ref_id").From("enterprise_action").Where(builder.Eq{"kind": enterprise.ActionRunnerGroup})
	scopedRunner := builder.Or(builder.Gt{"owner_id": 0}, builder.Gt{"repo_id": 0}, builder.In("group_id", runnerGroups))
	liveRunner := builder.Or(builder.IsNull{"deleted"}, builder.Eq{"deleted": 0}).And(scopedRunner)
	if err := reconcileSlots(ctx, runnerResource, "action_runner", liveRunner, func(ctx context.Context, runner *ActionRunner) error {
		return registerRunnerQuota(ctx, runner, false)
	}); err != nil {
		return err
	}
	waiting := builder.Eq{"status": StatusWaiting, "task_id": 0, "is_reusable_caller": false}
	if err := reconcileSlots(ctx, queueResource, "action_run_job", waiting, func(ctx context.Context, job *ActionRunJob) error {
		return queueJob(ctx, job, false)
	}); err != nil {
		return err
	}
	running := builder.In("status", StatusRunning, StatusCancelling)
	return reconcileSlots(ctx, taskResource, "action_task", running, func(ctx context.Context, task *ActionTask) error {
		job, err := GetRunJobByRepoAndID(ctx, task.RepoID, task.JobID)
		if err != nil {
			return err
		}
		if err := job.LoadRun(ctx); err != nil {
			return err
		}
		if err := job.Run.LoadRepo(ctx); err != nil {
			return err
		}
		runner, _, err := db.GetByID[ActionRunner](ctx, task.RunnerID)
		if err != nil {
			return err
		}
		lease, err := runningCloudLease(ctx, task)
		if err != nil {
			return err
		}
		return acquireTaskQuota(ctx, task, job, runner, lease, false)
	})
}

// Scan only differences, then recheck each inside its transaction so a normal
// task transition between batch reads cannot be mistaken for a missing slot.
func reconcileSlots[T any](ctx context.Context, resource, table string, live builder.Cond, restore func(context.Context, *T) error) error {
	kind := builder.Eq{"resource": resource}
	orphan := kind.And(builder.NotIn("object_id", builder.Select("id").From(table).Where(live)))
	if err := db.Iterate(ctx, orphan, func(ctx context.Context, candidate *ActionQuotaSlot) error {
		return db.WithTx(ctx, func(ctx context.Context) error {
			slot, exists, err := db.Get[ActionQuotaSlot](ctx, builder.Eq{"id": candidate.ID}.And(orphan))
			if err != nil || !exists {
				return err
			}
			if resource != taskResource {
				return slot.release(ctx)
			}
			task, _, err := db.GetByID[ActionTask](ctx, slot.ObjectID)
			if err != nil {
				return err
			}
			return slot.finish(ctx, task, timeutil.TimeStampNow())
		})
	}); err != nil {
		return err
	}

	missing := live.And(builder.NotIn("id", builder.Select("object_id").From("action_quota_slot").Where(kind)))
	var lastID int64
	for {
		var ids []int64
		err := db.GetEngine(ctx).Table(new(T)).Where(missing).And("id > ?", lastID).Cols("id").Asc("id").Limit(200).Find(&ids)
		if err != nil || len(ids) == 0 {
			return err
		}
		for _, id := range ids {
			if err := db.WithTx(ctx, func(ctx context.Context) error {
				item, exists, err := db.Get[T](ctx, builder.Eq{"id": id}.And(missing))
				if err != nil || !exists {
					return err
				}
				return restore(ctx, item)
			}); err != nil {
				return err
			}
			lastID = id
		}
	}
}
