// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"strconv"
	"strings"

	"gitea.dev/models/quota"
	"gitea.dev/services/context"
)

// Only these resource names are safe to expose as billing categories in the
// enterprise view. Ordinary source strings can carry private event details.
func priceUnit(resource string) string {
	switch resource {
	case "runner_seconds":
		return "h"
	case quota.RunnerEgressBytes, "upload_bytes", "download_bytes":
		return "GB"
	case "storage_byte_seconds":
		return "GB·h"
	}
	return ""
}

func sourceLabel(ctx *context.Context, resource, source string) string {
	if resource == quota.CNYMicros && priceUnit(source) != "" {
		return ctx.Locale.TrString("usage.resource." + source)
	}
	if resource == quota.RunnerEgressBytes && source == "actions.cloud_egress" {
		return ctx.Locale.TrString("usage.egress.source")
	}
	if resource == quota.CNYMicros || resource == quota.RunnerEgressBytes {
		switch {
		case source == "manual":
			return ctx.Locale.TrString("usage.cny.manual")
		case strings.HasPrefix(source, "reverse:"):
			number, _, _ := strings.Cut(strings.TrimPrefix(source, "reverse:"), " ")
			if id, err := strconv.ParseInt(number, 10, 64); err == nil && id > 0 {
				return ctx.Locale.TrString("usage.cny.reversal", id)
			}
		}
	}
	return source
}

// A CNY row carries the price and quantity that were used to settle it.
// Never apply today's prices or the runner multiplier again.
func (row *eventRow) chargeDetails(s scope, e *quota.Entry) {
	row.AmountCNY = editAmount(quota.CNYMicros, e.Amount, e.AmountExact)
	row.PriceUnit = priceUnit(e.Source)
	if row.PriceUnit == "" {
		return
	}
	row.Source = e.Source
	row.QuantityExact = exact(e.QuantityExact, e.RawAmount)
	// Storage byte-seconds may exceed the saturated int64 quantity.
	row.RawAmount = row.QuantityExact
	row.QuantityUnit = baseUnit(e.Source)
	row.UnitPriceMicros = strconv.FormatInt(e.UnitPriceMicros, 10)
	row.UnitPriceCNY = editAmount(quota.CNYMicros, e.UnitPriceMicros, "")
	if s.Area != enterprise {
		row.ChargeOfID = e.ChargeOfID
	}
}

func (row *eventRow) prepareDisplay(ctx *context.Context) {
	row.Display = format(ctx, row.Resource, row.Amount)
	row.SourceLabel = sourceLabel(ctx, row.Resource, row.Source)
	if row.Resource == "runner_seconds" {
		row.Rate = editRate(row.MultiplierMilli)
	}
	if row.PriceUnit != "" {
		row.PriceLabel = format(ctx, quota.CNYMicros, row.UnitPriceMicros) + "/" + row.PriceUnit
		row.QuantityLabel = format(ctx, row.Source, row.QuantityExact)
		// The ledger carries fractions between entries. A positive quantity
		// at a nonzero price can move less than one micro-yuan this time.
		if row.Amount == "0" && row.UnitPriceMicros != "0" && row.QuantityExact != "0" {
			row.Display = "<¥0.000001"
			if strings.HasPrefix(row.QuantityExact, "-") {
				row.Display = ">-¥0.000001"
			}
		}
		if row.Source == "runner_seconds" || strings.HasPrefix(row.QuantityLabel, "<") || strings.HasPrefix(row.QuantityLabel, ">") {
			row.QuantityLabel = row.QuantityExact + " " + row.QuantityUnit
		}
	}
}

type historyAmounts struct {
	Before, After string
}

// Audit snapshots retain their original machine-readable values. Add a
// readable amount for known monetary and egress records without changing them.
func historyAmount(ctx *context.Context, resource, record string) string {
	if record == "" {
		return ""
	}
	if resource != quota.CNYMicros && resource != quota.RunnerEgressBytes && !strings.Contains(record, quota.CNYMicros+"=") {
		return ""
	}
	values := make(map[string]string)
	for field := range strings.FieldsSeq(record) {
		if key, value, ok := strings.Cut(field, "="); ok {
			values[key] = value
		}
	}
	render := func(key, raw string) string {
		if _, err := strconv.ParseInt(raw, 10, 64); err != nil {
			return ""
		}
		return format(ctx, key, raw)
	}
	switch {
	case values[quota.CNYMicros] != "":
		return render(quota.CNYMicros, values[quota.CNYMicros])
	case values[resource] != "":
		return render(resource, values[resource])
	case values["grant"] != "":
		if values["exempt"] == "true" {
			return ctx.Locale.TrString("usage.flow.waiver")
		}
		return render(resource, values["amount"])
	case values["rule"] != "":
		switch values["mode"] {
		case "disabled", "track", "unlimited":
			return ctx.Locale.TrString("usage.mode." + values["mode"])
		}
		return render(resource, values["limit"])
	}
	return ""
}
