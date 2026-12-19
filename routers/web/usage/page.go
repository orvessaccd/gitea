// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"errors"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	enterprise_model "gitea.dev/models/enterprise"
	org_model "gitea.dev/models/organization"
	"gitea.dev/models/quota"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
)

const (
	personal         = "personal"
	organization     = "organization"
	enterprise       = "enterprise"
	enterpriseQuotas = "quotas"
	site             = "admin"
	monthFormat      = "2006-01"
)

type scope struct {
	Area                     string
	Account                  quota.Account
	Policy                   quota.Account
	Name                     string
	Child                    int64
	ChildName                string
	Kind                     string
	Back, BackURL, BackLabel string
	Linked, Direct           bool
	Link                     string
	URL                      string
}

func (s scope) Global() bool         { return s.Area == site && s.Account == (quota.Account{}) }
func (s scope) Site() bool           { return s.Area == site }
func (s scope) EnterprisePage() bool { return s.Area == enterprise || s.Area == enterpriseQuotas }

func (s scope) CanEditPolicy() bool {
	return s.Site() || (s.Area == enterpriseQuotas && s.Child > 0)
}

func (s scope) CanRequest() bool {
	return s.Area == organization && s.Linked && !s.Direct && s.Policy.OwnerID > 0 && s.Policy.EnterpriseID > 0
}

func (s scope) CanAdjust() bool {
	return s.CanEditPolicy() && !s.Global()
}

func (s scope) tabs() []string {
	switch {
	case s.Global():
		return []string{"accounts", "balances", "adjustments", "policies", "alerts", "rates", "runtime", "history", "health"}
	case s.Site():
		return []string{"summary", "policies", "adjustments", "events", "alerts", "history", "operations"}
	case s.Area == enterprise:
		return []string{"summary", "events", "runtime"}
	case s.Area == enterpriseQuotas:
		return []string{"policies", "requests", "alerts", "history"}
	case s.Linked:
		return []string{"summary", "events", "requests", "runtime", "alerts"}
	default:
		return []string{"summary", "events", "runtime", "alerts"}
	}
}

// Resolve IDs from the authenticated context. Only the site console can select an arbitrary account.
func resolveScope(ctx *context.Context, area string) (scope, error) {
	s := scope{Area: area, Link: ctx.Link, URL: ctx.Link}
	if !ctx.IsSigned || ctx.Doer == nil {
		return s, util.ErrNotExist
	}
	switch area {
	case personal:
		s.Account.OwnerID = ctx.Doer.ID
		s.Name = ctx.Doer.Name
	case organization:
		if ctx.Org == nil || ctx.Org.Organization == nil || !ctx.Org.IsOwner {
			return s, util.ErrNotExist
		}
		org := ctx.Org.Organization
		s.Account.OwnerID = org.ID
		s.Name = org.Name
		ent, err := enterprise_model.GetByOrgID(ctx, org.ID)
		if err != nil && !errors.Is(err, util.ErrNotExist) {
			return s, err
		}
		if ent != nil && err == nil {
			s.Linked = true
			s.Direct = ctx.FormString("audience") == "site"
			if s.Direct {
				s.URL = ctx.Link + "?audience=site"
			} else {
				s.Policy = quota.Account{OwnerID: org.ID, EnterpriseID: ent.ID}
			}
		}
	case enterprise, enterpriseQuotas:
		ent, ok := ctx.Data["Enterprise"].(*enterprise_model.Enterprise)
		if !ok || ent == nil || ctx.Data["CanManageEnterprise"] != true {
			return s, util.ErrNotExist
		}
		s.Account.EnterpriseID = ent.ID
		s.Name = ent.Name
		if area == enterpriseQuotas && ctx.FormString("org") != "" {
			s.Child = ctx.FormInt64("org")
			if s.Child <= 0 {
				return s, util.ErrNotExist
			}
			parent, err := enterprise_model.GetByOrgID(ctx, s.Child)
			if err != nil {
				return s, err
			}
			if parent == nil || parent.ID != ent.ID {
				return s, util.ErrNotExist
			}
			s.Policy = quota.Account{OwnerID: s.Child, EnterpriseID: ent.ID}
			s.URL = withParam(ctx.Link, "org", s.Child)
			if ref := ctx.FormString("back"); ref != "" {
				if v, _ := url.ParseQuery(ref); v.Get("tab") == "requests" {
					s.listReturn(ref)
				}
			}
			org, err := user_model.GetUserByID(ctx, s.Child)
			if err != nil {
				return s, err
			}
			if org.IsOrganization() && org_model.HasOrgOrUserVisible(ctx, org, ctx.Doer) {
				s.ChildName = org.DisplayNameWithFullName()
			}
		}
	case site:
		if !ctx.Doer.IsAdmin || !ctx.Doer.IsActive || ctx.Doer.ProhibitLogin {
			return s, util.ErrNotExist
		}
		if ctx.FormString("owner") != "" {
			id := ctx.FormInt64("owner")
			if id <= 0 || ctx.FormString("enterprise") != "" {
				return s, util.ErrNotExist
			}
			u, err := user_model.GetUserByID(ctx, id)
			if user_model.IsErrUserNotExist(err) {
				return s, util.ErrNotExist
			}
			if err != nil {
				return s, err
			}
			if !u.IsIndividual() && !u.IsOrganization() && !u.IsTypeBot() {
				return s, util.ErrNotExist
			}
			s.Account.OwnerID = id
			s.Kind = util.Iif(u.IsOrganization(), "organization", "user")
			s.Name = u.DisplayNameWithFullName()
			s.URL = withParam(ctx.Link, "owner", id)
		} else if ctx.FormString("enterprise") != "" {
			id := ctx.FormInt64("enterprise")
			if id <= 0 {
				return s, util.ErrNotExist
			}
			ent, err := enterprise_model.GetByID(ctx, id)
			if err != nil {
				return s, err
			}
			s.Account.EnterpriseID = ent.ID
			s.Kind = "enterprise"
			s.Name = ent.Name
			s.URL = withParam(ctx.Link, "enterprise", id)
		}
		if !s.Global() {
			s.listReturn(ctx.FormString("back"))
		}
	default:
		return s, util.ErrNotExist
	}
	if s.Policy == (quota.Account{}) {
		s.Policy = s.Account
	}
	return s, nil
}

// Keep the original search across account tabs. Only list parameters can be restored.
func (s *scope) listReturn(back string) {
	values, _ := url.ParseQuery(back)
	tab := values.Get("tab")
	var keys []string
	switch tab {
	case "balances":
		s.BackLabel = "usage.back_balances"
		keys = []string{"month", "resource", "page"}
	case "requests", "adjustments":
		s.BackLabel = util.Iif(s.Site(), "usage.back_adjustments", "usage.back_requests")
		tab = util.Iif(s.Site(), "adjustments", "requests")
		keys = []string{"status", "page"}
	default:
		tab = "accounts"
		s.BackLabel = "usage.back_accounts"
		keys = []string{"kind", "status", "q", "page"}
		if values.Get("kind") == "" {
			values.Set("kind", s.Kind)
		}
	}
	q := url.Values{"tab": {tab}}
	for _, key := range append(keys, "page_size") {
		if value := values.Get(key); value != "" {
			q.Set(key, value)
		}
	}
	s.BackURL = s.Link + "?" + q.Encode()
	if back != "" {
		s.Back = q.Encode()
		s.URL += "&back=" + url.QueryEscape(s.Back)
	}
}

func withParam(link, key string, id int64) string {
	return link + "?" + key + "=" + strconv.FormatInt(id, 10)
}

func Personal(ctx *context.Context)             { show(ctx, personal) }
func Organization(ctx *context.Context)         { show(ctx, organization) }
func Enterprise(ctx *context.Context)           { show(ctx, enterprise) }
func EnterpriseQuotas(ctx *context.Context)     { show(ctx, enterpriseQuotas) }
func Admin(ctx *context.Context)                { show(ctx, site) }
func PersonalPost(ctx *context.Context)         { update(ctx, personal) }
func OrganizationPost(ctx *context.Context)     { update(ctx, organization) }
func EnterpriseQuotasPost(ctx *context.Context) { update(ctx, enterpriseQuotas) }
func AdminPost(ctx *context.Context)            { update(ctx, site) }

func show(ctx *context.Context, area string) {
	s, err := resolveScope(ctx, area)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	tabs := s.tabs()
	tab := ctx.FormString("tab", tabs[0])
	resource := ctx.FormString("resource", quota.CNYMicros)
	month := ctx.FormTrim("month")
	if !slices.Contains(tabs, tab) || !slices.Contains(quota.Resources, resource) || (area == organization && tab == "requests" && !s.CanRequest()) {
		ctx.NotFound()
		return
	}
	if month != "" {
		if _, err := time.Parse(monthFormat, month); err != nil {
			ctx.HTTPError(http.StatusBadRequest)
			return
		}
	}
	ctx.Data["Title"] = ctx.Tr("usage.title")
	switch area {
	case site:
		ctx.Data["Title"] = ctx.Tr("usage.admin")
		ctx.Data["PageIsAdminQuotas"] = true
	case enterprise, enterpriseQuotas:
		ctx.Data["PageIsEnterprise"] = true
		ctx.Data["EnterpriseSection"] = "usage"
		if area == enterpriseQuotas {
			ctx.Data["EnterpriseSection"] = "quotas"
			ctx.Data["Title"] = ctx.Tr("usage.admin")
		}
	default:
		ctx.Data["PageIsSettingsUsage"] = true
		if area == organization {
			ctx.Data["PageIsOrgSettings"] = true
		}
	}
	ctx.Data["Scope"] = s
	ctx.Data["Tabs"] = tabs
	ctx.Data["Tab"] = tab
	ctx.Data["Resources"] = quota.Resources
	ctx.Data["Resource"] = resource
	ctx.Data["Unit"] = unitTitle(ctx, resource)
	ctx.Data["Month"] = month
	ctx.Data["Compose"] = ctx.FormBool("compose")
	ctx.Data["FromAllocation"] = area == enterprise && tab == "events" && ctx.FormString("from") == "allocation" && ctx.FormInt64("origin") > 0
	page := max(1, ctx.FormInt("page"))
	if page > math.MaxInt/pageLimit(ctx) {
		ctx.HTTPError(http.StatusBadRequest)
		return
	}
	switch tab {
	case "summary":
		if ctx.FormBool("breakdown") {
			err = breakdown(ctx, s, month, resource)
			if err == nil {
				ctx.HTML(http.StatusOK, "usage/trend")
				return
			}
		} else {
			err = summary(ctx, s, month, resource)
		}
	case "events":
		if _, err = selectGroup(ctx, s); err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
		err = events(ctx, s, month, resource, page)
	case "accounts":
		err = accounts(ctx, s, page)
	case "balances":
		err = balances(ctx, s, month, resource, page)
	case "policies":
		if ctx.FormString("assignment_preview") != "" {
			err = assignmentPreview(ctx, s)
			break
		}
		err = policies(ctx, s, page)
	case "requests", "adjustments":
		err = requests(ctx, s, page)
	case "runtime":
		err = runtimePage(ctx, s, page)
	case "alerts":
		err = alerts(ctx, s, page)
	case "history":
		err = history(ctx, s, page)
	case "rates", "operations", "health":
		err = operations(ctx, s, tab, page)
	}
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if !ctx.Written() {
		ctx.HTML(http.StatusOK, "usage/index")
	}
}

func targetValues(s scope) url.Values {
	v := url.Values{}
	if s.Site() {
		if s.Account.OwnerID > 0 {
			v.Set("owner", strconv.FormatInt(s.Account.OwnerID, 10))
		}
		if s.Account.EnterpriseID > 0 {
			v.Set("enterprise", strconv.FormatInt(s.Account.EnterpriseID, 10))
		}
	}
	if s.Child > 0 {
		v.Set("org", strconv.FormatInt(s.Child, 10))
	}
	if s.Direct {
		v.Set("audience", "site")
	}
	if s.Back != "" {
		v.Set("back", s.Back)
	}
	return v
}
