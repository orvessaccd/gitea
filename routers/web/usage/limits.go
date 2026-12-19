// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitea.dev/models/quota"
	webhook_model "gitea.dev/models/webhook"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/util"
	"gitea.dev/modules/webhook"
	"gitea.dev/services/context"
)

// Keep quantities as strings so editing a large storage-time limit never rounds it.
type ruleEditor struct {
	Resource, Mode, Limit, ItemLimit, Share, Thresholds        string
	Unit, ItemLabel, Hook, Retention, Current, Inherited, Pool string
	UnitHelp                                                   string
	Custom, Monthly, SupportsRetention, Adjusted               bool
}

type limitRow struct {
	Resource, Label, Group, Value, Source, Mode, Item, Share, Pool string
	RetentionDays                                                  int64
	Adjusted, Monthly, Custom                                      bool
	Editor                                                         ruleEditor
}

type policyHook struct {
	ID, Label string
}

func ruleValue(ctx *context.Context, p *quota.Policy) string {
	if p.Mode == "disabled" || p.Limit < 0 {
		return ctx.Locale.TrString("usage.mode." + p.Mode)
	}
	return format(ctx, p.Resource, exact(p.LimitExact, p.Limit))
}

func ruleOrigin(ctx *context.Context, p quota.ResolvedPolicy) string {
	if p.Source == "plan" {
		return ctx.Locale.TrString("usage.policy.from_plan", p.Plan)
	}
	return ctx.Locale.TrString("usage.policy.source." + p.Source)
}

func ruleDescription(ctx *context.Context, p quota.ResolvedPolicy) string {
	parts := []string{ruleValue(ctx, &p.Policy)}
	if p.Limit >= 0 && p.Mode != "disabled" {
		parts = append(parts, ctx.Locale.TrString("usage.mode."+p.Mode))
	}
	parts = append(parts, ruleOrigin(ctx, p))
	if p.Adjusted {
		parts = append(parts, ctx.Locale.TrString("usage.policy.adjusted"))
	}
	if p.ItemLimit > 0 {
		parts = append(parts, ctx.Locale.TrString("usage.item."+p.Resource)+" "+itemLabel(ctx, p.Resource, p.ItemLimit))
	}
	if p.RetentionDays > 0 {
		parts = append(parts, ctx.Locale.TrString("usage.retained", p.RetentionDays))
	}
	return strings.Join(parts, " · ")
}

func policyGroup(resource string) string {
	switch {
	case quota.IsMonthly(resource):
		return "monthly"
	case strings.HasSuffix(resource, "_bytes"):
		return "storage"
	default:
		return "count"
	}
}

func makeLimitRow(ctx *context.Context, resource string, preview quota.PolicyPreview) limitRow {
	current := preview.Current
	row := limitRow{
		Resource: resource, Label: ctx.Locale.TrString("usage.resource." + resource),
		Group: policyGroup(resource), Monthly: quota.IsMonthly(resource), Custom: preview.Override != nil,
		Value: ruleValue(ctx, &current.Policy), Mode: current.Mode, Source: ruleOrigin(ctx, current),
		Adjusted: current.Adjusted, Item: itemLabel(ctx, resource, current.ItemLimit), RetentionDays: current.RetentionDays,
	}
	if current.Share > 0 {
		row.Share = format(ctx, resource, exact(current.ShareExact, current.Share))
	}
	if preview.Pool != nil && preview.Pool.Limit >= 0 {
		row.Pool = ruleValue(ctx, &preview.Pool.Policy)
	}
	form := ruleEditor{
		Resource: resource, Mode: "hard", Unit: unitTitle(ctx, resource), Monthly: row.Monthly,
		Current: ruleDescription(ctx, current), Pool: row.Pool, Custom: row.Custom, Adjusted: row.Adjusted,
		Thresholds: "80,90,100", SupportsRetention: quota.SupportsRetention(resource),
	}
	switch resource {
	case quota.CNYMicros:
		form.UnitHelp = ctx.Locale.TrString("usage.cny.limit_help")
	case quota.RunnerEgressBytes:
		form.UnitHelp = ctx.Locale.TrString("usage.egress.limit_help")
	}
	if quota.SupportsItemLimit(resource) {
		form.ItemLabel = ctx.Locale.TrString("usage.item." + resource)
	}
	if p := preview.Override; p != nil {
		form.Mode, form.Thresholds = p.Mode, p.Thresholds
		form.Inherited = ruleDescription(ctx, preview.Inherited)
		if p.Limit >= 0 && p.Mode != "disabled" {
			form.Limit = editAmount(resource, p.Limit, p.LimitExact)
		}
		if p.ItemLimit > 0 {
			form.ItemLimit = editAmount(resource, p.ItemLimit, "")
		}
		if p.RetentionDays > 0 {
			form.Retention = strconv.FormatInt(p.RetentionDays, 10)
		}
		if p.Share > 0 {
			form.Share = editAmount(resource, p.Share, p.ShareExact)
		}
		if p.WebhookID > 0 {
			form.Hook = strconv.FormatInt(p.WebhookID, 10)
		}
	}
	row.Editor = form
	return row
}

func policyHooks(ctx *context.Context) ([]policyHook, error) {
	hooks, err := webhook_model.GetSystemWebhooks(ctx, optional.Some(true))
	if err != nil {
		return nil, err
	}
	choices := make([]policyHook, 0, len(hooks))
	for _, hook := range hooks {
		if hook.Type != webhook.GITEA || hook.HookEvent == nil || !hook.SendEverything {
			continue
		}
		name := hook.Name
		if name == "" {
			if link, err := url.Parse(hook.URL); err == nil {
				name = link.Hostname()
			}
		}
		id := strconv.FormatInt(hook.ID, 10)
		choices = append(choices, policyHook{ID: id, Label: strings.TrimSpace(name + " #" + id)})
	}
	return choices, nil
}

func policyOrigin(ctx *context.Context) url.Values {
	q := make(url.Values)
	for _, key := range []string{"from_owner", "from_enterprise"} {
		if id := ctx.FormInt64(key); id > 0 {
			q.Set(key, strconv.FormatInt(id, 10))
			if back := ctx.FormString("back"); back != "" {
				q.Set("back", back)
			}
			break
		}
	}
	return q
}

func preparePolicyScope(ctx *context.Context, s scope) (map[string]quota.PolicyPreview, error) {
	if s.Area == enterpriseQuotas {
		if err := organizationChoices(ctx, s); err != nil || ctx.Written() {
			return nil, err
		}
		if s.Child == 0 {
			return nil, nil
		}
	}
	if s.Site() {
		plans, err := quota.ListPlanNames(ctx)
		if err != nil {
			return nil, err
		}
		ctx.Data["Plans"] = plans
		hooks, err := policyHooks(ctx)
		if err != nil {
			return nil, err
		}
		ctx.Data["PolicyHooks"] = hooks
		if s.Global() {
			plan := strings.ToLower(ctx.FormTrim("plan"))
			ctx.Data["Plan"] = plan
			ctx.Data["DraftPlan"] = plan != "" && !slices.Contains(plans, plan)
			ctx.Data["ExistingPlan"] = ctx.FormBool("create_plan") && slices.Contains(plans, plan)
			origin := policyOrigin(ctx)
			if len(origin) > 0 {
				ctx.Data["PolicyOrigin"] = origin
				v := url.Values{"tab": {"policies"}}
				for key, values := range origin {
					v.Set(strings.TrimPrefix(key, "from_"), values[0])
				}
				ctx.Data["PolicyReturn"] = s.Link + "?" + v.Encode()
			}
			return quota.PreviewTemplatePolicies(ctx, plan)
		}
		assignment, err := quota.AssignedPlan(ctx, s.Account)
		if err != nil {
			return nil, err
		}
		ctx.Data["Assignment"] = assignment
		if assignment != nil && assignment.ExpiresUnix > 0 {
			ctx.Data["PlanExpiry"] = time.Unix(assignment.ExpiresUnix-1, 0).UTC().Format(time.DateOnly)
			ctx.Data["PlanExpired"] = assignment.ExpiresUnix <= time.Now().Unix()
		}
	}
	return quota.PreviewPolicies(ctx, s.Policy)
}

func policies(ctx *context.Context, s scope, page int) error {
	previews, err := preparePolicyScope(ctx, s)
	if err != nil || ctx.Written() {
		return err
	}
	params := targetValues(s)
	if s.Global() {
		params = policyOrigin(ctx)
		if plan, _ := ctx.Data["Plan"].(string); plan != "" {
			params.Set("plan", plan)
		}
	}
	params.Set("tab", "policies")
	if ctx.FormString("page_size") != "" {
		params.Set("page_size", strconv.Itoa(pageLimit(ctx)))
	}
	if n := ctx.FormInt("org_page"); s.EnterprisePage() && n > 1 {
		params.Set("org_page", strconv.Itoa(n))
	}
	ctx.Data["PolicyURL"] = s.Link + "?" + params.Encode()
	keyword := ctx.FormTrim("q")
	category := ctx.FormTrim("category")
	categories := []string{"monthly", "storage", "count"}
	if s.CanEditPolicy() {
		categories = append(categories, "custom")
	}
	if category != "" && !slices.Contains(categories, category) {
		return util.ErrInvalidArgument
	}
	ctx.Data["Categories"] = categories
	ctx.Data["Category"] = category
	ctx.Data["Keyword"] = keyword
	ctx.Data["Filtered"] = category != "" || keyword != ""

	var pool map[string]ResourceRow
	if !s.CanEditPolicy() {
		summary, err := quota.Summary(ctx, s.Account, "")
		if err != nil {
			return err
		}
		items, err := quota.ItemPolicies(ctx, s.Account)
		if err != nil {
			return err
		}
		pool = make(map[string]ResourceRow, len(summary))
		for _, u := range summary {
			row := makeRow(ctx, u)
			row.setItems(ctx, items[u.Resource])
			pool[u.Resource] = row
		}
	}

	// The resource catalog is fixed. Named plans and the account ledger are never paged in memory.
	var rules []limitRow
	var shared []ResourceRow
	custom := 0
	for _, group := range []string{"monthly", "storage", "count"} {
		for _, resource := range quota.Resources {
			if policyGroup(resource) != group {
				continue
			}
			preview := previews[resource]
			if preview.Override != nil {
				custom++
			}
			if category == "custom" && preview.Override == nil || category != "" && category != "custom" && category != group {
				continue
			}
			if keyword != "" {
				search := ctx.Locale.TrString("usage.resource."+resource) + " " + resource
				if !strings.Contains(strings.ToLower(search), strings.ToLower(keyword)) {
					continue
				}
			}
			if pool != nil {
				shared = append(shared, pool[resource])
			} else {
				rules = append(rules, makeLimitRow(ctx, resource, preview))
			}
		}
	}
	ctx.Data["CustomRules"] = custom
	paginate(ctx, int64(len(rules)+len(shared)), page)
	ctx.Data["Pool"] = util.PaginateSlice(shared, page, pageLimit(ctx))
	ctx.Data["Policies"] = util.PaginateSlice(rules, page, pageLimit(ctx))
	if s.CanEditPolicy() {
		ctx.Data["MaxRetentionDays"] = quota.MaxRetentionDays
		ctx.Data["PolicyLocale"] = editorLocale(ctx)
	}
	return nil
}

func editorLocale(ctx *context.Context) map[string]string {
	locale := make(map[string]string)
	for _, key := range []string{
		"active", "base", "cap", "without_limit", "turn_off", "remove", "restore_value",
		"month_limit", "limit", "on_limit", "hard", "soft", "notify", "no_limit_help", "disabled_help",
		"track", "track_help", "reason", "reason_hint", "save", "save_remove", "save_disable",
		"more", "no_hook", "invalid_hook", "no_cap_here", "share_note", "pool", "thresholds",
		"adjustment_note", "change", "remove_note", "zero", "site_impact", "plan_impact", "missing_limit",
		"hook", "retention_short", "more_alert",
	} {
		locale[key] = ctx.Locale.TrString("usage.policy." + key)
	}
	for _, key := range []string{
		"share", "share_help", "job_help", "item_help", "retention", "retention_help", "thresholds_help", "webhook",
		"mode.track", "mode.unlimited", "mode.disabled", "mode.hard", "mode.soft", "mode.notify",
	} {
		locale[key] = ctx.Locale.TrString("usage." + key)
	}
	locale["cancel"] = ctx.Locale.TrString("modal.cancel")
	return locale
}
