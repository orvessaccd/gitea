// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package auth

import (
	"testing"

	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/session"
	auth_service "gitea.dev/services/auth"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseSecuritySignInProof(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	u := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 24})
	store := session.NewMockMemStore("enterprise-login")
	opts := contexttest.MockContextOption{SessionStore: store}
	ctx, _ := contexttest.MockContext(t, "/user/login", opts)
	const sourceID = int64(47)

	handleTwoFactorRequired(ctx, u, false, map[string]any{session.KeyPendingSignInSourceID: sourceID})
	assert.Equal(t, sourceID, store.Get(session.KeyPendingSignInSourceID))
	assert.Nil(t, store.Get(session.KeySignInSourceID))
	assert.Nil(t, store.Get(session.KeySecondFactorVerified))

	ctx, _ = contexttest.MockContext(t, "/user/two_factor", opts)
	handleSignInFull(ctx, u, false, verifiedSecondFactor(ctx))
	assert.Equal(t, sourceID, store.Get(session.KeySignInSourceID))
	assert.Nil(t, store.Get(session.KeyPendingSignInSourceID))
	assert.Equal(t, true, store.Get(session.KeySecondFactorVerified))
	assert.Positive(t, store.Get(session.KeySignInUnix))

	// The authenticator attaches the successful session to the new request.
	check := func(reason string) {
		t.Helper()
		req, _ := contexttest.MockContext(t, "/", opts)
		current, err := auth_service.NewGroup(&auth_service.Session{}).Verify(req.Req, req.Resp, req, store)
		require.NoError(t, err)
		require.NotNil(t, current)
		policy := enterprise_model.SecurityPolicy{RequireTwoFactor: true, SessionHours: 1, BlockTokens: true}
		denial, err := policy.RequestDenial(req, current.ID)
		require.NoError(t, err)
		assert.Equal(t, reason, denial)
	}
	check("")
	require.NoError(t, auth_service.ImpersonateUser(store, unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})))
	check("expired")
	restored, err := auth_service.ExitImpersonatedUser(store)
	require.NoError(t, err)
	require.True(t, restored)
	check("")

	// Account activation and remember-me can restore a user ID without a new interactive login.
	require.NoError(t, regenerateSession(ctx, map[string]any{session.KeyUID: u.ID, session.KeyUserHasTwoFactorAuth: true}))
	assert.Nil(t, store.Get(session.KeySignInSourceID))
	assert.Nil(t, store.Get(session.KeySecondFactorVerified))
	assert.Nil(t, store.Get(session.KeySignInUnix))
	check("expired")

	// Starting a password challenge must supersede a previous provider challenge.
	require.NoError(t, store.Set(session.KeyPendingSignInSourceID, sourceID))
	ctx, _ = contexttest.MockContext(t, "/user/login", opts)
	handleTwoFactorRequired(ctx, u, false, nil)
	assert.Zero(t, verifiedSecondFactor(ctx).sourceID)
}
