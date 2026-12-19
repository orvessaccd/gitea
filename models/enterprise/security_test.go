// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"testing"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/reqctx"
	"gitea.dev/modules/util"

	_ "gitea.dev/models/organization"
	_ "gitea.dev/models/repo"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseSecurityCredentials(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())

	now := time.Now().Unix()
	verified := enterprise.RequestIdentity{UserID: 24, Session: true, SignedAtUnix: now, SecondFactor: true}
	request := func(identity enterprise.RequestIdentity) reqctx.RequestContext {
		ctx := reqctx.NewRequestContextForTest(t)
		enterprise.SetRequestIdentity(ctx, identity)
		enterprise.SetRequestIP(ctx, "192.0.2.12")
		return ctx
	}
	policy := &enterprise.SecurityPolicy{}
	check := func(identity enterprise.RequestIdentity, uid int64, want string) {
		t.Helper()
		got, err := policy.RequestDenial(request(identity), uid)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}

	check(enterprise.RequestIdentity{}, 0, "")
	check(verified, verified.UserID, "")
	policy.RequireTwoFactor = true
	check(enterprise.RequestIdentity{}, 0, "two_factor")
	check(verified, verified.UserID, "")
	check(enterprise.RequestIdentity{UserID: 2, Session: true, SecondFactor: true}, 2, "two_factor")
	check(enterprise.RequestIdentity{UserID: 24, Session: true}, 24, "two_factor")
	check(enterprise.RequestIdentity{UserID: 24}, 24, "")
	policy.BlockTokens = true
	check(enterprise.RequestIdentity{UserID: 24}, 24, "credential")
	check(verified, 32, "credential")
	policy.SessionHours = 2
	check(verified, 24, "")
	expired := verified
	expired.SignedAtUnix -= 2 * 3600
	check(expired, 24, "expired")
	policy.RevokeBeforeUnix = now
	check(verified, 24, "revoked")
	policy.RevokeBeforeUnix--
	check(verified, 24, "")
	policy.AllowedNetworks = "2001:db8::/32"
	check(verified, 24, "network")
	assert.False(t, policy.AllowsIP(""))
	assert.False(t, policy.AllowsIP("unknown"))
	assert.True(t, policy.AllowsIP("2001:db8::1"))
	policy.AllowedNetworks += "\n192.0.2.0/24"
	assert.True(t, policy.AllowsIP("::ffff:192.0.2.12"))
	check(verified, 24, "")
}

func TestEnterpriseSecurityOrgRestrictions(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	e := &enterprise.Enterprise{Slug: "secure", Name: "Secure", CreatorID: 2}
	require.NoError(t, db.Insert(ctx, e))
	require.NoError(t, db.Insert(ctx, &enterprise.Member{EnterpriseID: e.ID, UserID: 5, Role: enterprise.RoleSecurity}))
	for _, orgID := range []int64{3, 6} {
		require.NoError(t, db.Insert(ctx, &enterprise.Org{EnterpriseID: e.ID, OrgID: orgID}))
	}
	require.True(t, enterprise.AllowOrgRequest(ctx, 3, 4))
	require.True(t, enterprise.AllowOrgCollaborator(ctx, 3, 24))
	require.NoError(t, enterprise.CheckRepoVisibility(ctx, 3, false))
	require.NoError(t, enterprise.CheckExternalFork(ctx, 3, 2))
	policy := &enterprise.SecurityPolicy{
		EnterpriseID: e.ID, AllowedNetworks: "192.0.2.0/24", BlockExternalCollaborators: true,
		BlockPublicRepos: true, BlockExternalForks: true, BlockOrgDeparture: true,
	}
	require.NoError(t, enterprise.SaveSecurityPolicy(ctx, policy))
	require.Equal(t, int64(1), policy.Revision)
	allowed, err := enterprise.AllowOrgDeparture(ctx, e.ID)
	require.NoError(t, err)
	assert.False(t, allowed)
	allowed, err = enterprise.AllowExternalCollaborators(ctx, e.ID)
	require.NoError(t, err)
	assert.False(t, allowed)
	assert.ErrorIs(t, enterprise.CheckOrgTransfer(ctx, e.ID, 2), util.ErrPermissionDenied)
	assert.NoError(t, enterprise.CheckOrgTransfer(ctx, e.ID, 99999))
	assert.ErrorIs(t, enterprise.CheckRepoVisibility(ctx, 3, false), util.ErrPermissionDenied)
	assert.NoError(t, enterprise.CheckRepoVisibility(ctx, 3, true))
	assert.NoError(t, enterprise.CheckRepoVisibility(ctx, 2, false))
	assert.ErrorIs(t, enterprise.CheckExternalFork(ctx, 3, 2), util.ErrPermissionDenied)
	assert.NoError(t, enterprise.CheckExternalFork(ctx, 3, 6))

	// Direct grants, as well as repository search, must reject outsiders. User 4
	// belongs to organization 3 and user 5 belongs to its enterprise.
	for _, uid := range []int64{4, 5, 24} {
		assert.Equal(t, uid != 24, enterprise.AllowOrgCollaborator(ctx, 3, uid))
		ids, err := db.FindIDs(ctx, "enterprise_org", "org_id", enterprise.AllowedCollaboratorOrgCondition(uid, "org_id"))
		require.NoError(t, err)
		if uid == 24 {
			assert.Empty(t, ids)
		} else {
			assert.Contains(t, ids, int64(3))
		}
	}
	assert.True(t, enterprise.AllowOrgCollaborator(ctx, 7, 24))

	for _, allowed := range []bool{true, false} {
		req := reqctx.NewRequestContextForTest(t)
		if allowed {
			enterprise.SetRequestIP(req, "192.0.2.9")
		}
		// Filtering a search result is not an attempted access. A subsequent
		// direct check must still audit the denial once in this request.
		orgs, err := db.FindIDs(req, "enterprise_org", "org_id", enterprise.AllowedOrgRequestCondition(req, 4, "org_id"))
		require.NoError(t, err)
		assert.Equal(t, allowed, enterprise.AllowOrgRequest(req, 3, 4))
		assert.Equal(t, allowed, enterprise.AllowOrgRequest(req, 6, 4))
		assert.Equal(t, allowed, enterprise.AllowEnterpriseRequest(req, e.ID, 4))
		assert.True(t, enterprise.AllowOrgRequest(req, 7, 4))
		ids, err := db.FindIDs(req, "enterprise", "id", enterprise.AllowedEnterpriseRequestCondition(req, 4, "id"))
		require.NoError(t, err)
		if allowed {
			assert.ElementsMatch(t, []int64{3, 6}, orgs)
			assert.Equal(t, []int64{e.ID}, ids)
		} else {
			assert.Empty(t, orgs)
			assert.Empty(t, ids)
		}
	}
	events, n, err := enterprise.ListAudit(ctx, e.ID, enterprise.AuditFilter{Result: "denied"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	require.Len(t, events, 1)
	assert.Equal(t, "network", events[0].Detail)
	require.NoError(t, enterprise.DeleteSecuritySettings(ctx, e.ID))
	assert.True(t, enterprise.AllowOrgRequest(ctx, 3, 4))
	assert.True(t, enterprise.AllowOrgCollaborator(ctx, 3, 24))
}
