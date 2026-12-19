// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"net/http"
	"net/http/httptest"
	"testing"

	quota "gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/private"
	"gitea.dev/modules/web"
	"gitea.dev/services/context"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTrafficSSHGrowth(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	require.NoError(t, quota.SetPolicy(t.Context(), 1, quota.Policy{OwnerID: 2, Resource: "download_bytes", Mode: "hard", Limit: 7}, "test SSH limits"))
	newContext := func(rec *httptest.ResponseRecorder) *context.PrivateContext {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/internal/ssh/traffic", nil)
		return &context.PrivateContext{Base: context.NewBaseContextForTest(t, rec, req)}
	}
	post := func(ticket private.SSHTraffic) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		ctx := newContext(rec)
		web.SetForm(ctx, &ticket)
		ReportSSHTraffic(ctx)
		return rec
	}
	read := func(used, reserved int64) {
		u, err := quota.GetUsage(t.Context(), quota.Account{OwnerID: 2}, "download_bytes", "")
		require.NoError(t, err)
		assert.Equal(t, used, u.Used)
		assert.Equal(t, reserved, u.Reserved)
	}
	ticket := admitSSHTraffic(newContext(httptest.NewRecorder()), &repo_model.Repository{ID: 1, OwnerID: 2}, &user_model.User{ID: 2}, git.CmdVerbLfsTransfer, false)
	require.NotNil(t, ticket)
	require.True(t, ticket.ReservedDownload)
	read(0, 1)
	ticket.Held, ticket.Need = 1, 5
	resp := post(*ticket)
	require.Equal(t, http.StatusOK, resp.Code)
	assert.JSONEq(t, "7", resp.Body.String())
	read(0, 7)
	ticket.Held, ticket.Need = 7, 7
	assert.Equal(t, http.StatusOK, post(*ticket).Code)
	read(0, 7)
	ticket.Held, ticket.Need = 7, 8
	assert.Equal(t, http.StatusTooManyRequests, post(*ticket).Code)
	read(0, 7)
	ticket.Held, ticket.Need = 0, 0
	ticket.Event.DownloadBytes = 5
	assert.Equal(t, http.StatusOK, post(*ticket).Code)
	assert.Equal(t, http.StatusOK, post(*ticket).Code)
	read(5, 0)
}
