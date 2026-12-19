// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"strconv"
	"time"

	"gitea.dev/models/db"
	quota_model "gitea.dev/models/quota"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
)

func optionalTime(unix int64) *time.Time {
	if unix == 0 {
		return nil
	}
	t := time.Unix(unix, 0).UTC()
	return &t
}

func exactAmount(value int64, exact string) string {
	if exact != "" {
		return exact
	}
	return strconv.FormatInt(value, 10)
}

// Storage byte-seconds can exceed both JavaScript's safe integer range and int64.
func storageAmount(resource string, value int64, exact string) string {
	if resource != "storage_byte_seconds" {
		return ""
	}
	return exactAmount(value, exact)
}

func (a *Admin) Usage(ctx context.Context, month string) (*api.QuotaUsageSummary, error) {
	if err := a.requireLedger(); err != nil {
		return nil, err
	}
	items, err := quota_model.Summary(ctx, a.account, month)
	if err != nil {
		return nil, err
	}
	result := &api.QuotaUsageSummary{
		OwnerID: a.account.OwnerID, EnterpriseID: a.account.EnterpriseID, Usage: make([]api.QuotaUsage, len(items)),
	}
	if len(items) == 0 {
		return result, nil
	}
	at := items[0].ResetAt.Add(-time.Second)
	if now := time.Now().UTC(); at.After(now) {
		at = now
	}
	plan, err := quota_model.ActivePlanAt(ctx, a.account, at)
	if err != nil {
		return nil, err
	}
	if plan != nil {
		result.Plan, result.PlanExpiresAt = plan.Plan, optionalTime(plan.ExpiresUnix)
	}
	limits, err := quota_model.ItemPoliciesAt(ctx, a.account, at)
	if err != nil {
		return nil, err
	}
	for i, u := range items {
		limit := limits[u.Resource]
		result.Usage[i] = api.QuotaUsage{
			Resource: u.Resource, Month: u.Month, Zone: u.Zone, Monthly: quota_model.IsMonthly(u.Resource), Mode: u.Mode,
			Used: u.Used, UsedExact: exactAmount(u.Used, u.UsedExact), RawUsed: u.RawUsed,
			Peak: u.Peak, Reserved: u.Reserved, Limit: u.Limit, Remaining: u.Remaining,
			SharedRemaining: u.SharedRemaining, Hard: u.Hard, SharedHard: u.SharedHard, PolicyVersion: u.PolicyVersion,
			LimitExact:           storageAmount(u.Resource, u.Limit, u.LimitExact),
			ReservedExact:        storageAmount(u.Resource, u.Reserved, u.ReservedExact),
			RemainingExact:       storageAmount(u.Resource, u.Remaining, u.RemainingExact),
			SharedRemainingExact: storageAmount(u.Resource, u.SharedRemaining, u.SharedRemainingExact),
			ItemLimit:            limit.ItemLimit, RetentionDays: limit.RetentionDays,
			PeriodStart: u.PeriodStart, ResetAt: u.ResetAt,
		}
		if !u.MeteredSince.IsZero() {
			result.Usage[i].MeteredSince = &u.MeteredSince
		}
	}
	return result, nil
}

func (a *Admin) Events(ctx context.Context, filter quota_model.EventFilter) ([]api.QuotaEvent, int64, error) {
	if err := a.requireLedger(); err != nil {
		return nil, 0, err
	}
	if min(filter.OwnerID, filter.RepoID, filter.ActorID, filter.RunnerID, filter.TaskID, filter.ObjectID, filter.MaxID) < 0 {
		return nil, 0, util.ErrInvalidArgument
	}
	filter.Account = a.account
	rows, total, err := quota_model.ListEvents(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	items := make([]api.QuotaEvent, len(rows))
	for i, e := range rows {
		items[i] = api.QuotaEvent{
			ID: e.ID, Key: e.Key, OwnerID: e.OwnerID, EnterpriseID: e.EnterpriseID, ParentOnly: e.ParentOnly,
			RepoID: e.RepoID, ActorID: e.ActorID, RunnerID: e.RunnerID, TaskID: e.TaskID,
			ObjectKind: e.ObjectKind, ObjectID: e.ObjectID, Attempt: e.Attempt, RunnerClass: e.RunnerClass,
			Resource: e.Resource, Source: e.Source, Month: e.Month, At: time.Unix(e.At, 0).UTC(), Start: optionalTime(e.Start),
			Amount: e.Amount, AmountExact: exactAmount(e.Amount, e.AmountExact), RawAmount: e.RawAmount,
			MultiplierMilli: e.MultiplierMilli, PolicyVersion: e.PolicyVersion,
		}
	}
	return items, total, nil
}

func (a *Admin) Policies(ctx context.Context, opts db.ListOptions) ([]api.QuotaPolicy, int64, error) {
	rows, total, err := quota_model.ListPoliciesPage(ctx, a.account, opts)
	if err != nil {
		return nil, 0, err
	}
	items := make([]api.QuotaPolicy, len(rows))
	for i, p := range rows {
		items[i] = api.QuotaPolicy{
			ID: p.ID, OwnerID: p.OwnerID, EnterpriseID: p.EnterpriseID, Plan: p.Plan, Resource: p.Resource,
			Mode: p.Mode, Limit: p.Limit, Share: p.Share, Thresholds: p.Thresholds, WebhookID: p.WebhookID,
			LimitExact: storageAmount(p.Resource, p.Limit, p.LimitExact),
			ShareExact: storageAmount(p.Resource, p.Share, p.ShareExact),
			ItemLimit:  p.ItemLimit, RetentionDays: p.RetentionDays,
			Revision: p.Revision, UpdatedAt: time.Unix(p.UpdatedUnix, 0).UTC(),
		}
	}
	return items, total, nil
}

func convertGrant(g *quota_model.Grant) api.QuotaGrant {
	return api.QuotaGrant{
		ID: g.ID, OwnerID: g.OwnerID, EnterpriseID: g.EnterpriseID, ActorID: g.ActorID, ReviewerID: g.ReviewerID,
		Resource: g.Resource, Amount: g.Amount, Exempt: g.Exempt, Status: g.Status, Reason: g.Reason, ReviewReason: g.ReviewReason,
		AmountExact: storageAmount(g.Resource, g.Amount, g.AmountExact),
		CreatedAt:   time.Unix(g.CreatedUnix, 0).UTC(), ExpiresAt: optionalTime(g.ExpiresUnix), ReviewedAt: optionalTime(g.ReviewedUnix),
	}
}

func (a *Admin) Grants(ctx context.Context, status string, opts db.ListOptions) ([]api.QuotaGrant, int64, error) {
	if err := a.checkGrantScope(true); err != nil {
		return nil, 0, err
	}
	switch status {
	case "", "approved", "revoked", "expired":
	default:
		return nil, 0, util.NewInvalidArgumentErrorf("filter direct adjustments by approved, revoked or expired")
	}
	rows, total, err := quota_model.ListDirectGrantsPage(ctx, a.account, status, opts.Page, opts.PageSize)
	if err != nil {
		return nil, 0, err
	}
	items := make([]api.QuotaGrant, len(rows))
	for i, g := range rows {
		items[i] = convertGrant(g)
	}
	return items, total, nil
}

func (a *Admin) Audit(ctx context.Context, opts db.ListOptions) ([]api.QuotaPolicyChange, int64, error) {
	rows, total, err := quota_model.ListPolicyChangesPage(ctx, a.account, opts.Page, opts.PageSize)
	if err != nil {
		return nil, 0, err
	}
	items := make([]api.QuotaPolicyChange, len(rows))
	for i, p := range rows {
		items[i] = api.QuotaPolicyChange{
			ID: p.ID, OwnerID: p.OwnerID, EnterpriseID: p.EnterpriseID, ActorID: p.ActorID,
			Action: p.Action, Resource: p.Resource, Before: p.Before, After: p.After,
			Reason: p.Reason, CreatedAt: time.Unix(p.CreatedUnix, 0).UTC(),
			EffectiveAt: time.Unix(util.IfZero(p.EffectiveUnix, p.CreatedUnix), 0).UTC(),
		}
	}
	return items, total, nil
}

func (a *Admin) RunnerRates(ctx context.Context, opts db.ListOptions) ([]api.QuotaRunnerRate, int64, error) {
	if a.account != (quota_model.Account{}) {
		return nil, 0, util.ErrInvalidArgument
	}
	rows, total, err := quota_model.ListRunnerRatesPage(ctx, opts)
	if err != nil {
		return nil, 0, err
	}
	items := make([]api.QuotaRunnerRate, len(rows))
	for i, r := range rows {
		items[i] = api.QuotaRunnerRate{
			ID: r.ID, GroupID: r.GroupID, Label: r.Label, SelfHosted: r.SelfHosted, MultiplierMilli: r.MultiplierMilli,
		}
	}
	return items, total, nil
}
