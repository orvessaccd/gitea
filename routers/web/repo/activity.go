// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	activities_model "gitea.dev/models/activities"
	git_model "gitea.dev/models/git"
	"gitea.dev/models/unit"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
	repo_service "gitea.dev/services/repository"
)

const tplActivity templates.TplName = "repo/activity"

func activityAccess(ctx *context.Context) activities_model.PulseAccess {
	return activities_model.PulseAccess{
		Releases: ctx.Repo.Permission.CanRead(unit.TypeReleases),
		Issues:   ctx.Repo.Permission.CanRead(unit.TypeIssues),
		Pulls:    ctx.Repo.Permission.CanRead(unit.TypePullRequests),
		Code:     ctx.Repo.Permission.CanRead(unit.TypeCode),
	}
}

func activityBranchExists(ctx *context.Context) bool {
	repo := ctx.Repo.Repository
	exists, err := git_model.IsBranchExist(ctx, repo.ID, repo.DefaultBranch)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return false
	}
	if !exists {
		ctx.Data["NotFoundPrompt"] = ctx.Tr("repo.branch.default_branch_not_exist", repo.DefaultBranch)
		ctx.NotFound()
	}
	return exists
}

// Activity renders only the navigation and loading placeholders.
func Activity(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("repo.activity")
	ctx.Data["PageIsActivity"] = true
	ctx.Data["PageIsPulse"] = true
	now := time.Now()
	period := ctx.PathParam("period")
	from := repo_service.PulseStart(period, now)
	if from.IsZero() {
		period = "weekly"
		from = repo_service.PulseStart(period, now)
	}
	ctx.Data["DateFrom"] = from
	ctx.Data["DateUntil"] = now
	ctx.Data["Period"] = period
	ctx.Data["PeriodText"] = ctx.Tr("repo.activity.period." + period)
	if ctx.Repo.Permission.CanRead(unit.TypeCode) && !activityBranchExists(ctx) {
		return
	}
	ctx.HTML(http.StatusOK, tplActivity)
}

func ActivityData(ctx *context.Context) {
	servePulse(ctx, ctx.PathParam("section"), false)
}

// ActivityAuthors keeps the existing JSON array response and shares the Pulse Git scan.
func ActivityAuthors(ctx *context.Context) {
	servePulse(ctx, "code", true)
}

func servePulse(ctx *context.Context, section string, authorsOnly bool) {
	ctx.Resp.Header().Set("Cache-Control", "private, no-store")
	access := activityAccess(ctx)
	if !access.CanRead(section) {
		ctx.JSONErrorNotFound()
		return
	}
	if section == "code" && !activityBranchExists(ctx) {
		return
	}
	period := ctx.PathParam("period")
	if repo_service.PulseStart(period, time.Now()).IsZero() {
		if !authorsOnly {
			ctx.JSONErrorNotFound()
			return
		}
		period = "weekly"
	}
	p := repo_service.PulseRequest{Period: period, Section: section, Access: access, AuthorsOnly: authorsOnly}
	if section != "summary" && section != "code" {
		p.Limit = 20
		if ctx.FormString("limit") != "" {
			p.Limit = ctx.FormInt("limit")
		}
		p.Page = 1
		if ctx.FormString("page") != "" {
			p.Page = ctx.FormInt("page")
		}
		if p.Limit < 1 || p.Limit > 50 || p.Page < 1 || p.Page > math.MaxInt/p.Limit {
			ctx.JSONError("Invalid activity page or limit")
			return
		}
	}

	result, err := repo_service.GetPulse(ctx, ctx.Cache, ctx.Repo.Repository, p)
	if ctx.Err() != nil {
		// A period change aborts the old HTTP request, not the shared generator.
		return
	}
	if errors.Is(err, repo_service.ErrAwaitGeneration) {
		ctx.Resp.Header().Set("Retry-After", "1")
		ctx.Status(http.StatusAccepted)
		return
	}
	if err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	if section == "code" && result.Generated {
		allowed, err := ctx.CanStillReadActivityCode()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			ctx.JSONErrorAuto(err)
			return
		}
		if !allowed {
			ctx.JSONErrorNotFound()
			return
		}
	}
	if authorsOnly {
		ctx.JSON(http.StatusOK, result.Authors)
		return
	}
	if result.PulsePage != nil {
		ctx.SetTotalCountHeader(result.Total)
		for i := range result.Items {
			item := &result.Items[i]
			switch {
			case section == "releases":
				item.URL = ctx.Repo.RepoLink + "/src/" + util.PathEscapeSegments(item.Tag)
			case item.IsPull:
				item.URL = fmt.Sprintf("%s/pulls/%d", ctx.Repo.RepoLink, item.Index)
			default:
				item.URL = fmt.Sprintf("%s/issues/%d", ctx.Repo.RepoLink, item.Index)
			}
		}
	}
	ctx.JSON(http.StatusOK, result)
}
