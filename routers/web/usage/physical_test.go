// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"net/http"
	"testing"

	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/session"
	"gitea.dev/modules/templates"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPhysicalReport(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	const url = "/-/AdminTools/quotas/physical"
	ctx, response := contexttest.MockContext(t, url)
	contexttest.LoadUser(t, ctx, 2)
	Physical(ctx)
	assert.Equal(t, http.StatusNotFound, response.Code)
	require.NoError(t, quota.SavePhysical(ctx, 1, []*quota.Physical{
		{Kind: "artifacts", State: "ready", Backend: "local", LogicalKnown: true, LogicalBytes: 89, StoredBytes: 42, GzipInput: 95, GzipStored: 52},
		{Kind: "lfs", State: "external", Backend: "s3"},
	}))
	ctx, response = contexttest.MockContext(t, url, contexttest.MockContextOption{
		Render: templates.PageRenderer(), SessionStore: session.NewMockMemStore("physical-report"),
	})
	contexttest.LoadUser(t, ctx, 1)
	ctx.Data["SignedUser"] = ctx.Doer
	ctx.Data["IsSigned"] = true
	ctx.Data["IsAdmin"] = true
	ctx.Data["Link"] = url
	ctx.Data["PageData"] = ctx.PageData
	Physical(ctx)
	require.Equal(t, http.StatusOK, response.Code)
	page := response.Body.String()
	assert.Contains(t, page, "</html>")
	assert.Contains(t, page, "usage.physical.state.external")
	assert.Contains(t, page, "usage.physical.compression")
	assert.Contains(t, page, "/-/AdminTools/monitor/cron")
	assert.NotContains(t, page, "#ZgotmplZ")
}
