// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"errors"
	"strconv"
	"strings"

	"gitea.dev/models/quota"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
)

func (s scope) AdjustmentTarget() string {
	name, id := s.Name, s.Account.OwnerID
	if s.Child > 0 {
		name, id = s.ChildName, s.Child
	} else if s.Account.EnterpriseID > 0 {
		id = s.Account.EnterpriseID
	}
	return strings.TrimSpace(name + " #" + strconv.FormatInt(id, 10))
}

func (g grantRow) AdjustmentTarget() string {
	if g.OwnerID > 0 {
		name := ""
		if g.Owner != nil {
			name = g.Owner.DisplayNameWithFullName()
		}
		return strings.TrimSpace(name + " #" + strconv.FormatInt(g.OwnerID, 10))
	}
	return strings.TrimSpace(g.EnterpriseName + " #" + strconv.FormatInt(g.EnterpriseID, 10))
}

func (g grantRow) SignedAmount() string {
	value := g.AmountLabel
	if strings.HasPrefix(value, "<") || strings.HasPrefix(value, ">") {
		value = g.AmountBase
	}
	if g.Amount > 0 {
		return "+" + value
	}
	return value
}

func applyAdjustment(ctx *context.Context, s scope, resource, reason string, direct bool) error {
	if (direct && !s.CanAdjust()) || (!direct && !s.CanRequest()) {
		return util.ErrPermissionDenied
	}
	expires, err := expiry(ctx.FormTrim("expires"))
	if err != nil {
		return err
	}
	g := quota.Grant{
		OwnerID: s.Policy.OwnerID, EnterpriseID: s.Policy.EnterpriseID, Resource: resource,
		ExpiresUnix: expires, Reason: reason,
	}
	direction := ctx.FormString("direction")
	switch direction {
	case "exempt":
		g.Exempt = true
	case "increase", "decrease":
		if direction == "decrease" && !direct {
			return util.ErrPermissionDenied
		}
		value := ctx.FormTrim("amount")
		if strings.HasPrefix(value, "-") || strings.HasPrefix(value, "+") {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "usage.flow.positive")
		}
		if direction == "decrease" {
			value = "-" + value
		}
		g.Amount, g.AmountExact, err = parseQuantity(resource, value)
		if err != nil {
			return invalidAmount(ctx, resource)
		}
		if g.Amount == 0 {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "usage.flow.positive")
		}
	case "":
		// Older open forms send a signed amount and a separate exemption checkbox.
		g.Exempt = ctx.FormBool("exempt")
		if !g.Exempt {
			g.Amount, g.AmountExact, err = readAmount(ctx, "amount", resource)
			if err != nil {
				return err
			}
		}
	default:
		return util.ErrInvalidArgument
	}
	if g.Exempt && expires == 0 {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "usage.flow.expiry_required")
	}
	_, err = quota.CreateGrant(ctx, ctx.Doer.ID, g, direct)
	return err
}

type correctionPreview struct {
	eventRow
	Delta, ExactDelta                     string
	Monthly, AlreadyReversed, Unsupported bool
}

func prepareCorrection(ctx *context.Context, s scope) error {
	if !s.Site() || s.Global() || ctx.Doer == nil || !ctx.Doer.IsAdmin || !ctx.Doer.IsActive || ctx.Doer.ProhibitLogin {
		return util.ErrPermissionDenied
	}
	var monthlyResources []string
	units := map[string]string{}
	for _, resource := range quota.Resources {
		if quota.IsMonthly(resource) {
			monthlyResources = append(monthlyResources, resource)
			units[resource] = unitTitle(ctx, resource)
		}
	}
	ctx.Data["CorrectionResources"] = monthlyResources
	ctx.Data["GrantUnits"] = units
	id := ctx.FormInt64("event")
	ctx.Data["LookupEvent"] = id > 0 || ctx.FormString("task") == "reverse"
	if id <= 0 {
		return nil
	}
	entry, err := quota.GetEvent(ctx, s.Account, id)
	if errors.Is(err, util.ErrNotExist) {
		ctx.Data["CorrectionMissing"] = true
		return nil
	}
	if err != nil {
		return err
	}
	_, done, err := quota.FindEventByKey(ctx, "reverse:"+strconv.FormatInt(id, 10))
	if err != nil {
		return err
	}
	change := integer(entry.AmountExact, entry.Amount)
	change.Neg(change)
	monthly := quota.IsMonthly(entry.Resource)
	// The ledger clamps a negative gauge change to the current object balance.
	if !monthly && entry.OwnerID > 0 && !entry.ParentOnly && entry.Amount > 0 && !done {
		current, err := quota.GetGauge(ctx, entry.OwnerID, entry.RepoID, entry.Resource)
		if err != nil {
			return err
		}
		change.SetInt64(-min(current, entry.Amount))
	}
	preview := correctionPreview{
		eventRow: visibleEvent(s, entry), Monthly: monthly,
		AlreadyReversed: done, Unsupported: entry.ParentOnly || entry.ChargeOfID > 0 || strings.HasPrefix(entry.Key, "reverse:"),
		Delta:      format(ctx, entry.Resource, change.String()),
		ExactDelta: strings.TrimSpace(change.String() + " " + baseUnit(entry.Resource)),
	}
	preview.prepareDisplay(ctx)
	if change.Sign() > 0 {
		preview.Delta = "+" + preview.Delta
	}
	ctx.Data["Correction"] = preview
	return nil
}
