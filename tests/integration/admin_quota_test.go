// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"net/http"
	"testing"

	"gitea.dev/tests"

	"github.com/stretchr/testify/assert"
)

func TestAdminQuotaAdjustmentLabels(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	admin := loginUser(t, "user1")
	const path = "/-/AdminTools/quotas?owner=2&tab=adjustments&lang=zh-CN"
	resp := admin.MakeRequest(t, NewRequest(t, "GET", path), http.StatusOK)
	doc := NewHTMLParser(t, resp.Body)
	// html/template treats data-action as a URL and percent-encodes non-ASCII text.
	for direction, label := range map[string]string{
		"increase": "确认增加",
		"decrease": "确认减少",
		"exempt":   "确认豁免",
	} {
		input := doc.Find("#usage-" + direction)
		assert.Equal(t, label, input.AttrOr("data-submit-label", ""), direction)
	}
}
