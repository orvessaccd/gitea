// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"context"
	"slices"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

type LeaseFilter struct {
	AccountID, PoolID, RepoID, OwnerID, EnterpriseID, JobID, RunnerID int64
	InstanceID, State                                                 string
	Active, History                                                   bool
	Page, PageSize                                                    int
}

func activeLeaseCondition() builder.Cond { return builder.NotIn("state", StateReleased, StateFailed) }

func hasActiveLeases(ctx context.Context, condition builder.Cond) (bool, error) {
	return currentRead(ctx, db.GetEngine(ctx).Where(condition.And(activeLeaseCondition())).Cols("id")).Get(new(Lease))
}

func terminal(state string) bool { return state == StateReleased || state == StateFailed }

func validState(state string) bool {
	switch state {
	case StateCreating, StateBooting, StateReady, StateRunning, StateReleasing, StateReleased, StateFailed:
		return true
	}
	return false
}

func GetLease(ctx context.Context, id int64) (*Lease, error) {
	if id <= 0 {
		return nil, util.ErrNotExist
	}
	v, ok, err := db.GetByID[Lease](ctx, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, util.ErrNotExist
	}
	return v, nil
}

func GetLeaseByJob(ctx context.Context, jobID int64) (*Lease, error) {
	if jobID <= 0 {
		return nil, util.ErrNotExist
	}
	v, ok, err := db.Get[Lease](ctx, builder.Eq{"job_id": jobID})
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, util.ErrNotExist
	}
	return v, nil
}

// ListActiveLeases is a keyset scan for the controller. Never filter by the
// enabled flags: disabled accounts must keep draining existing machines.
func ListActiveLeases(ctx context.Context, afterID int64, limit int) ([]*Lease, error) {
	if afterID < 0 || limit <= 0 {
		return nil, util.ErrInvalidArgument
	}
	var rows []*Lease
	err := db.GetEngine(ctx).Where(activeLeaseCondition()).And("id > ?", afterID).Asc("id").Limit(limit).Find(&rows)
	return rows, err
}

// LeasesByJobIDs projects only the job-level status fields exposed by Actions.
func LeasesByJobIDs(ctx context.Context, ids []int64) (map[int64]*Lease, error) {
	out := make(map[int64]*Lease, len(ids))
	for group := range slices.Chunk(ids, 200) {
		var rows []*Lease
		err := db.GetEngine(ctx).In("job_id", group).Cols("job_id", "task_id", "repo_id", "owner_id", "enterprise_id", "state", "extended", "started_unix", "stopped_unix", "deadline_unix", "platform_deadline", "release_reason", "outcome",
			"egress_limit_bytes", "egress_bytes", "egress_reported_unix", "egress_final_unix", "egress_limited", "egress_denied").Find(&rows)
		if err != nil {
			return nil, err
		}
		for _, l := range rows {
			out[l.JobID] = l
		}
	}
	return out, nil
}

func safeLeaseError(message string) string {
	switch message {
	case "", "cloud account unavailable", "cloud credentials unavailable", "instance lookup failed", "instance identity mismatch", "release timer adjustment failed", "instance termination unconfirmed", "local runner cleanup incomplete", "instance creation unconfirmed":
		return message
	}
	return "cloud runner operation failed"
}

func ListLeases(ctx context.Context, filter LeaseFilter) ([]*Lease, int64, error) {
	limit, offset, err := pageBounds(filter.Page, filter.PageSize, false)
	if err != nil {
		return nil, 0, err
	}
	if filter.Active && filter.History || filter.State != "" && !validState(filter.State) {
		return nil, 0, util.ErrInvalidArgument
	}
	cond := builder.NewCond()
	for col, id := range map[string]int64{"account_id": filter.AccountID, "pool_id": filter.PoolID, "repo_id": filter.RepoID, "owner_id": filter.OwnerID, "enterprise_id": filter.EnterpriseID, "job_id": filter.JobID, "runner_id": filter.RunnerID} {
		if id < 0 {
			return nil, 0, util.ErrInvalidArgument
		}
		if id > 0 {
			cond = cond.And(builder.Eq{col: id})
		}
	}
	if filter.InstanceID != "" {
		cond = cond.And(builder.Eq{"instance_id": filter.InstanceID})
	}
	if filter.State != "" {
		cond = cond.And(builder.Eq{"state": filter.State})
	}
	if filter.Active {
		cond = cond.And(activeLeaseCondition())
	}
	if filter.History {
		cond = cond.And(builder.In("state", StateReleased, StateFailed))
	}
	var rows []*Lease
	total, err := db.GetEngine(ctx).Where(cond).Desc("id").Limit(limit, offset).FindAndCount(&rows)
	if err != nil {
		return nil, 0, err
	}
	now := unixNow()
	for _, l := range rows {
		// The controller's instance name can contain its idempotency token.
		if l.Token != "" && strings.Contains(l.Name, l.Token) {
			l.Name = ""
		}
		l.Token, l.RegistrationHash = "", ""
		l.EgressTokenHash, l.EgressMonthlyJSON = "", ""
		l.LastError = safeLeaseError(l.LastError)
		end := now
		if terminal(l.State) {
			end = l.ReleasedUnix
		}
		l.AccruedMicros, err = leaseCost(l, end, l.EgressBytes)
		if err != nil {
			return nil, 0, err
		}
	}
	return rows, total, nil
}
