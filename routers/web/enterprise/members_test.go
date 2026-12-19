// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/perm"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/session"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/test"
	"gitea.dev/routers/web/enterprise"
	"gitea.dev/services/context"
	"gitea.dev/services/contexttest"
	enterprise_service "gitea.dev/services/enterprise"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseMemberPages(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	ent := &enterprise_model.Enterprise{Slug: "office", Name: "Office"}
	require.NoError(t, enterprise_service.Create(ctx, admin, ent))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: 3}))
	require.NoError(t, enterprise_service.AddMember(ctx, admin, ent.ID, 4, "admin"))
	require.NoError(t, enterprise_service.AddMember(ctx, admin, ent.ID, 8, "member"))
	require.NoError(t, enterprise_service.InviteMembers(ctx, admin, ent.ID, "user5", "member"))
	team, err := enterprise_service.SaveTeam(ctx, admin, ent.ID, 0, "Design", "User research")
	require.NoError(t, err)
	require.NoError(t, enterprise_service.AddTeamMember(ctx, admin, ent.ID, team.ID, "user8"))
	for _, name := range []string{"Design A", "Design B", "Design C"} {
		extra, err := enterprise_service.SaveTeam(ctx, admin, ent.ID, 0, name, "")
		require.NoError(t, err)
		require.NoError(t, enterprise_service.AddTeamMember(ctx, admin, ent.ID, extra.ID, "user8"))
	}
	require.NoError(t, enterprise_service.GrantRepository(ctx, admin, enterprise_service.GrantOptions{
		EnterpriseID: ent.ID, Repository: "org3/repo3", TeamID: team.ID, Mode: perm.AccessModeRead,
	}))
	require.NoError(t, enterprise_service.GrantRepository(ctx, admin, enterprise_service.GrantOptions{
		EnterpriseID: ent.ID, Repository: "org3/repo3", Username: "user10", Mode: perm.AccessModeRead,
	}))
	teamID := strconv.FormatInt(team.ID, 10)
	teamPath := "/teams/" + teamID
	for _, tc := range []struct {
		path            string
		doer            int64
		handler         func(*context.Context)
		present, absent string
	}{
		{"/members", 1, enterprise.Members, "/members/8/role", ""},
		{"/members", 1, enterprise.Members, `data-modal-role-admin.checked="true"`, ""},
		{"/members", 1, enterprise.Members, "/teams?member=8", "Design C"},
		{"/members?q=user8&role=member", 1, enterprise.Members, "/members/8/remove?from=members%3Fq%3Duser8%26role%3Dmember", "/members/4/role"},
		{"/members?q=user8&role=admin", 1, enterprise.Members, `name="role" value="admin"`, "/members/8/remove"},
		{"/members", 8, enterprise.Members, "/members/8/remove", "/members/4/role"},
		{"/members?tab=invitations", 1, enterprise.Members, "value=\"revoke\"", ""},
		{"/members?tab=invitations&q=user5&status=approval", 1, enterprise.Members, `name="status" value="approval"`, `value="revoke"`},
		{"/members?tab=invitations&q=user5&status=sent", 1, enterprise.Members, `value="revoke"`, ""},
		{"/members?tab=invitations", 8, enterprise.Members, "name=\"usernames\"", "value=\"revoke\""},
		{"/members?tab=collaborators", 1, enterprise.Members, "/revoke", ""},
		{"/members?tab=collaborators", 1, enterprise.Members, `data-modal-edit-read.checked="true"`, ""},
		{"/members?tab=collaborators", 4, enterprise.Members, "org3/repo3", `id="enterprise-edit-grant"`},
		{"/members?tab=collaborators", 4, enterprise.Members, "org3/repo3", "/revoke"},
		{"/members?tab=collaborators&q=user10&status=permanent", 1, enterprise.Members, "org3/repo3", ""},
		{"/members?tab=collaborators&q=user10&status=expired", 1, enterprise.Members, `name="status" value="expired"`, "org3/repo3"},
		{"/members/8/remove", 1, enterprise.MemberRemoval, "org3/repo3", ""},
		{"/members/8/remove", 1, enterprise.MemberRemoval, "/teams?member=8", "Design C"},
		{"/members/8/remove?from=members%3Fq%3Duser8%26role%3Dmember", 1, enterprise.MemberRemoval, `/members?q=user8&amp;role=member"`, ""},
		{"/members/8/remove?from=https%3A%2F%2Foutside.invalid", 1, enterprise.MemberRemoval, `name="from" value="members"`, `href="https://outside.invalid`},
		{"/teams", 1, enterprise.Teams, "enterprise-new-team", ""},
		{"/teams?member=8&q=Design&page=2&from=members&preview=1", 1, enterprise.Teams, "Design C", "Design A"},
		{"/teams?member=4", 1, enterprise.Teams, "/members", "Design A"},
		{teamPath, 1, enterprise.Team, "search-user-box", ""},
		{teamPath + "?from=teams%3Fpage%3D2%26q%3DDesign", 1, enterprise.Team, `/teams?page=2&amp;q=Design"`, ""},
		{teamPath + "?tab=repositories&q=org3%2Frepo3&from=members", 8, enterprise.Team, "org3/repo3", "/revoke"},
		{teamPath + "?tab=settings", 4, enterprise.Team, teamPath + "/edit", teamPath + "/delete"},
		{teamPath + "?tab=repositories", 1, enterprise.Team, "/revoke", ""},
		{teamPath + "?tab=repositories", 4, enterprise.Team, "org3/repo3", "/revoke"},
		{teamPath + "?tab=repositories", 8, enterprise.Team, "org3/repo3", "name=\"repository\""},
		{"/invitations", 5, enterprise.Invitations, "value=\"accept\"", ""},
	} {
		t.Run(tc.path+"/"+strconv.FormatInt(tc.doer, 10), func(t *testing.T) {
			if strings.HasPrefix(tc.path, "/teams?member=") {
				defer test.MockVariableValue(&setting.UI.MembersPagingNum, 2)()
			}
			path := ent.Link() + tc.path
			if tc.path == "/invitations" {
				path = enterprise_model.WebPrefix() + tc.path
			}
			web, resp := contexttest.MockContext(t, path, contexttest.MockContextOption{
				Render: templates.PageRenderer(), SessionStore: session.NewMockMemStore("member-pages"),
			})
			contexttest.LoadUser(t, web, tc.doer)
			web.Data["SignedUser"] = web.Doer
			web.Data["IsSigned"] = true
			web.Data["IsAdmin"] = web.Doer.IsAdmin
			web.Data["Link"] = web.Link
			web.Data["PageData"] = web.PageData
			if tc.path != "/invitations" {
				web.SetPathParam("enterprise", ent.Slug)
				web.SetPathParam("teamID", teamID)
				web.SetPathParam("userID", "8")
				enterprise.Load(web)
			}
			tc.handler(web)
			require.Equal(t, http.StatusOK, resp.Code)
			body := resp.Body.String()
			require.True(t, strings.Contains(body, "</html>"), "page was not fully rendered")
			assert.True(t, strings.Contains(body, tc.present), "missing %q", tc.present)
			if tc.absent != "" {
				assert.False(t, strings.Contains(body, tc.absent), "unexpected %q", tc.absent)
			}
		})
	}
	t.Run("OutOfRangeKeepsFilter", func(t *testing.T) {
		defer test.MockVariableValue(&setting.UI.MembersPagingNum, 2)()
		web, resp := contexttest.MockContext(t, ent.Link()+"/teams?member=8&q=Design&page=3&from=members&preview=1")
		contexttest.LoadUser(t, web, admin.ID)
		web.SetPathParam("enterprise", ent.Slug)
		enterprise.Load(web)
		enterprise.Teams(web)
		require.Equal(t, http.StatusSeeOther, resp.Code)
		assert.Equal(t, ent.Link()+"/teams?from=members&member=8&page=2&preview=1&q=Design", resp.Header().Get("Location"))
	})
	t.Run("EditAccess", func(t *testing.T) {
		grant := unittest.AssertExistsAndLoadBean(t, &enterprise_model.Grant{EnterpriseID: ent.ID, RepoID: 3, UserID: 10})
		edit := func(doer int64) int {
			web, resp := contexttest.MockContext(t, "POST "+ent.Link()+"/members/collaborators")
			contexttest.LoadUser(t, web, doer)
			web.SetPathParam("enterprise", ent.Slug)
			enterprise.Load(web)
			contexttest.MockRequestPostForm(web.Req, url.Values{
				"grant_id": {strconv.FormatInt(grant.ID, 10)}, "mode": {"write"}, "expires": {"2090-02-15"},
				"username": {"user5"}, "repository": {"org3/repo5"},
			})
			enterprise.GrantCollaborator(web)
			return resp.Code
		}
		require.NotEqual(t, http.StatusOK, edit(4))
		require.Equal(t, http.StatusOK, edit(admin.ID))
		updated := unittest.AssertExistsAndLoadBean(t, &enterprise_model.Grant{ID: grant.ID})
		assert.Equal(t, perm.AccessModeWrite, updated.AccessMode)
		assert.Equal(t, grant.UserID, updated.UserID)
		assert.Equal(t, grant.RepoID, updated.RepoID)
		assert.Positive(t, updated.ExpiresUnix)
		unittest.AssertNotExistsBean(t, &enterprise_model.Grant{EnterpriseID: ent.ID, UserID: 5, RepoID: 5})
		require.NoError(t, enterprise_service.RevokeRepositoryGrant(ctx, admin, ent.ID, 0, grant.ID))
		require.Equal(t, http.StatusNotFound, edit(admin.ID))
		unittest.AssertNotExistsBean(t, &enterprise_model.Grant{EnterpriseID: ent.ID, UserID: 10})
	})
}
