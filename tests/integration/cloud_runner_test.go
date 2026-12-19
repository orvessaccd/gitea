// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/json"
	"gitea.dev/modules/test"
	"gitea.dev/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCloudRunnerAdmin(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	admin := loginUser(t, "user1")
	user := loginUser(t, "user2")
	const path = "/-/AdminTools/cloud-runners"
	user.MakeRequest(t, NewRequest(t, "GET", path), http.StatusForbidden)
	admin.MakeRequest(t, NewRequest(t, "GET", path+"?tab=invalid"), http.StatusNotFound)
	for _, tab := range []string{"instances", "accounts", "pools", "pricing"} {
		resp := admin.MakeRequest(t, NewRequest(t, "GET", path+"?tab="+tab), http.StatusOK)
		page := resp.Body.String()
		require.True(t, test.IsNormalPageCompleted(page), tab)
		assert.Contains(t, page, path+"?tab=pricing")
		assert.Contains(t, page, "/-/AdminTools/quotas?tab=runtime")
		assert.NotContains(t, page, "#ZgotmplZ")
		assert.Contains(t, resp.Header().Get("Cache-Control"), "no-store")
	}
	for _, url := range []string{"/-/AdminTools/quotas?tab=runtime", "/-/AdminTools/quotas?tab=policies&owner=2"} {
		resp := admin.MakeRequest(t, NewRequest(t, "GET", url), http.StatusOK)
		assert.True(t, test.IsNormalPageCompleted(resp.Body.String()))
	}
	resp := user.MakeRequest(t, NewRequest(t, "GET", "/user/settings/usage?tab=runtime"), http.StatusOK)
	assert.True(t, test.IsNormalPageCompleted(resp.Body.String()))
	assert.NotContains(t, resp.Body.String(), `data-modal-operation="runtime-approve"`)

	// Local estimates do not require credentials, create a pool or trigger provisioning.
	const calculator = path + "?tab=pricing"
	form := map[string]string{
		"action": "estimate", "currency": "CNY", "spot": "0.6", "long": "1.2",
		"mode": "aligned", "aligned": "0.75", "task": "600", "instance": "720",
		"egress_cost": "0.4", "egress": "0.2",
	}
	user.MakeRequest(t, NewRequestWithValues(t, "POST", calculator, form), http.StatusForbidden)
	resp = admin.MakeRequest(t, NewRequestWithValues(t, "POST", calculator, form), http.StatusOK)
	var data map[string]any
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &data))
	assert.Equal(t, "0.2", data["cost"])
	assert.Equal(t, "0.75", data["groupHourly"])
	assert.Equal(t, "0.325", data["charge"])
	assert.Equal(t, "1", data["limitGB"])
	assert.Equal(t, "1", data["egressPrice"])
	user.MakeRequest(t, NewRequest(t, "GET", "/-/AdminTools/prices"), http.StatusForbidden)
	for _, target := range []string{"/-/prices", "/-/AdminTools/prices"} {
		resp = admin.MakeRequest(t, NewRequest(t, "GET", target), http.StatusOK)
		require.True(t, test.IsNormalPageCompleted(resp.Body.String()))
		assert.Contains(t, resp.Body.String(), "<table")
	}
	resp = user.MakeRequest(t, NewRequest(t, "GET", "/-/prices"), http.StatusOK)
	assert.NotContains(t, resp.Body.String(), `name="egress_limit_gb"`)
	unittest.AssertNotExistsBean(t, &cloudrunner.Pool{})
	unittest.AssertNotExistsBean(t, &cloudrunner.Lease{})
}

func TestCloudRunnerEgress(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	ctx := t.Context()
	token, hash := cloudrunner.NewEgressToken()
	now := time.Now().Unix()
	lease := &cloudrunner.Lease{
		State: cloudrunner.StateRunning, RepoID: 1, OwnerID: 2, JobID: 105, TaskID: 91, RunnerID: 12,
		CreatedUnix: now - 45, StartedUnix: now - 30, ReservedUntilUnix: now + 3600,
		EgressLimitBytes: quota.BillingGB, EgressGBMicros: quota.CNYUnit, EgressTokenHash: hash,
	}
	require.NoError(t, db.Insert(ctx, lease))
	post := func(auth string, bytes int64, final bool, status int) {
		t.Helper()
		req := NewRequestWithJSON(t, "POST", "/api/actions/runner/egress", map[string]any{"bytes": bytes, "final": final})
		req.Header.Set("Authorization", "Bearer "+auth)
		MakeRequest(t, req, status)
	}
	post(strings.Repeat("a", 64), 2000, false, http.StatusUnauthorized)
	post(token, -1, false, http.StatusBadRequest)
	post(token, 500_000_000, false, http.StatusNoContent)
	post(token, 500_000_000, false, http.StatusNoContent)
	post(token, 200_000_000, false, http.StatusNoContent)
	post(token, quota.BillingGB, true, http.StatusConflict)
	post(token, quota.BillingGB, true, http.StatusConflict)
	updated, err := cloudrunner.GetLease(ctx, lease.ID)
	require.NoError(t, err)
	assert.True(t, updated.EgressLimited)
	assert.Positive(t, updated.EgressFinalUnix)
	assert.EqualValues(t, quota.BillingGB, updated.EgressBytes)
	for resource, expected := range map[string]int64{quota.RunnerEgressBytes: quota.BillingGB, quota.CNYMicros: quota.CNYUnit, "download_bytes": 0} {
		u, err := quota.GetUsage(ctx, quota.Account{OwnerID: 2}, resource, "")
		require.NoError(t, err)
		assert.Equal(t, expected, u.Used, resource)
	}
}
