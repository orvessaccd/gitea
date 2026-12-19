// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/modules/test"
	"gitea.dev/modules/util"
	"gitea.dev/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const cloudConfigURL = "/-/AdminTools/cloud-runners"

func postCloudConfig(t *testing.T, form url.Values, status int) string {
	t.Helper()
	ctx, resp := contexttest.MockContext(t, "POST "+cloudConfigURL+"?confirmed=1")
	ctx.Link = cloudConfigURL
	contexttest.LoadUser(t, ctx, 1)
	contexttest.MockRequestPostForm(ctx.Req, form)
	CloudRunnersPost(ctx)
	require.Equal(t, status, resp.Code, resp.Body.String())
	return resp.Body.String()
}

func renderCloudConfig(t *testing.T, tab, query string) string {
	t.Helper()
	ctx, _ := contexttest.MockContext(t, cloudConfigURL+"?tab="+tab+query)
	contexttest.LoadUser(t, ctx, 1)
	ctx.Link, ctx.Data["Link"], ctx.Data["CloudTab"] = cloudConfigURL, cloudConfigURL, tab
	require.NoError(t, cloudConfigPage(ctx, tab))
	ctx.Render = templates.PageRenderer()
	page, err := ctx.RenderToHTML(templates.TplName("admin/cloud/"+tab), ctx.Data)
	require.NoError(t, err)
	assert.NotContains(t, string(page), "#ZgotmplZ")
	return string(page)
}

func cloudOperation(tab, op string, id, revision int64) url.Values {
	return url.Values{
		"tab": {tab}, "op": {op}, "id": {strconv.FormatInt(id, 10)}, "revision": {strconv.FormatInt(revision, 10)},
	}
}

func TestCloudConfigAccounts(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	t.Cleanup(test.MockVariableValue(&setting.SecretKey, "isolated-config-unit-test"))
	t.Cleanup(test.MockVariableValue(&setting.Actions.Enabled, true))
	t.Cleanup(test.MockVariableValue(&setting.AppURL, "http://localhost:3000/"))
	ctx := t.Context()
	unauthorized, resp := contexttest.MockContext(t, "POST "+cloudConfigURL)
	contexttest.LoadUser(t, unauthorized, 2)
	require.ErrorIs(t, cloudConfigPage(unauthorized, "accounts"), util.ErrPermissionDenied)
	CloudRunnersPost(unauthorized)
	require.Equal(t, http.StatusForbidden, resp.Code)

	assert.Contains(t, renderCloudConfig(t, "accounts", "&new=1"), `name="secret_key"`)
	const access, secret = "test-credential-key", "test-credential-secret"
	create := url.Values{
		"tab": {"accounts"}, "op": {"create"}, "provider": {"aliyun"}, "name": {"Cloud example"},
		"access_key": {access}, "enabled": {"1"},
	}
	assert.NotContains(t, postCloudConfig(t, create, http.StatusBadRequest), access)
	create.Set("secret_key", secret)
	result := postCloudConfig(t, create, http.StatusOK)
	assert.Contains(t, result, "tab=accounts")
	assert.NotContains(t, result, secret)
	rows, total, err := cloudrunner.ListAccounts(ctx, 1, 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	a := rows[0]
	assert.False(t, a.Enabled)
	before := unittest.AssertExistsAndLoadBean(t, &cloudrunner.Account{ID: a.ID})
	require.NotEmpty(t, before.EncryptedSecret)
	for _, query := range []string{"", fmt.Sprintf("&edit=%d", a.ID)} {
		html := renderCloudConfig(t, "accounts", query)
		for _, hidden := range []string{secret, access, before.EncryptedSecret, before.EncryptedAccess} {
			assert.NotContains(t, html, hidden)
		}
	}
	edit := cloudOperation("accounts", "update", a.ID, a.Revision)
	edit.Set("name", "Renamed account")
	edit.Set("provider", a.Provider)
	postCloudConfig(t, edit, http.StatusOK)
	postCloudConfig(t, edit, http.StatusConflict)
	after := unittest.AssertExistsAndLoadBean(t, &cloudrunner.Account{ID: a.ID})
	assert.Equal(t, before.EncryptedSecret, after.EncryptedSecret)
	assert.Equal(t, before.EncryptedAccess, after.EncryptedAccess)
	assert.Equal(t, "Renamed account", after.Name)

	enable := cloudOperation("accounts", "enable", a.ID, after.Revision)
	enable.Set("confirmed", "1")
	for _, site := range []string{"http://runner.example.invalid/", "https://localhost/", "https://127.0.0.1/"} {
		setting.AppURL = site
		assert.Contains(t, postCloudConfig(t, enable, http.StatusBadRequest), "cloud_runner.endpoint")
	}
	setting.AppURL = "https://runner.example.invalid/"
	setting.Actions.Enabled = false
	assert.Contains(t, postCloudConfig(t, enable, http.StatusBadRequest), "cloud_runner.actions_disabled")
	setting.Actions.Enabled = true
	enable.Del("confirmed")
	assert.Contains(t, postCloudConfig(t, enable, http.StatusBadRequest), "confirm_required")
	enable.Set("confirmed", "1")
	postCloudConfig(t, enable, http.StatusOK)
	enabled, err := cloudrunner.GetAccount(ctx, a.ID)
	require.NoError(t, err)
	assert.True(t, enabled.Enabled)
	setting.AppURL = "http://localhost/"
	postCloudConfig(t, cloudOperation("accounts", "disable", a.ID, enabled.Revision), http.StatusOK)
	disabled, err := cloudrunner.GetAccount(ctx, a.ID)
	require.NoError(t, err)
	assert.False(t, disabled.Enabled)
	postCloudConfig(t, cloudOperation("accounts", "delete", a.ID, disabled.Revision), http.StatusOK)
	_, err = cloudrunner.GetAccount(ctx, a.ID)
	require.ErrorIs(t, err, util.ErrNotExist)
	changes, err := quota.ListPolicyChanges(ctx, quota.Account{}, 10)
	require.NoError(t, err)
	require.Len(t, changes, 5)
	for _, change := range changes {
		assert.EqualValues(t, 1, change.ActorID)
		assert.NotContains(t, change.Before+change.After+change.Reason, access)
		assert.NotContains(t, change.Before+change.After+change.Reason, secret)
	}
}

func TestCloudConfigPools(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	t.Cleanup(test.MockVariableValue(&setting.Actions.Enabled, true))
	t.Cleanup(test.MockVariableValue(&setting.AppURL, "https://runner.example.invalid/"))
	ctx := t.Context()
	assert.Contains(t, renderCloudConfig(t, "pools", ""), "account_first")
	account := &cloudrunner.Account{Name: "Test provider", Provider: "tencent", Enabled: true, Revision: 1}
	require.NoError(t, db.Insert(ctx, account))
	create := renderCloudConfig(t, "pools", "&new=1")
	assert.Contains(t, create, account.Name)
	assert.Contains(t, create, `name="billing_group"`)
	assert.Contains(t, create, `name="egress_cost"`)
	assert.NotContains(t, create, `name="currency"`)
	assert.NotContains(t, create, "USD")
	assert.Contains(t, create, "/-/AdminTools/prices")
	assert.Contains(t, create, "/-/prices")
	form := url.Values{
		"tab": {"pools"}, "op": {"create"}, "account_id": {strconv.FormatInt(account.ID, 10)},
		"name": {"Linux runners"}, "label": {"Cloud-Linux"}, "region": {"ap-guangzhou"}, "zone": {"ap-guangzhou-3"},
		"instance_type": {"S5.MEDIUM4"}, "image": {"img-test"}, "job_image": {"ubuntu:24.04"},
		"vpc": {"vpc-test"}, "security_group": {"sg-test"}, "subnet": {"subnet-test"}, "disk_type": {"CLOUD_SSD"},
		"disk_gib": {"40"}, "bandwidth_mbps": {"10"}, "monthly_budget": {"90.000001"},
		"max_concurrent": {"2"}, "allow_long": {"1"}, "enabled": {"1"},
		"billing_group": {" Cloud-CI "}, "egress_cost": {"0.217845"},
	}
	for field, bad := range map[string]string{
		"label": "host", "job_image": "docker://host", "monthly_budget": "-1", "max_concurrent": "0", "disk_gib": "-1",
		"billing_group": "host", "egress_cost": "1.0000001",
	} {
		original := form.Get(field)
		form.Set(field, bad)
		assert.Contains(t, postCloudConfig(t, form, http.StatusBadRequest), field)
		form.Set(field, original)
	}
	form.Set("currency", "USD")
	postCloudConfig(t, form, http.StatusBadRequest)
	form.Del("currency")
	postCloudConfig(t, form, http.StatusOK)
	pool, err := cloudrunner.GetPoolByLabel(ctx, "cloud-linux")
	require.NoError(t, err)
	assert.False(t, pool.Enabled)
	assert.True(t, pool.AllowLong)
	assert.Equal(t, "CNY", pool.Currency)
	assert.Equal(t, "cloud-ci", pool.BillingGroup)
	assert.EqualValues(t, 217_845, pool.EgressCostMicros)
	assert.EqualValues(t, 90_000_001, pool.MonthlyBudgetMicros)
	list := renderCloudConfig(t, "pools", "")
	assert.Contains(t, list, "tab=pricing")
	assert.Contains(t, list, `runs-on: "cloud-ci"`)
	assert.Contains(t, list, `data-clipboard-text="runs-on: &quot;cloud-ci&quot;"`)
	assert.Contains(t, list, "/-/prices")
	edit := renderCloudConfig(t, "pools", fmt.Sprintf("&edit=%d", pool.ID))
	assert.Contains(t, edit, "90.000001")
	assert.Contains(t, edit, `value="cloud-ci"`)
	assert.Contains(t, edit, `value="0.217845"`)
	assert.NotContains(t, edit, "USD")
	postCloudConfig(t, cloudOperation("accounts", "delete", account.ID, account.Revision), http.StatusBadRequest)
	enable := cloudOperation("pools", "enable", pool.ID, pool.Revision)
	enable.Set("confirmed", "1")
	assert.Contains(t, postCloudConfig(t, enable, http.StatusBadRequest), "needs_price")
	form.Set("op", "update")
	form.Set("id", strconv.FormatInt(pool.ID, 10))
	form.Set("revision", strconv.FormatInt(pool.Revision, 10))
	pool.HourlyMicros, pool.LongHourlyMicros, pool.PriceMode, pool.FixedMilli = 600_000, 1_500_000, "fixed", 1250
	pool.EgressCostMicros = 285_000
	require.NoError(t, cloudrunner.SavePool(ctx, pool))
	postCloudConfig(t, form, http.StatusConflict)
	form.Set("revision", strconv.FormatInt(pool.Revision, 10))
	form.Set("currency", "USD")
	postCloudConfig(t, form, http.StatusBadRequest)
	form.Set("currency", "CNY")
	form.Set("egress_cost", "-1")
	assert.Contains(t, postCloudConfig(t, form, http.StatusBadRequest), "egress_cost")
	form.Del("egress_cost")
	form.Del("billing_group")
	form.Set("price_mode", "site")
	form.Set("hourly_micros", "1")
	form.Set("max_concurrent", "3")
	postCloudConfig(t, form, http.StatusOK)
	edited, err := cloudrunner.GetPool(ctx, pool.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, edited.MaxConcurrent)
	assert.Equal(t, pool.Currency, edited.Currency)
	assert.Equal(t, pool.BillingGroup, edited.BillingGroup)
	assert.Equal(t, pool.EgressCostMicros, edited.EgressCostMicros)
	assert.Equal(t, pool.HourlyMicros, edited.HourlyMicros)
	assert.Equal(t, pool.LongHourlyMicros, edited.LongHourlyMicros)
	assert.Equal(t, pool.FixedMilli, edited.FixedMilli)
	assert.Equal(t, pool.PriceMode, edited.PriceMode)
	form.Set("revision", strconv.FormatInt(edited.Revision, 10))
	form.Set("billing_group", "")
	form.Set("egress_cost", "0")
	postCloudConfig(t, form, http.StatusOK)
	edited, err = cloudrunner.GetPool(ctx, pool.ID)
	require.NoError(t, err)
	assert.Empty(t, edited.BillingGroup)
	assert.Zero(t, edited.EgressCostMicros)
	assert.Contains(t, renderCloudConfig(t, "pools", ""), `runs-on: "cloud-linux"`)
	changes, err := quota.ListPolicyChanges(ctx, quota.Account{}, 1)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.Contains(t, changes[0].Before, "billing_group=cloud-ci")
	assert.Contains(t, changes[0].Before, "egress_cost_per_gb=0.285")
	assert.Contains(t, changes[0].After, "billing_group=cloud-linux")
	assert.Contains(t, changes[0].After, "egress_cost_per_gb=0")
	enable.Set("revision", strconv.FormatInt(edited.Revision, 10))
	enable.Del("confirmed")
	postCloudConfig(t, enable, http.StatusBadRequest)
	enable.Set("confirmed", "1")
	postCloudConfig(t, enable, http.StatusOK)
	enabled, err := cloudrunner.GetPool(ctx, pool.ID)
	require.NoError(t, err)
	assert.True(t, enabled.Enabled)
	postCloudConfig(t, cloudOperation("pools", "disable", pool.ID, enabled.Revision), http.StatusOK)
	disabled, err := cloudrunner.GetPool(ctx, pool.ID)
	require.NoError(t, err)
	assert.False(t, disabled.Enabled)
	postCloudConfig(t, cloudOperation("pools", "delete", pool.ID, disabled.Revision), http.StatusOK)
	_, err = cloudrunner.GetPool(ctx, pool.ID)
	require.ErrorIs(t, err, util.ErrNotExist)
}

func TestCloudConfigPagination(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	t.Cleanup(test.MockVariableValue(&setting.UI.Admin.OrgPagingNum, 1))
	for _, name := range []string{"Account A", "Account B"} {
		require.NoError(t, db.Insert(t.Context(), &cloudrunner.Account{Name: name, Provider: "aliyun", Revision: 1}))
	}
	page := renderCloudConfig(t, "accounts", "&page=2&access_key=hidden-access&secret_key=hidden-secret")
	assert.NotContains(t, page, "hidden-access")
	assert.NotContains(t, page, "hidden-secret")
	assert.NotContains(t, page, "Account A")
	assert.Contains(t, page, "Account B")
	assert.Contains(t, page, "tab=accounts")
	assert.Contains(t, page, "pagination menu")
}
