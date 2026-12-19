// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

type policyRule struct {
	Policy
	version  string
	adjusted bool
}

func (r policyRule) hard() bool {
	return r.Mode == "hard" || r.Mode == "disabled"
}

type policyRules struct {
	site, child *policyRule
}

func (rules policyRules) selected() *policyRule {
	s, c := rules.site, rules.child
	if c == nil {
		return s
	}
	if s == nil || (s.Limit < 0 && (c.Limit >= 0 || c.Mode == "track")) {
		return c
	}
	if c.Limit < 0 || s.Mode == "disabled" || (s.hard() && !c.hard()) {
		return s
	}
	if c.Mode == "disabled" || (c.hard() && !s.hard()) {
		return c
	}
	cmp := exact(c.LimitExact, c.Limit).Cmp(exact(s.LimitExact, s.Limit))
	if cmp < 0 || cmp == 0 && c.Mode == "soft" {
		return c
	}
	return s
}

type policyCacheKey struct{ account Account }

type policySnapshot struct {
	at     int64
	items  map[string]*policyRules
	shares map[string][]*Policy
}

// WithQuotaPolicies preloads all rules for one account for the duration of a read-only summary.
// Never share the resulting context across requests or use it for admission.
func WithQuotaPolicies(ctx context.Context, a Account, at time.Time) (context.Context, error) {
	snapshot, err := loadPolicies(ctx, a, "", at)
	if err != nil {
		return nil, err
	}
	if a.EnterpriseID > 0 {
		rows, err := shareRulesAt(ctx, a.EnterpriseID, 0, "", at)
		if err != nil {
			return nil, err
		}
		snapshot.shares = make(map[string][]*Policy)
		for _, p := range rows {
			snapshot.shares[p.Resource] = append(snapshot.shares[p.Resource], p)
		}
	}
	return context.WithValue(ctx, policyCacheKey{a}, snapshot), nil
}

func readRules(ctx context.Context, a Account, resource string, at time.Time) (policyRules, error) {
	if !validResource(resource) {
		return policyRules{}, util.ErrInvalidArgument
	}
	snapshot, ok := ctx.Value(policyCacheKey{a}).(*policySnapshot)
	if !ok || snapshot.at != at.Unix() {
		var err error
		snapshot, err = loadPolicies(ctx, a, resource, at)
		if err != nil {
			return policyRules{}, err
		}
	}
	return snapshot.rules(resource), nil
}

func (s *policySnapshot) rules(resource string) policyRules {
	if rules := s.items[resource]; rules != nil {
		return *rules
	}
	return policyRules{}
}

func unexpired(at int64) builder.Cond {
	return builder.Or(builder.Eq{"expires_unix": 0}, builder.Gt{"expires_unix": at})
}

func loadPolicies(ctx context.Context, a Account, resource string, at time.Time) (*policySnapshot, error) {
	if !a.valid() {
		return nil, util.ErrInvalidArgument
	}
	if at.Unix() < nowUTC().Unix() {
		return historicalPolicies(ctx, a, resource, at)
	}
	return currentPolicies(ctx, a, resource, at)
}

func currentPolicies(ctx context.Context, a Account, resource string, at time.Time) (*policySnapshot, error) {
	s, grants, err := policyInputs(ctx, a, resource, at)
	if err != nil {
		return nil, err
	}
	applyGrants(s.items, grants)
	return s, nil
}

func policyInputs(ctx context.Context, a Account, resource string, at time.Time) (*policySnapshot, []*Grant, error) {
	rows, grants, err := policyInputRows(ctx, a, resource, at)
	if err != nil {
		return nil, nil, err
	}
	return resolveRules(rows, at.Unix()), grants, nil
}

func policyInputRows(ctx context.Context, a Account, resource string, at time.Time) ([]*Policy, []*Grant, error) {
	rows, accounts, err := configuredPolicyRows(ctx, a, resource, at)
	if err != nil || len(rows) == 0 {
		return rows, nil, err
	}
	active := accounts.And(builder.Eq{"status": "approved"}, builder.Lte{"reviewed_unix": at.Unix()}, unexpired(at.Unix()))
	if resource != "" {
		active = active.And(builder.Eq{"resource": resource})
	}
	var grants []*Grant
	err = db.GetEngine(ctx).Where(active).Cols("id", "owner_id", "enterprise_id", "resource", "amount", "amount_exact", "exempt", "expires_unix").
		Asc("id").Find(&grants)
	return rows, grants, err
}

func configuredPolicies(ctx context.Context, a Account, resource string, at time.Time) (*policySnapshot, error) {
	rows, _, err := configuredPolicyRows(ctx, a, resource, at)
	if err != nil {
		return nil, err
	}
	return resolveRules(rows, at.Unix()), nil
}

// Read defaults, the active plan, site overrides and the current parent in one query.
func configuredPolicyRows(ctx context.Context, a Account, resource string, at time.Time) ([]*Policy, builder.Cond, error) {
	plan := builder.Select("plan_name").From("quota_plan_assignment").Where(policyScope(a).And(unexpired(at.Unix())))
	templates := policyScope(Account{}).And(builder.Or(builder.Eq{"plan_name": ""}, builder.In("plan_name", plan)))
	accounts := builder.Or(policyScope(a))
	if a.OwnerID > 0 {
		parent := builder.Select("enterprise_id").From("enterprise_org").Where(builder.Eq{"org_id": a.OwnerID})
		accounts = accounts.Or(builder.Eq{"owner_id": a.OwnerID}.And(builder.In("enterprise_id", parent)))
	}
	cond := builder.Or(templates, accounts)
	if resource != "" {
		cond = cond.And(builder.Eq{"resource": resource})
	}
	var rows []*Policy
	if err := db.GetEngine(ctx).Where(cond).Find(&rows); err != nil {
		return nil, nil, err
	}

	return rows, accounts, nil
}

func resolveRules(rows []*Policy, at int64) *policySnapshot {
	s := &policySnapshot{at: at, items: make(map[string]*policyRules)}
	for _, p := range rows {
		rules := s.items[p.Resource]
		if rules == nil {
			rules = &policyRules{}
			s.items[p.Resource] = rules
		}
		r := &policyRule{Policy: *p, version: fmt.Sprintf("%d.%d", p.ID, p.Revision)}
		switch {
		case p.OwnerID != 0 && p.EnterpriseID != 0:
			rules.child = r
		case p.OwnerID != 0 || p.EnterpriseID != 0 || rules.site == nil:
			rules.site = r
		case p.Plan != "" && rules.site.OwnerID == 0 && rules.site.EnterpriseID == 0:
			rules.site = r
		}
	}

	return s
}

// A waiver never overrides a disabled service or an independent cap at another level.
func applyGrants(items map[string]*policyRules, grants []*Grant) {
	totals := make(map[*policyRule]*big.Int)
	for _, g := range grants {
		rules := items[g.Resource]
		if rules == nil {
			continue
		}
		r := rules.site
		if g.OwnerID != 0 && g.EnterpriseID != 0 {
			r = rules.child
		}
		if r == nil || r.Mode == "disabled" || r.Limit < 0 {
			continue
		}
		r.version += "+" + strconv.FormatInt(g.ID, 10)
		r.adjusted = true
		if g.Exempt {
			delete(totals, r)
			r.Limit, r.LimitExact = -1, ""
			r.Mode = "unlimited"
			continue
		}
		sum := totals[r]
		if sum == nil {
			sum = exact(r.LimitExact, r.Limit)
			totals[r] = sum
		}
		sum.Add(sum, exact(g.AmountExact, g.Amount))
	}
	for r, sum := range totals {
		r.Limit, r.LimitExact = exactPair(adjustedLimit(r.Resource, sum))
	}
}

func adjustedLimit(resource string, total *big.Int) *big.Int {
	if total.Sign() < 0 {
		return new(big.Int)
	}
	if resource != "storage_byte_seconds" && !total.IsInt64() {
		return big.NewInt(saturated(total))
	}
	return total
}

// EffectiveLimit resolves an account's own limits. Enterprise pool capacity is checked separately.
func EffectiveLimit(ctx context.Context, account Account, resource string, at time.Time) (limit int64, hard bool, version string, err error) {
	limit, _, hard, version, _, err = EffectiveLimitExact(ctx, account, resource, at)
	return limit, hard, version, err
}

// EffectiveLimitExact preserves large byte-second limits and the effective policy mode.
func EffectiveLimitExact(ctx context.Context, account Account, resource string, at time.Time) (limit int64, limitExact string, hard bool, version, mode string, err error) {
	rules, err := readRules(ctx, account, resource, at)
	if err != nil {
		return 0, "", false, "", "", err
	}
	rule := rules.selected()
	if rule == nil {
		return -1, "", false, "", "unlimited", nil
	}
	version = rule.version
	if rules.child != nil && rules.site != nil {
		version = rules.site.version + "/" + rules.child.version
	}
	return rule.Limit, rule.LimitExact, rule.hard(), version, rule.Mode, nil
}

func shareRules(ctx context.Context, enterpriseID, exceptOwnerID int64, resource string) ([]*Policy, error) {
	if enterpriseID <= 0 || exceptOwnerID < 0 || resource != "" && !validResource(resource) {
		return nil, util.ErrInvalidArgument
	}
	orgs := builder.Select("org_id").From("enterprise_org").Where(builder.Eq{"enterprise_id": enterpriseID})
	sess := db.GetEngine(ctx).Where("enterprise_id = ? AND protected_share > 0 AND owner_id <> ? AND mode <> ?", enterpriseID, exceptOwnerID, "disabled").
		In("owner_id", orgs)
	if resource != "" {
		sess.And("resource = ?", resource)
	}
	var rows []*Policy
	err := sess.Find(&rows)
	return rows, err
}

// ProtectedShares returns the configured minimums. The ledger subtracts each sibling's usage and reservations.
func ProtectedShares(ctx context.Context, enterpriseID, exceptOwnerID int64, resource string, at time.Time) (map[int64]int64, error) {
	values, err := ProtectedSharesExact(ctx, enterpriseID, exceptOwnerID, resource, at)
	if err != nil {
		return nil, err
	}
	shares := make(map[int64]int64, len(values))
	for id, n := range values {
		shares[id] = saturated(n)
	}
	return shares, nil
}

// ProtectedSharesExact returns independent values the ledger can safely subtract from.
func ProtectedSharesExact(ctx context.Context, enterpriseID, exceptOwnerID int64, resource string, at time.Time) (map[int64]*big.Int, error) {
	if enterpriseID <= 0 || exceptOwnerID < 0 || !validResource(resource) {
		return nil, util.ErrInvalidArgument
	}
	var rows []*Policy
	if snapshot, ok := ctx.Value(policyCacheKey{Account{EnterpriseID: enterpriseID}}).(*policySnapshot); ok && snapshot.at == at.Unix() {
		rows = snapshot.shares[resource]
	} else {
		var err error
		rows, err = shareRulesAt(ctx, enterpriseID, exceptOwnerID, resource, at)
		if err != nil {
			return nil, err
		}
	}
	shares := make(map[int64]*big.Int, len(rows))
	for _, p := range rows {
		if p.OwnerID != exceptOwnerID {
			shares[p.OwnerID] = exact(p.ShareExact, p.Share)
		}
	}
	return shares, nil
}

// A template edit can reduce many enterprise pools at once. Only inspect pools with
// shares for this resource, and only those using the plan when it is named.
func validateTemplateShares(ctx context.Context, p Policy) error {
	cond := builder.Eq{"resource": p.Resource}.And(builder.Gt{"protected_share": 0})
	if p.Plan != "" {
		assigned := builder.Select("enterprise_id").From("quota_plan_assignment").
			Where(builder.Eq{"plan_name": p.Plan, "owner_id": 0}.And(unexpired(nowUTC().Unix())))
		cond = cond.And(builder.In("enterprise_id", assigned))
	}
	var groups []int64
	if err := db.GetEngine(ctx).Table(new(Policy)).Where(cond).Distinct("enterprise_id").Find(&groups); err != nil {
		return err
	}
	for _, id := range groups {
		if err := validateShares(ctx, id, p.Resource); err != nil {
			return err
		}
	}
	return nil
}

func validateShares(ctx context.Context, enterpriseID int64, resource string) error {
	rows, err := shareRules(ctx, enterpriseID, 0, resource)
	if err != nil || len(rows) == 0 {
		return err
	}
	available := make(map[string]*big.Int)
	at := nowUTC()
	for _, p := range rows {
		limit, ok := available[p.Resource]
		if !ok {
			limit, err = shareCapacity(ctx, Account{EnterpriseID: enterpriseID}, p.Resource, at)
			if err != nil {
				return err
			}
			available[p.Resource] = limit
		}
		if limit.Sign() < 0 {
			continue
		}
		share := exact(p.ShareExact, p.Share)
		if share.Cmp(limit) > 0 {
			return util.NewInvalidArgumentErrorf("protected organization shares exceed the enterprise quota for %s", p.Resource)
		}
		limit.Sub(limit, share)
	}
	return nil
}

// A permanent share must fit after a trial, waiver or temporary grant expires.
// Evaluate all known expiry boundaries in memory, including simultaneous changes.
func shareCapacity(ctx context.Context, pool Account, resource string, at time.Time) (*big.Int, error) {
	current, grants, err := policyInputs(ctx, pool, resource, at)
	if err != nil {
		return nil, err
	}
	plan, err := AssignedPlan(ctx, pool)
	if err != nil {
		return nil, err
	}
	expiring := make(map[int64][]*Grant)
	var fallback *policyRule
	if plan != nil && plan.ExpiresUnix > at.Unix() {
		after, err := configuredPolicies(ctx, pool, resource, time.Unix(plan.ExpiresUnix, 0))
		if err != nil {
			return nil, err
		}
		fallback = after.rules(resource).selected()
		expiring[plan.ExpiresUnix] = nil
	}
	delta := new(big.Int)
	waivers := 0
	for _, g := range grants {
		delta.Add(delta, exact(g.AmountExact, g.Amount))
		if g.Exempt {
			waivers++
		}
		if g.ExpiresUnix != 0 {
			expiring[g.ExpiresUnix] = append(expiring[g.ExpiresUnix], g)
		}
	}
	lowest := big.NewInt(-1)
	rule := current.rules(resource).selected()
	check := func() {
		// Paused pools retain their configuration, checked again on reactivation.
		if rule != nil && rule.Mode == "hard" && waivers == 0 {
			capacity := adjustedLimit(resource, new(big.Int).Add(exact(rule.LimitExact, rule.Limit), delta))
			if lowest.Sign() < 0 || capacity.Cmp(lowest) < 0 {
				lowest = capacity
			}
		}
	}
	check()
	for _, instant := range slices.Sorted(maps.Keys(expiring)) {
		if plan != nil && plan.ExpiresUnix == instant {
			rule = fallback
		}
		for _, g := range expiring[instant] {
			delta.Sub(delta, exact(g.AmountExact, g.Amount))
			if g.Exempt {
				waivers--
			}
		}
		check()
	}
	return lowest, nil
}
