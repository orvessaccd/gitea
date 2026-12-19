// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota_test

import (
	"testing"

	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunnerRateSelectionAndAudit(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	check := func(want int64, selfHosted bool, groupID int64, labels ...string) {
		t.Helper()
		rate, err := quota.ResolveRunnerRate(ctx, selfHosted, groupID, labels)
		require.NoError(t, err)
		assert.Equal(t, want, rate)
	}
	check(1000, false, 0)
	check(0, true, 0)
	for _, rate := range []quota.RunnerRate{
		{Label: " Ubuntu-Latest ", MultiplierMilli: 1250},
		{Label: "gpu", MultiplierMilli: 3000},
		{GroupID: 3, MultiplierMilli: 750},
		{GroupID: 3, Label: "GPU", MultiplierMilli: 1700},
		{GroupID: 3, Label: "gpu", MultiplierMilli: 1800},
		{SelfHosted: true, MultiplierMilli: 400},
	} {
		require.NoError(t, quota.SetRunnerRate(ctx, 1, rate, "site pricing"))
	}
	check(1250, false, 0, "ubuntu-latest")
	check(3000, false, 4, "GPU", "ubuntu-latest")
	check(3000, false, 4, "ubuntu-latest", "gpu")
	check(750, false, 3, "ubuntu-latest")
	check(1800, false, 3, "ubuntu-latest", "gpu")
	check(400, true, 3, "gpu")
	rules, err := quota.ListRunnerRates(ctx)
	require.NoError(t, err)
	require.Len(t, rules, 5)
	for _, rule := range rules {
		if rule.GroupID == 3 && rule.Label == "gpu" {
			require.NoError(t, quota.DeleteRunnerRate(ctx, 1, rule.ID, "remove override"))
		}
	}
	check(750, false, 3, "ubuntu-latest", "gpu")
	changes, err := quota.ListPolicyChanges(ctx, quota.Account{}, 20)
	require.NoError(t, err)
	require.Len(t, changes, 7)
	assert.Equal(t, "delete_runner_rate", changes[0].Action)
	assert.Contains(t, changes[0].Before, "multiplier_milli=1800")
	assert.Equal(t, "set_runner_rate", changes[1].Action)
	assert.ErrorIs(t, quota.SetRunnerRate(ctx, 1, quota.RunnerRate{MultiplierMilli: -1}, "invalid"), util.ErrInvalidArgument)
	assert.ErrorIs(t, quota.SetRunnerRate(ctx, 1, quota.RunnerRate{Label: "ab\ncd"}, "invalid"), util.ErrInvalidArgument)
	assert.ErrorIs(t, quota.SetRunnerRate(ctx, 1, quota.RunnerRate{}, " "), util.ErrInvalidArgument)
	assert.ErrorIs(t, quota.SetRunnerRate(ctx, 0, quota.RunnerRate{}, "missing actor"), util.ErrInvalidArgument)
}
