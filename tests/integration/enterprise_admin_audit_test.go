// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"bytes"
	"net/http"
	"strconv"
	"testing"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/modules/json"
	"gitea.dev/modules/test"
	"gitea.dev/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseAdminAndAudit(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	ctx := t.Context()
	admin := loginUser(t, "user1")
	manager := loginUser(t, "user2")
	security := loginUser(t, "user4")
	member := loginUser(t, "user5")

	const settings = "/-/AdminTools/enterprises"
	member.MakeRequest(t, NewRequest(t, "GET", settings), http.StatusForbidden)
	admin.MakeRequest(t, NewRequestWithValues(t, "POST", settings, map[string]string{
		"max_per_user": "-2",
	}), http.StatusBadRequest)
	admin.MakeRequest(t, NewRequestWithValues(t, "POST", settings, map[string]string{
		"max_per_user": "1", "allow_user_creation": "on",
	}), http.StatusOK)
	cfg, err := enterprise_model.GetSiteConfig(ctx)
	require.NoError(t, err)
	assert.True(t, cfg.AllowUserCreation)
	assert.EqualValues(t, 1, cfg.MaxPerUser)

	ent := &enterprise_model.Enterprise{Slug: "audit-team", Name: "Audit team", CreatorID: 2, TimeZone: "Asia/Shanghai"}
	other := &enterprise_model.Enterprise{Slug: "other-team", Name: "Other team", CreatorID: 1, TimeZone: "UTC"}
	require.NoError(t, db.Insert(ctx, ent, other))
	for id, role := range map[int64]string{2: enterprise_model.RoleOwner, 4: enterprise_model.RoleSecurity, 5: enterprise_model.RoleMember} {
		require.NoError(t, db.Insert(ctx, &enterprise_model.Member{EnterpriseID: ent.ID, UserID: id, Role: role}))
	}
	resp := admin.MakeRequest(t, NewRequest(t, "GET", settings+"?q=audit-team"), http.StatusOK)
	assert.True(t, test.IsNormalPageCompleted(resp.Body.String()))
	assert.Contains(t, resp.Body.String(), ent.Link())
	assert.NotContains(t, resp.Body.String(), other.Link())
	path := ent.Link() + "/audit"
	member.MakeRequest(t, NewRequest(t, "GET", path), http.StatusNotFound)
	security.MakeRequest(t, NewRequest(t, "GET", ent.Link()+"/settings"), http.StatusNotFound)
	resp = manager.MakeRequest(t, NewRequest(t, "GET", path+"?result=denied&actor=user5"), http.StatusOK)
	assert.True(t, test.IsNormalPageCompleted(resp.Body.String()))
	assert.Contains(t, resp.Body.String(), "enterprise.access")
	security.MakeRequest(t, NewRequest(t, "GET", path+"?from=invalid"), http.StatusBadRequest)
	security.MakeRequest(t, NewRequest(t, "GET", path+"/export?from=2026-03-02&through=2026-03-01"), http.StatusBadRequest)

	// Force two batches and ties in the time ordering, with unrelated records interleaved.
	for batch := range 10 {
		rows := make([]*enterprise_model.Audit, 51)
		for i := range rows {
			rows[i] = &enterprise_model.Audit{
				EnterpriseID: ent.ID, ActorID: 2, Action: "test.write", Result: "success",
				Detail: "resource=" + strconv.Itoa(batch*len(rows)+i),
			}
		}
		require.NoError(t, db.Insert(ctx, rows))
		require.NoError(t, enterprise_model.Log(ctx, other.ID, 2, "test.write", "resource=restricted"))
	}
	require.NoError(t, enterprise_model.Log(ctx, ent.ID, 4, "test.write", "resource=other-actor"))
	require.NoError(t, enterprise_model.Log(ctx, ent.ID, 2, "test.other", "resource=other-action"))
	export := path + "/export?actor=user2&action=test.write&result=success&q=resource"
	resp = security.MakeRequest(t, NewRequest(t, "GET", export), http.StatusOK)
	assert.Contains(t, resp.Header().Get("Content-Type"), "application/x-ndjson")
	assert.Contains(t, resp.Header().Get("Content-Disposition"), "audit-team-audit-")
	lines := bytes.Split(bytes.TrimSpace(resp.Body.Bytes()), []byte("\n"))
	require.Equal(t, 510, len(lines))
	seen := make(map[int64]bool)
	for _, line := range lines {
		var event enterprise_model.Audit
		require.NoError(t, json.Unmarshal(line, &event))
		assert.Equal(t, ent.ID, event.EnterpriseID)
		assert.EqualValues(t, 2, event.ActorID)
		assert.Equal(t, "test.write", event.Action)
		assert.False(t, seen[event.ID])
		seen[event.ID] = true
	}
	resp = manager.MakeRequest(t, NewRequest(t, "GET", path+"/export?actor=no-such-actor"), http.StatusOK)
	assert.Empty(t, resp.Body.String())
	member.MakeRequest(t, NewRequest(t, "GET", export), http.StatusNotFound)

	// Site settings and dissolved enterprises remain auditable by site admins only.
	const site = settings + "/audit"
	security.MakeRequest(t, NewRequest(t, "GET", site+"/export"), http.StatusForbidden)
	resp = admin.MakeRequest(t, NewRequest(t, "GET", site+"?enterprise_id=0"), http.StatusOK)
	assert.True(t, test.IsNormalPageCompleted(resp.Body.String()))
	assert.Contains(t, resp.Body.String(), "site.settings")
	assert.NotContains(t, resp.Body.String(), "test.write")
	require.NoError(t, enterprise_model.Log(ctx, other.ID, 1, "enterprise.dissolve", other.Slug))
	_, err = db.DeleteByID[enterprise_model.Enterprise](ctx, other.ID)
	require.NoError(t, err)
	resp = admin.MakeRequest(t, NewRequest(t, "GET", site+"/export?action=enterprise.dissolve"), http.StatusOK)
	assert.Contains(t, resp.Body.String(), other.Slug)
	assert.NotContains(t, resp.Body.String(), "test.write")
	admin.MakeRequest(t, NewRequest(t, "GET", site+"?enterprise_id=-1"), http.StatusBadRequest)
}
