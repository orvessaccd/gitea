// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	stdctx "context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/modules/container"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	cloudrunner_service "gitea.dev/services/cloudrunner"
	"gitea.dev/services/context"
)

const cloudConfigPrefix = "cloud_runner.config."

type cloudPoolRow struct {
	*cloudrunner.Pool
	Account                                *cloudrunner.Account
	Group                                  string
	Active                                 int64
	Accrued, Reserved, Budget              string
	HourlyCost, LongHourlyCost, EgressCost string
	Priced                                 bool
}

func cloudConfigPage(ctx *context.Context, tab string) error {
	if !cloudAdmin(ctx) {
		return util.ErrPermissionDenied
	}
	if tab != "accounts" && tab != "pools" {
		return util.ErrNotExist
	}
	opts := db.ListOptions{Page: ctx.FormInt("page"), PageSize: setting.UI.Admin.OrgPagingNum}
	opts.SetDefaultValues()
	opts.PageSize = min(opts.PageSize, 200)
	ctx.Data["CloudConfigPage"] = opts.Page
	query := ctx.Req.URL.Query()
	if query.Has("new") || query.Has("edit") {
		if query.Has("new") && (query.Get("new") != "1" || query.Has("edit")) {
			return util.ErrInvalidArgument
		}
		var id int64
		if query.Has("edit") {
			var err error
			id, err = strconv.ParseInt(query.Get("edit"), 10, 64)
			if err != nil || id <= 0 {
				return util.ErrNotExist
			}
		}
		return cloudConfigEditor(ctx, tab, id)
	}
	var total int64
	if tab == "accounts" {
		accounts, count, err := cloudrunner.ListAccounts(ctx, opts.Page, opts.PageSize)
		if err != nil {
			return err
		}
		ctx.Data["Accounts"], total = accounts, count
	} else {
		pools, count, err := cloudrunner.ListPools(ctx, opts.Page, opts.PageSize)
		if err != nil {
			return err
		}
		rows, err := cloudPoolRows(ctx, pools)
		if err != nil {
			return err
		}
		ctx.Data["Pools"], total = rows, count
		if count == 0 {
			_, accounts, err := cloudrunner.ListAccounts(ctx, 1, 1)
			if err != nil {
				return err
			}
			ctx.Data["CloudNeedsAccount"] = accounts == 0
		}
	}
	ctx.Data["CloudConfigTotal"] = total
	pager := context.NewPagerBuilder(ctx).TotalCount(total).PerPageLimit(opts.PageSize).CurPage(opts.Page).Build()
	pager.RemoveParam(container.SetOf("access_key", "secret_key"))
	ctx.Data["Page"] = pager
	return nil
}

func cloudConfigEditor(ctx *context.Context, tab string, id int64) error {
	if tab == "accounts" {
		account := &cloudrunner.Account{Provider: "aliyun"}
		if id != 0 {
			var err error
			account, err = cloudrunner.GetAccount(ctx, id)
			if err != nil {
				return err
			}
		}
		ctx.Data["CloudAccount"] = account
		return nil
	}
	accounts, _, err := cloudrunner.ListAccounts(ctx, 1, -1)
	if err != nil {
		return err
	}
	pool := &cloudrunner.Pool{Currency: "CNY", PriceMode: "site", MaxConcurrent: 1}
	if id != 0 {
		pool, err = cloudrunner.GetPool(ctx, id)
		if err != nil {
			return err
		}
	} else if value := ctx.FormTrim("account"); value != "" {
		pool.AccountID, err = strconv.ParseInt(value, 10, 64)
		if err != nil || pool.AccountID <= 0 {
			return util.ErrInvalidArgument
		}
	} else if len(accounts) == 1 {
		pool.AccountID = accounts[0].ID
	}
	ctx.Data["Accounts"] = accounts
	ctx.Data["CloudPool"] = pool
	ctx.Data["CloudBudget"] = cloudrunner.FormatMicros(pool.MonthlyBudgetMicros)
	ctx.Data["CloudEgressCost"] = cloudrunner.FormatMicros(pool.EgressCostMicros)
	return nil
}

func cloudPoolRows(ctx stdctx.Context, pools []*cloudrunner.Pool) ([]cloudPoolRow, error) {
	if len(pools) == 0 {
		return nil, nil
	}
	ids, accountIDs := make([]int64, len(pools)), make([]int64, len(pools))
	for i, pool := range pools {
		ids[i], accountIDs[i] = pool.ID, pool.AccountID
	}
	accounts, err := cloudrunner.GetAccountsByIDs(ctx, accountIDs)
	if err != nil {
		return nil, err
	}
	usage, err := cloudrunner.GetPoolsUsage(ctx, ids, time.Time{})
	if err != nil {
		return nil, err
	}
	rows := make([]cloudPoolRow, len(pools))
	for i, pool := range pools {
		u := usage[pool.ID]
		rows[i] = cloudPoolRow{
			Pool: pool, Account: accounts[pool.AccountID], Group: cloudrunner.GroupName(pool), Active: u.Active,
			Accrued: cloudrunner.FormatMicros(u.AccruedMicros), Reserved: cloudrunner.FormatMicros(u.ReservedMicros),
			Budget: cloudrunner.FormatMicros(pool.MonthlyBudgetMicros), Priced: cloudrunner.ValidatePricing(pool) == nil,
			HourlyCost: cloudrunner.FormatMicros(pool.HourlyMicros), LongHourlyCost: cloudrunner.FormatMicros(pool.LongHourlyMicros),
			EgressCost: cloudrunner.FormatMicros(pool.EgressCostMicros),
		}
	}
	return rows, nil
}

type cloudConfigIssue struct{ field, key string }

func (e *cloudConfigIssue) Error() string { return cloudConfigPrefix + e.key }

func cloudConfigFailure(ctx *context.Context, tab string, err error) {
	switch {
	case errors.Is(err, util.ErrNotExist):
		ctx.JSONErrorNotFound()
	case errors.Is(err, cloudrunner.ErrConflict):
		ctx.JSON(http.StatusConflict, map[string]string{"errorMessage": ctx.Locale.TrString(cloudConfigPrefix + "conflict")})
	case errors.Is(err, cloudrunner.ErrInUse):
		ctx.JSONError(ctx.Tr(cloudConfigPrefix + "in_use_" + tab))
	case errors.Is(err, cloudrunner.ErrCredentials):
		ctx.JSONError(ctx.Tr(cloudConfigPrefix + "key_error"))
	case errors.Is(err, util.ErrAlreadyExist):
		ctx.JSONErrorWithField(ctx.Tr(cloudConfigPrefix+"duplicate_"+tab), util.Iif(tab == "accounts", "name", "label"))
	case errors.Is(err, cloudrunner.ErrUnavailable):
		ctx.JSONError(ctx.Tr(cloudConfigPrefix + "unavailable"))
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.JSONError(ctx.Tr(cloudConfigPrefix + "invalid_" + tab))
	default:
		if issue, ok := errors.AsType[*cloudConfigIssue](err); ok {
			if issue.field != "" {
				ctx.JSONErrorWithField(ctx.Tr(issue.Error()), issue.field)
			} else {
				ctx.JSONError(ctx.Tr(issue.Error()))
			}
			return
		}
		// Provider and database errors can contain credential material.
		ctx.JSON(http.StatusInternalServerError, map[string]string{"errorMessage": ctx.Locale.TrString(cloudConfigPrefix + "save_error")})
	}
}

func cloudConfigPost(ctx *context.Context, tab string) {
	if !cloudAdmin(ctx) || ctx.Req.Method != http.MethodPost || (tab != "accounts" && tab != "pools") {
		ctx.JSONErrorNotFound()
		return
	}
	op := ctx.Req.PostFormValue("op")
	form := ctx.Req.PostForm
	var id, revision int64
	switch op {
	case "create":
		if form.Has("id") || form.Has("revision") {
			ctx.JSONErrorAuto(util.ErrInvalidArgument)
			return
		}
	case "update", "enable", "disable", "delete":
		var err error
		id, err = strconv.ParseInt(form.Get("id"), 10, 64)
		if err != nil || id <= 0 {
			ctx.JSONErrorAuto(util.ErrInvalidArgument)
			return
		}
		revision, err = strconv.ParseInt(form.Get("revision"), 10, 64)
		if err != nil || revision <= 0 {
			cloudConfigFailure(ctx, tab, cloudrunner.ErrConflict)
			return
		}
	default:
		ctx.JSONErrorAuto(util.ErrInvalidArgument)
		return
	}
	if op == "enable" {
		if !setting.Actions.Enabled {
			ctx.JSONError(ctx.Tr("cloud_runner.actions_disabled"))
			return
		}
		if cloudrunner_service.CheckEndpoint() != nil {
			ctx.JSONError(ctx.Tr("cloud_runner.endpoint"))
			return
		}
		if form.Get("confirmed") != "1" {
			ctx.JSONErrorWithField(ctx.Tr(cloudConfigPrefix+"confirm_required"), "confirmed")
			return
		}
	}
	err := db.WithTx(ctx, func(tx stdctx.Context) error {
		change := quota.PolicyChange{
			ActorID: ctx.Doer.ID, Action: "cloud_runner." + tab + "." + op, Resource: "runner_seconds",
			Reason: ctx.Locale.TrString(cloudConfigPrefix + op + "_" + tab),
		}
		var err error
		if tab == "accounts" {
			err = cloudAccountChange(tx, form, id, revision, &change)
		} else {
			err = cloudPoolChange(tx, form, id, revision, &change)
		}
		if err != nil {
			return err
		}
		return quota.RecordPolicyChange(tx, change)
	})
	if err != nil {
		cloudConfigFailure(ctx, tab, err)
		return
	}
	ctx.Flash.Success(ctx.Tr(cloudConfigPrefix + "done_" + op))
	target := url.Values{"tab": {tab}}
	if p, err := strconv.Atoi(form.Get("page")); err == nil && p > 1 && op != "create" {
		target.Set("page", strconv.Itoa(p))
	}
	ctx.JSONRedirect(ctx.Link + "?" + target.Encode())
}

func cloudAccountSnapshot(a *cloudrunner.Account) string {
	return fmt.Sprintf("account=%d provider=%s enabled=%t", a.ID, a.Provider, a.Enabled)
}

func cloudAccountChange(ctx stdctx.Context, form url.Values, id, revision int64, change *quota.PolicyChange) error {
	account := new(cloudrunner.Account)
	if id != 0 {
		var err error
		account, err = cloudrunner.GetAccount(ctx, id)
		if err != nil {
			return err
		}
		if account.Revision != revision {
			return cloudrunner.ErrConflict
		}
		change.Before = cloudAccountSnapshot(account)
	}
	switch form.Get("op") {
	case "delete":
		return cloudrunner.DeleteAccount(ctx, id, revision)
	case "enable", "disable":
		account.Enabled = form.Get("op") == "enable"
		if err := cloudrunner.SetAccountEnabled(ctx, id, revision, account.Enabled); err != nil {
			return err
		}
		change.After = cloudAccountSnapshot(account)
		return nil
	}
	access, secret := form.Get("access_key"), form.Get("secret_key")
	provider := form.Get("provider")
	if (access == "") != (secret == "") || (access == "" && (id == 0 || account.Provider != provider)) {
		return &cloudConfigIssue{"access_key", "key_pair"}
	}
	account.Name, account.Provider = strings.TrimSpace(form.Get("name")), provider
	if err := cloudrunner.SaveAccount(ctx, account, access, secret); err != nil {
		return err
	}
	change.After = cloudAccountSnapshot(account) + fmt.Sprintf(" keys_updated=%t", access != "")
	return nil
}

func cloudPoolSnapshot(p *cloudrunner.Pool) string {
	return fmt.Sprintf("pool=%d account=%d label=%s billing_group=%s enabled=%t concurrent=%d budget=%s currency=%s egress_cost_per_gb=%s long=%t",
		p.ID, p.AccountID, p.Label, cloudrunner.GroupName(p), p.Enabled, p.MaxConcurrent,
		cloudrunner.FormatMicros(p.MonthlyBudgetMicros), p.Currency, cloudrunner.FormatMicros(p.EgressCostMicros), p.AllowLong)
}

func cloudPoolChange(ctx stdctx.Context, form url.Values, id, revision int64, change *quota.PolicyChange) error {
	pool := &cloudrunner.Pool{PriceMode: "site", Currency: "CNY"}
	if id != 0 {
		var err error
		pool, err = cloudrunner.GetPool(ctx, id)
		if err != nil {
			return err
		}
		if pool.Revision != revision {
			return cloudrunner.ErrConflict
		}
		change.Before = cloudPoolSnapshot(pool)
	}
	switch form.Get("op") {
	case "delete":
		return cloudrunner.DeletePool(ctx, id, revision)
	case "enable", "disable":
		pool.Enabled = form.Get("op") == "enable"
		if pool.Enabled {
			account, err := cloudrunner.GetAccount(ctx, pool.AccountID)
			if err != nil {
				return err
			}
			if !account.Enabled {
				return &cloudConfigIssue{"", "account_off"}
			}
			if cloudrunner.ValidatePricing(pool) != nil {
				return &cloudConfigIssue{"", "needs_price"}
			}
		}
		if err := cloudrunner.SetPoolEnabled(ctx, id, revision, pool.Enabled); err != nil {
			return err
		}
	default:
		// Keep compute prices from the revision loaded above. Both editors can update egress cost.
		if err := readCloudPoolConfig(form, pool); err != nil {
			return err
		}
		if err := cloudrunner.SavePool(ctx, pool); err != nil {
			return err
		}
	}
	change.After = cloudPoolSnapshot(pool)
	return nil
}

func readCloudPoolConfig(form url.Values, pool *cloudrunner.Pool) error {
	for _, currency := range form["currency"] {
		if currency != "CNY" {
			return &cloudConfigIssue{"", "currency"}
		}
	}
	if pool.Currency != "CNY" {
		return &cloudConfigIssue{"", "currency"}
	}
	var err error
	pool.AccountID, err = strconv.ParseInt(form.Get("account_id"), 10, 64)
	if err != nil || pool.AccountID <= 0 {
		return &cloudConfigIssue{"account_id", "choose_account"}
	}
	for _, f := range []struct {
		name   string
		target *string
	}{
		{"name", &pool.Name},
		{"label", &pool.Label},
		{"region", &pool.Region},
		{"zone", &pool.Zone},
		{"instance_type", &pool.InstanceType},
		{"image", &pool.Image},
		{"job_image", &pool.JobImage},
		{"vpc", &pool.VPC},
		{"subnet", &pool.Subnet},
		{"security_group", &pool.SecurityGroup},
		{"disk_type", &pool.DiskType},
	} {
		*f.target = strings.TrimSpace(form.Get(f.name))
		if *f.target == "" {
			return &cloudConfigIssue{f.name, "required"}
		}
	}
	if cloudrunner.ValidateLabel(pool.Label) != nil {
		return &cloudConfigIssue{"label", "label_help"}
	}
	if form.Has("billing_group") {
		pool.BillingGroup = strings.TrimSpace(form.Get("billing_group"))
		if pool.BillingGroup != "" && cloudrunner.ValidateLabel(pool.BillingGroup) != nil {
			return &cloudConfigIssue{"billing_group", "label_help"}
		}
	}
	if cloudrunner.ValidateJobImage(pool.JobImage) != nil {
		return &cloudConfigIssue{"job_image", "job_image_help"}
	}
	for _, f := range []struct {
		name   string
		target *int
		min    int64
	}{
		{"disk_gib", &pool.DiskGiB, 0},
		{"bandwidth_mbps", &pool.BandwidthMbps, 0},
		{"max_concurrent", &pool.MaxConcurrent, 1},
	} {
		value, err := strconv.ParseInt(form.Get(f.name), 10, 32)
		if err != nil || value < f.min {
			return &cloudConfigIssue{f.name, "invalid_" + f.name}
		}
		*f.target = int(value)
	}
	pool.MonthlyBudgetMicros, err = cloudrunner.ParseMicros(form.Get("monthly_budget"))
	if err != nil {
		return &cloudConfigIssue{"monthly_budget", "invalid_budget"}
	}
	if form.Has("egress_cost") {
		pool.EgressCostMicros, err = cloudrunner.ParseMicros(form.Get("egress_cost"))
		if err != nil {
			return &cloudConfigIssue{"egress_cost", "invalid_budget"}
		}
	}
	pool.AllowLong = form.Get("allow_long") == "1"
	if pool.AllowLong && pool.HourlyMicros > 0 && pool.LongHourlyMicros <= 0 {
		return &cloudConfigIssue{"allow_long", "long_price"}
	}
	return nil
}
