// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"fmt"
	"net/url"
	"testing"
	"time"

	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/util"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdjustmentDirection(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	account := quota.Account{OwnerID: 2}
	admin := scope{Area: site, Account: account, Policy: account}
	org := scope{Area: organization, Linked: true, Policy: quota.Account{OwnerID: 3, EnterpriseID: 1}}
	change := func(s scope, direct bool, direction, value, until string) error {
		ctx, _ := contexttest.MockContext(t, "POST /usage")
		contexttest.LoadUser(t, ctx, 1)
		contexttest.MockRequestPostForm(ctx.Req, url.Values{
			"direction": {direction}, "amount": {value}, "expires": {until},
		})
		return applyAdjustment(ctx, s, "storage_byte_seconds", "temporary adjustment", direct)
	}
	assert.ErrorIs(t, change(org, false, "decrease", "1", ""), util.ErrPermissionDenied)
	assert.ErrorIs(t, change(org, true, "increase", "1", ""), util.ErrPermissionDenied)
	for _, value := range []string{"0", "-12", "+1"} {
		assert.ErrorIs(t, change(admin, true, "decrease", value, ""), util.ErrInvalidArgument)
	}
	assert.ErrorIs(t, change(admin, true, "exempt", "", ""), util.ErrInvalidArgument)
	require.NoError(t, change(admin, true, "decrease", "3720000", ""))
	ctx, _ := contexttest.MockContext(t, "/usage")
	rows, _, err := quota.ListGrantsByStatus(ctx, account, "approved", 1, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "-13392000000000000000", rows[0].AmountExact)
}

func TestCorrectionPreview(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, _ := contexttest.MockContext(t, "/usage")
	account := quota.Account{OwnerID: 2}
	event := quota.Event{
		Key: "correction-preview", OwnerID: account.OwnerID, Resource: "storage_byte_seconds",
		AmountExact: "13392000000000000001", At: time.Now(), Source: "manual",
	}
	require.NoError(t, quota.Record(ctx, event))
	row, found, err := quota.FindEventByKey(ctx, event.Key)
	require.NoError(t, err)
	require.True(t, found)
	target := fmt.Sprintf("/usage?tab=operations&event=%d&owner=", row.ID)
	other, _ := contexttest.MockContext(t, target+"3")
	contexttest.LoadUser(t, other, 1)
	require.NoError(t, prepareCorrection(other, scope{Area: site, Account: quota.Account{OwnerID: 3}}))
	assert.Equal(t, true, other.Data["CorrectionMissing"])
	assert.Nil(t, other.Data["Correction"])

	for _, reversed := range []bool{false, true} {
		if reversed {
			require.NoError(t, quota.Reverse(ctx, 1, account, row.ID, "correct charge"))
		}
		web, _ := contexttest.MockContext(t, target+"2")
		contexttest.LoadUser(t, web, 1)
		show(web, site)
		preview, ok := web.Data["Correction"].(correctionPreview)
		require.True(t, ok)
		assert.Equal(t, "-13392000000000000001 B·s", preview.ExactDelta)
		assert.Equal(t, reversed, preview.AlreadyReversed)
		web.Render = templates.PageRenderer()
		page, err := web.RenderToHTML("usage/operations", web.Data)
		require.NoError(t, err)
		if reversed {
			assert.NotContains(t, string(page), `value="reverse"`)
		} else {
			assert.Contains(t, string(page), `value="reverse"`)
			assert.Contains(t, string(page), preview.ExactDelta)
		}
	}
}
