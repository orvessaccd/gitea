// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"errors"
	"net/http"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/routers/web/usage"
	"gitea.dev/services/context"
	enterprise_service "gitea.dev/services/enterprise"
)

func portalPage(ctx *context.Context, pageSize int) db.ListOptions {
	page := db.ListOptions{Page: ctx.FormInt("page"), PageSize: pageSize}
	page.SetDefaultValues()
	return page
}

func portalPager(ctx *context.Context, page db.ListOptions, total int64) {
	ctx.Data["Total"] = total
	ctx.Data["Page"] = context.NewPagerBuilder(ctx).TotalCount(total).PerPageLimit(page.PageSize).CurPage(page.Page).Build()
}

// Reuse unfiltered list totals, including zero. The pager's Total can instead
// describe search results, invitations or transfer history.
func preparePortalMenu(ctx *context.Context) bool {
	if ctx.Data["PortalEnterpriseCount"] == nil {
		count, err := enterprise_service.CountPortalEnterprises(ctx, ctx.Doer)
		if err != nil {
			ctx.ServerErrorAuto(err)
			return false
		}
		ctx.Data["PortalEnterpriseCount"] = count
	}
	if ctx.Data["PendingInvitations"] == nil {
		count, err := enterprise_model.CountPendingInvitations(ctx, ctx.Doer.ID)
		if err != nil {
			ctx.ServerErrorAuto(err)
			return false
		}
		ctx.Data["PendingInvitations"] = count
	}
	if ctx.Data["PendingTransfers"] == nil {
		count, err := enterprise_service.CountPortalTransfers(ctx, ctx.Doer, 0)
		if err != nil {
			ctx.ServerErrorAuto(err)
			return false
		}
		ctx.Data["PendingTransfers"] = count
	}
	return true
}

func Index(ctx *context.Context) {
	preparePage(ctx, "index", ctx.Tr("enterprise.title"))
	keyword := ctx.FormTrim("q")
	page := portalPage(ctx, setting.UI.User.OrgPagingNum)
	entries, total, err := enterprise_service.PortalEnterprises(ctx, ctx.Doer, keyword, page)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	directory, err := enterprise_service.PortalDirectory(ctx, ctx.Doer, entries)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	canCreate, err := enterprise_service.CanCreate(ctx, ctx.Doer)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if keyword == "" {
		ctx.Data["PortalEnterpriseCount"] = total
	}
	if !preparePortalMenu(ctx) {
		return
	}
	ctx.Data["Keyword"] = keyword
	ctx.Data["Enterprises"] = directory
	ctx.Data["CanCreateEnterprise"] = canCreate
	portalPager(ctx, page, total)
	ctx.HTML(http.StatusOK, "enterprise/index")
}

func New(ctx *context.Context) {
	canCreate, err := enterprise_service.CanCreate(ctx, ctx.Doer)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if !canCreate {
		ctx.NotFound()
		return
	}
	preparePage(ctx, "new", ctx.Tr("enterprise.portal.new"))
	if !preparePortalMenu(ctx) {
		return
	}
	ctx.Data["FromEnterpriseAdmin"] = fromAdmin(ctx)
	ctx.Data["Profile"] = &enterprise_model.Enterprise{TimeZone: "UTC", DefaultVisibility: "private"}
	ctx.HTML(http.StatusOK, "enterprise/new")
}

func NewPost(ctx *context.Context) {
	ent := &enterprise_model.Enterprise{Slug: ctx.FormTrim("slug")}
	readProfile(ctx, ent)
	if err := enterprise_service.Create(ctx, ctx.Doer, ent); err != nil {
		if errors.Is(err, util.ErrAlreadyExist) {
			ctx.JSONErrorWithField(ctx.Tr("enterprise.portal.slug_taken"), "Slug")
		} else {
			ctx.JSONErrorAuto(err)
		}
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.portal.created", ent.Name))
	ctx.JSONRedirect(ent.Link() + adminQuery(ctx))
}

func Overview(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	preparePage(ctx, "overview", ctx.Tr("enterprise.nav.overview"))
	members, err := enterprise_service.CountActiveMembers(ctx, ent.ID)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	orgs, totalOrgs, err := enterprise_service.PortalOrganizations(ctx, ctx.Doer, ent, "", "", db.ListOptions{Page: 1, PageSize: 5})
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	totalRepos, err := enterprise_service.CountPortalRepositories(ctx, ctx.Doer, ent.ID)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if totalRepos > 0 {
		feeds, err := enterprise_service.PortalActivity(ctx, ctx.Doer, ent)
		if err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
		ctx.Data["Feeds"] = feeds
	}
	ctx.Data["MemberCount"] = members
	ctx.Data["OrgCount"] = totalOrgs
	ctx.Data["RepoCount"] = totalRepos
	ctx.Data["Organizations"] = orgs
	if ctx.Data["CanSecureEnterprise"] == true {
		notices, err := enterprise_service.GetPortalNotices(ctx, ctx.Doer, ent.ID)
		if err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
		ctx.Data["Notices"] = notices
	}
	if ctx.Data["CanManageEnterprise"] == true {
		pending, err := enterprise_service.CountPortalTransfers(ctx, ctx.Doer, ent.ID)
		if err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
		ctx.Data["PendingTransfers"] = pending
		rows, err := usage.Overview(ctx, ent.ID)
		if err != nil {
			log.Error("Failed to load quota summary for enterprise %d: %v", ent.ID, err)
			ctx.Data["UsageUnavailable"] = true
		} else {
			ctx.Data["UsageOverview"] = rows
		}
	}
	ctx.HTML(http.StatusOK, "enterprise/overview")
}

func Organizations(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	preparePage(ctx, "orgs", ctx.Tr("enterprise.nav.orgs"))
	page := portalPage(ctx, setting.UI.User.OrgPagingNum)
	keyword, visibility := ctx.FormTrim("q"), ctx.FormTrim("visibility")
	if _, ok := structs.OrgVisibilityMode(structs.VisibilityString(visibility)); !ok {
		visibility = ""
	}
	orgs, total, err := enterprise_service.PortalOrganizations(ctx, ctx.Doer, ent, keyword, visibility, page)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	ctx.Data["Organizations"] = orgs
	ctx.Data["Keyword"] = keyword
	ctx.Data["Visibility"] = visibility
	portalPager(ctx, page, total)
	ctx.HTML(http.StatusOK, "enterprise/orgs")
}

func NewOrganization(ctx *context.Context) {
	if !ctx.Doer.CanCreateOrganization() {
		ctx.HTTPError(http.StatusForbidden, ctx.Locale.TrString("org.form.create_org_not_allowed"))
		return
	}
	preparePage(ctx, "orgs", ctx.Tr("new_org"))
	ctx.Data["FromOverview"] = ctx.FormString("origin") == "overview"
	ctx.HTML(http.StatusOK, "enterprise/new_org")
}

func NewOrganizationPost(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	visibility, ok := structs.OrgVisibilityMode(structs.VisibilityString(ctx.FormString("visibility", ent.DefaultVisibility)))
	if !ok {
		ctx.JSONErrorWithField(ctx.Tr("enterprise.portal.invalid_visibility"), "Visibility")
		return
	}
	org := &organization.Organization{
		Name:                      ctx.FormTrim("org_name"),
		FullName:                  ctx.FormTrim("full_name"),
		Description:               ctx.FormTrim("description"),
		Visibility:                visibility,
		RepoAdminChangeTeamAccess: ctx.FormBool("repo_admin_change_team_access"),
		IsActive:                  true,
		Type:                      user_model.UserTypeOrganization,
	}
	if err := enterprise_service.CreateOrganization(ctx, ctx.Doer, ent.ID, org); err != nil {
		var reserved db.ErrNameReserved
		var forbidden db.ErrNamePatternNotAllowed
		switch {
		case user_model.IsErrUserAlreadyExist(err), errors.Is(err, util.ErrAlreadyExist):
			ctx.JSONErrorWithField(ctx.Tr("form.org_name_been_taken"), "OrgName")
		case errors.As(err, &reserved):
			ctx.JSONErrorWithField(ctx.Tr("org.form.name_reserved", reserved.Name), "OrgName")
		case errors.As(err, &forbidden):
			ctx.JSONErrorWithField(ctx.Tr("org.form.name_pattern_not_allowed", forbidden.Pattern), "OrgName")
		case organization.IsErrUserNotAllowedCreateOrg(err):
			ctx.JSONError(ctx.Tr("org.form.create_org_not_allowed"))
		default:
			ctx.JSONErrorAuto(err)
		}
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.portal.org_created", org.Name))
	ctx.JSONRedirect(ent.Link() + "/orgs")
}

func Repositories(ctx *context.Context) {
	preparePage(ctx, "repositories", ctx.Tr("enterprise.nav.repositories"))
	sort := ctx.FormString("sort", "recentupdate")
	orderBy, ok := repo_model.OrderByFlatMap[sort]
	if !ok {
		sort, orderBy = "recentupdate", db.SearchOrderByRecentUpdated
	}
	opts := repo_model.SearchRepoOptions{
		ListOptions:        portalPage(ctx, setting.UI.User.RepoPagingNum),
		OrderBy:            orderBy + ", id ASC",
		Keyword:            ctx.FormTrim("q"),
		Language:           ctx.FormTrim("language"),
		IncludeDescription: setting.UI.SearchRepoDescription,
		Archived:           ctx.FormOptionalBool("archived"),
		Fork:               ctx.FormOptionalBool("fork"),
		Mirror:             ctx.FormOptionalBool("mirror"),
		Template:           ctx.FormOptionalBool("template"),
		IsPrivate:          ctx.FormOptionalBool("private"),
	}
	repos, total, err := enterprise_service.PortalRepositories(ctx, ctx.Doer, currentEnterprise(ctx), opts)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	ctx.Data["ShowRepoOwnerOnList"] = true
	ctx.Data["ShowRepoOwnerAvatar"] = true
	ctx.Data["SortType"] = sort
	ctx.Data["Keyword"] = opts.Keyword
	ctx.Data["Language"] = opts.Language
	ctx.Data["IsArchived"] = opts.Archived
	ctx.Data["IsFork"] = opts.Fork
	ctx.Data["IsMirror"] = opts.Mirror
	ctx.Data["IsTemplate"] = opts.Template
	ctx.Data["IsPrivate"] = opts.IsPrivate
	ctx.Data["Repos"] = repos
	portalPager(ctx, opts.ListOptions, total)
	ctx.HTML(http.StatusOK, "enterprise/repositories")
}
