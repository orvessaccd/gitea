// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"errors"
	"net/http"

	enterprise_model "gitea.dev/models/enterprise"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
	enterprise_service "gitea.dev/services/enterprise"
)

func currentEnterprise(ctx *context.Context) *enterprise_model.Enterprise {
	return ctx.Data["Enterprise"].(*enterprise_model.Enterprise)
}

func fromAdmin(ctx *context.Context) bool {
	return user_model.DoerIsSiteAdminFullAccess(ctx.Doer) && ctx.FormString("from") == "admin"
}

func adminQuery(ctx *context.Context) string {
	if fromAdmin(ctx) {
		return "?from=admin"
	}
	return ""
}

func preparePage(ctx *context.Context, section string, title any) {
	ctx.Data["Title"] = title
	ctx.Data["PageIsEnterprise"] = true
	ctx.Data["EnterpriseSection"] = section
}

// Load resolves the enterprise once, before any resource ID in its control panel.
func Load(ctx *context.Context) {
	ent, err := enterprise_model.GetBySlug(ctx, ctx.PathParam("enterprise"))
	if errors.Is(err, util.ErrNotExist) {
		ctx.NotFound()
		return
	}
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	role, err := enterprise_model.GetRole(ctx, ent.ID, ctx.Doer.ID)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	admin := user_model.DoerIsSiteAdminFullAccess(ctx.Doer)
	if !admin {
		if !enterprise_model.ValidRole(role) {
			ctx.NotFound()
			return
		}
		if !enterprise_model.AllowEnterpriseRequest(ctx, ent.ID, ctx.Doer.ID) {
			ctx.NotFound()
			return
		}
	}
	choices, err := enterprise_model.ListForUser(ctx, ctx.Doer.ID)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	ctx.Data["Enterprise"] = ent
	ctx.Data["FromEnterpriseAdmin"] = fromAdmin(ctx)
	ctx.Data["EnterpriseChoices"] = choices
	ctx.Data["EnterpriseRole"] = role
	manager := admin || enterprise_model.CanManage(role)
	ctx.Data["CanManageEnterprise"] = manager
	ctx.Data["CanSecureEnterprise"] = admin || enterprise_model.CanSecure(role)
	ctx.Data["OwnsEnterprise"] = admin || role == enterprise_model.RoleOwner
	if !setting.Actions.Enabled && manager {
		visible, err := enterprise_service.HasActionCleanup(ctx, ctx.Doer, ent.ID)
		if err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
		ctx.Data["HasEnterpriseActionCleanup"] = visible
	}
	ctx.Data["PageIsEnterprise"] = true
}

func deny(ctx *context.Context, id int64, reason string) {
	if err := enterprise_model.LogResult(ctx, id, ctx.Doer.ID, "enterprise.access", reason, "denied"); err != nil {
		log.Error("Unable to record enterprise access denial: %v", err)
	}
	ctx.NotFound()
}

func RequireManager(ctx *context.Context) {
	if ctx.Data["CanManageEnterprise"] != true {
		deny(ctx, currentEnterprise(ctx).ID, "manager")
	}
}

func RequireOwner(ctx *context.Context) {
	if ctx.Data["OwnsEnterprise"] != true {
		deny(ctx, currentEnterprise(ctx).ID, "owner")
	}
}

func RequireSecurity(ctx *context.Context) {
	if ctx.Data["CanSecureEnterprise"] != true {
		deny(ctx, currentEnterprise(ctx).ID, "security")
	}
}

func RequireActive(ctx *context.Context) {
	if currentEnterprise(ctx).Suspended {
		ctx.HTTPError(http.StatusForbidden, ctx.Locale.TrString("enterprise.suspended_notice"))
	}
}
