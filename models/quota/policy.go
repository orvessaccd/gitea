// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/modules/json"
	"gitea.dev/modules/util"
	"gitea.dev/modules/webhook"

	"xorm.io/builder"
)

// Both IDs set denotes an enterprise administrator's rule, separate from the site's owner cap.
// Both zero denotes the default or a named template.
type Policy struct {
	ID            int64  `xorm:"pk autoincr"`
	OwnerID       int64  `xorm:"UNIQUE(scope) NOT NULL"`
	EnterpriseID  int64  `xorm:"UNIQUE(scope) INDEX(pool) NOT NULL"`
	Resource      string `xorm:"VARCHAR(48) UNIQUE(scope) INDEX(pool) NOT NULL"`
	Plan          string `xorm:"'plan_name' VARCHAR(64) UNIQUE(scope) NOT NULL"`
	Mode          string `xorm:"VARCHAR(16) NOT NULL"`
	Limit         int64  `xorm:"'cap_value' NOT NULL"`
	LimitExact    string `xorm:"VARCHAR(64)"`
	ItemLimit     int64  `xorm:"NOT NULL DEFAULT 0"`
	RetentionDays int64  `xorm:"NOT NULL DEFAULT 0"`
	Share         int64  `xorm:"'protected_share' NOT NULL"`
	ShareExact    string `xorm:"VARCHAR(64)"`
	Thresholds    string `xorm:"VARCHAR(320)"`
	WebhookID     int64
	Revision      int64
	UpdatedUnix   int64
}

func (Policy) TableName() string { return "quota_policy" }

type PlanAssignment struct {
	ID           int64  `xorm:"pk autoincr"`
	OwnerID      int64  `xorm:"UNIQUE(scope) NOT NULL"`
	EnterpriseID int64  `xorm:"UNIQUE(scope) NOT NULL"`
	Plan         string `xorm:"'plan_name' VARCHAR(64) INDEX NOT NULL"`
	ExpiresUnix  int64
}

func (PlanAssignment) TableName() string { return "quota_plan_assignment" }

type PolicyChange struct {
	ID            int64 `xorm:"pk autoincr"`
	OwnerID       int64 `xorm:"INDEX(scope)"`
	EnterpriseID  int64 `xorm:"INDEX(scope) INDEX(pool)"`
	ActorID       int64
	CreatedUnix   int64 `xorm:"INDEX INDEX(scope) INDEX(pool)"`
	EffectiveUnix int64
	Action        string `xorm:"VARCHAR(96)"`
	Resource      string `xorm:"VARCHAR(48)"`
	Before        string `xorm:"'before_value' TEXT"`
	After         string `xorm:"'after_value' TEXT"`
	Reason        string `xorm:"TEXT"`
	SnapshotKind  string `xorm:"VARCHAR(12) INDEX(scope) INDEX(pool)" json:"-"`
	SnapshotID    int64  `xorm:"INDEX(scope) INDEX(pool)" json:"-"`
	Snapshot      string `xorm:"TEXT" json:"-"`
}

func (PolicyChange) TableName() string { return "quota_policy_change" }

func init() {
	db.RegisterModel(new(Policy))
	db.RegisterModel(new(PlanAssignment))
	db.RegisterModel(new(PolicyChange))
}

func policyScope(a Account) builder.Eq {
	return builder.Eq{"owner_id": a.OwnerID, "enterprise_id": a.EnterpriseID}
}

func (a Account) isChild() bool { return a.OwnerID > 0 && a.EnterpriseID > 0 }

func lockPolicyScope(ctx context.Context, account Account) error {
	switch {
	case account == (Account{}):
		return lockGroup(ctx, 0)
	case account.isChild():
		if err := LockAccount(ctx, Account{EnterpriseID: account.EnterpriseID}); err != nil {
			return err
		}
		belongs, err := db.Exist[enterprise.Org](ctx, builder.Eq{"org_id": account.OwnerID, "enterprise_id": account.EnterpriseID})
		if err != nil {
			return err
		}
		if !belongs {
			return util.ErrNotExist
		}
		return nil
	default:
		return LockAccount(ctx, account)
	}
}

func validPolicyReason(actorID int64, reason string) bool {
	return actorID > 0 && strings.TrimSpace(reason) != "" && utf8.RuneCountInString(reason) <= 1024
}

func normalizePlan(plan string) (string, error) {
	plan = strings.ToLower(strings.TrimSpace(plan))
	if utf8.RuneCountInString(plan) > 64 || strings.IndexFunc(plan, unicode.IsControl) >= 0 {
		return "", util.ErrInvalidArgument
	}
	return plan, nil
}

func normalizeThresholds(input string) (string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "80,90,100", nil
	}
	if len(input) > 512 {
		return "", util.ErrInvalidArgument
	}
	var values []int
	for item := range strings.SplitSeq(input, ",") {
		value, err := strconv.Atoi(strings.TrimSpace(item))
		if err != nil || value < 1 || value > 100 {
			return "", util.NewInvalidArgumentErrorf("thresholds must be percentages between 1 and 100")
		}
		values = append(values, value)
	}
	slices.Sort(values)
	var parts []string
	for _, v := range slices.Compact(values) {
		parts = append(parts, strconv.Itoa(v))
	}
	return strings.Join(parts, ","), nil
}

func (p *Policy) normalize() error {
	if !validResource(p.Resource) || p.OwnerID < 0 || p.EnterpriseID < 0 {
		return util.ErrInvalidArgument
	}
	var err error
	if p.Plan, err = normalizePlan(p.Plan); err != nil {
		return err
	}
	if p.Plan != "" && (p.OwnerID != 0 || p.EnterpriseID != 0) {
		return util.NewInvalidArgumentErrorf("use a plan assignment to apply a template")
	}
	if strings.HasPrefix(p.LimitExact, "-") || strings.HasPrefix(p.ShareExact, "-") {
		return util.ErrInvalidArgument
	}
	if p.Limit, p.LimitExact, err = ParseExact(p.Resource, p.Limit, p.LimitExact); err != nil {
		return err
	}
	if p.Share, p.ShareExact, err = ParseExact(p.Resource, p.Share, p.ShareExact); err != nil {
		return err
	}
	if p.Limit < 0 && !(p.Limit == -1 && (p.Mode == "track" || p.Mode == "unlimited" || p.Mode == "inherit")) {
		return util.ErrInvalidArgument
	}
	switch p.Mode {
	case "inherit":
		return nil
	case "hard", "soft", "notify":
	case "disabled":
		p.Limit, p.LimitExact = 0, ""
	case "track", "unlimited":
		p.Limit, p.LimitExact = -1, ""
	default:
		return util.ErrInvalidArgument
	}
	if p.Share < 0 || p.Share > 0 && (p.OwnerID == 0 || p.EnterpriseID == 0 ||
		(p.Mode != "disabled" && p.Limit >= 0 && exact(p.ShareExact, p.Share).Cmp(exact(p.LimitExact, p.Limit)) > 0)) {
		return util.NewInvalidArgumentErrorf("protected shares must fit within the child organization's quota")
	}
	if p.ItemLimit < 0 || (p.ItemLimit > 0 && !SupportsItemLimit(p.Resource)) || (p.Resource == "runner_seconds" && p.ItemLimit > MaxJobDurationSeconds) {
		return util.NewInvalidArgumentErrorf("invalid per-item limit for %s", p.Resource)
	}
	if p.RetentionDays < 0 || p.RetentionDays > MaxRetentionDays || (p.RetentionDays > 0 && !SupportsRetention(p.Resource)) {
		return util.NewInvalidArgumentErrorf("invalid retention period for %s", p.Resource)
	}
	p.Thresholds, err = normalizeThresholds(p.Thresholds)
	return err
}

func (p *Policy) describe() string {
	if p == nil {
		return ""
	}
	return fmt.Sprintf("rule=%d.%d plan=%q mode=%s limit=%s item_limit=%d retention_days=%d share=%s thresholds=%s webhook=%d",
		p.ID, p.Revision, p.Plan, p.Mode, exact(p.LimitExact, p.Limit), p.ItemLimit, p.RetentionDays, exact(p.ShareExact, p.Share), p.Thresholds, p.WebhookID)
}

func validateAlertHook(ctx context.Context, id int64) error {
	var events string
	ok, err := db.GetEngine(ctx).Table("webhook").Select("events").
		Where("id = ? AND owner_id = 0 AND repo_id = 0 AND is_system_webhook = ? AND is_active = ? AND `type` = ?", id, true, true, webhook.GITEA).
		Get(&events)
	if err != nil {
		return err
	}
	var subscription webhook.HookEvent
	if !ok || json.Unmarshal([]byte(events), &subscription) != nil || !subscription.SendEverything {
		return util.NewInvalidArgumentErrorf("select an active Gitea system webhook subscribed to all events")
	}
	return nil
}

func SetPolicy(ctx context.Context, actorID int64, p Policy, reason string) error {
	return SetPolicyOptions(ctx, actorID, p, reason, &p.ItemLimit, &p.RetentionDays)
}

// SetPolicyOptions preserves omitted per-item settings under the same lock as the update.
// An explicit zero removes the corresponding item or retention limit.
func SetPolicyOptions(ctx context.Context, actorID int64, p Policy, reason string, itemLimit, retentionDays *int64) error {
	if !validPolicyReason(actorID, reason) {
		return util.ErrInvalidArgument
	}
	p.ItemLimit, p.RetentionDays = 0, 0
	if itemLimit != nil {
		p.ItemLimit = *itemLimit
	}
	if retentionDays != nil {
		p.RetentionDays = *retentionDays
	}
	if err := p.normalize(); err != nil {
		return err
	}
	account := Account{OwnerID: p.OwnerID, EnterpriseID: p.EnterpriseID}
	if p.WebhookID != 0 && p.Mode != "inherit" {
		if account.isChild() {
			return util.ErrPermissionDenied
		}
		if err := validateAlertHook(ctx, p.WebhookID); err != nil {
			return err
		}
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockPolicyScope(ctx, account); err != nil {
			return err
		}
		checkPool := p.EnterpriseID > 0 && (p.OwnerID == 0 || p.Share > 0 && p.Mode != "inherit")
		if checkPool {
			// Serialize protected-share validation with plan and default edits.
			if err := lockGroup(ctx, 0); err != nil {
				return err
			}
		}
		cond := policyScope(account).And(builder.Eq{"resource": p.Resource, "plan_name": p.Plan})
		prev, exists, err := db.Get[Policy](ctx, cond)
		if err != nil {
			return err
		}
		change := PolicyChange{OwnerID: p.OwnerID, EnterpriseID: p.EnterpriseID, ActorID: actorID, Resource: p.Resource, Reason: reason, Before: prev.describe()}
		if p.Mode == "inherit" {
			if !exists {
				return nil
			}
			if _, err = db.DeleteByID[Policy](ctx, prev.ID); err != nil {
				return err
			}
			if p.Plan != "" {
				if err = checkPlanRemoval(ctx, p.Plan); err != nil {
					return err
				}
			}
			change.Action = "policy.remove"
		} else {
			p.ID, p.Revision, p.UpdatedUnix = 0, 1, nowUTC().Unix()
			if exists {
				p.ID, p.Revision = prev.ID, prev.Revision+1
				if itemLimit == nil {
					p.ItemLimit = prev.ItemLimit
				}
				if retentionDays == nil {
					p.RetentionDays = prev.RetentionDays
				}
				_, err = db.GetEngine(ctx).ID(prev.ID).Cols("mode", "cap_value", "limit_exact", "item_limit", "retention_days",
					"protected_share", "share_exact", "thresholds", "webhook_id", "updated_unix", "revision").Update(&p)
			} else {
				err = db.Insert(ctx, &p)
			}
			if err != nil {
				return err
			}
			change.Action, change.After = "policy.set", p.describe()
		}
		if checkPool {
			if err = validateShares(ctx, p.EnterpriseID, p.Resource); err != nil {
				return err
			}
		} else if account == (Account{}) && (p.Mode == "hard" || p.Mode == "inherit" && p.Plan != "") {
			if err = validateTemplateShares(ctx, p); err != nil {
				return err
			}
		}
		if p.Mode == "inherit" {
			return recordSnapshot(ctx, change, snapshotRule, prev.ID, nil)
		}
		return recordSnapshot(ctx, change, snapshotRule, p.ID, p)
	})
}

func ListPolicies(ctx context.Context, account Account) ([]*Policy, error) {
	var policies []*Policy
	err := db.GetEngine(ctx).Where(policyScope(account)).Asc("plan_name", "resource").Find(&policies)
	return policies, err
}

func ListPoliciesPage(ctx context.Context, account Account, opts db.ListOptions) ([]*Policy, int64, error) {
	var rows []*Policy
	sess := db.GetEngine(ctx).Where(policyScope(account)).Asc("plan_name", "resource", "id")
	db.SetSessionPagination(sess, &opts)
	total, err := sess.FindAndCount(&rows)
	return rows, total, err
}

// The editor can select a rule outside the currently visible page.
func FindPolicy(ctx context.Context, account Account, plan, resource string) (*Policy, error) {
	p, _, err := db.Get[Policy](ctx, policyScope(account).And(builder.Eq{"plan_name": plan, "resource": resource}))
	return p, err
}

func ListPlanNames(ctx context.Context) ([]string, error) {
	var names []string
	err := db.GetEngine(ctx).Table(new(Policy)).Where(policyScope(Account{})).And(builder.Neq{"plan_name": ""}).
		Distinct("plan_name").Asc("plan_name").Find(&names)
	return names, err
}

func PlanExists(ctx context.Context, plan string) (bool, error) {
	name, err := normalizePlan(plan)
	if err != nil || name == "" {
		return false, err
	}
	return db.Exist[Policy](ctx, builder.Eq{"plan_name": name, "owner_id": 0, "enterprise_id": 0})
}

func checkPlanRemoval(ctx context.Context, plan string) error {
	ok, err := PlanExists(ctx, plan)
	if err != nil || ok {
		return err
	}
	assigned, err := db.GetEngine(ctx).Where("plan_name=? AND (expires_unix=0 OR expires_unix>?)", plan, nowUTC().Unix()).Exist(new(PlanAssignment))
	if err != nil {
		return err
	}
	cfg, err := enterprise.GetSiteConfig(ctx)
	if err != nil {
		return err
	}
	if assigned || strings.EqualFold(strings.TrimSpace(cfg.DefaultTemplate), plan) {
		return util.NewAlreadyExistErrorf("remove active assignments before deleting the last rule in a quota plan")
	}
	return nil
}

// AssignedPlan includes expired assignments so the administrator can see a trial's end date.
func AssignedPlan(ctx context.Context, account Account) (*PlanAssignment, error) {
	if !account.valid() {
		return nil, util.ErrInvalidArgument
	}
	plan, _, err := db.Get[PlanAssignment](ctx, policyScope(account))
	return plan, err
}

func (p *PlanAssignment) describe() string {
	if p == nil {
		return ""
	}
	return fmt.Sprintf("plan=%q expires=%d", p.Plan, p.ExpiresUnix)
}

func AssignPlan(ctx context.Context, actorID int64, account Account, plan string, expiresUnix int64, reason string) error {
	if !account.valid() || !validPolicyReason(actorID, reason) || expiresUnix != 0 && expiresUnix <= nowUTC().Unix() {
		return util.ErrInvalidArgument
	}
	name, err := normalizePlan(plan)
	if err != nil {
		return err
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := LockAccount(ctx, account); err != nil {
			return err
		}
		if err := lockGroup(ctx, 0); err != nil {
			return err
		}
		prev, err := AssignedPlan(ctx, account)
		if err != nil {
			return err
		}
		c := PolicyChange{ActorID: actorID, OwnerID: account.OwnerID, EnterpriseID: account.EnterpriseID, Before: prev.describe(), Reason: reason}
		var assignment *PlanAssignment
		if name == "" {
			if prev == nil {
				return nil
			}
			if _, err = db.DeleteByID[PlanAssignment](ctx, prev.ID); err != nil {
				return err
			}
			c.Action = "plan.remove"
		} else {
			exists, err := PlanExists(ctx, name)
			if err != nil {
				return err
			}
			if !exists {
				return util.NewNotExistErrorf("quota plan does not exist")
			}
			assignment = &PlanAssignment{OwnerID: account.OwnerID, EnterpriseID: account.EnterpriseID, Plan: name, ExpiresUnix: expiresUnix}
			if prev != nil {
				assignment.ID = prev.ID
				_, err = db.GetEngine(ctx).ID(prev.ID).Cols("plan_name", "expires_unix").Update(assignment)
			} else {
				err = db.Insert(ctx, assignment)
			}
			if err != nil {
				return err
			}
			c.Action, c.After = "plan.assign", assignment.describe()
		}
		if account.EnterpriseID != 0 {
			if err := validateShares(ctx, account.EnterpriseID, ""); err != nil {
				return err
			}
		}
		if assignment == nil {
			return recordSnapshot(ctx, c, snapshotPlan, prev.ID, nil)
		}
		return recordSnapshot(ctx, c, snapshotPlan, assignment.ID, assignment)
	})
}

// RecordPolicyChange persists a quota operation and mirrors enterprise-scoped changes to its audit log.
func RecordPolicyChange(ctx context.Context, change PolicyChange) error {
	if !validPolicyReason(change.ActorID, change.Reason) || change.OwnerID < 0 || change.EnterpriseID < 0 ||
		change.Action == "" || len(change.Action) > 96 || len(change.Resource) > 48 {
		return util.ErrInvalidArgument
	}
	change.ID = 0
	change.Reason = strings.TrimSpace(change.Reason)
	change.CreatedUnix = nowUTC().Unix()
	if change.EffectiveUnix == 0 {
		change.EffectiveUnix = change.CreatedUnix
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.Insert(ctx, &change); err != nil {
			return err
		}
		if change.EnterpriseID != 0 {
			return enterprise.Log(ctx, change.EnterpriseID, change.ActorID, "quota."+change.Action,
				fmt.Sprintf("owner=%d resource=%s change=%d", change.OwnerID, change.Resource, change.ID))
		}
		return nil
	})
}

func listPolicyRows[T any](ctx context.Context, cond builder.Cond, page, pageSize int) ([]*T, int64, error) {
	if pageSize <= 0 {
		pageSize = 50
	}
	opts := db.ListOptions{Page: page, PageSize: pageSize}
	sess := db.GetEngine(ctx).Desc("id")
	if cond.IsValid() {
		sess.Where(cond)
	}
	db.SetSessionPagination(sess, &opts)
	var rows []*T
	count, err := sess.FindAndCount(&rows)
	return rows, count, err
}

func scopeOrAll(account Account) builder.Cond {
	if account == (Account{}) {
		return builder.NewCond()
	}
	return policyScope(account)
}

func ListPolicyChangesPage(ctx context.Context, account Account, page, pageSize int) ([]*PolicyChange, int64, error) {
	return listPolicyRows[PolicyChange](ctx, scopeOrAll(account), page, pageSize)
}

func ListPolicyChanges(ctx context.Context, account Account, limit int) ([]*PolicyChange, error) {
	rows, _, err := ListPolicyChangesPage(ctx, account, 1, limit)
	return rows, err
}
