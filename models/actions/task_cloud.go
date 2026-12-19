// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

// Filter a whole page in one query. A cloud runner with a missing or revoked
// lease must never fall back to the site-wide queue.
func cloudJobCondition(runner *ActionRunner) builder.Cond {
	if runner.CloudLeaseID != 0 {
		return builder.In("`action_run_job`.id", builder.Select("job_id").From("cloud_runner_lease").Where(builder.Eq{
			"id": runner.CloudLeaseID, "runner_id": runner.ID, "state": cloudrunner.StateReady, "task_id": 0,
			"egress_limited": false, "egress_denied": false,
		}))
	}
	return builder.NotExists(builder.Select("1").From("cloud_runner_lease").Where(
		builder.Expr("job_id = `action_run_job`.id").And(activeCloudLease())))
}

func activeCloudLease() builder.Cond {
	return builder.NotIn("state", cloudrunner.StateReleased, cloudrunner.StateFailed)
}

// A one-use registration grants access to one precise job. Revalidate the
// repository's current owner, pool and approval after provisioning the VM.
func cloudLeaseForClaim(ctx context.Context, runner *ActionRunner, job *ActionRunJob) (*cloudrunner.Lease, error) {
	if !runner.Ephemeral || runner.OwnerID != 0 || runner.RepoID != 0 || runner.GroupID != 0 ||
		job.RunsOnGroup != "" || len(job.RunsOn) != 1 || job.IsReusableCaller || job.Run.IsAwaitingApproval() {
		return nil, errJobAlreadyClaimed
	}
	lease, ok, err := db.Get[cloudrunner.Lease](ctx, builder.Eq{
		"id": runner.CloudLeaseID, "runner_id": runner.ID, "state": cloudrunner.StateReady, "task_id": 0,
		"job_id": job.ID, "repo_id": job.RepoID, "owner_id": job.Run.Repo.OwnerID,
	})
	if err != nil {
		return nil, err
	}
	if !ok || lease.OwnerID <= 0 || lease.Label == "" || cloudrunner.EgressReason(lease) != "" ||
		lease.BilledHourlyMicros < 0 || lease.EgressGBMicros < 0 || job.Run.OwnerID != lease.OwnerID || job.OwnerID != lease.OwnerID ||
		!strings.EqualFold(job.RunsOn[0], lease.Label) || !runner.matchesRunsOnLabels("", job.RunsOn) {
		return nil, errJobAlreadyClaimed
	}
	var enterpriseID int64
	ent, err := enterprise.GetByOrgID(ctx, lease.OwnerID)
	if err != nil && !errors.Is(err, util.ErrNotExist) {
		return nil, err
	}
	if ent != nil {
		if ent.Suspended {
			return nil, errJobAlreadyClaimed
		}
		enterpriseID = ent.ID
	}
	if lease.EnterpriseID != enterpriseID {
		return nil, errJobAlreadyClaimed
	}

	// Only the public routing fields are needed in the dispatch path.
	poolCond := builder.Eq{"id": lease.PoolID, "account_id": lease.AccountID, "enabled": true}
	if lease.Extended {
		poolCond["allow_long"] = true
	}
	selector := builder.Or(builder.Eq{"label": lease.Label}, builder.Eq{"billing_group": lease.Label})
	if enabled, err := db.Exist[cloudrunner.Pool](ctx, poolCond.And(selector)); err != nil {
		return nil, err
	} else if !enabled {
		return nil, errJobAlreadyClaimed
	}
	if enabled, err := db.Exist[cloudrunner.Account](ctx, builder.Eq{"id": lease.AccountID, "enabled": true, "provider": lease.Provider}); err != nil {
		return nil, err
	} else if !enabled {
		return nil, errJobAlreadyClaimed
	}
	if lease.Extended {
		if approved, err := cloudrunner.IsExtended(ctx, lease.OwnerID, lease.EnterpriseID); err != nil {
			return nil, err
		} else if !approved {
			return nil, errJobAlreadyClaimed
		}
	}
	return lease, nil
}

// A site, workflow or per-item ceiling wins a tie with the platform limit.
// Such a timeout cannot qualify as evidence for a cloud runtime extension.
func setCloudDeadline(task *ActionTask, lease *cloudrunner.Lease, timeoutMinutes string) {
	ceiling := int64(setting.Actions.EndlessTaskTimeout / time.Second)
	if setting.Actions.EndlessTaskTimeout <= 0 {
		ceiling = int64(3 * time.Hour / time.Second)
	}
	ceiling = max(1, ceiling)
	if task.DeadlineUnix > task.Started {
		ceiling = min(ceiling, int64(task.DeadlineUnix-task.Started))
	}
	if minutes, err := strconv.ParseInt(strings.TrimSpace(timeoutMinutes), 10, 64); err == nil && minutes > 0 && minutes <= ceiling/60 {
		ceiling = minutes * 60
	}
	lease.PlatformDeadline = !lease.Extended && ceiling > cloudrunner.DefaultJobSeconds
	if lease.PlatformDeadline {
		ceiling = cloudrunner.DefaultJobSeconds
	}
	task.DeadlineUnix = task.Started.Add(ceiling)
}

func bindCloudTask(ctx context.Context, lease *cloudrunner.Lease, task *ActionTask) error {
	if lease == nil {
		// The successful job UPDATE holds the same row lock as the cloud
		// scheduler's reservation. Check again under that lock in a separate
		// read so MySQL does not acquire locks on a subquery during UPDATE.
		active, err := db.Exist[cloudrunner.Lease](ctx, builder.Eq{"job_id": task.JobID}.And(activeCloudLease()))
		if err != nil {
			return err
		}
		if active {
			return errJobAlreadyClaimed
		}
		return nil
	}
	lease.State, lease.TaskID = cloudrunner.StateRunning, task.ID
	lease.StartedUnix, lease.DeadlineUnix = int64(task.Started), int64(task.DeadlineUnix)
	lease.UpdatedUnix = lease.StartedUnix
	err := cloudrunner.SaveLease(ctx, lease)
	if errors.Is(err, cloudrunner.ErrConflict) {
		return errJobAlreadyClaimed
	}
	return err
}

func runningCloudLease(ctx context.Context, task *ActionTask) (*cloudrunner.Lease, error) {
	lease, _, err := db.Get[cloudrunner.Lease](ctx, builder.Eq{
		"job_id": task.JobID, "runner_id": task.RunnerID, "task_id": task.ID,
		"repo_id": task.RepoID, "state": cloudrunner.StateRunning,
	})
	return lease, err
}

func accountTaskProgress(ctx context.Context, task *ActionTask, through timeutil.TimeStamp, done bool) error {
	slot, err := quotaSlot(ctx, taskResource, task.ID)
	if err != nil {
		return err
	}
	return slot.accountProgress(ctx, task, through, done)
}

func (slot *ActionQuotaSlot) accountProgress(ctx context.Context, task *ActionTask, through timeutil.TimeStamp, done bool) error {
	if slot == nil {
		return nil
	}
	// A delayed cleanup scan must not bill cloud work beyond the enforced
	// wall-clock deadline. Preserve the existing non-cloud meter.
	if slot.CloudLeaseID != 0 && task.DeadlineUnix > 0 {
		through = min(through, task.DeadlineUnix)
	}
	return slot.settle(ctx, through, done)
}

// The controller also enforces egress while the VM is silent. Check during
// reports so a runner cannot finish successfully after enforcement started.
func (slot *ActionQuotaSlot) cloudStopReason(ctx context.Context) (string, error) {
	if slot == nil || slot.CloudLeaseID == 0 {
		return "", nil
	}
	var lease cloudrunner.Lease
	found, err := db.GetEngine(ctx).ID(slot.CloudLeaseID).
		Where("task_id = ? AND runner_id = ? AND state = ?", slot.ObjectID, slot.RunnerID, cloudrunner.StateRunning).
		Cols("egress_limited", "egress_denied", "release_reason").Get(&lease)
	if err != nil {
		return "", err
	}
	if !found {
		return cloudrunner.ReasonInterrupted, nil
	}
	return cloudrunner.EgressReason(&lease), nil
}

func unbindCloudTask(ctx context.Context, task *ActionTask) error {
	lease, err := runningCloudLease(ctx, task)
	if err != nil || lease == nil {
		return err
	}
	// Delivery failed. Keep the authenticated runner tied to the same job
	// while clearing the unsuccessful attempt and its deadline.
	lease.State, lease.TaskID = cloudrunner.StateReady, 0
	lease.StartedUnix, lease.DeadlineUnix, lease.PlatformDeadline = 0, 0, false
	lease.UpdatedUnix = int64(timeutil.TimeStampNow())
	return cloudrunner.SaveLease(ctx, lease)
}

// Persist the terminal disposition before recording extension evidence. The
// controller performs provider calls only after the task transaction commits.
func finishCloudTask(ctx context.Context, task *ActionTask, reason string) error {
	lease, err := runningCloudLease(ctx, task)
	if err != nil || lease == nil {
		return err
	}
	outcome := cloudrunner.ResultIgnored
	egressReason := cloudrunner.EgressReason(lease)
	switch {
	case egressReason != "":
		reason = egressReason
	case task.Status == StatusCancelled || task.Status == StatusSkipped:
		reason = cloudrunner.ReasonCancelled
	case lease.ReleaseReason == cloudrunner.ReasonInterrupted || lease.ReleaseReason == cloudrunner.ReasonLost:
		reason = lease.ReleaseReason
	case reason == cloudrunner.ReasonPlatformTimeout:
		if lease.PlatformDeadline && !lease.Extended && lease.StartedUnix == int64(task.Started) &&
			lease.DeadlineUnix == int64(task.DeadlineUnix) && lease.DeadlineUnix-lease.StartedUnix == cloudrunner.DefaultJobSeconds &&
			int64(task.Stopped) >= lease.DeadlineUnix && task.Status == StatusFailure {
			outcome = cloudrunner.ResultPlatformTimeout
		} else {
			reason = cloudrunner.ReasonTaskTimeout
		}
	case reason == cloudrunner.ReasonCompleted && task.Status == StatusSuccess:
		outcome = cloudrunner.ResultSuccess
	case reason == cloudrunner.ReasonCompleted && task.Status == StatusFailure:
		outcome = cloudrunner.ResultFailure
	}
	lease.State = cloudrunner.StateReleasing
	lease.StoppedUnix, lease.UpdatedUnix = int64(task.Stopped), int64(task.Stopped)
	lease.NextTryUnix, lease.Attempts = 0, 0
	lease.Outcome, lease.ReleaseReason = outcome, reason
	if err := cloudrunner.SaveLease(ctx, lease); err != nil {
		return err
	}
	if err := task.LoadJob(ctx); err != nil {
		return err
	}
	if err := task.Job.LoadRun(ctx); err != nil {
		return err
	}
	return cloudrunner.RecordResult(ctx, cloudrunner.TaskResult{
		Cloud: true, TaskID: task.ID, RepoID: lease.RepoID, OwnerID: lease.OwnerID, EnterpriseID: lease.EnterpriseID,
		WorkflowRepoID: task.Job.Run.WorkflowRepoID,
		RunID:          task.Job.RunID, Attempt: task.Attempt, WorkflowID: task.Job.Run.WorkflowID, JobKey: task.Job.JobID,
		StartedUnix: lease.StartedUnix, StoppedUnix: lease.StoppedUnix, DeadlineUnix: lease.DeadlineUnix, Outcome: outcome,
	})
}
