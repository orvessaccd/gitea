// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"context"
	"errors"
	"time"

	actions_model "gitea.dev/models/actions"
	cloud_model "gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/modules/globallock"
	"gitea.dev/modules/runnercloud"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	actions_service "gitea.dev/services/actions"

	"golang.org/x/sync/errgroup"
	"xorm.io/builder"
)

type controller struct {
	now      func() time.Time
	provider func(context.Context, *cloud_model.Account) (runnercloud.Provider, error)
}

// Reconcile always drains existing machines, including when new launches are disabled.
func Reconcile(ctx context.Context) error {
	c := controller{now: time.Now, provider: ProviderFor}
	if db.InTransaction(ctx) {
		return errors.New("cloud runner reconciliation requires a non-transactional context")
	}
	_, err := globallock.TryLockAndDo(ctx, "cloud-runner:reconcile", c.reconcile)
	return err
}

func (c controller) reconcile(ctx context.Context) error {
	// Never return provider or database error text to the job scheduler.
	var failed bool
	var cursor int64
	for {
		leases, err := cloud_model.ListActiveLeases(ctx, cursor, 100)
		if err != nil {
			return errors.New("cloud runner leases unavailable")
		}
		if len(leases) == 0 {
			break
		}
		var workers errgroup.Group
		workers.SetLimit(8)
		for _, lease := range leases {
			cursor = lease.ID
			workers.Go(func() error {
				err := c.syncLease(ctx, lease)
				// A concurrent registration, dispatch or completion takes precedence.
				if errors.Is(err, cloud_model.ErrConflict) {
					return nil
				}
				return err
			})
		}
		if workers.Wait() != nil {
			failed = true
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if err := c.schedule(ctx); err != nil || failed {
		return errors.New("cloud runner reconciliation incomplete")
	}
	return nil
}

// retry stores only fixed operation descriptions. Providers may echo signed
// URLs or user data. No failure count can abandon an outstanding deletion.
func (c controller) retry(ctx context.Context, l *cloud_model.Lease, operation string) error {
	l.LastError = operation
	l.Attempts++
	l.NextTryUnix = c.now().Unix() + min(300, int64(10)<<min(l.Attempts-1, 5))
	if err := cloud_model.SaveLease(ctx, l); err != nil {
		return err
	}
	return errors.New(operation)
}

func (c controller) waitingReason(ctx context.Context, l *cloud_model.Lease, account *cloud_model.Account) (string, error) {
	now := c.now().Unix()
	if reason := cloud_model.EgressReason(l); reason != "" {
		return reason, nil
	}
	if !setting.Actions.Enabled || !account.Enabled {
		return "disabled", nil
	}
	if l.State == cloud_model.StateReady {
		if now >= l.ReadyUnix+int64(pickupWindow/time.Second) {
			return "pickup_timeout", nil
		}
	} else if now >= l.RegistrationExpiresUnix {
		if l.InstanceID == "" {
			return "create_failed", nil
		}
		return "registration_timeout", nil
	}
	pool, err := cloud_model.GetPool(ctx, l.PoolID)
	if err != nil {
		return "", err
	}
	if !pool.Enabled {
		return "disabled", nil
	}
	group := cloud_model.GroupName(pool)
	if pool.AccountID != account.ID || (pool.Label != l.Label && group != l.Label) ||
		(l.BillingGroup != "" && group != l.BillingGroup) || (l.Extended && !pool.AllowLong) {
		return "ineligible", nil
	}
	job, err := actions_model.GetRunJobByRepoAndID(ctx, l.RepoID, l.JobID)
	if err != nil {
		return "", err
	}
	enterpriseID, eligible, err := jobScope(ctx, job, l.Label)
	if err != nil {
		return "", err
	}
	if !eligible || job.OwnerID != l.OwnerID || enterpriseID != l.EnterpriseID {
		return "ineligible", nil
	}
	if l.Extended {
		if ok, err := cloud_model.IsExtended(ctx, l.OwnerID, l.EnterpriseID); err != nil || !ok {
			return "ineligible", err
		}
	}
	return "", nil
}

func (c controller) checkTask(ctx context.Context, l *cloud_model.Lease) error {
	task := new(actions_model.ActionTask)
	found, err := db.GetEngine(ctx).ID(l.TaskID).Cols("job_id", "runner_id", "repo_id", "status", "updated").Get(task)
	if err != nil {
		return err
	}
	if !found || task.JobID != l.JobID || task.RunnerID != l.RunnerID || task.RepoID != l.RepoID {
		return c.markReleasing(ctx, l, cloud_model.ReasonLost)
	}
	if task.Status.IsDone() {
		return c.markReleasing(ctx, l, cloud_model.ReasonCompleted)
	}
	// A repository deletion can remove the job while the task cleanup is
	// still pending. No terminal Actions callback can settle a vanished job.
	hasJob, err := db.Exist[actions_model.ActionRunJob](ctx, builder.Eq{"id": l.JobID, "repo_id": l.RepoID, "task_id": l.TaskID})
	if err != nil {
		return err
	}
	if !hasJob {
		return c.markReleasing(ctx, l, cloud_model.ReasonLost)
	}
	// A network cutoff takes precedence over a coincident runtime deadline.
	// It can never supply evidence for a runtime extension.
	if reason := cloud_model.EgressReason(l); reason != "" {
		return c.stopTask(ctx, l, reason)
	}
	now := c.now()
	timeout := setting.Actions.ZombieTaskTimeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	if now.Unix() >= int64(task.Updated)+int64(timeout/time.Second) {
		return c.stopTask(ctx, l, cloud_model.ReasonLost)
	}
	if l.DeadlineUnix > 0 && now.Unix() >= l.DeadlineUnix {
		return c.stopTask(ctx, l, cloud_model.ReasonTaskTimeout)
	}
	if !setting.Actions.Enabled || now.Unix() >= l.ReservedUntilUnix {
		return c.stopTask(ctx, l, cloud_model.ReasonInterrupted)
	}
	return nil
}

func (c controller) stopTask(ctx context.Context, l *cloud_model.Lease, reason string) error {
	if reason == cloud_model.ReasonLost {
		l.ReleaseReason = reason
		if err := cloud_model.SaveLease(ctx, l); err != nil {
			return err
		}
	}
	if err := actions_service.StopCloudRunnerTask(ctx, l.ID, l.TaskID, reason == cloud_model.ReasonTaskTimeout); err != nil {
		return err
	}
	// Actions owns task settlement and the running -> releasing transition.
	current, err := cloud_model.GetLease(ctx, l.ID)
	if err != nil {
		return err
	}
	if current.State != cloud_model.StateReleasing || current.TaskID != l.TaskID {
		return cloud_model.ErrConflict
	}
	*l = *current
	return nil
}

func (c controller) markReleasing(ctx context.Context, l *cloud_model.Lease, reason string) error {
	l.State, l.ReleaseReason = cloud_model.StateReleasing, reason
	l.RegistrationHash, l.RegistrationExpiresUnix = "", 0
	l.StoppedUnix = c.now().Unix()
	l.NextTryUnix, l.Attempts = 0, 0
	return cloud_model.SaveLease(ctx, l)
}

// WaitingForEgressFinal allows a normally completed guest to freeze container
// egress and deliver the final counter without extending cleanup indefinitely.
func WaitingForEgressFinal(l *cloud_model.Lease, now int64) bool {
	return l != nil && l.State == cloud_model.StateReleasing && l.ReleaseReason == cloud_model.ReasonCompleted &&
		l.RunnerID > 0 && l.EgressLimitBytes > 0 && !l.EgressLimited && !l.EgressDenied &&
		l.EgressFinalUnix == 0 && now < l.StoppedUnix+30
}

func (c controller) syncLease(ctx context.Context, l *cloud_model.Lease) error {
	account, err := cloud_model.GetAccount(ctx, l.AccountID)
	if err != nil || account.Provider != l.Provider {
		return c.retry(ctx, l, "cloud account unavailable")
	}
	switch l.State {
	case cloud_model.StateCreating, cloud_model.StateBooting, cloud_model.StateReady:
		reason, err := c.waitingReason(ctx, l, account)
		if errors.Is(err, util.ErrNotExist) {
			reason = "ineligible"
		} else if err != nil {
			return err
		}
		if reason != "" {
			if err := c.markReleasing(ctx, l, reason); err != nil {
				return err
			}
		}
	case cloud_model.StateRunning:
		if err := c.checkTask(ctx, l); err != nil {
			return err
		}
	case cloud_model.StateReleasing:
	default:
		return nil
	}

	if l.NextTryUnix > c.now().Unix() {
		return nil
	}
	if WaitingForEgressFinal(l, c.now().Unix()) {
		return nil
	}
	localErr := finishLocal(ctx, l)
	provider, err := c.provider(ctx, account)
	if err != nil {
		return c.retry(ctx, l, "cloud credentials unavailable")
	}
	remoteCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	vm, err := lookup(remoteCtx, provider, l)
	if err != nil {
		return c.retry(ctx, l, "instance lookup failed")
	}
	if vm.State == "missing" {
		return c.missing(ctx, l, localErr)
	}
	if vm.ID == "" || vm.Name != l.Name || (l.InstanceID != "" && vm.ID != l.InstanceID) {
		return c.retry(ctx, l, "instance identity mismatch")
	}
	if vm.State == "stopped" && l.State != cloud_model.StateReleasing {
		if err := c.interrupt(ctx, l); err != nil {
			return err
		}
		localErr = finishLocal(ctx, l)
	}
	l.InstanceID, l.LastSeenUnix, l.MissingSinceUnix = vm.ID, c.now().Unix(), 0
	l.NextTryUnix = 0
	switch l.State {
	case cloud_model.StateCreating:
		l.State = cloud_model.StateBooting
	case cloud_model.StateRunning:
		if err := alignRelease(remoteCtx, provider, l, c.now()); err != nil {
			return c.retry(ctx, l, "release timer adjustment failed")
		}
	case cloud_model.StateReleasing:
		// A successful API response only acknowledges a termination request.
		// Keep the lease and the budget until lookup confirms disappearance.
		if err := provider.Terminate(remoteCtx, l.Region, vm.ID, l.Name); err != nil {
			return c.retry(ctx, l, "instance termination unconfirmed")
		}
		if localErr != nil {
			return c.retry(ctx, l, "local runner cleanup incomplete")
		}
		l.NextTryUnix = c.now().Unix() + 15
	}
	l.Attempts = 0
	return cloud_model.SaveLease(ctx, l)
}

func lookup(ctx context.Context, provider runnercloud.Provider, l *cloud_model.Lease) (runnercloud.Instance, error) {
	if l.InstanceID == "" {
		return provider.Find(ctx, l.Region, l.Name, l.Token)
	}
	return provider.Describe(ctx, l.Region, l.InstanceID)
}

func alignRelease(ctx context.Context, provider runnercloud.Provider, l *cloud_model.Lease, now time.Time) error {
	if l.DeadlineUnix <= 0 {
		return nil
	}
	target := time.Unix(l.DeadlineUnix, 0).Add(releaseGrace)
	if target.Unix() == l.ReleaseUnix {
		return nil
	}
	// CVM spot has no provider timer. ECS rejects near-term adjustments.
	// Keep the initial safety timer and enforce short deadlines locally.
	local := (l.Provider == runnercloud.Tencent && !l.Extended) ||
		(l.Provider == runnercloud.Aliyun && target.Sub(now) < 31*time.Minute)
	if !local {
		err := provider.SetRelease(ctx, l.Region, l.InstanceID, l.Name, target)
		if err != nil && !errors.Is(err, runnercloud.ErrUnsupported) {
			return err
		}
	}
	l.ReleaseUnix = target.Unix()
	return nil
}

func (c controller) interrupt(ctx context.Context, l *cloud_model.Lease) error {
	if l.State == cloud_model.StateRunning {
		return c.stopTask(ctx, l, cloud_model.ReasonInterrupted)
	}
	return c.markReleasing(ctx, l, cloud_model.ReasonInterrupted)
}

func finishLocal(ctx context.Context, l *cloud_model.Lease) error {
	if l.State != cloud_model.StateReleasing {
		return nil
	}
	if l.RunnerID > 0 {
		runner, err := actions_model.GetRunnerByID(ctx, l.RunnerID)
		if err != nil && !errors.Is(err, util.ErrNotExist) {
			return err
		}
		if runner != nil && runner.CloudLeaseID == l.ID && runner.Ephemeral {
			if err := actions_model.DeleteEphemeralRunner(ctx, runner.ID); err != nil {
				return err
			}
		}
	}
	if l.TaskID == 0 {
		return actions_service.FailCloudRunnerJob(ctx, l.ID, l.JobID)
	}
	return nil
}

func (c controller) missing(ctx context.Context, l *cloud_model.Lease, localErr error) error {
	now := c.now().Unix()
	// A single empty read is not proof, especially after an ambiguous launch.
	if l.MissingSinceUnix == 0 {
		l.MissingSinceUnix = now
		return cloud_model.SaveLease(ctx, l)
	}
	if l.InstanceID == "" && now < l.CreatedUnix+int64(registerWindow/time.Second) {
		return nil
	}
	if now-l.MissingSinceUnix < 60 {
		return nil
	}
	if l.State != cloud_model.StateReleasing {
		if err := c.interrupt(ctx, l); err != nil {
			return err
		}
		localErr = finishLocal(ctx, l)
	}
	if localErr != nil {
		return c.retry(ctx, l, "local runner cleanup incomplete")
	}
	l.State = cloud_model.StateFailed
	switch l.ReleaseReason {
	case cloud_model.ReasonCompleted, cloud_model.ReasonCancelled, cloud_model.ReasonPlatformTimeout, cloud_model.ReasonTaskTimeout,
		cloud_model.ReasonEgressLimit, cloud_model.ReasonEgressDenied, "ineligible", "disabled":
		l.State = cloud_model.StateReleased
	}
	// Confirmation delays do not add an extra minute to the cost estimate.
	l.ReleasedUnix, l.NextTryUnix, l.Attempts = max(l.CreatedUnix, l.MissingSinceUnix), 0, 0
	return cloud_model.SaveLease(ctx, l)
}
