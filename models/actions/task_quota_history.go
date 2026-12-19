// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/modules/timeutil"

	"xorm.io/builder"
)

// ActionQuotaHistory is a single durable checkpoint. Its upper bounds are
// fixed on first startup before scheduling any current work.
type ActionQuotaHistory struct {
	ID           int64 `xorm:"pk"`
	CutoffUnix   int64
	MaxTaskID    int64
	LastTaskID   int64
	Imported     int64
	Skipped      int64
	FinishedUnix int64
}

func init() {
	db.RegisterModel(new(ActionQuotaHistory))
}

// InitExecutionHistory takes a cheap, immutable snapshot of the upgrade
// boundary. An empty installation stays complete even after its first task.
func InitExecutionHistory(ctx context.Context) error {
	if exists, err := db.ExistByID[ActionQuotaHistory](ctx, 1); err != nil || exists {
		return err
	}
	state := &ActionQuotaHistory{ID: 1, CutoffUnix: int64(timeutil.TimeStampNow())}
	var last ActionTask
	has, err := db.GetEngine(ctx).Cols("id").Desc("id").Get(&last)
	if err != nil {
		return err
	}
	if has {
		state.MaxTaskID = last.ID
	} else {
		state.FinishedUnix = state.CutoffUnix
	}
	if err := db.Insert(ctx, state); err != nil {
		// Another instance may have initialized the same database first.
		if exists, checkErr := db.ExistByID[ActionQuotaHistory](ctx, 1); checkErr == nil && exists {
			return nil
		}
		return err
	}
	return nil
}

// BackfillExecutionHistory imports one bounded page per cron tick. A short
// transaction per task keeps account locks out of the rest of the batch.
func BackfillExecutionHistory(ctx context.Context) error {
	return backfillExecutionBatch(ctx, 200)
}

func backfillExecutionBatch(ctx context.Context, batchSize int) error {
	state, found, err := db.GetByID[ActionQuotaHistory](ctx, 1)
	if err != nil {
		return err
	}
	if !found {
		// Setting a new cutoff from cron could include jobs that ran after startup.
		return errors.New("Actions history cutoff was not initialized at startup")
	}
	if state.FinishedUnix != 0 {
		return nil
	}
	var ids []int64
	if err := db.GetEngine(ctx).Table("action_task").Cols("id").
		Where("id > ? AND id <= ?", state.LastTaskID, state.MaxTaskID).
		Asc("id").Limit(batchSize).Find(&ids); err != nil {
		return err
	}
	if len(ids) == 0 {
		// Retention cleanup may have deleted the high-water task between runs.
		_, err := db.GetEngine(ctx).ID(state.ID).Where("last_task_id = ? AND finished_unix = 0", state.LastTaskID).
			Cols("last_task_id", "finished_unix").Update(&ActionQuotaHistory{LastTaskID: state.MaxTaskID, FinishedUnix: int64(timeutil.TimeStampNow())})
		return err
	}
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		advanced, err := db.WithTx2(ctx, func(ctx context.Context) (bool, error) {
			event, eligible, err := historicalTaskEvent(ctx, id, state.CutoffUnix)
			if err != nil {
				return false, err
			}
			change := &ActionQuotaHistory{LastTaskID: id}
			cols := []string{"last_task_id"}
			if id == state.MaxTaskID || (len(ids) < batchSize && i == len(ids)-1) {
				change.FinishedUnix = int64(timeutil.TimeStampNow())
				cols = append(cols, "finished_unix")
			}
			counter := "skipped"
			if eligible {
				counter = "imported"
			}
			// One server advances the checkpoint. Both its movement and all
			// month slices roll back if any part of the ledger write fails.
			n, err := db.GetEngine(ctx).ID(state.ID).Where("last_task_id = ? AND finished_unix = 0", state.LastTaskID).
				Cols(cols...).Incr(counter).Update(change)
			if err != nil || n == 0 {
				return false, err
			}
			if eligible {
				if err := quota.Record(ctx, event); err != nil {
					return false, err
				}
			}
			return true, nil
		})
		if err != nil || !advanced {
			return err
		}
		state.LastTaskID = id
	}
	return nil
}

func historicalTaskEvent(ctx context.Context, id, cutoff int64) (quota.Event, bool, error) {
	var task struct {
		RepoID, OwnerID, RunnerID, ActorID int64
		Attempt, Started, Stopped          int64
	}
	// Require the original task, job, run, current repository, and runner
	// scope to agree. Never assign a transferred repository's history to the
	// new owner. Both live reservations and prior metering disqualify a task.
	found, err := db.GetEngine(ctx).Table("action_task").Alias("t").
		Select("t.repo_id, t.owner_id, t.runner_id, t.attempt, t.started, t.stopped, CASE WHEN j.run_attempt_id > 0 THEN a.trigger_user_id ELSE r.trigger_user_id END AS actor_id").
		Join("INNER", []string{"action_run_job", "j"}, "j.id = t.job_id AND j.task_id = t.id AND j.repo_id = t.repo_id AND j.owner_id = t.owner_id").
		Join("INNER", []string{"action_run", "r"}, "r.id = j.run_id AND r.repo_id = t.repo_id AND r.owner_id = t.owner_id").
		Join("LEFT", []string{"action_run_attempt", "a"}, "a.id = j.run_attempt_id AND a.run_id = j.run_id AND a.repo_id = j.repo_id AND a.attempt = j.attempt").
		Join("INNER", []string{"repository", "repo"}, "repo.id = t.repo_id AND repo.owner_id = t.owner_id").
		Join("INNER", []string{"user", "u"}, "u.id = t.owner_id").
		Join("INNER", []string{"action_runner", "w"}, "w.id = t.runner_id").
		Where(builder.Eq{"t.id": id, "j.is_reusable_caller": false}).
		And(builder.In("t.status", StatusSuccess, StatusFailure, StatusCancelled)).
		And("t.started > 0 AND t.stopped > t.started AND t.stopped < ?", cutoff).
		And("t.owner_id > 0 AND t.repo_id > 0 AND t.runner_id > 0").
		And("t.status = j.status AND t.attempt = j.attempt AND (j.run_attempt_id = 0 OR a.id IS NOT NULL)").
		And("(COALESCE(j.started, 0) = 0 OR j.started = t.started) AND (COALESCE(j.stopped, 0) = 0 OR j.stopped = t.stopped)").
		And("COALESCE(repo.created_unix, 0) <= t.started AND COALESCE(u.created_unix, 0) <= t.started").
		And("COALESCE(r.created, 0) <= t.started AND COALESCE(t.created, 0) <= t.stopped").
		And("COALESCE(w.created, 0) <= t.started AND (w.deleted IS NULL OR w.deleted = 0 OR w.deleted >= t.stopped)").
		And("((w.owner_id = 0 AND w.repo_id IN (0,t.repo_id)) OR (w.repo_id = 0 AND w.owner_id = t.owner_id))").
		And("NOT EXISTS (SELECT 1 FROM action_quota_slot s WHERE s.resource = ? AND s.object_id = t.id)", taskResource).
		And("NOT EXISTS (SELECT 1 FROM quota_event e WHERE e.task_id = t.id AND e.resource IN (?, ?))", taskResource, "runner_seconds").
		Get(&task)
	if err != nil || !found {
		return quota.Event{}, false, err
	}
	// Legacy rows do not snapshot hosting or the price. The source distinguishes
	// unknown historical rates from free, self-hosted work. The ledger splits
	// [Started,Stopped) using its recorded monthly and ownership boundaries.
	return quota.Event{
		Key: fmt.Sprintf("actions:history:task:%d", id), Source: "actions.historical_import", Resource: "runner_seconds",
		OwnerID: task.OwnerID, RepoID: task.RepoID, RunnerID: task.RunnerID, TaskID: id, ActorID: max(0, task.ActorID),
		ObjectKind: "task", ObjectID: id, Attempt: max(0, task.Attempt),
		Start: time.Unix(task.Started, 0).UTC(), At: time.Unix(task.Stopped, 0).UTC(),
		RawAmount: task.Stopped - task.Started, Amount: 0, MultiplierMilli: 0,
	}, true, nil
}
