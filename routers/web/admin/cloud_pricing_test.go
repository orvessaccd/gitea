// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/json"
	"gitea.dev/modules/templates"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const cloudPricingURL = "/-/AdminTools/cloud-runners?tab=pricing"

func postCloudPrices(t *testing.T, path string, form url.Values, userID int64) *httptest.ResponseRecorder {
	t.Helper()
	ctx, resp := contexttest.MockContext(t, "POST "+path)
	contexttest.LoadUser(t, ctx, userID)
	contexttest.MockRequestPostForm(ctx.Req, form)
	cloudPricingPost(ctx)
	return resp
}

func TestCloudPricingManualEstimate(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, _ := contexttest.MockContext(t, cloudPricingURL)
	contexttest.LoadUser(t, ctx, 1)
	ctx.Link = ctx.Req.URL.Path
	ctx.Data["Link"] = ctx.Link
	require.NoError(t, cloudPricingPage(ctx))
	ctx.Render = templates.PageRenderer()
	page, err := ctx.RenderToHTML("admin/cloud/pricing", ctx.Data)
	require.NoError(t, err)
	assert.Contains(t, string(page), `data-global-init="mountCloudPricing"`)
	assert.NotContains(t, string(page), "#ZgotmplZ")

	form := url.Values{
		"action": {"estimate"}, "currency": {"CNY"}, "spot": {"0.6"}, "long": {"1.2"},
		"mode": {"markup"}, "markup": {"25"}, "task": {"600"}, "instance": {"720"},
		"egress_cost": {"0.4"}, "egress": {"0.2"},
	}
	assert.Equal(t, http.StatusNotFound, postCloudPrices(t, cloudPricingURL, form, 2).Code)
	response := postCloudPrices(t, cloudPricingURL, form, 1)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var data map[string]any
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &data))
	assert.Equal(t, "0.75", data["poolHourly"])
	assert.Equal(t, "0.75", data["groupHourly"])
	assert.Equal(t, "0.12", data["computeCost"])
	assert.Equal(t, "0.125", data["computeCharge"])
	assert.Equal(t, "0.08", data["egressCost"])
	assert.Equal(t, "0.2", data["egressCharge"])
	assert.Equal(t, "1", data["limitGB"])
	assert.Equal(t, "1", data["egressPrice"])
	assert.Equal(t, "0.2", data["cost"])
	assert.Equal(t, "0.325", data["charge"])
	assert.Equal(t, "0.125", data["difference"])
	assert.NotContains(t, data, "minutes")
	assert.NotContains(t, data, "multiplier")
	form.Set("extended", "1")
	response = postCloudPrices(t, cloudPricingURL, form, 1)
	require.Equal(t, http.StatusOK, response.Code)
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &data))
	assert.Equal(t, "0.32", data["cost"])
	assert.Equal(t, "0.45", data["charge"])
	form.Set("egress_cost", "")
	form.Set("egress", "1.000000001")
	response = postCloudPrices(t, cloudPricingURL, form, 1)
	require.Equal(t, http.StatusOK, response.Code)
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &data))
	assert.Equal(t, true, data["overLimit"])
	assert.Equal(t, false, data["egressCostKnown"])
	assert.Equal(t, "0.24", data["cost"])
	form.Set("currency", "USD")
	assert.Equal(t, http.StatusBadRequest, postCloudPrices(t, cloudPricingURL, form, 1).Code)
	form.Del("currency")
	form.Set("egress", "-0.2")
	assert.Equal(t, http.StatusBadRequest, postCloudPrices(t, cloudPricingURL, form, 1).Code)
	form.Set("egress", "0")
	form.Set("task", "721")
	assert.Equal(t, http.StatusBadRequest, postCloudPrices(t, cloudPricingURL, form, 1).Code)
	form.Set("action", "quote")
	assert.Equal(t, http.StatusBadRequest, postCloudPrices(t, cloudPricingURL, form, 1).Code)
	form.Set("action", "save")
	form.Set("confirmed", "1")
	assert.Equal(t, http.StatusBadRequest, postCloudPrices(t, cloudPricingURL, form, 1).Code)
}

func TestCloudPricingPoolUpdate(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, _ := contexttest.MockContext(t, cloudPricingURL)
	account := &cloudrunner.Account{Name: "disabled", Provider: "aliyun", Revision: 1}
	require.NoError(t, db.Insert(ctx, account))
	pool := &cloudrunner.Pool{
		AccountID: account.ID, Name: "Test pool", Label: "price-runner", BillingGroup: "price-group", Region: "cn-hangzhou", Zone: "cn-hangzhou-k",
		VPC: "vpc-test", SecurityGroup: "sg-test", Subnet: "vsw-test", Image: "img-test", InstanceType: "ecs.c6.large",
		DiskType: "cloud_essd", DiskGiB: 40, MaxConcurrent: 1, JobImage: "ubuntu:24.04",
		PriceMode: "site", Currency: "CNY", HourlyMicros: 600000, FixedMilli: 3500,
	}
	require.NoError(t, cloudrunner.SavePool(ctx, pool))
	require.NoError(t, quota.SavePrices(ctx, 1, quota.RateCard{RunnerHourlyMicros: 1_000_000, EgressGBMicros: 2_000_000, EgressLimitBytes: 500_000_000}, "cloud pricing test"))
	enabled := &cloudrunner.Account{Name: "peer-account", Provider: "aliyun", Enabled: true, Revision: 1}
	require.NoError(t, db.Insert(ctx, enabled))
	peer := *pool
	peer.ID, peer.Revision, peer.AccountID = 0, 0, enabled.ID
	peer.Label, peer.Name, peer.Enabled = "price-peer", "Peer pool", true
	peer.PriceMode, peer.HourlyMicros, peer.MarkupBPS = "markup", 1_000_000, 2000
	require.NoError(t, cloudrunner.SavePool(ctx, &peer))
	path := fmt.Sprintf("%s&pool=%d", cloudPricingURL, pool.ID)
	form := url.Values{
		"revision": {strconv.FormatInt(pool.Revision, 10)}, "currency": {"CNY"}, "action": {"estimate"}, "mode": {"site"},
		"spot": {"0.9"}, "long": {"1.234567"}, "task": {"60"}, "instance": {"120"}, "label": {"ignored"},
		"egress_cost": {"0.2"}, "egress": {"1"},
	}
	response := postCloudPrices(t, path, form, 1)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var data map[string]any
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &data))
	assert.Equal(t, "1", data["poolHourly"])
	assert.Equal(t, "1.2", data["groupHourly"])
	assert.Equal(t, "0.03", data["computeCost"])
	assert.Equal(t, "0.02", data["computeCharge"])
	assert.Equal(t, "0.23", data["cost"])
	assert.Equal(t, "2.02", data["charge"])
	assert.Equal(t, "1.79", data["difference"])
	assert.Equal(t, "0.5", data["limitGB"])
	assert.Equal(t, true, data["overLimit"])

	// Repricing the most expensive pool must also remove its previous price.
	form.Set("revision", strconv.FormatInt(peer.Revision, 10))
	response = postCloudPrices(t, fmt.Sprintf("%s&pool=%d", cloudPricingURL, peer.ID), form, 1)
	require.Equal(t, http.StatusOK, response.Code)
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &data))
	assert.Equal(t, "1", data["groupHourly"])
	form.Set("revision", strconv.FormatInt(pool.Revision, 10))
	form.Set("action", "quote")
	assert.Equal(t, http.StatusBadRequest, postCloudPrices(t, path, form, 1).Code)
	form.Set("action", "save")
	form.Set("mode", "aligned")
	form.Set("base", "1.2")
	form.Set("aligned", "1.125")
	form.Set("fixed", "0")
	assert.Equal(t, http.StatusBadRequest, postCloudPrices(t, path, form, 1).Code)
	unchanged, err := cloudrunner.GetPool(ctx, pool.ID)
	require.NoError(t, err)
	assert.Equal(t, pool.Revision, unchanged.Revision)
	assert.Equal(t, pool.HourlyMicros, unchanged.HourlyMicros)
	form.Set("confirmed", "1")
	response = postCloudPrices(t, path, form, 1)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, http.StatusConflict, postCloudPrices(t, path, form, 1).Code)
	updated, err := cloudrunner.GetPool(ctx, pool.ID)
	require.NoError(t, err)
	assert.Equal(t, pool.Revision+1, updated.Revision)
	assert.Equal(t, pool.Label, updated.Label)
	assert.Equal(t, pool.FixedMilli, updated.FixedMilli)
	assert.EqualValues(t, 200_000, updated.EgressCostMicros)
	assert.Equal(t, pool.BillingGroup, updated.BillingGroup)
	assert.False(t, updated.AllowLong)
	assert.False(t, updated.Enabled)
	assert.Equal(t, "aligned", updated.PriceMode)
	assert.EqualValues(t, 1125000, updated.AlignedMicros)
	assert.EqualValues(t, 1234567, updated.LongHourlyMicros)
	change := unittest.AssertExistsAndLoadBean(t, &quota.PolicyChange{Action: "cloud_runner.pricing", ActorID: 1})
	assert.Contains(t, change.After, "mode=aligned")
	assert.NotContains(t, change.After, pool.VPC)
}

func TestCloudEgressQuantity(t *testing.T) {
	for _, value := range []string{"0", "0.000000001", "0.5", "1", "1.000000001", "9223372036.854775807"} {
		bytes, err := cloudEgressBytes(value)
		require.NoError(t, err)
		assert.Equal(t, value, cloudEgressGB(bytes))
	}
	for _, value := range []string{"-1", "1e6", "0.0000000001", "9223372036.854775808"} {
		_, err := cloudEgressBytes(value)
		assert.Error(t, err)
	}
}
