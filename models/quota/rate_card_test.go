// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota_test

import (
	"testing"
	"time"

	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPriceIntervals(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(at)()
	initial, err := quota.PricesAt(ctx, at)
	require.NoError(t, err)
	assert.EqualValues(t, quota.CNYUnit, initial.UnitPrice(quota.RunnerEgressBytes))
	assert.EqualValues(t, quota.BillingGB, initial.EgressLimitBytes)
	assert.Zero(t, initial.UnitPrice("upload_bytes"))

	first := *initial
	first.UploadGBMicros = 100_000
	require.NoError(t, quota.SavePrices(ctx, 1, first, "initial rates"))
	require.ErrorIs(t, quota.SavePrices(ctx, 1, *initial, "outdated form"), quota.ErrPriceConflict)
	second, err := quota.PricesAt(ctx, at)
	require.NoError(t, err)
	second.UploadGBMicros = 500_000
	require.NoError(t, quota.SavePrices(ctx, 1, *second, "correct quoted rate"))
	versions, err := quota.PriceIntervals(ctx, at.Add(-time.Minute), at.Add(time.Minute))
	require.NoError(t, err)
	require.Len(t, versions, 2)
	assert.Zero(t, versions[0].UploadGBMicros)
	assert.EqualValues(t, 500_000, versions[1].UploadGBMicros)
	previous, err := quota.PriceIntervals(ctx, at.Add(-time.Minute), at)
	require.NoError(t, err)
	require.Len(t, previous, 1)
	assert.Zero(t, previous[0].UploadGBMicros)
}
