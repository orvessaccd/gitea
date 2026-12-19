// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"strings"
	"testing"
	"time"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	"gitea.dev/services/enterprise"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseInvitationFlow(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	manager := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	member := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
	invitee := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 5})
	other := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 8})
	ent := &enterprise_model.Enterprise{Slug: "onboarding", Name: "Onboarding"}
	require.NoError(t, enterprise.Create(ctx, owner, ent))
	require.NoError(t, enterprise.AddMember(ctx, owner, ent.ID, manager.ID, enterprise_model.RoleAdmin))
	require.NoError(t, enterprise.AddMember(ctx, owner, ent.ID, member.ID, enterprise_model.RoleMember))
	page := db.ListOptions{Page: 1, PageSize: 10}
	countPending := func(want int64) {
		t.Helper()
		n, err := enterprise_model.CountPendingInvitations(ctx, invitee.ID)
		require.NoError(t, err)
		assert.Equal(t, want, n)
	}
	require.ErrorIs(t, enterprise.InviteMembers(ctx, owner, ent.ID, invitee.Name, "owner"), util.ErrInvalidArgument)
	require.ErrorIs(t, enterprise.InviteMembers(ctx, manager, ent.ID, invitee.Name, "admin"), util.ErrPermissionDenied)
	require.ErrorIs(t, enterprise.InviteMembers(ctx, other, ent.ID, invitee.Name, "member"), util.ErrPermissionDenied)
	require.ErrorIs(t, enterprise.InviteMembers(ctx, member, ent.ID, invitee.Name, "security"), util.ErrPermissionDenied)
	require.ErrorIs(t, enterprise.InviteMembers(ctx, manager, ent.ID, strings.Repeat("user5,", 101), "member"), util.ErrInvalidArgument)
	require.ErrorIs(t, enterprise.InviteMembers(ctx, manager, ent.ID, "user5,user9", "member"), util.ErrInvalidArgument)
	countPending(0)
	require.ErrorIs(t, enterprise.InviteMembers(ctx, manager, ent.ID, "user5,user4", "member"), util.ErrAlreadyExist)
	countPending(0)

	require.NoError(t, enterprise.InviteMembers(ctx, member, ent.ID, "user5，USER5\nuser8", "member"))
	countPending(0)
	requests, total, err := enterprise_model.ListEnterpriseInvitations(ctx, ent.ID, page)
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Len(t, requests, 2)
	request := unittest.AssertExistsAndLoadBean(t, &enterprise_model.Invite{EnterpriseID: ent.ID, UserID: invitee.ID})
	require.ErrorIs(t, enterprise.RespondToInvitation(ctx, invitee, request.ID, true), util.ErrNotExist)
	require.ErrorIs(t, enterprise.ReviewInvitation(ctx, member, ent.ID, request.ID, "approve"), util.ErrPermissionDenied)
	require.NoError(t, enterprise.ReviewInvitation(ctx, manager, ent.ID, request.ID, "approve"))
	require.ErrorIs(t, enterprise.ReviewInvitation(ctx, manager, ent.ID, request.ID, "approve"), util.ErrInvalidArgument)
	require.ErrorIs(t, enterprise.RespondToInvitation(ctx, other, request.ID, true), util.ErrNotExist)
	countPending(1)
	require.NoError(t, enterprise.SetSuspended(ctx, owner, ent.ID, true))
	countPending(0)
	require.ErrorIs(t, enterprise.RespondToInvitation(ctx, invitee, request.ID, true), util.ErrPermissionDenied)
	require.NoError(t, enterprise.SetSuspended(ctx, owner, ent.ID, false))
	require.NoError(t, enterprise.RespondToInvitation(ctx, invitee, request.ID, true))
	countPending(0)
	role, err := enterprise_model.GetRole(ctx, ent.ID, invitee.ID)
	require.NoError(t, err)
	assert.Equal(t, enterprise_model.RoleMember, role)
	require.ErrorIs(t, enterprise.RespondToInvitation(ctx, invitee, request.ID, true), util.ErrNotExist)
	request = unittest.AssertExistsAndLoadBean(t, &enterprise_model.Invite{EnterpriseID: ent.ID, UserID: other.ID})
	require.NoError(t, enterprise.ReviewInvitation(ctx, manager, ent.ID, request.ID, "reject"))
	unittest.AssertNotExistsBean(t, &enterprise_model.Invite{ID: request.ID})

	require.NoError(t, enterprise.InviteMembers(ctx, owner, ent.ID, other.Name, "security"))
	invites, total, err := enterprise_model.ListPendingInvitations(ctx, other.ID, page)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, invites, 1)
	require.ErrorIs(t, enterprise.ReviewInvitation(ctx, manager, ent.ID, invites[0].ID, "revoke"), util.ErrPermissionDenied)
	require.NoError(t, enterprise.ReviewInvitation(ctx, owner, ent.ID, invites[0].ID, "revoke"))
	require.ErrorIs(t, enterprise.RespondToInvitation(ctx, other, invites[0].ID, true), util.ErrNotExist)
}

func TestEnterpriseInvitationExpiryAndAuthority(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	manager := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 8})
	ent := &enterprise_model.Enterprise{Slug: "approval", Name: "Approval"}
	require.NoError(t, enterprise.Create(ctx, owner, ent))
	require.NoError(t, enterprise.AddMember(ctx, owner, ent.ID, manager.ID, enterprise_model.RoleAdmin))
	require.NoError(t, enterprise.InviteMembers(ctx, manager, ent.ID, user.Name, "member"))
	getInvite := func() *enterprise_model.Invite {
		t.Helper()
		return unittest.AssertExistsAndLoadBean(t, &enterprise_model.Invite{UserID: user.ID, EnterpriseID: ent.ID})
	}
	invite := getInvite()
	require.ErrorIs(t, enterprise.InviteMembers(ctx, manager, ent.ID, user.Name, "member"), util.ErrAlreadyExist)
	require.NoError(t, enterprise.ChangeRole(ctx, owner, ent.ID, manager.ID, "member"))
	require.ErrorIs(t, enterprise.RespondToInvitation(ctx, user, invite.ID, true), util.ErrPermissionDenied)
	require.NoError(t, enterprise.RespondToInvitation(ctx, user, invite.ID, false))
	require.NoError(t, enterprise.InviteMembers(ctx, owner, ent.ID, user.Name, "admin"))
	invite = getInvite()
	defer timeutil.MockSet(time.Unix(int64(invite.ExpiresUnix), 0))()
	require.ErrorIs(t, enterprise.RespondToInvitation(ctx, user, invite.ID, true), util.ErrNotExist)
	require.NoError(t, enterprise.InviteMembers(ctx, owner, ent.ID, user.Name, "member"))
	reissued := getInvite()
	require.NotEqual(t, invite.ID, reissued.ID)
	require.ErrorIs(t, enterprise.RespondToInvitation(ctx, user, invite.ID, true), util.ErrNotExist)
	require.NoError(t, enterprise.RespondToInvitation(ctx, user, reissued.ID, true))
	role, err := enterprise_model.GetRole(ctx, ent.ID, user.ID)
	require.NoError(t, err)
	assert.Equal(t, enterprise_model.RoleMember, role)
}
