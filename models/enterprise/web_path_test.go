// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"testing"

	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/structs"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseWebPrefix(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	require.NoError(t, enterprise.DetectWebPrefix(ctx))
	assert.Equal(t, "/Enterprise", enterprise.WebPrefix())
	assert.Error(t, user_model.IsUsableUsername("EnTeRpRiSe"))

	require.NoError(t, user_model.NewUserRedirect(ctx, 2, "Enterprise", "user2"))
	require.NoError(t, enterprise.DetectWebPrefix(ctx))
	assert.Equal(t, "/-/enterprise", enterprise.WebPrefix())
	require.NoError(t, user_model.DeleteUserRedirect(ctx, "enterprise"))

	owner := &user_model.User{Name: "Enterprise", LowerName: "enterprise", Type: user_model.UserTypeOrganization}
	require.NoError(t, db.Insert(ctx, owner))
	require.NoError(t, enterprise.DetectWebPrefix(ctx))
	assert.Equal(t, "/-/enterprise", enterprise.WebPrefix())
	assert.Equal(t, "/Enterprise", owner.HomeLink())
	_, err := db.DeleteByID[user_model.User](ctx, owner.ID)
	require.NoError(t, err)
	require.NoError(t, enterprise.DetectWebPrefix(ctx))
	assert.Equal(t, "/Enterprise", enterprise.WebPrefix())
}

func TestEnterpriseListWebPaths(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	e := &enterprise.Enterprise{Slug: "demo", Name: "Demo", CreatorID: 2}
	require.NoError(t, db.Insert(ctx, e))
	require.NoError(t, db.Insert(ctx, &enterprise.Org{EnterpriseID: e.ID, OrgID: 3}))
	org, err := user_model.GetUserByID(ctx, 3)
	require.NoError(t, err)
	org.Visibility = structs.VisibleTypeInternal
	independent, err := user_model.GetUserByID(ctx, 23)
	require.NoError(t, err)
	users := user_model.UserList{org, independent, org}
	require.NoError(t, users.LoadEnterpriseWebPaths(ctx))
	assert.Equal(t, "/Enterprise/demo/orgs/org3", org.HomeLink())
	assert.Equal(t, "/privated_org", independent.HomeLink())
	org.Visibility = structs.VisibleTypePublic
	require.NoError(t, (user_model.UserList{org}).LoadEnterpriseWebPaths(ctx))
	assert.Equal(t, "/org3", org.HomeLink())
}
