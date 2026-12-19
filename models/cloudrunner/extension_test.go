// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner_test

import (
	"errors"
	"testing"

	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func timeoutResult(id int64) cloudrunner.TaskResult {
	start := int64(1700000000) + id*5000
	return cloudrunner.TaskResult{
		Cloud: true, TaskID: id, RepoID: 1, OwnerID: 2, RunID: id, Attempt: 1, WorkflowID: "build.yml", JobKey: "build",
		StartedUnix: start, StoppedUnix: start + 3600, DeadlineUnix: start + 3600, Outcome: cloudrunner.ResultPlatformTimeout,
	}
}

func storeTaskLease(t *testing.T, r cloudrunner.TaskResult, reason string) {
	t.Helper()
	require.NoError(t, db.Insert(t.Context(), &cloudrunner.Lease{
		JobID: r.TaskID + 1000, RunnerID: r.TaskID + 2000, TaskID: r.TaskID, RepoID: r.RepoID, OwnerID: r.OwnerID, EnterpriseID: r.EnterpriseID,
		State: cloudrunner.StateReleasing, StartedUnix: r.StartedUnix, DeadlineUnix: r.DeadlineUnix, StoppedUnix: r.StoppedUnix,
		Outcome: r.Outcome, ReleaseReason: reason, PlatformDeadline: reason == cloudrunner.ReasonPlatformTimeout,
	}))
}

func recordTask(t *testing.T, r cloudrunner.TaskResult, reason string) {
	t.Helper()
	storeTaskLease(t, r, reason)
	require.NoError(t, cloudrunner.RecordResult(t.Context(), r))
}

func TestExtensionTimeoutEvidence(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	scope := cloudrunner.ExtensionScope{OwnerID: 2}
	for id := int64(1); id <= 4; id++ {
		r := timeoutResult(id)
		recordTask(t, r, cloudrunner.ReasonPlatformTimeout)
		require.NoError(t, cloudrunner.RecordResult(ctx, r))
	}
	parallel := timeoutResult(5)
	parallel.RunID = 4
	recordTask(t, parallel, cloudrunner.ReasonPlatformTimeout)
	for i, reason := range []string{cloudrunner.ReasonCancelled, cloudrunner.ReasonInterrupted, cloudrunner.ReasonTaskTimeout, cloudrunner.ReasonLost} {
		r := timeoutResult(int64(i + 6))
		r.Outcome = cloudrunner.ResultIgnored
		recordTask(t, r, reason)
	}
	tooEarly := timeoutResult(10)
	tooEarly.StoppedUnix--
	recordTask(t, tooEarly, cloudrunner.ReasonPlatformTimeout)
	shorter := timeoutResult(11)
	shorter.DeadlineUnix--
	recordTask(t, shorter, cloudrunner.ReasonPlatformTimeout)
	fake := timeoutResult(12)
	require.NoError(t, cloudrunner.RecordResult(ctx, fake)) // no lease
	fake.Cloud = false
	recordTask(t, fake, cloudrunner.ReasonPlatformTimeout)
	recordTask(t, timeoutResult(13), cloudrunner.ReasonTaskTimeout)

	rows, total, err := cloudrunner.ListCandidates(ctx, 2, scope, 1, 10)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, rows, 1)
	c := rows[0]
	assert.Equal(t, int64(4), c.Count)
	_, err = cloudrunner.RequestExtension(ctx, 2, scope, c.ID, "too early")
	require.ErrorIs(t, err, util.ErrInvalidArgument)

	rerun := timeoutResult(14)
	rerun.RunID, rerun.Attempt = 4, 2
	recordTask(t, rerun, cloudrunner.ReasonPlatformTimeout)
	request, err := cloudrunner.RequestExtension(ctx, 2, scope, c.ID, "long build")
	require.NoError(t, err)
	require.Len(t, request.Evidence, 5)
	assert.Equal(t, int64(14), request.Evidence[0].TaskID)
	assert.Equal(t, int64(2), request.Evidence[0].Attempt)
	assert.Equal(t, int64(5), request.Evidence[1].TaskID)
	failure := timeoutResult(15)
	failure.Outcome = cloudrunner.ResultFailure
	recordTask(t, failure, cloudrunner.ReasonCompleted)
	rows, total, err = cloudrunner.ListCandidates(ctx, 2, scope, 1, 10)
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Zero(t, total)
	require.ErrorIs(t, cloudrunner.ReviewExtension(ctx, 1, request.ID, "approved", "stale evidence"), util.ErrInvalidArgument)
	require.NoError(t, cloudrunner.WithdrawExtension(ctx, 2, scope, request.ID, "withdraw"))
}

func TestExtensionReviewLifecycle(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	scope := cloudrunner.ExtensionScope{OwnerID: 2}
	for id := int64(1); id <= 5; id++ {
		recordTask(t, timeoutResult(id), cloudrunner.ReasonPlatformTimeout)
	}
	rows, _, err := cloudrunner.ListCandidates(ctx, 2, scope, 1, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	c := rows[0]
	_, err = cloudrunner.RequestExtension(ctx, 4, scope, c.ID, "wrong owner")
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	_, err = cloudrunner.RequestExtension(ctx, 2, scope, c.ID, "  ")
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	_, err = cloudrunner.RequestExtension(ctx, 1, scope, c.ID, "another personal account")
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	withdrawn, err := cloudrunner.RequestExtension(ctx, 2, scope, c.ID, "initial request")
	require.NoError(t, err)
	require.NoError(t, cloudrunner.WithdrawExtension(ctx, 2, scope, withdrawn.ID, "owner withdraws"))

	first, err := cloudrunner.RequestExtension(ctx, 2, scope, c.ID, "review")
	require.NoError(t, err)
	require.ErrorIs(t, cloudrunner.ReviewExtension(ctx, 4, first.ID, "approved", "not admin"), util.ErrPermissionDenied)
	require.NoError(t, cloudrunner.ReviewExtension(ctx, 1, first.ID, "rejected", "optimize first"))
	require.ErrorIs(t, cloudrunner.ReviewExtension(ctx, 1, first.ID, "approved", "stale review"), util.ErrAlreadyExist)

	next, err := cloudrunner.RequestExtension(ctx, 2, scope, c.ID, "new evidence provided")
	require.NoError(t, err)
	_, err = cloudrunner.RequestExtension(ctx, 2, scope, c.ID, "duplicate")
	require.ErrorIs(t, err, util.ErrAlreadyExist)
	rows, _, err = cloudrunner.ListCandidates(ctx, 2, scope, 1, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, next.ID, rows[0].ActiveExtensionID)
	assert.Equal(t, "pending", rows[0].ActiveStatus)
	extended, err := cloudrunner.IsExtended(ctx, 2, 0)
	require.NoError(t, err)
	assert.False(t, extended)
	laterVariant := timeoutResult(6)
	laterVariant.RunID = 5
	recordTask(t, laterVariant, cloudrunner.ReasonPlatformTimeout)
	require.NoError(t, cloudrunner.ReviewExtension(ctx, 1, next.ID, "approved", "confirmed"))
	extended, err = cloudrunner.IsExtended(ctx, 2, 0)
	require.NoError(t, err)
	assert.True(t, extended)
	extended, err = cloudrunner.IsExtended(ctx, 4, 0)
	require.NoError(t, err)
	assert.False(t, extended)
	require.ErrorIs(t, cloudrunner.WithdrawExtension(ctx, 2, scope, next.ID, "too late"), util.ErrAlreadyExist)
	require.ErrorIs(t, cloudrunner.ReviewExtension(ctx, 2, next.ID, "revoked", "wrong role"), util.ErrPermissionDenied)
	require.NoError(t, cloudrunner.ReviewExtension(ctx, 1, next.ID, "revoked", "expires"))
	extended, err = cloudrunner.IsExtended(ctx, 2, 0)
	require.NoError(t, err)
	assert.False(t, extended)
	items, total, err := cloudrunner.ListExtensions(ctx, 1, cloudrunner.ExtensionScope{}, "", 2, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(3), total)
	require.Len(t, items, 1)
	assert.Equal(t, first.ID, items[0].ID)
	items, total, err = cloudrunner.ListExtensions(ctx, 2, scope, "revoked", 1, 10)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, items, 1)
	assert.Equal(t, "confirmed", items[0].ReviewReason)
	assert.Equal(t, "expires", items[0].CloseReason)
	assert.Equal(t, int64(1), items[0].ClosedBy)
	_, _, err = cloudrunner.ListExtensions(ctx, 2, cloudrunner.ExtensionScope{}, "", 1, 10)
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	_, _, err = cloudrunner.ListExtensions(ctx, 2, scope, "invalid", 1, 10)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
}

func TestExtensionWorkflowIsolation(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	scope := cloudrunner.ExtensionScope{OwnerID: 2}
	for id := int64(1); id <= 4; id++ {
		r := timeoutResult(id)
		switch id {
		case 2:
			r.WorkflowID = "lint.yml"
		case 3:
			r.JobKey = "test"
		case 4:
			r.WorkflowRepoID = 11
		}
		recordTask(t, r, cloudrunner.ReasonPlatformTimeout)
	}
	rows, total, err := cloudrunner.ListCandidates(ctx, 2, scope, 2, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(4), total)
	require.Len(t, rows, 2)
	assert.Equal(t, "lint.yml", rows[0].WorkflowID)
	assert.Equal(t, int64(1), rows[1].Count)

	// A normal completion supersedes a timed-out variant of the same logical attempt.
	success := timeoutResult(5)
	success.RunID, success.Outcome = 1, cloudrunner.ResultSuccess
	recordTask(t, success, cloudrunner.ReasonCompleted)
	otherVariant := timeoutResult(6)
	otherVariant.RunID = 1
	recordTask(t, otherVariant, cloudrunner.ReasonPlatformTimeout)
	_, total, err = cloudrunner.ListCandidates(ctx, 2, scope, 1, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(3), total)

	recordTask(t, timeoutResult(9), cloudrunner.ReasonPlatformTimeout)
	recordTask(t, timeoutResult(8), cloudrunner.ReasonPlatformTimeout)
	late := timeoutResult(7)
	late.Outcome = cloudrunner.ResultFailure
	recordTask(t, late, cloudrunner.ReasonCompleted)
	rows, total, err = cloudrunner.ListCandidates(ctx, 2, scope, 1, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(4), total)
	require.Len(t, rows, 1)
	assert.Equal(t, int64(2), rows[0].Count)
	assert.Equal(t, int64(9), rows[0].LastTaskID)
}

func TestExtensionEnterprisePrivacy(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	ent := &enterprise.Enterprise{Slug: "runner", Name: "Runner", CreatorID: 2}
	require.NoError(t, db.Insert(ctx, ent))
	require.NoError(t, db.Insert(ctx, &enterprise.Org{OrgID: 3, EnterpriseID: ent.ID}, &enterprise.Org{OrgID: 6, EnterpriseID: ent.ID}))
	require.NoError(t, db.Insert(ctx, &enterprise.Member{UserID: 2, EnterpriseID: ent.ID, Role: enterprise.RoleOwner},
		&enterprise.Member{UserID: 5, EnterpriseID: ent.ID, Role: enterprise.RoleAdmin},
		&enterprise.Member{UserID: 4, EnterpriseID: ent.ID, Role: enterprise.RoleSecurity}))
	org := cloudrunner.ExtensionScope{OwnerID: 3}
	scope := cloudrunner.ExtensionScope{EnterpriseID: ent.ID}
	for id := int64(1); id <= 5; id++ {
		r := timeoutResult(id)
		r.RepoID, r.OwnerID, r.EnterpriseID = 3, 3, ent.ID
		recordTask(t, r, cloudrunner.ReasonPlatformTimeout)
	}
	rows, _, err := cloudrunner.ListCandidates(ctx, 2, scope, 1, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	c := rows[0]
	hidden, total, err := cloudrunner.ListCandidates(ctx, 5, scope, 1, 10)
	require.NoError(t, err)
	assert.Empty(t, hidden)
	assert.Zero(t, total)
	_, err = cloudrunner.RequestExtension(ctx, 5, scope, c.ID, "cannot see private repo")
	require.ErrorIs(t, err, util.ErrNotExist)
	_, err = cloudrunner.RequestExtension(ctx, 4, scope, c.ID, "security role")
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	_, err = cloudrunner.RequestExtension(ctx, 4, org, c.ID, "ordinary org member")
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	self, err := cloudrunner.RequestExtension(ctx, 1, org, c.ID, "admin representing organization")
	require.NoError(t, err)
	require.ErrorIs(t, cloudrunner.ReviewExtension(ctx, 1, self.ID, "approved", "self"), util.ErrPermissionDenied)
	require.NoError(t, cloudrunner.WithdrawExtension(ctx, 2, org, self.ID, "organization owner withdraws"))
	_, err = db.GetEngine(ctx).ID(ent.ID).Cols("suspended").Update(&enterprise.Enterprise{Suspended: true})
	require.NoError(t, err)
	_, err = cloudrunner.RequestExtension(ctx, 2, org, c.ID, "suspended enterprise")
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	_, err = db.GetEngine(ctx).ID(ent.ID).Cols("suspended").Update(new(enterprise.Enterprise))
	require.NoError(t, err)
	local, err := cloudrunner.RequestExtension(ctx, 2, org, c.ID, "org owner")
	require.NoError(t, err)
	require.NoError(t, cloudrunner.ReviewExtension(ctx, 1, local.ID, "approved", "only org3"))
	extended, err := cloudrunner.IsExtended(ctx, 6, ent.ID)
	require.NoError(t, err)
	assert.False(t, extended)
	require.NoError(t, cloudrunner.ReviewExtension(ctx, 1, local.ID, "revoked", "move to enterprise"))
	request, err := cloudrunner.RequestExtension(ctx, 2, scope, c.ID, "enterprise owner")
	require.NoError(t, err)
	private, total, err := cloudrunner.ListExtensions(ctx, 5, scope, "pending", 1, 10)
	require.NoError(t, err)
	assert.Empty(t, private)
	assert.Zero(t, total)
	require.NoError(t, cloudrunner.ReviewExtension(ctx, 1, request.ID, "approved", "site"))
	extended, err = cloudrunner.IsExtended(ctx, 6, ent.ID)
	require.NoError(t, err)
	assert.True(t, extended)
	extended, err = cloudrunner.IsExtended(ctx, 3, 0)
	require.NoError(t, err)
	assert.False(t, extended)
	extended, err = cloudrunner.IsExtended(ctx, 2, ent.ID)
	require.NoError(t, err)
	assert.False(t, extended)
	_, err = cloudrunner.RequestExtension(ctx, 2, org, c.ID, "already inherited")
	require.ErrorIs(t, err, util.ErrAlreadyExist)
	_, err = db.DeleteByBean(ctx, &enterprise.Org{OrgID: 3, EnterpriseID: ent.ID})
	require.NoError(t, err)
	extended, err = cloudrunner.IsExtended(ctx, 6, ent.ID)
	require.NoError(t, err)
	assert.False(t, extended)
	_, total, err = cloudrunner.ListCandidates(ctx, 2, scope, 1, 10)
	require.NoError(t, err)
	assert.Zero(t, total)
}

func TestExtensionConcurrentCompletion(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	scope := cloudrunner.ExtensionScope{OwnerID: 2}
	errs := make(chan error, 12)
	for id := int64(1); id <= 6; id++ {
		r := timeoutResult(id)
		storeTaskLease(t, r, cloudrunner.ReasonPlatformTimeout)
	}
	for id := int64(6); id > 0; id-- {
		for range 2 {
			go func() { errs <- cloudrunner.RecordResult(ctx, timeoutResult(id)) }()
		}
	}
	var completionErr error
	for range 12 {
		completionErr = errors.Join(completionErr, <-errs)
	}
	require.NoError(t, completionErr)
	rows, _, err := cloudrunner.ListCandidates(ctx, 2, scope, 1, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, int64(6), rows[0].Count)
	assert.Equal(t, int64(6), rows[0].LastTaskID)
	for range 2 {
		go func() { _, err := cloudrunner.RequestExtension(ctx, 2, scope, rows[0].ID, "request"); errs <- err }()
	}
	a, b := <-errs, <-errs
	assert.True(t, a == nil && errors.Is(b, util.ErrAlreadyExist) || b == nil && errors.Is(a, util.ErrAlreadyExist), "%v %v", a, b)
}
