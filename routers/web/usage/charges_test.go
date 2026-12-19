// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"encoding/csv"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/json"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCurrencyQuantities(t *testing.T) {
	ctx, _ := contexttest.MockContext(t, "/usage")
	for _, tc := range []struct {
		resource, input, label string
		base                   int64
	}{
		{quota.CNYMicros, "0.000001", "¥0.000001", 1},
		{quota.CNYMicros, "0.1", "¥0.10", 100_000},
		{quota.CNYMicros, "12.345678", "¥12.345678", 12_345_678},
		{quota.CNYMicros, "-0.003", "-¥0.003", -3_000},
		{quota.CNYMicros, "0", "¥0.00", 0},
		{quota.CNYMicros, "9223372036854.775807", "¥9223372036854.775807", math.MaxInt64},
		{quota.RunnerEgressBytes, "1.5", "1.5 GB", 1_500_000_000},
		{quota.RunnerEgressBytes, "750 MB", "750 MB", 750_000_000},
		{quota.RunnerEgressBytes, "1 B", "1 B", 1},
	} {
		value, raw, err := parseQuantity(tc.resource, tc.input)
		require.NoError(t, err, tc.input)
		assert.Empty(t, raw)
		assert.Equal(t, tc.base, value)
		assert.Equal(t, tc.label, format(ctx, tc.resource, strconv.FormatInt(value, 10)))
		roundtrip, _, err := parseQuantity(tc.resource, editAmount(tc.resource, value, raw))
		require.NoError(t, err)
		assert.Equal(t, tc.base, roundtrip)
		assert.Equal(t, "monthly", policyGroup(tc.resource))
	}
	for _, invalid := range []string{"1.0000000", "0.0000001", "1e-6", "9223372036854.775808", "12 B", "1.2 µCNY"} {
		_, _, err := parseQuantity(quota.CNYMicros, invalid)
		require.ErrorIs(t, err, util.ErrInvalidArgument, invalid)
	}
	points := []trendPoint{{Value: 0.000001}}
	assert.Equal(t, "µCNY", scaleChart(ctx, quota.CNYMicros, points))
	assert.InDelta(t, 1, points[0].Value, 1e-8)
	assert.Equal(t, "¥12.34", historyAmount(ctx, quota.CNYMicros, "rule=1.1 mode=hard limit=12340000 share=0"))
	assert.Equal(t, "-¥0.000001", historyAmount(ctx, quota.CNYMicros, "grant=3 amount=-1 exempt=false"))
	assert.Equal(t, "¥2.20", historyAmount(ctx, "", "month=2026-11 cny_micros=2200000"))
}

func TestCurrencyEventVisibility(t *testing.T) {
	event := &quota.Entry{
		ID: 23, ChargeOfID: 15, OwnerID: 3, EnterpriseID: 4, RepoID: 7, TaskID: 8, ActorID: 9, RunnerID: 10,
		Resource: quota.CNYMicros, Source: quota.RunnerEgressBytes, Key: "charge:15:1", Amount: 1_500_000,
		QuantityExact: "3000000000", RawAmount: 3_000_000_000, UnitPriceMicros: 500_000,
	}
	ctx, resp := contexttest.MockContext(t, "/usage")
	row := visibleEvent(scope{Area: site}, event)
	row.prepareDisplay(ctx)
	assert.Equal(t, int64(15), row.ReverseID)
	assert.Equal(t, quota.RunnerEgressBytes, row.ReverseResource)
	assert.Equal(t, "3 GB", row.QuantityLabel)
	assert.Equal(t, "¥0.50/GB", row.PriceLabel)
	assert.Equal(t, "¥1.50", row.Display)
	assert.Equal(t, "usage.resource.runner_egress_bytes", row.SourceLabel)
	f := quota.EventFilter{Resource: quota.CNYMicros}
	require.NoError(t, writeEvents(ctx, scope{Area: enterprise}, f, []*quota.Entry{event}, 1, "json"))
	var rows []eventRow
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &rows))
	require.Len(t, rows, 1)
	assert.Equal(t, "1.5", rows[0].AmountCNY)
	assert.Equal(t, "3000000000", rows[0].QuantityExact)
	assert.Equal(t, "0.5", rows[0].UnitPriceCNY)
	assert.Equal(t, quota.RunnerEgressBytes, rows[0].Source)
	assert.Zero(t, rows[0].ChargeOfID)
	assert.Zero(t, rows[0].RepoID)
	assert.Zero(t, rows[0].TaskID)
	assert.Zero(t, rows[0].RunnerID)
	assert.Zero(t, rows[0].ActorID)
	assert.Empty(t, rows[0].Key)
	ctx, resp = contexttest.MockContext(t, "/usage")
	require.NoError(t, writeEvents(ctx, scope{Area: site}, f, []*quota.Entry{event}, 1, "csv"))
	cells, err := csv.NewReader(resp.Body).ReadAll()
	require.NoError(t, err)
	require.Len(t, cells, 2)
	assert.Equal(t, []string{"1.5", "3000000000", "B", "500000", "0.5", "GB", "15"}, cells[1][22:])
	event.Key = "reverse:charge:23"
	assert.Zero(t, visibleEvent(scope{Area: site}, event).ReverseID)
	event.Amount, event.QuantityExact = 0, "1"
	tiny := visibleEvent(scope{Area: organization}, event)
	tiny.prepareDisplay(ctx)
	assert.Equal(t, "<¥0.000001", tiny.Display)
	assert.Equal(t, "0", tiny.AmountCNY)
	event.Source, event.QuantityExact, event.RawAmount = "storage_byte_seconds", "13392000000000000001", math.MaxInt64
	assert.Equal(t, event.QuantityExact, visibleEvent(scope{Area: enterprise}, event).RawAmount)
	event.Source = "private reason"
	assert.Empty(t, visibleEvent(scope{Area: enterprise}, event).Source)
}

func TestCurrencyUsagePages(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, _ := contexttest.MockContext(t, "POST /usage")
	contexttest.LoadUser(t, ctx, 1)
	a := quota.Account{OwnerID: 2}
	admin := scope{Area: site, Account: a, Policy: a}
	contexttest.MockRequestPostForm(ctx.Req, url.Values{
		"limit": {"10.000001"}, "mode": {"hard"}, "direction": {"increase"}, "amount": {"0.2"},
	})
	require.NoError(t, apply(ctx, admin, "policy", quota.CNYMicros, "CNY budget"))
	require.NoError(t, apply(ctx, admin, "adjust", quota.CNYMicros, "temporary budget"))
	price := int64(500_000)
	e := quota.Event{
		Key: "cloud-egress-123", At: time.Now(), Resource: quota.RunnerEgressBytes, Source: "actions.cloud_egress",
		OwnerID: 2, RepoID: 1, TaskID: 123, Amount: 3_000_000_000, UnitPriceMicros: &price,
	}
	require.NoError(t, quota.Record(ctx, e))
	require.NoError(t, quota.Record(ctx, e))
	for _, tc := range []struct {
		resource string
		want     int64
	}{
		{quota.CNYMicros, 1_500_000}, {quota.RunnerEgressBytes, 3_000_000_000}, {"download_bytes", 0},
	} {
		u, err := quota.GetUsage(ctx, a, tc.resource, "")
		require.NoError(t, err)
		assert.Equal(t, tc.want, u.Used)
	}
	for _, tc := range []struct {
		area, query string
		want        []string
	}{
		{personal, "summary", []string{"¥1.50", "¥10.200001", "¥8.700001", "/-/prices", "usage.cny.scope"}},
		{personal, "events", []string{"¥0.50/GB", "3 GB", "usage.cny.quantity", "usage.cny.original"}},
		{personal, "events&resource=runner_egress_bytes", []string{"usage.egress.source", "usage.egress.scope", "3 GB"}},
		{site, "balances", []string{"¥1.50", "owner=2"}},
		{site, "events&owner=2", []string{"usage.cny.reverse_original", "resource=runner_egress_bytes"}},
		{site, "policies&owner=2", []string{"limit-cny_micros", "limit-runner_egress_bytes", "usage.cny.limit_help"}},
		{site, "adjustments&owner=2", []string{"¥0.20", "usage.unit.cny"}},
		{site, "history&owner=2", []string{"¥10.000001", "¥0.20"}},
	} {
		t.Run(tc.area+"/"+tc.query, func(t *testing.T) {
			web, resp := contexttest.MockContext(t, "/usage?tab="+tc.query)
			web.Link = "/usage"
			web.Data["Link"] = web.Link
			if tc.area == site {
				contexttest.LoadUser(t, web, 1)
			} else {
				contexttest.LoadUser(t, web, 2)
			}
			show(web, tc.area)
			require.Equal(t, http.StatusOK, resp.Code)
			web.Render = templates.PageRenderer()
			page, err := web.RenderToHTML("usage/content", web.Data)
			require.NoError(t, err)
			for _, want := range tc.want {
				assert.Contains(t, string(page), want)
			}
			assert.NotContains(t, string(page), "#ZgotmplZ")
		})
	}
}
