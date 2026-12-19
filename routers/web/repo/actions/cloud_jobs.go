// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"errors"
	"fmt"
	"strings"
	"time"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/cloudrunner"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/translation"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
)

// This is the entire public projection. Never pass the lease, runner name,
// provisioning details or a provider's error to the template or JSON response.
type cloudJobView struct {
	Runner     string `json:"runner"`
	Limit      string `json:"limit"`
	Egress     string `json:"egress,omitempty"`
	PricesLink string `json:"pricesLink"`
	PricesText string `json:"pricesText"`
	Notice     string `json:"notice,omitempty"`
	Link       string `json:"link,omitempty"`
	LinkText   string `json:"linkText,omitempty"`
}

func cloudJobViews(ctx *context.Context, jobs []*actions_model.ActionRunJob, selectedID int64) (map[int64]*cloudJobView, error) {
	repo := ctx.Repo.Repository
	ids := make([]int64, 0, len(jobs))
	for _, job := range jobs {
		// A runner can exhaust its limit during startup, before it has a task.
		if job.RepoID == repo.ID && !job.IsReusableCaller && (job.TaskID > 0 || job.Status.In(actions_model.StatusWaiting, actions_model.StatusFailure, actions_model.StatusCancelled)) {
			ids = append(ids, job.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	// One lookup for a whole queue page or run, including matrix jobs.
	leases, err := cloudrunner.LeasesByJobIDs(ctx, ids)
	if err != nil || len(leases) == 0 {
		return nil, err
	}
	views := make(map[int64]*cloudJobView, len(leases))
	for _, job := range jobs {
		lease := leases[job.ID]
		view := describeCloudJob(ctx.Locale, job, lease)
		if view == nil || job.RepoID != repo.ID {
			continue
		}
		// Only the selected job needs the management link. Check the viewer
		// after a terminal result, outside the live queue's polling loop.
		if job.ID == selectedID && job.Status.IsDone() && lease.OwnerID == repo.OwnerID && !stoppedForEgress(lease) {
			view.Link = cloudRuntimeLink(ctx, lease.EnterpriseID)
			if view.Link != "" {
				view.LinkText = ctx.Locale.TrString("actions.cloud.view_runtime")
				if cloudPlatformTimeout(job, lease) {
					view.LinkText = ctx.Locale.TrString("actions.cloud.view_extension")
				}
			}
		}
		views[job.ID] = view
	}
	return views, nil
}

func cloudRuntimeLink(ctx *context.Context, enterpriseID int64) string {
	if !ctx.IsSigned || ctx.Doer == nil || ctx.Doer.ID <= 0 || !ctx.Doer.IsIndividual() || !ctx.Doer.IsActive || ctx.Doer.ProhibitLogin || !ctx.Repo.Permission.CanRead(unit.TypeActions) {
		return ""
	}
	if _, scoped := user_model.GetDoerTokenScope(ctx.Doer); scoped {
		return ""
	}
	owner := ctx.Repo.Owner
	if owner == nil || owner.ID != ctx.Repo.Repository.OwnerID {
		return ""
	}
	if !owner.IsOrganization() {
		if enterpriseID == 0 && owner.ID == ctx.Doer.ID {
			return setting.AppSubURL + "/user/settings/usage?tab=runtime"
		}
		return ""
	}
	if !enterprise_model.AllowOrgRequest(ctx, owner.ID, ctx.Doer.ID) {
		return ""
	}
	// Extension evidence is only available while both the repository owner
	// and the organization's parent still match the original dispatch.
	parent, err := enterprise_model.GetByOrgID(ctx, owner.ID)
	if err != nil && !errors.Is(err, util.ErrNotExist) {
		return ""
	}
	if (parent == nil && enterpriseID != 0) || (parent != nil && parent.ID != enterpriseID) {
		return ""
	}
	if ok, err := organization.IsOrganizationOwner(ctx, owner.ID, ctx.Doer.ID); err == nil && ok {
		return owner.OrganisationLink() + "/settings/usage?tab=runtime"
	}
	if parent != nil {
		role, err := enterprise_model.GetRole(ctx, parent.ID, ctx.Doer.ID)
		if err == nil && enterprise_model.CanManage(role) && enterprise_model.AllowEnterpriseRequest(ctx, parent.ID, ctx.Doer.ID) {
			return parent.Link() + "/usage?tab=runtime"
		}
	}
	return ""
}

// A matching label alone does not mean the cloud pool executed this job. A
// reused result, a local runner picking up the work or a stale lease must not
// change the UI of another task or attempt.
func describeCloudJob(locale translation.Locale, job *actions_model.ActionRunJob, lease *cloudrunner.Lease) *cloudJobView {
	if lease == nil || lease.JobID != job.ID || lease.RepoID != job.RepoID || lease.TaskID != job.TaskID || job.IsReusableCaller {
		return nil
	}
	view := &cloudJobView{
		Runner:     locale.TrString("actions.cloud.runner"),
		PricesLink: setting.AppSubURL + "/-/prices",
		PricesText: locale.TrString("actions.cloud.prices"),
	}
	if lease.EgressLimitBytes > 0 {
		view.Egress = cloudEgressUsage(locale, lease)
	}
	if job.TaskID == 0 {
		if job.SourceTaskID != 0 {
			return nil
		}
		if job.Status.In(actions_model.StatusFailure, actions_model.StatusCancelled) && stoppedForEgress(lease) {
			view.Notice = cloudEgressNotice(locale, job.Status, lease)
			return view
		}
		if !job.Status.IsWaiting() {
			return nil
		}
		switch lease.State {
		case cloudrunner.StateCreating, cloudrunner.StateBooting:
			view.Notice = locale.TrString("actions.cloud.preparing")
		case cloudrunner.StateReady:
			view.Notice = locale.TrString("actions.cloud.ready")
		default:
			return nil
		}
	}
	limit := setting.Actions.EndlessTaskTimeout
	if limit <= 0 {
		limit = 3 * time.Hour
	}
	if !lease.Extended {
		limit = min(limit, cloudrunner.DefaultJobSeconds*time.Second)
	}
	// Prefer the limit actually applied at dispatch. It may have been shorter
	// than the cloud ceiling, or the site timeout may have changed since then.
	if lease.StartedUnix > 0 && lease.DeadlineUnix > lease.StartedUnix {
		limit = time.Duration(lease.DeadlineUnix-lease.StartedUnix) * time.Second
	}
	duration := cloudDuration(locale, limit)
	if job.TaskID == 0 {
		view.Limit = locale.TrString("actions.cloud.expected_limit", duration)
	} else {
		view.Limit = locale.TrString("actions.cloud.limit", duration)
	}
	if notice := cloudEgressNotice(locale, job.Status, lease); notice != "" {
		view.Notice = notice
	} else if job.Status.IsFailure() {
		switch {
		case lease.ReleaseReason == cloudrunner.ReasonInterrupted || lease.ReleaseReason == cloudrunner.ReasonLost:
			view.Notice = locale.TrString("actions.cloud.interrupted")
		case cloudPlatformTimeout(job, lease) || (lease.ReleaseReason == cloudrunner.ReasonTaskTimeout && reachedCloudDeadline(lease)):
			view.Notice = locale.TrString("actions.cloud.timed_out")
		}
	}
	return view
}

func stoppedForEgress(lease *cloudrunner.Lease) bool {
	return lease.ReleaseReason == cloudrunner.ReasonEgressLimit || lease.ReleaseReason == cloudrunner.ReasonEgressDenied
}

func cloudEgressNotice(locale translation.Locale, status actions_model.Status, lease *cloudrunner.Lease) string {
	// A trailing sample can cross a threshold after a job already exited.
	// Only the recorded cause can explain a terminal failure.
	if status.IsDone() {
		switch lease.ReleaseReason {
		case cloudrunner.ReasonEgressLimit:
			return locale.TrString("actions.cloud.egress_stopped")
		case cloudrunner.ReasonEgressDenied:
			return locale.TrString("actions.cloud.egress_denied")
		}
		return ""
	}
	switch cloudrunner.EgressReason(lease) {
	case cloudrunner.ReasonEgressLimit:
		return locale.TrString("actions.cloud.egress_stopping")
	case cloudrunner.ReasonEgressDenied:
		return locale.TrString("actions.cloud.egress_denying")
	}
	return ""
}

func cloudEgressUsage(locale translation.Locale, lease *cloudrunner.Lease) string {
	limit := cloudEgressSize(lease.EgressLimitBytes)
	if lease.EgressReportedUnix == 0 && lease.EgressFinalUnix == 0 && lease.EgressBytes == 0 {
		return locale.TrString("actions.cloud.egress_unreported", limit)
	}
	return locale.TrString("actions.cloud.egress_measured", cloudEgressSize(lease.EgressBytes), limit)
}

// Use the public rate card's decimal units. Truncating subunits avoids showing
// that a runner has reached a limit while it still has bytes left.
func cloudEgressSize(n int64) string {
	for _, u := range []struct {
		scale int64
		name  string
	}{{1_000_000_000, "GB"}, {1_000_000, "MB"}, {1_000, "kB"}} {
		if n >= u.scale {
			number := fmt.Sprintf("%d.%03d", n/u.scale, n%u.scale/(u.scale/1000))
			return strings.TrimRight(strings.TrimRight(number, "0"), ".") + " " + u.name
		}
	}
	return fmt.Sprintf("%d B", n)
}

func reachedCloudDeadline(lease *cloudrunner.Lease) bool {
	return lease.StartedUnix > 0 && lease.DeadlineUnix > lease.StartedUnix && lease.StoppedUnix >= lease.DeadlineUnix
}

func cloudPlatformTimeout(job *actions_model.ActionRunJob, lease *cloudrunner.Lease) bool {
	return job.Status.IsFailure() && !lease.Extended && lease.PlatformDeadline && lease.Outcome == cloudrunner.ResultPlatformTimeout &&
		lease.ReleaseReason == cloudrunner.ReasonPlatformTimeout && lease.DeadlineUnix-lease.StartedUnix == cloudrunner.DefaultJobSeconds && reachedCloudDeadline(lease)
}

func cloudDuration(locale translation.Locale, limit time.Duration) string {
	switch {
	case limit == time.Hour:
		return locale.TrString("tool.1h")
	case limit%time.Hour == 0:
		return locale.TrString("tool.hours", int64(limit/time.Hour))
	case limit == time.Minute:
		return locale.TrString("tool.1m")
	case limit%time.Minute == 0:
		return locale.TrString("tool.minutes", int64(limit/time.Minute))
	default:
		return limit.String()
	}
}
