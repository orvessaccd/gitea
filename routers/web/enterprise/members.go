// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
	enterprise_service "gitea.dev/services/enterprise"
)

type memberRow struct {
	*enterprise_model.Member
	enterprise_model.MemberTeams
	User *user_model.User
}

// If a mutation removed the last result on this page, use the actual last
// page instead of rendering an empty list with a clamped page indicator.
func renderPeoplePage(ctx *context.Context, name templates.TplName) {
	if page, ok := ctx.Data["Page"].(*context.Pagination); ok && ctx.FormInt("page") > page.Paginator.Current() {
		query := ctx.Req.URL.Query()
		query.Set("page", strconv.Itoa(page.Paginator.Current()))
		ctx.Redirect(ctx.Link + "?" + query.Encode())
		return
	}
	ctx.HTML(http.StatusOK, name)
}

func memberTeamQuery(query url.Values) url.Values {
	values := url.Values{}
	id, err := strconv.ParseInt(query.Get("member"), 10, 64)
	if err != nil || id <= 0 {
		return values
	}
	values.Set("member", strconv.FormatInt(id, 10))
	if source, raw, _ := strings.Cut(query.Get("from"), "?"); source == "members" {
		params, _ := url.ParseQuery(raw)
		values.Set("from", peopleSource("members", params))
	}
	if n, err := strconv.Atoi(query.Get("preview")); err == nil && n > 0 {
		values.Set("preview", strconv.Itoa(n))
	}
	return values
}

// Rebuild return links from local list filters only. A detail page has
// its own query and pagination, independent of the list it was opened from.
func peopleSource(list string, query url.Values) string {
	values := url.Values{}
	if list == "teams" {
		values = memberTeamQuery(query)
	}
	if q := strings.TrimSpace(query.Get("q")); q != "" {
		values.Set("q", q)
	}
	if n, err := strconv.Atoi(query.Get("page")); err == nil && n > 1 {
		values.Set("page", strconv.Itoa(n))
	}
	if role := query.Get("role"); list == "members" && enterprise_model.ValidRole(role) {
		values.Set("role", role)
	}
	if len(values) == 0 {
		return list
	}
	return list + "?" + values.Encode()
}

func peopleReturn(ctx *context.Context, fallback string) string {
	list, raw, _ := strings.Cut(ctx.FormString("from"), "?")
	if list != fallback && !(fallback == "teams" && list == "members") {
		return fallback
	}
	values, _ := url.ParseQuery(raw)
	return peopleSource(list, values)
}

type peopleOption struct {
	Value string
	Label string
}

func preparePeopleSearch(ctx *context.Context, placeholder, key, title string, options ...peopleOption) string {
	ctx.Data["Keyword"] = ctx.FormTrim("q")
	ctx.Data["SearchPlaceholder"] = placeholder
	ctx.Data["FilterName"] = key
	ctx.Data["FilterTitle"] = title
	ctx.Data["FilterOptions"] = options
	ctx.Data["SelectedFilter"] = ""
	query := url.Values{}
	if ctx.Data["TeamFilterUser"] != nil {
		query = memberTeamQuery(ctx.Req.URL.Query())
	}
	if tab := ctx.FormString("tab"); tab != "" && tab != "members" {
		query.Set("tab", tab)
	}
	if from, ok := ctx.Data["TeamFrom"].(string); ok && from != "teams" {
		query.Set("from", from)
	}
	ctx.Data["SearchParams"] = query
	clearURL := ctx.Link
	if len(query) > 0 {
		clearURL += "?" + query.Encode()
	}
	ctx.Data["ClearSearch"] = clearURL
	if len(options) == 0 {
		return ""
	}
	selected := ctx.FormString(key)
	for _, option := range options {
		if option.Value == selected {
			ctx.Data["SelectedFilter"] = selected
			ctx.Data["FilterTitle"] = option.Label
			return selected
		}
	}
	return ""
}

func peopleFieldError(ctx *context.Context, err error, field string) {
	msg, code := util.ErrorUnwrapForHTML(err, ctx.Locale)
	if msg != "" && (code == http.StatusBadRequest || code == http.StatusConflict || code == http.StatusNotFound) {
		ctx.JSONErrorWithField(msg, field)
		return
	}
	ctx.JSONErrorAuto(err)
}

func prepareMembers(ctx *context.Context, teamID int64) error {
	ent := currentEnterprise(ctx)
	page := portalPage(ctx, setting.UI.MembersPagingNum)
	role := preparePeopleSearch(ctx, "enterprise.people.search_members", "role", "enterprise.members.role",
		peopleOption{enterprise_model.RoleOwner, "enterprise.access.owner"},
		peopleOption{enterprise_model.RoleAdmin, "enterprise.access.admin"},
		peopleOption{enterprise_model.RoleSecurity, "enterprise.access.security"},
		peopleOption{enterprise_model.RoleMember, "enterprise.access.member"})
	members, count, err := enterprise_model.SearchMembers(ctx, ent.ID, teamID, ctx.FormTrim("q"), page, role)
	if err != nil {
		return err
	}
	ids := make([]int64, 0, len(members))
	for _, m := range members {
		ids = append(ids, m.UserID)
	}
	users, err := user_model.GetUsersMapByIDs(ctx, ids)
	if err != nil {
		return err
	}
	var teams map[int64]enterprise_model.MemberTeams
	if teamID == 0 {
		teams, err = enterprise_model.MemberTeamSummaries(ctx, ent.ID, ids)
		if err != nil {
			return err
		}
	}
	rows := make([]memberRow, 0, len(members))
	for _, m := range members {
		rows = append(rows, memberRow{Member: m, MemberTeams: teams[m.UserID], User: user_model.GetPossibleUserFromMap(m.UserID, users)})
	}
	ctx.Data["Members"] = rows
	portalPager(ctx, page, count)
	return nil
}

func Members(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	preparePage(ctx, "members", ctx.Tr("enterprise.nav.members"))
	ctx.Data["AssignableRoles"] = []string{enterprise_model.RoleMember, enterprise_model.RoleSecurity, enterprise_model.RoleAdmin}
	tab := ctx.FormString("tab", "members")
	ctx.Data["MembersTab"] = tab
	switch tab {
	case "members":
		ctx.Data["PeopleSource"] = peopleSource("members", ctx.Req.URL.Query())
		if err := prepareMembers(ctx, 0); err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
	case "invitations":
		if ctx.Data["CanManageEnterprise"] == true {
			page := portalPage(ctx, setting.UI.MembersPagingNum)
			status := preparePeopleSearch(ctx, "enterprise.people.search_invitations", "status", "enterprise.people.invitation_status",
				peopleOption{"approval", "enterprise.members.pending"}, peopleOption{"sent", "enterprise.people.sent"})
			filter := enterprise_model.AccessFilter{Keyword: ctx.FormTrim("q"), Status: status}
			invitations, count, err := enterprise_model.ListEnterpriseInvitations(ctx, ent.ID, page, filter)
			if err != nil {
				ctx.ServerErrorAuto(err)
				return
			}
			ids := make([]int64, 0, 2*len(invitations))
			for _, invitation := range invitations {
				ids = append(ids, invitation.UserID, invitation.InvitedBy)
			}
			users, err := user_model.GetUsersMapByIDs(ctx, ids)
			if err != nil {
				ctx.ServerErrorAuto(err)
				return
			}
			for _, id := range ids {
				users[id] = user_model.GetPossibleUserFromMap(id, users)
			}
			ctx.Data["Invitations"] = invitations
			ctx.Data["InviteUsers"] = users
			portalPager(ctx, page, count)
		}
	case "collaborators":
		if ctx.Data["CanManageEnterprise"] != true {
			ctx.NotFound()
			return
		}
		allowed, err := enterprise_model.AllowExternalCollaborators(ctx, ent.ID)
		if err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
		ctx.Data["ExternalBlocked"] = !allowed
		if err := prepareGrants(ctx, 0); err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
	default:
		ctx.NotFound()
		return
	}
	renderPeoplePage(ctx, "enterprise/members")
}

func InviteMembers(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	err := enterprise_service.InviteMembers(ctx, ctx.Doer, ent.ID, ctx.FormTrim("usernames"), ctx.FormString("role", enterprise_model.RoleMember))
	if err != nil {
		peopleFieldError(ctx, err, "usernames")
		return
	}
	if ctx.Data["CanManageEnterprise"] == true {
		ctx.Flash.Success(ctx.Tr("enterprise.members.invited"))
	} else {
		ctx.Flash.Success(ctx.Tr("enterprise.members.requested"))
	}
	ctx.JSONOK()
}

func ReviewInvitation(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	decision := ctx.FormString("decision")
	if err := enterprise_service.ReviewInvitation(ctx, ctx.Doer, ent.ID, ctx.PathParamInt64("invitationID"), decision); err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.people.invitation_" + decision))
	ctx.JSONOK()
}

func Invitations(ctx *context.Context) {
	preparePage(ctx, "invitations", ctx.Tr("enterprise.members.invitations"))
	page := portalPage(ctx, setting.UI.MembersPagingNum)
	invitations, count, err := enterprise_model.ListPendingInvitations(ctx, ctx.Doer.ID, page)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	enterprises := make(map[int64]*enterprise_model.Enterprise)
	if len(invitations) != 0 {
		ids := make([]int64, 0, len(invitations))
		for _, invite := range invitations {
			ids = append(ids, invite.EnterpriseID)
		}
		if err := db.GetEngine(ctx).Cols("id", "slug", "name", "avatar_url", "brand_color").In("id", ids).Find(&enterprises); err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
	}
	ctx.Data["Invitations"] = invitations
	ctx.Data["InviteEnterprises"] = enterprises
	ctx.Data["PendingInvitations"] = count
	if !preparePortalMenu(ctx) {
		return
	}
	portalPager(ctx, page, count)
	renderPeoplePage(ctx, "enterprise/invitations")
}

func InvitationRespond(ctx *context.Context) {
	decision := ctx.FormString("decision")
	if decision != "accept" && decision != "decline" {
		ctx.JSONErrorAuto(util.ErrInvalidArgument)
		return
	}
	if err := enterprise_service.RespondToInvitation(ctx, ctx.Doer, ctx.PathParamInt64("invitationID"), decision == "accept"); err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	if decision == "accept" {
		ctx.Flash.Success(ctx.Tr("enterprise.members.accepted"))
		ctx.JSONRedirect(setting.AppSubURL + enterprise_model.WebPrefix())
		return
	}
	ctx.JSONOK()
}

func ChangeMemberRole(ctx *context.Context) {
	if err := enterprise_service.ChangeRole(ctx, ctx.Doer, currentEnterprise(ctx).ID, ctx.PathParamInt64("userID"), ctx.FormString("role")); err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.members.role_changed"))
	ctx.JSONOK()
}

func MemberRemoval(ctx *context.Context) {
	page := portalPage(ctx, setting.UI.MembersPagingNum)
	preview, err := enterprise_service.PreviewMemberRemoval(ctx, ctx.Doer, currentEnterprise(ctx), ctx.PathParamInt64("userID"), page)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	preparePage(ctx, "members", ctx.Tr("enterprise.members.review_access"))
	ctx.Data["PeopleSource"] = peopleReturn(ctx, "members")
	ctx.Data["Impact"] = preview
	portalPager(ctx, page, preview.VisibleRepositories)
	renderPeoplePage(ctx, "enterprise/members_remove")
}

func RemoveMember(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	userID := ctx.PathParamInt64("userID")
	if err := enterprise_service.RemoveMember(ctx, ctx.Doer, ent.ID, userID); err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	if userID == ctx.Doer.ID {
		ctx.JSONRedirect(setting.AppSubURL + enterprise_model.WebPrefix())
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.people.removed"))
	ctx.JSONRedirect(ent.Link() + "/" + peopleReturn(ctx, "members"))
}
