// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"context"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"gitea.dev/models/quota"
	"gitea.dev/modules/util"
)

const (
	// SiteMultiplier defers the rate decision to the existing runner group
	// and label rules when a task starts.
	SiteMultiplier int64 = -1
	maxMultiplier  int64 = 1_000_000
)

type Price struct {
	HourlyMicros       int64 `json:"hourly_micros"`
	TargetHourlyMicros int64 `json:"target_hourly_micros"`
	MultiplierMilli    int64 `json:"multiplier_milli"`
}

type EstimateResult struct {
	Price
	CloudCostMicros     int64  `json:"cloud_cost_micros"`
	TargetMicros        int64  `json:"target_micros"`
	DifferenceMicros    int64  `json:"difference_micros"`
	QuotaSeconds        int64  `json:"quota_seconds"`
	QuotaMinutes        string `json:"quota_minutes"`
	HasTarget           bool   `json:"has_target"`
	ComputeCostMicros   int64  `json:"compute_cost_micros"`
	ComputeChargeMicros int64  `json:"compute_charge_micros"`
	EgressCostMicros    int64  `json:"egress_cost_micros"`
	EgressChargeMicros  int64  `json:"egress_charge_micros"`
	EgressCostKnown     bool   `json:"egress_cost_known"`
}

// EstimateInput uses the group's published compute rate and the applicable
// site egress tariff. A zero retail price is an explicit free rate.
type EstimateInput struct {
	InstanceSeconds, TaskSeconds                               int64
	RetailHourlyMicros                                         int64
	EgressBytes, EgressCostPerGBMicros, EgressPricePerGBMicros int64
}

func parsePriceDecimal(s string, digits int) (int64, error) {
	whole, part, dot := strings.Cut(strings.TrimSpace(s), ".")
	if len(whole) == 0 || len(whole) > 19 || (dot && len(part) == 0) || len(part) > digits {
		return 0, util.ErrInvalidArgument
	}
	raw := whole + part + strings.Repeat("0", digits-len(part))
	for _, ch := range raw {
		if ch < '0' || ch > '9' {
			return 0, util.ErrInvalidArgument
		}
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, util.ErrInvalidArgument
	}
	return n, nil
}

func decimalString(value *big.Rat, digits int) string {
	return strings.TrimRight(strings.TrimRight(value.FloatString(digits), "0"), ".")
}

func ParseMicros(s string) (int64, error) { return parsePriceDecimal(s, 6) }
func ParseMilli(s string) (int64, error)  { return parsePriceDecimal(s, 3) }

// ParsePercent converts a percentage to basis points, e.g. 12.75 to 1275.
func ParsePercent(s string) (int64, error) { return parsePriceDecimal(s, 2) }

func FormatMicros(v int64) string  { return decimalString(big.NewRat(v, quota.CNYUnit), 6) }
func FormatMilli(v int64) string   { return decimalString(big.NewRat(v, 1000), 3) }
func FormatPercent(v int64) string { return decimalString(big.NewRat(v, 100), 2) }

// Keep intermediate products exact even when only the final quotient fits.
func priceInteger(value *big.Rat, roundUp bool) (int64, error) {
	if value.Sign() < 0 {
		return 0, util.ErrInvalidArgument
	}
	n := new(big.Int).Quo(value.Num(), value.Denom())
	if roundUp && !value.IsInt() {
		n.Add(n, big.NewInt(1))
	}
	if !n.IsInt64() {
		return 0, util.NewInvalidArgumentErrorf("cloud runner price or duration is too large")
	}
	return n.Int64(), nil
}

// CostMicros rounds a complete instance interval up once, to a whole micro.
func CostMicros(hourlyMicros, seconds int64) (int64, error) {
	return meteredMicros(hourlyMicros, seconds, 3600, true)
}

// EgressMicros computes provider cost or budget exposure, in decimal GB.
func EgressMicros(perGBMicros, bytes int64) (int64, error) {
	return meteredMicros(perGBMicros, bytes, quota.BillingGB, true)
}

// ChargeMicros estimates retail compute spend for the complete task interval.
func ChargeMicros(hourlyMicros, seconds int64) (int64, error) {
	return meteredMicros(hourlyMicros, seconds, 3600, false)
}

// EgressChargeMicros estimates retail egress spend for a complete sample.
func EgressChargeMicros(perGBMicros, bytes int64) (int64, error) {
	return meteredMicros(perGBMicros, bytes, quota.BillingGB, false)
}

func meteredMicros(rate, units, scale int64, procurement bool) (int64, error) {
	if rate < 0 || units < 0 {
		return 0, util.ErrInvalidArgument
	}
	return priceInteger(new(big.Rat).Mul(big.NewRat(rate, 1), big.NewRat(units, scale)), procurement)
}

// QuotaSeconds preserves the existing multiplier rules for legacy callers.
// New cloud tasks record real time and apply the group tariff separately.
func QuotaSeconds(taskSeconds, multiplierMilli int64) (int64, error) {
	if taskSeconds < 0 || multiplierMilli < 0 || multiplierMilli > maxMultiplier {
		return 0, util.ErrInvalidArgument
	}
	return priceInteger(new(big.Rat).Mul(big.NewRat(taskSeconds, 1), big.NewRat(multiplierMilli, 1000)), false)
}

// ValidatePricing checks every rate a pool can currently provision.
func ValidatePricing(pool *Pool) error {
	if _, err := RetailHourlyMicrosAt(pool, false, 0); err != nil {
		return err
	}
	if pool.AllowLong {
		_, err := RetailHourlyMicrosAt(pool, true, 0)
		return err
	}
	return nil
}

// ProcurementHourlyMicros validates a launch against the selected purchase
// option. Extended jobs cannot borrow a cheaper normal rate.
func ProcurementHourlyMicros(pool *Pool, extended bool) (int64, error) {
	if pool == nil || (extended && !pool.AllowLong) {
		return 0, util.ErrInvalidArgument
	}
	return purchaseRate(pool, extended)
}

func purchaseRate(pool *Pool, extended bool) (int64, error) {
	if pool == nil || (pool.Currency != "" && pool.Currency != "CNY") || pool.HourlyMicros < 0 || pool.LongHourlyMicros < 0 {
		return 0, util.ErrInvalidArgument
	}
	rate := pool.HourlyMicros
	if extended {
		rate = pool.LongHourlyMicros
	}
	if rate == 0 {
		return 0, util.NewInvalidArgumentErrorf("a positive hourly cloud cost is required")
	}
	return rate, nil
}

// RetailHourlyMicros resolves the current candidate rate for a single pool.
// The caller chooses a common price across the pool's billing group.
func RetailHourlyMicros(ctx context.Context, pool *Pool, extended bool) (int64, error) {
	var sitePrice int64
	if pool != nil && (pool.PriceMode == "site" || (pool.PriceMode == "fixed" && pool.BaseMicros == 0 && pool.FixedMilli > 0)) {
		card, err := quota.PricesAt(ctx, time.Now())
		if err != nil {
			return 0, err
		}
		sitePrice = card.RunnerHourlyMicros
	}
	return RetailHourlyMicrosAt(pool, extended, sitePrice)
}

// RetailHourlyMicrosAt computes one pool's candidate CNY rate. Group pricing
// supplies the same site rate for all candidates, including unsaved previews.
func RetailHourlyMicrosAt(pool *Pool, extended bool, sitePrice int64) (int64, error) {
	buy, err := purchaseRate(pool, extended)
	if err != nil {
		return 0, err
	}
	if pool.MarkupBPS < 0 || pool.AlignedMicros < 0 || pool.BaseMicros < 0 ||
		sitePrice < 0 || pool.FixedMilli < 0 || pool.FixedMilli > maxMultiplier {
		return 0, util.ErrInvalidArgument
	}
	if sitePrice == 0 {
		sitePrice = buy
	}
	switch pool.PriceMode {
	case "site":
		return sitePrice, nil
	case "fixed":
		if pool.BaseMicros > 0 {
			sitePrice = pool.BaseMicros
		}
		return meteredMicros(sitePrice, pool.FixedMilli, 1000, true)
	case "markup":
		factor := new(big.Rat).Add(big.NewRat(1, 1), big.NewRat(pool.MarkupBPS, 10_000))
		return priceInteger(new(big.Rat).Mul(big.NewRat(buy, 1), factor), true)
	case "aligned":
		if pool.AlignedMicros > 0 {
			return pool.AlignedMicros, nil
		}
	}
	return 0, util.ErrInvalidArgument
}

// CloudEstimate separates the selected provider's cost from the group-wide
// rate charged for task time. Provider amounts round up for budget safety.
// Each retail component rounds down; the monthly ledger carries remainders.
func CloudEstimate(pool *Pool, extended bool, input EstimateInput) (EstimateResult, error) {
	hourly, err := purchaseRate(pool, extended)
	if err != nil {
		return EstimateResult{}, err
	}
	if input.TaskSeconds < 0 || input.TaskSeconds > input.InstanceSeconds {
		return EstimateResult{}, util.ErrInvalidArgument
	}
	r := EstimateResult{
		Price:        Price{HourlyMicros: hourly, TargetHourlyMicros: input.RetailHourlyMicros, MultiplierMilli: 1000},
		QuotaSeconds: input.TaskSeconds, QuotaMinutes: decimalString(big.NewRat(input.TaskSeconds, 60), 6),
		HasTarget: true, EgressCostKnown: input.EgressBytes == 0 || input.EgressCostPerGBMicros > 0,
	}
	if r.ComputeCostMicros, err = CostMicros(hourly, input.InstanceSeconds); err != nil {
		return EstimateResult{}, err
	}
	if r.ComputeChargeMicros, err = ChargeMicros(input.RetailHourlyMicros, input.TaskSeconds); err != nil {
		return EstimateResult{}, err
	}
	if r.EgressCostMicros, err = EgressMicros(input.EgressCostPerGBMicros, input.EgressBytes); err != nil {
		return EstimateResult{}, err
	}
	if r.EgressChargeMicros, err = EgressChargeMicros(input.EgressPricePerGBMicros, input.EgressBytes); err != nil {
		return EstimateResult{}, err
	}
	if r.ComputeCostMicros > math.MaxInt64-r.EgressCostMicros || r.ComputeChargeMicros > math.MaxInt64-r.EgressChargeMicros {
		return EstimateResult{}, util.ErrInvalidArgument
	}
	r.CloudCostMicros = r.ComputeCostMicros + r.EgressCostMicros
	r.TargetMicros = r.ComputeChargeMicros + r.EgressChargeMicros
	r.DifferenceMicros = r.TargetMicros - r.CloudCostMicros
	return r, nil
}

// ResolvePrice is the legacy multiplier-based quote. New leases snapshot the
// procurement and group prices and keep task seconds unscaled.
func ResolvePrice(pool *Pool, extended bool) (Price, error) {
	if pool == nil || (extended && !pool.AllowLong) {
		return Price{}, util.ErrInvalidArgument
	}
	price, _, err := calculatePrice(pool, extended, SiteMultiplier)
	return price, err
}

// The target remains rational until each output is computed. In particular,
// the displayed hourly price must never be an input to the quota calculation.
func calculatePrice(pool *Pool, extended bool, siteMilli int64) (Price, *big.Rat, error) {
	if pool == nil || pool.HourlyMicros < 0 || pool.LongHourlyMicros < 0 || pool.BaseMicros < 0 ||
		pool.MarkupBPS < 0 || pool.FixedMilli < 0 || pool.FixedMilli > maxMultiplier || pool.AlignedMicros < 0 {
		return Price{}, nil, util.ErrInvalidArgument
	}
	p := Price{HourlyMicros: pool.HourlyMicros}
	if extended {
		p.HourlyMicros = pool.LongHourlyMicros
	}
	if p.HourlyMicros == 0 {
		return Price{}, nil, util.NewInvalidArgumentErrorf("a positive hourly cloud cost is required")
	}

	var target *big.Rat
	switch pool.PriceMode {
	case "site", "fixed":
		p.MultiplierMilli = pool.FixedMilli
		if pool.PriceMode == "site" {
			p.MultiplierMilli = siteMilli
		}
		if pool.BaseMicros == 0 || p.MultiplierMilli == SiteMultiplier {
			return p, nil, nil
		}
		target = new(big.Rat).Mul(big.NewRat(pool.BaseMicros, 1), big.NewRat(p.MultiplierMilli, 1000))
	case "markup", "aligned":
		if pool.BaseMicros == 0 {
			return Price{}, nil, util.NewInvalidArgumentErrorf("a positive hourly price for one quota hour is required")
		}
		if pool.PriceMode == "markup" {
			factor := new(big.Rat).Add(big.NewRat(1, 1), big.NewRat(pool.MarkupBPS, 10_000))
			target = new(big.Rat).Mul(big.NewRat(p.HourlyMicros, 1), factor)
		} else {
			if pool.AlignedMicros == 0 {
				return Price{}, nil, util.NewInvalidArgumentErrorf("a positive target hourly price is required")
			}
			target = big.NewRat(pool.AlignedMicros, 1)
		}
		milli := new(big.Rat).Mul(target, big.NewRat(1000, pool.BaseMicros))
		if milli.Cmp(big.NewRat(maxMultiplier, 1)) > 0 {
			return Price{}, nil, util.NewInvalidArgumentErrorf("cloud runner multiplier exceeds 1000")
		}
		// Round to the nearest thousandth. A positive price never becomes free.
		milli.Add(milli, big.NewRat(1, 2))
		p.MultiplierMilli = max(1, new(big.Int).Quo(milli.Num(), milli.Denom()).Int64())
	default:
		return Price{}, nil, util.ErrInvalidArgument
	}
	var err error
	p.TargetHourlyMicros, err = priceInteger(target, true)
	if err != nil {
		return Price{}, nil, err
	}
	return p, target, nil
}

// Estimate retains the legacy multiplier preview for existing callers.
// Use CloudEstimate to preview CNY group billing and public egress.
func Estimate(pool *Pool, extended bool, instanceSeconds, taskSeconds, siteMilli int64) (EstimateResult, error) {
	if pool == nil || taskSeconds < 0 || instanceSeconds < taskSeconds ||
		(pool.PriceMode == "site" && (siteMilli < 0 || siteMilli > maxMultiplier)) {
		return EstimateResult{}, util.ErrInvalidArgument
	}
	p, target, err := calculatePrice(pool, extended, siteMilli)
	if err != nil {
		return EstimateResult{}, err
	}
	result := EstimateResult{Price: p, HasTarget: target != nil}
	if result.CloudCostMicros, err = CostMicros(p.HourlyMicros, instanceSeconds); err != nil {
		return EstimateResult{}, err
	}
	if result.QuotaSeconds, err = QuotaSeconds(taskSeconds, p.MultiplierMilli); err != nil {
		return EstimateResult{}, err
	}
	result.QuotaMinutes = decimalString(big.NewRat(result.QuotaSeconds, 60), 6)
	if result.HasTarget {
		target.Mul(target, big.NewRat(taskSeconds, 3600))
		if result.TargetMicros, err = priceInteger(target, true); err != nil {
			return EstimateResult{}, err
		}
		result.DifferenceMicros = result.TargetMicros - result.CloudCostMicros
	}
	return result, nil
}
