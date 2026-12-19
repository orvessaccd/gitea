// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"net/http"
	"strconv"
	"strings"
	"testing"

	activities_model "gitea.dev/models/activities"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/session"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/test"
	"gitea.dev/modules/timeutil"
	"gitea.dev/routers/web/enterprise"
	"gitea.dev/services/context"
	"gitea.dev/services/contexttest"
	enterprise_service "gitea.dev/services/enterprise"

	"github.com/PuerkitoBio/goquery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterprisePortalPages(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	ent := &enterprise_model.Enterprise{Slug: "studio", Name: "Studio", DefaultVisibility: "internal"}
	require.NoError(t, enterprise_service.Create(ctx, admin, ent))
	require.NoError(t, enterprise_service.AddMember(ctx, admin, ent.ID, 24, enterprise_model.RoleMember))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: ent.ID, OrgID: 3}))
	require.NoError(t, db.Insert(ctx, &activities_model.Action{
		RepoID: 32, ActUserID: 2, UserID: 2, OpType: activities_model.ActionCommitRepo, RefName: "refs/heads/main",
		Content: `{"Commits":[{"Sha1":"166c18ac7bd25aa5313c2e0081e1d8e045e075b2","Message":"Visible commit subject"},{"Message":"Second commit in push"}]}`,
	}))
	require.NoError(t, db.Insert(ctx, &activities_model.Action{
		RepoID: 3, ActUserID: 2, UserID: 2, OpType: activities_model.ActionCreateIssue, Content: "1|Confidential issue title",
	}))
	require.NoError(t, db.Insert(ctx, &activities_model.Action{
		RepoID: 32, ActUserID: 2, UserID: 2, OpType: activities_model.ActionCreateIssue, Content: "2|Public issue title",
	}))

	render := func(doer int64, path string, handler func(*context.Context), transferID string) string {
		t.Helper()
		web, resp := contexttest.MockContext(t, path, contexttest.MockContextOption{
			Render: templates.PageRenderer(), SessionStore: session.NewMockMemStore("enterprise-portal"),
		})
		contexttest.LoadUser(t, web, doer)
		web.Data["SignedUser"] = web.Doer
		web.Data["IsSigned"] = true
		web.Data["IsAdmin"] = web.Doer.IsAdmin
		web.Data["Link"] = web.Link
		web.Data["PageData"] = web.PageData
		if strings.HasPrefix(path, ent.Link()) {
			web.SetPathParam("enterprise", ent.Slug)
			enterprise.Load(web)
		}
		if transferID != "" {
			web.SetPathParam("transferid", transferID)
		}
		handler(web)
		require.Equal(t, http.StatusOK, resp.Code, path)
		body := resp.Body.String()
		require.True(t, strings.Contains(body, "</html>"), "incomplete rendering of %s", path)
		return body
	}
	index := enterprise_model.WebPrefix()
	for _, tc := range []struct {
		path    string
		handler func(*context.Context)
		want    string
	}{
		{index, enterprise.Index, ent.Link()},
		{index + "/new", enterprise.New, `name="slug"`},
		{index + "/new?from=admin", enterprise.New, `href="/-/AdminTools/enterprises"`},
		{ent.Link() + "/manage/orgs/new?origin=overview", enterprise.NewOrganization, `href="` + ent.Link() + `"`},
		{ent.Link() + "/settings", enterprise.Settings, `id="enterprise-dissolve-dialog"`},
		{ent.Link() + "/orgs?visibility=public", enterprise.Organizations, "org3"},
		{ent.Link() + "/manage/orgs/new", enterprise.NewOrganization, `value="internal" checked`},
		{ent.Link() + "/repositories?language=Go", enterprise.Repositories, "initRepositorySearch"},
		{index + "/-/transfers?detach=1", enterprise.Transfers, `name="detach"`},
		{index + "/-/transfers/preview?org_name=org3&detach=1", enterprise.PreviewTransfer, `name="from_id"`},
	} {
		body := render(1, tc.path, tc.handler, "")
		assert.True(t, strings.Contains(body, tc.want), "%s missing %q", tc.path, tc.want)
	}
	member := render(24, ent.Link(), enterprise.Overview, "")
	assert.True(t, strings.Contains(member, "Visible commit subject"))
	assert.True(t, strings.Contains(member, "Public issue title"))
	assert.False(t, strings.Contains(member, "Second commit in push"))
	assert.False(t, strings.Contains(member, "Confidential issue title"))
	assert.True(t, strings.Contains(render(1, ent.Link(), enterprise.Overview, ""), "Confidential issue title"))

	request, err := enterprise_service.RequestTransfer(ctx, admin, 3, 0)
	require.NoError(t, err)
	id := strconv.FormatInt(request.ID, 10)
	path := index + "/-/transfers/" + id
	assert.True(t, strings.Contains(render(1, path, enterprise.ReviewTransfer, id), `value="accept"`))
	require.NoError(t, enterprise_service.SetSuspended(ctx, admin, ent.ID, true))
	suspended := render(1, path, enterprise.ReviewTransfer, id)
	assert.False(t, strings.Contains(suspended, `value="accept"`))
	assert.True(t, strings.Contains(suspended, `value="reject"`))
	assert.True(t, strings.Contains(suspended, `value="cancel"`))
}

func TestPortalMenuCounts(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.UI.User.OrgPagingNum, 1)()
	ctx := t.Context()
	for _, slug := range []string{"alpha", "beta", "invited"} {
		ent := &enterprise_model.Enterprise{Slug: slug, Name: slug, CreatorID: 1}
		require.NoError(t, db.Insert(ctx, ent))
		if slug == "invited" {
			require.NoError(t, db.Insert(ctx, &enterprise_model.Invite{
				EnterpriseID: ent.ID, UserID: 24, InvitedBy: 1, ApprovedBy: 1,
				Role: enterprise_model.RoleMember, ExpiresUnix: timeutil.TimeStampNow().Add(3600),
			}))
		} else {
			require.NoError(t, db.Insert(ctx, &enterprise_model.Member{EnterpriseID: ent.ID, UserID: 24, Role: enterprise_model.RoleMember}))
		}
		if slug == "alpha" {
			require.NoError(t, db.Insert(ctx, &enterprise_model.Transfer{
				OrgID: 3, ToID: ent.ID, RequestedBy: 1, RequestKey: "org:3", Status: enterprise_model.TransferPending,
			}))
		}
	}

	root := enterprise_model.WebPrefix()
	for _, tc := range []struct {
		userID                            int64
		path                              string
		handler                           func(*context.Context)
		directory, invitations, transfers string
	}{
		{1, "", enterprise.Index, "3", "", "1"},
		{1, "/new", enterprise.New, "3", "", "1"},
		{1, "/invitations", enterprise.Invitations, "3", "", "1"},
		{1, "/-/transfers", enterprise.Transfers, "3", "", "1"},
		{1, "/-/transfers?history=1", enterprise.Transfers, "3", "", "1"},
		{24, "?q=alpha", enterprise.Index, "2", "1", ""},
		{24, "?q=absent", enterprise.Index, "2", "1", ""},
		{24, "?page=2", enterprise.Index, "2", "1", ""},
		{24, "/invitations", enterprise.Invitations, "2", "1", ""},
		{24, "/-/transfers", enterprise.Transfers, "2", "1", ""},
		{5, "/invitations", enterprise.Invitations, "0", "", ""},
	} {
		web, resp := contexttest.MockContext(t, root+tc.path, contexttest.MockContextOption{
			Render: templates.PageRenderer(), SessionStore: session.NewMockMemStore("portal-menu"),
		})
		contexttest.LoadUser(t, web, tc.userID)
		web.Data["SignedUser"], web.Data["IsSigned"], web.Data["IsAdmin"] = web.Doer, true, web.Doer.IsAdmin
		web.Data["Link"], web.Data["PageData"] = web.Link, web.PageData
		tc.handler(web)
		require.Equal(t, http.StatusOK, resp.Code, tc.path)
		doc, err := goquery.NewDocumentFromReader(resp.Body)
		require.NoError(t, err)
		menu := doc.Find(".enterprise-portal-head")
		for suffix, want := range map[string]string{"": tc.directory, "/invitations": tc.invitations, "/-/transfers": tc.transfers} {
			got := menu.Find(`a[href="` + root + suffix + `"] .label`).Text()
			assert.Equal(t, want, got, "viewer %d visiting %s, link %s", tc.userID, tc.path, suffix)
		}
	}
}
