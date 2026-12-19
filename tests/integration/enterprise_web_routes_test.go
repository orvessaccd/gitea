// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"net/http"
	"testing"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/test"
	"gitea.dev/routers"
	"gitea.dev/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseWebRoutes(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	ctx := t.Context()
	e := &enterprise_model.Enterprise{Slug: "route-acme", Name: "Acme", CreatorID: 2}
	other := &enterprise_model.Enterprise{Slug: "route-other", Name: "Other", CreatorID: 5}
	require.NoError(t, db.Insert(ctx, e))
	require.NoError(t, db.Insert(ctx, other))
	for _, id := range []int64{3, 23} {
		require.NoError(t, db.Insert(ctx, &enterprise_model.Org{OrgID: id, EnterpriseID: e.ID}))
	}
	require.NoError(t, db.Insert(ctx, &enterprise_model.Member{EnterpriseID: e.ID, UserID: 2, Role: enterprise_model.RoleOwner}))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Member{EnterpriseID: e.ID, UserID: 5, Role: enterprise_model.RoleMember}))
	owner := loginUser(t, "user2")
	member := loginUser(t, "user5")
	collaborator := loginUser(t, "user4")
	const orgPath = "/Enterprise/route-acme/orgs/org3"
	const privatePath = "/Enterprise/route-acme/orgs/privated_org"
	const issue = "/repo3/issues/1?tab=all&q=a%2Fb&v=1&v=2"
	checkRedirect := func(s *TestSession, method, from, target string) {
		t.Helper()
		resp := s.MakeRequest(t, NewRequest(t, method, from), http.StatusFound)
		assert.Equal(t, target, resp.Header().Get("Location"))
		assert.Contains(t, resp.Header().Get("Cache-Control"), "no-store")
	}
	checkHidden := func(s *TestSession, path string) {
		t.Helper()
		resp := s.MakeRequest(t, NewRequest(t, "GET", path).SetHeader("Accept", "text/html"), http.StatusNotFound)
		assert.Empty(t, resp.Header().Get("Location"))
		assert.NotContains(t, resp.Body.String(), "route-acme")
	}

	MakeRequest(t, NewRequest(t, "GET", "/org3"), http.StatusOK)
	MakeRequest(t, NewRequest(t, "GET", "/org3/repo21"), http.StatusOK)
	org, err := user_model.GetUserByID(ctx, 3)
	require.NoError(t, err)
	org.Visibility = structs.VisibleTypePrivate
	require.NoError(t, user_model.UpdateUserCols(ctx, org, "visibility"))

	checkRedirect(owner, "GET", "/org3", orgPath)
	checkRedirect(owner, "HEAD", "/org3"+issue, orgPath+issue)
	checkRedirect(owner, "GET", "/org3/repo3/src/branch/master/a%2fb%2520.go", orgPath+"/repo3/src/branch/master/a%2fb%2520.go")
	checkRedirect(owner, "GET", "/org/org3/settings", orgPath+"/-/org/settings")
	assertLinkPageComplete(t, owner, orgPath, orgPath+"/repo3", orgPath+"/-/org/settings")
	assertLinkPageComplete(t, owner, orgPath+issue, orgPath+"/repo3/issues")
	assertLinkPageComplete(t, owner, orgPath+"/repo3", "/org3/repo3.git", orgPath+"/repo3/src")
	assertLinkPageComplete(t, owner, orgPath+"/-/org/settings")
	checkHidden(owner, "/Enterprise/route-other/orgs/org3")
	checkHidden(owner, "/Enterprise/route-other/orgs/org3/repo3")
	checkHidden(nil, "/org3")
	checkHidden(member, "/org3")
	checkHidden(member, orgPath)
	checkHidden(member, "/org3/repo3")
	checkHidden(member, orgPath+"/repo3")
	checkHidden(collaborator, "/privated_org")
	checkHidden(collaborator, privatePath)
	checkRedirect(collaborator, "GET", "/privated_org/public_repo_on_private_org", privatePath+"/public_repo_on_private_org")
	collaborator.MakeRequest(t, NewRequest(t, "GET", privatePath+"/public_repo_on_private_org"), http.StatusOK)
	checkHidden(collaborator, privatePath+"/private_repo_on_private_org")

	owner.MakeRequest(t, NewRequestWithValues(t, "POST", "/org3", map[string]string{"action": "follow"}), http.StatusOK)
	assert.True(t, user_model.IsFollowing(ctx, 2, 3))
	owner.MakeRequest(t, NewRequestWithValues(t, "POST", orgPath, map[string]string{"action": "unfollow"}), http.StatusOK)
	assert.False(t, user_model.IsFollowing(ctx, 2, 3))
	MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/org3/repo3").AddBasicAuth("user2"), http.StatusOK)
	MakeRequest(t, NewRequest(t, "GET", "/org3/repo3.git/info/refs?service=git-upload-pack").AddBasicAuth("user2"), http.StatusOK)

	t.Run("SubURL", func(t *testing.T) {
		defer test.MockVariableValue(&setting.AppSubURL, "/git")()
		defer test.MockVariableValue(&setting.UseSubURLPath, true)()
		checkRedirect(owner, "GET", "/git/org3"+issue, "/git"+orgPath+issue)
		owner.MakeRequest(t, NewRequest(t, "GET", "/git"+orgPath+issue), http.StatusOK)
	})

	t.Run("LegacyEnterpriseName", func(t *testing.T) {
		require.NoError(t, user_model.NewUserRedirect(ctx, 2, "Enterprise", "user2"))
		defer func() {
			assert.NoError(t, user_model.DeleteUserRedirect(ctx, "enterprise"))
			assert.NoError(t, enterprise_model.DetectWebPrefix(ctx))
		}()
		require.NoError(t, enterprise_model.DetectWebPrefix(ctx))
		defer test.MockVariableValue(&testWebRoutes, routers.NormalRoutes())()
		resp := MakeRequest(t, NewRequest(t, "GET", "/Enterprise/repo1"), http.StatusTemporaryRedirect)
		assert.Equal(t, "/user2/repo1", resp.Header().Get("Location"))
		session := loginUser(t, "user2")
		const fallback = "/-/enterprise/route-acme/orgs/org3"
		checkRedirect(session, "GET", "/org3"+issue, fallback+issue)
		session.MakeRequest(t, NewRequest(t, "GET", fallback+issue), http.StatusOK)
	})

	require.NoError(t, user_model.NewUserRedirect(ctx, 3, "prior-org", "org3"))
	require.NoError(t, repo_model.NewRedirect(ctx, 3, 3, "prior-repo", "repo3"))
	checkRedirect(owner, "GET", "/prior-org/prior-repo/issues/1", orgPath+"/repo3/issues/1")
	checkRedirect(owner, "GET", e.Link()+"/orgs/prior-org", orgPath)
	checkHidden(member, "/prior-org/prior-repo/issues/1")
	org.Visibility = structs.VisibleTypeInternal
	require.NoError(t, user_model.UpdateUserCols(ctx, org, "visibility"))
	checkRedirect(member, "GET", "/org3", orgPath)
	member.MakeRequest(t, NewRequest(t, "GET", orgPath), http.StatusOK)
	checkHidden(member, orgPath+"/repo3")
	_, err = db.GetEngine(ctx).ID(org.ID).Cols("enterprise_id").Update(&enterprise_model.Org{EnterpriseID: other.ID})
	require.NoError(t, err)
	checkHidden(member, orgPath)
	checkHidden(member, "/org3")
}
