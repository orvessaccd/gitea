// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"encoding/hex"
	"strings"
	"uuid"

	cloud_model "gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/modules/base"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

const CloudRegistrationPrefix = "cloud_"

// NewCloudRegistrationToken returns the one-time bootstrap secret and its database digest.
func NewCloudRegistrationToken() (raw, hash string) {
	raw = CloudRegistrationPrefix + hex.EncodeToString(util.CryptoRandomBytes(32))
	return raw, base.EncodeSha256(raw)
}

func ValidCloudRegistrationToken(raw string) bool {
	suffix, ok := strings.CutPrefix(raw, CloudRegistrationPrefix)
	if !ok || len(suffix) != 64 {
		return false
	}
	_, err := hex.DecodeString(suffix)
	return err == nil
}

// RegisterCloudRunner binds a single ephemeral runner to its lease. The runner
// identity and scope come exclusively from the lease, never from the requester.
func RegisterCloudRunner(ctx context.Context, token, version string, cancelling bool) (*ActionRunner, error) {
	if !ValidCloudRegistrationToken(token) {
		return nil, util.ErrPermissionDenied
	}
	hash := base.EncodeSha256(token)
	lease, ok, err := db.Get[cloud_model.Lease](ctx, builder.Eq{"registration_hash": hash})
	if err != nil {
		return nil, err
	}
	if !ok || lease.JobID <= 0 || lease.RepoID <= 0 || lease.Name == "" || lease.Label == "" {
		return nil, util.ErrPermissionDenied
	}
	runner := &ActionRunner{
		UUID: uuid.New().String(), Name: lease.Name, Version: version, AgentLabels: []string{lease.Label},
		CloudLeaseID: lease.ID, Ephemeral: true, HasCancellingSupport: cancelling,
	}
	runner.GenerateAndFillToken()
	err = db.WithTx(ctx, func(ctx context.Context) error {
		now := int64(timeutil.TimeStampNow())
		// A machine can boot before the provider's create response arrives.
		eligible := builder.And(
			builder.Eq{"id": lease.ID, "job_id": lease.JobID, "repo_id": lease.RepoID, "runner_id": 0, "task_id": 0, "registration_hash": hash},
			builder.In("state", cloud_model.StateCreating, cloud_model.StateBooting),
			builder.Gt{"registration_expires_unix": now},
			builder.Or(builder.Eq{"deadline_unix": 0}, builder.Gt{"deadline_unix": now}),
		)
		n, err := db.GetEngine(ctx).Where(eligible).
			Cols("state", "registration_hash", "registration_expires_unix", "ready_unix", "updated_unix").Incr("revision").
			Update(&cloud_model.Lease{State: cloud_model.StateReady, ReadyUnix: now, UpdatedUnix: now})
		if err != nil {
			return err
		}
		if n != 1 {
			return util.ErrPermissionDenied
		}
		if err := CreateRunner(ctx, runner); err != nil {
			return err
		}
		n, err = db.GetEngine(ctx).ID(lease.ID).Cols("runner_id").Update(&cloud_model.Lease{RunnerID: runner.ID})
		if err != nil {
			return err
		}
		if n != 1 {
			return util.ErrNotExist
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return runner, nil
}
