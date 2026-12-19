// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"testing"
	"time"

	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/reqctx"
	"gitea.dev/modules/util"
	"gitea.dev/services/auth/source/oauth2"
	"gitea.dev/services/enterprise"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func securityFixture(t *testing.T) (*enterprise_model.Enterprise, *user_model.User, *user_model.User) {
	t.Helper()
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	manager := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	member := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
	e := &enterprise_model.Enterprise{Slug: "managed", Name: "Managed", CreatorID: manager.ID}
	require.NoError(t, db.Insert(ctx, e))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Member{EnterpriseID: e.ID, UserID: manager.ID, Role: enterprise_model.RoleSecurity}))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Member{EnterpriseID: e.ID, UserID: member.ID, Role: enterprise_model.RoleMember}))
	return e, manager, member
}

func securitySession(t *testing.T, login enterprise_model.RequestIdentity) reqctx.RequestContext {
	t.Helper()
	ctx := reqctx.NewRequestContextForTest(t)
	enterprise_model.SetRequestIP(ctx, "192.0.2.2")
	enterprise_model.SetRequestIdentity(ctx, login)
	return ctx
}

func TestEnterpriseSecurityPolicyChanges(t *testing.T) {
	e, manager, member := securityFixture(t)
	login := enterprise_model.RequestIdentity{UserID: manager.ID, Session: true, SignedAtUnix: time.Now().Unix() - 60}
	ctx := securitySession(t, login)
	settings := &enterprise_model.SecurityPolicy{EnterpriseID: e.ID}
	require.ErrorIs(t, enterprise.UpdateSecurityPolicy(ctx, member, settings), util.ErrPermissionDenied)
	settings.AllowedNetworks = "invalid"
	require.ErrorIs(t, enterprise.UpdateSecurityPolicy(ctx, manager, settings), enterprise.ErrInvalidNetworks)
	settings.AllowedNetworks = "203.0.113.0/24"
	require.ErrorIs(t, enterprise.UpdateSecurityPolicy(ctx, manager, settings), enterprise.ErrSecurityLockout)
	settings.AllowedNetworks = "192.0.2.14/24, 192.0.2.0/24\n2001:db8::1/64\n::ffff:198.51.100.9"
	settings.RequireTwoFactor = true
	require.ErrorIs(t, enterprise.UpdateSecurityPolicy(ctx, manager, settings), enterprise.ErrSecurityLockout)
	settings.RequireTwoFactor = false
	settings.SessionHours = 8
	settings.BlockTokens = true
	require.NoError(t, enterprise.UpdateSecurityPolicy(ctx, manager, settings))
	assert.Equal(t, "192.0.2.0/24\n2001:db8::/64\n198.51.100.9/32", settings.AllowedNetworks)

	ctx = securitySession(t, login)
	assert.True(t, enterprise_model.AllowEnterpriseRequest(ctx, e.ID, manager.ID))
	require.ErrorIs(t, enterprise.UpdateSecurityPolicy(ctx, manager, &enterprise_model.SecurityPolicy{EnterpriseID: e.ID}), enterprise.ErrSecurityChanged)
	require.ErrorIs(t, enterprise.RevokeEnterpriseSessions(ctx, member, e.ID), util.ErrPermissionDenied)
	require.NoError(t, enterprise.RevokeEnterpriseSessions(ctx, manager, e.ID))
	assert.False(t, enterprise_model.AllowEnterpriseRequest(securitySession(t, login), e.ID, manager.ID))
	require.ErrorIs(t, enterprise.UpdateSecurityPolicy(securitySession(t, login), manager, settings), util.ErrPermissionDenied)
	record, err := enterprise_model.GetSecurityPolicy(ctx, e.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), record.Revision)
	assert.Greater(t, record.RevokeBeforeUnix, login.SignedAtUnix)
	assert.True(t, record.BlockTokens)
	assert.Equal(t, 8, record.SessionHours)
	assert.Equal(t, settings.AllowedNetworks, record.AllowedNetworks)

	// A site administrator can recover a locked enterprise, but cannot erase prior revocations.
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	require.ErrorIs(t, enterprise.UpdateSecurityPolicy(t.Context(), admin, settings), enterprise.ErrSecurityChanged)
	reset := &enterprise_model.SecurityPolicy{EnterpriseID: e.ID, Revision: record.Revision}
	require.NoError(t, enterprise.UpdateSecurityPolicy(t.Context(), admin, reset))
	current, err := enterprise_model.GetSecurityPolicy(ctx, e.ID)
	require.NoError(t, err)
	assert.False(t, current.BlockTokens)
	assert.Empty(t, current.AllowedNetworks)
	assert.Equal(t, record.RevokeBeforeUnix, current.RevokeBeforeUnix)
}

func TestEnterpriseSSOActiveIdentityRequired(t *testing.T) {
	e, manager, _ := securityFixture(t)
	ctx := t.Context()
	source := &auth_model.Source{Name: "Company", Type: auth_model.OAuth2, IsActive: true, Cfg: &oauth2.Source{Provider: "openidConnect"}}
	require.NoError(t, db.Insert(ctx, source))
	require.NoError(t, db.Insert(ctx, &auth_model.Source{Name: "Disabled", Type: auth_model.OAuth2, Cfg: &oauth2.Source{Provider: "openidConnect"}}))
	sources, err := enterprise.IdentitySources(ctx)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	require.Equal(t, source.ID, sources[0].ID)
	assert.Equal(t, source.Name, sources[0].Name)

	settings := &enterprise_model.SecurityPolicy{EnterpriseID: e.ID, RequireSSO: true}
	login := enterprise_model.RequestIdentity{UserID: manager.ID, Session: true, SourceID: source.ID, SignedAtUnix: time.Now().Unix()}
	require.ErrorIs(t, enterprise.UpdateSecurityPolicy(securitySession(t, login), manager, settings), enterprise.ErrIdentitySource)
	settings.LoginSourceID = source.ID
	require.ErrorIs(t, enterprise.UpdateSecurityPolicy(securitySession(t, login), manager, settings), enterprise.ErrSecurityLockout)
	link := &user_model.ExternalLoginUser{ExternalID: "manager", LoginSourceID: source.ID, UserID: manager.ID}
	require.NoError(t, db.Insert(ctx, link))
	require.NoError(t, db.Insert(ctx, &user_model.ExternalLoginUser{ExternalID: "outside", LoginSourceID: source.ID, UserID: 5}))
	require.NoError(t, enterprise.UpdateSecurityPolicy(securitySession(t, login), manager, settings))
	require.NoError(t, enterprise.SyncIdentities(securitySession(t, login), manager, e.ID))
	total, linked, synced, err := enterprise_model.IdentitySummary(ctx, e.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	assert.Equal(t, int64(1), linked)
	assert.Positive(t, synced)
	page := db.ListOptions{Page: 1, PageSize: 1}
	unlinked, err := enterprise_model.UnlinkedMemberIDs(ctx, e.ID, page)
	require.NoError(t, err)
	assert.Equal(t, []int64{4}, unlinked)
	role, err := enterprise_model.GetRole(ctx, e.ID, 5)
	require.NoError(t, err)
	assert.Empty(t, role)

	assert.True(t, enterprise_model.AllowEnterpriseRequest(securitySession(t, login), e.ID, manager.ID))
	wrongSource := login
	wrongSource.SourceID = 0
	assert.False(t, enterprise_model.AllowEnterpriseRequest(securitySession(t, wrongSource), e.ID, manager.ID))
	assert.False(t, enterprise_model.AllowEnterpriseRequest(ctx, e.ID, manager.ID))

	// Neither a stale snapshot nor an existing session overrides a disabled provider or a removed link.
	setActive := func(active bool) {
		t.Helper()
		_, err := db.GetEngine(ctx).ID(source.ID).Cols("is_active").Update(&auth_model.Source{IsActive: active})
		require.NoError(t, err)
	}
	setActive(false)
	assert.False(t, enterprise_model.AllowEnterpriseRequest(securitySession(t, login), e.ID, manager.ID))
	setActive(true)
	assert.True(t, enterprise_model.AllowEnterpriseRequest(securitySession(t, login), e.ID, manager.ID))
	_, err = db.GetEngine(ctx).Where("user_id = ?", manager.ID).Delete(new(user_model.ExternalLoginUser))
	require.NoError(t, err)
	assert.False(t, enterprise_model.AllowEnterpriseRequest(securitySession(t, login), e.ID, manager.ID))
	require.NoError(t, enterprise.SyncAllIdentities(ctx))
	total, linked, _, err = enterprise_model.IdentitySummary(ctx, e.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	assert.Zero(t, linked)
	unlinked, err = enterprise_model.UnlinkedMemberIDs(ctx, e.ID, page)
	require.NoError(t, err)
	assert.Equal(t, []int64{manager.ID}, unlinked)
	page.Page++
	unlinked, err = enterprise_model.UnlinkedMemberIDs(ctx, e.ID, page)
	require.NoError(t, err)
	assert.Equal(t, []int64{4}, unlinked)
}
