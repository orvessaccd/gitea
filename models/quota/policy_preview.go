// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

// ResolvedPolicy describes the aggregate limit after adjustments. Per-item and
// retention ceilings can come from a different rule than the aggregate limit.
type ResolvedPolicy struct {
	Policy
	Source   string // account, child, plan, site, or unlimited for an unconfigured resource.
	Adjusted bool
}

type PolicyPreview struct {
	Override  *Policy // Editable rule before grants, nil when this scope inherits.
	Current   ResolvedPolicy
	Inherited ResolvedPolicy  // Effective rule if this override alone were removed.
	Pool      *ResolvedPolicy // Shared enterprise capacity is enforced separately.
}

// PreviewPolicies resolves all resources without loading usage or reservations.
// With just OwnerID the editor changes the site's account override, leaving
// enterprise sublimits intact. With both IDs it changes only the sublimit,
// leaving the owner's site override, plan and defaults intact.
func PreviewPolicies(ctx context.Context, scope Account) (map[string]PolicyPreview, error) {
	if !scope.valid() && !scope.isChild() {
		return nil, util.ErrInvalidArgument
	}
	account := scope
	if scope.isChild() {
		account.EnterpriseID = 0
	}
	parent, err := currentParent(ctx, account)
	if err != nil {
		return nil, err
	}
	if scope.isChild() && parent != scope.EnterpriseID {
		return nil, util.ErrNotExist
	}

	at := nowUTC()
	rows, grants, err := policyInputRows(ctx, account, "", at)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.OwnerID > 0 && row.EnterpriseID > 0 && row.EnterpriseID != parent {
			return nil, util.ErrNotExist
		}
	}
	for _, g := range grants {
		if g.OwnerID > 0 && g.EnterpriseID > 0 && g.EnterpriseID != parent {
			return nil, util.ErrNotExist
		}
	}

	var pool *policySnapshot
	if parent > 0 {
		pool, err = currentPolicies(ctx, Account{EnterpriseID: parent}, "", at)
		if err != nil {
			return nil, err
		}
	}
	return previewPolicies(scope, "", rows, grants, pool, at.Unix()), nil
}

// PreviewTemplatePolicies loads site defaults and only the selected plan.
// A new plan initially inherits all defaults. An empty name edits the defaults.
func PreviewTemplatePolicies(ctx context.Context, plan string) (map[string]PolicyPreview, error) {
	name, err := normalizePlan(plan)
	if err != nil {
		return nil, err
	}
	var filter builder.Cond = builder.Eq{"plan_name": ""}
	if name != "" {
		filter = builder.In("plan_name", "", name)
	}
	var rows []*Policy
	if err := db.GetEngine(ctx).Where(policyScope(Account{}).And(filter)).Find(&rows); err != nil {
		return nil, err
	}
	return previewPolicies(Account{}, name, rows, nil, nil, nowUTC().Unix()), nil
}

func previewPolicies(scope Account, plan string, rows []*Policy, grants []*Grant, pool *policySnapshot, at int64) map[string]PolicyPreview {
	overrides := make(map[string]*Policy)
	inherited := make([]*Policy, 0, len(rows))
	for _, row := range rows {
		if row.OwnerID == scope.OwnerID && row.EnterpriseID == scope.EnterpriseID && row.Plan == plan {
			override := *row
			if scope.isChild() {
				override.WebhookID = 0
			}
			overrides[row.Resource] = &override
		} else {
			inherited = append(inherited, row)
		}
	}

	// Each rule and grant is resource-specific, so a second pass without the
	// edited scope gives every resource's fallback from the same database rows.
	current := resolveRules(rows, at)
	fallback := resolveRules(inherited, at)
	applyGrants(current.items, grants)
	applyGrants(fallback.items, grants)

	previews := make(map[string]PolicyPreview, len(Resources))
	for _, resource := range Resources {
		p := PolicyPreview{Override: overrides[resource]}
		var limits ItemLimits
		if pool != nil {
			rules := pool.rules(resource)
			shared := previewRule(resource, rules, ItemLimits{}, scope.isChild())
			p.Pool = &shared
			limits = limits.withRules(rules)
		}
		p.Current = previewRule(resource, current.rules(resource), limits, scope.isChild())
		p.Inherited = previewRule(resource, fallback.rules(resource), limits, scope.isChild())
		previews[resource] = p
	}
	return previews
}

func previewRule(resource string, rules policyRules, limits ItemLimits, childEditor bool) ResolvedPolicy {
	limits = limits.withRules(rules)
	result := ResolvedPolicy{
		Policy: Policy{
			Resource: resource, Mode: "unlimited", Limit: -1,
			ItemLimit: limits.ItemLimit, RetentionDays: limits.RetentionDays,
		},
		Source: "unlimited",
	}
	if child := rules.child; child != nil && child.Mode != "disabled" {
		result.Share, result.ShareExact = child.Share, child.ShareExact
	}
	rule := rules.selected()
	if rule == nil {
		return result
	}
	result.Mode, result.Limit, result.LimitExact = rule.Mode, rule.Limit, rule.LimitExact
	// Hide site assignments, subscriptions and private adjustments from child editors.
	if childEditor && rule != rules.child {
		result.Source = "site"
		return result
	}
	result.Adjusted = rule.adjusted
	result.Thresholds = rule.Thresholds
	switch {
	case rule == rules.child:
		result.Source = "child"
	case rule.OwnerID > 0 || rule.EnterpriseID > 0:
		result.Source = "account"
	case rule.Plan != "":
		result.Source, result.Plan = "plan", rule.Plan
	default:
		result.Source = "site"
	}
	return result
}
