// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	"gitea.dev/services/context"
	enterprise_service "gitea.dev/services/enterprise"
)

func Enterprises(ctx *context.Context) {
	page := db.ListOptions{Page: ctx.FormInt("page"), PageSize: setting.UI.Admin.OrgPagingNum}
	page.SetDefaultValues()
	q := ctx.FormTrim("q")
	status := ctx.FormTrim("status")
	suspended := optional.None[bool]()
	switch status {
	case "active", "suspended":
		suspended = optional.Some(status == "suspended")
	default:
		status = ""
	}
	list, count, err := enterprise_model.ListAllWithStatus(ctx, q, suspended, page.Page, page.PageSize)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	cfg, err := enterprise_model.GetSiteConfig(ctx)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	policies, err := quota.ListPolicies(ctx, quota.Account{})
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	var plans []string
	for _, policy := range policies {
		if policy.Plan != "" {
			plans = append(plans, policy.Plan)
		}
	}
	slices.Sort(plans)
	plans = slices.Compact(plans)
	ctx.Data["QuotaPlans"] = plans
	ctx.Data["DefaultPlanMissing"] = cfg.DefaultTemplate != "" && !slices.Contains(plans, cfg.DefaultTemplate)
	ctx.Data["Title"] = ctx.Tr("enterprise.title")
	ctx.Data["PageIsAdminEnterprises"] = true
	ctx.Data["EnterpriseConfig"] = cfg
	ctx.Data["Enterprises"] = list
	ctx.Data["Total"] = count
	ctx.Data["Keyword"] = q
	ctx.Data["Status"] = status
	ctx.Data["ListPage"] = page.Page
	ctx.Data["Page"] = context.NewPagerBuilder(ctx).TotalCount(count).PerPageLimit(page.PageSize).CurPage(page.Page).Build()
	ctx.HTML(http.StatusOK, "admin/enterprises")
}

func EnterpriseSettings(ctx *context.Context) {
	limit, err := strconv.ParseInt(ctx.FormTrim("max_per_user"), 10, 64)
	if err != nil || limit < -1 {
		ctx.JSONErrorWithField(ctx.Tr("enterprise.admin.max_help"), "MaxPerUser")
		return
	}
	cfg := &enterprise_model.SiteConfig{
		AllowUserCreation: ctx.FormBool("allow_user_creation"),
		MaxPerUser:        limit,
		DefaultTemplate:   ctx.FormTrim("default_template"),
	}
	if err := enterprise_service.SetSiteConfig(ctx, ctx.Doer, cfg); err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.admin.saved"))
	target := setting.AppSubURL + "/-/AdminTools/enterprises"
	params := url.Values{}
	if q := ctx.FormTrim("q"); q != "" {
		params.Set("q", q)
	}
	if status := ctx.FormTrim("status"); status == "active" || status == "suspended" {
		params.Set("status", status)
	}
	if page := ctx.FormInt("page"); page > 1 {
		params.Set("page", strconv.Itoa(page))
	}
	if len(params) > 0 {
		target += "?" + params.Encode()
	}
	ctx.JSONRedirect(target)
}
