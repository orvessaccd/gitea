// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"

	"xorm.io/builder"
)

func actionQueueLink(ctx *context.Context, ownerID, repoID int64, page int) string {
	query := url.Values{}
	if status := ctx.FormString("status"); status == actions_model.StatusWaiting.String() || status == actions_model.StatusRunning.String() {
		query.Set("status", status)
	}
	if ownerID > 0 {
		query.Set("owner_id", strconv.FormatInt(ownerID, 10))
	}
	if repoID > 0 {
		query.Set("repo_id", strconv.FormatInt(repoID, 10))
	}
	if page > 1 {
		query.Set("page", strconv.Itoa(page))
	}
	link := currentEnterprise(ctx).Link() + "/actions/queue"
	if len(query) > 0 {
		link += "?" + query.Encode()
	}
	return link
}

// Validate the selected filter independently of the queue so it survives auto-refresh
// after the last job in that repository has finished.
func actionQueueSelection(ctx *context.Context) (actions_model.JobQueueOptions, error) {
	opts := actions_model.JobQueueOptions{RepoScope: actionQueueScope(ctx)}
	if ownerID := ctx.FormInt64("owner_id"); ownerID > 0 {
		owners := builder.Select("owner_id").From("repository").Where(builder.In("id", opts.RepoScope))
		owner, ok, err := db.Get[user_model.User](ctx, builder.Eq{"id": ownerID}.And(builder.In("id", owners)))
		if err != nil {
			return opts, err
		}
		if !ok {
			return opts, util.ErrNotExist
		}
		opts.OwnerID = owner.ID
		ctx.Data["JobQueueFilterOwnerName"] = owner.Name
	}
	if repoID := ctx.FormInt64("repo_id"); repoID > 0 {
		repo, ok, err := db.Get[repo_model.Repository](ctx, builder.Eq{"id": repoID}.And(builder.In("id", opts.RepoScope)))
		if err != nil {
			return opts, err
		}
		if !ok || opts.OwnerID > 0 && repo.OwnerID != opts.OwnerID {
			return opts, util.ErrNotExist
		}
		opts.RepoID = repo.ID
		ctx.Data["JobQueueFilterRepoName"] = repo.FullName()
	}
	return opts, nil
}

func actionRepositorySearch(keyword string) builder.Cond {
	if keyword == "" {
		return builder.NewCond()
	}
	if owner, repo, found := strings.Cut(keyword, "/"); found {
		return builder.And(db.BuildCaseInsensitiveLike("owner_name", owner), db.BuildCaseInsensitiveLike("name", repo))
	}
	return builder.Or(db.BuildCaseInsensitiveLike("owner_name", keyword), db.BuildCaseInsensitiveLike("name", keyword))
}

func actionQueuePicker(ctx *context.Context, opts actions_model.JobQueueOptions, pick string) {
	page := portalPage(ctx, setting.UI.User.RepoPagingNum)
	skip, take := page.GetSkipTake()
	keyword := ctx.FormTrim("q")
	active := builder.And(builder.In("id", opts.RepoScope), builder.In("id", actions_model.JobQueueRepoIDsQuery()))
	var total int64
	var err error
	switch pick {
	case "owner":
		cond := builder.In("id", builder.Select("owner_id").From("repository").Where(active))
		if keyword != "" {
			cond = cond.And(db.BuildCaseInsensitiveLike("name", keyword))
		}
		var owners []*user_model.User
		total, err = db.GetEngine(ctx).Where(cond).Cols("id", "name").Asc("lower_name", "id").Limit(take, skip).FindAndCount(&owners)
		ctx.Data["QueueOwners"] = owners
	case "repo":
		if opts.OwnerID > 0 {
			active = active.And(builder.Eq{"owner_id": opts.OwnerID})
		}
		active = active.And(actionRepositorySearch(keyword))
		var repos []*repo_model.Repository
		total, err = db.GetEngine(ctx).Where(active).Cols("id", "name", "owner_name").Asc("owner_name", "lower_name", "id").Limit(take, skip).FindAndCount(&repos)
		ctx.Data["QueueRepos"] = repos
	default:
		ctx.NotFound()
		return
	}
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if page.Page > 1 && int64(skip) >= total {
		query := ctx.Req.URL.Query()
		query.Set("page", strconv.FormatInt(max(1, (total+int64(take)-1)/int64(take)), 10))
		ctx.Redirect(currentEnterprise(ctx).Link() + "/actions/queue?" + query.Encode())
		return
	}
	portalPager(ctx, page, total)
	ctx.Data["QueuePick"] = pick
	ctx.Data["QueueKeyword"] = keyword
	ctx.Data["QueueOwnerID"] = opts.OwnerID
	ctx.Data["QueueRepoID"] = opts.RepoID
	ctx.Data["QueueStatus"] = ctx.FormString("status")
	ctx.Data["QueuePage"] = max(1, ctx.FormInt("queue_page"))
	ctx.Data["QueueReturn"] = actionQueueLink(ctx, opts.OwnerID, opts.RepoID, ctx.FormInt("queue_page"))
	ctx.HTML(http.StatusOK, "enterprise/actions_queue_picker")
}
