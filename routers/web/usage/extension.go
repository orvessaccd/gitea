// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/auth"
	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
)

type runtimeInfo struct {
	Scope                                            cloudrunner.ExtensionScope
	Account, View, Status                            string
	Default, Ceiling, Current                        string
	Extended, Inherited, Limited, Suspended, Pending bool
	Required                                         int64
	Rows                                             []runtimeRow
	Statuses                                         []string
}

type runtimeRow struct {
	ID, RepoID, EvidenceOwner, Count                          int64
	Account, Repository, RepoURL, Workflow, Job               string
	Evidence                                                  []runtimeEvidence
	Request                                                   *cloudrunner.Extension
	Author, Reviewer, ClosedBy                                string
	MayRequest, MayWithdraw, MayApprove, MayReject, MayRevoke bool
}

type runtimeEvidence struct {
	cloudrunner.ExtensionEvidence
	URL string
}

func runtimeEvidenceRows(evidence []cloudrunner.ExtensionEvidence) []runtimeEvidence {
	rows := make([]runtimeEvidence, len(evidence))
	for i, e := range evidence {
		rows[i].ExtensionEvidence = e
	}
	return rows
}

func runtimeDuration(ctx *context.Context, seconds int64) string {
	switch {
	case seconds%3600 == 0:
		return ctx.Locale.TrString("usage.runtime.hours", seconds/3600)
	case seconds%60 == 0:
		return ctx.Locale.TrString("usage.runtime.minutes", seconds/60)
	default:
		return (time.Duration(seconds) * time.Second).String()
	}
}

// Only the site console reviews extensions. The requester comes from the
// authenticated usage page, never from an owner or enterprise in the form.
func runtimeScope(ctx *context.Context, s scope) (*runtimeInfo, error) {
	if !ctx.IsSigned || !user_model.DoerCanViewPrivate(ctx.Doer) || !ctx.Doer.IsIndividual() || !ctx.Doer.IsActive || ctx.Doer.ProhibitLogin {
		return nil, util.ErrNotExist
	}
	if tokenScope, ok := user_model.GetDoerTokenScope(ctx.Doer); ok && tokenScope != auth.AccessTokenScopeAll {
		return nil, util.ErrNotExist
	}
	ceiling := max(1, int64(setting.Actions.EndlessTaskTimeout/time.Second))
	if setting.Actions.EndlessTaskTimeout <= 0 {
		ceiling = 3 * 60 * 60
	}
	data := &runtimeInfo{
		Default:  runtimeDuration(ctx, min(int64(cloudrunner.DefaultJobSeconds), ceiling)),
		Ceiling:  runtimeDuration(ctx, ceiling),
		Limited:  ceiling <= cloudrunner.DefaultJobSeconds,
		Required: cloudrunner.RequiredTimeouts,
		Statuses: []string{"pending", "approved", "rejected", "withdrawn", "revoked"},
	}
	switch {
	case s.Global() && user_model.DoerIsSiteAdminFullAccess(ctx.Doer):
		return data, nil
	case s.Area == personal && s.Account.OwnerID == ctx.Doer.ID:
		data.Scope.OwnerID = ctx.Doer.ID
		data.Account = ctx.Locale.TrString("usage.runtime.personal", s.Name)
	case s.Area == organization && ctx.Org != nil && ctx.Org.Organization != nil && ctx.Org.IsOwner && ctx.Org.Organization.ID == s.Account.OwnerID:
		if !enterprise_model.AllowOrgRequest(ctx, s.Account.OwnerID, ctx.Doer.ID) {
			return nil, util.ErrNotExist
		}
		data.Scope.OwnerID = s.Account.OwnerID
		data.Account = ctx.Locale.TrString("usage.runtime.organization", s.Name)
		if s.Linked {
			ent, err := enterprise_model.GetByOrgID(ctx, s.Account.OwnerID)
			if err != nil {
				return nil, err
			}
			data.Suspended = ent.Suspended
			data.Inherited, err = cloudrunner.IsExtended(ctx, 0, ent.ID)
			if err != nil {
				return nil, err
			}
		}
	case s.Area == enterprise && ctx.Data["CanManageEnterprise"] == true:
		ent, ok := ctx.Data["Enterprise"].(*enterprise_model.Enterprise)
		if !ok || ent == nil || ent.ID != s.Account.EnterpriseID ||
			(!user_model.DoerIsSiteAdminFullAccess(ctx.Doer) && !enterprise_model.AllowEnterpriseRequest(ctx, ent.ID, ctx.Doer.ID)) {
			return nil, util.ErrNotExist
		}
		data.Scope.EnterpriseID = ent.ID
		data.Suspended = ent.Suspended
		data.Account = ctx.Locale.TrString("usage.runtime.enterprise", s.Name)
	default:
		return nil, util.ErrNotExist
	}
	own, err := cloudrunner.IsExtended(ctx, data.Scope.OwnerID, data.Scope.EnterpriseID)
	if err != nil {
		return nil, err
	}
	data.Inherited = data.Inherited && !own
	data.Extended = own || data.Inherited
	data.Current = util.Iif(data.Extended, data.Ceiling, data.Default)
	return data, nil
}

func runtimePage(ctx *context.Context, s scope, page int) error {
	data, err := runtimeScope(ctx, s)
	if err != nil {
		return err
	}
	data.View = ctx.FormString("view", util.Iif(s.Global(), "pending", "jobs"))
	size := pageLimit(ctx)
	var total int64
	if !s.Global() && data.View == "jobs" {
		jobs, count, err := cloudrunner.ListCandidates(ctx, ctx.Doer.ID, data.Scope, page, size)
		if err != nil {
			return err
		}
		total = count
		for _, job := range jobs {
			data.Pending = data.Pending || job.ActiveStatus == "pending"
			data.Rows = append(data.Rows, runtimeRow{
				ID: job.ID, RepoID: job.RepoID, EvidenceOwner: job.OwnerID, Count: job.Count, Account: data.Account,
				Workflow: job.WorkflowID, Job: job.JobKey, Evidence: runtimeEvidenceRows(job.Evidence),
				MayRequest: job.Count >= cloudrunner.RequiredTimeouts && job.ActiveStatus == "" &&
					!data.Extended && !data.Limited && !data.Suspended,
			})
		}
	} else {
		switch {
		case s.Global() && (data.View == "pending" || data.View == "approved"):
			data.Status = data.View
		case data.View == "history":
			data.Status = ctx.FormString("status")
			if data.Status != "" && !slices.Contains(data.Statuses, data.Status) {
				return util.ErrInvalidArgument
			}
		default:
			return util.ErrNotExist
		}
		requests, count, err := cloudrunner.ListExtensions(ctx, ctx.Doer.ID, data.Scope, data.Status, page, size)
		if err != nil {
			return err
		}
		total = count
		for _, r := range requests {
			open := r.Status == "pending"
			data.Rows = append(data.Rows, runtimeRow{
				ID: r.ID, RepoID: r.RepoID, EvidenceOwner: r.EvidenceOwnerID, Count: r.Count, Account: data.Account,
				Workflow: r.WorkflowID, Job: r.JobKey, Evidence: runtimeEvidenceRows(r.Evidence), Request: r,
				MayWithdraw: !s.Global() && open,
				MayApprove:  s.Global() && open && !data.Limited && r.ActorID != ctx.Doer.ID,
				MayReject:   s.Global() && open && r.ActorID != ctx.Doer.ID,
				MayRevoke:   s.Global() && r.Status == "approved",
			})
		}
	}
	if err := runtimeDetails(ctx, s, data); err != nil {
		return err
	}
	ctx.Data["Runtime"] = data
	paginate(ctx, total, page)
	return nil
}

func runtimeDetails(ctx *context.Context, s scope, data *runtimeInfo) error {
	if len(data.Rows) == 0 {
		return nil
	}
	var repoIDs, userIDs, entIDs, runIDs []int64
	for _, row := range data.Rows {
		repoIDs = append(repoIDs, row.RepoID)
		for _, e := range row.Evidence {
			runIDs = append(runIDs, e.RunID)
		}
		if s.Global() && row.Request != nil {
			r := row.Request
			userIDs = append(userIDs, r.ActorID, r.ReviewerID, r.ClosedBy, r.OwnerID)
			if r.EnterpriseID > 0 {
				entIDs = append(entIDs, r.EnterpriseID)
			}
		}
	}
	accounts, err := user_model.GetUsersMapByIDs(ctx, userIDs)
	if err != nil {
		return err
	}
	enterprises := make(map[int64]*enterprise_model.Enterprise)
	if len(entIDs) > 0 {
		if err := db.GetEngine(ctx).Cols("id", "name").In("id", entIDs).Find(&enterprises); err != nil {
			return err
		}
	}
	repos, err := repo_model.GetRepositoriesMapByIDs(ctx, repoIDs)
	if err != nil {
		return err
	}
	list := repo_model.RepositoryListOfMap(repos)
	if err := list.LoadOwners(ctx); err != nil {
		return err
	}
	if err := list.LoadUnits(ctx); err != nil {
		return err
	}
	for id, repo := range repos {
		perm, err := access_model.GetDoerRepoPermission(ctx, repo, ctx.Doer)
		if err != nil {
			return err
		}
		if !perm.CanRead(unit.TypeActions) {
			delete(repos, id)
		}
	}
	// The audit snapshot outlives an Actions run. Only link to attempts that
	// still exist in the repository we checked above.
	type attemptKey struct{ repoID, runID, attempt int64 }
	attempts := make(map[attemptKey]bool)
	if len(runIDs) > 0 {
		var runs []actions_model.ActionRunAttempt
		if err := db.GetEngine(ctx).Cols("repo_id", "run_id", "attempt").In("run_id", runIDs).Find(&runs); err != nil {
			return err
		}
		for _, run := range runs {
			attempts[attemptKey{run.RepoID, run.RunID, run.Attempt}] = true
		}
	}
	actor := func(id int64, fallback string) string {
		if !s.Global() {
			if id == ctx.Doer.ID {
				return ctx.Doer.Name
			}
			return ctx.Locale.TrString(fallback)
		}
		if u := accounts[id]; u != nil {
			return fmt.Sprintf("%s (#%d)", u.Name, id)
		}
		return fmt.Sprintf("#%d", id)
	}
	for i := range data.Rows {
		row := &data.Rows[i]
		repo := repos[row.RepoID]
		if repo != nil && repo.OwnerID == row.EvidenceOwner {
			row.Repository, row.RepoURL = repo.FullName(), repo.Link()
			for i, e := range row.Evidence {
				if e.Attempt > 0 && attempts[attemptKey{row.RepoID, e.RunID, e.Attempt}] {
					row.Evidence[i].URL = fmt.Sprintf("%s/actions/runs/%d/attempts/%d", row.RepoURL, e.RunID, e.Attempt)
				}
			}
		} else {
			// Access may change between the paginated lookup and rendering.
			if !s.Global() {
				return util.ErrNotExist
			}
			row.MayApprove = false
			row.Workflow, row.Job, row.Evidence = "", "", nil
		}
		r := row.Request
		if r == nil {
			continue
		}
		if s.Global() {
			if r.EnterpriseID > 0 {
				name := fmt.Sprintf("#%d", r.EnterpriseID)
				if ent := enterprises[r.EnterpriseID]; ent != nil {
					name = fmt.Sprintf("%s (#%d)", ent.Name, ent.ID)
				}
				row.Account = ctx.Locale.TrString("usage.runtime.enterprise", name)
			} else {
				key := "usage.runtime.personal"
				if u := accounts[r.OwnerID]; u != nil && u.IsOrganization() {
					key = "usage.runtime.organization"
				}
				row.Account = ctx.Locale.TrString(key, actor(r.OwnerID, "usage.owner"))
			}
		}
		row.Author = actor(r.ActorID, "usage.runtime.scope_manager")
		row.Reviewer = actor(r.ReviewerID, "usage.runtime.site_admin")
		row.ClosedBy = actor(r.ClosedBy, util.Iif(r.Status == "withdrawn", "usage.runtime.scope_manager", "usage.runtime.site_admin"))
	}
	return nil
}

// EnterpriseRuntimePost handles only runtime extensions on the read-only
// enterprise usage route. It never delegates to quota policy mutations.
func EnterpriseRuntimePost(ctx *context.Context) {
	s, err := resolveScope(ctx, enterprise)
	if err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	runtimePost(ctx, s)
}

func runtimePost(ctx *context.Context, s scope) {
	if ctx.Req.PostFormValue("target") != s.Target() || ctx.Req.PostFormValue("tab") != "runtime" {
		ctx.JSONErrorAuto(util.ErrNotExist)
		return
	}
	data, err := runtimeScope(ctx, s)
	if err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	id := ctx.FormInt64("id")
	reason := strings.TrimSpace(ctx.Req.PostFormValue("reason"))
	if id <= 0 {
		ctx.JSONErrorAuto(util.ErrInvalidArgument)
		return
	}
	if reason == "" {
		ctx.JSONErrorWithField(ctx.Tr("usage.reason_required"), "reason")
		return
	}
	if utf8.RuneCountInString(reason) > 1024 {
		ctx.JSONErrorWithField(ctx.Tr("usage.runtime.reason_length"), "reason")
		return
	}
	op := ctx.Req.PostFormValue("operation")
	switch {
	case !s.Global() && op == "runtime-request":
		if data.Limited || data.Extended || data.Suspended {
			ctx.JSONError(ctx.Tr("usage.runtime.unavailable"))
			return
		}
		_, err = cloudrunner.RequestExtension(ctx, ctx.Doer.ID, data.Scope, id, reason)
	case !s.Global() && op == "runtime-withdraw":
		err = cloudrunner.WithdrawExtension(ctx, ctx.Doer.ID, data.Scope, id, reason)
	case s.Global() && op == "runtime-approve" && !data.Limited:
		err = cloudrunner.ReviewExtension(ctx, ctx.Doer.ID, id, "approved", reason)
	case s.Global() && op == "runtime-reject":
		err = cloudrunner.ReviewExtension(ctx, ctx.Doer.ID, id, "rejected", reason)
	case s.Global() && op == "runtime-revoke":
		err = cloudrunner.ReviewExtension(ctx, ctx.Doer.ID, id, "revoked", reason)
	default:
		err = util.ErrPermissionDenied
	}
	if errors.Is(err, util.ErrAlreadyExist) {
		ctx.JSONError(ctx.Tr("usage.runtime.duplicate"))
		return
	}
	if err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	ctx.Flash.Success(ctx.Tr("usage.runtime.done_" + strings.TrimPrefix(op, "runtime-")))
	ctx.JSONOK()
}
