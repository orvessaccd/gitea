// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

const (
	queueResource  = "queued"
	taskResource   = "concurrent"
	runnerResource = "runners"
	usageInterval  = 30 * time.Second
)

// ActionQuotaSlot exists only while a job waits, a task runs, or a runner is registered.
// The slot ID distinguishes a fresh claim from a retry of the same event.
type ActionQuotaSlot struct {
	ID                 int64  `xorm:"pk autoincr"`
	Resource           string `xorm:"VARCHAR(32) UNIQUE(subject) NOT NULL"`
	ObjectID           int64  `xorm:"UNIQUE(subject) NOT NULL"`
	RepoID             int64  `xorm:"INDEX"`
	OwnerID            int64
	EnterpriseID       int64
	ActorID            int64
	RunnerID           int64
	Attempt            int64
	RunnerClass        string `xorm:"VARCHAR(16)"`
	MultiplierMilli    int64
	CloudLeaseID       int64
	BilledHourlyMicros int64
	Started, Accounted timeutil.TimeStamp
}

func init() {
	db.RegisterModel(new(ActionQuotaSlot))
}

func quotaSlot(ctx context.Context, resource string, id int64) (*ActionQuotaSlot, error) {
	slot, _, err := db.Get[ActionQuotaSlot](ctx, builder.Eq{"resource": resource, "object_id": id})
	return slot, err
}

func (slot *ActionQuotaSlot) event(amount int64) quota.Event {
	e := quota.Event{
		Key:    fmt.Sprintf("actions:slot:%d:%d", slot.ID, amount),
		Source: "actions." + slot.Resource, Resource: slot.Resource,
		OwnerID: slot.OwnerID, EnterpriseID: slot.EnterpriseID, RepoID: slot.RepoID,
		ActorID: slot.ActorID, RunnerID: slot.RunnerID, Amount: amount,
	}
	if slot.Resource == taskResource {
		e.TaskID = slot.ObjectID
		e.ObjectKind, e.ObjectID = "task", slot.ObjectID
		e.Attempt, e.RunnerClass = slot.Attempt, slot.RunnerClass
	}
	return e
}

func (slot *ActionQuotaSlot) acquire(ctx context.Context, enforce bool) error {
	if err := db.Insert(ctx, slot); err != nil {
		return err
	}
	admit := quota.Record
	if enforce {
		admit = quota.Consume
	}
	err := admit(ctx, slot.event(1))
	if err != nil && !errors.Is(err, quota.ErrExceeded) {
		return err
	}
	// Admission now holds the account lock shared with repository transfer.
	// A transfer that committed while we waited invalidates the original owner.
	if slot.RepoID > 0 {
		current, readErr := quota.RepositoryOwner(ctx, slot.RepoID)
		if readErr != nil {
			return readErr
		}
		if current != slot.OwnerID {
			return errors.New("repository changed owner during Actions quota admission")
		}
	}
	if errors.Is(err, quota.ErrExceeded) {
		// The caller may commit a failed job with an explanation.
		if _, deleteErr := db.DeleteByID[ActionQuotaSlot](ctx, slot.ID); deleteErr != nil {
			return deleteErr
		}
	}
	return err
}

func (slot *ActionQuotaSlot) release(ctx context.Context) error {
	// A concurrent heartbeat or transfer must never allow us to settle a
	// now-outdated interval or to release somebody else's replacement slot.
	affected, err := db.GetEngine(ctx).ID(slot.ID).Where("accounted = ?", slot.Accounted).Delete(new(ActionQuotaSlot))
	if err != nil {
		return err
	}
	if affected == 0 {
		return errors.New("Actions quota slot changed while being released")
	}
	return quota.Record(ctx, slot.event(-1))
}

func releaseQuotaSlot(ctx context.Context, resource string, id int64) error {
	slot, err := quotaSlot(ctx, resource, id)
	if err != nil || slot == nil {
		return err
	}
	return slot.release(ctx)
}

func registerRunnerQuota(ctx context.Context, runner *ActionRunner, enforce bool) error {
	slot := &ActionQuotaSlot{Resource: runnerResource, ObjectID: runner.ID, RunnerID: runner.ID, RepoID: runner.RepoID, OwnerID: runner.OwnerID}
	var err error
	if runner.RepoID > 0 {
		slot.OwnerID, err = quota.RepositoryOwner(ctx, runner.RepoID)
	} else if runner.OwnerID == 0 {
		slot.EnterpriseID, err = enterprise.RunnerEnterpriseID(ctx, runner.GroupID)
	}
	if err != nil || (slot.OwnerID == 0 && slot.EnterpriseID == 0) {
		return err // site runners have no owner account
	}
	return slot.acquire(ctx, enforce)
}

// InsertRunJob handles jobs born ready. Deferred jobs enter the queue via UpdateRunJob.
func InsertRunJob(ctx context.Context, job *ActionRunJob) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.Insert(ctx, job); err != nil {
			return err
		}
		if !job.IsReusableCaller && job.Status.IsWaiting() {
			return queueJob(ctx, job, true)
		}
		return nil
	})
}

func queueJob(ctx context.Context, job *ActionRunJob, enforce bool) error {
	slot, err := quotaSlot(ctx, queueResource, job.ID)
	if err != nil || slot != nil {
		return err
	}
	ownerID, err := quota.RepositoryOwner(ctx, job.RepoID)
	if err != nil {
		return err
	}
	job.OwnerID = ownerID // wake the current owner's runners after a transfer
	slot = &ActionQuotaSlot{Resource: queueResource, ObjectID: job.ID, OwnerID: ownerID, RepoID: job.RepoID}
	err = slot.acquire(ctx, enforce)
	if !errors.Is(err, quota.ErrExceeded) {
		return err
	}

	// A hard queue cap rejects new work. Retrying inside the emitter would spin indefinitely.
	job.Status, job.Stopped = StatusFailure, timeutil.TimeStampNow()
	if _, err := db.GetEngine(ctx).ID(job.ID).Cols("status", "stopped").Update(job); err != nil {
		return err
	}
	message := "The Actions job queue limit was reached. Check queue usage and retry when capacity becomes available."
	if errors.Is(err, quota.ErrSuspended) {
		message = "New Actions jobs are paused by account policy. Contact the account administrator to resume them."
	}
	return UpsertActionRunJobSummary(ctx, job.RepoID, job.RunID, job.RunAttemptID, job.ID, 0, JobSummaryContentTypeMarkdown,
		[]byte(message))
}

func (runner *ActionRunner) quotaRate(ctx context.Context) (selfHosted bool, rate int64, err error) {
	if runner.CloudLeaseID != 0 {
		return false, 1000, nil // cloud time is measured in actual seconds
	}
	enterpriseID, err := enterprise.RunnerEnterpriseID(ctx, runner.GroupID)
	if err != nil {
		return false, 0, err
	}
	selfHosted = runner.OwnerID != 0 || runner.RepoID != 0 || enterpriseID != 0
	rate, err = quota.ResolveRunnerRate(ctx, selfHosted, runner.GroupID, runner.AgentLabels)
	return selfHosted, rate, err
}

// ExecutionQuotaWait is a display hint. It never grants a claim and contains
// no balances, limits, or information about other users of the same pool.
type ExecutionQuotaWait struct {
	Concurrent bool
	Paused     bool
	ResetAt    time.Time
}

func (runner *ActionRunner) ExecutionQuotaWait(ctx context.Context, ownerID int64) (ExecutionQuotaWait, error) {
	if err := quota.Check(ctx, ownerID, taskResource, 1); err != nil {
		if errors.Is(err, quota.ErrSuspended) {
			return ExecutionQuotaWait{Paused: true}, nil
		}
		if errors.Is(err, quota.ErrExceeded) {
			return ExecutionQuotaWait{Concurrent: true}, nil
		}
		return ExecutionQuotaWait{}, err
	}
	var err error
	if runner.CloudLeaseID != 0 {
		lease, found, readErr := db.Get[cloudrunner.Lease](ctx, builder.Eq{
			"id": runner.CloudLeaseID, "runner_id": runner.ID, "state": cloudrunner.StateReady, "owner_id": ownerID,
		})
		if readErr != nil || !found {
			return ExecutionQuotaWait{}, readErr
		}
		err = quota.CheckCloudCharges(ctx, ownerID, lease.BilledHourlyMicros, lease.EgressGBMicros)
	} else {
		err = quota.Check(ctx, ownerID, "runner_seconds", 1)
	}
	if !errors.Is(err, quota.ErrExceeded) {
		return ExecutionQuotaWait{}, err
	}
	_, rate, err := runner.quotaRate(ctx)
	if err != nil || rate == 0 {
		return ExecutionQuotaWait{}, err
	}
	u, err := quota.GetUsage(ctx, quota.Account{OwnerID: ownerID}, "runner_seconds", "")
	return ExecutionQuotaWait{ResetAt: u.ResetAt}, err
}

func acquireTaskQuota(ctx context.Context, task *ActionTask, job *ActionRunJob, runner *ActionRunner, lease *cloudrunner.Lease, enforce bool) error {
	slot := &ActionQuotaSlot{
		Resource: taskResource, ObjectID: task.ID, OwnerID: job.Run.Repo.OwnerID, RepoID: task.RepoID, RunnerID: task.RunnerID,
		ActorID: max(0, job.Run.TriggerUserID), Attempt: max(0, task.Attempt), Started: task.Started, Accounted: task.Started,
	}
	if job.RunAttemptID > 0 && job.Attempt > 1 {
		attempt, err := GetRunAttemptByRepoAndID(ctx, job.RepoID, job.RunAttemptID)
		if err != nil {
			return err
		}
		slot.ActorID = max(0, attempt.TriggerUserID)
	}
	if slot.Started <= 0 {
		slot.Started = timeutil.TimeStampNow()
		slot.Accounted = slot.Started
	}
	if lease != nil {
		slot.CloudLeaseID, slot.BilledHourlyMicros = lease.ID, lease.BilledHourlyMicros
		slot.RunnerClass, slot.MultiplierMilli = "site", 1000
	} else if runner != nil {
		selfHosted, rate, err := runner.quotaRate(ctx)
		if err != nil {
			return err
		}
		slot.RunnerClass = util.Iif(selfHosted, "self", "site")
		slot.MultiplierMilli = rate
	}
	if err := slot.acquire(ctx, enforce); err != nil {
		return err
	}
	if enforce && lease != nil {
		if err := quota.CheckCloudCharges(ctx, slot.OwnerID, slot.BilledHourlyMicros, lease.EgressGBMicros); err != nil {
			return err
		}
	}
	if !enforce && task.Updated >= slot.Accounted.AddDuration(usageInterval) {
		return slot.settle(ctx, min(task.Updated, timeutil.TimeStampNow()), false)
	}
	err := slot.reserve(ctx)
	if !enforce && errors.Is(err, quota.ErrExceeded) {
		return nil // an existing job may finish
	}
	return err
}

func (slot *ActionQuotaSlot) reservationKey() string {
	return fmt.Sprintf("actions:runtime:%d:%d", slot.ID, slot.Accounted)
}

// Difference two cumulative totals so that fractional multipliers do not
// lose a fraction of a second on each heartbeat.
func (slot *ActionQuotaSlot) billedThrough(end timeutil.TimeStamp) int64 {
	return int64(end-slot.Started) * slot.MultiplierMilli / 1000
}

// A cloud lease's hourly price is immutable, including an explicit free
// rate. A nil price keeps the existing site or self-hosted policy.
func (slot *ActionQuotaSlot) runtimeEvent(amount int64) quota.Event {
	e := slot.event(amount)
	e.Key, e.Resource = slot.reservationKey(), "runner_seconds"
	if slot.CloudLeaseID != 0 {
		e.RawAmount, e.MultiplierMilli = amount, 1000
		e.UnitPriceMicros = &slot.BilledHourlyMicros
		e.Source = "actions.cloud"
	} else {
		e.Source = util.Iif(slot.RunnerClass == "self", "actions.self_hosted", "actions.hosted")
	}
	return e
}

func (slot *ActionQuotaSlot) reserve(ctx context.Context) error {
	if slot.MultiplierMilli == 0 {
		return nil
	}
	estimate := slot.billedThrough(slot.Accounted.AddDuration(usageInterval)) - slot.billedThrough(slot.Accounted)
	e := slot.runtimeEvent(max(1, estimate))
	expiry := timeutil.TimeStampNow().AddDuration(2 * taskReportTimeout).AsLocalTime()
	err := quota.Reserve(ctx, e, expiry)
	if errors.Is(err, quota.ErrExceeded) && !errors.Is(err, quota.ErrSuspended) && e.Amount > 1 {
		// The last partial interval is usable even when it cannot cover a full heartbeat.
		usage, readErr := quota.GetUsage(ctx, quota.Account{OwnerID: slot.OwnerID}, e.Resource, "")
		if readErr != nil {
			return readErr
		}
		remaining := usage.Remaining
		if !usage.Hard && usage.SharedRemaining >= 0 {
			// A depleted soft allowance cannot hide the last seconds in a hard enterprise pool.
			remaining = usage.SharedRemaining
		}
		if usage.Hard && remaining == 0 {
			return err
		}
		if remaining > 0 && remaining < e.Amount {
			e = slot.runtimeEvent(remaining)
			err = quota.Reserve(ctx, e, expiry)
		}
		if e.Amount > 1 && errors.Is(err, quota.ErrExceeded) && !errors.Is(err, quota.ErrSuspended) {
			// The cash budget can be tighter than the time allowance.
			return quota.Reserve(ctx, slot.runtimeEvent(1), expiry)
		}
	}
	return err
}

func (slot *ActionQuotaSlot) settle(ctx context.Context, through timeutil.TimeStamp, done bool) error {
	if !done && through < slot.Accounted.AddDuration(usageInterval) {
		return nil
	}
	if done {
		if err := slot.release(ctx); err != nil {
			return err
		}
		if through <= slot.Accounted {
			return quota.Release(ctx, slot.reservationKey())
		}
	} else {
		n, err := db.GetEngine(ctx).ID(slot.ID).Where("accounted = ?", slot.Accounted).Cols("accounted").Update(&ActionQuotaSlot{Accounted: through})
		if err != nil || n == 0 {
			return err
		}
	}

	e := slot.runtimeEvent(slot.billedThrough(through) - slot.billedThrough(slot.Accounted))
	e.Start, e.At = slot.Accounted.AsLocalTime(), through.AsLocalTime()
	e.RawAmount, e.MultiplierMilli = int64(through-slot.Accounted), slot.MultiplierMilli
	if err := quota.Settle(ctx, e.Key, e); err != nil {
		return err
	}
	slot.Accounted = through
	if !done {
		// An admitted job may finish. Record its actual use even if no new interval can be reserved.
		if err := slot.reserve(ctx); err != nil && !errors.Is(err, quota.ErrExceeded) {
			return err
		}
	}
	return nil
}
