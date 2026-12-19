// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/session"
	"gitea.dev/modules/templates"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const adminPricePath = "/-/AdminTools/prices"

func renderPrices(t *testing.T, adminPage bool, userID int64, query string) string {
	t.Helper()
	path := "/-/prices"
	if adminPage {
		path = adminPricePath
	}
	ctx, resp := contexttest.MockContext(t, path+query, contexttest.MockContextOption{
		Render: templates.PageRenderer(), SessionStore: session.NewMockMemStore("prices"),
	})
	if userID != 0 {
		contexttest.LoadUser(t, ctx, userID)
		ctx.Data["SignedUser"], ctx.Data["IsSigned"], ctx.Data["IsAdmin"] = ctx.Doer, true, ctx.Doer.IsAdmin
	}
	ctx.Link, ctx.Data["Link"], ctx.Data["PageData"] = path, path, ctx.PageData
	if adminPage {
		Prices(ctx)
	} else {
		PublicPrices(ctx)
		assert.NotContains(t, ctx.Data, "PriceVersion")
	}
	require.Equal(t, http.StatusOK, resp.Code)
	html := resp.Body.String()
	require.Contains(t, html, "</html>")
	assert.NotContains(t, html, "#ZgotmplZ")
	assert.Contains(t, html, "prices.runner_scope")
	return html
}

func TestPricesEdit(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, resp := contexttest.MockContext(t, adminPricePath)
	contexttest.LoadUser(t, ctx, 2)
	Prices(ctx)
	assert.Equal(t, http.StatusNotFound, resp.Code)
	page := renderPrices(t, true, 1, "")
	assert.Contains(t, page, `name="version" value="0"`)
	assert.Contains(t, page, "/-/AdminTools/cloud-runners?tab=pricing")
	assert.Contains(t, page, "/-/AdminTools/quotas?tab=policies")
	assert.Contains(t, page, "prices.none")
	initial, err := quota.PricesAt(ctx, time.Now())
	require.NoError(t, err)
	assert.EqualValues(t, quota.BillingGB, initial.EgressLimitBytes)
	assert.EqualValues(t, quota.CNYUnit, initial.EgressGBMicros)
	form := url.Values{
		"version": {"0"}, "runner_seconds": {"0.123456"}, "runner_egress_bytes": {"1.75"},
		"storage_byte_seconds": {"0.000001"}, "upload_bytes": {"0"}, "download_bytes": {"0.2"},
		"egress_limit_gb": {"0.5"}, "reason": {"测试资源定价"},
	}
	post := func(userID int64, status int) string {
		t.Helper()
		web, response := contexttest.MockContext(t, "POST "+adminPricePath+"?version=0&egress_limit_gb=1")
		contexttest.LoadUser(t, web, userID)
		contexttest.MockRequestPostForm(web.Req, form)
		PricesPost(web)
		require.Equal(t, status, response.Code, response.Body.String())
		return response.Body.String()
	}
	post(2, http.StatusForbidden)
	for _, tc := range []struct{ field, value, message string }{
		{"runner_seconds", "-1", "invalid_rate"}, {"upload_bytes", "1e2", "invalid_rate"},
		{"download_bytes", "0.0000001", "invalid_rate"}, {"runner_egress_bytes", "", "invalid_rate"},
		{"egress_limit_gb", "0", "invalid_limit"}, {"egress_limit_gb", "9223372036.854776", "invalid_limit"},
		{"egress_limit_gb", "-0.5", "invalid_limit"}, {"reason", "  ", "invalid_reason"},
	} {
		saved := form.Get(tc.field)
		form.Set(tc.field, tc.value)
		assert.Contains(t, post(1, http.StatusBadRequest), "prices."+tc.message)
		form.Set(tc.field, saved)
	}
	form.Del("version")
	assert.Contains(t, post(1, http.StatusBadRequest), "prices.conflict")
	form.Set("version", "0")
	assert.Contains(t, post(1, http.StatusOK), adminPricePath)
	assert.Contains(t, post(1, http.StatusConflict), "prices.conflict")
	card, err := quota.PricesAt(ctx, time.Now())
	require.NoError(t, err)
	assert.EqualValues(t, 500_000_000, card.EgressLimitBytes)
	assert.EqualValues(t, 123_456, card.RunnerHourlyMicros)
	assert.EqualValues(t, 1_750_000, card.EgressGBMicros)
	assert.EqualValues(t, 1, card.StorageGBHourMicros)
	assert.EqualValues(t, 200_000, card.DownloadGBMicros)
	assert.Zero(t, card.UploadGBMicros)
	change := unittest.AssertExistsAndLoadBean(t, &quota.PolicyChange{Action: "pricing.update", ActorID: 1})
	assert.Equal(t, "测试资源定价", change.Reason)
	adminPage := renderPrices(t, true, 1, "")
	assert.Contains(t, adminPage, `value="0.5"`)
	assert.Contains(t, adminPage, `name="version" value="`+strconv.FormatInt(card.ID, 10)+`"`)
	for _, userID := range []int64{0, 2} {
		public := renderPrices(t, false, userID, "")
		assert.Contains(t, public, "0.123456")
		assert.Contains(t, public, "0.000001")
		assert.NotContains(t, public, `name="egress_limit_gb"`)
		assert.NotContains(t, public, "测试资源定价")
	}
}

func TestPublicPrices(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	account := &cloudrunner.Account{Enabled: true, Name: "private-account", EncryptedSecret: "private-secret"}
	require.NoError(t, db.Insert(ctx, account))
	for i := range pricePageSize + 1 {
		quote := &cloudrunner.Pool{AccountID: account.ID, Label: fmt.Sprintf("runner-%02d", i), Name: "private-pool",
			Currency: "CNY", Enabled: true, PriceMode: "aligned", HourlyMicros: 123_789, AlignedMicros: 7_500_000}
		require.NoError(t, db.Insert(ctx, quote))
	}
	for i, cost := range []int64{400_000, 600_000} {
		require.NoError(t, db.Insert(ctx, &cloudrunner.Pool{
			AccountID: account.ID, Label: fmt.Sprintf("private-label-%d", i), Name: "private-pool", BillingGroup: "linux",
			Enabled: true, Currency: "CNY", HourlyMicros: cost, LongHourlyMicros: cost * 2, AllowLong: true,
			PriceMode: "markup", MarkupBPS: 2500, EgressCostMicros: 789_123,
		}))
	}
	full := renderPrices(t, false, 2, "")
	assert.Contains(t, full, "page=2")
	assert.Contains(t, full, "runner-00")
	assert.NotContains(t, full, "runner-20")
	assert.Contains(t, full, "prices.unavailable")
	assert.NotContains(t, full, "private-")
	assert.NotContains(t, full, "0.123789")
	assert.NotContains(t, full, "0.789123")
	next := renderPrices(t, false, 2, "?page=2")
	assert.Contains(t, next, "runner-20")
	assert.NotContains(t, next, "runner-00")
	for _, edit := range []bool{true, false} {
		html := renderPrices(t, edit, 1, "?q=LINUX")
		assert.Contains(t, html, "<code>linux</code>")
		assert.Contains(t, html, "<td>0.75</td>")
		assert.Contains(t, html, "<td>1.5</td>")
		assert.NotContains(t, html, "runner-00")
		assert.NotContains(t, html, "private-")
	}
}
