// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota_test

import (
	"math"
	"testing"
	"time"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	quota_model "gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	quota_service "gitea.dev/services/quota"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaAdminScope(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	actor := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	account := quota_model.Account{OwnerID: user.ID}
	for _, denied := range []*user_model.User{
		nil, user, {ID: 1, IsAdmin: true}, {ID: 1, IsActive: true, IsAdmin: true, ProhibitLogin: true},
	} {
		_, err := quota_service.NewAdmin(ctx, denied, account, false)
		require.ErrorIs(t, err, util.ErrPermissionDenied)
		_, err = quota_service.AdminHealth(ctx, denied)
		require.ErrorIs(t, err, util.ErrPermissionDenied)
	}
	_, err := quota_service.NewAdmin(ctx, actor, quota_model.Account{}, false)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	_, err = quota_service.NewAdmin(ctx, actor, account, true)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	_, err = quota_service.NewAdmin(ctx, actor, quota_model.Account{OwnerID: user.ID, EnterpriseID: 1}, false)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	site, err := quota_service.NewAdmin(ctx, actor, quota_model.Account{}, true)
	require.NoError(t, err)
	_, err = site.Usage(ctx, "")
	require.ErrorIs(t, err, util.ErrInvalidArgument)
}

func TestQuotaAdminLedger(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	actor := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	account := quota_model.Account{OwnerID: 2}
	admin, err := quota_service.NewAdmin(ctx, actor, account, false)
	require.NoError(t, err)
	at := time.Date(2025, 2, 10, 14, 0, 0, 0, time.UTC)
	const month, resource = "2025-02", "runner_seconds"
	add := func(amount int64) error {
		return quota_service.AdminAddUsage(ctx, actor, account, "task-42", resource, amount, at, "runner outage", account.OwnerID)
	}
	require.ErrorIs(t, add(-1), util.ErrInvalidArgument)
	require.ErrorIs(t, quota_service.AdminAddUsage(ctx, actor, account, "gauge", "git_bytes", 1, at, "backfill"), util.ErrInvalidArgument)
	require.NoError(t, add(120))
	require.NoError(t, add(120))
	require.ErrorIs(t, add(121), util.ErrAlreadyExist)
	require.ErrorIs(t, quota_service.AdminAddUsage(ctx, actor, account, "task-42", resource, 120, at, "drop consumer"), util.ErrAlreadyExist)
	filter := quota_model.EventFilter{Resource: resource, Month: month, Page: 1, PageSize: 50}
	events, total, err := admin.Events(ctx, filter)
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	require.Len(t, events, 1)
	event := events[0]
	assert.Equal(t, account.OwnerID, event.ActorID)
	assert.Equal(t, "120", event.AmountExact)
	assert.True(t, at.Equal(event.At))

	assertUsed := func(want string) {
		t.Helper()
		summary, err := admin.Usage(ctx, month)
		require.NoError(t, err)
		for _, row := range summary.Usage {
			if row.Resource == resource {
				assert.Equal(t, want, row.UsedExact)
				assert.True(t, row.Monthly)
				return
			}
		}
		t.Fatalf("missing usage for %s", resource)
	}
	require.NoError(t, quota_service.AdminRecalculate(ctx, actor, account, month, "verify imported events"))
	assertUsed("120")
	other := quota_model.Account{OwnerID: actor.ID}
	require.ErrorIs(t, quota_service.AdminReverseUsage(ctx, actor, other, event.ID, "wrong account"), util.ErrNotExist)
	for range 2 {
		require.NoError(t, quota_service.AdminReverseUsage(ctx, actor, account, event.ID, "incorrect duration"))
	}
	assertUsed("0")
	events, total, err = admin.Events(ctx, filter)
	require.NoError(t, err)
	assert.EqualValues(t, 2, total)
	require.Len(t, events, 2)
	assert.EqualValues(t, -120, events[0].Amount)
	assert.Equal(t, account.OwnerID, events[0].ActorID)
	assert.Equal(t, event, events[1])
	history, total, err := admin.Audit(ctx, db.ListOptions{Page: 1, PageSize: 50})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	require.Len(t, history, 3)
	assert.Equal(t, "usage.reverse", history[0].Action)
	assert.Equal(t, "usage.recalculate", history[1].Action)
	assert.Equal(t, "usage.add", history[2].Action)
	assert.Equal(t, "month=2025-02 runner_seconds=120", history[0].Before)
	assert.Contains(t, history[0].After, "runner_seconds=0")
	assert.Equal(t, at, history[0].EffectiveAt)
	assert.Equal(t, "month=2025-02 runner_seconds=120", history[1].Before)
	assert.Equal(t, history[1].Before, history[1].After)
	assert.Equal(t, history[1].CreatedAt, history[1].EffectiveAt)
	assert.Equal(t, "month=2025-02 runner_seconds=0", history[2].Before)
	assert.Contains(t, history[2].After, "runner_seconds=120")
	assert.Equal(t, at, history[2].EffectiveAt)
	assert.Contains(t, history[0].After, "consumer=2")
	assert.Contains(t, history[2].After, "consumer=2")
	for _, change := range history {
		assert.Equal(t, actor.ID, change.ActorID)
		assert.Equal(t, account.OwnerID, change.OwnerID)
		assert.NotEmpty(t, change.Reason)
	}
	health, err := quota_service.AdminHealth(ctx, actor)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, health.LastEventUnix, at.Unix())

	require.NoError(t, quota_model.Record(ctx, quota_model.Event{
		Key: "task:1002", Resource: resource, Amount: 45, OwnerID: account.OwnerID, TaskID: 1002,
		ObjectKind: "task", ObjectID: 1002, Attempt: 2, RunnerClass: "self", At: at,
	}))
	filter.ObjectID = 1002
	_, _, err = admin.Events(ctx, filter)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	filter.ObjectKind = "task"
	events, _, err = admin.Events(ctx, filter)
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, "task", events[0].ObjectKind)
	assert.EqualValues(t, 1002, events[0].ObjectID)
	assert.EqualValues(t, 2, events[0].Attempt)
	assert.Equal(t, "self", events[0].RunnerClass)
}

func TestQuotaAdminUsageAttribution(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	operator := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	pool := &enterprise_model.Enterprise{Slug: "usage-attribution", Name: "Usage attribution", TimeZone: "UTC"}
	require.NoError(t, db.Insert(ctx, pool))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Member{EnterpriseID: pool.ID, UserID: 2, Role: enterprise_model.RoleMember}))
	for _, account := range []quota_model.Account{{OwnerID: 2}, {OwnerID: 3}, {EnterpriseID: pool.ID}} {
		admin, err := quota_service.NewAdmin(ctx, operator, account, false)
		require.NoError(t, err)
		usage := api.AddQuotaEventOption{
			Key: "attribution", ActorID: operator.ID, Resource: "runner_seconds", Amount: 45,
			At: time.Date(2025, 4, 20, 12, 0, 0, 0, time.UTC), Reason: "recover report",
		}
		require.ErrorIs(t, admin.AddUsage(ctx, usage), util.ErrInvalidArgument)
		usage.ActorID = -1
		require.ErrorIs(t, admin.AddUsage(ctx, usage), util.ErrInvalidArgument)
		usage.ActorID = 2
		require.NoError(t, admin.AddUsage(ctx, usage))
		usage.Key, usage.ActorID = "unknown", 0
		require.NoError(t, admin.AddUsage(ctx, usage))
		events, _, err := admin.Events(ctx, quota_model.EventFilter{Resource: usage.Resource})
		require.NoError(t, err)
		require.Len(t, events, 2)
		assert.Zero(t, events[0].ActorID)
		assert.EqualValues(t, 2, events[1].ActorID)
	}
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: pool.ID, OrgID: 3}))
	child, err := quota_service.NewAdmin(ctx, operator, quota_model.Account{OwnerID: 3, EnterpriseID: pool.ID}, false)
	require.NoError(t, err)
	childRule := api.SetQuotaPolicyOption{
		Mode: "hard", LimitExact: "13392000000000000000", ShareExact: "10000000000000000000", Reason: "protect child share",
	}
	require.NoError(t, child.SetPolicy(ctx, "storage_byte_seconds", childRule))
	policies, _, err := child.Policies(ctx, db.ListOptions{Page: 1, PageSize: 10})
	require.NoError(t, err)
	require.Len(t, policies, 1)
	assert.Equal(t, childRule.ShareExact, policies[0].ShareExact)
}

func TestQuotaAdminPolicy(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	actor := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	account := quota_model.Account{OwnerID: 2}
	admin, err := quota_service.NewAdmin(ctx, actor, account, false)
	require.NoError(t, err)
	site, err := quota_service.NewAdmin(ctx, actor, quota_model.Account{}, true)
	require.NoError(t, err)
	const resource = "runner_seconds"
	policy := api.SetQuotaPolicyOption{Mode: "hard", Reason: "explicit zero"}
	require.ErrorIs(t, admin.SetPolicy(ctx, resource, policy), util.ErrInvalidArgument)
	policy.Limit = new(int64)
	require.NoError(t, admin.SetPolicy(ctx, resource, policy))
	policy.Plan = "  "
	require.ErrorIs(t, site.SetPolicy(ctx, resource, policy), util.ErrInvalidArgument)
	policy.Plan = "trial"
	require.NoError(t, site.SetPolicy(ctx, resource, policy))
	require.NoError(t, site.SetPolicy(ctx, "git_bytes", policy))
	rules, count, err := site.Policies(ctx, db.ListOptions{Page: 2, PageSize: 1})
	require.NoError(t, err)
	require.Len(t, rules, 1)
	assert.EqualValues(t, 2, count)
	assert.Equal(t, resource, rules[0].Resource)
	plan := api.AssignQuotaPlanOption{Reason: "trial enrollment"}
	require.ErrorIs(t, admin.AssignPlan(ctx, plan), util.ErrInvalidArgument)
	plan.Plan = &policy.Plan
	require.NoError(t, admin.AssignPlan(ctx, plan))
	summary, err := admin.Usage(ctx, "")
	require.NoError(t, err)
	assert.Equal(t, policy.Plan, summary.Plan)
	require.NotEmpty(t, summary.Usage)
	summary, err = admin.Usage(ctx, summary.Usage[0].Month)
	require.NoError(t, err)
	assert.Equal(t, policy.Plan, summary.Plan)
	history, err := admin.Usage(ctx, "2025-01")
	require.NoError(t, err)
	assert.Empty(t, history.Plan)
	plan.Plan = new(string)
	require.NoError(t, admin.AssignPlan(ctx, plan))
	grant := api.CreateQuotaGrantOption{Resource: resource, Amount: 60, Reason: "release build"}
	_, err = admin.CreateGrant(ctx, grant)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	grant.Direct = true
	direct, err := admin.CreateGrant(ctx, grant)
	require.NoError(t, err)
	assert.Equal(t, "approved", direct.Status)
	assert.Equal(t, actor.ID, direct.ReviewerID)
	page := db.ListOptions{Page: 1, PageSize: 1}
	// Existing requests must not appear as direct adjustments or become revocable.
	legacy := &quota_model.Grant{
		OwnerID: account.OwnerID, ActorID: account.OwnerID, Resource: resource,
		Status: "pending", Amount: 10, Reason: "prior request",
	}
	require.NoError(t, db.Insert(ctx, legacy))
	revoke := api.ReviewQuotaGrantOption{Decision: "revoked", Reason: "release complete"}
	for _, decision := range []string{"approved", "rejected"} {
		require.ErrorIs(t, admin.ReviewGrant(ctx, legacy.ID, api.ReviewQuotaGrantOption{Decision: decision, Reason: "old request"}), util.ErrPermissionDenied)
	}
	require.Error(t, admin.ReviewGrant(ctx, legacy.ID, revoke))
	unchanged, err := quota_model.GetGrant(ctx, legacy.ID)
	require.NoError(t, err)
	assert.Equal(t, "pending", unchanged.Status)
	require.NoError(t, admin.ReviewGrant(ctx, direct.ID, revoke))
	require.Error(t, admin.ReviewGrant(ctx, direct.ID, revoke))
	rows, total, err := admin.Grants(ctx, "", page)
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	require.Len(t, rows, 1)
	assert.Equal(t, direct.ID, rows[0].ID)
	assert.Equal(t, "revoked", rows[0].Status)
	rows, total, err = site.Grants(ctx, "approved", page)
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, rows)
}

func TestQuotaAdminGrantScope(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	operator := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	pool := &enterprise_model.Enterprise{Slug: "grant-scope", Name: "Grant scope", TimeZone: "UTC"}
	require.NoError(t, db.Insert(ctx, pool))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: pool.ID, OrgID: 3}))
	child, err := quota_service.NewAdmin(ctx, operator, quota_model.Account{OwnerID: 3, EnterpriseID: pool.ID}, false)
	require.NoError(t, err)
	enterprise, err := quota_service.NewAdmin(ctx, operator, quota_model.Account{EnterpriseID: pool.ID}, false)
	require.NoError(t, err)
	site, err := quota_service.NewAdmin(ctx, operator, quota_model.Account{}, true)
	require.NoError(t, err)
	adjustment := api.CreateQuotaGrantOption{Resource: "runner_seconds", Amount: 120, Reason: "release quota"}
	_, err = enterprise.CreateGrant(ctx, adjustment)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	adjustment.Direct = true
	_, err = child.CreateGrant(ctx, adjustment)
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	direct, err := enterprise.CreateGrant(ctx, adjustment)
	require.NoError(t, err)
	page := db.ListOptions{Page: 1, PageSize: 1}
	_, _, err = child.Grants(ctx, "", page)
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	for _, status := range []string{"pending", "approved", "rejected", "revoked"} {
		request := &quota_model.Grant{
			OwnerID: 3, EnterpriseID: pool.ID, ActorID: 2, Resource: adjustment.Resource,
			Status: status, Amount: 60, Reason: "organization request",
		}
		require.NoError(t, db.Insert(ctx, request))
		for _, decision := range []string{"approved", "rejected", "revoked"} {
			review := api.ReviewQuotaGrantOption{Decision: decision, Reason: "site administrator"}
			require.ErrorIs(t, child.ReviewGrant(ctx, request.ID, review), util.ErrPermissionDenied)
		}
	}
	for _, status := range []string{"pending", "rejected"} {
		_, _, err := site.Grants(ctx, status, page)
		require.ErrorIs(t, err, util.ErrInvalidArgument)
	}
	rows, total, err := site.Grants(ctx, "", page)
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	require.Len(t, rows, 1)
	assert.Equal(t, direct.ID, rows[0].ID)
	revoke := api.ReviewQuotaGrantOption{Decision: "revoked", Reason: "release complete"}
	require.NoError(t, enterprise.ReviewGrant(ctx, direct.ID, revoke))
	expired := &quota_model.Grant{
		EnterpriseID: pool.ID, ActorID: operator.ID, ReviewerID: operator.ID, Status: "approved",
		Resource: adjustment.Resource, Amount: 10, ExpiresUnix: time.Now().Add(-time.Hour).Unix(), Reason: "expired",
	}
	require.NoError(t, db.Insert(ctx, expired))
	require.Error(t, enterprise.ReviewGrant(ctx, expired.ID, revoke))
	rows, total, err = enterprise.Grants(ctx, "expired", page)
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	require.Len(t, rows, 1)
	assert.Equal(t, expired.ID, rows[0].ID)
}

func TestQuotaAdminExactStorage(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	operator := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	account := quota_model.Account{OwnerID: 2}
	admin, err := quota_service.NewAdmin(ctx, operator, account, false)
	require.NoError(t, err)
	const resource, large = "storage_byte_seconds", "13392000000000000000"
	page := db.ListOptions{Page: 1, PageSize: 10}
	policy := api.SetQuotaPolicyOption{Mode: "hard", LimitExact: large, Reason: "5 TB for 744 hours"}
	require.ErrorIs(t, admin.SetPolicy(ctx, "git_bytes", policy), util.ErrInvalidArgument)
	require.NoError(t, admin.SetPolicy(ctx, resource, policy))
	rows, _, err := admin.Policies(ctx, page)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, int64(math.MaxInt64), rows[0].Limit)
	assert.Equal(t, large, rows[0].LimitExact)
	direct, err := admin.CreateGrant(ctx, api.CreateQuotaGrantOption{
		Resource: resource, AmountExact: large, Direct: true, Reason: "storage increase",
	})
	require.NoError(t, err)
	grants, _, err := admin.Grants(ctx, "approved", page)
	require.NoError(t, err)
	require.Len(t, grants, 1)
	assert.Equal(t, direct.ID, grants[0].ID)
	assert.Equal(t, large, grants[0].AmountExact)
	assert.Equal(t, operator.ID, grants[0].ActorID)
	assert.Equal(t, operator.ID, grants[0].ReviewerID)

	at := time.Now().UTC().Truncate(time.Second)
	add := func(exact string) error {
		return quota_service.AdminAddUsageExact(ctx, operator, account, "storage-1", resource, 1, exact, at, "historical storage", account.OwnerID)
	}
	for _, bad := range []string{"1.5", "-12", "0", "1e20"} {
		require.ErrorIs(t, add(bad), util.ErrInvalidArgument)
	}
	require.NoError(t, add(large))
	require.NoError(t, add("0"+large))
	require.ErrorIs(t, add("13392000000000000001"), util.ErrAlreadyExist)
	entries, _, err := admin.Events(ctx, quota_model.EventFilter{Resource: resource, Source: "manual"})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, large, entries[0].AmountExact)
	summary, err := admin.Usage(ctx, entries[0].Month)
	require.NoError(t, err)
	var usage api.QuotaUsage
	for _, row := range summary.Usage {
		if row.Resource == resource {
			usage = row
		}
	}
	assert.Equal(t, "hard", usage.Mode)
	assert.Equal(t, "26784000000000000000", usage.LimitExact)
	assert.Equal(t, large, usage.UsedExact)
	assert.Equal(t, large, usage.RemainingExact)
	assert.Equal(t, "0", usage.ReservedExact)
	history, _, err := admin.Audit(ctx, page)
	require.NoError(t, err)
	require.NotEmpty(t, history)
	assert.Contains(t, history[0].Before, "storage_byte_seconds=0")
	assert.Contains(t, history[0].After, resource+"="+large)
	assert.Equal(t, at, history[0].EffectiveAt)
	adjustment, err := admin.CreateGrant(ctx, api.CreateQuotaGrantOption{
		Resource: resource, Amount: 1, AmountExact: "-" + large, Direct: true, Reason: "reduce allowance",
	})
	require.NoError(t, err)
	assert.Equal(t, "-"+large, adjustment.AmountExact)
	require.NoError(t, admin.ReverseUsage(ctx, entries[0].ID, "correct storage amount"))
	history, _, err = admin.Audit(ctx, page)
	require.NoError(t, err)
	require.NotEmpty(t, history)
	assert.Contains(t, history[0].Before, resource+"="+large)
	assert.Contains(t, history[0].After, "storage_byte_seconds=0")
}

func TestQuotaAdminItemLimits(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	operator := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	admin, err := quota_service.NewAdmin(ctx, operator, quota_model.Account{OwnerID: 2}, false)
	require.NoError(t, err)
	policy := api.SetQuotaPolicyOption{
		Mode: "unlimited", ItemLimit: new(int64(4096)), RetentionDays: new(int64(7)), Reason: "CI artifacts",
	}
	require.ErrorIs(t, admin.SetPolicy(ctx, "runner_seconds", policy), util.ErrInvalidArgument)
	require.ErrorIs(t, admin.SetPolicy(ctx, "log_bytes", policy), util.ErrInvalidArgument)
	require.NoError(t, admin.SetPolicy(ctx, "artifact_bytes", policy))
	check := func(wantSize, wantDays int64) {
		t.Helper()
		rows, _, err := admin.Policies(ctx, db.ListOptions{Page: 1, PageSize: 10})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, wantSize, rows[0].ItemLimit)
		assert.Equal(t, wantDays, rows[0].RetentionDays)
	}
	check(4096, 7)
	for _, month := range []string{"", "2025-01"} {
		summary, err := admin.Usage(ctx, month)
		require.NoError(t, err)
		for _, row := range summary.Usage {
			if row.Resource != "artifact_bytes" {
				continue
			}
			if month == "" {
				assert.EqualValues(t, 4096, row.ItemLimit)
				assert.EqualValues(t, 7, row.RetentionDays)
			} else {
				assert.Zero(t, row.ItemLimit)
				assert.Zero(t, row.RetentionDays)
			}
		}
	}
	policy.Mode, policy.ItemLimit, policy.RetentionDays = "track", nil, nil
	require.NoError(t, admin.SetPolicy(ctx, "artifact_bytes", policy))
	check(4096, 7)
	policy.ItemLimit = new(int64)
	require.NoError(t, admin.SetPolicy(ctx, "artifact_bytes", policy))
	check(0, 7)
	policy.RetentionDays = new(int64(-1))
	require.ErrorIs(t, admin.SetPolicy(ctx, "artifact_bytes", policy), util.ErrInvalidArgument)
	check(0, 7)
	policy.RetentionDays = new(int64)
	require.NoError(t, admin.SetPolicy(ctx, "artifact_bytes", policy))
	check(0, 0)
}

func TestQuotaAdminSiteOperations(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	actor := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	admin, err := quota_service.NewAdmin(ctx, actor, quota_model.Account{OwnerID: 2}, false)
	require.NoError(t, err)
	site, err := quota_service.NewAdmin(ctx, actor, quota_model.Account{}, true)
	require.NoError(t, err)
	rate := api.SetQuotaRunnerRateOption{Label: "self", SelfHosted: true, Reason: "track only"}
	require.ErrorIs(t, site.SetRunnerRate(ctx, rate), util.ErrInvalidArgument)
	rate.MultiplierMilli = new(int64)
	require.ErrorIs(t, admin.SetRunnerRate(ctx, rate), util.ErrInvalidArgument)
	require.NoError(t, site.SetRunnerRate(ctx, rate))
	rate.Label = "linux"
	require.NoError(t, site.SetRunnerRate(ctx, rate))
	rates, count, err := site.RunnerRates(ctx, db.ListOptions{Page: 2, PageSize: 1})
	require.NoError(t, err)
	require.Len(t, rates, 1)
	assert.EqualValues(t, 2, count)
	assert.Equal(t, "self", rates[0].Label)
	assert.Zero(t, rates[0].MultiplierMilli)
	require.NoError(t, site.DeleteRunnerRate(ctx, rates[0].ID, "restore defaults"))
	transfer := api.QuotaTrafficEvent{
		RequestID: "gateway:42", OwnerID: 2, ActorID: 4, Source: "gateway",
		At: time.Date(2025, 3, 8, 12, 0, 0, 0, time.UTC), DownloadBytes: 1024,
	}
	require.ErrorIs(t, admin.ImportTrafficEvent(ctx, transfer), util.ErrInvalidArgument)
	require.NoError(t, site.ImportTrafficEvent(ctx, transfer))
	entries, _, err := admin.Events(ctx, quota_model.EventFilter{Resource: "download_bytes"})
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, transfer.ActorID, entries[0].ActorID)
	history, _, err := admin.Audit(ctx, db.ListOptions{Page: 1, PageSize: 50})
	require.NoError(t, err)
	require.Len(t, history, 1)
	assert.Equal(t, "traffic.import", history[0].Action)
	assert.Equal(t, actor.ID, history[0].ActorID)
	assert.Equal(t, transfer.RequestID, history[0].After)
}
