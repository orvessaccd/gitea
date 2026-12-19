// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package context

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/reqctx"
	"gitea.dev/modules/util"

	"github.com/go-chi/chi/v5"
)

func (ctx *Context) LoadRepoWebPaths(repos []*repo_model.Repository) error {
	users := make(user_model.UserList, 0, len(repos))
	for _, repo := range repos {
		if repo.Owner != nil {
			users = append(users, repo.Owner)
		}
	}
	return users.LoadEnterpriseWebPaths(ctx)
}

func (ctx *Context) LoadOrgWebPaths(orgs []*organization.Organization) error {
	users := make(user_model.UserList, 0, len(orgs))
	for _, org := range orgs {
		users = append(users, org.AsUser())
	}
	return users.LoadEnterpriseWebPaths(ctx)
}

type enterpriseRouteKey struct{}

type enterpriseOrgRoute struct {
	slug, owner, tail string
	management        bool
	orgID             int64
	enterprise        *enterprise_model.Enterprise
}

func EnterpriseRoutePrefix() string {
	return enterprise_model.WebPrefix()
}

func parseEnterpriseOrgRoute(path string) *enterpriseOrgRoute {
	path, ok := strings.CutPrefix(path, EnterpriseRoutePrefix()+"/")
	if !ok {
		return nil
	}
	slug, rest, _ := strings.Cut(path, "/")
	rest, ok = strings.CutPrefix(rest, "orgs/")
	if !ok || slug == "" || rest == "" {
		return nil
	}
	owner, _, _ := strings.Cut(rest, "/")
	tail := rest[len(owner):]
	management := strings.HasPrefix(tail, "/-/org/")
	if management {
		tail = strings.TrimPrefix(tail, "/-/org")
	}
	return &enterpriseOrgRoute{slug: slug, owner: owner, tail: tail, management: management}
}

func (route *enterpriseOrgRoute) internalPath() string {
	if route.management {
		return "/org/" + route.owner + route.tail
	}
	if route.tail == "" {
		for _, suffix := range []string{".rss", ".atom"} {
			if name, ok := strings.CutSuffix(route.owner, suffix); ok {
				route.owner = name
				route.tail = suffix
				return "/-/ownername" + suffix + "/" + name
			}
		}
	}
	return "/" + route.owner + route.tail
}

// EnterpriseOrgRoute rewrites only chi's matching path. Requests, including POST bodies
// and the original escaped URL seen by templates and handlers, remain unchanged.
func EnterpriseOrgRoute(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rctx := chi.RouteContext(req.Context())
		if route := parseEnterpriseOrgRoute(rctx.RoutePath); route != nil {
			rctx.RoutePath = route.internalPath()
			reqctx.GetRequestDataStore(req.Context()).SetContextValue(enterpriseRouteKey{}, route)
		}
		next.ServeHTTP(w, req)
	})
}

func getEnterpriseRoute(ctx *Context) *enterpriseOrgRoute {
	route, _ := ctx.GetContextValue(enterpriseRouteKey{}).(*enterpriseOrgRoute)
	return route
}

// ValidateEnterpriseOrgRoute checks the tenant binding before dispatch, including
// on renamed organizations. Resource access still goes through the original middleware.
func ValidateEnterpriseOrgRoute(ctx *Context) {
	route := getEnterpriseRoute(ctx)
	if route == nil {
		return
	}
	param := "username"
	if route.management {
		param = "org"
	}
	if route.owner == "" || route.owner != ctx.PathParamRaw(param) {
		ctx.NotFound()
		return
	}
	name := ctx.PathParam(param)
	org, err := organization.GetOrgByName(ctx, name)
	if organization.IsErrOrgNotExist(err) {
		var id int64
		if id, err = user_model.LookupUserRedirect(ctx, name); err == nil {
			if org, err = organization.GetOrgByID(ctx, id); err == nil {
				ctx.SetPathParam(param, org.Name)
			}
		}
	}
	if err != nil {
		if errors.Is(err, util.ErrNotExist) {
			ctx.NotFound()
			return
		}
		ctx.ServerErrorAuto(err)
		return
	}
	if !org.AsUser().IsOrganization() || (!ctx.IsSigned && (org.Visibility.IsPrivate() || org.Visibility.IsInternal())) {
		ctx.NotFound()
		return
	}
	e, err := enterprise_model.GetByOrgID(ctx, org.ID)
	if err != nil && !errors.Is(err, util.ErrNotExist) {
		ctx.ServerErrorAuto(err)
		return
	}
	slug, err := url.PathUnescape(route.slug)
	if err != nil || e == nil || !strings.EqualFold(slug, e.Slug) {
		ctx.NotFound()
		return
	}
	route.orgID, route.enterprise = org.ID, e
}

func prepareEnterpriseWebPath(ctx *Context, owner *user_model.User) {
	if route := bindEnterpriseRoute(ctx, owner); route != nil {
		owner.SetEnterpriseWebPath(route.enterprise)
	}
}

func bindEnterpriseRoute(ctx *Context, owner *user_model.User) *enterpriseOrgRoute {
	if route := getEnterpriseRoute(ctx); route != nil {
		if route.orgID != owner.ID || !owner.IsOrganization() {
			ctx.NotFound()
			return nil
		}
		return route
	}
	if !owner.IsOrganization() || (!owner.Visibility.IsPrivate() && !owner.Visibility.IsInternal()) {
		return nil
	}
	path := ctx.Req.URL.EscapedPath()
	management := strings.HasPrefix(path, "/org/")
	prefix := "/" + ctx.PathParamRaw("username")
	if management {
		prefix = "/org/" + ctx.PathParamRaw("org")
	}
	tail, ok := strings.CutPrefix(path, prefix)
	if !ok || (tail != "" && !strings.HasPrefix(tail, "/")) {
		return nil
	}
	e, err := enterprise_model.GetByOrgID(ctx, owner.ID)
	if errors.Is(err, util.ErrNotExist) {
		return nil
	}
	if err != nil {
		ctx.ServerErrorAuto(err)
		return nil
	}
	route := &enterpriseOrgRoute{orgID: owner.ID, enterprise: e, tail: tail, management: management}
	ctx.SetContextValue(enterpriseRouteKey{}, route)
	return route
}

// Resolve renamed web resources in place so the destination's authorization runs
// before issuing a redirect. Git and API clients keep their original redirect handling.
func enterpriseOrgAlias(ctx *Context, id int64) *user_model.User {
	if ctx == nil {
		return nil
	}
	owner, err := user_model.GetUserByID(ctx, id)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return nil
	}
	route := bindEnterpriseRoute(ctx, owner)
	if route == nil {
		return nil
	}
	if route.management {
		ctx.SetPathParam("org", owner.Name)
	} else {
		ctx.SetPathParam("username", owner.Name)
	}
	return owner
}

func enterpriseRepoAlias(ctx *Context, id int64) *repo_model.Repository {
	repo, err := repo_model.GetRepositoryByID(ctx, id)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return nil
	}
	if err := repo.LoadOwner(ctx); err != nil {
		ctx.ServerErrorAuto(err)
		return nil
	}
	route := bindEnterpriseRoute(ctx, repo.Owner)
	if route == nil {
		return nil
	}
	rest := strings.TrimPrefix(route.tail, "/"+ctx.PathParamRaw("reponame"))
	route.tail = "/" + url.PathEscape(repo.Name) + rest
	ctx.SetPathParam("username", repo.OwnerName)
	ctx.SetPathParam("reponame", repo.Name)
	ctx.Repo.Owner = repo.Owner
	ctx.ContextUser = repo.Owner
	ctx.Data["ContextUser"] = repo.Owner
	return repo
}

func isEnterprisePage(req *http.Request, tail string) bool {
	if (req.Method != http.MethodGet && req.Method != http.MethodHead) || httplib.IsGiteaFetchActionRequest(req) {
		return false
	}
	if accept := req.Header.Get("Accept"); accept != "" && accept != "*/*" && !httplib.ClientAcceptHTML(req) {
		return false
	}
	if dest := req.Header.Get("Sec-Fetch-Dest"); dest != "" && dest != "document" && dest != "iframe" {
		return false
	}
	if query := req.URL.Query(); query.Get("go-get") == "1" || query.Get("raw") == "1" {
		return false
	}
	for _, suffix := range []string{".rss", ".atom", ".git", ".patch", ".diff"} {
		if strings.HasSuffix(tail, suffix) {
			return false
		}
	}
	_, subpath, _ := strings.Cut(strings.TrimPrefix(tail, "/"), "/")
	unit, _, _ := strings.Cut(subpath, "/")
	switch unit {
	case "raw", "media", "archive", "render", "info", "git-upload-pack", "git-receive-pack", "activity_author_data", "packages", "attachments", "tree-view", "tree-list":
		return false
	case "releases":
		return !strings.HasPrefix(subpath, "releases/download/") && !strings.HasPrefix(subpath, "releases/attachments/")
	case "actions":
		return !strings.Contains(subpath, "/artifacts/") && !strings.HasSuffix(subpath, "/logs") && !strings.HasSuffix(subpath, "/badge.svg")
	case "issues", "pulls", "comments":
		return !strings.Contains(subpath, "/attachments")
	case "activity":
		return !strings.Contains(subpath, "/data/")
	}
	return true
}

func (route *enterpriseOrgRoute) repoSubpath() string {
	_, subpath, _ := strings.Cut(strings.TrimPrefix(route.tail, "/"), "/")
	return subpath
}

func redirectEnterprisePage(ctx *Context, target string) {
	if ctx.Link == target {
		return
	}
	if u := ctx.Req.URL; u.RawQuery != "" || u.ForceQuery {
		target += "?" + u.RawQuery
	}
	ctx.RespHeader().Set("Cache-Control", "private, no-store")
	ctx.Redirect(target, http.StatusFound)
}

// EnterprisePageRedirect runs after the original org, team, repo and unit permission checks.
func EnterprisePageRedirect(ctx *Context) {
	route := getEnterpriseRoute(ctx)
	if route == nil || ctx.ContextUser == nil || route.orgID != ctx.ContextUser.ID {
		return
	}
	owner := ctx.ContextUser
	if !isEnterprisePage(ctx.Req, route.tail) {
		return
	}
	base := owner.HomeLink()
	if route.management {
		base = owner.OrganisationLink()
	}
	redirectEnterprisePage(ctx, base+route.tail)
	if !ctx.Written() && (ctx.Org == nil || ctx.Org.Organization == nil) && (owner.Visibility.IsPrivate() || owner.Visibility.IsInternal()) {
		prepareOwnerEnterprise(ctx, owner)
	}
}

// prepareOwnerEnterprise checks access to the parent independently of access to
// the organization. Public organizations keep their ordinary web paths.
func prepareOwnerEnterprise(ctx *Context, owner *user_model.User) {
	if !ctx.IsSigned || !user_model.DoerCanViewPrivate(ctx.Doer) || !ctx.Doer.IsActive || ctx.Doer.ProhibitLogin || !owner.IsOrganization() {
		return
	}
	if ctx.Data["OwnerEnterprise"] != nil {
		return
	}
	var ent *enterprise_model.Enterprise
	if route := getEnterpriseRoute(ctx); route != nil && route.orgID == owner.ID {
		ent = route.enterprise
	} else {
		var err error
		ent, err = enterprise_model.GetByOrgID(ctx, owner.ID)
		if errors.Is(err, util.ErrNotExist) {
			return
		}
		if err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
	}
	if !user_model.DoerIsSiteAdminFullAccess(ctx.Doer) {
		role, err := enterprise_model.GetRole(ctx, ent.ID, ctx.Doer.ID)
		if err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
		if !enterprise_model.ValidRole(role) || !enterprise_model.AllowEnterpriseRequest(ctx, ent.ID, ctx.Doer.ID) {
			return
		}
	}
	ctx.Data["OwnerEnterprise"] = ent
}
