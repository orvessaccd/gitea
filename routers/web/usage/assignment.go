// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"

	"xorm.io/builder"
)

type assignmentRule struct {
	Resource, Value, Item, Override string
	RetentionDays                   int64
}

func assignmentValue(ctx *context.Context, p *quota.Policy) string {
	value := ruleValue(ctx, p)
	switch p.Mode {
	case "hard", "soft", "notify":
		value += " · " + ctx.Locale.TrString("usage.mode."+p.Mode)
	}
	return value
}

// assignmentPreview serves the same account selection and permission boundary
// as the assignment form. Only fetch the chosen plan and the account's overrides.
func assignmentPreview(ctx *context.Context, s scope) error {
	if !s.Site() || s.Global() || s.Account != s.Policy {
		return util.ErrNotExist
	}
	plan := strings.ToLower(ctx.FormTrim("assignment_preview"))
	if plan == "" || utf8.RuneCountInString(plan) > 64 {
		return util.ErrInvalidArgument
	}
	var policies []*quota.Policy
	err := db.GetEngine(ctx).Where(builder.Or(
		builder.Eq{"owner_id": 0, "enterprise_id": 0, "plan_name": plan},
		builder.Eq{"owner_id": s.Account.OwnerID, "enterprise_id": s.Account.EnterpriseID, "plan_name": ""},
	)).Cols("owner_id", "enterprise_id", "resource", "mode", "cap_value", "limit_exact", "item_limit", "retention_days").Find(&policies)
	if err != nil {
		return err
	}
	selected := make(map[string]*quota.Policy)
	overrides := make(map[string]*quota.Policy)
	for _, p := range policies {
		if p.OwnerID == 0 && p.EnterpriseID == 0 {
			selected[p.Resource] = p
		} else {
			overrides[p.Resource] = p
		}
	}
	if len(selected) == 0 {
		return util.ErrNotExist
	}
	rows := make([]assignmentRule, 0, len(selected))
	for _, resource := range quota.Resources {
		p := selected[resource]
		if p == nil {
			continue
		}
		row := assignmentRule{
			Resource: resource, Value: assignmentValue(ctx, p),
			Item: itemLabel(ctx, resource, p.ItemLimit), RetentionDays: p.RetentionDays,
		}
		if override := overrides[resource]; override != nil {
			row.Override = assignmentValue(ctx, override)
		}
		rows = append(rows, row)
	}
	ctx.Resp.Header().Set("Cache-Control", "no-store")
	ctx.Data["AssignmentPreview"] = rows
	ctx.HTML(http.StatusOK, "usage/assignment")
	return nil
}
