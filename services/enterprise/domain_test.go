// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"context"
	"strings"
	"testing"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	"gitea.dev/services/enterprise"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testTXTResolver func(context.Context, string) ([]string, error)

func (resolve testTXTResolver) LookupTXT(ctx context.Context, record string) ([]string, error) {
	return resolve(ctx, record)
}

func TestEnterpriseDomainProofAndRedirect(t *testing.T) {
	e, manager, member := securityFixture(t)
	ctx := t.Context()
	defer test.MockVariableValue(&setting.AppDomain, "git.example.org")()
	defer test.MockVariableValue(&setting.AppURL, "https://git.example.org/sub/")()
	const domain = "team.example.org"
	for _, host := range []string{"", "localhost", "192.0.2.10", "*.example.org", "foo..example.org", "https://team.example.org", "attacker@example.org", "team.example.org:443", "git.example.org", strings.Repeat("a", 64) + ".org"} {
		require.ErrorIs(t, enterprise.RequestDomain(ctx, manager, e.ID, host), enterprise.ErrInvalidDomain, host)
	}
	require.ErrorIs(t, enterprise.RequestDomain(ctx, member, e.ID, domain), util.ErrPermissionDenied)
	require.NoError(t, enterprise.RequestDomain(ctx, manager, e.ID, "Team.Example.ORG."))
	challenge := func() *enterprise_model.DomainChallenge {
		t.Helper()
		req, has, err := db.GetByID[enterprise_model.DomainChallenge](ctx, e.ID)
		require.NoError(t, err)
		require.True(t, has)
		return req
	}
	pending := challenge()
	assert.Equal(t, domain, pending.Host)
	require.NotEmpty(t, pending.Challenge)
	assert.Greater(t, pending.ExpiresUnix, timeutil.TimeStampNow())

	checkRoute := func(host, want string) {
		t.Helper()
		url, err := enterprise.DomainLandingURL(ctx, host)
		require.NoError(t, err)
		assert.Equal(t, want, url)
	}
	checkRoute(domain, "")
	require.ErrorIs(t, enterprise.VerifyDomain(ctx, member, e.ID, nil), util.ErrPermissionDenied)
	resolve := func(value string) testTXTResolver {
		return func(ctx context.Context, record string) ([]string, error) {
			assert.Equal(t, "_gitea-enterprise."+domain+".", record)
			_, bounded := ctx.Deadline()
			assert.True(t, bounded)
			return []string{"other TXT value", value}, nil
		}
	}
	require.ErrorIs(t, enterprise.VerifyDomain(ctx, manager, e.ID, resolve("invalid")), enterprise.ErrDomainUnverified)
	checkRoute(domain, "")

	// A replaced proof cannot be reused, even if DNS replied with its previously valid value.
	stale := testTXTResolver(func(context.Context, string) ([]string, error) {
		require.NoError(t, enterprise.RequestDomain(ctx, manager, e.ID, domain))
		return []string{pending.Challenge}, nil
	})
	require.ErrorIs(t, enterprise.VerifyDomain(ctx, manager, e.ID, stale), enterprise.ErrDomainUnverified)
	checkRoute(domain, "")
	next := challenge()
	assert.NotEqual(t, pending.Challenge, next.Challenge)
	require.NoError(t, enterprise.VerifyDomain(ctx, manager, e.ID, resolve(next.Challenge)))
	want := "https://git.example.org/sub" + enterprise_model.WebPrefix() + "/" + e.Slug
	checkRoute("Team.Example.ORG:443", want)
	checkRoute(domain+".elsewhere.org", "")
	checkRoute("git.example.org", "")
	require.ErrorIs(t, enterprise.VerifyDomain(ctx, manager, e.ID, nil), enterprise.ErrDomainUnverified)

	another := &enterprise_model.Enterprise{Slug: "second", Name: "Second", CreatorID: manager.ID}
	require.NoError(t, db.Insert(ctx, another))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Member{EnterpriseID: another.ID, UserID: manager.ID, Role: enterprise_model.RoleOwner}))
	require.ErrorIs(t, enterprise.RequestDomain(ctx, manager, another.ID, domain), enterprise.ErrDomainInUse)

	require.NoError(t, enterprise.RequestDomain(ctx, manager, e.ID, "xn--fsqu00a.example.org"))
	expired := challenge()
	expired.ExpiresUnix = timeutil.TimeStampNow() - 1
	require.NoError(t, enterprise_model.SetDomainChallenge(ctx, expired))
	require.ErrorIs(t, enterprise.VerifyDomain(ctx, manager, e.ID, nil), enterprise.ErrDomainUnverified)
	checkRoute(domain, want)
	require.NoError(t, enterprise.RemoveDomain(ctx, manager, e.ID, expired.Host, true))
	checkRoute(domain, want)
	require.ErrorIs(t, enterprise.RemoveDomain(ctx, member, e.ID, domain, false), util.ErrPermissionDenied)
	require.NoError(t, enterprise.RemoveDomain(ctx, manager, e.ID, domain, false))
	checkRoute(domain, "")
	require.NoError(t, enterprise.RequestDomain(ctx, manager, another.ID, domain))
}
