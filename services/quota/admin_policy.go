// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"gitea.dev/models/db"
	quota_model "gitea.dev/models/quota"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
)

func (a *Admin) SetPolicy(ctx context.Context, resource string, opt api.SetQuotaPolicyOption) error {
	if opt.Plan != "" && strings.TrimSpace(opt.Plan) == "" {
		return util.NewInvalidArgumentErrorf("provide a template name or omit the plan")
	}
	policy := quota_model.Policy{
		OwnerID: a.account.OwnerID, EnterpriseID: a.account.EnterpriseID,
		Resource: resource, Mode: opt.Mode, Share: opt.Share, Plan: opt.Plan,
		LimitExact: opt.LimitExact, ShareExact: opt.ShareExact,
		Thresholds: opt.Thresholds, WebhookID: opt.WebhookID,
	}
	if opt.Limit != nil {
		policy.Limit = *opt.Limit
	} else if opt.LimitExact == "" && (opt.Mode == "hard" || opt.Mode == "soft" || opt.Mode == "notify") {
		return util.NewInvalidArgumentErrorf("specify an explicit limit for this mode")
	}
	return quota_model.SetPolicyOptions(ctx, a.adminID, policy, opt.Reason, opt.ItemLimit, opt.RetentionDays)
}

func expiry(t *time.Time) (int64, error) {
	if t == nil {
		return 0, nil
	}
	if t.Unix() <= time.Now().Unix() {
		return 0, util.NewInvalidArgumentErrorf("expiry must be in the future")
	}
	return t.Unix(), nil
}

func (a *Admin) AssignPlan(ctx context.Context, opt api.AssignQuotaPlanOption) error {
	if opt.Plan == nil || (*opt.Plan != "" && strings.TrimSpace(*opt.Plan) == "") || (*opt.Plan == "" && opt.ExpiresAt != nil) {
		return util.NewInvalidArgumentErrorf("provide a plan name, or an empty string without expiry to remove the assignment")
	}
	expires, err := expiry(opt.ExpiresAt)
	if err != nil {
		return err
	}
	return quota_model.AssignPlan(ctx, a.adminID, a.account, *opt.Plan, expires, opt.Reason)
}

func (a *Admin) checkGrantScope(allowSite bool) error {
	if a.account.OwnerID != 0 && a.account.EnterpriseID != 0 {
		return util.NewPermissionDeniedErrorf("child organization allowances are managed by the enterprise")
	}
	if !allowSite && a.account == (quota_model.Account{}) {
		return util.NewInvalidArgumentErrorf("select one owner or enterprise for a direct quota adjustment")
	}
	return nil
}

func (a *Admin) CreateGrant(ctx context.Context, opt api.CreateQuotaGrantOption) (*api.QuotaGrant, error) {
	if err := a.checkGrantScope(false); err != nil {
		return nil, err
	}
	if !opt.Direct {
		return nil, util.NewInvalidArgumentErrorf("site administrators must explicitly select a direct quota adjustment")
	}
	expires, err := expiry(opt.ExpiresAt)
	if err != nil {
		return nil, err
	}
	g, err := quota_model.CreateGrant(ctx, a.adminID, quota_model.Grant{
		OwnerID: a.account.OwnerID, EnterpriseID: a.account.EnterpriseID, Resource: opt.Resource,
		Amount: opt.Amount, AmountExact: opt.AmountExact, Exempt: opt.Exempt, ExpiresUnix: expires, Reason: opt.Reason,
	}, true)
	if err != nil {
		return nil, err
	}
	result := convertGrant(g)
	return &result, nil
}

func (a *Admin) ReviewGrant(ctx context.Context, id int64, opt api.ReviewQuotaGrantOption) error {
	if err := a.checkGrantScope(false); err != nil {
		return err
	}
	if opt.Decision != "revoked" {
		return util.NewPermissionDeniedErrorf("site administrators can only revoke direct quota adjustments")
	}
	return quota_model.RevokeDirectGrant(ctx, a.adminID, a.account, id, opt.Reason)
}

func (a *Admin) SetRunnerRate(ctx context.Context, opt api.SetQuotaRunnerRateOption) error {
	if a.account != (quota_model.Account{}) || opt.MultiplierMilli == nil || opt.Label != "" && strings.TrimSpace(opt.Label) == "" {
		return util.ErrInvalidArgument
	}
	return quota_model.SetRunnerRate(ctx, a.adminID, quota_model.RunnerRate{
		GroupID: opt.GroupID, Label: opt.Label, SelfHosted: opt.SelfHosted, MultiplierMilli: *opt.MultiplierMilli,
	}, opt.Reason)
}

func (a *Admin) DeleteRunnerRate(ctx context.Context, id int64, reason string) error {
	if a.account != (quota_model.Account{}) {
		return util.ErrInvalidArgument
	}
	return quota_model.DeleteRunnerRate(ctx, a.adminID, id, reason)
}

// ImportTrafficEvent records the operator separately from the transfer's original actor.
func (a *Admin) ImportTrafficEvent(ctx context.Context, event api.QuotaTrafficEvent) error {
	if a.account != (quota_model.Account{}) {
		return util.ErrInvalidArgument
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := ImportTrafficEvent(ctx, event); err != nil {
			return err
		}
		return quota_model.RecordPolicyChange(ctx, quota_model.PolicyChange{
			ActorID: a.adminID, OwnerID: event.OwnerID, Action: "traffic.import",
			After: event.RequestID, Reason: "Imported measured traffic from " + event.Source,
		})
	})
}

// ImportTraffic audits a stream as one operator action. Completed lines survive an interrupted batch.
func (a *Admin) ImportTraffic(ctx context.Context, r io.Reader) (int, error) {
	if a.account != (quota_model.Account{}) {
		return 0, util.ErrInvalidArgument
	}
	n, err := ImportTraffic(ctx, r)
	if n == 0 {
		return n, err
	}
	detail := fmt.Sprintf("processed=%d complete=%t", n, err == nil)
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return n, errors.Join(err, a.recordChange(auditCtx, quota_model.PolicyChange{
		Action: "traffic.import", After: detail, Reason: "Imported traffic log from CLI",
	}))
}
