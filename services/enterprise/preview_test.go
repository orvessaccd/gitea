// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise_test

import (
	"testing"
	"time"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"
	"gitea.dev/services/enterprise"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTransferPreviewImpact(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	recipient := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 5})
	source := &enterprise_model.Enterprise{Slug: "source", Name: "Source", TimeZone: "UTC"}
	target := &enterprise_model.Enterprise{Slug: "target", Name: "Target", TimeZone: "UTC"}
	require.NoError(t, db.Insert(ctx, source, target))
	require.NoError(t, db.Insert(ctx,
		&enterprise_model.Member{EnterpriseID: source.ID, UserID: owner.ID, Role: enterprise_model.RoleOwner},
		&enterprise_model.Member{EnterpriseID: target.ID, UserID: recipient.ID, Role: enterprise_model.RoleOwner},
		&enterprise_model.Org{EnterpriseID: source.ID, OrgID: 3},
		&enterprise_model.Org{EnterpriseID: source.ID, OrgID: 23},
		&enterprise_model.SecurityPolicy{EnterpriseID: target.ID, BlockPublicRepos: true},
	))
	workflow := &enterprise_model.Action{
		EnterpriseID: source.ID, Name: "deploy", Kind: enterprise_model.ActionWorkflow, SourceOrgID: 3, RefID: 32,
	}
	secret := &enterprise_model.Action{EnterpriseID: source.ID, Name: "TOKEN", Kind: enterprise_model.ActionSecret}
	require.NoError(t, db.Insert(ctx, workflow, secret))
	for _, orgID := range []int64{3, 23} {
		require.NoError(t, db.Insert(ctx,
			&enterprise_model.ActionGrant{ActionID: workflow.ID, OrgID: orgID},
			&enterprise_model.ActionGrant{ActionID: secret.ID, OrgID: orgID},
		))
	}
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{
		EnterpriseID: target.ID, Resource: "runner_seconds", Mode: "hard", Limit: 10,
	}, "limit incoming jobs"))
	hold := quota.Event{Key: "preview:job", Resource: "runner_seconds", Amount: 11, OwnerID: 3, Source: "test"}
	require.NoError(t, quota.Reserve(ctx, hold, time.Now().Add(time.Hour)))

	req, err := enterprise.RequestTransfer(ctx, owner, 3, target.ID)
	require.NoError(t, err)
	sent, err := enterprise.PreviewTransfer(ctx, owner, 3, target.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, sent.SharedWorkflows)
	assert.EqualValues(t, 3, sent.ActionGrants, "both workflow grants and only the departing organization's secret grant")
	assert.EqualValues(t, 3, sent.EnterpriseGrants)
	assert.False(t, sent.TargetPolicyBlocked)
	assert.False(t, sent.TargetOverQuota)
	assert.Empty(t, sent.TargetQuotaResource)

	received, err := enterprise.PreviewTransfer(ctx, recipient, 3, target.ID)
	require.NoError(t, err)
	assert.True(t, received.TargetPolicyBlocked)
	assert.True(t, received.TargetOverQuota)
	assert.Equal(t, "runner_seconds", received.TargetQuotaResource)
	unittest.AssertNotExistsBean(t, &quota.Transfer{OwnerID: 3})
	_, measured, err := db.GetByID[quota.Inventory](ctx, 3)
	require.NoError(t, err)
	assert.False(t, measured)
	unittest.AssertExistsAndLoadBean(t, &enterprise_model.ActionGrant{ActionID: workflow.ID, OrgID: 23})
	require.ErrorIs(t, enterprise.DecideTransfer(ctx, recipient, req.ID, true), util.ErrPermissionDenied)

	require.NoError(t, db.DeleteBeans(ctx, &enterprise_model.SecurityPolicy{EnterpriseID: target.ID}))
	require.ErrorIs(t, enterprise.DecideTransfer(ctx, recipient, req.ID, true), quota.ErrExceeded)
	require.NoError(t, quota.Release(ctx, hold.Key))
	received, err = enterprise.PreviewTransfer(ctx, recipient, 3, target.ID)
	require.NoError(t, err)
	assert.False(t, received.TargetPolicyBlocked)
	assert.False(t, received.TargetOverQuota)
	assert.Empty(t, received.TargetQuotaResource)
}
