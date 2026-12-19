// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"fmt"
	"net/http"
	"strconv"
	"time"

	enterprise_model "gitea.dev/models/enterprise"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/json"
	"gitea.dev/modules/log"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
)

type auditScope struct {
	enterpriseID *int64
	name         string
	zone         string
	link         string
}

func enterpriseAuditScope(ctx *context.Context) auditScope {
	ent := currentEnterprise(ctx)
	return auditScope{enterpriseID: &ent.ID, name: ent.Slug, zone: ent.TimeZone, link: ent.Link() + "/audit"}
}

func siteAuditScope(ctx *context.Context) (auditScope, error) {
	scope := auditScope{name: "enterprises", zone: "UTC", link: setting.AppSubURL + "/-/AdminTools/enterprises/audit"}
	if raw := ctx.FormTrim("enterprise_id"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id < 0 {
			return scope, util.ErrInvalidArgument
		}
		scope.enterpriseID = &id
		ctx.Data["EnterpriseFilter"] = raw
	}
	return scope, nil
}

func (s auditScope) list(ctx *context.Context, filter enterprise_model.AuditFilter) ([]*enterprise_model.Audit, int64, error) {
	if s.enterpriseID == nil {
		return enterprise_model.ListSiteAudit(ctx, filter)
	}
	return enterprise_model.ListAudit(ctx, *s.enterpriseID, filter)
}

func auditFilter(ctx *context.Context, zone string) (enterprise_model.AuditFilter, error) {
	filter := enterprise_model.AuditFilter{
		Action:  ctx.FormTrim("action"),
		Keyword: ctx.FormTrim("q"),
		Result:  ctx.FormTrim("result"),
	}
	actor := ctx.FormTrim("actor")
	if actor != "" {
		u, err := user_model.GetUserByName(ctx, actor)
		if user_model.IsErrUserNotExist(err) {
			filter.ActorID = -1
		} else if err != nil {
			return filter, err
		} else {
			filter.ActorID = u.ID
		}
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return filter, err
	}
	from, through := ctx.FormTrim("from"), ctx.FormTrim("through")
	ctx.Data["ActorFilter"] = actor
	ctx.Data["FromDate"] = from
	ctx.Data["ThroughDate"] = through
	if from != "" {
		day, err := time.ParseInLocation(time.DateOnly, from, loc)
		if err != nil {
			return filter, util.ErrInvalidArgument
		}
		filter.From = timeutil.TimeStamp(day.Unix())
	}
	if through != "" {
		day, err := time.ParseInLocation(time.DateOnly, through, loc)
		if err != nil {
			return filter, util.ErrInvalidArgument
		}
		filter.Until = timeutil.TimeStamp(day.AddDate(0, 0, 1).Unix())
		if filter.Until <= filter.From {
			ctx.Data["AuditRangeError"] = true
			return filter, util.ErrInvalidArgument
		}
	}
	return filter, nil
}

func Audit(ctx *context.Context) {
	preparePage(ctx, "audit", ctx.Tr("enterprise.nav.audit"))
	renderAudit(ctx, enterpriseAuditScope(ctx))
}

func SiteAudit(ctx *context.Context) {
	scope, err := siteAuditScope(ctx)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	ctx.Data["Title"] = ctx.Tr("enterprise.admin.audit")
	ctx.Data["PageIsAdminEnterprises"] = true
	renderAudit(ctx, scope)
}

func renderAudit(ctx *context.Context, scope auditScope) {
	filter, err := auditFilter(ctx, scope.zone)
	ctx.Data["AuditBase"] = scope.link
	ctx.Data["AuditZone"] = scope.zone
	if ctx.Data["AuditRangeError"] == true {
		ctx.Data["AuditFilter"] = filter
		ctx.HTML(http.StatusBadRequest, "enterprise/audit")
		return
	}
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	filter.Page = max(ctx.FormInt("page"), 1)
	filter.PageSize = setting.UI.Admin.NoticePagingNum
	rows, total, err := scope.list(ctx, filter)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		if row.ActorID > 0 {
			ids = append(ids, row.ActorID)
		}
	}
	actors, err := user_model.GetUsersMapByIDs(ctx, ids)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	ctx.Data["AuditActors"] = actors
	ctx.Data["AuditEvents"] = rows
	ctx.Data["AuditFilter"] = filter
	ctx.Data["Page"] = context.NewPagerBuilder(ctx).TotalCount(total).PerPageLimit(filter.PageSize).CurPage(filter.Page).Build()
	ctx.HTML(http.StatusOK, "enterprise/audit")
}

func ExportAudit(ctx *context.Context) {
	exportAudit(ctx, enterpriseAuditScope(ctx))
}

func ExportSiteAudit(ctx *context.Context) {
	scope, err := siteAuditScope(ctx)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	exportAudit(ctx, scope)
}

func exportAudit(ctx *context.Context, scope auditScope) {
	filter, err := auditFilter(ctx, scope.zone)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	filter.PageSize = 500
	rows, total, err := scope.list(ctx, filter)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	ctx.SetServeHeaders(context.ServeHeaderOptions{
		ContentType:        "application/x-ndjson; charset=utf-8",
		Filename:           fmt.Sprintf("%s-audit-%s.jsonl", scope.name, time.Now().UTC().Format("20060102-150405Z")),
		ContentDisposition: httplib.ContentDispositionAttachment,
	})
	ctx.SetTotalCountHeader(total)
	ctx.Resp.WriteHeader(http.StatusOK)
	for {
		for _, row := range rows {
			line, err := json.Marshal(row)
			if err != nil {
				log.Error("Encoding enterprise audit event: %v", err)
				return
			}
			if _, err := ctx.Resp.Write(append(line, '\n')); err != nil {
				log.Debug("Writing enterprise audit export: %v", err)
				return
			}
		}
		if len(rows) < filter.PageSize {
			return
		}
		filter.Before = rows[len(rows)-1]
		rows, _, err = scope.list(ctx, filter)
		if err != nil {
			log.Error("Continuing enterprise audit export: %v", err)
			return
		}
	}
}
