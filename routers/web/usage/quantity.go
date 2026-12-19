// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"math/big"
	"strconv"
	"strings"
	"time"

	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
)

type ResourceRow struct {
	Resource, Mode                                                    string
	Item                                                              string
	RetentionDays                                                     int64
	Used, Raw, Limit, Reserved, Remaining, Shared, Peak               string
	Progress                                                          float64
	Percent                                                           string
	UsedExact, LimitExact, ReservedExact, RemainingExact, SharedExact string
	Unmeasured, Blocked                                               bool
	Limited, HasShared, Monthly, HasRaw, Exhausted                    bool
	MeteredSince                                                      time.Time
}

func itemLabel(ctx *context.Context, resource string, limit int64) string {
	if limit <= 0 {
		return ""
	}
	return format(ctx, resource, strconv.FormatInt(limit, 10))
}

func (row *ResourceRow) setItems(ctx *context.Context, policy quota.ItemLimits) {
	row.Item = itemLabel(ctx, row.Resource, policy.ItemLimit)
	row.RetentionDays = policy.RetentionDays
}

func divisor(resource string) int64 {
	switch {
	case resource == quota.CNYMicros:
		return quota.CNYUnit
	case resource == "storage_byte_seconds":
		return quota.BillingGB * 3600
	case resource == "runner_seconds":
		return 60
	case strings.HasSuffix(resource, "_bytes"):
		return quota.BillingGB
	default:
		return 1
	}
}

func unitTitle(ctx *context.Context, resource string) string {
	switch {
	case resource == quota.CNYMicros:
		return ctx.Locale.TrString("usage.unit.cny")
	case resource == "storage_byte_seconds":
		return ctx.Locale.TrString("usage.unit.gb_hours")
	case resource == "runner_seconds":
		return ctx.Locale.TrString("usage.unit.minutes")
	case strings.HasSuffix(resource, "_bytes"):
		return "GB"
	default:
		return ctx.Locale.TrString("usage.unit.count")
	}
}

func baseUnit(resource string) string {
	switch {
	case resource == quota.CNYMicros:
		return "µCNY"
	case resource == "storage_byte_seconds":
		return "B·s"
	case resource == "runner_seconds":
		return "s"
	case strings.HasSuffix(resource, "_bytes"):
		return "B"
	}
	return ""
}

func exact(s string, fallback int64) string {
	if s != "" {
		return s
	}
	return strconv.FormatInt(fallback, 10)
}

func scaled(resource, s string) float64 {
	n, _ := strconv.ParseFloat(s, 64)
	return n / float64(divisor(resource))
}

func integer(raw string, fallback int64) *big.Int {
	if raw != "" {
		if value, ok := new(big.Int).SetString(raw, 10); ok {
			return value
		}
	}
	return big.NewInt(fallback)
}

func decimal(n *big.Rat) string {
	if n.Sign() == 0 {
		return "0"
	}
	if new(big.Rat).Abs(n).Cmp(big.NewRat(1, 100)) < 0 {
		if n.Sign() < 0 {
			return ">-0.01"
		}
		return "<0.01"
	}
	return strings.TrimRight(strings.TrimRight(n.FloatString(2), "0"), ".")
}

func format(ctx *context.Context, resource, amount string) string {
	if divisor(resource) == 1 {
		return amount
	}
	value, ok := new(big.Int).SetString(amount, 10)
	if !ok {
		return "—"
	}
	return formatValue(ctx, resource, new(big.Rat).SetInt(value))
}

func formatValue(ctx *context.Context, resource string, amount *big.Rat) string {
	n := new(big.Rat).Quo(amount, big.NewRat(divisor(resource), 1))
	if resource == quota.CNYMicros {
		// Retain sub-cent charges, including a single micro-yuan, without
		// sending a monetary amount through floating-point arithmetic.
		whole, fraction, _ := strings.Cut(n.FloatString(6), ".")
		fraction = fraction[:2] + strings.TrimRight(fraction[2:], "0")
		if strings.HasPrefix(whole, "-") {
			return "-¥" + whole[1:] + "." + fraction
		}
		return "¥" + whole + "." + fraction
	}
	unit := unitTitle(ctx, resource)
	if strings.HasSuffix(resource, "_bytes") && n.Sign() != 0 {
		for _, smaller := range []string{"MB", "kB", "B"} {
			if n.Num().CmpAbs(n.Denom()) >= 0 {
				break
			}
			n.Mul(n, big.NewRat(1000, 1))
			unit = smaller
		}
	}
	return decimal(n) + " " + unit
}

// Use the exact base unit when the scaled value cannot be entered as a finite decimal.
func editAmount(resource string, amount int64, raw string) string {
	value := integer(raw, amount)
	r := new(big.Rat).SetFrac(value, big.NewInt(divisor(resource)))
	if precision, ok := r.FloatPrec(); ok {
		return r.FloatString(precision)
	}
	return value.String() + " " + baseUnit(resource)
}

func parseScaled(s string, scale int64) (*big.Int, error) {
	if len(s) == 0 || len(s) > 64 || strings.Trim(s, "0123456789.-") != "" {
		return nil, util.ErrInvalidArgument
	}
	n, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, util.ErrInvalidArgument
	}
	n.Mul(n, big.NewRat(scale, 1))
	if !n.IsInt() {
		return nil, util.ErrInvalidArgument
	}
	return n.Num(), nil
}

func parseQuantity(resource, s string) (int64, string, error) {
	scale := divisor(resource)
	if value, unit, ok := strings.Cut(s, " "); ok {
		s, unit = value, strings.TrimSpace(unit)
		switch {
		case unit != "" && unit == baseUnit(resource):
			scale = 1
		case resource == quota.CNYMicros && (strings.EqualFold(unit, "CNY") || unit == "元"):
			// Same denomination as the form's currency label.
		case strings.HasSuffix(resource, "_bytes"):
			switch strings.ToUpper(unit) {
			case "GB":
				scale = quota.BillingGB
			case "MB":
				scale = 1_000_000
			case "KB":
				scale = 1_000
			case "B":
				scale = 1
			default:
				return 0, "", util.ErrInvalidArgument
			}
		default:
			return 0, "", util.ErrInvalidArgument
		}
	}
	if resource == quota.CNYMicros {
		if _, fraction, dot := strings.Cut(s, "."); dot && (scale == 1 || len(fraction) > 6 || fraction == "") {
			return 0, "", util.ErrInvalidArgument
		}
	}
	value, err := parseScaled(s, scale)
	if err != nil {
		return 0, "", err
	}
	if value.IsInt64() {
		return value.Int64(), "", nil
	}
	// The ledger permits wider base-unit values only for storage time.
	return quota.ParseExact(resource, 0, value.String())
}

func makeRow(ctx *context.Context, u quota.Usage) ResourceRow {
	amount := exact(u.UsedExact, u.Used)
	unit := baseUnit(u.Resource)
	base := func(value string) string { return strings.TrimSpace(value + " " + unit) }
	mode := u.Mode
	if mode == "" {
		switch {
		case u.Limit < 0:
			mode = "unlimited"
		case u.Hard:
			mode = "hard"
		default:
			mode = "soft"
		}
	}
	row := ResourceRow{
		Resource: u.Resource, Mode: mode,
		Used: format(ctx, u.Resource, amount), UsedExact: base(amount),
		Reserved:      format(ctx, u.Resource, exact(u.ReservedExact, u.Reserved)),
		ReservedExact: base(exact(u.ReservedExact, u.Reserved)),
		Peak:          format(ctx, u.Resource, exact("", u.Peak)),
		HasRaw:        u.Resource == "runner_seconds" && u.RawUsed != u.Used,
		Monthly:       quota.IsMonthly(u.Resource), MeteredSince: u.MeteredSince,
		Unmeasured: u.MeteredSince.IsZero() && (u.Resource == "cache_bytes" || quota.IsInventoryResource(u.Resource)),
	}
	if row.Unmeasured {
		row.Reserved = "—"
		row.ReservedExact = ""
		if u.Resource == "cache_bytes" {
			row.Mode = ""
			return row
		}
	}
	if row.HasRaw {
		row.Raw = format(ctx, u.Resource, exact("", u.RawUsed))
	}
	row.Exhausted = !row.Unmeasured && (u.Remaining == 0 || u.SharedRemaining == 0)
	row.Blocked = row.Exhausted && ((u.Remaining == 0 && u.Hard) || (u.SharedRemaining == 0 && u.SharedHard))
	if u.Limit >= 0 {
		row.Limited = true
		limit := exact(u.LimitExact, u.Limit)
		row.Limit = format(ctx, u.Resource, limit)
		row.LimitExact = base(limit)
		if u.Limit > 0 && !row.Unmeasured {
			used, ceiling := integer(u.UsedExact, u.Used), integer(u.LimitExact, u.Limit)
			pct := new(big.Rat).SetFrac(used, ceiling)
			pct.Mul(pct, big.NewRat(100, 1))
			row.Percent = decimal(pct) + "%"
			value, _ := pct.Float64()
			row.Progress = min(100, max(0, value))
			// Keep the exact boundary distinguishable even for saturated byte-second totals.
			if row.Percent == "100%" {
				switch used.Cmp(ceiling) {
				case -1:
					row.Percent = "<100%"
					row.Progress = 99.99
				case 1:
					row.Percent = ">100%"
				}
			}
		}
	}
	if u.SharedRemaining >= 0 {
		row.HasShared = true
		shared := exact(u.SharedRemainingExact, u.SharedRemaining)
		row.Shared = format(ctx, u.Resource, shared)
		row.SharedExact = base(shared)
	}
	if u.Remaining >= 0 && !row.Unmeasured {
		remaining := exact(u.RemainingExact, u.Remaining)
		row.Remaining = format(ctx, u.Resource, remaining)
		row.RemainingExact = base(remaining)
	}
	return row
}

// Overview supplies the compact version of the usage table for enterprise administrators.
func Overview(ctx *context.Context, enterpriseID int64) ([]ResourceRow, error) {
	ent, _ := ctx.Data["Enterprise"].(*enterprise_model.Enterprise)
	if ctx.Data["CanManageEnterprise"] != true || ent == nil || ent.ID != enterpriseID {
		return nil, util.ErrPermissionDenied
	}
	rows, err := quota.Summary(ctx, quota.Account{EnterpriseID: enterpriseID}, "")
	if err != nil {
		return nil, err
	}
	view := make([]ResourceRow, 0, 6)
	for _, u := range rows {
		switch u.Resource {
		case quota.CNYMicros, "runner_seconds", quota.RunnerEgressBytes, "storage_bytes", "storage_byte_seconds", "download_bytes":
			view = append(view, makeRow(ctx, u))
		}
	}
	return view, nil
}
