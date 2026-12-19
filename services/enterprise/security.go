// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"
)

func init() {
	RegisterDissolveHook(enterprise_model.DeleteSecuritySettings)
	RegisterMemberRemovalHook(enterprise_model.DeleteMemberIdentity)
}

var (
	ErrInvalidNetworks = errors.New("invalid enterprise networks")
	ErrIdentitySource  = errors.New("select an active OAuth2 source compatible with the two-factor policy")
	ErrSecurityLockout = errors.New("your session would not meet the new enterprise policy")
	ErrSecurityChanged = errors.New("enterprise policy changed")
)

func authorizeSecurity(ctx context.Context, actor *user_model.User, enterpriseID int64) error {
	if !activeUser(actor) {
		return util.ErrPermissionDenied
	}
	if user_model.DoerIsSiteAdminFullAccess(actor) {
		return nil
	}
	role, err := enterprise_model.GetRole(ctx, enterpriseID, actor.ID)
	if err != nil {
		return err
	}
	if !enterprise_model.CanSecure(role) || !enterprise_model.AllowEnterpriseRequest(ctx, enterpriseID, actor.ID) {
		return util.ErrPermissionDenied
	}
	return nil
}

func securityChange(ctx context.Context, actor *user_model.User, enterpriseID int64, action string, change func(context.Context) (string, error)) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := enterprise_model.Lock(ctx, enterpriseID); err != nil {
			return err
		}
		if err := authorizeSecurity(ctx, actor, enterpriseID); err != nil {
			return err
		}
		detail, err := change(ctx)
		if err != nil {
			return err
		}
		return enterprise_model.Log(ctx, enterpriseID, actor.ID, action, detail)
	})
}

func normalizeNetworks(raw string) (string, error) {
	if len(raw) > 8192 {
		return "", ErrInvalidNetworks
	}
	networks := strings.Fields(strings.ReplaceAll(raw, ",", " "))
	if len(networks) > 128 || (len(networks) == 0 && strings.TrimSpace(raw) != "") {
		return "", ErrInvalidNetworks
	}
	unique := make(map[string]bool)
	result := make([]string, 0, len(networks))
	for _, network := range networks {
		prefix, err := netip.ParsePrefix(network)
		if err != nil {
			addr, err := netip.ParseAddr(network)
			if err != nil || addr.Zone() != "" {
				return "", ErrInvalidNetworks
			}
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		if prefix.Addr().Is4In6() {
			if prefix.Bits() < 96 {
				return "", ErrInvalidNetworks
			}
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		normalized := prefix.Masked().String()
		if !unique[normalized] {
			result = append(result, normalized)
			unique[normalized] = true
		}
	}
	return strings.Join(result, "\n"), nil
}

func UpdateSecurityPolicy(ctx context.Context, actor *user_model.User, policy *enterprise_model.SecurityPolicy) error {
	if policy == nil || policy.SessionHours < 0 || policy.SessionHours > 24*365 || policy.EnterpriseID <= 0 {
		return util.ErrInvalidArgument
	}
	return securityChange(ctx, actor, policy.EnterpriseID, "security.policy.update", func(ctx context.Context) (string, error) {
		prev, err := enterprise_model.GetSecurityPolicy(ctx, policy.EnterpriseID)
		if err != nil {
			return "", err
		}
		if prev.Revision != policy.Revision {
			return "", ErrSecurityChanged
		}
		policy.RevokeBeforeUnix = prev.RevokeBeforeUnix
		policy.AllowedNetworks, err = normalizeNetworks(policy.AllowedNetworks)
		if err != nil {
			return "", err
		}
		if policy.LoginSourceID < 0 || (policy.RequireSSO && policy.LoginSourceID == 0) {
			return "", ErrIdentitySource
		}
		if policy.LoginSourceID > 0 {
			source, err := auth_model.GetSourceByID(ctx, policy.LoginSourceID)
			if err != nil || source == nil || !source.IsActive || !source.IsOAuth2() || (policy.RequireSSO && policy.RequireTwoFactor && source.TwoFactorShouldSkip()) {
				return "", ErrIdentitySource
			}
		}
		if !user_model.DoerIsSiteAdminFullAccess(actor) {
			reason, err := policy.RequestDenial(ctx, actor.ID)
			if err != nil {
				return "", err
			}
			if reason != "" {
				return "", ErrSecurityLockout
			}
		}
		if err := enterprise_model.SaveSecurityPolicy(ctx, policy); err != nil {
			return "", err
		}
		if prev.LoginSourceID != policy.LoginSourceID {
			if _, _, err := enterprise_model.SyncIdentitySnapshot(ctx, policy.EnterpriseID, policy.LoginSourceID); err != nil {
				return "", err
			}
		}
		return fmt.Sprintf("revision=%d source=%d sso=%t mfa=%t networks=%d session_hours=%d block_tokens=%t private_only=%t no_external_forks=%t no_external_collaborators=%t block_departure=%t",
			policy.Revision, policy.LoginSourceID, policy.RequireSSO, policy.RequireTwoFactor, len(strings.Fields(policy.AllowedNetworks)),
			policy.SessionHours, policy.BlockTokens, policy.BlockPublicRepos, policy.BlockExternalForks, policy.BlockExternalCollaborators, policy.BlockOrgDeparture), nil
	})
}

func RevokeEnterpriseSessions(ctx context.Context, actor *user_model.User, enterpriseID int64) error {
	return securityChange(ctx, actor, enterpriseID, "security.sessions.revoke", func(ctx context.Context) (string, error) {
		policy, err := enterprise_model.GetSecurityPolicy(ctx, enterpriseID)
		if err != nil {
			return "", err
		}
		policy.RevokeBeforeUnix = time.Now().Unix()
		return fmt.Sprintf("before=%d", policy.RevokeBeforeUnix), enterprise_model.SaveSecurityPolicy(ctx, policy)
	})
}
