// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"net/http"
	"net/url"
	"testing"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/unittest"
	"gitea.dev/routers/web/enterprise"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseSecurityForm(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	e := &enterprise_model.Enterprise{Slug: "security-form", Name: "Security", CreatorID: 2}
	require.NoError(t, db.Insert(t.Context(), e))
	require.NoError(t, db.Insert(t.Context(), &enterprise_model.Member{EnterpriseID: e.ID, UserID: 2, Role: enterprise_model.RoleSecurity}))
	link := e.Link() + "/security"
	ctx, resp := contexttest.MockContext(t, link)
	contexttest.LoadUser(t, ctx, 2)
	ctx.Data["Enterprise"] = e
	enterprise.Security(ctx)
	require.Equal(t, http.StatusOK, resp.Code)
	assert.Equal(t, "no-store", resp.Header().Get("Cache-Control"))
	assert.Equal(t, "security", ctx.Data["EnterpriseSection"])
	assert.Nil(t, ctx.Data["DomainChallenge"])
	assert.Nil(t, ctx.Data["VerifiedDomain"])

	form := url.Values{
		"session_hours": {"0"}, "revision": {"0"}, "login_source_id": {"0"},
		"block_external_collaborators": {"on"}, "block_org_departure": {"on"},
		"block_external_forks": {"on"}, "block_public_repos": {"on"},
	}
	post := func(uid int64, expected int) {
		t.Helper()
		ctx, resp := contexttest.MockContext(t, "POST "+link)
		contexttest.LoadUser(t, ctx, uid)
		ctx.Data["Enterprise"] = e
		contexttest.MockRequestPostForm(ctx.Req, form)
		enterprise.SecurityPost(ctx)
		assert.Equal(t, expected, resp.Code, resp.Body.String())
		if expected == http.StatusOK {
			assert.JSONEq(t, `{"redirect":"`+link+`"}`, resp.Body.String())
		}
	}
	post(4, http.StatusNotFound)
	form.Set("session_hours", "-1")
	post(2, http.StatusBadRequest)
	form.Set("session_hours", "0")
	post(2, http.StatusOK)
	post(2, http.StatusBadRequest)
	settings, err := enterprise_model.GetSecurityPolicy(t.Context(), e.ID)
	require.NoError(t, err)
	assert.True(t, settings.BlockExternalCollaborators)
	assert.True(t, settings.BlockExternalForks)
	assert.True(t, settings.BlockPublicRepos)
	assert.True(t, settings.BlockOrgDeparture)
	assert.False(t, settings.BlockTokens)

	ctx, resp = contexttest.MockContext(t, "POST "+link+"/domain")
	contexttest.LoadUser(t, ctx, 2)
	ctx.Data["Enterprise"] = e
	contexttest.MockRequestPostForm(ctx.Req, url.Values{"domain": {"team.example.org"}})
	enterprise.RequestDomain(ctx)
	require.Equal(t, http.StatusOK, resp.Code)
	assert.JSONEq(t, `{"redirect":"`+link+`#domain"}`, resp.Body.String())
	ctx, resp = contexttest.MockContext(t, link)
	contexttest.LoadUser(t, ctx, 2)
	ctx.Data["Enterprise"] = e
	enterprise.Security(ctx)
	require.Equal(t, http.StatusOK, resp.Code)
	assert.NotNil(t, ctx.Data["DomainChallenge"])
	assert.Equal(t, "_gitea-enterprise.team.example.org", ctx.Data["ChallengeRecord"])
	assert.Equal(t, false, ctx.Data["ChallengeExpired"])
	assert.Nil(t, ctx.Data["VerifiedDomain"])
}
