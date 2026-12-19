// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"errors"
	"io"
	"math"
	"net/url"
	"sync/atomic"
	"time"

	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	quota "gitea.dev/models/quota"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/translation"
	"gitea.dev/modules/util"
)

// ExpandTraffic grows a single reservation, never adding a second one for the
// same transfer. Round up on fast streams to keep database writes off the hot
// path. Near the limit, try a smaller window and recheck under the account lock.
func (t TrafficTransfer) ExpandTraffic(ctx context.Context, upload bool, held, need int64) (int64, error) {
	if held <= 0 || need < held || (upload && !t.ReservedUpload) || (!upload && !t.ReservedDownload) {
		return 0, util.ErrInvalidArgument
	}
	if need == held {
		// Refresh a long-lived transfer without increasing its reservation.
		return held, t.Admit(ctx, upload, held)
	}
	step := int64(64 << 10)
	if need > step {
		step = 4 << 20
	}
	target := need
	if need <= math.MaxInt64-step {
		target = (need + step - 1) / step * step
	}
	if err := t.Admit(ctx, upload, target); err == nil || !errors.Is(err, quota.ErrExceeded) || target == need {
		return target, err
	}
	resource := util.Iif(upload, "upload_bytes", "download_bytes")
	u, err := quota.GetUsage(ctx, quota.Account{OwnerID: t.Event.OwnerID}, resource, "")
	if err != nil {
		return 0, err
	}
	remaining := u.Remaining
	if !u.Hard && u.SharedHard {
		remaining = u.SharedRemaining
	}
	if remaining > need-held && remaining < target-held {
		target = held + remaining
		if err = t.Admit(ctx, upload, target); err == nil || !errors.Is(err, quota.ErrExceeded) {
			return target, err
		}
	}
	return need, t.Admit(ctx, upload, need)
}

// TrafficWindow is used by one stream direction. Only its failure is read by
// other goroutines (e.g. git writing sideband output while reading a pack).
type TrafficWindow struct {
	Held    int64
	Renewed time.Time
	Grow    func(held, need int64) (int64, error)
	Cancel  context.CancelFunc
	failure atomic.Pointer[error]
}

func (w *TrafficWindow) Err() error {
	if w != nil {
		if e := w.failure.Load(); e != nil {
			return *e
		}
	}
	return nil
}

func (w *TrafficWindow) Ensure(need int64) error {
	if w == nil {
		return nil
	}
	if err := w.Err(); err != nil {
		return err
	}
	if need >= 0 && need <= w.Held {
		if w.Renewed.IsZero() || time.Since(w.Renewed) < trafficLease/2 {
			return nil
		}
		need = w.Held
	}
	held, err := w.Grow(w.Held, need)
	if err == nil && (need < 0 || held < need) {
		err = util.ErrInvalidArgument
	}
	if err != nil {
		w.failure.Store(&err)
		if w.Cancel != nil {
			w.Cancel()
		}
		return err
	}
	w.Held = held
	w.Renewed = time.Now()
	return nil
}

// TrafficReader counts received bytes, including a one-byte lookahead to
// distinguish a complete upload at the exact limit from an oversized one.
// Never pass the rejected byte to storage or turn a quota error into EOF.
type TrafficReader struct {
	io.Reader
	Received atomic.Int64
	Window   *TrafficWindow
}

func (r *TrafficReader) Read(p []byte) (int, error) {
	if r.Window != nil {
		if err := r.Window.Err(); err != nil {
			return 0, err
		}
		remaining := r.Window.Held - r.Received.Load()
		p = p[:min(int64(len(p)), max(1, remaining))]
	}
	n, err := r.Reader.Read(p)
	total := r.Received.Add(int64(n))
	if n > 0 && r.Window != nil {
		if denied := r.Window.Ensure(total); denied != nil {
			return 0, denied
		}
	}
	return n, err
}

// TrafficDenial reveals the usage console and billing boundary only to the
// account holder or an organization owner, never to anonymous readers.
func (t TrafficTransfer) TrafficDenial(ctx context.Context, locale translation.Locale, upload bool, cause ...error) (message string, reset time.Time) {
	resource := util.IfZero(quota.ExceededResource(util.OptionalArg(cause)), util.Iif(upload, "upload_bytes", "download_bytes"))
	switch resource {
	case quota.CNYMicros:
		message = locale.TrString("quota.traffic.cny_exceeded")
	case "upload_bytes":
		message = locale.TrString("quota.traffic.upload_exceeded")
	default:
		message = locale.TrString("quota.traffic.download_exceeded")
	}
	e := t.Event
	if e.ActorID <= 0 || e.TaskID != 0 {
		return message, reset
	}
	path := "user/settings/usage"
	canRequest := false
	if e.ActorID != e.OwnerID {
		owner, err := user_model.GetUserByID(ctx, e.OwnerID)
		if err != nil || !owner.IsOrganization() {
			return message, reset
		}
		if ok, err := organization.IsOrganizationOwner(ctx, e.OwnerID, e.ActorID); err != nil || !ok {
			return message, reset
		}
		path = "org/" + url.PathEscape(owner.Name) + "/settings/usage"
		// Resolve current membership on denial. An old usage record can
		// still belong to an enterprise the organization has since left.
		parent, err := enterprise_model.GetByOrgID(ctx, owner.ID)
		canRequest = err == nil && parent != nil
	}
	usage, err := quota.GetUsage(ctx, quota.Account{OwnerID: e.OwnerID}, resource, "")
	if err != nil || usage.ResetAt.IsZero() {
		return message, reset
	}
	reset = usage.ResetAt.UTC()
	link := setting.AppURL + path
	message += " " + locale.TrString("quota.traffic.recovery", link+"?resource="+resource, reset.Format(time.RFC3339))
	if canRequest {
		message += " " + locale.TrString("quota.traffic.enterprise_request", link+"?tab=requests&resource="+resource+"&compose=1")
	}
	return message, reset
}
