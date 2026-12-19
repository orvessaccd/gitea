// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner_test

import (
	"strings"
	"testing"

	cloud "gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/json"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAccess = "cloud-test-access"
	testSecret = "not-real+test/value=="
)

func prepareCloudAccount(t *testing.T) *cloud.Account {
	t.Helper()
	require.NoError(t, unittest.PrepareTestDatabase())
	t.Cleanup(test.MockVariableValue(&setting.SecretKey, "isolated-cloud-runner-test-key"))
	account := &cloud.Account{Name: "test cloud", Provider: "aliyun", Enabled: true}
	require.NoError(t, cloud.SaveAccount(t.Context(), account, testAccess, testSecret))
	return account
}

func newCloudPool(accountID int64) *cloud.Pool {
	return &cloud.Pool{
		AccountID: accountID, Name: "Build", Label: "Cloud-Build", Region: "cn-hangzhou", Zone: "cn-hangzhou-i",
		Image: "m-example", InstanceType: "ecs.g6.large", VPC: "vpc-sample", Subnet: "vsw-sample", SecurityGroup: "sg-sample",
		DiskType: "cloud_essd", DiskGiB: 40, BandwidthMbps: 5, JobImage: "registry.example.org:5000/example/runner:24.04",
		MaxConcurrent: 2, MonthlyBudgetMicros: 1000, Enabled: true, Currency: "CNY", PriceMode: "fixed",
		HourlyMicros: 3600, FixedMilli: 1500, AllowLong: true, LongHourlyMicros: 7200,
	}
}

func TestCloudAccountCredentials(t *testing.T) {
	account := prepareCloudAccount(t)
	ctx := t.Context()
	require.Positive(t, account.ID)
	assert.EqualValues(t, 1, account.Revision)
	assert.Empty(t, account.EncryptedAccess)
	assert.Empty(t, account.EncryptedSecret)
	raw, ok, err := db.GetByID[cloud.Account](ctx, account.ID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.NotEmpty(t, raw.EncryptedAccess)
	assert.NotEmpty(t, raw.EncryptedSecret)
	for _, field := range []string{raw.EncryptedAccess, raw.EncryptedSecret} {
		assert.NotContains(t, field, testAccess)
		assert.NotContains(t, field, testSecret)
	}
	encoded, err := json.Marshal(raw)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), raw.EncryptedAccess)
	assert.NotContains(t, string(encoded), raw.EncryptedSecret)
	loaded, err := cloud.GetAccount(ctx, account.ID)
	require.NoError(t, err)
	all, total, err := cloud.ListAccounts(ctx, 1, -1)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, all, 1)
	selected, err := cloud.GetAccountsByIDs(ctx, []int64{account.ID})
	require.NoError(t, err)
	for _, row := range []*cloud.Account{loaded, all[0], selected[account.ID]} {
		require.NotNil(t, row)
		assert.Empty(t, row.EncryptedAccess)
		assert.Empty(t, row.EncryptedSecret)
	}

	loaded.Name = "renamed"
	loaded.EncryptedAccess = "must be ignored"
	require.NoError(t, cloud.SaveAccount(ctx, loaded, "", ""))
	require.ErrorIs(t, cloud.SaveAccount(ctx, account, "", ""), cloud.ErrConflict)
	require.ErrorIs(t, cloud.SaveAccount(ctx, loaded, testAccess, ""), util.ErrInvalidArgument)
	access, secret, err := cloud.GetCredentials(ctx, account.ID)
	require.NoError(t, err)
	assert.Equal(t, testAccess, access)
	assert.Equal(t, testSecret, secret)

	require.NoError(t, cloud.SaveAccount(ctx, loaded, "next-access", "next-secret"))
	require.NoError(t, cloud.SetAccountEnabled(ctx, loaded.ID, loaded.Revision, false))
	access, secret, err = cloud.GetCredentials(ctx, account.ID)
	require.NoError(t, err)
	assert.Equal(t, "next-access", access)
	assert.Equal(t, "next-secret", secret)

	defer test.MockVariableValue(&setting.SecretKey, "a-different-test-key")()
	access, secret, err = cloud.GetCredentials(ctx, account.ID)
	require.ErrorIs(t, err, cloud.ErrCredentials)
	assert.Empty(t, access)
	assert.Empty(t, secret)
	assert.NotContains(t, err.Error(), "next-secret")
}

func TestCloudPoolValidation(t *testing.T) {
	for _, label := range []string{"host", "HoSt", "_cloud", "-k", "a+b", "gpu:host", "$HOME", "cloud with spaces", "x\ncommand", strings.Repeat("a", 129)} {
		assert.ErrorIs(t, cloud.ValidateLabel(label), util.ErrInvalidArgument, label)
	}
	for _, image := range []string{"ubuntu", "repo/job:1.2.3", "docker.io/official/image:Tag_1", "registry.example:5000/team/project@sha256:" + strings.Repeat("b", 64)} {
		assert.NoError(t, cloud.ValidateJobImage(image), image)
	}
	for _, image := range []string{"", "host", "docker://ubuntu:latest", "ubuntu --privileged", "--volume=/", "a/../b", "name:", "team//image", "repo:65536/other", "ubuntu;sh", "ubuntu@sha256:12", "build:tag\ncmd", "https://example.invalid/job"} {
		assert.ErrorIs(t, cloud.ValidateJobImage(image), util.ErrInvalidArgument, image)
	}
	base := newCloudPool(1)
	require.NoError(t, cloud.ValidatePool(base, "aliyun"))
	for _, change := range []func(*cloud.Pool){
		func(p *cloud.Pool) { p.Region = "cn-hangzhou.example.org" },
		func(p *cloud.Pool) { p.Zone = "cn-beijing-a" },
		func(p *cloud.Pool) { p.InstanceType = "ecs.a.x;rm" },
		func(p *cloud.Pool) { p.VPC = "" },
		func(p *cloud.Pool) { p.Subnet = "subnet-example" },
		func(p *cloud.Pool) { p.SecurityGroup = "sg?id" },
		func(p *cloud.Pool) { p.MonthlyBudgetMicros = -1 },
		func(p *cloud.Pool) { p.EgressCostMicros = -1 },
		func(p *cloud.Pool) { p.BillingGroup = "host" },
		func(p *cloud.Pool) { p.BillingGroup = "group:host" },
		func(p *cloud.Pool) { p.HourlyMicros = 0 },
		func(p *cloud.Pool) { p.LongHourlyMicros = 0 },
		func(p *cloud.Pool) { p.Currency = "EUR" },
		func(p *cloud.Pool) { p.Currency = "USD" },
		func(p *cloud.Pool) { p.MaxConcurrent = 0 },
		func(p *cloud.Pool) { p.BandwidthMbps = 101 },
	} {
		candidate := *base
		change(&candidate)
		assert.ErrorIs(t, cloud.ValidatePool(&candidate, "aliyun"), util.ErrInvalidArgument)
	}
	base.Region, base.Zone = "ap-shanghai", "ap-shanghai-2"
	base.Subnet, base.InstanceType, base.Image, base.DiskType = "subnet-id", "S5.MEDIUM4", "img-sample", "CLOUD_SSD"
	require.NoError(t, cloud.ValidatePool(base, "tencent"))
}

func TestCloudPoolLifecycle(t *testing.T) {
	a := prepareCloudAccount(t)
	ctx := t.Context()
	p := newCloudPool(a.ID)
	p.Enabled = false
	p.PriceMode, p.HourlyMicros, p.LongHourlyMicros, p.FixedMilli = "site", 0, 0, 0
	require.NoError(t, cloud.SavePool(ctx, p))
	assert.Equal(t, "cloud-build", p.Label)
	require.ErrorIs(t, cloud.SetPoolEnabled(ctx, p.ID, p.Revision, true), util.ErrInvalidArgument)
	dup := newCloudPool(a.ID)
	require.ErrorIs(t, cloud.SavePool(ctx, dup), util.ErrAlreadyExist)
	stale := *p
	p.Enabled, p.HourlyMicros, p.LongHourlyMicros = true, 3600, 7200
	require.NoError(t, cloud.SavePool(ctx, p))
	require.ErrorIs(t, cloud.SavePool(ctx, &stale), cloud.ErrConflict)
	stored, err := cloud.GetPoolByLabel(ctx, "CLOUD-BUILD")
	require.NoError(t, err)
	assert.Equal(t, p, stored)
	require.ErrorIs(t, cloud.DeleteAccount(ctx, a.ID, a.Revision), cloud.ErrInUse)
	require.NoError(t, cloud.SetAccountEnabled(ctx, a.ID, a.Revision, false))
	live, err := cloud.ListEnabledPools(ctx)
	require.NoError(t, err)
	assert.Empty(t, live)
	require.NoError(t, cloud.SetPoolEnabled(ctx, p.ID, p.Revision, false))
	require.ErrorIs(t, cloud.DeletePool(ctx, p.ID, p.Revision), cloud.ErrConflict)
	require.NoError(t, cloud.DeletePool(ctx, p.ID, p.Revision+1))
	require.NoError(t, cloud.DeleteAccount(ctx, a.ID, a.Revision+1))
	_, _, err = cloud.GetCredentials(ctx, a.ID)
	require.ErrorIs(t, err, util.ErrNotExist)
}
