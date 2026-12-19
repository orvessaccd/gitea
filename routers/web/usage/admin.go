// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"net/url"
	"slices"
	"strconv"
	"time"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	org_model "gitea.dev/models/organization"
	"gitea.dev/models/quota"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/container"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
	quota_service "gitea.dev/services/quota"
)

var pageSizes = []int{5, 10, 25, 50, 100}

func pageLimit(ctx *context.Context) int {
	size := ctx.FormInt("page_size")
	if !slices.Contains(pageSizes, size) {
		size = util.Iif(ctx.FormString("tab") == "history", 5, 25)
	}
	return max(1, min(size, setting.API.MaxResponseItems))
}

func paginate(ctx *context.Context, total int64, page int) {
	size := pageLimit(ctx)
	pager := context.NewPagerBuilder(ctx).TotalCount(total).CurPage(page).PerPageLimit(size).Build()
	pager.RemoveParam(container.SetOf("compose", "inbox"))
	if last := pager.Paginator.Current(); page > last {
		q := ctx.Req.URL.Query()
		q.Set("page", strconv.Itoa(last))
		ctx.Redirect(ctx.Link + "?" + q.Encode())
		return
	}
	options := make([]int, 0, len(pageSizes))
	for _, n := range pageSizes {
		if n <= setting.API.MaxResponseItems {
			options = append(options, n)
		}
	}
	ctx.Data["Total"] = total
	ctx.Data["PageSize"] = size
	ctx.Data["PageSizes"] = options
	ctx.Data["Page"] = pager
}

type accountRow struct {
	ID                 int64
	Name, Display, URL string
	Inactive           bool
}

func accounts(ctx *context.Context, s scope, page int) error {
	pageSize := pageLimit(ctx)
	q := ctx.FormTrim("q")
	kind := ctx.FormString("kind", "user")
	status := ctx.FormString("status")
	if kind == "organization" {
		if status != "" && status != "standalone" && status != "linked" {
			return util.ErrInvalidArgument
		}
	} else if status != "" && status != "active" && status != "inactive" {
		return util.ErrInvalidArgument
	}
	rows := make([]accountRow, 0, pageSize)
	back := url.Values{"tab": {"accounts"}, "kind": {kind}, "q": {q}, "status": {status}, "page": {strconv.Itoa(page)}}
	back.Set("page_size", strconv.Itoa(pageSize))
	if kind == "enterprise" {
		suspended := optional.None[bool]()
		if status != "" {
			suspended = optional.Some(status == "inactive")
		}
		entries, total, err := enterprise_model.ListAllWithStatus(ctx, q, suspended, page, pageSize)
		if err != nil {
			return err
		}
		for _, ent := range entries {
			rows = append(rows, accountRow{ID: ent.ID, Name: ent.Slug, Display: ent.Name, Inactive: ent.Suspended, URL: withParam(s.Link, "enterprise", ent.ID)})
		}
		paginate(ctx, total, page)
	} else {
		types := []user_model.UserType{user_model.UserTypeIndividual, user_model.UserTypeBot}
		if kind == "organization" {
			types = []user_model.UserType{user_model.UserTypeOrganization}
		} else if kind != "user" {
			return util.ErrInvalidArgument
		}
		opt := user_model.SearchUserOptions{
			ListOptions: db.ListOptions{Page: page, PageSize: pageSize}, Keyword: q,
			Types: types, Actor: ctx.Doer, SearchByEmail: true,
		}
		if kind == "user" && status != "" {
			opt.IsActive = optional.Some(status == "active")
		} else if kind == "organization" && status != "" {
			opt.IsEnterpriseOrg = optional.Some(status == "linked")
		}
		users, total, err := user_model.SearchUsers(ctx, opt)
		if err != nil {
			return err
		}
		for _, u := range users {
			rows = append(rows, accountRow{ID: u.ID, Name: u.Name, Display: u.FullName, Inactive: !u.IsOrganization() && !u.IsActive, URL: withParam(s.Link, "owner", u.ID)})
		}
		paginate(ctx, total, page)
	}
	for i := range rows {
		rows[i].URL += "&back=" + url.QueryEscape(back.Encode())
	}
	ctx.Data["Accounts"] = rows
	ctx.Data["Keyword"] = q
	ctx.Data["Kind"] = kind
	ctx.Data["Status"] = status
	return nil
}

type balanceRow struct {
	ID                    int64
	Enterprise            bool
	URL, Name, Used, Peak string
}

func balances(ctx *context.Context, s scope, month, resource string, page int) error {
	if month == "" {
		month = time.Now().UTC().Format(monthFormat)
	}
	entries, total, err := quota.ListBalances(ctx, month, resource, page, pageLimit(ctx))
	if err != nil {
		return err
	}
	rows := make([]balanceRow, 0, len(entries))
	var owners, enterprises []int64
	for _, entry := range entries {
		if entry.GroupID < 0 {
			enterprises = append(enterprises, -entry.GroupID)
		} else {
			owners = append(owners, entry.GroupID)
		}
	}
	names := make(map[int64]string, len(entries))
	if len(owners) > 0 {
		query := db.GetEngine(ctx).In("`user`.id", owners).And(org_model.OrgViewerCondition(ctx, ctx.Doer))
		users, _, err := user_model.FindVisibleUsers(query, ctx.Doer, db.ListOptionsAll)
		if err != nil {
			return err
		}
		for _, user := range users {
			names[user.ID] = user.DisplayNameWithFullName()
		}
	}
	if len(enterprises) > 0 {
		var matches []enterprise_model.Enterprise
		if err := db.GetEngine(ctx).In("id", enterprises).And(enterprise_model.AllowedEnterpriseRequestCondition(ctx, ctx.Doer.ID, "id")).Cols("id", "name").Find(&matches); err != nil {
			return err
		}
		for _, ent := range matches {
			names[-ent.ID] = ent.Name
		}
	}
	back := url.Values{"tab": {"balances"}, "month": {month}, "resource": {resource}, "page": {strconv.Itoa(page)}}
	back.Set("page_size", strconv.Itoa(pageLimit(ctx)))
	for _, b := range entries {
		id, key := b.GroupID, "owner"
		if id < 0 {
			id, key = -id, "enterprise"
		}
		rows = append(rows, balanceRow{
			Name: names[b.GroupID],
			ID:   id, Enterprise: key == "enterprise", URL: withParam(s.Link, key, id) + "&back=" + url.QueryEscape(back.Encode()),
			Used: format(ctx, b.Resource, exact(b.UsedExact, b.Used)), Peak: format(ctx, b.Resource, strconv.FormatInt(b.Peak, 10)),
		})
	}
	ctx.Data["Balances"] = rows
	ctx.Data["Monthly"] = quota.IsMonthly(resource)
	ctx.Data["Month"] = month
	paginate(ctx, total, page)
	return nil
}

type rateRow struct {
	*quota.RunnerRate
	Rate string
}

func operations(ctx *context.Context, s scope, tab string, page int) error {
	switch tab {
	case "health":
		info, err := quota_service.AdminHealth(ctx, ctx.Doer)
		if err != nil {
			return err
		}
		ctx.Data["Health"] = info
		return loadCoverage(ctx)
	case "operations":
		if s.Account.OwnerID > 0 {
			status, err := quota.InventoryStatus(ctx, s.Account.OwnerID)
			if err != nil {
				return err
			}
			ctx.Data["Inventory"] = status
		}
		ctx.Data["EventID"] = ctx.FormInt64("event")
		resource := ctx.FormString("resource", quota.CNYMicros)
		ctx.Data["Monthly"] = quota.IsMonthly(resource)
		if ctx.FormString("month") == "" {
			u, err := quota.GetUsage(ctx, s.Account, resource, "")
			if err != nil {
				return err
			}
			ctx.Data["Month"] = u.Month
		}
		return prepareCorrection(ctx, s)
	case "rates":
		rates, total, err := quota.ListRunnerRatesPage(ctx, db.ListOptions{Page: page, PageSize: pageLimit(ctx)})
		if err != nil {
			return err
		}
		rows := make([]rateRow, 0, len(rates))
		for _, r := range rates {
			rows = append(rows, rateRow{RunnerRate: r, Rate: editRate(r.MultiplierMilli)})
		}
		ctx.Data["Rates"] = rows
		paginate(ctx, total, page)
	}
	return nil
}

func editRate(milli int64) string {
	return strconv.FormatFloat(float64(milli)/1000, 'f', -1, 64)
}
