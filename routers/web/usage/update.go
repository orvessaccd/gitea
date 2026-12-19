// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	stdctx "context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
	quota_service "gitea.dev/services/quota"
)

func (s scope) Target() string {
	return fmt.Sprintf("%s/%d/%d", s.Area, s.Policy.OwnerID, s.Policy.EnterpriseID)
}

func update(ctx *context.Context, area string) {
	s, err := resolveScope(ctx, area)
	if err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	if ctx.Req.PostFormValue("target") != s.Target() {
		ctx.JSONErrorAuto(util.ErrNotExist)
		return
	}
	if ctx.FormString("tab") == "runtime" {
		runtimePost(ctx, s)
		return
	}
	op, reason := ctx.FormTrim("operation"), ctx.FormTrim("reason")
	if op != "ack" && reason == "" {
		ctx.JSONErrorWithField(ctx.Tr("usage.reason_required"), "reason")
		return
	}
	resource := ctx.FormString("resource", quota.CNYMicros)
	// A missing selector on an old form must not change a monetary limit.
	if ctx.Req.PostFormValue("resource") == "" && (op == "policy" || op == "request" || op == "adjust" || op == "add_usage") {
		ctx.JSONErrorAuto(util.ErrInvalidArgument)
		return
	}
	if !slices.Contains(quota.Resources, resource) {
		ctx.JSONErrorAuto(util.ErrInvalidArgument)
		return
	}
	if err = apply(ctx, s, op, resource, reason); err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	switch op {
	case "policy":
		key := util.Iif(ctx.FormTrim("mode") == "inherit", "usage.policy.cleared", "usage.policy.saved")
		ctx.Flash.Success(ctx.Tr(key, ctx.Locale.TrString("usage.resource."+resource)))
	case "assign":
		ctx.Flash.Success(ctx.Tr("usage.policy.plan_saved"))
	default:
		ctx.Flash.Success(ctx.Tr("usage.saved"))
	}
	q := targetValues(s)
	if tab := ctx.FormString("tab"); slices.Contains(s.tabs(), tab) {
		q.Set("tab", tab)
		if tab == "operations" {
			month := ctx.FormTrim("month")
			if _, err := time.Parse(monthFormat, month); err == nil {
				q.Set("month", month)
			}
		}
		if status := ctx.FormString("status"); (tab == "requests" || tab == "adjustments") && slices.Contains(s.grantStatuses(), status) {
			q.Set("status", status)
		}
		if page := ctx.FormInt("page"); page > 1 {
			q.Set("page", strconv.Itoa(page))
		}
		if ctx.FormString("page_size") != "" {
			q.Set("page_size", strconv.Itoa(pageLimit(ctx)))
		}
		if orgPage := ctx.FormInt("org_page"); tab == "policies" && s.Area == enterpriseQuotas && orgPage > 1 {
			q.Set("org_page", strconv.Itoa(orgPage))
		}
	}
	q.Set("resource", resource)
	if s.Global() && op == "policy" {
		plan := strings.ToLower(ctx.FormTrim("plan"))
		if plan != "" {
			q.Set("plan", plan)
		}
		for key, values := range policyOrigin(ctx) {
			q.Set(key, values[0])
		}
	}
	if op == "policy" || op == "assign" {
		for _, key := range []string{"q", "category"} {
			if value := ctx.FormTrim(key); value != "" {
				q.Set(key, value)
			}
		}
	}
	ctx.JSONRedirect(ctx.Link + "?" + q.Encode())
}

func apply(ctx *context.Context, s scope, op, resource, reason string) error {
	switch op {
	case "policy":
		if !s.CanEditPolicy() {
			return util.ErrPermissionDenied
		}
		return setPolicy(ctx, s, resource, reason)
	case "assign":
		if !s.Site() || s.Global() {
			return util.ErrPermissionDenied
		}
		if ctx.FormBool("restore_defaults") || ctx.FormTrim("plan") == "" {
			return quota.AssignPlan(ctx, ctx.Doer.ID, s.Account, "", 0, reason)
		}
		expires, err := expiry(ctx.FormTrim("expires"))
		if err != nil {
			return err
		}
		return quota.AssignPlan(ctx, ctx.Doer.ID, s.Account, ctx.FormTrim("plan"), expires, reason)
	case "request", "adjust":
		return applyAdjustment(ctx, s, resource, reason, op == "adjust")
	case "review":
		decision := ctx.FormString("decision")
		if s.Area != enterpriseQuotas && !(s.Site() && decision == "revoked") {
			return util.ErrPermissionDenied
		}
		g, err := quota.GetGrant(ctx, ctx.FormInt64("id"))
		if err != nil {
			return err
		}
		a := quota.Account{EnterpriseID: g.EnterpriseID, OwnerID: g.OwnerID}
		if !s.canReview(a) && !(decision == "revoked" && s.canRevoke(a)) {
			return util.ErrNotExist
		}
		return quota.ReviewGrant(ctx, ctx.Doer.ID, a, g.ID, decision, reason)
	case "ack":
		a, err := quota.GetAlert(ctx, ctx.FormInt64("id"))
		if err != nil {
			return err
		}
		account := quota.Account{EnterpriseID: a.EnterpriseID, OwnerID: a.OwnerID}
		if !s.Global() && account != s.Policy {
			return util.ErrNotExist
		}
		return quota.AcknowledgeAlert(ctx, account, a.ID, ctx.Doer.ID)
	}
	if !s.Site() {
		return util.ErrPermissionDenied
	}
	if s.Global() {
		switch op {
		case "rate":
			return setRate(ctx, reason)
		case "delete_rate":
			return quota.DeleteRunnerRate(ctx, ctx.Doer.ID, ctx.FormInt64("id"), reason)
		default:
			return util.ErrInvalidArgument
		}
	}
	switch op {
	case "recalculate":
		return quota_service.AdminRecalculate(ctx, ctx.Doer, s.Account, ctx.FormTrim("month"), reason)
	case "add_usage":
		at, err := time.Parse("2006-01-02T15:04", ctx.FormTrim("at"))
		if err != nil {
			return util.ErrInvalidArgument
		}
		amount, raw, err := readAmount(ctx, "amount", resource)
		if err != nil {
			return err
		}
		consumerID, err := optionalID(ctx, "consumer_id")
		if err != nil {
			return err
		}
		return quota_service.AdminAddUsageExact(ctx, ctx.Doer, s.Account, ctx.FormTrim("key"), resource, amount, raw, at, reason, consumerID)
	case "reverse":
		return quota_service.AdminReverseUsage(ctx, ctx.Doer, s.Account, ctx.FormInt64("event"), reason)
	case "inventory":
		if s.Account.OwnerID <= 0 {
			return util.ErrInvalidArgument
		}
		return db.WithTx(ctx, func(tx stdctx.Context) error {
			if err := quota.ReconcileOwner(tx, s.Account.OwnerID); err != nil {
				return err
			}
			return quota.RecordPolicyChange(tx, quota.PolicyChange{OwnerID: s.Account.OwnerID, ActorID: ctx.Doer.ID, Action: "inventory.reconcile", Reason: reason})
		})
	}
	return util.ErrInvalidArgument
}

func readAmount(ctx *context.Context, field, resource string) (int64, string, error) {
	v, raw, err := parseQuantity(resource, ctx.FormTrim(field))
	if err != nil {
		return 0, "", invalidAmount(ctx, resource)
	}
	return v, raw, nil
}

func invalidAmount(ctx *context.Context, resource string) error {
	if resource == quota.CNYMicros {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "usage.cny.invalid")
	}
	return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "usage.invalid_amount", unitTitle(ctx, resource))
}

func optionalID(ctx *context.Context, field string) (int64, error) {
	v := ctx.FormTrim(field)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, util.ErrInvalidArgument
	}
	return n, nil
}

func setPolicy(ctx *context.Context, s scope, resource, reason string) error {
	thresholds := strings.Split(strings.ReplaceAll(ctx.FormTrim("thresholds"), "，", ","), ",")
	for i, value := range thresholds {
		thresholds[i] = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(value), "%"), "％")
	}
	p := quota.Policy{
		OwnerID: s.Policy.OwnerID, EnterpriseID: s.Policy.EnterpriseID, Mode: ctx.FormTrim("mode"),
		Resource: resource, Thresholds: strings.Join(thresholds, ","),
	}
	var err error
	if s.Global() {
		p.Plan = ctx.FormTrim("plan")
	}
	if s.Site() {
		p.WebhookID, err = optionalID(ctx, "webhook_id")
		if err != nil {
			return err
		}
	}
	if p.Mode == "hard" || p.Mode == "soft" || p.Mode == "notify" {
		p.Limit, p.LimitExact, err = readAmount(ctx, "limit", resource)
		if err != nil {
			return err
		}
	}
	if p.Mode != "inherit" {
		if ctx.FormTrim("item_limit") != "" {
			p.ItemLimit, _, err = readAmount(ctx, "item_limit", resource)
			if err != nil {
				return err
			}
		}
		p.RetentionDays, err = optionalID(ctx, "retention_days")
		if err != nil {
			return err
		}
	}
	if s.Child > 0 && ctx.FormTrim("share") != "" {
		p.Share, p.ShareExact, err = readAmount(ctx, "share", resource)
		if err != nil {
			return err
		}
	}
	return quota.SetPolicy(ctx, ctx.Doer.ID, p, reason)
}

func setRate(ctx *context.Context, reason string) error {
	group, err := optionalID(ctx, "group_id")
	if err != nil {
		return err
	}
	rate, err := parseScaled(ctx.FormTrim("multiplier"), 1000)
	if err != nil || !rate.IsInt64() {
		return util.ErrInvalidArgument
	}
	if ctx.FormString("host") != "site" && ctx.FormString("host") != "self" {
		return util.ErrInvalidArgument
	}
	return quota.SetRunnerRate(ctx, ctx.Doer.ID, quota.RunnerRate{
		SelfHosted: ctx.FormString("host") == "self", GroupID: group, Label: ctx.FormTrim("label"), MultiplierMilli: rate.Int64(),
	}, reason)
}

// Expiry dates include the selected day, in UTC.
func expiry(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	day, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return 0, util.ErrInvalidArgument
	}
	return day.AddDate(0, 0, 1).Unix(), nil
}
