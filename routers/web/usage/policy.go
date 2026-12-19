// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	org_model "gitea.dev/models/organization"
	"gitea.dev/models/quota"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"

	"xorm.io/builder"
)

// Page the organization picker separately from the selected account's rules.
// Keep the current selection when it falls outside the page being browsed.
func organizationChoices(ctx *context.Context, s scope) error {
	opts := db.ListOptions{Page: ctx.FormInt("org_page"), PageSize: 25}
	opts.SetDefaultValues()
	ids := builder.Select("org_id").From("enterprise_org").Where(builder.Eq{"enterprise_id": s.Account.EnterpriseID})
	sess := db.GetEngine(ctx).In("id", ids).Asc("lower_name", "id")
	db.SetSessionPagination(sess, &opts)
	var users []*user_model.User
	total, err := sess.FindAndCount(&users)
	if err != nil {
		return err
	}
	pager := context.NewPagerBuilder(ctx).TotalCount(total).CurPage(opts.Page).PerPageLimit(opts.PageSize).Build().Paginator
	if opts.Page > pager.Current() {
		q := ctx.Req.URL.Query()
		q.Set("org_page", strconv.Itoa(pager.Current()))
		ctx.Redirect(ctx.Link + "?" + q.Encode())
		return nil
	}
	choices := make([]accountRow, 0, len(users)+1)
	selected := s.Child == 0
	for _, u := range users {
		name := "#" + strconv.FormatInt(u.ID, 10)
		if org_model.HasOrgOrUserVisible(ctx, u, ctx.Doer) {
			name = u.Name
		}
		choices = append(choices, accountRow{ID: u.ID, Name: name})
		selected = selected || u.ID == s.Child
	}
	if !selected {
		choices = append(choices, accountRow{ID: s.Child, Name: util.IfZero(s.ChildName, "#"+strconv.FormatInt(s.Child, 10))})
	}
	ctx.Data["Organizations"] = choices
	ctx.Data["OrgPicker"] = pager
	return nil
}

type grantRow struct {
	*quota.Grant
	Owner, Requester, Reviewer                *user_model.User
	EnterpriseName, ExpiresUTC                string
	ManageURL                                 string
	AmountLabel, AmountBase                   string
	Expired, MayApprove, MayReject, MayRevoke bool
}

func (s scope) grantStatuses() []string {
	if s.Site() {
		return []string{"approved", "revoked", "expired"}
	}
	return []string{"pending", "approved", "rejected", "revoked", "expired"}
}

// Resolve just this page's names. An old grant does not grant access to a
// transferred organization, a former member or a restricted user profile.
func loadGrantNames(ctx *context.Context, s scope, rows []grantRow) error {
	if len(rows) == 0 {
		return nil
	}
	var userIDs, childIDs, enterpriseIDs []int64
	for _, row := range rows {
		for _, id := range []int64{row.OwnerID, row.ActorID, row.ReviewerID} {
			if id > 0 {
				userIDs = append(userIDs, id)
			}
		}
		if row.EnterpriseID > 0 {
			enterpriseIDs = append(enterpriseIDs, row.EnterpriseID)
			if row.OwnerID > 0 {
				childIDs = append(childIDs, row.OwnerID)
			}
		}
	}
	parents := make(map[int64]int64)
	if len(childIDs) > 0 {
		var orgs []enterprise_model.Org
		if err := db.GetEngine(ctx).In("org_id", childIDs).Cols("org_id", "enterprise_id").Find(&orgs); err != nil {
			return err
		}
		for _, org := range orgs {
			parents[org.OrgID] = org.EnterpriseID
		}
	}
	enterpriseNames := make(map[int64]string)
	if s.Area == enterpriseQuotas {
		enterpriseNames[s.Account.EnterpriseID] = s.Name
	} else if s.Site() && len(enterpriseIDs) > 0 {
		var entries []enterprise_model.Enterprise
		if err := db.GetEngine(ctx).In("id", enterpriseIDs).And(enterprise_model.AllowedEnterpriseRequestCondition(ctx, ctx.Doer.ID, "id")).Cols("id", "name").Find(&entries); err != nil {
			return err
		}
		for _, ent := range entries {
			enterpriseNames[ent.ID] = ent.Name
		}
	}
	const idCol = "`user`.id"
	query := db.GetEngine(ctx).In(idCol, userIDs).And(org_model.OrgViewerCondition(ctx, ctx.Doer))
	if !user_model.DoerIsSiteAdminFullAccess(ctx.Doer) {
		// A follow relationship can expose a personal profile, but never a private organization.
		query.And(builder.Or(builder.Neq{"`user`.type": user_model.UserTypeOrganization},
			builder.Neq{"`user`.visibility": structs.VisibleTypePrivate},
			builder.In(idCol, builder.Select("org_id").From("org_user").Where(builder.Eq{"uid": ctx.Doer.ID}))))
	}
	if s.Policy.EnterpriseID > 0 && !s.Site() {
		membership := builder.Eq{"enterprise_id": s.Policy.EnterpriseID}
		query.And(builder.Or(builder.Eq{idCol: ctx.Doer.ID},
			builder.In(idCol, builder.Select("org_id").From("enterprise_org").Where(membership)),
			builder.In(idCol, builder.Select("user_id").From("enterprise_member").Where(membership))))
	}
	users, _, err := user_model.FindVisibleUsers(query, ctx.Doer, db.ListOptionsAll)
	if err != nil {
		return err
	}
	visible := make(map[int64]*user_model.User, len(users))
	for _, u := range users {
		if user_model.DoerTokenAllowsOwner(ctx.Doer, u) {
			visible[u.ID] = u
		}
	}
	for i := range rows {
		row := &rows[i]
		row.EnterpriseName = enterpriseNames[row.EnterpriseID]
		if row.OwnerID > 0 && row.EnterpriseID > 0 && parents[row.OwnerID] != row.EnterpriseID {
			row.MayApprove, row.MayReject, row.MayRevoke = false, false, false
			continue
		}
		row.Owner, row.Requester, row.Reviewer = visible[row.OwnerID], visible[row.ActorID], visible[row.ReviewerID]
	}
	return nil
}

func (s scope) canReview(a quota.Account) bool {
	return s.Area == enterpriseQuotas && a.EnterpriseID == s.Account.EnterpriseID && a.OwnerID > 0 && (s.Child == 0 || a.OwnerID == s.Child)
}

func (s scope) canRevoke(a quota.Account) bool {
	if s.Site() {
		return (a.EnterpriseID > 0) != (a.OwnerID > 0) && (s.Global() || a == s.Account)
	}
	return s.canReview(a)
}

func requests(ctx *context.Context, s scope, page int) error {
	var grants []*quota.Grant
	var total int64
	var err error
	status := ctx.FormTrim("status")
	if status != "" && !slices.Contains(s.grantStatuses(), status) {
		return util.ErrInvalidArgument
	}
	inbox := s.Area == enterpriseQuotas && s.Child == 0
	pageSize := pageLimit(ctx)
	if inbox {
		grants, total, err = quota.ListChildGrantsPage(ctx, s.Account.EnterpriseID, status, page, pageSize)
	} else {
		grants, total, err = quota.ListGrantsByStatus(ctx, s.Policy, status, page, pageSize)
	}
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	rows := make([]grantRow, 0, len(grants))
	for _, g := range grants {
		account := quota.Account{OwnerID: g.OwnerID, EnterpriseID: g.EnterpriseID}
		reviewer := s.canReview(account)
		expired := g.ExpiresUnix > 0 && g.ExpiresUnix <= now && (g.Status == "approved" || g.Status == "pending")
		var expiresUTC string
		if g.ExpiresUnix > 0 {
			expiresUTC = time.Unix(g.ExpiresUnix, 0).UTC().Format("2006-01-02 15:04:05 MST")
		}
		rows = append(rows, grantRow{
			ExpiresUTC: expiresUTC,
			Grant:      g, AmountLabel: format(ctx, g.Resource, exact(g.AmountExact, g.Amount)),
			AmountBase: strings.TrimSpace(exact(g.AmountExact, g.Amount) + " " + baseUnit(g.Resource)),
			Expired:    expired, MayApprove: reviewer && !expired && g.Status == "pending" && g.ActorID != ctx.Doer.ID,
			MayReject: reviewer && !expired && g.Status == "pending", MayRevoke: s.canRevoke(account) && g.Status == "approved" && !expired,
		})
	}
	if err := loadGrantNames(ctx, s, rows); err != nil {
		return err
	}
	units := make(map[string]string, len(quota.Resources))
	for _, resource := range quota.Resources {
		units[resource] = unitTitle(ctx, resource)
	}
	ctx.Data["GrantUnits"] = units
	back := url.Values{"tab": {util.Iif(s.Site(), "adjustments", "requests")}, "status": {status}, "page": {strconv.Itoa(page)}, "page_size": {strconv.Itoa(pageSize)}}
	for i := range rows {
		g := &rows[i]
		v := url.Values{"resource": {g.Resource}, "back": {back.Encode()}, "tab": {"policies"}}
		switch {
		case inbox && g.Owner != nil:
			v.Set("org", strconv.FormatInt(g.OwnerID, 10))
		case s.Global() && g.Owner != nil:
			v.Set("owner", strconv.FormatInt(g.OwnerID, 10))
		case s.Global() && g.OwnerID == 0 && g.EnterpriseName != "":
			v.Set("enterprise", strconv.FormatInt(g.EnterpriseID, 10))
		default:
			continue
		}
		g.ManageURL = s.Link + "?" + v.Encode()
	}
	ctx.Data["Status"] = status
	ctx.Data["Statuses"] = s.grantStatuses()
	ctx.Data["Inbox"] = inbox
	ctx.Data["Grants"] = rows
	paginate(ctx, total, page)
	return nil
}

type alertRow struct {
	*quota.Alert
	Amount, Cap string
}

func alerts(ctx *context.Context, s scope, page int) error {
	entries, total, err := quota.ListAlertsPage(ctx, s.Policy, page, pageLimit(ctx))
	if err != nil {
		return err
	}
	rows := make([]alertRow, 0, len(entries))
	for _, a := range entries {
		rows = append(rows, alertRow{Alert: a, Amount: format(ctx, a.Resource, exact(a.UsedExact, a.Used)), Cap: format(ctx, a.Resource, exact(a.LimitExact, a.Limit))})
	}
	ctx.Data["Alerts"] = rows
	paginate(ctx, total, page)
	return nil
}

func history(ctx *context.Context, s scope, page int) error {
	entries, total, err := quota.ListPolicyChangesPage(ctx, s.Policy, page, pageLimit(ctx))
	if err != nil {
		return err
	}
	amounts := make(map[int64]historyAmounts)
	for _, change := range entries {
		before := historyAmount(ctx, change.Resource, change.Before)
		after := historyAmount(ctx, change.Resource, change.After)
		if before != "" || after != "" {
			amounts[change.ID] = historyAmounts{Before: before, After: after}
		}
	}
	ctx.Data["ChangeAmounts"] = amounts
	ctx.Data["Changes"] = entries
	paginate(ctx, total, page)
	return nil
}
