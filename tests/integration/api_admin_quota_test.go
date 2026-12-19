// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	auth_model "gitea.dev/models/auth"
	api "gitea.dev/modules/structs"
	"gitea.dev/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAPIAdminQuota(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	const base = "/api/v1/admin/quotas"
	const usage = base + "/usage?owner_id=2"
	const policy = base + "/policies/runner_seconds?owner_id=2"
	const events = base + "/events?owner_id=2"
	regular := getUserToken(t, "user2", auth_model.AccessTokenScopeAll)
	session := loginUser(t, "user1")
	read := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeReadAdmin)
	write := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteAdmin)
	MakeRequest(t, NewRequest(t, "GET", usage), http.StatusUnauthorized)
	MakeRequest(t, NewRequest(t, "GET", usage).AddTokenAuth(regular), http.StatusForbidden)
	rule := api.SetQuotaPolicyOption{Mode: "hard", Limit: new(int64(120)), ItemLimit: new(int64(60)), Reason: "test quota"}
	MakeRequest(t, NewRequestWithJSON(t, "PUT", policy, rule).AddTokenAuth(read), http.StatusForbidden)
	for _, selector := range []string{"", "?site=true&owner_id=2", "?owner_id=0", "?owner_id=2&owner_id=3"} {
		req := NewRequestWithJSON(t, "PUT", base+"/policies/runner_seconds"+selector, rule).AddTokenAuth(write)
		MakeRequest(t, req, http.StatusBadRequest)
	}
	MakeRequest(t, NewRequestWithJSON(t, "PUT", policy, rule).AddTokenAuth(write), http.StatusNoContent)
	rule.ItemLimit = nil
	MakeRequest(t, NewRequestWithJSON(t, "PUT", policy, rule).AddTokenAuth(write), http.StatusNoContent)
	resp := MakeRequest(t, NewRequest(t, "GET", usage).AddTokenAuth(read), http.StatusOK)
	summary := DecodeJSON(t, resp, api.QuotaUsageSummary{})
	require.EqualValues(t, 2, summary.OwnerID)
	var limit int64
	for _, row := range summary.Usage {
		if row.Resource == "runner_seconds" {
			limit = row.Limit
			assert.True(t, row.Hard)
			assert.EqualValues(t, 60, row.ItemLimit)
		}
	}
	assert.Equal(t, *rule.Limit, limit)

	entry := api.AddQuotaEventOption{
		Key: "v1-task-42", ActorID: 1, Resource: "runner_seconds", Amount: 75,
		At: time.Date(2025, 5, 10, 12, 0, 0, 0, time.UTC), Reason: "missing report",
	}
	MakeRequest(t, NewRequestWithJSON(t, "POST", events, entry).AddTokenAuth(write), http.StatusBadRequest)
	entry.ActorID = 2
	for range 2 {
		MakeRequest(t, NewRequestWithJSON(t, "POST", events, entry).AddTokenAuth(write), http.StatusNoContent)
	}
	entry.Amount++
	MakeRequest(t, NewRequestWithJSON(t, "POST", events, entry).AddTokenAuth(write), http.StatusConflict)
	req := NewRequest(t, "GET", events+"&month=2025-05&resource=runner_seconds&limit=1").AddTokenAuth(read)
	resp = MakeRequest(t, req, http.StatusOK)
	assert.Equal(t, "1", resp.Header().Get("X-Total-Count"))
	entries := DecodeJSON(t, resp, []api.QuotaEvent{})
	require.Len(t, entries, 1)
	assert.EqualValues(t, 2, entries[0].ActorID)
	assert.Equal(t, "75", entries[0].AmountExact)
	reverse := api.ReverseQuotaEventOption{Reason: "measured twice"}
	path := fmt.Sprintf("%s/events/%d/reverse", base, entries[0].ID)
	MakeRequest(t, NewRequestWithJSON(t, "POST", path+"?owner_id=3", reverse).AddTokenAuth(write), http.StatusNotFound)
	MakeRequest(t, NewRequestWithJSON(t, "POST", path+"?owner_id=2", reverse).AddTokenAuth(write), http.StatusNoContent)
	req = NewRequest(t, "GET", base+"/audit?owner_id=2&limit=1").AddTokenAuth(read)
	resp = MakeRequest(t, req, http.StatusOK)
	changes := DecodeJSON(t, resp, []api.QuotaPolicyChange{})
	require.Len(t, changes, 1)
	assert.Equal(t, "usage.reverse", changes[0].Action)
	assert.EqualValues(t, 1, changes[0].ActorID)
	assert.Equal(t, reverse.Reason, changes[0].Reason)
	assert.Equal(t, entry.At, changes[0].EffectiveAt)
	assert.Contains(t, changes[0].Before, "runner_seconds=75")
	assert.Contains(t, changes[0].After, "runner_seconds=0")
	MakeRequest(t, NewRequest(t, "GET", events+"&object_id=20").AddTokenAuth(read), http.StatusBadRequest)
	MakeRequest(t, NewRequest(t, "GET", events+"&object_kind=task&object_id=20").AddTokenAuth(read), http.StatusOK)

	const storage = base + "/policies/storage_byte_seconds?owner_id=2"
	const large = "13392000000000000000"
	payload := map[string]string{"mode": "hard", "limit_exact": large, "reason": "large storage allowance"}
	MakeRequest(t, NewRequestWithJSON(t, "PUT", storage, payload).AddTokenAuth(write), http.StatusNoContent)
	charge := map[string]string{
		"key": "storage-api", "resource": "storage_byte_seconds", "amount_exact": large,
		"at": "2025-05-10T12:00:00Z", "reason": "storage rebuild",
	}
	MakeRequest(t, NewRequestWithJSON(t, "POST", events, charge).AddTokenAuth(write), http.StatusNoContent)
	req = NewRequest(t, "GET", events+"&month=2025-05&resource=storage_byte_seconds&source=manual").AddTokenAuth(read)
	entries = DecodeJSON(t, MakeRequest(t, req, http.StatusOK), []api.QuotaEvent{})
	require.Len(t, entries, 1)
	assert.Equal(t, large, entries[0].AmountExact)

	const grants = base + "/grants?owner_id=2"
	MakeRequest(t, NewRequest(t, "GET", grants+"&status=pending").AddTokenAuth(read), http.StatusBadRequest)
	adjust := map[string]any{"resource": "runner_seconds", "amount": 30, "reason": "release build"}
	MakeRequest(t, NewRequestWithJSON(t, "POST", grants, adjust).AddTokenAuth(write), http.StatusBadRequest)
	adjust["direct"] = false
	MakeRequest(t, NewRequestWithJSON(t, "POST", grants, adjust).AddTokenAuth(write), http.StatusBadRequest)
	adjust["direct"] = true
	MakeRequest(t, NewRequestWithJSON(t, "POST", grants, adjust).AddTokenAuth(read), http.StatusForbidden)
	resp = MakeRequest(t, NewRequestWithJSON(t, "POST", grants, adjust).AddTokenAuth(write), http.StatusCreated)
	direct := DecodeJSON(t, resp, api.QuotaGrant{})
	assert.Equal(t, "approved", direct.Status)
	assert.EqualValues(t, 1, direct.ActorID)
	req = NewRequest(t, "GET", grants).AddTokenAuth(read)
	resp = MakeRequest(t, req, http.StatusOK)
	assert.Equal(t, "1", resp.Header().Get("X-Total-Count"))
	rows := DecodeJSON(t, resp, []api.QuotaGrant{})
	require.Len(t, rows, 1)
	assert.Equal(t, direct.ID, rows[0].ID)

	review := fmt.Sprintf("%s/grants/%d/review?owner_id=2", base, direct.ID)
	for _, decision := range []string{"approved", "rejected"} {
		form := api.ReviewQuotaGrantOption{Decision: decision, Reason: "not an enterprise approval"}
		MakeRequest(t, NewRequestWithJSON(t, "POST", review, form).AddTokenAuth(write), http.StatusForbidden)
	}
	revoke := api.ReviewQuotaGrantOption{Decision: "revoked", Reason: "release complete"}
	MakeRequest(t, NewRequestWithJSON(t, "POST", review, revoke).AddTokenAuth(write), http.StatusNoContent)
	req = NewRequest(t, "GET", grants+"&status=revoked").AddTokenAuth(read)
	rows = DecodeJSON(t, MakeRequest(t, req, http.StatusOK), []api.QuotaGrant{})
	require.Len(t, rows, 1)
	assert.Equal(t, direct.ID, rows[0].ID)
	assert.Equal(t, "revoked", rows[0].Status)
}
