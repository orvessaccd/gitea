// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"gitea.dev/models/db"
	quota_model "gitea.dev/models/quota"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"
	"gitea.dev/routers/api/v1/utils"
	"gitea.dev/services/audit"
	gitea_context "gitea.dev/services/context"
	quota_service "gitea.dev/services/quota"
)

// Attribute sudo operations to the original administrator.
func quotaActor(ctx *gitea_context.APIContext) *user_model.User {
	if ctx.Doer == nil || !ctx.IsUserSiteAdmin() {
		return nil
	}
	if original := audit.ImpersonatorFromContext(ctx); original != nil {
		return original
	}
	return ctx.Doer
}

func quotaID(s string) int64 {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id < 1 {
		return 0
	}
	return id
}

func quotaIDs(query url.Values, ids map[string]*int64) error {
	for key, target := range ids {
		values, present := query[key]
		if !present {
			continue
		}
		value := quotaID(query.Get(key))
		if len(values) != 1 || value == 0 {
			return util.NewInvalidArgumentErrorf("%s must be a single positive ID", key)
		}
		*target = value
	}
	return nil
}

func quotaAdmin(ctx *gitea_context.APIContext, siteOnly bool) *quota_service.Admin {
	query, err := url.ParseQuery(ctx.Req.URL.RawQuery)
	if err != nil {
		ctx.APIError(http.StatusBadRequest, "invalid query parameters")
		return nil
	}
	var account quota_model.Account
	if err := quotaIDs(query, map[string]*int64{"owner_id": &account.OwnerID, "enterprise_id": &account.EnterpriseID}); err != nil {
		ctx.APIErrorAuto(err)
		return nil
	}
	site := siteOnly
	if query.Has("site") {
		if len(query["site"]) != 1 || query.Get("site") != "true" {
			ctx.APIError(http.StatusBadRequest, "use site=true for site scope or omit the parameter")
			return nil
		}
		site = true
	}
	admin, err := quota_service.NewAdmin(ctx, quotaActor(ctx), account, site)
	if err != nil {
		ctx.APIErrorAuto(err)
		return nil
	}
	return admin
}

func quotaList[T any](ctx *gitea_context.APIContext, list func(context.Context, db.ListOptions) ([]T, int64, error)) {
	opts := utils.GetListOptions(ctx)
	opts.SetDefaultValues()
	opts.PageSize = min(opts.PageSize, 1000)
	items, total, err := list(ctx, opts)
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	ctx.SetLinkHeader(total, opts.PageSize)
	ctx.SetTotalCountHeader(total)
	ctx.JSON(http.StatusOK, items)
}

func quotaUpdated(ctx *gitea_context.APIContext, err error) {
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	ctx.Status(http.StatusNoContent)
}
