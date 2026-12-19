// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

// StopCloudRunnerTask is the controller's terminal path. Require a matching
// lease even for an interruption, and rely on the model for time enforcement.
func StopCloudRunnerTask(ctx context.Context, leaseID, taskID int64, deadline bool) error {
	if leaseID <= 0 || taskID <= 0 {
		return util.ErrInvalidArgument
	}
	var stopped *actions_model.ActionTask
	err := db.WithTx(ctx, func(ctx context.Context) error {
		lease, err := cloudrunner.GetLease(ctx, leaseID)
		if err != nil {
			return err
		}
		if lease.TaskID != taskID {
			return util.ErrInvalidArgument
		}
		if lease.State != cloudrunner.StateRunning {
			return nil
		}
		task, err := actions_model.GetTaskByID(ctx, taskID)
		if err != nil {
			return err
		}
		if task.JobID != lease.JobID || task.RunnerID != lease.RunnerID || task.RepoID != lease.RepoID {
			return util.ErrInvalidArgument
		}
		if task.Status.IsDone() {
			return nil
		}
		var opts actions_model.FindTaskOptions
		if deadline {
			opts.DeadlineAtOrBefore = timeutil.TimeStampNow()
			if task.DeadlineUnix <= 0 || task.DeadlineUnix > opts.DeadlineAtOrBefore || int64(task.DeadlineUnix) != lease.DeadlineUnix {
				return nil
			}
		}
		if err := stopScannedTask(ctx, task, opts); err != nil {
			return err
		}
		if err := task.LoadJob(ctx); err != nil {
			return err
		}
		if task.Job.Status.IsDone() {
			stopped = task
		}
		return nil
	})
	if err != nil || stopped == nil {
		return err
	}
	archiveStoppedTaskLogs(ctx, stopped)
	notifyAndEmitFinishedJobs(ctx, []*actions_model.ActionRunJob{stopped.Job})
	return nil
}

// FailCloudRunnerJob closes a failed provisioning attempt only if the exact
// job is still unclaimed. Provider diagnostics stay in the operator view.
func FailCloudRunnerJob(ctx context.Context, leaseID, jobID int64) error {
	if leaseID <= 0 || jobID <= 0 {
		return util.ErrInvalidArgument
	}
	var failed *actions_model.ActionRunJob
	err := db.WithTx(ctx, func(ctx context.Context) error {
		lease, err := cloudrunner.GetLease(ctx, leaseID)
		if err != nil {
			return err
		}
		if lease.JobID != jobID {
			return util.ErrInvalidArgument
		}
		if lease.TaskID != 0 || lease.State != cloudrunner.StateReleasing {
			return nil
		}
		waiting := builder.Eq{"repo_id": lease.RepoID, "status": actions_model.StatusWaiting, "task_id": 0, "is_reusable_caller": false}
		job, ok, err := db.Get[actions_model.ActionRunJob](ctx, builder.Eq{"id": jobID}.And(waiting))
		if err != nil || !ok {
			return err
		}
		job.Status, job.Stopped = actions_model.StatusFailure, timeutil.TimeStampNow()
		releasing := builder.Exists(builder.Select("1").From("cloud_runner_lease").Where(builder.Eq{
			"id": leaseID, "state": cloudrunner.StateReleasing, "task_id": 0, "job_id": jobID, "repo_id": lease.RepoID,
		}))
		n, err := actions_model.UpdateRunJob(ctx, job, waiting.And(releasing), "status", "stopped")
		if err != nil || n != 1 {
			return err
		}
		failed = job
		message := "The hosted runner could not start this job. Retry the job or contact the site administrator."
		switch cloudrunner.EgressReason(lease) {
		case cloudrunner.ReasonEgressLimit:
			message = "The hosted runner reached its outbound traffic limit before this job started."
		case cloudrunner.ReasonEgressDenied:
			message = "The hosted runner could not start this job because the available traffic or spending quota was exhausted."
		}
		return actions_model.UpsertActionRunJobSummary(ctx, job.RepoID, job.RunID, job.RunAttemptID, job.ID, 0,
			actions_model.JobSummaryContentTypeMarkdown, []byte(message))
	})
	if err != nil || failed == nil {
		return err
	}
	notifyAndEmitFinishedJobs(ctx, []*actions_model.ActionRunJob{failed})
	return nil
}
