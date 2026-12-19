// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"net/http"

	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	"gitea.dev/services/cloudrunner"
	"gitea.dev/services/context"
)

func cloudAdmin(ctx *context.Context) bool {
	return ctx.IsSigned && user_model.DoerIsSiteAdminFullAccess(ctx.Doer) && ctx.Doer.IsActive && !ctx.Doer.ProhibitLogin
}

func CloudRunners(ctx *context.Context) {
	if !cloudAdmin(ctx) {
		ctx.NotFound()
		return
	}
	tab := ctx.FormString("tab", "instances")
	ctx.Resp.Header().Set("Cache-Control", "no-store")
	ctx.Data["PageIsAdminCloudRunners"] = true
	ctx.Data["CloudTab"] = tab
	ctx.Data["CloudActionsDisabled"] = !setting.Actions.Enabled
	ctx.Data["CloudURLInvalid"] = cloudrunner.CheckEndpoint() != nil
	ctx.Data["CloudTabs"] = []string{"instances", "accounts", "pools", "pricing"}
	ctx.Data["Title"] = ctx.Tr("cloud_runner.title")
	var err error
	switch tab {
	case "instances":
		err = cloudInstancesPage(ctx)
	case "accounts", "pools":
		err = cloudConfigPage(ctx, tab)
	case "pricing":
		err = cloudPricingPage(ctx)
	default:
		ctx.NotFound()
		return
	}
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if !ctx.Written() {
		ctx.HTML(http.StatusOK, "admin/cloud/index")
	}
}

func CloudRunnersPost(ctx *context.Context) {
	ctx.Resp.Header().Set("Cache-Control", "no-store")
	if !cloudAdmin(ctx) {
		ctx.JSONErrorAuto(util.ErrPermissionDenied)
		return
	}
	switch tab := ctx.FormString("tab"); tab {
	case "accounts", "pools":
		cloudConfigPost(ctx, tab)
	case "pricing":
		cloudPricingPost(ctx)
	default:
		ctx.JSONErrorAuto(util.ErrInvalidArgument)
	}
}
