// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"net/http"

	enterprise_model "gitea.dev/models/enterprise"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/services/context"
	enterprise_service "gitea.dev/services/enterprise"
)

func readProfile(ctx *context.Context, ent *enterprise_model.Enterprise) {
	ent.Name = ctx.FormTrim("name")
	ent.Description = ctx.FormTrim("description")
	ent.Website = ctx.FormTrim("website")
	ent.ContactEmail = ctx.FormTrim("contact_email")
	ent.TimeZone = ctx.FormTrim("time_zone")
	ent.DefaultVisibility = ctx.FormTrim("default_visibility")
	ent.AvatarURL = ctx.FormTrim("avatar_url")
	ent.BrandColor = ctx.FormTrim("brand_color")
	ent.NotificationEmail = ctx.FormTrim("notification_email")
}

func Settings(ctx *context.Context) {
	preparePage(ctx, "settings", ctx.Tr("enterprise.nav.settings"))
	ctx.Data["Profile"] = currentEnterprise(ctx)
	ctx.HTML(http.StatusOK, "enterprise/settings")
}

func SettingsPost(ctx *context.Context) {
	ent := *currentEnterprise(ctx)
	readProfile(ctx, &ent)
	if err := enterprise_service.Update(ctx, ctx.Doer, &ent); err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.portal.updated"))
	ctx.JSONRedirect(ent.Link() + "/settings" + adminQuery(ctx))
}

func confirmEnterprise(ctx *context.Context, ent *enterprise_model.Enterprise) bool {
	if ctx.FormTrim("confirm_slug") != ent.Slug {
		ctx.JSONErrorWithField(ctx.Tr("enterprise.portal.confirm_slug", ent.Slug), "ConfirmSlug")
		return false
	}
	return true
}

func TransferOwnership(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	if !confirmEnterprise(ctx, ent) {
		return
	}
	newOwner, err := user_model.GetUserByName(ctx, ctx.FormTrim("new_owner"))
	if user_model.IsErrUserNotExist(err) {
		ctx.JSONErrorWithField(ctx.Tr("enterprise.portal.owner_missing"), "NewOwner")
		return
	}
	if err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	if err := enterprise_service.TransferOwnership(ctx, ctx.Doer, ent.ID, newOwner.ID); err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.portal.owner_updated", newOwner.Name))
	ctx.JSONRedirect(ent.Link() + adminQuery(ctx))
}

func SetSuspended(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	if !confirmEnterprise(ctx, ent) {
		return
	}
	action := ctx.FormTrim("action")
	if action != "suspend" && action != "resume" {
		ctx.HTTPError(http.StatusBadRequest)
		return
	}
	if err := enterprise_service.SetSuspended(ctx, ctx.Doer, ent.ID, action == "suspend"); err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.portal.updated"))
	ctx.JSONRedirect(ent.Link() + "/settings" + adminQuery(ctx))
}

func Dissolve(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	if !confirmEnterprise(ctx, ent) {
		return
	}
	if err := enterprise_service.Dissolve(ctx, ctx.Doer, ent.ID); err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.portal.dissolved", ent.Name))
	if fromAdmin(ctx) {
		ctx.JSONRedirect(setting.AppSubURL + "/-/AdminTools/enterprises")
		return
	}
	ctx.JSONRedirect(setting.AppSubURL + enterprise_model.WebPrefix())
}
