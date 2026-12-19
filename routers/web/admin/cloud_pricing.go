// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	stdctx "context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/modules/util"
	cloudrunner_service "gitea.dev/services/cloudrunner"
	"gitea.dev/services/context"
)

const cloudPricingPrefix = "cloud_runner.pricing."

func cloudPricingPool(ctx *context.Context) (*cloudrunner.Pool, error) {
	value := ctx.Req.URL.Query().Get("pool")
	if value == "" || value == "0" {
		// Sample prices are never persisted or used for admission.
		return &cloudrunner.Pool{
			Currency: "CNY", HourlyMicros: 600_000, LongHourlyMicros: 1_200_000,
			PriceMode: "markup", EgressCostMicros: 400_000, MarkupBPS: 2500, FixedMilli: 1000, AlignedMicros: 1_000_000,
		}, nil
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 {
		return nil, util.ErrNotExist
	}
	pool, err := cloudrunner.GetPool(ctx, id)
	if err != nil {
		return nil, err
	}
	if pool.Currency != "CNY" {
		return nil, util.ErrorWrapTranslatable(util.ErrInvalidArgument, cloudPricingPrefix+"invalid_currency")
	}
	return pool, nil
}

func cloudPricingDraft(pool *cloudrunner.Pool) map[string]string {
	draft := map[string]string{
		"mode":        pool.PriceMode,
		"egress_cost": cloudrunner.FormatMicros(pool.EgressCostMicros),
		"spot":        cloudrunner.FormatMicros(pool.HourlyMicros),
		"long":        cloudrunner.FormatMicros(pool.LongHourlyMicros),
		"base":        cloudrunner.FormatMicros(pool.BaseMicros),
		"markup":      cloudrunner.FormatPercent(pool.MarkupBPS),
		"fixed":       cloudrunner.FormatMilli(pool.FixedMilli),
		"aligned":     cloudrunner.FormatMicros(pool.AlignedMicros),
	}
	if pool.EgressCostMicros == 0 {
		draft["egress_cost"] = ""
	}
	if pool.BaseMicros == 0 {
		draft["base"] = ""
	}
	if pool.HourlyMicros == 0 {
		draft["spot"] = ""
	}
	if pool.LongHourlyMicros == 0 {
		draft["long"] = ""
	}
	if pool.AlignedMicros == 0 {
		draft["aligned"] = ""
	}
	return draft
}

func cloudPricingPage(ctx *context.Context) error {
	if !cloudAdmin(ctx) {
		return util.ErrPermissionDenied
	}
	pool, err := cloudPricingPool(ctx)
	if err != nil {
		return err
	}
	pools, _, err := cloudrunner.ListPools(ctx, 1, -1)
	if err != nil {
		return err
	}
	if pool.ID > 0 {
		account, err := cloudrunner.GetAccount(ctx, pool.AccountID)
		if err != nil {
			return err
		}
		ctx.Data["PricingCanQuote"] = account.Enabled
		ctx.Data["PricingGroup"] = cloudrunner.GroupName(pool)
		ctx.Data["PricingPreview"] = !pool.Enabled || !account.Enabled
	}
	ctx.Data["PricingPools"] = pools
	ctx.Data["PricingID"] = pool.ID
	ctx.Data["PricingName"] = pool.Name
	ctx.Data["PricingInstance"] = pool.InstanceType
	ctx.Data["PricingRegion"] = pool.Region
	ctx.Data["PricingLabel"] = pool.Label
	ctx.Data["PricingRevision"] = pool.Revision
	ctx.Data["PricingLong"] = pool.AllowLong
	ctx.Data["PricingDraft"] = cloudPricingDraft(pool)
	locale := map[string]string{}
	for _, key := range []string{
		"scenario", "spot", "long", "long_preview", "hourly", "optional", "quote", "quote_disabled", "quoted", "adopt",
		"scope_compute", "scope_instance", "reference", "method", "duration_hint", "after_markup", "group_help",
		"site", "fixed", "markup", "aligned", "site_help", "fixed_help", "markup_help", "aligned_help", "base", "markup_rate", "fixed_rate",
		"result", "calculating", "cost", "target_hourly", "charge", "difference", "seconds", "table", "item", "compute", "egress",
		"compute_unit", "egress_unit", "purchase", "pool_price", "group_price", "group_highest", "group_pools", "site_price", "egress_cost",
		"used", "charged", "limit", "over_limit", "unknown", "partial", "traffic", "total", "rounding", "egress_hint", "clear",
		"save", "confirm", "future", "saved", "reset", "failed", "reload", "no_pool",
	} {
		locale[key] = ctx.Locale.TrString(cloudPricingPrefix + key)
	}
	ctx.Data["PricingLocale"] = locale
	return nil
}

// Parse only the selected mode's parameters. Switching modes retains the saved values for the other modes.
func readCloudPrices(form url.Values, pool *cloudrunner.Pool) string {
	if pool.Currency != "CNY" || form.Has("currency") && form.Get("currency") != "CNY" {
		return "invalid_currency"
	}
	var err error
	pool.HourlyMicros, err = cloudrunner.ParseMicros(form.Get("spot"))
	if err != nil || pool.HourlyMicros <= 0 {
		return "invalid_spot"
	}
	pool.LongHourlyMicros = 0
	if value := strings.TrimSpace(form.Get("long")); value != "" {
		pool.LongHourlyMicros, err = cloudrunner.ParseMicros(value)
		if err != nil || pool.LongHourlyMicros <= 0 {
			return "invalid_long"
		}
	}
	if pool.AllowLong && pool.LongHourlyMicros <= 0 {
		return "invalid_long"
	}
	if form.Has("egress_cost") {
		pool.EgressCostMicros = 0
		if value := strings.TrimSpace(form.Get("egress_cost")); value != "" {
			pool.EgressCostMicros, err = cloudrunner.ParseMicros(value)
			if err != nil {
				return "invalid_egress_cost"
			}
		}
	}
	pool.PriceMode = form.Get("mode")
	switch pool.PriceMode {
	case "site":
	case "fixed":
		if form.Has("base") {
			pool.BaseMicros = 0
			if value := strings.TrimSpace(form.Get("base")); value != "" {
				pool.BaseMicros, err = cloudrunner.ParseMicros(value)
				if err != nil {
					return "invalid_base"
				}
			}
		}
		pool.FixedMilli, err = cloudrunner.ParseMilli(form.Get("fixed"))
		if err != nil || pool.FixedMilli > 1_000_000 {
			return "invalid_fixed"
		}
	case "markup":
		pool.MarkupBPS = 0
		if value := strings.TrimSpace(form.Get("markup")); value != "" {
			pool.MarkupBPS, err = cloudrunner.ParsePercent(value)
			if err != nil {
				return "invalid_markup"
			}
		}
	case "aligned":
		pool.AlignedMicros, err = cloudrunner.ParseMicros(form.Get("aligned"))
		if err != nil || pool.AlignedMicros <= 0 {
			return "invalid_aligned"
		}
	default:
		return "invalid_price"
	}
	if cloudrunner.ValidatePricing(pool) != nil {
		return "invalid_price"
	}
	return ""
}

func cloudPriceSnapshot(pool *cloudrunner.Pool) string {
	return fmt.Sprintf("pool=%d currency=%s mode=%s spot=%s long=%s egress_per_gb=%s base=%s markup=%s fixed=%s aligned=%s",
		pool.ID, pool.Currency, pool.PriceMode, cloudrunner.FormatMicros(pool.HourlyMicros), cloudrunner.FormatMicros(pool.LongHourlyMicros),
		cloudrunner.FormatMicros(pool.EgressCostMicros), cloudrunner.FormatMicros(pool.BaseMicros), cloudrunner.FormatPercent(pool.MarkupBPS), cloudrunner.FormatMilli(pool.FixedMilli), cloudrunner.FormatMicros(pool.AlignedMicros))
}

func cloudPricingPost(ctx *context.Context) {
	if !cloudAdmin(ctx) || ctx.Req.Method != http.MethodPost {
		ctx.JSONErrorNotFound()
		return
	}
	action := ctx.Req.PostFormValue("action")
	form := ctx.Req.PostForm
	fail := func(key string) { ctx.JSONError(ctx.Locale.TrString(cloudPricingPrefix + key)) }
	conflict := func() {
		ctx.JSON(http.StatusConflict, map[string]string{"errorMessage": ctx.Locale.TrString(cloudPricingPrefix + "conflict")})
	}
	pool, err := cloudPricingPool(ctx)
	if err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	if pool.ID != 0 && form.Get("revision") != strconv.FormatInt(pool.Revision, 10) {
		conflict()
		return
	}
	extended := form.Get("extended") == "1"
	switch action {
	case "quote":
		if pool.ID == 0 {
			fail("no_pool")
			return
		}
		quoteCtx, cancel := stdctx.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		quote, err := cloudrunner_service.FetchQuote(quoteCtx, pool, extended)
		if errors.Is(err, util.ErrPermissionDenied) {
			fail("quote_disabled")
			return
		}
		if err != nil || quote.HourlyMicros <= 0 || quote.Currency == "" {
			fail("quote_error")
			return
		}
		if quote.Currency != "CNY" {
			fail("invalid_currency")
			return
		}
		ctx.JSON(http.StatusOK, map[string]string{
			"hourly": cloudrunner.FormatMicros(quote.HourlyMicros), "scope": quote.Scope,
		})
		return
	case "save":
		if pool.ID == 0 || form.Get("confirmed") != "1" {
			fail("confirmation_required")
			return
		}
	case "estimate":
	default:
		ctx.JSONErrorAuto(util.ErrInvalidArgument)
		return
	}
	before := cloudPriceSnapshot(pool)
	if key := readCloudPrices(form, pool); key != "" {
		fail(key)
		return
	}
	if action == "save" {
		err = db.WithTx(ctx, func(tx stdctx.Context) error {
			if err := cloudrunner.SavePool(tx, pool); err != nil {
				return err
			}
			return quota.RecordPolicyChange(tx, quota.PolicyChange{
				ActorID: ctx.Doer.ID, Action: "cloud_runner.pricing", Resource: "runner_seconds", Before: before, After: cloudPriceSnapshot(pool),
				Reason: ctx.Locale.TrString(cloudPricingPrefix + "save"),
			})
		})
		switch {
		case errors.Is(err, cloudrunner.ErrConflict):
			conflict()
		case err != nil:
			fail("save_error")
		default:
			ctx.JSON(http.StatusOK, map[string]any{"revision": strconv.FormatInt(pool.Revision, 10), "draft": cloudPricingDraft(pool)})
		}
		return
	}
	if extended && pool.LongHourlyMicros <= 0 {
		fail("invalid_long")
		return
	}
	instance, err1 := strconv.ParseInt(form.Get("instance"), 10, 64)
	task, err2 := strconv.ParseInt(form.Get("task"), 10, 64)
	if err1 != nil || err2 != nil || task < 0 || instance < task {
		fail("invalid_time")
		return
	}
	egress, err := cloudEgressBytes(form.Get("egress"))
	if err != nil {
		fail("invalid_egress")
		return
	}
	card, err := quota.PricesAt(ctx, time.Now())
	if err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	single, err := cloudrunner.RetailHourlyMicrosAt(pool, extended, card.RunnerHourlyMicros)
	if err != nil {
		fail("invalid_price")
		return
	}
	groupHourly, count := single, 1
	if pool.ID != 0 {
		group, err := cloudrunner.PreviewGroupPrice(ctx, pool, extended)
		if err != nil {
			ctx.JSONErrorAuto(err)
			return
		}
		groupHourly, count = group.HourlyMicros, len(group.Pools)
	}
	result, err := cloudrunner.CloudEstimate(pool, extended, cloudrunner.EstimateInput{
		InstanceSeconds: instance, TaskSeconds: task, RetailHourlyMicros: groupHourly, EgressBytes: egress,
		EgressCostPerGBMicros: pool.EgressCostMicros, EgressPricePerGBMicros: card.EgressGBMicros,
	})
	if err != nil {
		fail("invalid_estimate")
		return
	}
	money := cloudrunner.FormatMicros
	ctx.JSON(http.StatusOK, map[string]any{
		"poolHourly": money(single), "groupHourly": money(groupHourly), "poolCount": count, "siteHourly": money(card.RunnerHourlyMicros),
		"egressPrice": money(card.EgressGBMicros), "limitGB": cloudEgressGB(card.EgressLimitBytes),
		"overLimit": egress > card.EgressLimitBytes, "egressCostKnown": result.EgressCostKnown,
		"computeCost": money(result.ComputeCostMicros), "computeCharge": money(result.ComputeChargeMicros), "computeDifference": money(result.ComputeChargeMicros - result.ComputeCostMicros),
		"egressCost": money(result.EgressCostMicros), "egressCharge": money(result.EgressChargeMicros), "egressDifference": money(result.EgressChargeMicros - result.EgressCostMicros),
		"cost": money(result.CloudCostMicros), "charge": money(result.TargetMicros), "difference": money(result.DifferenceMicros),
	})
}

// The input is decimal GB. Keep all nine fractional digits down to one byte.
func cloudEgressBytes(value string) (int64, error) {
	if strings.TrimSpace(value) == "" {
		return 0, nil
	}
	whole, part, dot := strings.Cut(strings.TrimSpace(value), ".")
	if whole == "" || len(whole) > 10 || (dot && part == "") || len(part) > 9 || strings.Trim(whole+part, "0123456789") != "" {
		return 0, util.ErrInvalidArgument
	}
	return strconv.ParseInt(whole+part+strings.Repeat("0", 9-len(part)), 10, 64)
}

func cloudEgressGB(bytes int64) string {
	const gb = quota.BillingGB
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%d.%09d", bytes/gb, bytes%gb), "0"), ".")
}
