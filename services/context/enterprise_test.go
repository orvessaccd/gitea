// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package context

import (
	"net/http"
	"net/http/httptest"
	"testing"

	enterprise_model "gitea.dev/models/enterprise"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseOrgRoute(t *testing.T) {
	const orgBase = "/Enterprise/acme/orgs/Dev"
	for _, path := range []string{"/Enterprise", "/Enterprise/acme", "/Enterprise/acme/orgs", "/Enterprise/acme/manage/orgs/new", "/Dev/Repo", "/api/v1/orgs/Dev"} {
		assert.Nil(t, parseEnterpriseOrgRoute(path))
	}
	for path, want := range map[string]string{
		"":                                   "/Dev",
		".rss":                               "/-/ownername.rss/Dev",
		"/members":                           "/Dev/members",
		"/settings":                          "/Dev/settings",
		"/-/org/members":                     "/org/Dev/members",
		"/-/org/settings/hooks":              "/org/Dev/settings/hooks",
		"/-/repositories":                    "/Dev/-/repositories",
		"/Project/issues/123":                "/Dev/Project/issues/123",
		"/Project/src/branch/a%2fb/%2520.go": "/Dev/Project/src/branch/a%2fb/%2520.go",
	} {
		route := parseEnterpriseOrgRoute(orgBase + path)
		require.NotNil(t, route)
		assert.Equal(t, want, route.internalPath())
	}
}

func TestEnterprisePageRedirect(t *testing.T) {
	defer test.MockVariableValue(&setting.AppSubURL, "/sub")()
	e := &enterprise_model.Enterprise{Slug: "acme"}
	owner := &user_model.User{ID: 3, Name: "Dev", Type: user_model.UserTypeOrganization, Visibility: structs.VisibleTypePrivate}
	owner.SetEnterpriseWebPath(e)
	repo := &repo_model.Repository{Owner: owner, OwnerID: owner.ID, OwnerName: owner.Name, Name: "Project"}
	assert.Equal(t, "/sub/Enterprise/acme/orgs/Dev/Project", repo.Link())
	assert.Equal(t, "/sub/Enterprise/acme/orgs/Dev/-/org", owner.OrganisationLink())
	const tail = "/Project/src/branch/a%2fb/%2520.go"
	const query = "?tab=a%2Fb&v=1&v=2&name=a+b"
	req := httptest.NewRequest(http.MethodGet, "/Dev"+tail+query, nil)
	resp := httptest.NewRecorder()
	ctx := &Context{Base: NewBaseContextForTest(t, resp, req), ContextUser: owner, Link: "/sub/Dev" + tail}
	ctx.SetContextValue(enterpriseRouteKey{}, &enterpriseOrgRoute{orgID: owner.ID, enterprise: e, tail: tail})
	EnterprisePageRedirect(ctx)
	assert.Equal(t, http.StatusFound, resp.Code)
	assert.Equal(t, "/sub/Enterprise/acme/orgs/Dev"+tail+query, resp.Header().Get("Location"))
	assert.Contains(t, resp.Header().Get("Cache-Control"), "no-store")
	for _, visibility := range []structs.VisibleType{structs.VisibleTypePublic, structs.VisibleTypeLimited} {
		owner.Visibility = visibility
		owner.SetEnterpriseWebPath(e)
		assert.Equal(t, "/sub/Dev/Project", repo.Link())
		assert.Equal(t, "/sub/org/Dev", owner.OrganisationLink())
	}
}

func TestEnterpriseNonPageRequests(t *testing.T) {
	for _, path := range []string{
		"/repo.git/info/refs", "/repo/info/lfs/objects", "/repo/raw/branch/main/file", "/repo/archive/main.zip",
		"/repo/activity/weekly/data/commits", "/repo.rss", "/-/packages", "/repo/releases/download/v1/release.zip",
		"/repo/actions/workflows/build/badge.svg", "/repo/actions/runs/1/artifacts/build", "/repo/issues/42/attachments/uuid",
	} {
		assert.False(t, isEnterprisePage(httptest.NewRequest(http.MethodGet, "/Dev"+path, nil), path), path)
	}
	for _, method := range []string{http.MethodPut, http.MethodPost, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
		assert.False(t, isEnterprisePage(httptest.NewRequest(method, "/Dev/repo", nil), "/repo"))
	}
	req := httptest.NewRequest(http.MethodHead, "/Dev/repo", nil)
	assert.True(t, isEnterprisePage(req, "/repo"))
	req.Header.Set("Accept", "application/json")
	assert.False(t, isEnterprisePage(req, "/repo"))
}
