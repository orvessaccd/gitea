// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"testing"
	"time"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/perm"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/json"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"
	"gitea.dev/modules/translation"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCloudJobIdentityAndLimit(t *testing.T) {
	defer test.MockVariableValue(&setting.Actions.EndlessTaskTimeout, 4*time.Hour)()
	locale := translation.MockLocale{}
	job := &actions_model.ActionRunJob{ID: 45, RepoID: 1, RunsOn: []string{"linux"}, Status: actions_model.StatusWaiting}
	assert.Nil(t, describeCloudJob(locale, job, nil)) // a label is not proof of dispatch
	lease := &cloudrunner.Lease{JobID: job.ID, RepoID: 1, State: cloudrunner.StateBooting}
	view := describeCloudJob(locale, job, lease)
	require.NotNil(t, view)
	assert.Equal(t, "actions.cloud.preparing", view.Notice)
	assert.Contains(t, view.Limit, "tool.1h")
	lease.Extended, lease.State = true, cloudrunner.StateReady
	view = describeCloudJob(locale, job, lease)
	require.NotNil(t, view)
	assert.Equal(t, "actions.cloud.ready", view.Notice)
	assert.Contains(t, view.Limit, "tool.hours:4")
	job.TaskID, job.Status = 70, actions_model.StatusRunning
	assert.Nil(t, describeCloudJob(locale, job, lease)) // a different runner claimed it
	lease.TaskID, lease.State = 70, cloudrunner.StateRunning
	lease.StartedUnix, lease.DeadlineUnix = 100, 1900
	view = describeCloudJob(locale, job, lease)
	require.NotNil(t, view)
	assert.Contains(t, view.Limit, "tool.minutes:30") // a shorter workflow limit
	lease.RepoID = 99
	assert.Nil(t, describeCloudJob(locale, job, lease))
	lease.RepoID, lease.TaskID = 1, 71
	assert.Nil(t, describeCloudJob(locale, job, lease))
	job.TaskID, job.SourceTaskID = 0, 71
	assert.Nil(t, describeCloudJob(locale, job, lease))
}

func TestCloudJobResult(t *testing.T) {
	locale := translation.MockLocale{}
	job := &actions_model.ActionRunJob{ID: 45, RepoID: 1, TaskID: 70, Status: actions_model.StatusFailure}
	lease := &cloudrunner.Lease{
		JobID: 45, RepoID: 1, TaskID: 70, State: cloudrunner.StateReleased,
		StartedUnix: 100, DeadlineUnix: 3700, StoppedUnix: 3700, PlatformDeadline: true,
		Outcome: cloudrunner.ResultPlatformTimeout, ReleaseReason: cloudrunner.ReasonPlatformTimeout,
	}
	require.True(t, cloudPlatformTimeout(job, lease))
	assert.Equal(t, "actions.cloud.timed_out", describeCloudJob(locale, job, lease).Notice)
	lease.StoppedUnix--
	assert.False(t, cloudPlatformTimeout(job, lease))
	assert.Empty(t, describeCloudJob(locale, job, lease).Notice)
	lease.StoppedUnix++
	lease.Outcome, lease.ReleaseReason = cloudrunner.ResultIgnored, cloudrunner.ReasonTaskTimeout
	assert.False(t, cloudPlatformTimeout(job, lease))
	assert.Equal(t, "actions.cloud.timed_out", describeCloudJob(locale, job, lease).Notice)
	lease.ReleaseReason = cloudrunner.ReasonInterrupted
	assert.Equal(t, "actions.cloud.interrupted", describeCloudJob(locale, job, lease).Notice)
	lease.ReleaseReason = cloudrunner.ReasonLost
	assert.Equal(t, "actions.cloud.interrupted", describeCloudJob(locale, job, lease).Notice)
	lease.Outcome, lease.ReleaseReason = cloudrunner.ResultFailure, cloudrunner.ReasonCompleted
	assert.Empty(t, describeCloudJob(locale, job, lease).Notice)
	job.Status, lease.ReleaseReason = actions_model.StatusCancelled, cloudrunner.ReasonCancelled
	assert.Empty(t, describeCloudJob(locale, job, lease).Notice)
}

func TestCloudJobEgress(t *testing.T) {
	locale := translation.MockLocale{}
	job := &actions_model.ActionRunJob{ID: 51, RepoID: 1, TaskID: 79, Status: actions_model.StatusRunning}
	lease := &cloudrunner.Lease{JobID: 51, RepoID: 1, TaskID: 79, State: cloudrunner.StateRunning}
	view := describeCloudJob(locale, job, lease)
	require.NotNil(t, view)
	assert.Empty(t, view.Egress) // legacy job without a traffic meter
	assert.Equal(t, setting.AppSubURL+"/-/prices", view.PricesLink)
	lease.EgressLimitBytes = 2_000_000_000
	assert.Equal(t, "actions.cloud.egress_unreported:2 GB", describeCloudJob(locale, job, lease).Egress)
	lease.EgressReportedUnix = 200
	assert.Equal(t, "actions.cloud.egress_measured:0 B,2 GB", describeCloudJob(locale, job, lease).Egress)
	lease.EgressBytes = 1_234_567_890
	assert.Equal(t, "actions.cloud.egress_measured:1.234 GB,2 GB", describeCloudJob(locale, job, lease).Egress)
	assert.Equal(t, "999.999 MB", cloudEgressSize(999_999_999))
	assert.Equal(t, "1.5 kB", cloudEgressSize(1500))
	assert.Equal(t, "1 B", cloudEgressSize(1))
	lease.EgressDenied = true
	assert.Equal(t, "actions.cloud.egress_denying", describeCloudJob(locale, job, lease).Notice)
	lease.EgressLimited = true
	assert.Equal(t, "actions.cloud.egress_stopping", describeCloudJob(locale, job, lease).Notice)

	// Only a confirmed stop can override a terminal result. Late samples can
	// update the measured amount without changing the reason for completion.
	job.Status = actions_model.StatusFailure
	lease.State = cloudrunner.StateReleased
	lease.StartedUnix, lease.DeadlineUnix, lease.StoppedUnix = 100, 3700, 3700
	lease.PlatformDeadline = true
	lease.ReleaseReason, lease.Outcome = cloudrunner.ReasonEgressDenied, cloudrunner.ResultIgnored
	assert.Equal(t, "actions.cloud.egress_denied", describeCloudJob(locale, job, lease).Notice)
	assert.False(t, cloudPlatformTimeout(job, lease))
	lease.ReleaseReason = cloudrunner.ReasonEgressLimit
	assert.Equal(t, "actions.cloud.egress_stopped", describeCloudJob(locale, job, lease).Notice)
	assert.False(t, cloudPlatformTimeout(job, lease))
	lease.ReleaseReason, lease.Outcome = cloudrunner.ReasonPlatformTimeout, cloudrunner.ResultPlatformTimeout
	assert.Equal(t, "actions.cloud.timed_out", describeCloudJob(locale, job, lease).Notice)
	job.Status, lease.ReleaseReason = actions_model.StatusSuccess, cloudrunner.ReasonCompleted
	assert.Empty(t, describeCloudJob(locale, job, lease).Notice)

	job.Status, job.TaskID = actions_model.StatusFailure, 0
	lease.TaskID, lease.ReleaseReason = 0, cloudrunner.ReasonEgressLimit
	view = describeCloudJob(locale, job, lease)
	require.NotNil(t, view)
	assert.Equal(t, "actions.cloud.egress_stopped", view.Notice)
	assert.Empty(t, view.Limit)
}

func TestCloudJobVisibility(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, _ := contexttest.MockContext(t, "/user2/repo1/actions")
	ctx.Repo.Repository = &repo_model.Repository{ID: 1, OwnerID: 2}
	ctx.Repo.Owner = &user_model.User{ID: 2, Name: "user2", IsActive: true}
	ctx.Doer, ctx.IsSigned = ctx.Repo.Owner, true
	ctx.Repo.Permission.SetUnitsWithDefaultAccessMode([]*repo_model.RepoUnit{{Type: unit.TypeActions}}, perm.AccessModeRead)
	lease := &cloudrunner.Lease{
		JobID: 45, RepoID: 1, TaskID: 70, OwnerID: 2, AccountID: 1, PoolID: 1, State: cloudrunner.StateReleased,
		StartedUnix: 100, DeadlineUnix: 3700, StoppedUnix: 3700, PlatformDeadline: true,
		Outcome: cloudrunner.ResultPlatformTimeout, ReleaseReason: cloudrunner.ReasonPlatformTimeout,
		Provider: "private-provider", InstanceID: "private-instance", Token: "private-token",
		Name: "private-machine", LastError: "private-error",
	}
	require.NoError(t, db.Insert(ctx, lease))
	limited := &cloudrunner.Lease{
		JobID: 47, RepoID: 1, TaskID: 73, OwnerID: 2, AccountID: 1, PoolID: 1, State: cloudrunner.StateReleased,
		ReleaseReason: cloudrunner.ReasonEgressLimit, EgressLimited: true,
		EgressLimitBytes: 1_000_000_000, EgressBytes: 1_000_000_001, EgressFinalUnix: 350,
		EgressCostMicros: 987654, BilledHourlyMicros: 123456, EgressTokenHash: "private-hash",
		BillingGroup: "private-group", EgressMonthlyJSON: "private-months",
	}
	require.NoError(t, db.Insert(ctx, limited))
	limitedViews, err := cloudJobViews(ctx, []*actions_model.ActionRunJob{{ID: 47, RepoID: 1, TaskID: 73, Status: actions_model.StatusFailure}}, 47)
	require.NoError(t, err)
	require.NotNil(t, limitedViews[47])
	assert.Equal(t, "actions.cloud.egress_stopped", limitedViews[47].Notice)
	assert.Equal(t, "actions.cloud.egress_measured:1 GB,1 GB", limitedViews[47].Egress)
	assert.Empty(t, limitedViews[47].Link)
	assert.Equal(t, setting.AppSubURL+"/-/prices", limitedViews[47].PricesLink)
	payload, err := json.Marshal(limitedViews)
	require.NoError(t, err)
	for _, secret := range []string{"private-", "987654", "123456", "tab=runtime", "egress_limit"} {
		assert.NotContains(t, string(payload), secret)
	}
	jobs := []*actions_model.ActionRunJob{
		{ID: 45, RepoID: 1, TaskID: 70, Status: actions_model.StatusFailure},
		{ID: 46, RepoID: 1, TaskID: 71, Status: actions_model.StatusSuccess},
	}
	views, err := cloudJobViews(ctx, jobs, 45)
	require.NoError(t, err)
	require.Len(t, views, 1)
	view := views[45]
	require.NotNil(t, view)
	assert.Equal(t, setting.AppSubURL+"/user/settings/usage?tab=runtime", view.Link)
	assert.Equal(t, "actions.cloud.view_extension", view.LinkText)
	encoded, err := json.Marshal(view)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "private-")
	assert.NotContains(t, string(encoded), "platform_timeout")

	ctx.IsSigned = false
	views, err = cloudJobViews(ctx, jobs, 45)
	require.NoError(t, err)
	require.NotNil(t, views[45])
	assert.Empty(t, views[45].Link)
	assert.Empty(t, views[45].LinkText)
	ctx.IsSigned = true
	ctx.Doer.ExtDoerData = user_model.NewTokenExtDoerData(user_model.CredentialAccessToken, 1, "read:repository")
	assert.Empty(t, cloudRuntimeLink(ctx, 0))
	ctx.Doer.ExtDoerData = nil
	ctx.Repo.Permission.SetUnitsWithDefaultAccessMode(nil, perm.AccessModeNone)
	assert.Empty(t, cloudRuntimeLink(ctx, 0))
}

func TestCloudJobOrganizationAccess(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, _ := contexttest.MockContext(t, "/org3/repo3/actions")
	ctx.Repo.Repository = &repo_model.Repository{ID: 3, OwnerID: 3}
	ctx.Repo.Owner = &user_model.User{ID: 3, Name: "org3", Type: user_model.UserTypeOrganization}
	ctx.Doer, ctx.IsSigned = &user_model.User{ID: 2, IsActive: true}, true
	ctx.Repo.Permission.SetUnitsWithDefaultAccessMode([]*repo_model.RepoUnit{{Type: unit.TypeActions}}, perm.AccessModeRead)
	assert.Equal(t, setting.AppSubURL+"/org/org3/settings/usage?tab=runtime", cloudRuntimeLink(ctx, 0))
	parent := &enterprise_model.Enterprise{Slug: "runtime-check", Name: "Runtime", CreatorID: 1}
	require.NoError(t, db.Insert(ctx, parent))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{OrgID: 3, EnterpriseID: parent.ID}))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Member{EnterpriseID: parent.ID, UserID: 4, Role: enterprise_model.RoleAdmin}))
	ctx, _ = contexttest.MockContext(t, "/org3/repo3/actions")
	ctx.Repo.Repository = &repo_model.Repository{ID: 3, OwnerID: 3}
	ctx.Repo.Owner = &user_model.User{ID: 3, Name: "org3", Type: user_model.UserTypeOrganization}
	ctx.Doer, ctx.IsSigned = &user_model.User{ID: 4, IsActive: true}, true
	ctx.Repo.Permission.SetUnitsWithDefaultAccessMode([]*repo_model.RepoUnit{{Type: unit.TypeActions}}, perm.AccessModeRead)
	assert.Empty(t, cloudRuntimeLink(ctx, 0)) // a previous ownership period
	assert.Equal(t, parent.Link()+"/usage?tab=runtime", cloudRuntimeLink(ctx, parent.ID))
	ctx.Doer.ID = 5
	assert.Empty(t, cloudRuntimeLink(ctx, parent.ID))
}
