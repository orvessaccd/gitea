// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"net/http"
	"strconv"
	"testing"

	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/test"
	"gitea.dev/modules/util"
	"gitea.dev/services/enterprise"
	"gitea.dev/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterprisePortalWeb(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	ctx := t.Context()
	root := enterprise_model.WebPrefix()
	transfers := root + "/-/transfers"
	admin := loginUser(t, "user1")
	member := loginUser(t, "user5")
	get := func(session *TestSession, path string) string {
		t.Helper()
		resp := session.MakeRequest(t, NewRequest(t, "GET", path), http.StatusOK)
		require.True(t, test.IsNormalPageCompleted(resp.Body.String()), path)
		return resp.Body.String()
	}
	post := func(session *TestSession, path string, values map[string]string) string {
		t.Helper()
		resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", path, values), http.StatusOK)
		require.Equal(t, http.StatusOK, resp.Code, path)
		result := DecodeJSON(t, resp, map[string]string{})
		require.NotEmpty(t, result["redirect"])
		return result["redirect"]
	}

	assert.Contains(t, get(admin, root), root+"/new")
	assert.Contains(t, get(admin, root+"/new"), `name="slug"`)
	member.MakeRequest(t, NewRequest(t, "GET", root+"/new"), http.StatusNotFound)
	path := post(admin, root+"/new", map[string]string{
		"name": "软件研发", "slug": "Portal-Studio", "default_visibility": "internal", "time_zone": "Asia/Shanghai",
	})
	require.Equal(t, root+"/portal-studio", path)
	ent, err := enterprise_model.GetBySlug(ctx, "portal-studio")
	require.NoError(t, err)
	assert.Contains(t, get(admin, path), "软件研发")
	assert.Contains(t, get(admin, root+"?q=studio"), "软件研发")
	assert.NotContains(t, get(member, root), "软件研发")
	member.MakeRequest(t, NewRequest(t, "GET", path), http.StatusNotFound)
	admin.MakeRequest(t, NewRequestWithValues(t, "POST", root+"/new", map[string]string{
		"name": "Repeated", "slug": "PORTAL-studio",
	}), http.StatusBadRequest)

	assert.Contains(t, get(admin, path+"/settings"), `name="confirm_slug"`)
	assert.Equal(t, path+"/settings", post(admin, path+"/settings", map[string]string{
		"name": "软件研发", "time_zone": "Asia/Shanghai", "default_visibility": "internal",
		"website": "https://example.org", "brand_color": "#609926", "description": "Studio overview",
	}))
	assert.Contains(t, get(admin, path), "Studio overview")
	createOrg := path + "/manage/orgs/new"
	assert.Contains(t, get(admin, createOrg), `value="internal" checked`)
	assert.Equal(t, path+"/orgs", post(admin, createOrg, map[string]string{"org_name": "StudioProject"}))
	admin.MakeRequest(t, NewRequestWithValues(t, "POST", createOrg, map[string]string{"org_name": "studioproject"}), http.StatusBadRequest)
	org, err := organization.GetOrgByName(ctx, "StudioProject")
	require.NoError(t, err)
	assert.Equal(t, structs.VisibleTypeInternal, org.Visibility)
	assert.Contains(t, get(admin, path+"/orgs?q=studio&visibility=internal"), path+"/orgs/StudioProject")
	assert.NotContains(t, get(admin, path+"/orgs?visibility=private"), path+"/orgs/StudioProject")
	assert.Contains(t, get(admin, path+"/repositories"), `data-global-init="initRepositorySearch"`)

	actor := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	require.NoError(t, enterprise.AddMember(ctx, actor, ent.ID, 5, enterprise_model.RoleMember))
	assert.Contains(t, get(member, path), path+"/orgs/StudioProject")
	assert.NotContains(t, get(member, path+"/orgs"), createOrg)
	member.MakeRequest(t, NewRequest(t, "GET", path+"/settings"), http.StatusNotFound)
	member.MakeRequest(t, NewRequestWithValues(t, "POST", createOrg, map[string]string{"org_name": "Forbidden"}), http.StatusNotFound)

	assert.Contains(t, get(admin, transfers+"?org_name=StudioProject&detach=1"), `name="detach"`)
	preview := transfers + "/preview?org_name=StudioProject&detach=1"
	member.MakeRequest(t, NewRequest(t, "GET", preview), http.StatusNotFound)
	assert.Contains(t, get(admin, preview), `name="from_id"`)
	values := map[string]string{
		"org_id": strconv.FormatInt(org.ID, 10), "from_id": "0", "to_id": "0", "detach": "1",
	}
	admin.MakeRequest(t, NewRequestWithValues(t, "POST", transfers, values), http.StatusBadRequest)
	values["from_id"] = strconv.FormatInt(ent.ID, 10)
	review := post(admin, transfers, values)
	redirect := admin.MakeRequest(t, NewRequest(t, "GET", preview), http.StatusSeeOther)
	assert.Equal(t, review, redirect.Header().Get("Location"))
	assert.Contains(t, get(admin, transfers), review)
	assert.Contains(t, get(admin, review), `value="accept"`)
	require.NoError(t, enterprise.SetSuspended(ctx, actor, ent.ID, true))
	suspended := get(admin, review)
	assert.NotContains(t, suspended, `value="accept"`)
	assert.Contains(t, suspended, `value="reject"`)
	assert.Contains(t, suspended, `value="cancel"`)
	require.NoError(t, enterprise.SetSuspended(ctx, actor, ent.ID, false))
	member.MakeRequest(t, NewRequest(t, "GET", review), http.StatusNotFound)
	member.MakeRequest(t, NewRequestWithValues(t, "POST", review, map[string]string{"action": "accept"}), http.StatusNotFound)
	history := post(admin, review, map[string]string{"action": "accept"})
	assert.Contains(t, get(admin, history), review)
	org, err = organization.GetOrgByID(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, structs.VisibleTypePrivate, org.Visibility)
	_, err = enterprise_model.GetByOrgID(ctx, org.ID)
	require.ErrorIs(t, err, util.ErrNotExist)
	assert.NotContains(t, get(member, path+"/orgs"), "StudioProject")

	confirm := map[string]string{"confirm_slug": ent.Slug, "new_owner": "user5"}
	assert.Equal(t, path, post(admin, path+"/settings/transfer", confirm))
	assert.Contains(t, get(member, path+"/settings"), `id="enterprise-dissolve-dialog"`)
	for _, action := range []string{"suspend", "resume"} {
		assert.Equal(t, path+"/settings", post(admin, path+"/settings/suspension", map[string]string{
			"confirm_slug": ent.Slug, "action": action,
		}))
		current, err := enterprise_model.GetByID(ctx, ent.ID)
		require.NoError(t, err)
		assert.Equal(t, action == "suspend", current.Suspended)
	}
	member.MakeRequest(t, NewRequestWithValues(t, "POST", path+"/settings/dissolve", map[string]string{"confirm_slug": "other"}), http.StatusBadRequest)
	assert.Equal(t, root, post(member, path+"/settings/dissolve", confirm))
	_, err = enterprise_model.GetByID(ctx, ent.ID)
	require.ErrorIs(t, err, util.ErrNotExist)
	_, err = organization.GetOrgByID(ctx, org.ID)
	require.NoError(t, err)
}
