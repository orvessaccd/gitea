// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"net/http"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/models/organization"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/structs"
	"gitea.dev/services/context"

	"xorm.io/builder"
)

// Only suggest names that can be used by the current enterprise manager.
// ChangeAction independently validates every submitted target.
func actionChoices(ctx *context.Context, pick string) {
	if !setting.Actions.Enabled || ctx.Data["CanManageEnterprise"] != true || currentEnterprise(ctx).Suspended {
		ctx.NotFound()
		return
	}
	page := portalPage(ctx, 6)
	skip, take := page.GetSkipTake()
	query := ctx.FormTrim("q")
	names := make([]string, 0, take)
	var more bool
	switch pick {
	case "org":
		orgs := builder.Select("org_id").From("enterprise_org").Where(builder.Eq{"enterprise_id": currentEnterprise(ctx).ID})
		cond := builder.In("id", orgs)
		if !user_model.DoerIsSiteAdminFullAccess(ctx.Doer) {
			owned := builder.Select("team_user.org_id").From("team_user").
				InnerJoin("team", "team.id = team_user.team_id AND team.org_id = team_user.org_id").
				Where(builder.Eq{"team_user.uid": ctx.Doer.ID, "team.lower_name": strings.ToLower(organization.OwnerTeamName)})
			cond = cond.And(builder.In("id", owned))
		}
		if query != "" {
			cond = cond.And(db.BuildCaseInsensitiveLike("name", query))
		}
		var users []*user_model.User
		if err := db.GetEngine(ctx).Where(cond).Cols("name").Asc("lower_name", "id").Limit(take+1, skip).Find(&users); err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
		more = len(users) > take
		for _, u := range users[:min(take, len(users))] {
			names = append(names, u.Name)
		}
	case "repo", "workflow":
		cond := builder.In("id", actionQueueScope(ctx)).And(builder.Eq{"is_fork": false, "is_archived": false})
		if pick == "workflow" {
			publicOwners := builder.Select("id").From("`user`").Where(builder.Eq{"visibility": structs.VisibleTypePublic})
			cond = cond.And(builder.Eq{"is_mirror": false, "is_private": false}, builder.In("owner_id", publicOwners))
		}
		cond = cond.And(actionRepositorySearch(query))
		var repos []*repo_model.Repository
		if err := db.GetEngine(ctx).Where(cond).Asc("owner_name", "lower_name", "id").Limit(take+1, skip).Find(&repos); err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
		more = len(repos) > take
		for _, repo := range repos[:min(take, len(repos))] {
			permission, err := access_model.GetDoerRepoPermission(ctx, repo, ctx.Doer)
			if err != nil {
				ctx.ServerErrorAuto(err)
				return
			}
			if permission.IsAdmin() {
				names = append(names, repo.FullName())
			}
		}
	default:
		ctx.NotFound()
		return
	}
	ctx.Resp.Header().Set("Cache-Control", "no-store")
	ctx.JSON(http.StatusOK, map[string]any{"names": names, "more": more})
}
