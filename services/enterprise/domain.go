// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"golang.org/x/net/idna"
)

var (
	ErrInvalidDomain    = errors.New("invalid enterprise domain")
	ErrDomainUnverified = errors.New("enterprise domain verification failed")
	ErrDomainInUse      = errors.New("enterprise domain already in use")
)

const DomainRecord = "_gitea-enterprise."

func normalizeDomain(raw string) (string, error) {
	raw = strings.TrimSuffix(strings.TrimSpace(raw), ".")
	if len(raw) > 4*253 {
		return "", ErrInvalidDomain
	}
	host, err := idna.Lookup.ToASCII(raw)
	if err != nil || len(host)+len(DomainRecord) > 253 || !strings.Contains(host, ".") || strings.Contains(host, "..") ||
		strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.EqualFold(host, setting.AppDomain) {
		return "", ErrInvalidDomain
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return "", ErrInvalidDomain
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) > 63 {
			return "", ErrInvalidDomain
		}
	}
	return strings.ToLower(host), nil
}

func RequestDomain(ctx context.Context, actor *user_model.User, enterpriseID int64, raw string) error {
	host, err := normalizeDomain(raw)
	if err != nil {
		return err
	}
	return securityChange(ctx, actor, enterpriseID, "security.domain.request", func(ctx context.Context) (string, error) {
		if existing, err := enterprise_model.GetVerifiedDomain(ctx, host); err != nil && !errors.Is(err, util.ErrNotExist) {
			return "", err
		} else if existing != nil && existing.ID != enterpriseID {
			return "", ErrDomainInUse
		}
		pending := &enterprise_model.DomainChallenge{
			EnterpriseID: enterpriseID, Host: host,
			Challenge: util.FastCryptoRandomHex(48), ExpiresUnix: timeutil.TimeStampNow().Add(timeutil.Day),
		}
		return host, enterprise_model.SetDomainChallenge(ctx, pending)
	})
}

type TXTResolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

func VerifyDomain(ctx context.Context, actor *user_model.User, enterpriseID int64, resolver TXTResolver) error {
	if err := authorizeSecurity(ctx, actor, enterpriseID); err != nil {
		return err
	}
	pending, found, err := db.GetByID[enterprise_model.DomainChallenge](ctx, enterpriseID)
	if err != nil {
		return err
	}
	if !found || pending.ExpiresUnix <= timeutil.TimeStampNow() {
		return ErrDomainUnverified
	}
	// Query only the TXT proof, outside the write transaction. Never send an HTTP request to the submitted host.
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	records, err := resolver.LookupTXT(lookupCtx, DomainRecord+pending.Host+".")
	if err != nil || !slices.Contains(records, pending.Challenge) {
		return ErrDomainUnverified
	}
	return securityChange(ctx, actor, enterpriseID, "security.domain.verified", func(ctx context.Context) (string, error) {
		if existing, err := enterprise_model.GetVerifiedDomain(ctx, pending.Host); err != nil && !errors.Is(err, util.ErrNotExist) {
			return "", err
		} else if existing != nil && existing.ID != enterpriseID {
			return "", ErrDomainInUse
		}
		err := enterprise_model.BindVerifiedDomain(ctx, pending)
		if errors.Is(err, util.ErrNotExist) {
			err = ErrDomainUnverified
		}
		return pending.Host, err
	})
}

func RemoveDomain(ctx context.Context, actor *user_model.User, enterpriseID int64, host string, pending bool) error {
	action := util.Iif(pending, "security.domain.cancel", "security.domain.unbind")
	return securityChange(ctx, actor, enterpriseID, action, func(ctx context.Context) (string, error) {
		var bean any = new(enterprise_model.Domain)
		if pending {
			bean = new(enterprise_model.DomainChallenge)
		}
		n, err := db.GetEngine(ctx).Where("enterprise_id = ? AND host = ?", enterpriseID, host).Delete(bean)
		if err == nil && n != 1 {
			return "", util.ErrNotExist
		}
		return host, err
	})
}

// DomainLandingURL sends a verified alternate hostname to the site's configured origin for authentication.
func DomainLandingURL(ctx context.Context, requestHost string) (string, error) {
	if host, _, err := net.SplitHostPort(requestHost); err == nil {
		requestHost = host
	}
	host, err := normalizeDomain(requestHost)
	if err != nil {
		return "", nil
	}
	ent, err := enterprise_model.GetVerifiedDomain(ctx, host)
	if errors.Is(err, util.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if ent.Suspended {
		return "", nil
	}
	return strings.TrimSuffix(setting.AppURL, "/") + enterprise_model.WebPrefix() + "/" + ent.Slug, nil
}
