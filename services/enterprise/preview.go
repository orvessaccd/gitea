// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"errors"
	"time"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	secret_model "gitea.dev/models/secret"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

// TransferPreview contains counts only. A transfer recipient may not have access to the source repositories.
type TransferPreview struct {
	OrgID, FromID, ToID                           int64
	Members, Repositories, Collaborators, Secrets int64
	StorageBytes                                  int64
	EnterpriseGrants                              int64
	ActionGrants, SharedWorkflows                 int64
	BecomesPrivate                                bool
	TargetOverQuota                               bool
	TargetQuotaResource                           string
	TargetPolicyBlocked                           bool
}

func PreviewTransfer(ctx context.Context, actor *user_model.User, orgID, toID int64) (*TransferPreview, error) {
	fromID, err := TransferSource(ctx, actor, orgID, toID)
	if err != nil {
		return nil, err
	}
	org, err := organization.GetOrgByID(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if !org.AsUser().IsOrganization() {
		return nil, util.ErrNotExist
	}
	p := &TransferPreview{
		OrgID: orgID, FromID: fromID, ToID: toID,
		BecomesPrivate: fromID != toID && org.Visibility.IsInternal(),
	}
	p.Members, err = db.GetEngine(ctx).Where("org_id = ?", orgID).Count(new(organization.OrgUser))
	if err != nil {
		return nil, err
	}
	var size struct{ Repositories, StorageBytes int64 }
	_, err = db.GetEngine(ctx).Table(new(repo_model.Repository)).
		Where("owner_id = ?", orgID).
		Select("COUNT(*) AS repositories, COALESCE(SUM(`size`), 0) AS storage_bytes").
		Get(&size)
	if err != nil {
		return nil, err
	}
	// The ledger also covers packages and attachments. On older installations
	// the first reconciliation may not have imported the repository sizes yet.
	storage, err := quota.GetUsage(ctx, quota.Account{OwnerID: orgID}, "storage_bytes", "")
	if err != nil {
		return nil, err
	}
	p.Repositories, p.StorageBytes = size.Repositories, max(size.StorageBytes, storage.Used)
	repos := builder.Select("id").From("repository").Where(builder.Eq{"owner_id": orgID})
	memberIDs := builder.Select("uid").From("org_user").Where(builder.Eq{"org_id": orgID})
	_, err = db.GetEngine(ctx).Table(new(repo_model.Collaboration)).
		Where(builder.In("repo_id", repos).And(builder.NotIn("user_id", memberIDs))).
		Select("COUNT(DISTINCT user_id)").Get(&p.Collaborators)
	if err != nil {
		return nil, err
	}
	p.Secrets, err = db.GetEngine(ctx).
		Where(builder.Eq{"owner_id": orgID}.Or(builder.In("repo_id", repos))).
		Count(new(secret_model.Secret))
	if err != nil {
		return nil, err
	}
	if fromID > 0 {
		p.EnterpriseGrants, err = db.GetEngine(ctx).Where("org_id = ? AND enterprise_id = ?", orgID, fromID).
			And("expires_unix = 0 OR expires_unix > ?", timeutil.TimeStampNow()).
			Count(new(enterprise_model.Grant))
		if err != nil {
			return nil, err
		}
		if err := p.previewActions(ctx); err != nil {
			return nil, err
		}
	}

	if toID > 0 {
		if err := p.previewTarget(ctx, actor); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *TransferPreview) previewActions(ctx context.Context) error {
	workflows := builder.Eq{"enterprise_id": p.FromID, "source_org_id": p.OrgID, "kind": enterprise_model.ActionWorkflow}
	var err error
	p.SharedWorkflows, err = db.GetEngine(ctx).Where(workflows).Count(new(enterprise_model.Action))
	if err != nil {
		return err
	}
	// RemoveOrgActions also revokes grants to other organizations for workflows hosted here.
	actions := builder.Select("id").From("enterprise_action").Where(builder.Eq{"enterprise_id": p.FromID})
	sources := builder.Select("id").From("enterprise_action").Where(workflows)
	p.ActionGrants, err = db.GetEngine(ctx).Where(builder.Or(
		builder.Eq{"org_id": p.OrgID}.And(builder.In("action_id", actions)),
		builder.In("action_id", sources),
	)).Count(new(enterprise_model.ActionGrant))
	if err != nil {
		return err
	}
	p.EnterpriseGrants += p.ActionGrants
	return nil
}

func (p *TransferPreview) previewTarget(ctx context.Context, actor *user_model.User) error {
	// Only destination managers may inspect the destination's policies and limits.
	if !user_model.DoerIsSiteAdminFullAccess(actor) {
		role, err := enterprise_model.GetRole(ctx, p.ToID, actor.ID)
		if err != nil {
			return err
		}
		if !enterprise_model.CanManage(role) || !enterprise_model.AllowEnterpriseRequest(ctx, p.ToID, actor.ID) {
			return nil
		}
	}
	if err := enterprise_model.CheckOrgTransfer(ctx, p.ToID, p.OrgID); err != nil {
		if !errors.Is(err, util.ErrPermissionDenied) {
			return err
		}
		p.TargetPolicyBlocked = true
	}
	resource, err := quota.PreviewTransferOwner(ctx, p.OrgID, p.FromID, p.ToID, time.Now())
	if errors.Is(err, quota.ErrSuspended) {
		return nil
	}
	if err != nil && !errors.Is(err, quota.ErrExceeded) {
		return err
	}
	p.TargetOverQuota = err != nil
	p.TargetQuotaResource = resource
	return nil
}
