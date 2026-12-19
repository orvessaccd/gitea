// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"testing"
	"time"

	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	"gitea.dev/services/enterprise"
	user_service "gitea.dev/services/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseLifecycle(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	member := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
	e := &enterprise_model.Enterprise{Slug: "Acme", Name: "研发中心"}
	require.ErrorIs(t, enterprise.Create(ctx, owner, e), util.ErrPermissionDenied)
	cfg := &enterprise_model.SiteConfig{AllowUserCreation: true, MaxPerUser: 1}
	require.NoError(t, enterprise.SetSiteConfig(ctx, admin, cfg))
	require.NoError(t, enterprise.Create(ctx, owner, e))
	require.Positive(t, e.ID)
	assert.Equal(t, "acme", e.Slug)
	require.ErrorIs(t, enterprise.Create(ctx, owner, &enterprise_model.Enterprise{Slug: "extra", Name: "Extra"}), util.ErrPermissionDenied)
	require.ErrorIs(t, enterprise.Create(ctx, admin, &enterprise_model.Enterprise{Slug: "ACME", Name: "Acme"}), util.ErrAlreadyExist)
	require.ErrorIs(t, enterprise.Create(ctx, admin, &enterprise_model.Enterprise{Slug: "New", Name: "New"}), util.ErrInvalidArgument)
	e.Name, e.TimeZone, e.Website = "平台", "Asia/Shanghai", "https://example.org"
	require.NoError(t, enterprise.Update(ctx, owner, e))
	stored, err := enterprise_model.GetByID(ctx, e.ID)
	require.NoError(t, err)
	assert.Equal(t, "Asia/Shanghai", stored.TimeZone)
	assert.Equal(t, "平台", stored.Name)

	require.ErrorIs(t, enterprise.SetSuspended(ctx, owner, e.ID, true), util.ErrPermissionDenied)
	require.NoError(t, enterprise.SetSuspended(ctx, admin, e.ID, true))
	require.ErrorIs(t, enterprise.AddMember(ctx, owner, e.ID, member.ID, enterprise_model.RoleMember), util.ErrPermissionDenied)
	require.NoError(t, enterprise.SetSuspended(ctx, admin, e.ID, false))
	require.NoError(t, enterprise.AddMember(ctx, owner, e.ID, member.ID, enterprise_model.RoleMember))
	require.ErrorIs(t, enterprise.AddMember(ctx, owner, e.ID, member.ID, enterprise_model.RoleMember), util.ErrAlreadyExist)
	require.ErrorIs(t, enterprise.ChangeRole(ctx, member, e.ID, member.ID, enterprise_model.RoleAdmin), util.ErrPermissionDenied)
	require.Error(t, enterprise.RemoveMember(ctx, owner, e.ID, owner.ID))
	require.Error(t, enterprise.ChangeRole(ctx, owner, e.ID, owner.ID, enterprise_model.RoleAdmin))
	copyOwner := *owner
	require.ErrorIs(t, user_service.UpdateUser(ctx, &copyOwner, &user_service.UpdateOptions{IsActive: optional.Some(false)}), util.ErrInvalidArgument)
	assert.True(t, unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: owner.ID}).IsActive)
	require.NoError(t, enterprise.TransferOwnership(ctx, owner, e.ID, member.ID))
	require.ErrorIs(t, enterprise.Dissolve(ctx, owner, e.ID), util.ErrPermissionDenied)
	require.NoError(t, enterprise.RemoveMember(ctx, member, e.ID, owner.ID))
	checkEnterpriseUsage(t, e.ID, "seats", 1)
	require.NoError(t, enterprise.Dissolve(ctx, member, e.ID))
	_, err = enterprise_model.GetByID(ctx, e.ID)
	require.ErrorIs(t, err, util.ErrNotExist)
	usage, err := quota.GetUsage(ctx, quota.Account{OwnerID: owner.ID}, "enterprises", "")
	require.NoError(t, err)
	assert.Zero(t, usage.Used)
}

func TestEnterpriseTimeZoneChangeInQuietMonth(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	ent := &enterprise_model.Enterprise{Slug: "timezone", Name: "Time zone", TimeZone: "UTC"}
	defer timeutil.MockSet(time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC))()
	require.NoError(t, enterprise.Create(ctx, admin, ent))

	// At the time of the change it is already March in Shanghai.
	defer timeutil.MockSet(time.Date(2026, 2, 28, 18, 0, 0, 0, time.UTC))()
	ent.TimeZone = "Asia/Shanghai"
	require.NoError(t, enterprise.Update(ctx, admin, ent))
	account := quota.Account{EnterpriseID: ent.ID}
	current, err := quota.GetUsage(ctx, account, "runner_seconds", "")
	require.NoError(t, err)
	assert.Equal(t, "2026-02", current.Month)
	assert.Equal(t, "UTC", current.Zone)
	assert.Equal(t, time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), current.ResetAt.UTC())

	defer timeutil.MockSet(current.ResetAt)()
	next, err := quota.GetUsage(ctx, account, "runner_seconds", "")
	require.NoError(t, err)
	assert.Equal(t, "2026-03", next.Month)
	assert.Equal(t, ent.TimeZone, next.Zone)
	assert.True(t, current.ResetAt.Equal(next.PeriodStart))
}

func checkEnterpriseUsage(t *testing.T, id int64, resource string, want int64) {
	t.Helper()
	usage, err := quota.GetUsage(t.Context(), quota.Account{EnterpriseID: id}, resource, "")
	require.NoError(t, err)
	assert.Equal(t, want, usage.Used)
}

func TestEnterpriseOrgTransfers(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	recipient := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
	require.NoError(t, enterprise.SetSiteConfig(ctx, admin, &enterprise_model.SiteConfig{AllowUserCreation: true, MaxPerUser: -1}))
	src := &enterprise_model.Enterprise{Slug: "alpha", Name: "Alpha"}
	dst := &enterprise_model.Enterprise{Slug: "beta", Name: "Beta"}
	require.NoError(t, enterprise.Create(ctx, owner, src))
	require.NoError(t, enterprise.Create(ctx, recipient, dst))
	org := &organization.Organization{Name: "CoreProject", Visibility: structs.VisibleTypeInternal}
	require.NoError(t, enterprise.CreateOrganization(ctx, owner, src.ID, org))
	require.Error(t, enterprise.CreateOrganization(ctx, recipient, dst.ID, &organization.Organization{Name: "coreproject"}))
	checkEnterpriseUsage(t, src.ID, "organizations", 1)
	checkEnterpriseUsage(t, dst.ID, "organizations", 0)
	require.Error(t, enterprise.Dissolve(ctx, owner, src.ID))
	require.Error(t, enterprise_model.CheckAccountDeletion(ctx, org.ID))
	_, err := enterprise.RequestTransfer(ctx, recipient, org.ID, dst.ID)
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	_, err = enterprise.RequestTransfer(ctx, owner, org.ID, dst.ID, 0)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	first, err := enterprise.RequestTransfer(ctx, owner, org.ID, dst.ID)
	require.NoError(t, err)
	_, err = enterprise.RequestTransfer(ctx, owner, org.ID, 0)
	require.ErrorIs(t, err, util.ErrAlreadyExist)
	require.ErrorIs(t, enterprise.DecideTransfer(ctx, owner, first.ID, true), util.ErrPermissionDenied)
	require.NoError(t, enterprise.DecideTransfer(ctx, recipient, first.ID, false))
	tr, err := enterprise.RequestTransfer(ctx, owner, org.ID, dst.ID)
	require.NoError(t, err)
	limit := quota.Policy{EnterpriseID: dst.ID, Resource: "organizations", Mode: "hard", Limit: 0}
	require.NoError(t, quota.SetPolicy(ctx, admin.ID, limit, "freeze incoming transfers"))
	require.ErrorIs(t, enterprise.DecideTransfer(ctx, recipient, tr.ID, true), quota.ErrExceeded)
	pending, err := enterprise_model.GetTransfer(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, enterprise_model.TransferPending, pending.Status)
	checkEnterpriseUsage(t, src.ID, "organizations", 1)
	checkEnterpriseUsage(t, dst.ID, "organizations", 0)
	limit.Limit = 1
	require.NoError(t, quota.SetPolicy(ctx, admin.ID, limit, "allow one organization"))
	require.NoError(t, enterprise.DecideTransfer(ctx, recipient, tr.ID, true))
	require.Error(t, enterprise.DecideTransfer(ctx, recipient, tr.ID, true))
	current, err := enterprise_model.GetByOrgID(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, dst.ID, current.ID)
	org, err = organization.GetOrgByID(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, structs.VisibleTypePrivate, org.Visibility)
	checkEnterpriseUsage(t, src.ID, "organizations", 0)
	checkEnterpriseUsage(t, dst.ID, "organizations", 1)
	outgoing, err := enterprise.RequestTransfer(ctx, recipient, org.ID, 0)
	require.NoError(t, err)
	require.NoError(t, enterprise.DecideTransfer(ctx, owner, outgoing.ID, true))
	_, err = enterprise_model.GetByOrgID(ctx, org.ID)
	require.ErrorIs(t, err, util.ErrNotExist)
	checkEnterpriseUsage(t, dst.ID, "organizations", 0)
	require.NoError(t, enterprise.Dissolve(ctx, recipient, dst.ID))
	incoming, err := enterprise.RequestTransfer(ctx, owner, org.ID, src.ID)
	require.NoError(t, err)
	require.NoError(t, enterprise.CancelTransfer(ctx, owner, incoming.ID))
	require.NoError(t, enterprise.Dissolve(ctx, owner, src.ID))
	unittest.AssertExistsAndLoadBean(t, &organization.Organization{ID: org.ID})
}
