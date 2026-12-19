// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package org_test

import (
	"testing"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/structs"
	"gitea.dev/services/context"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseOrganizationHeader(t *testing.T) {
	unittest.PrepareTestEnv(t)
	ent := &enterprise_model.Enterprise{Slug: "header-company", Name: "Header Company", CreatorID: 5}
	require.NoError(t, db.Insert(t.Context(), ent))
	require.NoError(t, db.Insert(t.Context(), &enterprise_model.Member{EnterpriseID: ent.ID, UserID: 5, Role: enterprise_model.RoleOwner}))

	load := func(t *testing.T, uid int64, visibility structs.VisibleType, settings bool) *context.Context {
		t.Helper()
		path := "/org3"
		if settings {
			path = "/org/org3/settings"
		}
		ctx, _ := contexttest.MockContext(t, path)
		if uid != 0 {
			contexttest.LoadUser(t, ctx, uid)
		}
		ctx.ContextUser = unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		ctx.ContextUser.Visibility = visibility
		ctx.SetPathParam("org", "org3")
		ctx.SetPathParam("username", "org3")
		context.OrgAssignment(context.OrgAssignmentOptions{RequireOwner: settings})(ctx)
		require.False(t, ctx.Written(), "unexpected HTTP status %d", ctx.Resp.WrittenStatus())
		return ctx
	}

	assert.Nil(t, load(t, 5, structs.VisibleTypePublic, false).Data["OwnerEnterprise"])
	require.NoError(t, db.Insert(t.Context(), &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: 3}))

	// Anonymous readers, external collaborators and organization owners without
	// enterprise membership must not receive the parent identity.
	for _, uid := range []int64{0, 10, 2} {
		assert.Nil(t, load(t, uid, structs.VisibleTypePublic, uid == 2).Data["OwnerEnterprise"], "user %d", uid)
	}
	require.NoError(t, db.Insert(t.Context(), &enterprise_model.Member{EnterpriseID: ent.ID, UserID: 2, Role: enterprise_model.RoleMember}))
	for _, tc := range []struct {
		name       string
		uid        int64
		visibility structs.VisibleType
		settings   bool
	}{
		{"Public", 5, structs.VisibleTypePublic, false},
		{"Administrator", 1, structs.VisibleTypePublic, false},
		{"Limited", 5, structs.VisibleTypeLimited, false},
		{"Internal", 5, structs.VisibleTypeInternal, false},
		{"PublicSettings", 2, structs.VisibleTypePublic, true},
		{"PrivateSettings", 2, structs.VisibleTypePrivate, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := load(t, tc.uid, tc.visibility, tc.settings)
			parent, ok := ctx.Data["OwnerEnterprise"].(*enterprise_model.Enterprise)
			require.True(t, ok)
			assert.Equal(t, ent.ID, parent.ID)
			assert.Equal(t, ent.Link(), parent.Link())
			if tc.visibility.IsPrivate() || tc.visibility.IsInternal() {
				assert.Equal(t, ent.Link()+"/orgs/org3", ctx.ContextUser.HomeLink())
				assert.Equal(t, ent.Link()+"/orgs/org3/-/org", ctx.Org.OrgLink)
			} else {
				assert.Equal(t, setting.AppSubURL+"/org3", ctx.ContextUser.HomeLink())
				assert.Equal(t, setting.AppSubURL+"/org/org3", ctx.Org.OrgLink)
			}
		})
	}
}
