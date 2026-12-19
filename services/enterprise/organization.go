// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	"gitea.dev/models/quota"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/modules/validation"
	"gitea.dev/services/audit"
	org_service "gitea.dev/services/org"

	"xorm.io/builder"
)

func CreateOrganization(ctx context.Context, actor *user_model.User, enterpriseID int64, org *organization.Organization) error {
	if org == nil || org.ID != 0 || len(org.Name) > 40 || !validation.IsValidUsername(org.Name) || org.Visibility.String() == "" {
		return util.ErrInvalidArgument
	}
	if utf8.RuneCountInString(org.FullName) > 100 || utf8.RuneCountInString(org.Description) > 255 || utf8.RuneCountInString(org.Location) > 50 {
		return util.ErrInvalidArgument
	}
	if org.Website != "" && (len(org.Website) > 255 || !validation.IsValidURL(org.Website)) {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.website")
	}
	next := organization.Organization{
		Name:                      org.Name,
		FullName:                  strings.TrimSpace(org.FullName),
		Description:               org.Description,
		Location:                  org.Location,
		Website:                   org.Website,
		IsActive:                  true,
		Visibility:                org.Visibility,
		RepoAdminChangeTeamAccess: org.RepoAdminChangeTeamAccess,
	}
	if org.Visibility.IsInternal() {
		next.Visibility = structs.VisibleTypePrivate
	}
	err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockActive(ctx, enterpriseID); err != nil {
			return err
		}
		if err := authorizeEnterprise(ctx, actor, enterpriseID, false); err != nil {
			return err
		}
		if err := consume(ctx, enterpriseID, actor.ID, "organizations", 1); err != nil {
			return err
		}
		if err := organization.CreateOrganization(ctx, &next, actor); err != nil {
			return err
		}
		if err := db.Insert(ctx, &enterprise_model.Org{EnterpriseID: enterpriseID, OrgID: next.ID}); err != nil {
			return err
		}
		if org.Visibility.IsInternal() {
			if err := org_service.ChangeOrganizationVisibility(audit.WithDoer(ctx, actor), &next, structs.VisibleTypeInternal); err != nil {
				return err
			}
		}
		return enterprise_model.Log(ctx, enterpriseID, actor.ID, "org.create", fmt.Sprintf("org=%d visibility=%s", next.ID, next.Visibility.String()))
	})
	if err == nil {
		*org = next
	}
	return err
}

func parentID(ctx context.Context, orgID int64) (int64, error) {
	parent, err := enterprise_model.GetByOrgID(ctx, orgID)
	if errors.Is(err, util.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return parent.ID, nil
}

func checkParty(ctx context.Context, actor *user_model.User, orgID, enterpriseID int64, departing bool) error {
	if !activeUser(actor) {
		return util.ErrPermissionDenied
	}
	if user_model.DoerIsSiteAdminFullAccess(actor) {
		return nil
	}
	if enterpriseID > 0 && !enterprise_model.AllowEnterpriseRequest(ctx, enterpriseID, actor.ID) {
		return util.ErrPermissionDenied
	}
	if enterpriseID == 0 && !enterprise_model.AllowOrgRequest(ctx, orgID, actor.ID) {
		return util.ErrPermissionDenied
	}
	return checkTransferRole(ctx, actor, orgID, enterpriseID, departing)
}

func checkTransferRole(ctx context.Context, actor *user_model.User, orgID, enterpriseID int64, departing bool) error {
	if enterpriseID == 0 {
		ok, err := organization.IsOrganizationOwner(ctx, orgID, actor.ID)
		if err != nil {
			return err
		}
		if !ok {
			return util.ErrPermissionDenied
		}
		return nil
	}
	if departing {
		allowed, err := enterprise_model.AllowOrgDeparture(ctx, enterpriseID)
		if err != nil {
			return err
		}
		return authorizeEnterprise(ctx, actor, enterpriseID, !allowed)
	}
	return authorizeEnterprise(ctx, actor, enterpriseID, false)
}

func recheckRequester(ctx context.Context, t *enterprise_model.Transfer) error {
	requester, err := user_model.GetUserByID(ctx, t.RequestedBy)
	if err != nil {
		return err
	}
	if !activeUser(requester) {
		return util.ErrPermissionDenied
	}
	if requester.IsAdmin {
		return nil
	}
	if t.FromID > 0 {
		policy, err := enterprise_model.GetSecurityPolicy(ctx, t.FromID)
		if err != nil {
			return err
		}
		if policy.RequireSSO {
			if linked, err := enterprise_model.HasActiveIdentity(ctx, policy.LoginSourceID, requester.ID); err != nil {
				return err
			} else if !linked {
				return util.ErrPermissionDenied
			}
		}
	}
	return checkTransferRole(ctx, requester, t.OrgID, t.FromID, true)
}

// TransferSource permits source administrators and recipients of an actual pending offer.
func TransferSource(ctx context.Context, actor *user_model.User, orgID, toID int64) (int64, error) {
	if orgID <= 0 || toID < 0 {
		return 0, util.ErrInvalidArgument
	}
	fromID, err := parentID(ctx, orgID)
	if err != nil {
		return 0, err
	}
	if err := checkParty(ctx, actor, orgID, fromID, true); err != nil {
		if !errors.Is(err, util.ErrPermissionDenied) {
			return 0, err
		}
		if err := checkParty(ctx, actor, orgID, toID, false); err != nil {
			return 0, err
		}
		pending, err := db.Exist[enterprise_model.Transfer](ctx, builder.Eq{
			"from_id": fromID, "to_id": toID, "org_id": orgID, "status": enterprise_model.TransferPending,
		})
		if err != nil {
			return 0, err
		}
		if !pending {
			return 0, util.ErrNotExist
		}
	}
	if fromID == toID {
		return 0, util.ErrInvalidArgument
	}
	if toID > 0 {
		if _, err := enterprise_model.GetByID(ctx, toID); err != nil {
			return 0, err
		}
	}
	return fromID, nil
}

// Lock both parents in stable order before the organization so opposite moves cannot deadlock.
func lockTransfer(ctx context.Context, t *enterprise_model.Transfer, requireActive bool) (*organization.Organization, error) {
	if t.FromID < 0 || t.ToID < 0 || t.OrgID <= 0 || t.FromID == t.ToID {
		return nil, util.ErrInvalidArgument
	}
	for _, id := range []int64{min(t.FromID, t.ToID), max(t.FromID, t.ToID)} {
		if id == 0 {
			continue
		}
		e, err := enterprise_model.Lock(ctx, id)
		if err != nil {
			return nil, err
		}
		if requireActive && e.Suspended {
			return nil, util.ErrorWrapTranslatable(util.ErrPermissionDenied, "enterprise.core.suspended")
		}
	}
	user, err := lockedUser(ctx, t.OrgID)
	if err != nil {
		return nil, err
	}
	if !user.IsOrganization() {
		return nil, util.ErrNotExist
	}
	actual, err := parentID(ctx, t.OrgID)
	if err != nil {
		return nil, err
	}
	if actual != t.FromID {
		return nil, util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.changed")
	}
	return organization.OrgFromUser(user), nil
}

func auditTransfer(ctx context.Context, t *enterprise_model.Transfer, actorID int64) error {
	detail := fmt.Sprintf("transfer=%d org=%d from=%d to=%d", t.ID, t.OrgID, t.FromID, t.ToID)
	for _, id := range []int64{t.FromID, t.ToID} {
		if id > 0 {
			if err := enterprise_model.Log(ctx, id, actorID, "org.transfer."+t.Status, detail); err != nil {
				return err
			}
		}
	}
	return nil
}

func RequestTransfer(ctx context.Context, actor *user_model.User, orgID, toID int64, expectedFrom ...int64) (*enterprise_model.Transfer, error) {
	fromID, err := parentID(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if len(expectedFrom) != 0 && expectedFrom[0] != fromID {
		return nil, util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.changed")
	}
	return db.WithTx2(ctx, func(ctx context.Context) (*enterprise_model.Transfer, error) {
		t := &enterprise_model.Transfer{
			OrgID: orgID, FromID: fromID, ToID: toID, Status: enterprise_model.TransferPending,
			RequestKey: fmt.Sprintf("pending:%d", orgID),
		}
		if _, err := lockTransfer(ctx, t, true); err != nil {
			return nil, err
		}
		if err := checkParty(ctx, actor, orgID, fromID, true); err != nil {
			return nil, err
		}
		t.RequestedBy = actor.ID
		pending, err := db.Exist[enterprise_model.Transfer](ctx, builder.Eq{"request_key": t.RequestKey})
		if err != nil {
			return nil, err
		}
		if pending {
			return nil, util.ErrorWrapTranslatable(util.ErrAlreadyExist, "enterprise.core.pending")
		}
		if err := db.Insert(ctx, t); err != nil {
			return nil, err
		}
		return t, auditTransfer(ctx, t, actor.ID)
	})
}

func DecideTransfer(ctx context.Context, actor *user_model.User, transferID int64, accept bool) error {
	return resolveTransfer(ctx, actor, transferID, util.Iif(accept, enterprise_model.TransferAccepted, enterprise_model.TransferRejected))
}

func CancelTransfer(ctx context.Context, actor *user_model.User, transferID int64) error {
	return resolveTransfer(ctx, actor, transferID, enterprise_model.TransferCancelled)
}

func resolveTransfer(ctx context.Context, actor *user_model.User, transferID int64, status string) error {
	t, err := enterprise_model.GetTransfer(ctx, transferID)
	if err != nil {
		return err
	}
	if t.Status != enterprise_model.TransferPending {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.resolved")
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		org, err := lockTransfer(ctx, t, status == enterprise_model.TransferAccepted)
		if err != nil {
			return err
		}
		side := t.ToID
		if status == enterprise_model.TransferCancelled {
			side = t.FromID
		}
		if err := checkParty(ctx, actor, t.OrgID, side, false); err != nil {
			return err
		}
		t.Status, t.DecidedBy = status, actor.ID
		t.RequestKey = fmt.Sprintf("decision:%d", t.ID)
		n, err := db.GetEngine(ctx).ID(t.ID).Where("status = ?", enterprise_model.TransferPending).
			Cols("status", "decided_by", "request_key").Update(t)
		if err != nil {
			return err
		}
		if n != 1 {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.resolved")
		}
		if status == enterprise_model.TransferAccepted {
			if err := recheckRequester(ctx, t); err != nil {
				return err
			}
			if err := moveOrganization(audit.WithDoer(ctx, actor), org, t); err != nil {
				return err
			}
		}
		return auditTransfer(ctx, t, actor.ID)
	})
}

func moveOrganization(ctx context.Context, org *organization.Organization, t *enterprise_model.Transfer) error {
	if t.ToID > 0 {
		if err := enterprise_model.CheckOrgTransfer(ctx, t.ToID, t.OrgID); err != nil {
			return err
		}
	}
	// Regular writes lock the organization quota account before its shared pool.
	if err := quota.ReconcileOwner(ctx, t.OrgID); err != nil {
		return err
	}
	if err := quota.TransferOwner(ctx, t.OrgID, t.FromID, t.ToID, t.DecidedBy, time.Now()); err != nil {
		return err
	}
	if t.FromID > 0 {
		if org.Visibility.IsInternal() {
			if err := org_service.ChangeOrganizationVisibility(ctx, org, structs.VisibleTypePrivate); err != nil {
				return err
			}
		}
		for _, hook := range orgRemovalHooks {
			if err := hook(ctx, t.FromID, t.OrgID); err != nil {
				return err
			}
		}
		if err := quota.RemoveChildPolicies(ctx, t.FromID, t.OrgID, t.DecidedBy); err != nil {
			return err
		}
		if err := consume(ctx, t.FromID, t.DecidedBy, "organizations", -1); err != nil {
			return err
		}
		n, err := db.DeleteByBean(ctx, &enterprise_model.Org{OrgID: t.OrgID, EnterpriseID: t.FromID})
		if err != nil {
			return err
		}
		if n != 1 {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.changed")
		}
	}
	if t.ToID != 0 {
		if err := consume(ctx, t.ToID, t.DecidedBy, "organizations", 1); err != nil {
			return err
		}
		return db.Insert(ctx, &enterprise_model.Org{OrgID: t.OrgID, EnterpriseID: t.ToID})
	}
	return nil
}
