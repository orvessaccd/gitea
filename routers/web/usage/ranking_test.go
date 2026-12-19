// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"fmt"
	"testing"

	"gitea.dev/models/quota"
	"gitea.dev/modules/templates"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUsageRankingPages(t *testing.T) {
	const link = "/-/AdminTools/quotas"
	const filters = "?tab=summary&owner=42&month=2026-11&resource=runner_seconds&group=source"
	s := scope{Area: site, Link: link, URL: link + "?owner=42", Account: quota.Account{OwnerID: 42}}
	for _, tc := range []struct{ page, first, count int }{{1, 1, 10}, {2, 11, 10}, {3, 21, 3}, {99, 21, 3}} {
		t.Run(fmt.Sprintf("page-%d", tc.page), func(t *testing.T) {
			ctx, _ := contexttest.MockContext(t, fmt.Sprintf("%s%s&breakdown=1&ranking_only=1&page=%d", link, filters, tc.page))
			var stats []quota.Breakdown
			for n := 1; n <= 23; n++ {
				stats = append(stats, quota.Breakdown{Label: fmt.Sprintf("source-%02d", n), Amount: int64(n)})
			}
			items, err := ranked(ctx, s, stats, "source", "runner_seconds")
			require.NoError(t, err)
			require.Len(t, items, tc.count)
			assert.Equal(t, tc.first, items[0].Rank)
			assert.Equal(t, fmt.Sprintf("source-%02d", 24-tc.first), items[0].Display)
			assert.Equal(t, tc.first+tc.count-1, items[len(items)-1].Rank)

			ctx.Render = templates.PageRenderer()
			ctx.Data["Scope"] = s
			ctx.Data["Group"] = "source"
			ctx.Data["Resource"] = "runner_seconds"
			ctx.Data["Month"] = "2026-11"
			ctx.Data["Ranked"] = items
			ctx.Data["RankingOnly"] = true
			html, err := ctx.RenderToHTML("usage/trend", ctx.Data)
			require.NoError(t, err)
			body := string(html)
			for _, value := range []string{"page=", "tab=summary", "owner=42", "resource=runner_seconds", "group=source", "month=2026-11", `aria-current="page"`} {
				assert.Contains(t, body, value)
			}
			assert.NotContains(t, body, "breakdown=")
			assert.NotContains(t, body, "ranking_only=")
		})
	}
}

func TestUsageDailyBreakdownIsNotPaginated(t *testing.T) {
	ctx, _ := contexttest.MockContext(t, "/usage?tab=summary&group=day&page=2")
	var stats []quota.Breakdown
	for day := 31; day > 0; day-- {
		stats = append(stats, quota.Breakdown{Label: fmt.Sprintf("2026-12-%02d", day), Amount: 1})
	}
	items, err := ranked(ctx, scope{}, stats, "day", "repositories")
	require.NoError(t, err)
	require.Len(t, items, 31)
	assert.Equal(t, "2026-12-01", items[0].Display)
	assert.Equal(t, "2026-12-31", items[30].Display)
	assert.Nil(t, ctx.Data["RankingPager"])
}
