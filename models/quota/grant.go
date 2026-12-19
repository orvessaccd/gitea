// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

type Grant struct {
	ID                                     int64 `xorm:"pk autoincr"`
	OwnerID                                int64 `xorm:"INDEX(scope) NOT NULL"`
	EnterpriseID                           int64 `xorm:"INDEX(scope) INDEX(pool) NOT NULL"`
	ActorID, ReviewerID                    int64
	Resource                               string `xorm:"VARCHAR(48) INDEX(scope) NOT NULL"`
	Status                                 string `xorm:"VARCHAR(16) INDEX(scope) NOT NULL"`
	Reason                                 string `xorm:"TEXT"`
	ReviewReason                           string `xorm:"TEXT"`
	Amount                                 int64
	AmountExact                            string `xorm:"VARCHAR(64)"`
	Exempt                                 bool
	CreatedUnix, ExpiresUnix, ReviewedUnix int64
}

func (Grant) TableName() string { return "quota_grant" }

func init() {
	db.RegisterModel(new(Grant))
}

func (g *Grant) describe() string {
	return fmt.Sprintf("grant=%d status=%s amount=%s exempt=%t expires=%d requester=%d reviewer=%d", g.ID, g.Status, exact(g.AmountExact, g.Amount), g.Exempt, g.ExpiresUnix, g.ActorID, g.ReviewerID)
}

func (g *Grant) record(ctx context.Context, actorID int64, before, reason string) error {
	if g.OwnerID == 0 && g.EnterpriseID > 0 && g.Status != "pending" && g.Status != "rejected" {
		if err := lockGroup(ctx, 0); err != nil {
			return err
		}
		if err := validateShares(ctx, g.EnterpriseID, g.Resource); err != nil {
			return err
		}
	}
	change := PolicyChange{
		OwnerID: g.OwnerID, EnterpriseID: g.EnterpriseID, ActorID: actorID,
		Action: "grant." + g.Status, Resource: g.Resource, Before: before, After: g.describe(), Reason: reason,
	}
	switch g.Status {
	case "approved":
		return recordSnapshot(ctx, change, snapshotGrant, g.ID, grantTerms{Amount: g.Amount, AmountExact: g.AmountExact, Exempt: g.Exempt, ExpiresUnix: g.ExpiresUnix})
	case "revoked":
		return recordSnapshot(ctx, change, snapshotGrant, g.ID, nil)
	default:
		return RecordPolicyChange(ctx, change)
	}
}

// Called after lockPolicyScope has verified the organization's current enterprise.
func authorizeGrant(ctx context.Context, actorID int64, account Account, request bool) error {
	if request && !account.isChild() {
		return util.ErrPermissionDenied
	}
	actor, err := user_model.GetUserByID(ctx, actorID)
	if err != nil {
		return err
	}
	if !actor.IsActive || actor.ProhibitLogin {
		return util.ErrPermissionDenied
	}
	if account.isChild() {
		org, err := user_model.GetUserByID(ctx, account.OwnerID)
		if err != nil {
			return err
		}
		if !org.IsOrganization() {
			return util.ErrNotExist
		}
		if _, err := enterprise.GetByID(ctx, account.EnterpriseID); err != nil {
			return err
		}
	}
	if actor.IsAdmin {
		return nil
	}
	if !account.isChild() {
		return util.ErrPermissionDenied
	}
	if request {
		owns, err := organization.IsOrganizationOwner(ctx, account.OwnerID, actorID)
		if err != nil {
			return err
		}
		if !owns {
			return util.ErrPermissionDenied
		}
		return nil
	}
	role, err := enterprise.GetRole(ctx, account.EnterpriseID, actorID)
	if err != nil {
		return err
	}
	if !enterprise.CanManage(role) {
		return util.ErrPermissionDenied
	}
	return nil
}

// CreateGrant accepts requests from an organization to its enterprise, or direct administrator adjustments.
func CreateGrant(ctx context.Context, actorID int64, g Grant, direct bool) (*Grant, error) {
	a := Account{OwnerID: g.OwnerID, EnterpriseID: g.EnterpriseID}
	if (!a.valid() && !a.isChild()) || !validResource(g.Resource) || !validPolicyReason(actorID, g.Reason) {
		return nil, util.ErrInvalidArgument
	}
	if strings.HasPrefix(g.AmountExact, "-") && (!direct || g.Exempt) {
		return nil, util.ErrInvalidArgument
	}
	var err error
	if g.Amount, g.AmountExact, err = ParseExact(g.Resource, g.Amount, g.AmountExact); err != nil {
		return nil, err
	}
	if (g.Exempt && (g.Amount != 0 || g.ExpiresUnix == 0)) || (!g.Exempt && g.Amount == 0) || (!direct && g.Amount < 0) {
		return nil, util.NewInvalidArgumentErrorf("provide a positive request, an administrator adjustment or a time-limited exemption")
	}
	return db.WithTx2(ctx, func(ctx context.Context) (*Grant, error) {
		if err := lockPolicyScope(ctx, a); err != nil {
			return nil, err
		}
		if err := authorizeGrant(ctx, actorID, a, !direct); err != nil {
			return nil, err
		}
		now := nowUTC().Unix()
		if g.ExpiresUnix != 0 && g.ExpiresUnix <= now {
			return nil, util.NewInvalidArgumentErrorf("quota grant expiry must be in the future")
		}
		g.Reason = strings.TrimSpace(g.Reason)
		g.ID, g.ActorID, g.CreatedUnix = 0, actorID, now
		g.Status, g.ReviewerID, g.ReviewReason, g.ReviewedUnix = "pending", 0, "", 0
		if direct {
			g.Status, g.ReviewerID, g.ReviewReason, g.ReviewedUnix = "approved", actorID, g.Reason, now
		}
		if err := db.Insert(ctx, &g); err != nil {
			return nil, err
		}
		if err := g.record(ctx, actorID, "", g.Reason); err != nil {
			return nil, err
		}
		return &g, nil
	})
}

func GetGrant(ctx context.Context, id int64) (*Grant, error) {
	g, ok, err := db.GetByID[Grant](ctx, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, util.ErrNotExist
	}
	return g, nil
}

func ReviewGrant(ctx context.Context, actorID int64, account Account, id int64, decision, reason string) error {
	if !validPolicyReason(actorID, reason) || (!account.valid() && !account.isChild()) || id <= 0 {
		return util.ErrInvalidArgument
	}
	if !account.isChild() && decision != "revoked" {
		return util.ErrPermissionDenied
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockPolicyScope(ctx, account); err != nil {
			return err
		}
		g, err := GetGrant(ctx, id)
		if err != nil {
			return err
		}
		if g.OwnerID != account.OwnerID || g.EnterpriseID != account.EnterpriseID {
			return util.ErrNotExist
		}
		if err := authorizeGrant(ctx, actorID, account, false); err != nil {
			return err
		}
		if decision == "revoked" && g.ExpiresUnix != 0 && g.ExpiresUnix <= nowUTC().Unix() {
			return util.NewInvalidArgumentErrorf("quota adjustment has expired")
		}
		return reviewGrant(ctx, g, actorID, decision, reason)
	})
}

// RevokeDirectGrant confines the site administrator API to individual account adjustments.
func RevokeDirectGrant(ctx context.Context, actorID int64, account Account, id int64, reason string) error {
	if !account.valid() {
		return util.ErrInvalidArgument
	}
	return ReviewGrant(ctx, actorID, account, id, "revoked", reason)
}

func reviewGrant(ctx context.Context, g *Grant, actorID int64, decision, reason string) error {
	now := nowUTC().Unix()
	switch decision {
	case "approved", "rejected":
		if g.Status != "pending" {
			return util.NewAlreadyExistErrorf("quota request is no longer pending")
		}
		if decision == "approved" {
			if g.ActorID == actorID {
				return util.ErrPermissionDenied
			}
			if g.ExpiresUnix != 0 && g.ExpiresUnix <= now {
				return util.NewInvalidArgumentErrorf("quota request has expired")
			}
		}
	case "revoked":
		if g.Status != "approved" {
			return util.NewAlreadyExistErrorf("only an approved grant can be revoked")
		}
	default:
		return util.ErrInvalidArgument
	}
	before, prev := g.describe(), g.Status
	g.Status, g.ReviewerID, g.ReviewReason, g.ReviewedUnix = decision, actorID, strings.TrimSpace(reason), now
	n, err := db.GetEngine(ctx).ID(g.ID).Where("status = ?", prev).
		Cols("status", "reviewer_id", "review_reason", "reviewed_unix").Update(g)
	if err != nil {
		return err
	}
	if n != 1 {
		return util.ErrAlreadyExist
	}
	return g.record(ctx, actorID, before, g.ReviewReason)
}

func ListGrantsPage(ctx context.Context, account Account, page, pageSize int) ([]*Grant, int64, error) {
	return ListGrantsByStatus(ctx, account, "", page, pageSize)
}

func ListGrantsByStatus(ctx context.Context, account Account, status string, page, pageSize int) ([]*Grant, int64, error) {
	if account.isChild() {
		return listGrants(ctx, policyScope(account), status, page, pageSize)
	}
	return ListDirectGrantsPage(ctx, account, status, page, pageSize)
}

// ListDirectGrantsPage keeps organization requests and retired site inbox entries out of site administration.
func ListDirectGrantsPage(ctx context.Context, account Account, status string, page, pageSize int) ([]*Grant, int64, error) {
	var scope builder.Cond = policyScope(account)
	if account == (Account{}) {
		scope = builder.Or(
			builder.Eq{"enterprise_id": 0}.And(builder.Gt{"owner_id": 0}),
			builder.Eq{"owner_id": 0}.And(builder.Gt{"enterprise_id": 0}),
		)
	} else if !account.valid() {
		return nil, 0, util.ErrInvalidArgument
	}
	return listGrants(ctx, scope.And(builder.In("status", "approved", "revoked")), status, page, pageSize)
}

func listGrants(ctx context.Context, cond builder.Cond, status string, page, pageSize int) ([]*Grant, int64, error) {
	switch status {
	case "":
	case "expired":
		// Expiry is derived. Filter before counting and paginating without rewriting the approval history.
		cond = cond.And(builder.In("status", "pending", "approved"), builder.Gt{"expires_unix": 0}, builder.Lte{"expires_unix": nowUTC().Unix()})
	case "pending", "approved", "rejected", "revoked":
		cond = cond.And(builder.Eq{"status": status})
	default:
		return nil, 0, util.ErrInvalidArgument
	}
	return listPolicyRows[Grant](ctx, cond, page, pageSize)
}

func ListGrants(ctx context.Context, account Account, limit int) ([]*Grant, error) {
	rows, _, err := ListGrantsPage(ctx, account, 1, limit)
	return rows, err
}

func ListChildGrants(ctx context.Context, enterpriseID int64, limit int) ([]*Grant, error) {
	rows, _, err := ListChildGrantsPage(ctx, enterpriseID, "", 1, limit)
	return rows, err
}

func ListChildGrantsPage(ctx context.Context, enterpriseID int64, status string, page, pageSize int) ([]*Grant, int64, error) {
	if enterpriseID <= 0 {
		return nil, 0, util.ErrInvalidArgument
	}
	return listGrants(ctx, builder.Eq{"enterprise_id": enterpriseID}.And(builder.Gt{"owner_id": 0}), status, page, pageSize)
}

// RemoveChildPolicies is called before detaching an organization. A later rejoin must
// not reactivate old approvals, limits or protected shares.
func RemoveChildPolicies(ctx context.Context, enterpriseID, orgID, actorID int64) error {
	a := Account{OwnerID: orgID, EnterpriseID: enterpriseID}
	if !a.isChild() || actorID <= 0 {
		return util.ErrInvalidArgument
	}
	const reason = "Organization left the enterprise"
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockPolicyScope(ctx, a); err != nil {
			return err
		}
		var grants []*Grant
		if err := db.GetEngine(ctx).Where(policyScope(a)).In("status", "pending", "approved").Find(&grants); err != nil {
			return err
		}
		for _, g := range grants {
			decision := util.Iif(g.Status == "approved", "revoked", "rejected")
			if err := reviewGrant(ctx, g, actorID, decision, reason); err != nil {
				return err
			}
		}
		policies, err := ListPolicies(ctx, a)
		if err != nil {
			return err
		}
		if len(policies) == 0 {
			return nil
		}
		if _, err := db.GetEngine(ctx).Where(policyScope(a)).Delete(new(Policy)); err != nil {
			return err
		}
		for _, p := range policies {
			if err := recordSnapshot(ctx, PolicyChange{
				OwnerID: orgID, EnterpriseID: enterpriseID, ActorID: actorID,
				Action: "policy.remove", Resource: p.Resource, Before: p.describe(), Reason: reason,
			}, snapshotRule, p.ID, nil); err != nil {
				return err
			}
		}
		return nil
	})
}
