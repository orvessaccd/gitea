// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
)

type Audit struct {
	ID           int64              `xorm:"pk autoincr" json:"id"`
	EnterpriseID int64              `xorm:"INDEX(scope_time) NOT NULL" json:"enterprise_id"`
	ActorID      int64              `xorm:"INDEX NOT NULL" json:"actor_id"`
	Action       string             `xorm:"VARCHAR(120) NOT NULL" json:"action"`
	Detail       string             `xorm:"TEXT" json:"detail"`
	Result       string             `xorm:"VARCHAR(32) NOT NULL" json:"result"`
	CreatedUnix  timeutil.TimeStamp `xorm:"INDEX(scope_time) created" json:"created_unix"`
}

func (Audit) TableName() string { return "enterprise_audit" }

func init() {
	db.RegisterModel(new(Audit))
}

type AuditFilter struct {
	ActorID                 int64
	Action, Keyword, Result string
	From, Until             timeutil.TimeStamp
	Page, PageSize          int
	Before                  *Audit
}

// Log records a successful action. Pass a resource identifier, never secrets or request bodies.
func Log(ctx context.Context, enterpriseID, actorID int64, action, detail string) error {
	return LogResult(ctx, enterpriseID, actorID, action, detail, "success")
}

func LogResult(ctx context.Context, enterpriseID, actorID int64, action, detail, result string) error {
	if enterpriseID < 0 || action == "" || result == "" || len(action) > 120 || len(result) > 32 {
		return util.ErrInvalidArgument
	}
	return db.Insert(ctx, &Audit{
		EnterpriseID: enterpriseID,
		ActorID:      actorID,
		Action:       action,
		Detail:       detail,
		Result:       result,
	})
}

func ListAudit(ctx context.Context, enterpriseID int64, filter AuditFilter) ([]*Audit, int64, error) {
	return listAudit(ctx, &enterpriseID, filter)
}

// ListSiteAudit includes dissolved enterprises and configuration events. This
// query is reserved for the site administration routes.
func ListSiteAudit(ctx context.Context, filter AuditFilter) ([]*Audit, int64, error) {
	return listAudit(ctx, nil, filter)
}

func listAudit(ctx context.Context, enterpriseID *int64, filter AuditFilter) ([]*Audit, int64, error) {
	var rows []*Audit
	sess := db.GetEngine(ctx).Table(new(Audit))
	if enterpriseID != nil {
		sess.Where("enterprise_id = ?", *enterpriseID)
	}
	if filter.ActorID != 0 {
		sess.And("actor_id = ?", filter.ActorID)
	}
	if last := filter.Before; last != nil {
		sess.And("(created_unix < ? OR (created_unix = ? AND id < ?))", last.CreatedUnix, last.CreatedUnix, last.ID)
	}
	if filter.Action != "" {
		sess.And("action = ?", filter.Action)
	}
	if filter.Result != "" {
		sess.And("result = ?", filter.Result)
	}
	if keyword := strings.TrimSpace(filter.Keyword); keyword != "" {
		sess.And(db.BuildCaseInsensitiveLike("detail", keyword))
	}
	if filter.From > 0 {
		sess.And("created_unix >= ?", filter.From)
	}
	if filter.Until > 0 {
		sess.And("created_unix < ?", filter.Until)
	}
	if filter.PageSize > 0 {
		sess.Limit(filter.PageSize, max(filter.Page-1, 0)*filter.PageSize)
	}
	sess.Desc("created_unix", "id")
	if filter.Before != nil {
		err := sess.Find(&rows)
		return rows, 0, err
	}
	count, err := sess.FindAndCount(&rows)
	return rows, count, err
}
