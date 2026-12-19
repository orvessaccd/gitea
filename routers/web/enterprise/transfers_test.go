// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/session"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/test"
	"gitea.dev/routers/web/enterprise"
	"gitea.dev/services/context"
	"gitea.dev/services/contexttest"
	enterprise_service "gitea.dev/services/enterprise"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseTransferContexts(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	source := &enterprise_model.Enterprise{Slug: "studio", Name: "Studio"}
	target := &enterprise_model.Enterprise{Slug: "design", Name: "Design"}
	require.NoError(t, enterprise_service.Create(ctx, admin, source))
	require.NoError(t, enterprise_service.Create(ctx, admin, target))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: source.ID, OrgID: 3}))

	const settings = "/org/org3/settings/enterprise"
	manage := target.Link() + "/manage/transfers"
	request := func(uid int64, path string) (*context.Context, *httptest.ResponseRecorder) {
		t.Helper()
		web, resp := contexttest.MockContext(t, path, contexttest.MockContextOption{
			Render: templates.PageRenderer(), SessionStore: session.NewMockMemStore("enterprise-transfers"),
		})
		contexttest.LoadUser(t, web, uid)
		web.Data["SignedUser"] = web.Doer
		web.Data["IsSigned"] = true
		web.Data["IsAdmin"] = web.Doer.IsAdmin
		web.Data["Link"] = web.Link
		web.Data["PageData"] = web.PageData
		if strings.HasPrefix(web.Req.URL.Path, manage) {
			web.SetPathParam("enterprise", target.Slug)
			enterprise.Load(web)
		} else {
			web.SetPathParam("org", "org3")
			context.OrgAssignment(context.OrgAssignmentOptions{RequireOwner: true})(web)
		}
		require.False(t, web.Written())
		return web, resp
	}

	web, resp := request(1, settings+"?target=DESIGN&return_to=https://example.org")
	enterprise.Transfers(web)
	require.Equal(t, http.StatusOK, resp.Code)
	body := resp.Body.String()
	assert.True(t, strings.Contains(body, `class="active item" href="`+settings+`"`))
	assert.True(t, strings.Contains(body, `action="`+settings+`/preview"`))
	assert.True(t, strings.Contains(body, `value="design" selected`))
	assert.False(t, strings.Contains(body, `href="https://example.org"`))

	t.Run("switch direction", func(t *testing.T) {
		web, resp := request(1, settings+"?direction=detach&target=design")
		enterprise.Transfers(web)
		require.Equal(t, http.StatusOK, resp.Code)
		assert.Equal(t, true, web.Data["Detach"])
		assert.True(t, strings.Contains(resp.Body.String(), `name="org_name" value="org3"`))
		assert.False(t, strings.Contains(resp.Body.String(), `name="target"`))

		// Leaving the incoming view must not reuse an organization from another enterprise.
		web, resp = request(1, manage+"?target=design&org_name=org3&direction=move&editing_org=1&org_page=8")
		enterprise.Transfers(web)
		require.Equal(t, http.StatusOK, resp.Code)
		assert.Equal(t, "", web.Data["OrgName"])
		assert.Equal(t, "", web.Data["TargetSlug"])
		assert.False(t, strings.Contains(resp.Body.String(), `value="org3"`))

		web, resp = request(1, manage+"?outgoing=1&detach=1&direction=incoming&org_page=8&origin=overview")
		enterprise.Transfers(web)
		require.Equal(t, http.StatusOK, resp.Code)
		assert.Equal(t, true, web.Data["Incoming"])
		assert.Equal(t, false, web.Data["Detach"])
		assert.True(t, strings.Contains(resp.Body.String(), `value="org3"`))
		assert.True(t, strings.Contains(resp.Body.String(), `name="target" value="design"`))
	})

	t.Run("picker pagination", func(t *testing.T) {
		defer test.MockVariableValue(&setting.UI.User.OrgPagingNum, 1)()
		require.NoError(t, db.Insert(ctx,
			&enterprise_model.Enterprise{Slug: "archived", Name: "Archived", Suspended: true},
			&enterprise_model.Enterprise{Slug: "zebra", Name: "Zebra"},
		))
		web, resp := request(1, settings+"?pick_target_page=2")
		enterprise.Transfers(web)
		require.Equal(t, http.StatusOK, resp.Code)
		body := resp.Body.String()
		assert.True(t, strings.Contains(body, `value="zebra"`))
		assert.True(t, strings.Contains(body, `name="target_page" value="2"`))
		assert.True(t, strings.Contains(body, `name="pick_target_page" value="1"`))

		web, resp = request(1, manage+"?target=design&pick_org_page=2&origin=overview")
		enterprise.Transfers(web)
		require.Equal(t, http.StatusOK, resp.Code)
		body = resp.Body.String()
		assert.True(t, strings.Contains(body, `name="org_page" value="2"`))
		assert.True(t, strings.Contains(body, `name="target" value="design"`))
		assert.True(t, strings.Contains(body, `name="origin" value="overview"`))
	})

	// An owner of the organization may not have access to the enterprise.
	web, resp = request(2, settings)
	enterprise.Transfers(web)
	require.Equal(t, http.StatusOK, resp.Code)
	assert.Equal(t, true, web.Data["TransferHidden"])
	assert.False(t, strings.Contains(resp.Body.String(), "Studio"))
	choices, _, err := enterprise_service.TransferSources(ctx, web.Doer, source.ID, 0, false, db.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, choices)
	require.NoError(t, enterprise_service.AddMember(ctx, admin, source.ID, web.Doer.ID, enterprise_model.RoleAdmin))
	choices, _, err = enterprise_service.TransferSources(ctx, web.Doer, source.ID, 0, false, db.ListOptions{})
	require.NoError(t, err)
	require.Len(t, choices, 1)
	assert.Equal(t, "org3", choices[0].Name)
	assert.Equal(t, "Studio", choices[0].EnterpriseName)

	web, resp = request(1, manage+"?target=design&origin=overview&return_to=https://example.org")
	enterprise.Transfers(web)
	require.Equal(t, http.StatusOK, resp.Code)
	body = resp.Body.String()
	assert.True(t, strings.Contains(body, `value="org3"`))
	assert.True(t, strings.Contains(body, `href="`+target.Link()+`"`))
	assert.True(t, strings.Contains(body, `name="origin" value="overview"`))

	web, resp = request(1, settings+"/preview?org_name=org6&target=design")
	enterprise.PreviewTransfer(web)
	require.Equal(t, http.StatusNotFound, resp.Code)
	web, resp = request(1, "POST "+settings)
	contexttest.MockRequestPostForm(web.Req, url.Values{
		"org_id": {"6"}, "from_id": {"0"}, "to_id": {strconv.FormatInt(target.ID, 10)},
	})
	enterprise.RequestTransfer(web)
	require.Equal(t, http.StatusNotFound, resp.Code)

	web, resp = request(1, settings+"/preview?target=design")
	enterprise.PreviewTransfer(web)
	require.Equal(t, http.StatusOK, resp.Code)
	assert.True(t, strings.Contains(resp.Body.String(), `action="`+settings+`"`))
	assert.True(t, strings.Contains(resp.Body.String(), `href="`+settings+`?target=design"`))

	other, err := enterprise_service.RequestTransfer(ctx, admin, 6, target.ID)
	require.NoError(t, err)
	web, resp = request(1, settings+"/"+strconv.FormatInt(other.ID, 10))
	web.SetPathParam("transferid", strconv.FormatInt(other.ID, 10))
	enterprise.ReviewTransfer(web)
	require.Equal(t, http.StatusNotFound, resp.Code)

	// The redirect must be calculated with the new owner's web path.
	_, err = db.GetEngine(ctx).ID(3).Cols("visibility").Update(&user_model.User{Visibility: structs.VisibleTypePrivate})
	require.NoError(t, err)
	web, resp = request(1, "POST "+settings)
	contexttest.MockRequestPostForm(web.Req, url.Values{
		"org_id": {"3"}, "from_id": {strconv.FormatInt(source.ID, 10)}, "to_id": {strconv.FormatInt(target.ID, 10)},
	})
	enterprise.RequestTransfer(web)
	require.Equal(t, http.StatusOK, resp.Code)
	entry, err := enterprise_service.PendingPortalTransfer(ctx, admin, 3, target.ID)
	require.NoError(t, err)
	require.NotNil(t, entry)
	id := strconv.FormatInt(entry.ID, 10)
	assert.JSONEq(t, `{"redirect":"`+source.Link()+`/orgs/org3/-/org/settings/enterprise/`+id+`"}`, resp.Body.String())
	web, resp = request(1, settings)
	enterprise.Transfers(web)
	require.Equal(t, http.StatusOK, resp.Code)
	assert.Equal(t, int64(1), web.Data["PendingTransfers"])
	assert.False(t, strings.Contains(resp.Body.String(), "org6"))

	web, resp = request(1, manage+"/"+id+"?page=2&origin=overview")
	web.SetPathParam("transferid", id)
	enterprise.ReviewTransfer(web)
	require.Equal(t, http.StatusOK, resp.Code)
	body = resp.Body.String()
	assert.True(t, strings.Contains(body, `href="`+manage+`?origin=overview&amp;page=2#requests"`))
	assert.True(t, strings.Contains(body, `value="reject" data-modal-confirm=`))
	assert.True(t, strings.Contains(body, `value="cancel" data-modal-confirm=`))

	web, resp = request(1, "POST "+settings+"/"+id)
	web.SetPathParam("transferid", id)
	contexttest.MockRequestPostForm(web.Req, url.Values{"action": {"accept"}, "return_to": {"https://example.org"}})
	enterprise.DecideTransfer(web)
	require.Equal(t, http.StatusOK, resp.Code)
	assert.JSONEq(t, `{"redirect":"`+target.Link()+`/orgs/org3/-/org/settings/enterprise?history=1"}`, resp.Body.String())
}
