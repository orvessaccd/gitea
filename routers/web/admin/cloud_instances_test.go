// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"net/http"
	"testing"

	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/session"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/test"
	"gitea.dev/modules/util"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCloudInstanceRecord(t *testing.T) {
	l := &cloudrunner.Lease{CreatedUnix: 100, HourlyMicros: 3_600_000, BilledHourlyMicros: 7_200_000, State: cloudrunner.StateReady}
	row := cloudInstanceRecord(l, 140)
	assert.Equal(t, "00:00:40", row.Duration)
	assert.Zero(t, row.TaskSeconds)
	assert.Empty(t, row.ReportState)
	assert.Equal(t, "¥0.04", row.Procurement.Total)
	assert.Equal(t, "¥0", row.Charge.Total)

	l.State, l.StartedUnix, l.RunnerID = cloudrunner.StateRunning, 120, 6
	l.EgressLimitBytes, l.EgressGBMicros, l.EgressCostMicros = quota.BillingGB, 1_000_000, 400_000
	l.EgressBytes, l.EgressReportedUnix = 250_000_000, 178
	l.EgressMonitorState, l.ProviderEgressBytes = "partial", 900_000_000
	row = cloudInstanceRecord(l, 180)
	assert.Equal(t, "00:01:20", row.Duration)
	assert.EqualValues(t, 60, row.TaskSeconds)
	assert.Equal(t, "reported", row.ReportState)
	assert.Equal(t, "0.25 GB", row.Egress)
	assert.Equal(t, "1 GB", row.Limit)
	assert.Equal(t, "0.9 GB", row.ProviderEgress)
	assert.Equal(t, "¥0.37", row.Charge.Total)
	assert.Equal(t, "¥0.18", row.Procurement.Total)
	assert.Equal(t, "¥0.1", row.Procurement.Egress)
	assert.Equal(t, "¥0.25", row.Charge.Egress)

	l.State, l.StoppedUnix, l.ReleaseReason = cloudrunner.StateReleasing, 210, cloudrunner.ReasonCompleted
	assert.Equal(t, "pending_final", cloudInstanceRecord(l, 239).ReportState)
	row = cloudInstanceRecord(l, 240)
	assert.Equal(t, "00:02:20", row.Duration)
	assert.EqualValues(t, 90, row.TaskSeconds)
	assert.Equal(t, "¥0.43", row.Charge.Total)
	assert.Equal(t, "¥0.24", row.Procurement.Total)
	assert.Equal(t, "no_final", row.ReportState)

	l.EgressFinalUnix, l.EgressBytes, l.EgressCostMicros = 235, 1, 0
	l.EgressMonitorState, l.EgressLimited, l.EgressDenied = "denied", true, true
	row = cloudInstanceRecord(l, 240)
	assert.Equal(t, "final", row.ReportState)
	assert.Equal(t, "0.000000001 GB", row.Egress)
	assert.Equal(t, "¥0", row.Charge.Egress)
	assert.Empty(t, row.Procurement.GBRate)
	assert.Empty(t, row.ProviderEgress)
	assert.True(t, row.EgressLimited)
	assert.True(t, row.EgressDenied)
	l.Currency = "USD"
	assert.Empty(t, cloudInstanceRecord(l, 240).Procurement.Total)
}

func TestCloudInstancesPage(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.Actions.Enabled, true)()
	const base = "/-/AdminTools/cloud-runners?tab=instances"
	ctx, _ := contexttest.MockContext(t, base)
	contexttest.LoadUser(t, ctx, 2)
	require.ErrorIs(t, cloudInstancesPage(ctx), util.ErrPermissionDenied)
	contexttest.LoadUser(t, ctx, 1)
	require.NoError(t, cloudInstancesPage(ctx))
	empty, ok := ctx.Data["CloudInstances"].(*cloudInstanceView)
	require.True(t, ok)
	assert.Empty(t, empty.Rows)

	const secret = "hidden-test-credential"
	require.NoError(t, db.Insert(t.Context(), &cloudrunner.Account{
		ID: 42, Name: "Cloud A", Provider: "aliyun", EncryptedAccess: secret, EncryptedSecret: secret,
	}))
	require.NoError(t, db.Insert(t.Context(), &cloudrunner.Pool{ID: 7, AccountID: 42, Name: "Pool A", Label: "linux-cloud"}))
	require.NoError(t, db.Insert(t.Context(), &cloudrunner.Lease{
		AccountID: 42, PoolID: 7, JobID: 192, RepoID: 4, TaskID: 47, InstanceID: "i-release", InstanceType: "test.small",
		State: cloudrunner.StateReleased, ReleaseReason: cloudrunner.ReasonCompleted, Outcome: cloudrunner.ResultFailure,
		CreatedUnix: 1000, StartedUnix: 1020, StoppedUnix: 1110, ReleasedUnix: 1120, HourlyMicros: 3000000, Currency: "CNY",
		BillingGroup: "arm-build", BilledHourlyMicros: 6_000_000, EgressLimitBytes: quota.BillingGB, EgressBytes: 500_000_000,
		EgressGBMicros: 1_000_000, EgressCostMicros: 800_000, EgressFinalUnix: 1111,
		EgressMonitorState: "complete", ProviderEgressBytes: 600_000_000, EgressTokenHash: secret,
		Provider: "aliyun", Region: "cn-test", Name: "instance-" + secret, Token: secret, RegistrationHash: secret, LastError: secret,
	}))
	require.NoError(t, db.Insert(t.Context(), &cloudrunner.Lease{
		AccountID: 42, PoolID: 7, JobID: 193, RepoID: 4, TaskID: 99, InstanceID: "i-active",
		State: cloudrunner.StateRunning, LastError: "instance lookup failed",
	}))

	web, resp := contexttest.MockContext(t, base+"&state=history&pool=7&account=42&instance_id=i-release&job_id=192", contexttest.MockContextOption{
		Render: templates.PageRenderer(), SessionStore: session.NewMockMemStore("admin-cloud"),
	})
	contexttest.LoadUser(t, web, 1)
	web.Data["SignedUser"], web.Data["IsSigned"], web.Data["IsAdmin"] = web.Doer, true, true
	web.Data["Link"], web.Data["PageData"] = web.Link, web.PageData
	CloudRunners(web)
	require.Equal(t, http.StatusOK, resp.Code)
	v, ok := web.Data["CloudInstances"].(*cloudInstanceView)
	require.True(t, ok)
	require.Len(t, v.Rows, 1)
	assert.EqualValues(t, 1, v.Total)
	assert.EqualValues(t, 2, v.Counts["all"])
	assert.EqualValues(t, 1, v.Counts["history"])
	assert.EqualValues(t, 1, v.Counts["active"])
	assert.Zero(t, v.Counts["failed"])
	assert.Equal(t, "00:02:00", v.Rows[0].Duration)
	assert.Equal(t, "¥0.5", v.Rows[0].Procurement.Total)
	assert.Equal(t, "¥0.65", v.Rows[0].Charge.Total)
	body := resp.Body.String()
	for _, want := range []string{"i-release", "test.small", "Cloud A", "Pool A", "/user5/repo4/actions/runs/791/jobs/192", "arm-build", "0.5 GB / 1 GB", "0.6 GB", "¥0.5", "¥0.65", "¥0.8 / GB", "</html>"} {
		assert.Contains(t, body, want)
	}
	assert.NotContains(t, body, "×")
	assert.NotContains(t, body, secret)
	assert.NotContains(t, body, "i-active")

	active, _ := contexttest.MockContext(t, base+"&state=active")
	contexttest.LoadUser(t, active, 1)
	require.NoError(t, cloudInstancesPage(active))
	current, ok := active.Data["CloudInstances"].(*cloudInstanceView)
	require.True(t, ok)
	rows := current.Rows
	require.Len(t, rows, 1)
	assert.Equal(t, "i-active", rows[0].InstanceID)
	assert.Equal(t, "instance lookup failed", rows[0].LastError)
	assert.Empty(t, rows[0].JobLink, "unrelated task ID")
}
