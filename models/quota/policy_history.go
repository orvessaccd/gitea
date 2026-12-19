// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/json"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

const (
	snapshotRule  = "rule"
	snapshotPlan  = "plan"
	snapshotGrant = "grant"
)

type grantTerms struct {
	Amount      int64
	AmountExact string
	Exempt      bool
	ExpiresUnix int64
}

// Append the version in the same transaction as the mutation. An empty snapshot
// closes the previous version, including when a grant is revoked before expiry.
func recordSnapshot(ctx context.Context, change PolicyChange, kind string, id int64, value any) error {
	change.SnapshotKind, change.SnapshotID = kind, id
	if value != nil {
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		change.Snapshot = string(data)
	}
	return RecordPolicyChange(ctx, change)
}

// Load the last change for each object, including deletions. Never fall back to
// today's rules for a date before the first rule was configured.
func latestSnapshots(ctx context.Context, scope builder.Cond, resource string, at int64) ([]*PolicyChange, error) {
	cond := scope.And(builder.Lte{"created_unix": at}, builder.Neq{"snapshot_kind": ""})
	if resource != "" {
		cond = cond.And(builder.Or(builder.Eq{"resource": resource}, builder.Eq{"snapshot_kind": snapshotPlan}))
	}
	latest := builder.Select("MAX(id)").From("quota_policy_change").Where(cond).GroupBy("snapshot_kind, snapshot_id")
	var changes []*PolicyChange
	err := db.GetEngine(ctx).In("id", latest).Cols("resource", "owner_id", "enterprise_id", "snapshot_kind", "snapshot_id", "snapshot").
		Asc("snapshot_id").Find(&changes)
	return changes, err
}

// ActivePlanAt returns the trial or plan in force at the requested instant.
func ActivePlanAt(ctx context.Context, account Account, at time.Time) (*PlanAssignment, error) {
	if !account.valid() {
		return nil, util.ErrInvalidArgument
	}
	var plan *PlanAssignment
	if at.Unix() >= nowUTC().Unix() {
		var err error
		plan, err = AssignedPlan(ctx, account)
		if err != nil {
			return nil, err
		}
	} else {
		scope := policyScope(account).And(builder.Eq{"snapshot_kind": snapshotPlan})
		changes, err := latestSnapshots(ctx, scope, "", at.Unix())
		if err != nil {
			return nil, err
		}
		for _, c := range changes {
			if c.Snapshot != "" {
				plan = new(PlanAssignment)
				if err := json.Unmarshal([]byte(c.Snapshot), plan); err != nil {
					return nil, err
				}
			}
		}
	}
	if plan != nil && plan.ExpiresUnix != 0 && plan.ExpiresUnix <= at.Unix() {
		plan = nil
	}
	return plan, nil
}

func historicalPolicies(ctx context.Context, account Account, resource string, at time.Time) (*policySnapshot, error) {
	parent, err := parentAt(ctx, account, at)
	if err != nil {
		return nil, err
	}
	return historicalRules(ctx, account, parent, resource, at)
}

func historicalRules(ctx context.Context, account Account, parent int64, resource string, at time.Time) (*policySnapshot, error) {
	scope := builder.Or(policyScope(Account{}), policyScope(account))
	if account.OwnerID > 0 && parent > 0 {
		scope = scope.Or(policyScope(Account{OwnerID: account.OwnerID, EnterpriseID: parent}))
	}
	changes, err := latestSnapshots(ctx, scope, resource, at.Unix())
	if err != nil {
		return nil, err
	}
	var plan string
	var rules []*Policy
	var grants []*Grant
	for _, c := range changes {
		if c.Snapshot == "" {
			continue
		}
		switch c.SnapshotKind {
		case snapshotPlan:
			var assignment PlanAssignment
			if err := json.Unmarshal([]byte(c.Snapshot), &assignment); err != nil {
				return nil, err
			}
			if assignment.ExpiresUnix == 0 || at.Unix() < assignment.ExpiresUnix {
				plan = assignment.Plan
			}
		case snapshotRule:
			var rule Policy
			if err := json.Unmarshal([]byte(c.Snapshot), &rule); err != nil {
				return nil, err
			}
			rules = append(rules, &rule)
		case snapshotGrant:
			var terms grantTerms
			if err := json.Unmarshal([]byte(c.Snapshot), &terms); err != nil {
				return nil, err
			}
			if terms.ExpiresUnix == 0 || at.Unix() < terms.ExpiresUnix {
				grants = append(grants, &Grant{
					ID: c.SnapshotID, OwnerID: c.OwnerID, EnterpriseID: c.EnterpriseID, Resource: c.Resource,
					Amount: terms.Amount, AmountExact: terms.AmountExact, Exempt: terms.Exempt,
				})
			}
		}
	}
	selected := rules[:0]
	for _, rule := range rules {
		if rule.Plan == "" || rule.Plan == plan {
			selected = append(selected, rule)
		}
	}
	s := resolveRules(selected, at.Unix())
	applyGrants(s.items, grants)
	return s, nil
}

func shareRulesAt(ctx context.Context, enterpriseID, exceptOwnerID int64, resource string, at time.Time) ([]*Policy, error) {
	if at.Unix() >= nowUTC().Unix() {
		return shareRules(ctx, enterpriseID, exceptOwnerID, resource)
	}
	scope := builder.Eq{"enterprise_id": enterpriseID, "snapshot_kind": snapshotRule}.
		And(builder.Gt{"owner_id": 0}, builder.Neq{"owner_id": exceptOwnerID})
	changes, err := latestSnapshots(ctx, scope, resource, at.Unix())
	if err != nil {
		return nil, err
	}
	var rules []*Policy
	for _, c := range changes {
		if c.Snapshot == "" {
			continue
		}
		var rule Policy
		if err := json.Unmarshal([]byte(c.Snapshot), &rule); err != nil {
			return nil, err
		}
		if rule.Mode != "disabled" && rule.Share > 0 {
			rules = append(rules, &rule)
		}
	}
	return rules, nil
}
