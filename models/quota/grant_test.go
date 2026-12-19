// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota_test

import (
	"testing"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaOrganizationGrantReview(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	ent := &enterprise.Enterprise{Slug: "grant-review", Name: "Grant review", CreatorID: 5}
	require.NoError(t, db.Insert(ctx, ent))
	child := quota.Account{OwnerID: 3, EnterpriseID: ent.ID}
	// Fixture user2 owns org3, user4 is an ordinary member and user1 is a site administrator.
	require.NoError(t, db.Insert(ctx, &enterprise.Org{OrgID: 3, EnterpriseID: ent.ID}))
	require.NoError(t, db.Insert(ctx,
		&enterprise.Member{EnterpriseID: ent.ID, UserID: 2, Role: enterprise.RoleAdmin},
		&enterprise.Member{EnterpriseID: ent.ID, UserID: 4, Role: enterprise.RoleSecurity},
		&enterprise.Member{EnterpriseID: ent.ID, UserID: 5, Role: enterprise.RoleOwner},
	))
	const resource = "storage_byte_seconds"
	require.NoError(t, quota.SetPolicy(ctx, 5, quota.Policy{
		OwnerID: 3, EnterpriseID: ent.ID, Mode: "hard", Resource: resource, LimitExact: "13392000000000000000",
	}, "organization allowance"))
	request := quota.Grant{OwnerID: 3, EnterpriseID: ent.ID, Resource: resource, AmountExact: "10000000000000000000", Reason: "additional storage"}
	for _, actor := range []int64{4, 5} {
		_, err := quota.CreateGrant(ctx, actor, request, false)
		require.ErrorIs(t, err, util.ErrPermissionDenied)
	}
	_, err := quota.CreateGrant(ctx, 4, request, true)
	require.ErrorIs(t, err, util.ErrPermissionDenied)
	wrong := request
	wrong.EnterpriseID++
	_, err = quota.CreateGrant(ctx, 2, wrong, false)
	require.ErrorIs(t, err, util.ErrNotExist)

	g, err := quota.CreateGrant(ctx, 2, request, false)
	require.NoError(t, err)
	assert.Equal(t, "pending", g.Status)
	rows, total, err := quota.ListChildGrantsPage(ctx, ent.ID, "pending", 1, 10)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	assert.Equal(t, g.ID, rows[0].ID)
	require.ErrorIs(t, quota.ReviewGrant(ctx, 2, child, g.ID, "approved", "self"), util.ErrPermissionDenied)
	for _, decision := range []string{"approved", "rejected"} {
		require.ErrorIs(t, quota.ReviewGrant(ctx, 4, child, g.ID, decision, "no management role"), util.ErrPermissionDenied)
	}
	require.NoError(t, quota.ReviewGrant(ctx, 5, child, g.ID, "approved", "approved"))
	require.ErrorIs(t, quota.ReviewGrant(ctx, 5, child, g.ID, "approved", "duplicate"), util.ErrAlreadyExist)
	_, raw, _, _, _, err := quota.EffectiveLimitExact(ctx, quota.Account{OwnerID: 3}, resource, time.Now())
	require.NoError(t, err)
	assert.Equal(t, "23392000000000000000", raw)
	require.ErrorIs(t, quota.RevokeDirectGrant(ctx, 1, child, g.ID, "site endpoint"), util.ErrInvalidArgument)
	require.NoError(t, quota.ReviewGrant(ctx, 5, child, g.ID, "revoked", "no longer needed"))

	represented, err := quota.CreateGrant(ctx, 1, request, false)
	require.NoError(t, err)
	require.ErrorIs(t, quota.ReviewGrant(ctx, 1, child, represented.ID, "approved", "self"), util.ErrPermissionDenied)
	require.NoError(t, quota.ReviewGrant(ctx, 2, child, represented.ID, "rejected", "no need"))
	adminReview, err := quota.CreateGrant(ctx, 2, request, false)
	require.NoError(t, err)
	require.NoError(t, quota.ReviewGrant(ctx, 1, child, adminReview.ID, "approved", "enterprise administration"))
	direct, err := quota.CreateGrant(ctx, 5, request, true)
	require.NoError(t, err)
	require.NoError(t, quota.ReviewGrant(ctx, 5, child, direct.ID, "revoked", "end exception"))

	stale, err := quota.CreateGrant(ctx, 2, request, false)
	require.NoError(t, err)
	_, err = db.DeleteByBean(ctx, &enterprise.Org{OrgID: 3, EnterpriseID: ent.ID})
	require.NoError(t, err)
	require.ErrorIs(t, quota.ReviewGrant(ctx, 5, child, stale.ID, "approved", "organization transferred"), util.ErrNotExist)
	_, err = quota.CreateGrant(ctx, 1, request, false)
	require.ErrorIs(t, err, util.ErrNotExist)
}

func TestQuotaSiteGrantHistory(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	ent := &enterprise.Enterprise{Slug: "site-grants", Name: "Site grants", CreatorID: 1}
	require.NoError(t, db.Insert(ctx, ent))
	require.NoError(t, db.Insert(ctx, &enterprise.Org{OrgID: 3, EnterpriseID: ent.ID}))
	pool, user := quota.Account{EnterpriseID: ent.ID}, quota.Account{OwnerID: 2}
	for _, a := range []quota.Account{user, {OwnerID: 6}, pool} {
		legacy := &quota.Grant{
			OwnerID: a.OwnerID, EnterpriseID: a.EnterpriseID, ActorID: 2, Resource: "runner_seconds",
			Amount: 60, Status: "pending", Reason: "former site request",
		}
		_, err := quota.CreateGrant(ctx, 1, *legacy, false)
		require.ErrorIs(t, err, util.ErrPermissionDenied)
		_, err = quota.CreateGrant(ctx, 2, *legacy, true)
		require.ErrorIs(t, err, util.ErrPermissionDenied)
		require.NoError(t, db.Insert(ctx, legacy))
		for _, decision := range []string{"approved", "rejected"} {
			require.ErrorIs(t, quota.ReviewGrant(ctx, 1, a, legacy.ID, decision, "retired inbox"), util.ErrPermissionDenied)
		}
		untouched, err := quota.GetGrant(ctx, legacy.ID)
		require.NoError(t, err)
		assert.Equal(t, "pending", untouched.Status)
	}
	require.NoError(t, db.Insert(ctx, &quota.Grant{OwnerID: 2, Resource: "runner_seconds", Status: "rejected", ActorID: 2, Amount: 60}))
	adjustment := quota.Grant{OwnerID: 2, Resource: "runner_seconds", Amount: 120, Reason: "site adjustment"}
	a, err := quota.CreateGrant(ctx, 1, adjustment, true)
	require.NoError(t, err)
	require.ErrorIs(t, quota.RevokeDirectGrant(ctx, 2, user, a.ID, "not administrator"), util.ErrPermissionDenied)
	require.NoError(t, quota.RevokeDirectGrant(ctx, 1, user, a.ID, "remove"))
	adjustment.OwnerID, adjustment.EnterpriseID = 0, ent.ID
	adjustment.ExpiresUnix = now.Add(time.Hour).Unix()
	b, err := quota.CreateGrant(ctx, 1, adjustment, true)
	require.NoError(t, err)
	adjustment.OwnerID = 3
	_, err = quota.CreateGrant(ctx, 2, adjustment, false)
	require.NoError(t, err)
	_, err = quota.CreateGrant(ctx, 1, adjustment, true)
	require.NoError(t, err)

	rows, total, err := quota.ListGrantsByStatus(ctx, quota.Account{}, "", 1, 1)
	require.NoError(t, err)
	require.Equal(t, int64(2), total)
	require.Len(t, rows, 1)
	assert.Equal(t, b.ID, rows[0].ID)
	rows, total, err = quota.ListDirectGrantsPage(ctx, user, "", 1, 10)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	assert.Equal(t, a.ID, rows[0].ID)
	assert.Equal(t, "revoked", rows[0].Status)
	_, total, err = quota.ListGrantsByStatus(ctx, pool, "pending", 1, 10)
	require.NoError(t, err)
	assert.Zero(t, total)
	_, _, err = quota.ListDirectGrantsPage(ctx, quota.Account{OwnerID: 3, EnterpriseID: ent.ID}, "", 1, 10)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	timeutil.MockSet(now.Add(time.Hour))
	_, total, err = quota.ListDirectGrantsPage(ctx, pool, "expired", 1, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	require.ErrorIs(t, quota.RevokeDirectGrant(ctx, 1, pool, b.ID, "already expired"), util.ErrInvalidArgument)
}
