// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/quota"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
)

const (
	bytesPerMicroGB = quota.BillingGB / quota.CNYUnit
	pricePageSize   = 20
)

type priceRow struct {
	Field, Label, Unit string
	micros             *int64
}

func (r priceRow) Value() string {
	return cloudrunner.FormatMicros(*r.micros)
}

type groupPriceRow struct {
	Label, Standard, Extended string
}

func sitePriceRows(card *quota.RateCard) []priceRow {
	return []priceRow{
		{"runner_seconds", "prices.runner", "prices.hour", &card.RunnerHourlyMicros},
		{quota.RunnerEgressBytes, "prices.egress", "prices.gb", &card.EgressGBMicros},
		{"storage_byte_seconds", "prices.storage", "prices.gb_hour", &card.StorageGBHourMicros},
		{"upload_bytes", "prices.upload", "prices.gb", &card.UploadGBMicros},
		{"download_bytes", "prices.download", "prices.gb", &card.DownloadGBMicros},
	}
}

// GroupPrices is sorted by group and duration. Keep pool details out of template data.
func groupPriceRows(prices []cloudrunner.GroupPrice, keyword string) []groupPriceRow {
	needle := strings.ToLower(keyword)
	var rows []groupPriceRow
	for _, price := range prices {
		if !strings.Contains(strings.ToLower(price.Group), needle) {
			continue
		}
		if len(rows) == 0 || rows[len(rows)-1].Label != price.Group {
			rows = append(rows, groupPriceRow{Label: price.Group})
		}
		row := &rows[len(rows)-1]
		if price.Extended {
			row.Extended = cloudrunner.FormatMicros(price.HourlyMicros)
		} else {
			row.Standard = cloudrunner.FormatMicros(price.HourlyMicros)
		}
	}
	return rows
}

func pricesPage(ctx *context.Context, edit bool) {
	ctx.Resp.Header().Set("Cache-Control", "no-store")
	card, err := quota.PricesAt(ctx, time.Now())
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	prices, err := cloudrunner.GroupPrices(ctx)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	keyword := ctx.FormTrim("q")
	rows := groupPriceRows(prices, keyword)
	total := len(rows)
	page := min(max(1, ctx.FormInt("page")), max(1, (total+pricePageSize-1)/pricePageSize))
	offset := (page - 1) * pricePageSize
	ctx.Data["PriceRows"] = sitePriceRows(card)
	ctx.Data["EgressLimitGB"] = cloudrunner.FormatMicros(card.EgressLimitBytes / bytesPerMicroGB)
	ctx.Data["PriceGroups"] = rows[offset:min(offset+pricePageSize, total)]
	ctx.Data["PriceGroupTotal"] = total
	ctx.Data["PriceGroupSearch"] = total > 10 || keyword != ""
	ctx.Data["Keyword"] = keyword
	ctx.Data["Page"] = context.NewPagerBuilder(ctx).TotalCount(int64(total)).PerPageLimit(pricePageSize).CurPage(page).Build()
	if edit {
		ctx.Data["Title"] = ctx.Tr("prices.admin_title")
		ctx.Data["PageIsAdminPrices"] = true
		ctx.Data["PriceVersion"] = card.ID
		ctx.HTML(http.StatusOK, "admin/prices")
		return
	}
	ctx.Data["Title"] = ctx.Tr("prices.title")
	ctx.Data["PageIsPrices"] = true
	ctx.HTML(http.StatusOK, "usage/prices")
}

func PublicPrices(ctx *context.Context) {
	pricesPage(ctx, false)
}

func Prices(ctx *context.Context) {
	if !cloudAdmin(ctx) {
		ctx.NotFound()
		return
	}
	pricesPage(ctx, true)
}

func PricesPost(ctx *context.Context) {
	ctx.Resp.Header().Set("Cache-Control", "no-store")
	if !cloudAdmin(ctx) {
		ctx.JSONErrorAuto(util.ErrPermissionDenied)
		return
	}
	version, err := strconv.ParseInt(ctx.Req.PostFormValue("version"), 10, 64)
	if err != nil || version < 0 {
		ctx.JSONError(ctx.Tr("prices.conflict"))
		return
	}
	card := quota.RateCard{ID: version}
	for _, row := range sitePriceRows(&card) {
		*row.micros, err = cloudrunner.ParseMicros(ctx.Req.PostFormValue(row.Field))
		if err != nil {
			ctx.JSONErrorWithField(ctx.Tr("prices.invalid_rate"), row.Field)
			return
		}
	}
	limit, err := cloudrunner.ParseMicros(ctx.Req.PostFormValue("egress_limit_gb"))
	if err != nil || limit <= 0 || limit > math.MaxInt64/bytesPerMicroGB {
		ctx.JSONErrorWithField(ctx.Tr("prices.invalid_limit"), "egress_limit_gb")
		return
	}
	card.EgressLimitBytes = limit * bytesPerMicroGB
	reason := strings.TrimSpace(ctx.Req.PostFormValue("reason"))
	if reason == "" || utf8.RuneCountInString(reason) > 1024 {
		ctx.JSONErrorWithField(ctx.Tr("prices.invalid_reason"), "reason")
		return
	}
	if err = quota.SavePrices(ctx, ctx.Doer.ID, card, reason); errors.Is(err, quota.ErrPriceConflict) {
		ctx.JSON(http.StatusConflict, map[string]string{"errorMessage": ctx.Locale.TrString("prices.conflict")})
		return
	} else if err != nil {
		ctx.JSONErrorAuto(err)
		return
	}
	ctx.Flash.Success(ctx.Tr("prices.saved"))
	ctx.JSONRedirect(setting.AppSubURL + "/-/AdminTools/prices")
}
