// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	gocontext "context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/perm"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
	enterprise_service "gitea.dev/services/enterprise"
)

func Teams(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	preparePage(ctx, "teams", ctx.Tr("enterprise.nav.teams"))
	page := portalPage(ctx, setting.UI.MembersPagingNum)
	keyword := ctx.FormTrim("q")
	memberID := ctx.FormInt64("member")
	if ctx.FormString("member") != "" {
		member, err := enterprise_model.IsMember(ctx, ent.ID, memberID)
		if err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
		if !member {
			ctx.NotFound()
			return
		}
		user, err := user_model.GetUserByID(ctx, memberID)
		if err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
		ctx.Data["TeamFilterUser"] = user
		from := peopleReturn(ctx, "members")
		ctx.Data["MemberTeamsBack"] = ent.Link() + "/" + from
		if preview := ctx.FormInt("preview"); preview > 0 {
			values := url.Values{"from": {from}, "page": {strconv.Itoa(preview)}}
			ctx.Data["MemberTeamsBack"] = ent.Link() + "/members/" + strconv.FormatInt(memberID, 10) + "/remove?" + values.Encode()
			ctx.Data["FromRemovalPreview"] = true
		}
	}
	teams, count, err := enterprise_model.SearchTeams(ctx, ent.ID, keyword, page, memberID)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	ids := make([]int64, 0, len(teams))
	for _, team := range teams {
		ids = append(ids, team.ID)
	}
	counts, err := enterprise_model.TeamMemberCounts(ctx, ent.ID, ids)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	ctx.Data["Teams"] = teams
	ctx.Data["TeamSizes"] = counts
	ctx.Data["PeopleSource"] = peopleSource("teams", ctx.Req.URL.Query())
	preparePeopleSearch(ctx, "search.team_kind", "", "")
	portalPager(ctx, page, count)
	renderPeoplePage(ctx, "enterprise/teams")
}

func Team(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	team, err := enterprise_model.GetTeam(ctx, ent.ID, ctx.PathParamInt64("teamID"))
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	preparePage(ctx, "teams", team.Name)
	ctx.Data["Team"] = team
	from := peopleReturn(ctx, "teams")
	ctx.Data["TeamFrom"] = from
	ctx.Data["FromMembers"] = strings.HasPrefix(from, "members")
	tab := ctx.FormString("tab", "members")
	ctx.Data["TeamTab"] = tab
	switch tab {
	case "members":
		err = prepareMembers(ctx, team.ID)
	case "repositories":
		err = prepareGrants(ctx, team.ID)
	case "settings":
		if ctx.Data["CanManageEnterprise"] != true {
			ctx.NotFound()
			return
		}
	default:
		ctx.NotFound()
		return
	}
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if ctx.Data["CanManageEnterprise"] == true && (tab == "members" || tab == "settings") {
		ok, err := enterprise_service.CanManageTeamGrants(ctx, ctx.Doer, ent.ID, team.ID)
		if err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
		ctx.Data["CanManageTeamGrants"] = ok
	}
	renderPeoplePage(ctx, "enterprise/teams_detail")
}

func NewTeam(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	team, err := enterprise_service.SaveTeam(ctx, ctx.Doer, ent.ID, 0, ctx.FormTrim("name"), ctx.FormTrim("description"))
	if err != nil {
		peopleFieldError(ctx, err, "name")
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.people.team_created", team.Name))
	target := ent.Link() + "/teams/" + strconv.FormatInt(team.ID, 10)
	if from := peopleReturn(ctx, "teams"); from != "teams" {
		target += "?from=" + url.QueryEscape(from)
	}
	ctx.JSONRedirect(target)
}

func EditTeam(ctx *context.Context) {
	teamID := ctx.PathParamInt64("teamID")
	if teamID <= 0 {
		ctx.JSONErrorNotFound()
		return
	}
	_, err := enterprise_service.SaveTeam(ctx, ctx.Doer, currentEnterprise(ctx).ID, teamID, ctx.FormTrim("name"), ctx.FormTrim("description"))
	if err != nil {
		peopleFieldError(ctx, err, "name")
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.people.team_updated"))
	ctx.JSONOK()
}

func DeleteTeam(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	if err := enterprise_service.DeleteTeam(ctx, ctx.Doer, ent.ID, ctx.PathParamInt64("teamID")); err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.people.team_deleted"))
	ctx.JSONRedirect(ent.Link() + "/" + peopleReturn(ctx, "teams"))
}

func AddTeamMember(ctx *context.Context) {
	if err := enterprise_service.AddTeamMember(ctx, ctx.Doer, currentEnterprise(ctx).ID, ctx.PathParamInt64("teamID"), ctx.FormTrim("username")); err != nil {
		peopleFieldError(ctx, err, "username")
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.people.team_member_added", ctx.FormTrim("username")))
	ctx.JSONOK()
}

func RemoveTeamMember(ctx *context.Context) {
	err := enterprise_service.RemoveTeamMember(ctx, ctx.Doer, currentEnterprise(ctx).ID, ctx.PathParamInt64("teamID"), ctx.PathParamInt64("userID"))
	if err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.people.team_member_removed"))
	ctx.JSONOK()
}

func prepareGrants(ctx *context.Context, teamID int64) error {
	page := portalPage(ctx, setting.UI.MembersPagingNum)
	hint := util.Iif(teamID == 0, "enterprise.people.search_collaborators", "enterprise.people.search_repositories")
	status := preparePeopleSearch(ctx, hint, "status", "enterprise.people.expiry",
		peopleOption{"permanent", "enterprise.people.permanent"}, peopleOption{"expiring", "enterprise.people.temporary"},
		peopleOption{"expired", "expired"})
	filter := enterprise_model.AccessFilter{Keyword: ctx.FormTrim("q"), Status: status}
	ent := currentEnterprise(ctx)
	grants, count, err := enterprise_service.VisibleGrants(ctx, ctx.Doer, ent, teamID, page, filter)
	if err != nil {
		return err
	}
	zone, err := time.LoadLocation(ent.TimeZone)
	if err != nil {
		return err
	}
	dates := make(map[int64]string, len(grants))
	for _, grant := range grants {
		if grant.ExpiresUnix > 0 {
			// The stored cutoff is exclusive. Show the last day with access.
			dates[grant.ID] = grant.ExpiresUnix.Add(-1).AsTimeInLocation(zone).Format(time.DateOnly)
		}
	}
	ctx.Data["GrantDates"] = dates
	ctx.Data["Today"] = timeutil.TimeStampNow().AsTimeInLocation(zone).Format(time.DateOnly)
	ctx.Data["Grants"] = grants
	portalPager(ctx, page, count)
	return nil
}

func GrantTeamRepository(ctx *context.Context) {
	teamID := ctx.PathParamInt64("teamID")
	if teamID <= 0 {
		ctx.JSONErrorNotFound()
		return
	}
	saveGrant(ctx, teamID, "")
}

func GrantCollaborator(ctx *context.Context) {
	saveGrant(ctx, 0, ctx.FormTrim("username"))
}

func saveGrant(ctx *context.Context, teamID int64, username string) {
	ent := currentEnterprise(ctx)
	opts := enterprise_service.GrantOptions{
		EnterpriseID: ent.ID,
		TeamID:       teamID,
		Username:     username,
		Repository:   ctx.FormTrim("repository"),
		Mode:         perm.ParseAccessMode(ctx.FormString("mode"), perm.AccessModeRead, perm.AccessModeWrite),
	}
	if value := ctx.FormTrim("expires"); value != "" {
		zone, err := time.LoadLocation(ent.TimeZone)
		if err != nil {
			ctx.JSONErrorAuto(err)
			return
		}
		day, err := time.ParseInLocation(time.DateOnly, value, zone)
		if err != nil || day.AddDate(0, 0, 1).Unix() <= int64(timeutil.TimeStampNow()) {
			ctx.JSONErrorWithField(ctx.Tr("enterprise.members.invalid_expiry"), "Expires")
			return
		}
		opts.ExpiresUnix = timeutil.TimeStamp(day.AddDate(0, 0, 1).Unix())
	}
	if ctx.FormString("grant_id") != "" {
		if err := editExistingGrant(ctx, ctx.FormInt64("grant_id"), opts); err != nil {
			ctx.JSONErrorAuto(err)
			return
		}
	} else if err := enterprise_service.GrantRepository(ctx, ctx.Doer, opts); err != nil {
		field := "repository"
		if teamID == 0 && (user_model.IsErrUserNotExist(err) || (errors.Is(err, util.ErrInvalidArgument) && strings.Count(opts.Repository, "/") == 1)) {
			field = "username"
		}
		peopleFieldError(ctx, err, field)
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.members.granted"))
	ctx.JSONOK()
}

// Bind edits to the original recipient and repository. A stale edit must not
// re-create a revoked grant or target a different account after a rename.
func editExistingGrant(ctx *context.Context, id int64, opts enterprise_service.GrantOptions) error {
	if id <= 0 {
		return util.ErrInvalidArgument
	}
	return db.WithTx(ctx, func(tx gocontext.Context) error {
		if err := enterprise_service.AuthorizeGrant(tx, ctx.Doer, opts.EnterpriseID, enterprise_model.RoleMember); err != nil {
			return err
		}
		grant, ok, err := db.GetByID[enterprise_model.Grant](tx, id)
		if err != nil {
			return err
		}
		if !ok || grant.EnterpriseID != opts.EnterpriseID || grant.TeamID != opts.TeamID {
			return util.ErrNotExist
		}
		repo, err := repo_model.GetRepositoryByID(tx, grant.RepoID)
		if err != nil {
			return err
		}
		if repo.OwnerID != grant.OrgID {
			return util.ErrNotExist
		}
		opts.Repository = repo.FullName()
		if grant.TeamID == 0 {
			user, err := user_model.GetUserByID(tx, grant.UserID)
			if err != nil {
				return err
			}
			opts.Username = user.Name
		}
		return enterprise_service.GrantRepository(tx, ctx.Doer, opts)
	})
}

func RevokeTeamRepository(ctx *context.Context) {
	teamID := ctx.PathParamInt64("teamID")
	if teamID <= 0 {
		ctx.JSONErrorNotFound()
		return
	}
	revokeGrant(ctx, teamID)
}

func RevokeCollaborator(ctx *context.Context) {
	revokeGrant(ctx, 0)
}

func revokeGrant(ctx *context.Context, teamID int64) {
	err := enterprise_service.RevokeRepositoryGrant(ctx, ctx.Doer, currentEnterprise(ctx).ID, teamID, ctx.PathParamInt64("grantID"))
	if err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.people.revoked"))
	ctx.JSONOK()
}
