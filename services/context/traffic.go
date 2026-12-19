// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package context

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	quota_model "gitea.dev/models/quota"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/json"
	"gitea.dev/modules/log"
	"gitea.dev/modules/translation"
	"gitea.dev/modules/util"
	quota_service "gitea.dev/services/quota"

	"github.com/go-chi/chi/v5"
)

type trafficKey struct{}

type trafficBody struct {
	quota_service.TrafficReader
	io.Closer
}

type trafficResponse struct {
	*Response
	req                    *http.Request
	body                   trafficBody
	transfer               quota_service.TrafficTransfer
	download               *quota_service.TrafficWindow
	pending                int
	abort                  bool
	hideDetails            bool
	grant, denied, checked bool
}

// Traffic must run after request setup, outside compression and body decoders.
// Assignment hooks bind the authenticated resource instead of trusting URL names.
func Traffic() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead || r.Method == http.MethodOptions || strings.HasPrefix(r.URL.Path, "/api/internal/") || strings.HasPrefix(r.URL.Path, "/assets/") {
				next.ServeHTTP(w, r)
				return
			}
			meter := &trafficResponse{Response: WrapResponseWriter(w), req: r}
			meter.transfer.Event.Start = time.Now()
			r = r.WithContext(context.WithValue(r.Context(), trafficKey{}, meter))
			if r.Body != nil && r.Body != http.NoBody {
				meter.body.Reader, meter.body.Closer = r.Body, r.Body
				r.Body = &meter.body
			}
			defer meter.finish()
			next.ServeHTTP(meter, r)
			meter.complete()
		})
	}
}

func (m *trafficResponse) finish() {
	event := &m.transfer.Event
	if event.OwnerID <= 0 {
		return
	}
	event.At = time.Now()
	status := m.WrittenStatus()
	if !m.grant {
		event.UploadBytes = m.body.Received.Load()
		if (!m.denied || m.abort) && (status < 300 || status >= 400) {
			event.DownloadBytes = int64(m.WrittenSize())
		}
	}
	if err := m.transfer.Finish(m.req.Context()); err != nil {
		log.Error("Record traffic %q: %v", event.RequestID, err)
	}
}

func (m *trafficResponse) reject(err error, resource string) {
	if m.denied {
		return
	}
	m.denied = true
	if m.Response.WrittenStatus() != 0 {
		// Once the status is committed an error page would corrupt the body.
		// Signal an incomplete response from the HTTP goroutine in complete.
		m.abort = true
		if !errors.Is(err, quota_model.ErrExceeded) {
			log.Error("Check streaming %s quota: %v", resource, err)
		}
		return
	}
	h := m.Header()
	for _, key := range []string{"Content-Length", "Content-Encoding", "Content-Type", "Content-Disposition", "Content-Range", "ETag", "Location"} {
		h.Del(key)
	}
	h.Set("Cache-Control", "no-store")
	status := http.StatusServiceUnavailable
	if errors.Is(err, quota_model.ErrExceeded) {
		h.Set("X-Gitea-Quota-Resource", util.IfZero(quota_model.ExceededResource(err), resource))
		status = http.StatusTooManyRequests
	} else {
		log.Error("Check %s quota: %v", resource, err)
	}
	message := http.StatusText(status)
	if locale, ok := m.req.Context().Value(translation.ContextKey).(translation.Locale); ok {
		if status == http.StatusTooManyRequests {
			var reset time.Time
			transfer := m.transfer
			if m.hideDetails {
				transfer.Event.ActorID = 0
			}
			message, reset = transfer.TrafficDenial(m.req.Context(), locale, resource == "upload_bytes", err)
			if !reset.IsZero() {
				h.Set("X-Gitea-Quota-Reset", reset.Format(time.RFC3339))
			}
		} else {
			message = locale.TrString("quota.traffic.unavailable")
		}
	}
	if strings.HasPrefix(m.req.URL.Path, "/api/") || m.transfer.Event.Source == "lfs" {
		h.Set("Content-Type", util.Iif(m.transfer.Event.Source == "lfs", "application/vnd.git-lfs+json", "application/json"))
		m.Response.WriteHeader(status)
		_ = json.MarshalWriteRelaxed(m.Response, map[string]string{"message": message})
		return
	}
	http.Error(m.Response, message, status)
}

// A range, object or archive may only reveal its size when writing headers.
// Increase the existing reservation before sending any part of the payload.
func (m *trafficResponse) checkLength(status int) {
	if m.checked || m.denied || m.download == nil {
		return
	}
	m.checked = true
	if status < 200 || status >= 300 {
		m.download = nil
		return
	}
	if length, err := strconv.ParseInt(m.Header().Get("Content-Length"), 10, 64); err == nil && length > 1 {
		if err := m.transfer.Admit(m.req.Context(), false, length); err != nil {
			m.reject(err, "download_bytes")
		} else {
			m.download.Held = length
		}
	}
}

func (m *trafficResponse) checkUpload() {
	if err := m.body.Window.Err(); err != nil {
		m.reject(err, "upload_bytes")
	}
}

func (m *trafficResponse) commit() {
	if m.pending != 0 && !m.denied {
		m.Response.WriteHeader(m.pending)
		m.pending = 0
	}
}

func (m *trafficResponse) complete() {
	m.checkUpload()
	m.commit()
	if m.abort {
		// A writer may run inside os/exec. Only the HTTP serving goroutine
		// can ask net/http to close a partial response or reset its stream.
		panic(http.ErrAbortHandler)
	}
}

func (m *trafficResponse) WriteHeader(status int) {
	m.checkUpload()
	if m.denied || m.pending != 0 || m.Response.WrittenStatus() != 0 {
		return
	}
	m.checkLength(status)
	if m.download != nil && !m.denied && m.Header().Get("Content-Length") == "" {
		// Defer sending a successful unknown-length status until the first
		// write so a denial before sending anything can still return 429.
		m.pending = status
		return
	}
	if !m.denied {
		m.Response.WriteHeader(status)
	}
}

func (m *trafficResponse) Flush() {
	m.checkUpload()
	if m.Response.WrittenStatus() == 0 && m.pending == 0 {
		m.WriteHeader(http.StatusOK)
	}
	m.commit()
	m.Response.Flush()
}

func (m *trafficResponse) Write(p []byte) (int, error) {
	m.checkUpload()
	m.checkLength(http.StatusOK)
	if m.denied {
		return 0, io.ErrClosedPipe
	}
	if err := m.download.Ensure(int64(m.WrittenSize()) + int64(len(p))); err != nil {
		m.reject(err, "download_bytes")
		return 0, err
	}
	m.commit()
	return m.Response.Write(p)
}

func trafficFromContext(ctx context.Context) *trafficResponse {
	m, _ := ctx.Value(trafficKey{}).(*trafficResponse)
	return m
}

func (m *trafficResponse) bind(e quota_service.TrafficEvent) {
	e.RequestID = util.FastCryptoRandomHex(32)
	e.Start = m.transfer.Event.Start
	m.transfer.Event = e
	m.Header().Set("X-Gitea-Traffic-ID", e.RequestID)
}

func (m *trafficResponse) begin(e quota_service.TrafficEvent, upload, exempt, grant bool) bool {
	if m == nil || e.OwnerID <= 0 {
		return true
	}
	if m.transfer.Event.OwnerID != 0 {
		return !m.denied
	}
	m.bind(e)
	m.grant = grant
	if exempt || trafficRecovery(m.req) {
		return true
	}
	size := int64(1)
	if upload && !grant {
		// Some routes have already parsed a form before owner assignment.
		size = max(size, m.req.ContentLength, m.body.Received.Load())
		// Chunked LFS uploads declare the object length in the route.
		if e.Source == "lfs" && m.req.Method == http.MethodPut {
			if objectSize, err := strconv.ParseInt(chi.URLParam(m.req, "size"), 10, 64); err == nil {
				size = max(size, objectSize)
			}
		}
	}
	var err error
	if grant {
		err = m.transfer.CheckGrant(m.req.Context(), upload)
	} else {
		err = m.transfer.Admit(m.req.Context(), upload, size)
	}
	if err != nil {
		m.reject(err, util.Iif(upload, "upload_bytes", "download_bytes"))
		return false
	}
	if m.transfer.ReservedUpload || m.transfer.ReservedDownload {
		window := &quota_service.TrafficWindow{
			Held:    size,
			Renewed: time.Now(),
			Grow: func(held, need int64) (int64, error) {
				ctx, cancel := context.WithTimeout(m.req.Context(), 10*time.Second)
				defer cancel()
				return m.transfer.ExpandTraffic(ctx, upload, held, need)
			},
		}
		if upload {
			m.body.Window = window
		} else {
			m.download = window
		}
	}
	return true
}

// GitTrafficContext stops Git on a denied pack read/write. Closing the input
// pipe alone would look like a normal end of input to a subprocess.
func (b *Base) GitTrafficContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(b)
	if m := trafficFromContext(b); m != nil {
		if m.body.Window != nil {
			m.body.Window.Cancel = cancel
		}
		if m.download != nil {
			m.download.Cancel = cancel
		}
	}
	return ctx, cancel
}

// Management and cleanup must remain reachable at zero balance. Match only
// router patterns: a raw file called "delete" is still a regular download.
func trafficRecovery(req *http.Request) bool {
	if req.Method == http.MethodDelete {
		return true
	}
	route := chi.RouteContext(req.Context())
	if route == nil {
		return false
	}
	pattern := route.RoutePattern()
	if strings.HasSuffix(pattern, "/{reponame}/settings") || strings.HasSuffix(pattern, "/settings/lfs") {
		return true
	}
	if req.Method != http.MethodPost {
		return false
	}
	return strings.HasSuffix(pattern, "/delete") || strings.HasSuffix(pattern, "/remove") ||
		strings.HasSuffix(pattern, "/cleanup") || strings.HasSuffix(pattern, "/upload-remove") ||
		strings.HasSuffix(pattern, "/delete/{oid}") || strings.Contains(pattern, "/{editor_action:_delete}/")
}

func (b *Base) MeterTraffic(doer *user_model.User, ownerID, repoID int64, source string) bool {
	if b == nil || b.Req == nil || b.RequestContext == nil {
		return true
	}
	upload := b.Req.Method != http.MethodGet
	if source == "git_http" {
		upload = strings.HasSuffix(b.Req.URL.Path, "/git-receive-pack")
	}
	return b.startTraffic(doer, quota_service.TrafficEvent{OwnerID: ownerID, RepoID: repoID, Source: source}, upload, false)
}

func (b *Base) SetTrafficSource(source string) {
	if b == nil || b.RequestContext == nil {
		return
	}
	if m := trafficFromContext(b); m != nil {
		m.transfer.Event.Source = source
	}
}

func (b *Base) startTraffic(doer *user_model.User, event quota_service.TrafficEvent, upload, grant bool) bool {
	if b == nil || b.RequestContext == nil {
		return true
	}
	if doer != nil {
		event.ActorID = max(doer.ID, 0)
		if taskID, ok := user_model.GetActionsUserTaskID(doer); ok {
			event.TaskID = taskID
		}
	}
	m := trafficFromContext(b)
	if m != nil && m.transfer.Event.OwnerID == 0 && doer != nil {
		// A repository-scoped credential does not grant access to the
		// account's billing details, even if its owner holds that role.
		_, m.hideDetails = user_model.GetDoerTokenScope(doer)
	}
	if !m.begin(event, upload, user_model.DoerIsSiteAdminFullAccess(doer), grant) {
		// A gzip or template wrapper may have its own response status.
		if !b.Written() {
			b.Status(m.WrittenStatus())
		}
		return false
	}
	return true
}

func (b *Base) MeterLFSGrant(doer *user_model.User, ownerID, repoID int64, upload bool) bool {
	return b.startTraffic(doer, quota_service.TrafficEvent{OwnerID: ownerID, RepoID: repoID, Source: "lfs"}, upload, true)
}

// The route pattern, unlike the raw path, excludes user-controlled file names.
func repoTrafficSource(ctx context.Context, base string) string {
	route := chi.RouteContext(ctx)
	if route == nil {
		return base
	}
	pattern := route.RoutePattern()
	switch {
	case strings.Contains(pattern, "/releases/") && (strings.Contains(pattern, "/assets") || strings.Contains(pattern, "/attachments") || strings.Contains(pattern, "/download/")):
		return "release"
	case strings.Contains(pattern, "/attachments") || strings.Contains(pattern, "/assets"):
		return "attachment"
	case strings.Contains(pattern, "/artifacts"):
		return "artifact"
	case strings.HasSuffix(pattern, "/logs"):
		return "log"
	case strings.Contains(pattern, "/lfs/"):
		return "lfs"
	}
	return base
}

// MeterAccountWeb runs after visibility checks. Deliberately leave management,
// personal settings, login, unrelated global pages and static assets unbound.
func MeterAccountWeb(ctx *Context) {
	if ctx.Repo != nil && ctx.Repo.Repository != nil {
		repo := ctx.Repo.Repository
		ctx.MeterTraffic(ctx.Doer, repo.OwnerID, repo.ID, repoTrafficSource(ctx, "web"))
		return
	}
	if ctx.ContextUser == nil || ctx.Package != nil {
		return
	}
	route := chi.RouteContext(ctx)
	if route == nil {
		return
	}
	pattern := route.RoutePattern()
	if strings.Contains(pattern, "/settings") || strings.Contains(pattern, "/quotas") || strings.Contains(pattern, "/usage") {
		return
	}
	if pattern == "/{username}" || strings.HasPrefix(pattern, "/-/ownername.") ||
		strings.HasPrefix(pattern, "/org/{org}/") || strings.HasPrefix(pattern, "/{username}/-/") {
		ctx.MeterTraffic(ctx.Doer, ctx.ContextUser.ID, 0, "web")
	}
}

func MeterAccountAPI(ctx *APIContext) {
	if ctx.Repo != nil && ctx.Repo.Repository != nil {
		repo := ctx.Repo.Repository
		ctx.MeterTraffic(ctx.Doer, repo.OwnerID, repo.ID, repoTrafficSource(ctx, "api"))
		return
	}
	if ctx.Package != nil {
		return
	}
	route := chi.RouteContext(ctx)
	if route == nil {
		return
	}
	pattern := strings.TrimPrefix(route.RoutePattern(), "/api/v1")
	if strings.Contains(pattern, "/quotas") || strings.Contains(pattern, "/usage") ||
		strings.HasPrefix(pattern, "/admin/") || strings.HasPrefix(pattern, "/enterprises/") {
		return
	}
	if ctx.Org != nil && ctx.Org.Organization != nil {
		ctx.MeterTraffic(ctx.Doer, ctx.Org.Organization.ID, 0, "api")
	} else if ctx.ContextUser != nil && strings.HasPrefix(pattern, "/users/{username}") {
		ctx.MeterTraffic(ctx.Doer, ctx.ContextUser.ID, 0, "api")
	} else if ctx.Doer != nil && (pattern == "/user" || strings.HasPrefix(pattern, "/user/")) {
		ctx.MeterTraffic(ctx.Doer, ctx.Doer.ID, 0, "api")
	}
}

func (b *Base) MeterArtifactTraffic(owner, repo, task, runner int64, upload, grant bool) bool {
	return b.startTraffic(nil, quota_service.TrafficEvent{
		OwnerID: owner, RepoID: repo, TaskID: task, RunnerID: runner, Source: "artifact",
	}, upload, grant)
}

// An existing job must still be able to acknowledge and finalize its logs.
func MeterRunnerLog(ctx context.Context, owner, repo, task, runner int64) {
	m := trafficFromContext(ctx)
	if m != nil && m.transfer.Event.OwnerID == 0 {
		m.bind(quota_service.TrafficEvent{OwnerID: owner, RepoID: repo, TaskID: task, RunnerID: runner, Source: "log"})
	}
}

// Use the application's streaming path for a metered hard limit. Otherwise a
// presigned grant could outlive the balance and a client could replay it.
func AllowDirectTraffic(ctx context.Context) bool {
	m := trafficFromContext(ctx)
	return m == nil || (!m.transfer.DownloadHard && !m.transfer.UploadHard)
}
