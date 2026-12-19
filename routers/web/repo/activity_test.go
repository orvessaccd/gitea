// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gitea.dev/models/db"
	perm_model "gitea.dev/models/perm"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/cache"
	"gitea.dev/modules/globallock"
	"gitea.dev/modules/json"
	"gitea.dev/modules/setting"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPulseResponsesRecheckUnits(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	c, err := cache.NewStringCache(setting.Cache{})
	require.NoError(t, err)

	request := func(section string, units ...unit.Type) *httptest.ResponseRecorder {
		t.Helper()
		ctx, rec := contexttest.MockContext(t, "/user2/repo1/activity/weekly/data/"+section)
		contexttest.LoadRepo(t, ctx, 1)
		var readable []*repo_model.RepoUnit
		for _, u := range units {
			readable = append(readable, &repo_model.RepoUnit{RepoID: 1, Type: u})
		}
		ctx.Repo.Permission.SetUnitsWithDefaultAccessMode(readable, perm_model.AccessModeRead)
		ctx.Cache = c
		ctx.SetPathParam("period", "weekly")
		ctx.SetPathParam("section", section)
		ActivityData(ctx)
		return rec
	}
	read := func(section string, units ...unit.Type) map[string]any {
		t.Helper()
		rec := request(section, units...)
		if rec.Code == http.StatusAccepted {
			require.Eventually(t, func() bool {
				rec = request(section, units...)
				return rec.Code != http.StatusAccepted
			}, 10*time.Second, 20*time.Millisecond)
		}
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var result map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		return result
	}
	unlock, err := globallock.Lock(t.Context(), "pulse:git:repo:1")
	require.NoError(t, err)
	first := request("code", unit.TypeCode)
	unlock()
	assert.Equal(t, http.StatusAccepted, first.Code)
	assert.Equal(t, "1", first.Header().Get("Retry-After"))
	code := read("code", unit.TypeCode)
	assert.Contains(t, code, "authors")
	assert.Contains(t, code, "commit_count_all")
	assert.NotContains(t, code, "email")
	assert.NotContains(t, code, "Generated")
	full := read("summary", unit.TypeIssues, unit.TypePullRequests, unit.TypeReleases)
	assert.Contains(t, full, "new")
	assert.Contains(t, full, "merged")
	assert.Contains(t, full, "releases")

	issuesOnly := read("summary", unit.TypeIssues)
	assert.Contains(t, issuesOnly, "new")
	assert.Contains(t, issuesOnly, "unresolved")
	assert.Contains(t, issuesOnly, "active_issues")
	assert.NotContains(t, issuesOnly, "merged")
	assert.NotContains(t, issuesOnly, "releases")
	assert.Equal(t, http.StatusNotFound, request("code", unit.TypeIssues).Code)
	assert.Equal(t, http.StatusNotFound, request("opened", unit.TypeIssues).Code)
	assert.Equal(t, http.StatusNotFound, request("summary").Code)
}

func TestPulseInFlightPermissionChange(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, _ := contexttest.MockContext(t, "/user2/repo1/activity/weekly/data/code")
	contexttest.LoadRepo(t, ctx, 1)
	require.True(t, ctx.Repo.Permission.CanRead(unit.TypeCode))
	allowed, err := ctx.CanStillReadActivityCode()
	require.NoError(t, err)
	require.True(t, allowed)

	// The middleware's permission snapshot remains readable after the repo goes private.
	_, err = db.GetEngine(ctx).ID(1).Cols("is_private").Update(&repo_model.Repository{IsPrivate: true})
	require.NoError(t, err)
	require.True(t, ctx.Repo.Permission.CanRead(unit.TypeCode))
	allowed, err = ctx.CanStillReadActivityCode()
	require.NoError(t, err)
	assert.False(t, allowed)

	// An authenticated owner must also lose access if the code unit is disabled.
	contexttest.LoadUser(t, ctx, 2)
	contexttest.LoadRepo(t, ctx, 1)
	allowed, err = ctx.CanStillReadActivityCode()
	require.NoError(t, err)
	require.True(t, allowed)
	_, err = db.GetEngine(ctx).Where("repo_id = ? AND type = ?", 1, unit.TypeCode).Delete(&repo_model.RepoUnit{})
	require.NoError(t, err)
	allowed, err = ctx.CanStillReadActivityCode()
	require.NoError(t, err)
	assert.False(t, allowed)
}
