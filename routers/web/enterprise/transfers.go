// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
	shared_user "gitea.dev/routers/web/shared/user"
	"gitea.dev/services/context"
	enterprise_service "gitea.dev/services/enterprise"
)

type transferView struct {
	enterprise_service.TransferScope
	Org                *organization.Organization
	Enterprise         *enterprise_model.Enterprise
	Root, Back, Origin string
	RequestPage        int
}

// Keep every step on the route that authenticated this owner or manager.
// The only navigation hint is a choice between two known enterprise pages.
func transferViewFor(ctx *context.Context) *transferView {
	v := &transferView{RequestPage: ctx.FormInt("page")}
	if ctx.Org != nil && ctx.Org.Organization != nil {
		if !ctx.Org.IsOwner {
			ctx.NotFound()
			return nil
		}
		v.Org = ctx.Org.Organization
		v.OrgID = v.Org.ID
		v.Back = ctx.Org.OrgLink + "/settings"
		v.Root = v.Back + "/enterprise"
	} else if ent, ok := ctx.Data["Enterprise"].(*enterprise_model.Enterprise); ok {
		if ctx.Data["CanManageEnterprise"] != true {
			ctx.NotFound()
			return nil
		}
		v.Enterprise, v.EnterpriseID = ent, ent.ID
		v.Root, v.Back = ent.Link()+"/manage/transfers", ent.Link()+"/orgs"
		if ctx.FormString("origin") == "overview" {
			v.Origin, v.Back = "overview", ent.Link()
		}
	} else {
		v.Back = setting.AppSubURL + enterprise_model.WebPrefix()
		v.Root = v.Back + "/-/transfers"
	}
	return v
}

func (v *transferView) link(path string, params url.Values) string {
	if v.Origin != "" {
		params.Set("origin", v.Origin)
	}
	if len(params) == 0 {
		return v.Root + path
	}
	return v.Root + path + "?" + params.Encode()
}

func (v *transferView) List() string {
	return v.link("", url.Values{})
}

func (v *transferView) History() string {
	return v.link("", url.Values{"history": {"1"}})
}

func (v *transferView) Detail(id int64) string {
	params := url.Values{}
	if v.RequestPage > 1 {
		params.Set("page", strconv.Itoa(v.RequestPage))
	}
	return v.link("/"+strconv.FormatInt(id, 10), params)
}

func (v *transferView) Requests(t *enterprise_model.Transfer) string {
	params := url.Values{}
	if t.Status != enterprise_model.TransferPending {
		params.Set("history", "1")
	}
	if v.RequestPage > 1 {
		params.Set("page", strconv.Itoa(v.RequestPage))
	}
	return v.link("", params) + "#requests"
}

func (v *transferView) prepare(ctx *context.Context, title string) bool {
	ctx.Data["TransferView"] = v
	switch {
	case v.Org != nil:
		if title == "enterprise.transfer.title" {
			title = "enterprise.org_transfer"
		}
		ctx.Data["Title"] = ctx.Tr(title)
		ctx.Data["PageIsOrgSettings"] = true
		ctx.Data["PageIsSettingsEnterprise"] = true
		ctx.Data["ContextUser"] = ctx.ContextUser
		if _, err := shared_user.RenderUserOrgHeader(ctx); err != nil {
			ctx.ServerErrorAuto(err)
			return false
		}
	case v.Enterprise != nil:
		preparePage(ctx, "orgs", ctx.Tr(title))
	default:
		preparePage(ctx, "transfers", ctx.Tr(title))
		return preparePortalMenu(ctx)
	}
	return true
}

func renderTransferError(ctx *context.Context, err error) {
	if errors.Is(err, util.ErrNotExist) || errors.Is(err, util.ErrPermissionDenied) || organization.IsErrOrgNotExist(err) {
		ctx.NotFound()
		return
	}
	if ctx.Req.Method == http.MethodPost {
		ctx.JSONErrorAuto(err)
	} else {
		ctx.ServerErrorAuto(err)
	}
}

func loadTransferNames(ctx *context.Context, transfers []*enterprise_model.Transfer) bool {
	parties, err := enterprise_service.PortalTransferNames(ctx, transfers)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return false
	}
	ctx.Data["TransferParties"] = parties
	return true
}

func Transfers(ctx *context.Context) {
	if view := transferViewFor(ctx); view != nil {
		view.renderList(ctx, http.StatusOK)
	}
}

func (v *transferView) renderList(ctx *context.Context, status int) {
	page := portalPage(ctx, setting.UI.User.OrgPagingNum)
	history := ctx.FormBool("history")
	entries, total, err := enterprise_service.PortalTransfers(ctx, ctx.Doer, history, page, v.TransferScope)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if !history {
		ctx.Data["PendingTransfers"] = total
	}
	if !v.prepare(ctx, "enterprise.transfer.title") || !loadTransferNames(ctx, entries) {
		return
	}
	ctx.Data["Transfers"] = entries
	ctx.Data["History"] = history
	if !history {
		if err := v.prepareForm(ctx, total); err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
	}
	portalPager(ctx, page, total)
	ctx.HTML(status, "enterprise/transfers")
}

// The two pickers and the request list on the same page paginate independently.
func transferPickerPage(ctx *context.Context, key string) db.ListOptions {
	page := db.ListOptions{Page: ctx.FormInt(key), PageSize: setting.UI.User.OrgPagingNum}
	if next := ctx.FormInt("pick_" + key); next > 0 {
		page.Page = next
	} else if direction := ctx.FormString("direction"); direction == "incoming" || (direction != "" && !ctx.FormBool("outgoing")) {
		// Switching between incoming and outgoing changes the eligible organizations.
		page.Page = 1
	}
	page.SetDefaultValues()
	return page
}

func manualTransferInput(ctx *context.Context, toggle, editing string, listed bool, total int64) bool {
	if total == 0 {
		return true
	}
	if ctx.FormString(toggle) != "" {
		return ctx.FormBool(toggle)
	}
	return !listed || (ctx.FormBool(editing) && ctx.FormString("direction") == "")
}

func (v *transferView) prepareForm(ctx *context.Context, pending int64) error {
	detach := ctx.FormBool("detach")
	name, target := ctx.FormTrim("org_name"), ctx.FormTrim("target")
	outgoing := ctx.FormBool("outgoing")
	// A change of direction submits the existing controls. Keep the source
	// when switching between transfer and detachment in the same enterprise.
	switch ctx.FormString("direction") {
	case "incoming":
		if v.Enterprise != nil {
			name, target, outgoing, detach = "", v.Enterprise.Slug, false, false
		}
	case "move", "detach":
		if v.Enterprise != nil && !outgoing {
			name = ""
		}
		target, outgoing, detach = "", true, ctx.FormString("direction") == "detach"
	}
	var source *enterprise_model.Enterprise
	if v.Org != nil {
		name = v.Org.Name
		ctx.Data["OrgName"] = name
		source, _ = ctx.Data["OwnerEnterprise"].(*enterprise_model.Enterprise)
		if source == nil {
			// Ownership of an organization does not imply access to its enterprise.
			_, err := enterprise_model.GetByOrgID(ctx, v.OrgID)
			if err == nil {
				ctx.Data["TransferHidden"] = true
				ctx.Data["TransferRestricted"] = true
				ctx.Data["TransferInProgress"] = pending > 0
				return nil
			}
			if !errors.Is(err, util.ErrNotExist) {
				return err
			}
		}
		detach = detach && source != nil
	} else if v.Enterprise != nil {
		if detach || outgoing || (name != "" && !strings.EqualFold(target, v.Enterprise.Slug)) {
			source = v.Enterprise
		} else {
			target = v.Enterprise.Slug
			ctx.Data["Incoming"] = true
		}
	}
	ctx.Data["TransferSource"] = source
	ctx.Data["OrgName"] = name
	ctx.Data["Detach"] = detach
	ctx.Data["TargetSlug"] = target
	if v.Org != nil && pending > 0 {
		ctx.Data["TransferInProgress"] = true
		return nil
	}
	if (source != nil && source.Suspended) || (v.Enterprise != nil && v.Enterprise.Suspended) {
		ctx.Data["TransferPaused"] = true
		return nil
	}
	if source != nil && !user_model.DoerIsSiteAdminFullAccess(ctx.Doer) {
		role, err := enterprise_model.GetRole(ctx, source.ID, ctx.Doer.ID)
		if err != nil {
			return err
		}
		allowed, err := enterprise_model.AllowOrgDeparture(ctx, source.ID)
		if err != nil {
			return err
		}
		if !enterprise_model.CanManage(role) || (!allowed && role != enterprise_model.RoleOwner) || !enterprise_model.AllowEnterpriseRequest(ctx, source.ID, ctx.Doer.ID) {
			ctx.Data["TransferRestricted"] = true
			ctx.Data["TransferOwnerRequired"] = !allowed && enterprise_model.CanManage(role) && role != enterprise_model.RoleOwner
			return nil
		}
	}
	var fromID, toID int64
	if source != nil {
		fromID = source.ID
	} else if v.Enterprise != nil {
		toID = v.EnterpriseID
	}
	if v.Org == nil {
		page := transferPickerPage(ctx, "org_page")
		options, total, err := enterprise_service.TransferSources(ctx, ctx.Doer, fromID, toID, detach, page)
		if err != nil {
			return err
		}
		ctx.Data["TransferSources"] = options
		ctx.Data["OrgPicker"] = context.NewPagerBuilder(ctx).TotalCount(total).PerPageLimit(page.PageSize).CurPage(page.Page).Build().Paginator
		listed := name == "" || ctx.FormInt("pick_org_page") > 0
		for _, option := range options {
			if strings.EqualFold(option.Name, name) {
				ctx.Data["OrgName"] = option.Name
				listed = true
				break
			}
		}
		if !listed && detach && ctx.FormString("direction") == "detach" && v.Enterprise == nil {
			// The previous selection may have been an independent organization.
			ctx.Data["OrgName"] = ""
			listed = true
		}
		ctx.Data["ManualOrg"] = manualTransferInput(ctx, "manual_org", "editing_org", listed, total)
	}
	if !detach && toID == 0 {
		page := transferPickerPage(ctx, "target_page")
		targets, total, err := enterprise_service.TransferTargets(ctx, ctx.Doer, fromID, page)
		if err != nil {
			return err
		}
		ctx.Data["TargetPicker"] = context.NewPagerBuilder(ctx).TotalCount(total).PerPageLimit(page.PageSize).CurPage(page.Page).Build().Paginator
		listed := target == "" || ctx.FormInt("pick_target_page") > 0
		for _, e := range targets {
			if strings.EqualFold(e.Slug, target) {
				ctx.Data["TargetSlug"] = e.Slug
				listed = true
				break
			}
		}
		ctx.Data["TransferTargets"] = targets
		ctx.Data["ManualTarget"] = manualTransferInput(ctx, "manual", "editing_target", listed, total)
	}
	return nil
}

func (v *transferView) previewError(ctx *context.Context, err error) {
	if errors.Is(err, util.ErrPermissionDenied) || errors.Is(err, util.ErrNotExist) || organization.IsErrOrgNotExist(err) {
		ctx.Data["TransferError"] = ctx.Tr("enterprise.transfer.unavailable")
		v.renderList(ctx, http.StatusNotFound)
	} else if errors.Is(err, util.ErrInvalidArgument) {
		ctx.Data["TransferError"] = ctx.Tr("enterprise.transfer.same_owner")
		v.renderList(ctx, http.StatusBadRequest)
	} else {
		ctx.ServerErrorAuto(err)
	}
}

func PreviewTransfer(ctx *context.Context) {
	v := transferViewFor(ctx)
	if v == nil {
		return
	}
	name, target := ctx.FormTrim("org_name"), ctx.FormTrim("target")
	if v.Org != nil {
		if name != "" && !strings.EqualFold(v.Org.Name, name) {
			ctx.NotFound()
			return
		}
		name = v.Org.Name
	}
	detach := ctx.FormBool("detach")
	if name == "" || (detach && target != "") || (!detach && target == "") {
		ctx.Data["TransferError"] = ctx.Tr("enterprise.transfer.choose_parties")
		v.renderList(ctx, http.StatusBadRequest)
		return
	}
	var toID int64
	if !detach {
		ent, err := enterprise_model.GetBySlug(ctx, target)
		if err != nil {
			v.previewError(ctx, err)
			return
		}
		toID = ent.ID
	}
	org := v.Org
	if org == nil {
		var err error
		org, err = organization.GetOrgByName(ctx, name)
		if err != nil {
			v.previewError(ctx, err)
			return
		}
	}
	pending, err := enterprise_service.PendingPortalTransfer(ctx, ctx.Doer, org.ID, toID)
	if err != nil {
		v.previewError(ctx, err)
		return
	}
	if pending != nil {
		if !v.Includes(pending) {
			ctx.NotFound()
			return
		}
		ctx.Flash.Info(ctx.Tr("enterprise.transfer.already_pending"))
		ctx.Redirect(v.Detail(pending.ID))
		return
	}
	preview, err := enterprise_service.PreviewTransfer(ctx, ctx.Doer, org.ID, toID)
	if err != nil {
		v.previewError(ctx, err)
		return
	}
	entry := &enterprise_model.Transfer{OrgID: org.ID, FromID: preview.FromID, ToID: toID}
	if !v.Includes(entry) {
		ctx.NotFound()
		return
	}
	if !v.prepare(ctx, "enterprise.transfer.preview") || !loadTransferNames(ctx, []*enterprise_model.Transfer{entry}) {
		return
	}
	params := url.Values{}
	if v.Org == nil {
		params.Set("org_name", org.Name)
	}
	if detach {
		params.Set("detach", "1")
	} else {
		params.Set("target", target)
	}
	for _, key := range []string{"org_page", "target_page", "page"} {
		if page := ctx.FormInt(key); page > 1 {
			params.Set(key, strconv.Itoa(page))
		}
	}
	for _, key := range []string{"editing_org", "editing_target"} {
		if ctx.FormBool(key) {
			params.Set(key, "1")
		}
	}
	ctx.Data["EditTransfer"] = v.link("", params)
	ctx.Data["Preview"] = preview
	ctx.Data["Transfer"] = entry
	ctx.HTML(http.StatusOK, "enterprise/transfers")
}

func RequestTransfer(ctx *context.Context) {
	v := transferViewFor(ctx)
	if v == nil {
		return
	}
	orgID := ctx.FormInt64("org_id")
	toID, err := strconv.ParseInt(ctx.FormString("to_id"), 10, 64)
	if err != nil || orgID <= 0 || toID < 0 || (toID == 0) != ctx.FormBool("detach") {
		ctx.JSONError(ctx.Tr("enterprise.transfer.target_required"))
		return
	}
	if v.Org != nil && v.OrgID != orgID {
		ctx.NotFound()
		return
	}
	fromID, err := enterprise_service.TransferSource(ctx, ctx.Doer, orgID, toID)
	if err != nil {
		renderTransferError(ctx, err)
		return
	}
	if !v.Includes(&enterprise_model.Transfer{OrgID: orgID, FromID: fromID, ToID: toID}) {
		ctx.NotFound()
		return
	}
	if ctx.FormString("from_id") != strconv.FormatInt(fromID, 10) {
		ctx.JSONError(ctx.Tr("enterprise.transfer.stale"))
		return
	}
	entry, err := enterprise_service.RequestTransfer(ctx, ctx.Doer, orgID, toID, fromID)
	if err != nil {
		renderTransferError(ctx, err)
		return
	}
	ctx.Flash.Success(ctx.Tr("enterprise.transfer.created"))
	ctx.JSONRedirect(v.Detail(entry.ID))
}

func (v *transferView) request(ctx *context.Context) *enterprise_service.PortalTransfer {
	t, err := enterprise_service.GetPortalTransfer(ctx, ctx.Doer, ctx.PathParamInt64("transferid"))
	if err != nil {
		renderTransferError(ctx, err)
		return nil
	}
	if !v.Includes(t.Transfer) {
		ctx.NotFound()
		return nil
	}
	return t
}

func ReviewTransfer(ctx *context.Context) {
	v := transferViewFor(ctx)
	if v == nil {
		return
	}
	t := v.request(ctx)
	if t == nil || !v.prepare(ctx, "enterprise.transfer.review") || !loadTransferNames(ctx, []*enterprise_model.Transfer{t.Transfer}) {
		return
	}
	if t.Status == enterprise_model.TransferPending {
		preview, err := enterprise_service.PreviewTransfer(ctx, ctx.Doer, t.OrgID, t.ToID)
		if t.CanRequest && !t.CanDecide && errors.Is(err, util.ErrPermissionDenied) {
			ctx.Data["WithdrawOnly"] = true
		} else if err != nil {
			renderTransferError(ctx, err)
			return
		} else {
			ctx.Data["Preview"] = preview
		}
		ctx.Data["CanCancelTransfer"] = t.CanRequest
		ctx.Data["CanDecideTransfer"] = t.CanDecide
	}
	ctx.Data["Transfer"] = t.Transfer
	ctx.HTML(http.StatusOK, "enterprise/transfers")
}

func DecideTransfer(ctx *context.Context) {
	v := transferViewFor(ctx)
	if v == nil {
		return
	}
	t := v.request(ctx)
	if t == nil {
		return
	}
	var err error
	action := ctx.FormString("action")
	switch {
	case action == "cancel" && t.CanRequest:
		err = enterprise_service.CancelTransfer(ctx, ctx.Doer, t.ID)
	case (action == "accept" || action == "reject") && t.CanDecide:
		err = enterprise_service.DecideTransfer(ctx, ctx.Doer, t.ID, action == "accept")
	default:
		ctx.NotFound()
		return
	}
	if err != nil {
		renderTransferError(ctx, err)
		return
	}
	if action == "accept" && v.Org != nil {
		// The old enterprise path no longer belongs to this organization.
		if err := ctx.LoadOrgWebPaths([]*organization.Organization{v.Org}); err != nil {
			v.Org.AsUser().SetEnterpriseWebPath(nil)
		}
		v.Root = v.Org.AsUser().OrganisationLink() + "/settings/enterprise"
	}
	switch action {
	case "accept":
		ctx.Flash.Success(ctx.Tr("enterprise.transfer.approved_notice"))
	case "reject":
		ctx.Flash.Success(ctx.Tr("enterprise.transfer.rejected_notice"))
	case "cancel":
		ctx.Flash.Success(ctx.Tr("enterprise.transfer.withdrawn_notice"))
	}
	ctx.JSONRedirect(v.History())
}
