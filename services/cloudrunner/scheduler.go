// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	actions_model "gitea.dev/models/actions"
	cloud_model "gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	"gitea.dev/models/unit"
	"gitea.dev/modules/runnercloud"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

const (
	registerWindow = 10 * time.Minute
	pickupWindow   = 5 * time.Minute
	releaseGrace   = 2 * time.Minute
	standardLimit  = cloud_model.DefaultJobSeconds * time.Second
)

// Read just the queue selectors before loading a matched job and its authorization.
// The keyset order is the same as CreateTaskForRunner, including legacy attempts.
func queuedJobs(ctx context.Context, attempt, id int64) ([]*actions_model.ActionRunJob, error) {
	var jobs []*actions_model.ActionRunJob
	q := db.GetEngine(ctx).Table("action_run_job").
		Select("action_run_job.id, action_run_job.run_attempt_id, action_run_job.repo_id, action_run_job.runs_on").
		Join("LEFT", "cloud_runner_lease", "cloud_runner_lease.job_id = action_run_job.id").
		Where("cloud_runner_lease.id IS NULL").
		And(builder.Eq{"action_run_job.status": actions_model.StatusWaiting, "action_run_job.task_id": 0,
			"action_run_job.runs_on_group": "", "action_run_job.is_reusable_caller": false,
			"action_run_job.is_matrix_deferred": false, "action_run_job.source_task_id": 0})
	if id > 0 {
		q.And("(action_run_job.run_attempt_id > ? OR (action_run_job.run_attempt_id = ? AND action_run_job.id > ?))", attempt, attempt, id)
	}
	err := q.OrderBy("action_run_job.run_attempt_id, action_run_job.id").Limit(128).Find(&jobs)
	return jobs, err
}

func (c controller) schedule(ctx context.Context) error {
	if !setting.Actions.Enabled {
		return nil
	}
	groups, err := cloud_model.GroupPrices(ctx)
	if err != nil || len(groups) == 0 {
		return err
	}
	if err := CheckEndpoint(); err != nil {
		return err
	}
	routes := make(poolRoutes)
	for i := range groups {
		group := &groups[i]
		routes[poolRoute{group.Group, group.Extended}] = group
		for _, pool := range group.Pools {
			// Resolve a legacy member label on first use, preserving the
			// group's full price while restricting placement to that member.
			key := poolRoute{pool.Label, group.Extended}
			if _, ok := routes[key]; !ok {
				routes[key] = nil
			}
		}
	}
	var attempt, id int64
	var failed bool
	for {
		jobs, err := queuedJobs(ctx, attempt, id)
		if err != nil {
			return err
		}
		if len(jobs) == 0 {
			break
		}
		for _, job := range jobs {
			if err := ctx.Err(); err != nil {
				return err
			}
			attempt, id = job.RunAttemptID, job.ID
			if len(job.RunsOn) != 1 {
				continue
			}
			label := strings.ToLower(job.RunsOn[0])
			if _, ok := routes[poolRoute{label, false}]; !ok {
				continue
			}
			err := c.provision(ctx, job.RepoID, job.ID, label, routes)
			switch {
			case err == nil, errors.Is(err, quota.ErrExceeded), errors.Is(err, quota.ErrSuspended), errors.Is(err, util.ErrAlreadyExist), errors.Is(err, util.ErrNotExist):
			case errors.Is(err, cloud_model.ErrUnavailable), errors.Is(err, cloud_model.ErrConflict):
				// A different job may use a different price or duration.
			default:
				// A provider or configuration error must not block other pools.
				failed = true
				delete(routes, poolRoute{label, false})
			}
		}
	}
	if failed {
		return errors.New("cloud runner provisioning failed")
	}
	return nil
}

func matchJob(job *actions_model.ActionRunJob, label string) bool {
	return job.Status == actions_model.StatusWaiting && job.EffectiveTaskID() == 0 &&
		!job.IsReusableCaller && !job.IsMatrixDeferred && job.RunsOnGroup == "" &&
		len(job.RunsOn) == 1 && cloud_model.ValidateLabel(job.RunsOn[0]) == nil && strings.EqualFold(job.RunsOn[0], label)
}

func jobScope(ctx context.Context, job *actions_model.ActionRunJob, label string) (enterpriseID int64, eligible bool, err error) {
	if !matchJob(job, label) {
		return 0, false, nil
	}
	if err = job.LoadRepo(ctx); err != nil {
		return 0, false, err
	}
	if err = job.LoadRun(ctx); err != nil {
		return 0, false, err
	}
	if job.OwnerID <= 0 || job.OwnerID != job.Repo.OwnerID || job.Run.OwnerID != job.OwnerID ||
		job.Run.LatestAttemptID != job.RunAttemptID || job.Run.IsAwaitingApproval() ||
		job.Run.Status.IsDone() || job.Run.Status.IsCancelling() || !job.Repo.UnitEnabled(ctx, unit.TypeActions) {
		return 0, false, nil
	}
	if job.Run.IsScopedRun {
		active, err := actions_model.EffectiveWorkflowSourceForRepo(ctx, job.Repo, job.Run.WorkflowRepoID)
		if err != nil || !active {
			return 0, false, err
		}
	}
	e, err := enterprise.GetByOrgID(ctx, job.OwnerID)
	if errors.Is(err, util.ErrNotExist) {
		return 0, true, nil
	}
	if err != nil {
		return 0, false, err
	}
	return e.ID, !e.Suspended, nil
}

type poolRoute struct {
	label    string
	extended bool
}

type poolRoutes map[poolRoute]*cloud_model.GroupPrice

func (c controller) provision(ctx context.Context, repoID, jobID int64, label string, routes poolRoutes) error {
	job, err := actions_model.GetRunJobByRepoAndID(ctx, repoID, jobID)
	if err != nil {
		return err
	}
	enterpriseID, eligible, err := jobScope(ctx, job, label)
	if err != nil || !eligible {
		return err
	}
	limit := setting.Actions.EndlessTaskTimeout
	if limit <= 0 {
		limit = 3 * time.Hour
	}
	extended := false
	if _, ok := routes[poolRoute{label, true}]; ok && limit > standardLimit {
		extended, err = cloud_model.IsExtended(ctx, job.OwnerID, enterpriseID)
		if err != nil {
			return err
		}
	}
	if !extended {
		limit = min(limit, standardLimit)
	}
	key := poolRoute{label, extended}
	price := routes[key]
	if price == nil {
		price, err = cloud_model.GetGroupPrice(ctx, label, extended)
		if err != nil {
			return err
		}
		routes[key] = price
	}
	now := c.now()
	rates, err := quota.PricesAt(ctx, now)
	if err != nil {
		return err
	}
	if rates.EgressLimitBytes <= 0 {
		return util.ErrInvalidArgument
	}
	lifetime := limit + registerWindow + pickupWindow + releaseGrace
	token := util.FastCryptoRandomHex(32)
	name := "gitea-ci-" + token
	registration, hash := actions_model.NewCloudRegistrationToken()
	egressToken, egressHash := cloud_model.NewEgressToken()
	// The standard cloud timer starts at creation. Running tasks get a new
	// timer from their actual dispatch deadline, including time for teardown.
	release := now.Add(standardLimit)
	if extended {
		release = now.Add(lifetime - releaseGrace)
	}
	order := cloud_model.Lease{
		JobID: job.ID, RepoID: job.RepoID, OwnerID: job.OwnerID, EnterpriseID: enterpriseID,
		Label: label, BillingGroup: price.Group, Extended: extended,
		Name: name, Token: token, State: cloud_model.StateCreating,
		RegistrationHash: hash, RegistrationExpiresUnix: now.Add(registerWindow).Unix(),
		Currency: "CNY", BilledHourlyMicros: price.HourlyMicros, MultiplierMilli: 1000,
		EgressGBMicros: rates.EgressGBMicros, EgressLimitBytes: rates.EgressLimitBytes,
		EgressTokenHash: egressHash, ReservedUntilUnix: now.Add(lifetime).Unix(),
		CreatedUnix: now.Unix(), UpdatedUnix: now.Unix(), ReleaseUnix: release.Unix(),
	}
	// Only try another provider before the reservation commits. An ambiguous
	// cloud response always goes through recovery by the original token.
	pools := slices.Clone(price.Pools)
	rand.Shuffle(len(pools), func(i, j int) { pools[i], pools[j] = pools[j], pools[i] })
	var unavailable error
	for _, pool := range pools {
		if err := ctx.Err(); err != nil {
			return err
		}
		account, err := cloud_model.GetAccount(ctx, pool.AccountID)
		if errors.Is(err, util.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !account.Enabled || !pool.Enabled || (extended && !pool.AllowLong) {
			continue
		}
		provider, err := c.provider(ctx, account)
		if err != nil {
			unavailable = errors.New("cloud credentials unavailable")
			continue
		}
		payload, err := Bootstrap(setting.AppURL, name, label, pool.JobImage, registration, lifetime,
			EgressControl{Token: egressToken, LimitBytes: order.EgressLimitBytes})
		if err != nil {
			unavailable = errors.New("cloud runner bootstrap unavailable")
			continue
		}
		l := order
		l.PoolID, l.AccountID, l.Provider = pool.ID, account.ID, account.Provider
		l.EgressCostMicros = pool.EgressCostMicros
		l.PublicEgress = pool.BandwidthMbps > 0
		// Reserve re-reads the group price and computes procurement costs
		// (including the entire egress allowance) from the selected pool.
		err = reserveJob(ctx, &l, pool.Revision, account.Revision)
		if errors.Is(err, cloud_model.ErrUnavailable) || errors.Is(err, cloud_model.ErrConflict) {
			continue
		}
		if err != nil {
			return err
		}
		return c.launch(ctx, &l, provider, runnercloud.Launch{
			Spec: SpecFor(pool, extended), Token: token, Name: name, UserData: payload, ReleaseAt: release,
		})
	}
	if unavailable != nil {
		return unavailable
	}
	return cloud_model.ErrUnavailable
}

func (c controller) launch(ctx context.Context, l *cloud_model.Lease, provider runnercloud.Provider, launch runnercloud.Launch) error {
	// An ordinary runner may have polled just before admission. Check again
	// after commit, before sending any billable request to the provider.
	waiting, err := db.Exist[actions_model.ActionRunJob](ctx, builder.Eq{
		"id": l.JobID, "repo_id": l.RepoID, "owner_id": l.OwnerID,
		"status": actions_model.StatusWaiting, "task_id": 0,
	})
	if err != nil {
		return err
	}
	if !waiting {
		l.State, l.ReleaseReason = cloud_model.StateReleased, "ineligible"
		l.StoppedUnix, l.ReleasedUnix = l.CreatedUnix, l.CreatedUnix
		return cloud_model.SaveLease(ctx, l)
	}
	createCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	id, createErr := provider.Create(createCtx, launch)
	// Registration may have won the race with the creation response.
	l, err = cloud_model.GetLease(ctx, l.ID)
	if err != nil {
		return err
	}
	if createErr != nil || id == "" {
		return c.retry(ctx, l, "instance creation unconfirmed")
	}
	if l.InstanceID != "" && l.InstanceID != id {
		return c.retry(ctx, l, "instance identity mismatch")
	}
	l.InstanceID = id
	if l.State == cloud_model.StateCreating {
		l.State = cloud_model.StateBooting
	}
	return cloud_model.SaveLease(ctx, l)
}

// Serialize admission with the ordinary runner's claim UPDATE. Recheck the
// job and the account that supplied the credentials under the same locks.
func reserveJob(ctx context.Context, l *cloud_model.Lease, poolRevision, accountRevision int64) error {
	return db.WithTx(ctx, func(tx context.Context) error {
		if _, err := db.Exec(tx, "UPDATE action_run_job SET status = status WHERE id = ? AND repo_id = ? AND task_id = 0 AND status = ?",
			l.JobID, l.RepoID, actions_model.StatusWaiting); err != nil {
			return err
		}
		if err := quota.LockAccount(tx, quota.Account{OwnerID: l.OwnerID}); err != nil {
			return err
		}
		job, err := actions_model.GetRunJobByRepoAndID(tx, l.RepoID, l.JobID)
		if err != nil {
			return err
		}
		enterpriseID, eligible, err := jobScope(tx, job, l.Label)
		if err != nil {
			return err
		}
		if !eligible || job.OwnerID != l.OwnerID || enterpriseID != l.EnterpriseID {
			return util.ErrNotExist
		}
		if l.Extended {
			approved, err := cloud_model.IsExtended(tx, l.OwnerID, l.EnterpriseID)
			if err != nil {
				return err
			}
			if !approved {
				return util.ErrNotExist
			}
		}
		if err := checkPendingCapacity(tx, l); err != nil {
			return err
		}
		if err := quota.CheckCloudCharges(tx, l.OwnerID, l.BilledHourlyMicros, l.EgressGBMicros); err != nil {
			return err
		}
		if err := cloud_model.Reserve(tx, l, poolRevision); err != nil {
			return err
		}
		account, err := cloud_model.GetAccount(tx, l.AccountID)
		if err != nil {
			return err
		}
		if account.Revision != accountRevision {
			return cloud_model.ErrConflict
		}
		return nil
	})
}

// Ready and booting machines have no ActionTask quota slot yet. Count them
// during admission under the same owner and enterprise locks as dispatch,
// without charging execution time before a task has actually started.
func checkPendingCapacity(ctx context.Context, l *cloud_model.Lease) error {
	for _, scope := range []quota.Account{{OwnerID: l.OwnerID}, {EnterpriseID: l.EnterpriseID}} {
		cond := builder.Eq{"owner_id": scope.OwnerID}
		if scope.EnterpriseID != 0 {
			cond = builder.Eq{"enterprise_id": scope.EnterpriseID}
		} else if scope.OwnerID == 0 {
			continue
		}
		pending, err := db.GetEngine(ctx).Where(cond).
			In("state", cloud_model.StateCreating, cloud_model.StateBooting, cloud_model.StateReady).
			Count(new(cloud_model.Lease))
		if err != nil {
			return err
		}
		if err := quota.CheckAccount(ctx, scope, "concurrent", pending+1); err != nil {
			return err
		}
	}
	return nil
}
