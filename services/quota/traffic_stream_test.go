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

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	quota "gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/reqctx"
	"gitea.dev/modules/translation"
	context_service "gitea.dev/services/context"
	quota_service "gitea.dev/services/quota"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func streamPolicy(t *testing.T, resource string, limit int64) {
	t.Helper()
	require.NoError(t, unittest.PrepareTestDatabase())
	require.NoError(t, quota.SetPolicy(t.Context(), 1, quota.Policy{OwnerID: 2, Resource: resource, Mode: "hard", Limit: limit}, "stream test"))
}

func TestTrafficDenialAccess(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	locale := translation.MockLocale{}
	transfer := quota_service.TrafficTransfer{Event: quota_service.TrafficEvent{OwnerID: 2, ActorID: 2}}
	usageOnly := func(path string) {
		t.Helper()
		message, reset := transfer.TrafficDenial(ctx, locale, false)
		require.False(t, reset.IsZero())
		assert.Contains(t, message, path+"?resource=download_bytes")
		assert.Contains(t, message, reset.Format(time.RFC3339))
		assert.NotContains(t, message, "quota.traffic.enterprise_request")
		assert.NotContains(t, message, "tab=requests")
	}
	usageOnly("user/settings/usage")
	transfer.Event.OwnerID = 3 // user2 owns org3
	usageOnly("org/org3/settings/usage")

	parent := &enterprise_model.Enterprise{Slug: "traffic-access", Name: "Traffic access", TimeZone: "UTC", CreatorID: 1}
	require.NoError(t, db.Insert(ctx, parent))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{OrgID: 3, EnterpriseID: parent.ID}))
	message, reset := transfer.TrafficDenial(ctx, locale, true)
	require.False(t, reset.IsZero())
	assert.Contains(t, message, "org/org3/settings/usage?resource=upload_bytes")
	assert.Contains(t, message, "quota.traffic.enterprise_request")
	assert.Contains(t, message, "org/org3/settings/usage?tab=requests&resource=upload_bytes&compose=1")
	assert.NotContains(t, message, "audience=site")

	for _, actor := range []int64{0, 4} {
		transfer.Event.ActorID = actor
		message, reset = transfer.TrafficDenial(ctx, locale, true)
		assert.True(t, reset.IsZero())
		assert.NotContains(t, message, "settings/usage")
	}
	transfer.Event.ActorID = 2
	_, err := db.DeleteByID[enterprise_model.Org](ctx, 3)
	require.NoError(t, err)
	usageOnly("org/org3/settings/usage")
}

func TestTrafficCNYDenial(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	card, err := quota.PricesAt(ctx, time.Now())
	require.NoError(t, err)
	card.UploadGBMicros, card.DownloadGBMicros = quota.CNYUnit, quota.CNYUnit
	require.NoError(t, quota.SavePrices(ctx, 1, *card, "meter uploads and downloads"))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 2, Resource: quota.CNYMicros, Mode: "disabled"}, "monthly CNY limit"))

	for _, tc := range []struct {
		method, source string
		actor          *user_model.User
	}{
		{http.MethodPut, "lfs", &user_model.User{ID: 2}},
		{http.MethodGet, "release", nil},
	} {
		t.Run(tc.method, func(t *testing.T) {
			rec := serveTraffic(t, tc.method, "", func(b *context_service.Base) {
				b.SetContextValue(translation.ContextKey, translation.MockLocale{})
				assert.False(t, b.MeterTraffic(tc.actor, 2, 1, tc.source))
			})
			assert.Equal(t, http.StatusTooManyRequests, rec.Code)
			assert.Equal(t, quota.CNYMicros, rec.Header().Get("X-Gitea-Quota-Resource"))
			assert.Contains(t, rec.Body.String(), "quota.traffic.cny_exceeded")
			assert.NotContains(t, rec.Body.String(), "quota.traffic.upload_exceeded")
			assert.NotContains(t, rec.Body.String(), "quota.traffic.download_exceeded")
			if tc.actor != nil {
				assert.Contains(t, rec.Body.String(), "user/settings/usage?resource=cny_micros")
				assert.NotEmpty(t, rec.Header().Get("X-Gitea-Quota-Reset"))
			} else {
				assert.NotContains(t, rec.Body.String(), "settings/usage")
				assert.Empty(t, rec.Header().Get("X-Gitea-Quota-Reset"))
			}
		})
	}
	transfer := quota_service.TrafficTransfer{Event: quota_service.TrafficEvent{OwnerID: 2, ActorID: 2, Source: "git_ssh"}}
	err = quota.Check(ctx, 2, "upload_bytes", 1)
	require.ErrorIs(t, err, quota.ErrExceeded)
	message, _ := transfer.TrafficDenial(ctx, translation.MockLocale{}, true, err)
	assert.Contains(t, message, "quota.traffic.cny_exceeded")
	assert.Contains(t, message, "?resource=cny_micros")
	message, _ = transfer.TrafficDenial(ctx, translation.MockLocale{}, true, quota.ErrExceeded)
	assert.Contains(t, message, "quota.traffic.upload_exceeded")
	assert.Contains(t, message, "?resource=upload_bytes")
}

func TestTrafficChunkedUpload(t *testing.T) {
	for _, tc := range []struct {
		name, path, source string
		readBeforeBind     bool
	}{
		{"package", "/v2/upload", "package", false},
		{"artifact", "/api/actions/upload", "artifact", false},
		{"git", "/user2/repo1.git/git-receive-pack", "git_http", false},
		{"form", "/api/v1/media", "attachment", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const limit = 65537
			streamPolicy(t, "upload_bytes", limit)
			rec := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(reqctx.NewRequestContextForTest(t), http.MethodPost, tc.path, strings.NewReader(strings.Repeat("x", limit+1024)))
			r.ContentLength = -1
			context_service.Traffic()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b := context_service.NewBaseContext(w, r)
				if tc.readBeforeBind {
					_, err := io.Copy(io.Discard, b.Req.Body)
					require.NoError(t, err)
					require.False(t, b.MeterTraffic(nil, 2, 1, tc.source))
					return
				}
				require.True(t, b.MeterTraffic(nil, 2, 1, tc.source))
				var gitCtx context.Context
				if tc.source == "git_http" {
					var cancel context.CancelFunc
					gitCtx, cancel = b.GitTrafficContext()
					defer cancel()
				}
				n, err := io.Copy(io.Discard, b.Req.Body)
				require.ErrorIs(t, err, quota.ErrExceeded)
				assert.Equal(t, int64(limit), n)
				_, err = b.Req.Body.Read(make([]byte, 1))
				require.ErrorIs(t, err, quota.ErrExceeded)
				if gitCtx != nil {
					assert.ErrorIs(t, gitCtx.Err(), context.Canceled)
				}
				// A handler's generic error page must not hide the quota response.
				b.PlainText(http.StatusInternalServerError, "storage error")
			})).ServeHTTP(rec, r)
			assert.Equal(t, http.StatusTooManyRequests, rec.Code)
			assert.Equal(t, "upload_bytes", rec.Header().Get("X-Gitea-Quota-Resource"))
			assert.Empty(t, rec.Header().Get("X-Gitea-Quota-Reset"))
			assert.NotContains(t, rec.Body.String(), "storage error")
			u := trafficUsage(t, "upload_bytes")
			if tc.readBeforeBind {
				assert.Equal(t, int64(limit+1024), u.Used)
			} else {
				assert.Equal(t, int64(limit+1), u.Used)
			}
			assert.Zero(t, u.Reserved)
		})
	}
}

func TestTrafficChunkedUploadExact(t *testing.T) {
	streamPolicy(t, "upload_bytes", 5)
	rec := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(reqctx.NewRequestContextForTest(t), http.MethodPut, "/package", strings.NewReader("12345"))
	r.ContentLength = -1
	context_service.Traffic()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := context_service.NewBaseContext(w, r)
		require.True(t, b.MeterTraffic(nil, 2, 1, "package"))
		data, err := io.ReadAll(b.Req.Body)
		require.NoError(t, err)
		assert.Equal(t, "12345", string(data))
		b.PlainText(http.StatusCreated, "accepted")
	})).ServeHTTP(rec, r)
	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, int64(5), trafficUsage(t, "upload_bytes").Used)
	assert.Zero(t, trafficUsage(t, "upload_bytes").Reserved)
}

func TestTrafficUnknownDownload(t *testing.T) {
	streamPolicy(t, "download_bytes", 8)
	rec := serveTraffic(t, http.MethodGet, "", func(b *context_service.Base) {
		require.True(t, b.MeterTraffic(&user_model.User{ID: 2}, 2, 1, "artifact"))
		b.Status(http.StatusOK)
		n, err := b.Write([]byte("123456789"))
		assert.Zero(t, n)
		require.ErrorIs(t, err, quota.ErrExceeded)
	})
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.NotContains(t, rec.Body.String(), "123456789")
	assert.NotEmpty(t, rec.Header().Get("X-Gitea-Quota-Reset"))
	assert.Zero(t, trafficUsage(t, "download_bytes").Used)
	assert.Zero(t, trafficUsage(t, "download_bytes").Reserved)

	rec = serveTraffic(t, http.MethodGet, "", func(b *context_service.Base) {
		token := user_model.NewTokenExtDoerData(user_model.CredentialAccessToken, 1, "public-only,read:repository")
		require.True(t, b.MeterTraffic(&user_model.User{ID: 2, IsAdmin: true, ExtDoerData: token}, 2, 1, "api"))
		_, err := b.Write([]byte("123456789"))
		require.ErrorIs(t, err, quota.ErrExceeded)
	})
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Empty(t, rec.Header().Get("X-Gitea-Quota-Reset"))
	assert.NotContains(t, rec.Body.String(), "/user/settings/usage")

	rec = serveTraffic(t, http.MethodGet, "", func(b *context_service.Base) {
		require.True(t, b.MeterTraffic(nil, 2, 1, "release"))
		b.Status(http.StatusPartialContent)
		_, err := b.Write([]byte("12345"))
		require.NoError(t, err)
		_, err = b.Write([]byte("678"))
		require.NoError(t, err)
	})
	assert.Equal(t, http.StatusPartialContent, rec.Code)
	assert.Equal(t, "12345678", rec.Body.String())
	assert.Equal(t, int64(8), trafficUsage(t, "download_bytes").Used)
	assert.Zero(t, trafficUsage(t, "download_bytes").Reserved)
}

func TestTrafficInterruptedDownload(t *testing.T) {
	streamPolicy(t, "download_bytes", 8)
	// Exercise the wire: a client must see a stream error instead of a clean
	// EOF or a quota error page appended to the first part of a Git pack.
	handler := context_service.Traffic()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := context_service.NewBaseContext(w, r)
		if !b.MeterTraffic(nil, 2, 1, "git_http") {
			return
		}
		gitCtx, cancel := b.GitTrafficContext()
		defer cancel()
		b.Status(http.StatusOK)
		_, err := b.Write([]byte("abcde"))
		assert.NoError(t, err)
		b.Resp.Flush()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, err := b.Write([]byte("fghi"))
			assert.ErrorIs(t, err, quota.ErrExceeded)
		}()
		<-done
		assert.ErrorIs(t, gitCtx.Err(), context.Canceled)
	}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, done := reqctx.NewRequestContext(r.Context(), "test stream")
		defer done()
		handler.ServeHTTP(w, r.WithContext(ctx))
	}))
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/user2/repo1.git/git-upload-pack", nil)
	require.NoError(t, err)
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.Error(t, err)
	assert.Equal(t, "abcde", string(data))
	assert.Equal(t, int64(5), trafficUsage(t, "download_bytes").Used)
	assert.Zero(t, trafficUsage(t, "download_bytes").Reserved)
}

func TestTrafficRecoveryAndLogs(t *testing.T) {
	streamPolicy(t, "upload_bytes", 1)
	serveTraffic(t, http.MethodDelete, "delete", func(b *context_service.Base) {
		require.True(t, b.MeterTraffic(nil, 2, 1, "api"))
		_, err := io.Copy(io.Discard, b.Req.Body)
		require.NoError(t, err)
		b.Status(http.StatusNoContent)
	})
	serveTraffic(t, http.MethodPost, "job log", func(b *context_service.Base) {
		context_service.MeterRunnerLog(b, 2, 1, 30, 40)
		_, err := io.Copy(io.Discard, b.Req.Body)
		require.NoError(t, err)
		b.Status(http.StatusOK)
	})
	assert.Equal(t, int64(13), trafficUsage(t, "upload_bytes").Used)
	assert.Zero(t, trafficUsage(t, "upload_bytes").Reserved)
}

func TestTrafficStreamServiceFailure(t *testing.T) {
	reader := quota_service.TrafficReader{Reader: strings.NewReader("12345"), Window: &quota_service.TrafficWindow{
		Held: 2, Grow: func(held, need int64) (int64, error) {
			return 0, context.DeadlineExceeded
		},
	}}
	data, err := io.ReadAll(&reader)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, "12", string(data))
	assert.Equal(t, int64(3), reader.Received.Load())
}

func TestTrafficRenewExistingWindow(t *testing.T) {
	renewals := 0
	window := &quota_service.TrafficWindow{
		Held: 20, Renewed: time.Now().Add(-3 * time.Hour),
		Grow: func(held, need int64) (int64, error) {
			renewals++
			assert.Equal(t, int64(20), held)
			assert.Equal(t, held, need)
			return held, nil
		},
	}
	require.NoError(t, window.Ensure(3))
	require.NoError(t, window.Ensure(6))
	assert.Equal(t, 1, renewals)
}
