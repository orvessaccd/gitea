// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/perm"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	shared_actions "gitea.dev/routers/web/shared/actions"
	actions_service "gitea.dev/services/actions"
	"gitea.dev/services/context"
	enterprise_service "gitea.dev/services/enterprise"

	"xorm.io/builder"
)

var actionKinds = []string{enterprise_model.ActionRunnerGroup, enterprise_model.ActionWorkflow, enterprise_model.ActionVariable, enterprise_model.ActionSecret}

func actionView(ctx *context.Context, kind string) {
	preparePage(ctx, "actions", ctx.Locale.TrString("enterprise.actions.title"))
	ctx.Data["ActionKinds"] = actionKinds
	ctx.Data["ActionKind"] = kind
	ctx.Data["ActionQuery"] = ctx.FormTrim("q")
	ctx.Data["ActionsCleanup"] = !setting.Actions.Enabled
	ctx.Data["CanConfigureActions"] = setting.Actions.Enabled && !currentEnterprise(ctx).Suspended
}

func actionListLink(ctx *context.Context, kind, view string, shareID int64, page int) string {
	query := url.Values{"kind": {kind}}
	if keyword := ctx.FormTrim("q"); keyword != "" {
		query.Set("q", keyword)
	}
	if page > 1 {
		query.Set("page", strconv.Itoa(page))
	}
	if (view == "runners" || view == "targets") && shareID > 0 {
		query.Set("view", view)
		query.Set("share", strconv.FormatInt(shareID, 10))
		if parent := ctx.FormInt("list_page"); parent > 1 {
			query.Set("list_page", strconv.Itoa(parent))
		}
	}
	return currentEnterprise(ctx).Link() + "/actions?" + query.Encode()
}

func Actions(ctx *context.Context) {
	if !setting.Actions.Enabled && ctx.Data["HasEnterpriseActionCleanup"] != true {
		ctx.NotFound()
		return
	}
	if pick := ctx.FormString("choose"); pick != "" {
		actionChoices(ctx, pick)
		return
	}
	kind := ctx.FormString("kind")
	if kind != "" && !slices.Contains(actionKinds, kind) {
		ctx.NotFound()
		return
	}
	opts := enterprise_service.ActionListOptions{
		ListOptions: portalPage(ctx, setting.UI.MembersPagingNum),
		Keyword:     ctx.FormTrim("q"),
		View:        ctx.FormString("view"),
		ShareID:     ctx.FormInt64("share"),
	}
	for _, candidate := range actionKinds {
		if kind != "" && candidate != kind {
			continue
		}
		opts.Kind = candidate
		shares, total, err := enterprise_service.SharedActions(ctx, ctx.Doer, currentEnterprise(ctx).ID, opts)
		if errors.Is(err, util.ErrNotExist) || errors.Is(err, util.ErrInvalidArgument) {
			ctx.NotFound()
			return
		}
		if err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
		if !setting.Actions.Enabled && kind == "" && total == 0 && opts.ShareID == 0 && opts.Keyword == "" {
			continue
		}
		pager := context.NewPagerBuilder(ctx).TotalCount(total).PerPageLimit(opts.PageSize).CurPage(opts.Page).Build()
		if total < 0 {
			pager.WithUnlimitedPaging(len(shares), true)
		} else if opts.Page > pager.Paginator.Current() {
			ctx.Redirect(actionListLink(ctx, candidate, opts.View, opts.ShareID, pager.Paginator.Current()))
			return
		}
		actionView(ctx, candidate)
		ctx.Data["Page"] = pager
		ctx.Data["ActionView"] = opts.View
		ctx.Data["ActionParent"] = actionListLink(ctx, candidate, "", 0, ctx.FormInt("list_page"))
		ctx.Data["ActionReturn"] = actionListLink(ctx, candidate, opts.View, opts.ShareID, opts.Page)
		ctx.Data["Shares"] = shares
		if opts.ShareID > 0 {
			ctx.HTML(http.StatusOK, "enterprise/actions_detail")
		} else {
			ctx.HTML(http.StatusOK, "enterprise/actions")
		}
		return
	}
	ctx.NotFound()
}

func ActionsPost(ctx *context.Context) {
	kind := ctx.FormString("kind")
	op := ctx.FormString("operation")
	if !slices.Contains(actionKinds, kind) {
		ctx.NotFound()
		return
	}
	ent := currentEnterprise(ctx)
	if !setting.Actions.Enabled && (ctx.Data["HasEnterpriseActionCleanup"] != true || op != "delete" && op != "runner_delete") {
		deny(ctx, ent.ID, "actions")
		return
	}
	maxConcurrent, err := strconv.Atoi(ctx.FormString("max_concurrent", "0"))
	if err != nil {
		ctx.HTTPError(http.StatusBadRequest, ctx.Locale.TrString("enterprise.actions.invalid"))
		return
	}
	input := enterprise_service.ActionInput{Kind: kind, Name: ctx.FormString("name"), Targets: ctx.FormString("targets"), Data: ctx.Req.PostFormValue("value"), MaxConcurrent: maxConcurrent}
	shareID := ctx.FormInt64("share_id")
	redirect := actionListLink(ctx, kind, ctx.FormString("view"), shareID, ctx.FormInt("page"))
	token, err := enterprise_service.ChangeAction(ctx, ctx.Doer, ent.ID, shareID, ctx.FormInt64("runner_id"), op, input)
	switch {
	case errors.Is(err, util.ErrNotExist), errors.Is(err, util.ErrPermissionDenied):
		deny(ctx, ent.ID, "actions")
		return
	case errors.Is(err, util.ErrInvalidArgument), errors.Is(err, util.ErrAlreadyExist):
		ctx.Flash.Error(ctx.Tr("enterprise.actions.invalid"))
	case err != nil:
		ctx.ServerErrorAuto(err)
		return
	case token != "":
		ctx.Resp.Header().Set("Cache-Control", "no-store")
		actionView(ctx, enterprise_model.ActionRunnerGroup)
		ctx.Data["RunnerInstanceURL"] = setting.AppURL
		ctx.Data["RegistrationToken"] = token
		ctx.Data["ActionReturn"] = redirect + "#action-share-" + strconv.FormatInt(shareID, 10)
		ctx.HTML(http.StatusOK, "enterprise/actions_token")
		return
	default:
		ctx.Flash.Success(ctx.Tr("enterprise.actions.saved"))
		if !setting.Actions.Enabled {
			remaining, err := enterprise_service.HasActionCleanup(ctx, ctx.Doer, ent.ID)
			if err != nil {
				ctx.ServerErrorAuto(err)
				return
			}
			if !remaining {
				ctx.Redirect(ent.Link())
				return
			}
		}
	}
	ctx.Redirect(redirect)
}

// Anonymous readers and enterprise managers without repository administration cannot inspect queue metadata.
func actionQueueScope(ctx *context.Context) *builder.Builder {
	scope := builder.Select("id").From("repository").Where(builder.In("owner_id", builder.Select("org_id").From("enterprise_org").Where(builder.Eq{"enterprise_id": currentEnterprise(ctx).ID})))
	if !user_model.DoerIsSiteAdminFullAccess(ctx.Doer) {
		scope.And(builder.In("id", builder.Select("repo_id").From("access").Where(builder.Eq{"user_id": ctx.Doer.ID}.And(builder.Gte{"mode": perm.AccessModeAdmin}))))
	}
	return scope
}

func ActionsQueue(ctx *context.Context) {
	if !setting.Actions.Enabled {
		ctx.NotFound()
		return
	}
	actionView(ctx, "queue")
	ctx.Data["EnterpriseQueue"] = true
	opts, err := actionQueueSelection(ctx)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if pick := ctx.FormString("pick"); pick != "" {
		actionQueuePicker(ctx, opts, pick)
		return
	}
	shared_actions.RenderScopedJobQueue(ctx, opts, "enterprise/actions_queue")
}

func ActionsCancel(ctx *context.Context) {
	if !setting.Actions.Enabled {
		ctx.NotFound()
		return
	}
	ent := currentEnterprise(ctx)
	repoID, runID := ctx.FormInt64("repo_id"), ctx.FormInt64("run_id")
	repo, ok, err := db.Get[repo_model.Repository](ctx, builder.Eq{"id": repoID}.And(builder.In("id", actionQueueScope(ctx))))
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if !ok {
		deny(ctx, ent.ID, "actions.queue")
		return
	}
	permission, err := access_model.GetDoerRepoPermission(ctx, repo, ctx.Doer)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if !permission.IsAdmin() {
		deny(ctx, ent.ID, "actions.queue")
		return
	}
	run, err := actions_model.GetRunByRepoAndID(ctx, repoID, runID)
	if errors.Is(err, util.ErrNotExist) {
		ctx.NotFound()
		return
	}
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if run.Status.IsDone() {
		ctx.HTTPError(http.StatusConflict, http.StatusText(http.StatusConflict))
		return
	}
	run.Repo = repo
	jobs, err := actions_model.GetLatestAttemptJobsByRun(ctx, run)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if _, err = actions_service.CancelRun(ctx, run, jobs); err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if err = enterprise_model.Log(ctx, ent.ID, ctx.Doer.ID, "actions.cancel", fmt.Sprintf("repo_id=%d run_id=%d", repoID, runID)); err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	ctx.Redirect(actionQueueLink(ctx, ctx.FormInt64("owner_id"), ctx.FormInt64("filter_repo"), ctx.FormInt("page")))
}
