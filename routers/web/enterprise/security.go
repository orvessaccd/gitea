// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"errors"
	"net"
	"net/http"
	"strconv"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
	enterprise_service "gitea.dev/services/enterprise"
)

func Security(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	preparePage(ctx, "security", ctx.Locale.TrString("enterprise.nav.security"))
	policy, err := enterprise_model.GetSecurityPolicy(ctx, ent.ID)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	sources, err := enterprise_service.IdentitySources(ctx)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	current, _, err := db.GetByID[enterprise_model.Domain](ctx, ent.ID)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	pending, _, err := db.GetByID[enterprise_model.DomainChallenge](ctx, ent.ID)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if pending != nil {
		ctx.Data["ChallengeRecord"] = enterprise_service.DomainRecord + pending.Host
		ctx.Data["ChallengeExpired"] = pending.ExpiresUnix <= timeutil.TimeStampNow()
	}
	if policy.LoginSourceID != 0 {
		total, linked, synced, err := enterprise_model.IdentitySummary(ctx, ent.ID)
		if err != nil {
			ctx.ServerErrorAuto(err)
			return
		}
		ctx.Data["IdentityTotal"] = total
		ctx.Data["IdentityLinked"] = linked
		ctx.Data["IdentityLastSync"] = synced
		if total > linked {
			page := portalPage(ctx, setting.UI.MembersPagingNum)
			ids, err := enterprise_model.UnlinkedMemberIDs(ctx, ent.ID, page)
			if err != nil {
				ctx.ServerErrorAuto(err)
				return
			}
			users, err := user_model.GetUsersByIDs(ctx, ids)
			if err != nil {
				ctx.ServerErrorAuto(err)
				return
			}
			ctx.Data["UnlinkedMembers"] = users
			ctx.Data["ExpandUnlinked"] = ctx.FormInt("page") > 0
			portalPager(ctx, page, total-linked)
		}
		missing := true
		for _, source := range sources {
			if source.ID == policy.LoginSourceID {
				ctx.Data["SavedIdentitySource"] = source.Name
				missing = false
				break
			}
		}
		ctx.Data["MissingSource"] = missing
	}
	ctx.Data["SecurityPolicy"] = policy
	ctx.Data["IdentitySources"] = sources
	ctx.Data["VerifiedDomain"] = current
	ctx.Data["DomainChallenge"] = pending
	ctx.Resp.Header().Set("Cache-Control", "no-store")
	ctx.HTML(http.StatusOK, "enterprise/security")
}

func securityResponse(ctx *context.Context, err error, success, redirect string) {
	switch {
	case err == nil:
		ctx.Flash.Success(ctx.Tr(success))
		ctx.JSONRedirect(redirect)
	case errors.Is(err, enterprise_service.ErrInvalidNetworks):
		ctx.JSONErrorWithField(ctx.Tr("enterprise.security.invalid_networks"), "AllowedNetworks")
	case errors.Is(err, enterprise_service.ErrIdentitySource):
		ctx.JSONErrorWithField(ctx.Tr("enterprise.security.invalid_source"), "LoginSourceID")
	case errors.Is(err, enterprise_service.ErrSecurityLockout):
		ctx.JSONError(ctx.Tr("enterprise.security.lockout"))
	case errors.Is(err, enterprise_service.ErrSecurityChanged):
		ctx.JSONError(ctx.Tr("enterprise.security.conflict"))
	case errors.Is(err, enterprise_service.ErrInvalidDomain):
		ctx.JSONErrorWithField(ctx.Tr("enterprise.security.invalid_domain"), "Domain")
	case errors.Is(err, enterprise_service.ErrDomainInUse):
		ctx.JSONErrorWithField(ctx.Tr("enterprise.security.domain_in_use"), "Domain")
	case errors.Is(err, enterprise_service.ErrDomainUnverified):
		ctx.JSONError(ctx.Tr("enterprise.security.proof_failed"))
	case errors.Is(err, util.ErrPermissionDenied):
		deny(ctx, currentEnterprise(ctx).ID, "security")
	default:
		ctx.JSONErrorAuto(err)
	}
}

func SecurityPost(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	hours, err := strconv.Atoi(ctx.FormString("session_hours"))
	if err != nil || hours < 0 || hours > 24*365 {
		ctx.JSONErrorWithField(ctx.Tr("enterprise.security.invalid_hours"), "SessionHours")
		return
	}
	revision, err := strconv.ParseInt(ctx.FormString("revision"), 10, 64)
	if err != nil || revision < 0 {
		ctx.JSONError(ctx.Tr("enterprise.security.conflict"))
		return
	}
	source, err := strconv.ParseInt(ctx.FormString("login_source_id"), 10, 64)
	if err != nil || source < 0 {
		ctx.JSONErrorWithField(ctx.Tr("enterprise.security.invalid_source"), "LoginSourceID")
		return
	}
	err = enterprise_service.UpdateSecurityPolicy(ctx, ctx.Doer, &enterprise_model.SecurityPolicy{
		EnterpriseID:               ent.ID,
		Revision:                   revision,
		LoginSourceID:              source,
		RequireSSO:                 ctx.FormBool("require_sso"),
		RequireTwoFactor:           ctx.FormBool("require_two_factor"),
		AllowedNetworks:            ctx.FormTrim("allowed_networks"),
		BlockTokens:                ctx.FormBool("block_tokens"),
		SessionHours:               hours,
		BlockPublicRepos:           ctx.FormBool("block_public_repos"),
		BlockExternalForks:         ctx.FormBool("block_external_forks"),
		BlockExternalCollaborators: ctx.FormBool("block_external_collaborators"),
		BlockOrgDeparture:          ctx.FormBool("block_org_departure"),
	})
	securityResponse(ctx, err, "enterprise.security.saved", ent.Link()+"/security"+adminQuery(ctx))
}

func RevokeSessions(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	err := enterprise_service.RevokeEnterpriseSessions(ctx, ctx.Doer, ent.ID)
	securityResponse(ctx, err, "enterprise.security.revoked", setting.AppSubURL+"/user/settings/security")
}

func SyncIdentities(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	err := enterprise_service.SyncIdentities(ctx, ctx.Doer, ent.ID)
	securityResponse(ctx, err, "enterprise.security.synced", ent.Link()+"/security"+adminQuery(ctx)+"#identity")
}

func RequestDomain(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	err := enterprise_service.RequestDomain(ctx, ctx.Doer, ent.ID, ctx.FormTrim("domain"))
	securityResponse(ctx, err, "enterprise.security.requested", ent.Link()+"/security"+adminQuery(ctx)+"#domain")
}

func VerifyDomain(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	err := enterprise_service.VerifyDomain(ctx, ctx.Doer, ent.ID, net.DefaultResolver)
	securityResponse(ctx, err, "enterprise.security.bound", ent.Link()+"/security"+adminQuery(ctx)+"#domain")
}

func RemoveDomain(ctx *context.Context) {
	ent := currentEnterprise(ctx)
	err := enterprise_service.RemoveDomain(ctx, ctx.Doer, ent.ID, ctx.FormTrim("domain"), ctx.FormBool("pending"))
	securityResponse(ctx, err, "enterprise.security.removed", ent.Link()+"/security"+adminQuery(ctx)+"#domain")
}

func RedirectVerifiedDomain(ctx *context.Context) {
	dest, err := enterprise_service.DomainLandingURL(ctx, ctx.Req.Host)
	if err != nil {
		ctx.ServerErrorAuto(err)
		return
	}
	if dest != "" {
		ctx.Resp.Header().Set("Cache-Control", "no-store")
		ctx.Redirect(dest, http.StatusFound)
	}
}
