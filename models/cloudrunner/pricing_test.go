// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner_test

import (
	"math"
	"testing"

	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPriceDecimalUnits(t *testing.T) {
	for _, tc := range []struct {
		parse  func(string) (int64, error)
		format func(int64) string
		input  string
		value  int64
		text   string
	}{
		{cloudrunner.ParseMicros, cloudrunner.FormatMicros, " 0.000001 ", 1, "0.000001"},
		{cloudrunner.ParseMicros, cloudrunner.FormatMicros, "9223372036854.775807", math.MaxInt64, "9223372036854.775807"},
		{cloudrunner.ParseMicros, cloudrunner.FormatMicros, "0", 0, "0"},
		{cloudrunner.ParseMilli, cloudrunner.FormatMilli, "1.375", 1375, "1.375"},
		{cloudrunner.ParseMilli, cloudrunner.FormatMilli, "10.000", 10_000, "10"},
		{cloudrunner.ParsePercent, cloudrunner.FormatPercent, "15.25", 1525, "15.25"},
		{cloudrunner.ParsePercent, cloudrunner.FormatPercent, "0.50", 50, "0.5"},
	} {
		n, err := tc.parse(tc.input)
		require.NoError(t, err)
		assert.Equal(t, tc.value, n)
		assert.Equal(t, tc.text, tc.format(n))
	}
	assert.Equal(t, "-9223372036854.775808", cloudrunner.FormatMicros(math.MinInt64))
	for _, input := range []string{"", "1e6", "0.0000001", "1.2.3", "-0.3", "+2", "NaN", "9223372036854.775808"} {
		_, err := cloudrunner.ParseMicros(input)
		require.ErrorIs(t, err, util.ErrInvalidArgument, input)
	}
	_, err := cloudrunner.ParseMilli("1.0001")
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	_, err = cloudrunner.ParsePercent("1.001")
	require.ErrorIs(t, err, util.ErrInvalidArgument)
}

func TestLeaseAndEstimatePrices(t *testing.T) {
	for _, tc := range []struct {
		name, mode                                 string
		extended                                   bool
		milli, cost, targetHourly, target, seconds int64
		minutes                                    string
	}{
		{"site labels", "site", false, 1500, 1_000_000, 2_250_000, 750_000, 1800, "30"},
		{"markup", "markup", false, 2000, 1_000_000, 3_000_000, 1_000_000, 2400, "40"},
		{"long markup", "markup", true, 2500, 1_250_000, 3_750_000, 1_250_000, 3000, "50"},
		{"fixed", "fixed", false, 875, 1_000_000, 1_312_500, 437_500, 1050, "17.5"},
		{"aligned", "aligned", false, 1400, 1_000_000, 2_100_000, 700_000, 1680, "28"},
		{"long aligned", "aligned", true, 1400, 1_250_000, 2_100_000, 700_000, 1680, "28"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := cloudrunner.Pool{
				HourlyMicros: 2_400_000, LongHourlyMicros: 3_000_000, AllowLong: true, PriceMode: tc.mode,
				BaseMicros: 1_500_000, MarkupBPS: 2500, FixedMilli: 875, AlignedMicros: 2_100_000,
			}
			require.NoError(t, cloudrunner.ValidatePricing(&pool))
			price, err := cloudrunner.ResolvePrice(&pool, tc.extended)
			require.NoError(t, err)
			if tc.mode == "site" {
				assert.Equal(t, cloudrunner.SiteMultiplier, price.MultiplierMilli)
			} else {
				assert.Equal(t, tc.milli, price.MultiplierMilli)
				assert.Equal(t, tc.targetHourly, price.TargetHourlyMicros)
			}
			// Five minutes boot/idle plus twenty minutes of actual execution.
			result, err := cloudrunner.Estimate(&pool, tc.extended, 1500, 1200, 1500)
			require.NoError(t, err)
			assert.True(t, result.HasTarget)
			assert.Equal(t, price.HourlyMicros, result.HourlyMicros)
			assert.Equal(t, tc.milli, result.MultiplierMilli)
			assert.Equal(t, tc.cost, result.CloudCostMicros)
			assert.Equal(t, tc.targetHourly, result.TargetHourlyMicros)
			assert.Equal(t, tc.target, result.TargetMicros)
			assert.Equal(t, tc.target-tc.cost, result.DifferenceMicros)
			assert.Equal(t, tc.seconds, result.QuotaSeconds)
			assert.Equal(t, tc.minutes, result.QuotaMinutes)
		})
	}
}

func TestLowPriceRounding(t *testing.T) {
	pool := &cloudrunner.Pool{PriceMode: "markup", HourlyMicros: 1, MarkupBPS: 1, BaseMicros: 3}
	result, err := cloudrunner.Estimate(pool, false, 7200, 7200, 0)
	require.NoError(t, err)
	// 1.0001 micros per hour at a 3 micro baseline. Using the rounded hourly
	// display amount here would incorrectly charge 667 rather than 333.
	assert.EqualValues(t, 333, result.MultiplierMilli)
	assert.EqualValues(t, 2, result.TargetHourlyMicros)
	assert.EqualValues(t, 3, result.TargetMicros)
	assert.EqualValues(t, 2, result.CloudCostMicros)
	assert.EqualValues(t, 2397, result.QuotaSeconds)
	assert.Equal(t, "39.95", result.QuotaMinutes)
	pool.BaseMicros = 1_000_000
	price, err := cloudrunner.ResolvePrice(pool, false)
	require.NoError(t, err)
	assert.EqualValues(t, 1, price.MultiplierMilli)
	pool.PriceMode, pool.AlignedMicros, pool.BaseMicros = "aligned", 3, 2000
	price, err = cloudrunner.ResolvePrice(pool, false)
	require.NoError(t, err)
	assert.EqualValues(t, 2, price.MultiplierMilli)
}

func TestPriceAdmissionAndPreview(t *testing.T) {
	pool := &cloudrunner.Pool{PriceMode: "site", HourlyMicros: 1, LongHourlyMicros: 24}
	require.NoError(t, cloudrunner.ValidatePricing(pool))
	_, err := cloudrunner.ResolvePrice(pool, true)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	result, err := cloudrunner.Estimate(pool, true, 61, 60, 0)
	require.NoError(t, err)
	assert.False(t, result.HasTarget)
	assert.EqualValues(t, 1, result.CloudCostMicros)
	assert.Zero(t, result.QuotaSeconds)
	assert.Zero(t, result.DifferenceMicros)
	_, err = cloudrunner.Estimate(pool, false, 60, 61, 1000)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	_, err = cloudrunner.Estimate(pool, false, 60, 59, cloudrunner.SiteMultiplier)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	for _, invalid := range []*cloudrunner.Pool{
		nil,
		{PriceMode: "site"},
		{PriceMode: "site", HourlyMicros: 1, AllowLong: true},
		{PriceMode: "markup", HourlyMicros: 1, Currency: "USD"},
		{PriceMode: "markup", HourlyMicros: 1, BaseMicros: 1, MarkupBPS: -1},
		{PriceMode: "fixed", HourlyMicros: 1, FixedMilli: 1_000_001},
		{PriceMode: "aligned", HourlyMicros: 1, BaseMicros: 1},
		{PriceMode: "other", HourlyMicros: 1},
	} {
		require.ErrorIs(t, cloudrunner.ValidatePricing(invalid), util.ErrInvalidArgument)
	}
}

func TestRetailHourlyRates(t *testing.T) {
	for _, tc := range []struct {
		name, mode              string
		extended                bool
		site, base, fixed, want int64
	}{
		{"site", "site", false, 580_000, 900_000, 0, 580_000},
		{"site fallback", "site", true, 0, 0, 0, 1_800_000},
		{"fixed base", "fixed", false, 500_000, 700_000, 1750, 1_225_000},
		{"fixed site", "fixed", false, 500_000, 0, 1750, 875_000},
		{"fixed cost", "fixed", false, 0, 0, 1750, 1_050_000},
		{"fixed free", "fixed", false, 0, 0, 0, 0},
		{"markup", "markup", false, 500_000, 0, 0, 750_000},
		{"long markup", "markup", true, 0, 0, 0, 2_250_000},
		{"aligned", "aligned", false, 0, 0, 0, 1_450_000},
		{"aligned long", "aligned", true, 800_000, 0, 0, 1_450_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := &cloudrunner.Pool{
				Currency: "CNY", HourlyMicros: 600_000, LongHourlyMicros: 1_800_000,
				PriceMode: tc.mode, BaseMicros: tc.base, FixedMilli: tc.fixed, MarkupBPS: 2500, AlignedMicros: 1_450_000,
			}
			require.NoError(t, cloudrunner.ValidatePricing(pool))
			retail, err := cloudrunner.RetailHourlyMicrosAt(pool, tc.extended, tc.site)
			require.NoError(t, err)
			assert.Equal(t, tc.want, retail)
			_, err = cloudrunner.ProcurementHourlyMicros(pool, true)
			require.ErrorIs(t, err, util.ErrInvalidArgument)
			pool.AllowLong = true
			hourly, err := cloudrunner.ProcurementHourlyMicros(pool, true)
			require.NoError(t, err)
			assert.Equal(t, pool.LongHourlyMicros, hourly)
		})
	}
}

func TestCloudRetailRateCard(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	pool := &cloudrunner.Pool{Currency: "CNY", PriceMode: "site", HourlyMicros: 340_000}
	before, err := cloudrunner.RetailHourlyMicros(ctx, pool, false)
	require.NoError(t, err)
	assert.Equal(t, pool.HourlyMicros, before)
	require.NoError(t, db.Insert(ctx, &quota.RateCard{EffectiveUnix: 1, RunnerHourlyMicros: 750_000}))
	after, err := cloudrunner.RetailHourlyMicros(ctx, pool, false)
	require.NoError(t, err)
	assert.EqualValues(t, 750_000, after)
	pool.PriceMode, pool.FixedMilli = "fixed", 1500
	fixed, err := cloudrunner.RetailHourlyMicros(ctx, pool, false)
	require.NoError(t, err)
	assert.EqualValues(t, 1_125_000, fixed)
}

func TestCloudEstimateGroupTariff(t *testing.T) {
	// The two clouds have different procurement prices. Identical tasks in
	// the same group have identical retail spend and unscaled runner time.
	input := cloudrunner.EstimateInput{
		InstanceSeconds: 2400, TaskSeconds: 1800, RetailHourlyMicros: 1_800_000,
		EgressBytes: 1_500_000_000, EgressCostPerGBMicros: 200_000, EgressPricePerGBMicros: 1_000_000,
	}
	for _, tc := range []struct{ hourly, compute int64 }{
		{900_000, 600_000}, {2_400_000, 1_600_000},
	} {
		pool := &cloudrunner.Pool{Currency: "CNY", HourlyMicros: tc.hourly, PriceMode: "fixed", FixedMilli: 2250}
		result, err := cloudrunner.CloudEstimate(pool, false, input)
		require.NoError(t, err)
		assert.Equal(t, tc.compute, result.ComputeCostMicros)
		assert.EqualValues(t, 900_000, result.ComputeChargeMicros)
		assert.True(t, result.EgressCostKnown)
		assert.EqualValues(t, 300_000, result.EgressCostMicros)
		assert.EqualValues(t, 1_500_000, result.EgressChargeMicros)
		assert.Equal(t, tc.compute+300_000, result.CloudCostMicros)
		assert.EqualValues(t, 2_400_000, result.TargetMicros)
		assert.Equal(t, 2_100_000-tc.compute, result.DifferenceMicros)
		assert.Equal(t, input.TaskSeconds, result.QuotaSeconds)
		assert.Equal(t, "30", result.QuotaMinutes)
		assert.EqualValues(t, 1000, result.MultiplierMilli)
	}
	input.EgressCostPerGBMicros = 0
	result, err := cloudrunner.CloudEstimate(&cloudrunner.Pool{LongHourlyMicros: 900_000}, true, input)
	require.NoError(t, err)
	assert.False(t, result.EgressCostKnown)
	assert.EqualValues(t, 600_000, result.CloudCostMicros)
	assert.EqualValues(t, 1_800_000, result.DifferenceMicros)
}

func TestCloudEstimateRoundingAndOverflow(t *testing.T) {
	pool := &cloudrunner.Pool{PriceMode: "fixed", FixedMilli: 1, HourlyMicros: 1}
	rate, err := cloudrunner.RetailHourlyMicrosAt(pool, false, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 1, rate)
	input := cloudrunner.EstimateInput{
		InstanceSeconds: 1, TaskSeconds: 1, RetailHourlyMicros: rate,
		EgressBytes: 999, EgressCostPerGBMicros: 1_000_000, EgressPricePerGBMicros: 1_000_000,
	}
	result, err := cloudrunner.CloudEstimate(pool, false, input)
	require.NoError(t, err)
	assert.EqualValues(t, 2, result.CloudCostMicros)
	assert.Zero(t, result.TargetMicros)
	assert.EqualValues(t, -2, result.DifferenceMicros)
	input.EgressBytes = -1
	_, err = cloudrunner.CloudEstimate(pool, false, input)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	input.EgressBytes = 1000
	input.InstanceSeconds, input.TaskSeconds, input.RetailHourlyMicros = 3600, 3600, math.MaxInt64
	_, err = cloudrunner.CloudEstimate(pool, false, input)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	pool.HourlyMicros, input.RetailHourlyMicros = math.MaxInt64, 0
	_, err = cloudrunner.CloudEstimate(pool, false, input)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	pool.PriceMode, pool.MarkupBPS = "markup", 1
	_, err = cloudrunner.RetailHourlyMicrosAt(pool, false, 0)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
}

func TestPriceArithmeticBounds(t *testing.T) {
	cost, err := cloudrunner.CostMicros(math.MaxInt64, 3600)
	require.NoError(t, err)
	assert.Equal(t, int64(math.MaxInt64), cost)
	_, err = cloudrunner.CostMicros(math.MaxInt64, 3601)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	_, err = cloudrunner.CostMicros(1, -1)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	seconds, err := cloudrunner.QuotaSeconds(math.MaxInt64, 1000)
	require.NoError(t, err)
	assert.Equal(t, int64(math.MaxInt64), seconds)
	_, err = cloudrunner.QuotaSeconds(math.MaxInt64, 1001)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	_, err = cloudrunner.QuotaSeconds(42, cloudrunner.SiteMultiplier)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
}
