// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"cmp"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	org_model "gitea.dev/models/organization"
	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/container"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
)

const rankingPageSize = 10

type trendPoint struct {
	Day   string  `json:"day"`
	Value float64 `json:"value"`
}

type rankedItem struct {
	Rank                  int
	ID                    int64
	Label, Display, Value string
}

func summary(ctx *context.Context, s scope, month, resource string) error {
	data, err := quota.Summary(ctx, s.Account, month)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return util.ErrNotExist
	}
	now := time.Now()
	asOf := time.Unix(min(now.Unix(), data[0].ResetAt.Unix()-1), 0)
	items, err := quota.ItemPoliciesAt(ctx, s.Account, asOf)
	if err != nil {
		return err
	}
	var selected quota.Usage
	var cycle, gauges []ResourceRow
	for _, u := range data {
		row := makeRow(ctx, u)
		row.setItems(ctx, items[u.Resource])
		if u.Resource == resource {
			selected = u
			ctx.Data["Selected"] = row
		}
		if row.Monthly {
			cycle = append(cycle, row)
		} else {
			gauges = append(gauges, row)
		}
	}
	if selected.Month == "" {
		return util.ErrNotExist
	}
	ctx.Data["Month"] = selected.Month
	ctx.Data["Cycle"] = cycle
	ctx.Data["Gauges"] = gauges
	ctx.Data["ResetAt"] = selected.ResetAt
	ctx.Data["PeriodStart"] = selected.PeriodStart
	ctx.Data["BillingZone"] = selected.Zone
	ctx.Data["Historical"] = !now.Before(selected.ResetAt)
	ctx.Data["Forecast"] = forecast(selected, now)
	if resource == "storage_byte_seconds" {
		ctx.Data["MeanStorage"] = meanStorage(ctx, selected, now)
	}
	if s.Account.OwnerID > 0 {
		status, err := quota.InventoryStatus(ctx, s.Account.OwnerID)
		if err != nil {
			return err
		}
		ctx.Data["Inventory"] = status
	}
	plan, err := quota.ActivePlanAt(ctx, s.Account, asOf)
	if err != nil {
		return err
	}
	ctx.Data["Assignment"] = plan
	if plan != nil && plan.ExpiresUnix > 0 {
		ctx.Data["PlanExpiry"] = time.Unix(plan.ExpiresUnix-1, 0).UTC().Format(time.DateOnly)
	}
	group, err := selectGroup(ctx, s)
	if page := ctx.FormInt("page"); group != "day" && page > 1 {
		ctx.Data["RankingPage"] = page
	}
	return err
}

// Include observed idle days. An unknown baseline cannot be treated as zero usage.
func meanStorage(ctx *context.Context, u quota.Usage, now time.Time) string {
	if u.MeteredSince.IsZero() {
		return ""
	}
	start := max(u.PeriodStart.Unix(), u.MeteredSince.Unix())
	end := min(u.ResetAt.Unix(), now.Unix())
	if end <= start {
		return ""
	}
	average := new(big.Rat).SetFrac(integer(u.UsedExact, u.Used), big.NewInt(end-start))
	return formatValue(ctx, "storage_bytes", average)
}

func selectGroup(ctx *context.Context, s scope) (string, error) {
	groups := []string{"repo", "source", "runner", "task", "actor", "day"}
	if ctx.FormString("resource", quota.CNYMicros) == quota.CNYMicros {
		groups[0], groups[1] = groups[1], groups[0]
	}
	if s.Account.EnterpriseID > 0 {
		groups = []string{"owner", "day"}
		if s.Site() {
			groups = append(groups, "repo", "source", "runner", "task", "actor")
		}
	}
	group := ctx.FormString("group", groups[0])
	if !slices.Contains(groups, group) {
		return "", util.ErrInvalidArgument
	}
	ctx.Data["Groups"] = groups
	ctx.Data["Group"] = group
	return group, nil
}

func breakdown(ctx *context.Context, s scope, month, resource string) error {
	group, err := selectGroup(ctx, s)
	if err != nil {
		return err
	}
	selected, err := quota.GetUsage(ctx, s.Account, resource, month)
	if err != nil {
		return err
	}
	ctx.Data["Month"] = selected.Month
	filter := quota.EventFilter{Account: s.Account, Month: selected.Month, Resource: resource}
	ctx.Data["Monthly"] = quota.IsMonthly(resource)
	var stats []quota.Breakdown
	if group == "day" || !ctx.FormBool("ranking_only") {
		stats, err = quota.GroupUsage(ctx, filter, "day")
		if err != nil {
			return err
		}
		points := trend(selected, stats, time.Now())
		ctx.Data["Unit"] = scaleChart(ctx, resource, points)
		ctx.Data["Trend"] = points
	} else {
		ctx.Data["RankingOnly"] = true
	}
	if group != "day" {
		stats, err = quota.GroupUsage(ctx, filter, group)
		if err != nil {
			return err
		}
	}
	items, err := ranked(ctx, s, stats, group, resource)
	if err != nil {
		return err
	}
	ctx.Data["Ranked"] = items
	return nil
}

// Use a single readable unit for the entire chart, including small files and short jobs.
func scaleChart(ctx *context.Context, resource string, points []trendPoint) string {
	unit := unitTitle(ctx, resource)
	var peak float64
	for _, p := range points {
		peak = max(peak, math.Abs(p.Value))
	}
	if peak == 0 || peak >= 1 || divisor(resource) == 1 {
		return unit
	}
	factor := 1.0
	if resource == quota.CNYMicros {
		if peak >= 0.01 {
			return unit
		}
		factor = float64(divisor(resource))
		unit = baseUnit(resource)
	} else if resource == "runner_seconds" {
		factor = 60
		unit = "s"
	} else {
		for _, prefix := range []string{"MB", "kB", "B"} {
			factor *= 1000
			if peak*factor >= 1 || prefix == "B" {
				unit = strings.Replace(unit, "GB", prefix, 1)
				break
			}
		}
		if resource == "storage_byte_seconds" && peak*factor < 1 {
			factor *= 3600
			unit = baseUnit(resource)
		}
	}
	for i := range points {
		points[i].Value *= factor
	}
	return unit
}

func forecast(u quota.Usage, now time.Time) time.Time {
	if !quota.IsMonthly(u.Resource) || u.Used <= 0 || u.Remaining <= 0 ||
		u.MeteredSince.IsZero() || !now.Before(u.ResetAt) {
		return time.Time{}
	}
	origin := u.PeriodStart
	if u.MeteredSince.After(origin) {
		origin = u.MeteredSince
	}
	elapsed := now.Sub(origin)
	if elapsed < time.Hour {
		return time.Time{}
	}
	delay := integer(u.RemainingExact, u.Remaining)
	delay.Mul(delay, big.NewInt(int64(elapsed)))
	delay.Quo(delay, integer(u.UsedExact, u.Used))
	if !delay.IsInt64() || time.Duration(delay.Int64()) >= u.ResetAt.Sub(now) {
		return time.Time{}
	}
	return now.Add(time.Duration(delay.Int64()))
}

func trend(u quota.Usage, days []quota.Breakdown, now time.Time) []trendPoint {
	if len(days) == 0 && u.MeteredSince.IsZero() {
		return nil
	}
	values := make(map[string]float64, len(days))
	for _, d := range days {
		values[d.Label] = scaled(u.Resource, exact(d.AmountExact, d.Amount))
	}
	zone, err := time.LoadLocation(u.Zone)
	if err != nil {
		zone = time.UTC
	}
	// The billing period may include part of another calendar month after a time zone change.
	first := u.PeriodStart.In(zone).Format(time.DateOnly)
	if u.MeteredSince.After(u.PeriodStart) {
		first = u.MeteredSince.In(zone).Format(time.DateOnly)
	}
	if !now.Before(u.ResetAt) {
		now = u.ResetAt.Add(-time.Nanosecond)
	}
	today := now.In(zone).Format(time.DateOnly)
	for label := range values {
		first = min(first, label)
		today = max(today, label)
	}
	var out []trendPoint
	// Iterate dates independently of clock changes at midnight.
	start, _ := time.Parse(time.DateOnly, first)
	limit, _ := time.Parse(time.DateOnly, today)
	for day := start; !day.After(limit); day = day.AddDate(0, 0, 1) {
		key := day.Format(time.DateOnly)
		out = append(out, trendPoint{Day: key, Value: values[key]})
	}
	return out
}

func ranked(ctx *context.Context, s scope, stats []quota.Breakdown, group, resource string) ([]rankedItem, error) {
	offset := 0
	if group == "day" {
		slices.SortFunc(stats, func(a, b quota.Breakdown) int { return cmp.Compare(a.Label, b.Label) })
	} else {
		slices.SortFunc(stats, func(a, b quota.Breakdown) int {
			// Normalized decimal strings sort by magnitude without rounding or allocating big integers for each comparison.
			av := strings.TrimPrefix(exact(a.AmountExact, a.Amount), "-")
			bv := strings.TrimPrefix(exact(b.AmountExact, b.Amount), "-")
			return cmp.Or(cmp.Compare(len(bv), len(av)), cmp.Compare(bv, av), cmp.Compare(a.Label, b.Label), cmp.Compare(a.ID, b.ID))
		})
		if len(stats) > rankingPageSize {
			pager := context.NewPagerBuilder(ctx).TotalCount(int64(len(stats))).CurPage(ctx.FormInt("page")).PerPageLimit(rankingPageSize).Build()
			pager.RemoveParam(container.SetOf("breakdown", "ranking_only"))
			ctx.Data["RankingPager"] = pager
			offset = (pager.Paginator.Current() - 1) * rankingPageSize
			stats = stats[offset:min(offset+rankingPageSize, len(stats))]
		}
	}
	ids := make([]int64, 0, len(stats))
	for _, item := range stats {
		if item.ID > 0 {
			ids = append(ids, item.ID)
		}
	}
	names := make(map[int64]string)
	switch group {
	case "repo":
		repos, err := repo_model.GetRepositoriesMapByIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		for id, repo := range repos {
			if s.Site() || repo.OwnerID == s.Account.OwnerID {
				names[id] = repo.FullName()
			}
		}
	case "actor", "owner":
		users, err := user_model.GetUsersMapByIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		for id, user := range users {
			if s.Site() || org_model.HasOrgOrUserVisible(ctx, user, ctx.Doer) {
				names[id] = user.Name
			}
		}
	}
	out := make([]rankedItem, 0, len(stats))
	for _, item := range stats {
		display := item.Label
		if group == "source" {
			display = sourceLabel(ctx, resource, item.Label)
		} else if group != "day" {
			display = names[item.ID]
			if display == "" && item.ID > 0 {
				display = "#" + strconv.FormatInt(item.ID, 10)
			}
		}
		if display == "" {
			display = ctx.Locale.TrString("usage.unattributed")
		}
		out = append(out, rankedItem{Rank: offset + len(out) + 1, ID: item.ID, Label: item.Label, Display: display, Value: rankedAmount(ctx, resource, item)})
	}
	return out, nil
}

// Keep small storage contributions distinguishable even when every row is below 0.01 GB·h.
func rankedAmount(ctx *context.Context, resource string, item quota.Breakdown) string {
	amount := exact(item.AmountExact, item.Amount)
	if resource == "storage_byte_seconds" && item.Amount != 0 {
		n := integer(item.AmountExact, item.Amount)
		if n.CmpAbs(big.NewInt(3600)) < 0 {
			return amount + " " + baseUnit(resource)
		}
		if n.CmpAbs(big.NewInt(divisor(resource)/100)) < 0 {
			byteHours := new(big.Rat).SetFrac(n, big.NewInt(3600))
			return formatValue(ctx, "storage_bytes", byteHours) + strings.TrimPrefix(unitTitle(ctx, resource), "GB")
		}
	}
	return format(ctx, resource, amount)
}
