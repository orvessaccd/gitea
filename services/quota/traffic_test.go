// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	quota "gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/reqctx"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	context_service "gitea.dev/services/context"
	quota_service "gitea.dev/services/quota"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	unittest.MainTest(m)
}

func trafficUsage(t *testing.T, resource string) quota.Usage {
	t.Helper()
	usage, err := quota.GetUsage(t.Context(), quota.Account{OwnerID: 2}, resource, "")
	require.NoError(t, err)
	return usage
}

func TestTrafficImport(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	line := `{"request_id":"store:range:1","owner_id":2,"repo_id":1,"actor_id":3,"upload_bytes":30,"download_bytes":90,"source":"object","start":"2025-01-31T23:59:59Z","at":"2025-02-01T00:00:02Z"}`
	n, err := quota_service.ImportTraffic(ctx, strings.NewReader(line+"\n"+line+"\n{}\n"))
	assert.Equal(t, 2, n)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	account := quota.Account{OwnerID: 2}
	for _, tc := range []struct {
		month, resource string
		want            int64
	}{
		{"2025-01", "upload_bytes", 10},
		{"2025-02", "upload_bytes", 20},
		{"2025-01", "download_bytes", 30},
		{"2025-02", "download_bytes", 60},
	} {
		usage, err := quota.GetUsage(ctx, account, tc.resource, tc.month)
		require.NoError(t, err)
		assert.Equal(t, tc.want, usage.Used)
	}
	for _, invalid := range []string{
		strings.Replace(line, `"repo_id":1`, `"repo_id":99999999`, 1),
		strings.Replace(line, `"owner_id":2`, `"owner_id":1`, 1),
		strings.Replace(line, "store:range:1", "host?token=do-not-store", 1),
		strings.Replace(line, `"download_bytes":90`, `"download_bytes":-1`, 1),
		strings.Replace(line, "object", "unknown", 1),
		strings.Replace(line, "2025-02-01", "2025-01-01", 1),
		"{",
	} {
		_, err := quota_service.ImportTraffic(ctx, strings.NewReader(invalid))
		require.ErrorIs(t, err, util.ErrInvalidArgument)
	}
}

func serveTraffic(t *testing.T, method, body string, handler func(*context_service.Base)) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(reqctx.NewRequestContextForTest(t), method, "/user2/repo1/raw/latest/file", strings.NewReader(body))
	r.Header.Set("X-Gitea-Traffic-ID", "forged")
	context_service.Traffic()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler(context_service.NewBaseContext(w, r))
	})).ServeHTTP(recorder, r)
	return recorder
}

func TestTrafficHTTP(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 2, Resource: "download_bytes", Mode: "hard", Limit: 8}, "test traffic"))
	request := func() *httptest.ResponseRecorder {
		return serveTraffic(t, http.MethodGet, "", func(b *context_service.Base) {
			if !b.MeterTraffic(nil, 2, 1, "lfs") {
				return
			}
			assert.False(t, context_service.AllowDirectTraffic(b))
			assert.True(t, b.MeterTraffic(nil, 2, 1, "web"))
			b.Resp.Header().Set("Content-Length", "5")
			b.Resp.WriteHeader(http.StatusPartialContent)
			_, _ = b.Write([]byte("range"))
		})
	}
	first := request()
	assert.Equal(t, http.StatusPartialContent, first.Code)
	key := first.Header().Get("X-Gitea-Traffic-ID")
	require.NotEmpty(t, key)
	assert.NotEqual(t, "forged", key)
	require.NoError(t, quota_service.ImportTrafficEvent(ctx, quota_service.TrafficEvent{
		RequestID: key, Source: "gateway", At: time.Now(), OwnerID: 2, RepoID: 1, DownloadBytes: 5,
	}))
	assert.Equal(t, int64(5), trafficUsage(t, "download_bytes").Used)
	second := request()
	assert.Equal(t, http.StatusTooManyRequests, second.Code)
	assert.NotEqual(t, key, second.Header().Get("X-Gitea-Traffic-ID"))
	assert.Empty(t, second.Header().Get("Content-Length"))
	assert.Equal(t, "download_bytes", second.Header().Get("X-Gitea-Quota-Resource"))
	after := trafficUsage(t, "download_bytes")
	assert.Equal(t, int64(5), after.Used)
	assert.Zero(t, after.Reserved)

	serveTraffic(t, http.MethodPost, "request", func(b *context_service.Base) {
		require.True(t, b.MeterArtifactTraffic(2, 1, 3, 4, false, true))
		assert.False(t, context_service.AllowDirectTraffic(b))
		_, _ = io.Copy(io.Discard, b.Req.Body)
		b.PlainText(http.StatusOK, "signed URL")
	})
	assert.Equal(t, int64(5), trafficUsage(t, "download_bytes").Used)
	assert.Zero(t, trafficUsage(t, "upload_bytes").Used)

	serveTraffic(t, http.MethodGet, "", func(b *context_service.Base) {
		require.True(t, b.MeterTraffic(&user_model.User{ID: 1, IsAdmin: true}, 2, 1, "api"))
		b.PlainText(http.StatusOK, "export")
	})
	assert.Equal(t, int64(11), trafficUsage(t, "download_bytes").Used)
}

func TestTrafficUpload(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 2, Resource: "upload_bytes", Mode: "hard", Limit: 6}, "test upload"))
	serveTraffic(t, http.MethodPut, "123456", func(b *context_service.Base) {
		require.True(t, b.MeterTraffic(nil, 2, 1, "package"))
		_, err := io.CopyN(io.Discard, b.Req.Body, 3)
		require.NoError(t, err)
		b.Status(http.StatusBadRequest)
	})
	usage := trafficUsage(t, "upload_bytes")
	assert.Equal(t, int64(3), usage.Used)
	assert.Zero(t, usage.Reserved)
	blocked := serveTraffic(t, http.MethodPut, "1234", func(b *context_service.Base) {
		assert.False(t, b.MeterTraffic(nil, 2, 1, "lfs"))
		assert.True(t, b.Written())
	})
	assert.Equal(t, http.StatusTooManyRequests, blocked.Code)
	transfer := quota_service.TrafficTransfer{Event: quota_service.TrafficEvent{
		RequestID: "git-ssh-1", OwnerID: 2, RepoID: 1, Source: "git_ssh", Start: time.Now(),
	}}
	require.NoError(t, transfer.Admit(ctx, true, -1))
	transfer.Event.At = time.Now()
	transfer.Event.UploadBytes = 7
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.NoError(t, transfer.Finish(canceled))
	require.NoError(t, transfer.Finish(canceled))
	usage = trafficUsage(t, "upload_bytes")
	assert.Equal(t, int64(10), usage.Used)
	assert.Zero(t, usage.Reserved)
	assert.ErrorIs(t, quota.Check(ctx, 2, "upload_bytes", 1), quota.ErrExceeded)
}

func TestTrafficAuthorizedRoutes(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	root := web.NewRouter()
	root.BeforeRouting(context_service.Traffic())
	api := web.NewRouter()
	api.AfterRouting(context_service.APIContexter())
	api.BeforeHandler(context_service.MeterAccountAPI)
	api.Get("/users/{username}/repos", func(ctx *context_service.APIContext) {
		ctx.ContextUser = &user_model.User{ID: 2}
		ctx.Doer = &user_model.User{ID: 3}
	}, func(ctx *context_service.APIContext) {
		ctx.PlainText(http.StatusOK, "list")
	})
	api.Group("/repos/{username}/{reponame}", func() {
		api.Get("/actions/jobs/{id}/logs", func(ctx *context_service.APIContext) {
			ctx.PlainText(http.StatusOK, "12345")
		})
		api.Get("/raw/*", func(ctx *context_service.APIContext) {
			t.Fatal("over-limit raw handler was reached")
		})
		api.Get("/private", func(ctx *context_service.APIContext) { ctx.APIErrorNotFound() }, func(ctx *context_service.APIContext) {
			t.Fatal("private handler was reached")
		})
		api.Delete("/actions/artifacts/{id}", func(ctx *context_service.APIContext) { ctx.Status(http.StatusNoContent) })
	}, func(ctx *context_service.APIContext) {
		ctx.Repo.Repository = &repo_model.Repository{ID: 1, OwnerID: 2}
		ctx.Doer = &user_model.User{ID: 3}
	})
	root.Mount("/api/v1", api)
	rec := httptest.NewRecorder()
	root.ServeHTTP(rec, httptest.NewRequestWithContext(reqctx.NewRequestContextForTest(t), http.MethodGet, "/api/v1/users/user2/repos", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int64(4), trafficUsage(t, "download_bytes").Used)
	actorUsage, err := quota.GetUsage(t.Context(), quota.Account{OwnerID: 3}, "download_bytes", "")
	require.NoError(t, err)
	assert.Zero(t, actorUsage.Used)
	request := func(method, path string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(reqctx.NewRequestContextForTest(t), method, "/api/v1/repos/user2/repo1/"+path, nil)
		root.ServeHTTP(recorder, r)
		return recorder
	}
	first := request(http.MethodGet, "actions/jobs/8/logs")
	require.Equal(t, http.StatusOK, first.Code)
	filter := quota.EventFilter{Account: quota.Account{OwnerID: 2}, RepoID: 1, ActorID: 3, Resource: "download_bytes", Source: "log"}
	events, total, err := quota.ListEvents(t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	assert.Equal(t, int64(5), events[0].Amount)
	require.NoError(t, quota.SetPolicy(t.Context(), 1, quota.Policy{OwnerID: 2, Resource: "download_bytes", Mode: "hard", Limit: 9}, "test route"))
	assert.Equal(t, http.StatusTooManyRequests, request(http.MethodGet, "raw/settings/lfs").Code)
	hidden := request(http.MethodGet, "private")
	assert.Equal(t, http.StatusNotFound, hidden.Code)
	assert.Empty(t, hidden.Header().Get("X-Gitea-Quota-Resource"))
	assert.Equal(t, http.StatusNoContent, request(http.MethodDelete, "actions/artifacts/8").Code)
}

func TestTrafficChunkedLFS(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	require.NoError(t, quota.SetPolicy(t.Context(), 1, quota.Policy{OwnerID: 2, Resource: "upload_bytes", Mode: "hard", Limit: 5}, "LFS upload"))
	router := web.NewRouter()
	router.BeforeRouting(context_service.Traffic())
	router.AfterRouting(context_service.APIContexter())
	router.Put("/objects/{oid}/{size}", func(ctx *context_service.APIContext) {
		require.False(t, ctx.MeterTraffic(nil, 2, 1, "lfs"))
	})
	rec := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(reqctx.NewRequestContextForTest(t), http.MethodPut, "/objects/oid/12", strings.NewReader("data"))
	r.ContentLength = -1
	router.ServeHTTP(rec, r)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "application/vnd.git-lfs+json", rec.Header().Get("Content-Type"))
	assert.Zero(t, trafficUsage(t, "upload_bytes").Used)
}
