// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"testing"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/perm"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnterpriseSecurityRepositoryWrites(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	outsider := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 5})
	e := &enterprise_model.Enterprise{Slug: "repo-policy", Name: "Repo Policy", CreatorID: owner.ID}
	require.NoError(t, db.Insert(ctx, e))
	require.NoError(t, db.Insert(ctx, &enterprise_model.Org{EnterpriseID: e.ID, OrgID: org.ID}))
	policy := &enterprise_model.SecurityPolicy{
		EnterpriseID: e.ID, BlockPublicRepos: true, BlockExternalCollaborators: true, BlockExternalForks: true,
	}
	require.NoError(t, enterprise_model.SaveSecurityPolicy(ctx, policy))

	privateRepo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5})
	require.True(t, privateRepo.IsPrivate)
	require.Equal(t, org.ID, privateRepo.OwnerID)
	assert.ErrorIs(t, createRepositoryInDB(ctx, owner, org, &repo_model.Repository{Name: "public"}, false), util.ErrPermissionDenied)
	assert.ErrorIs(t, setRepoVisibility(ctx, privateRepo, false), util.ErrPermissionDenied)
	assert.True(t, privateRepo.IsPrivate)
	_, err := ForkRepository(ctx, owner, owner, ForkRepoOptions{BaseRepo: privateRepo, Name: "external"})
	assert.ErrorIs(t, err, util.ErrPermissionDenied)
	assert.ErrorIs(t, AddOrUpdateCollaborator(ctx, privateRepo, outsider, perm.AccessModeRead), util.ErrPermissionDenied)

	// Pending transfers previously created a temporary collaboration outside
	// AddOrUpdateCollaborator. Neither entry point may grant external access.
	assert.ErrorIs(t, StartRepositoryTransfer(ctx, owner, outsider, privateRepo, nil), util.ErrPermissionDenied)
	unittest.AssertNotExistsBean(t, &repo_model.Collaboration{RepoID: privateRepo.ID, UserID: outsider.ID})
	publicRepo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	assert.ErrorIs(t, StartRepositoryTransfer(ctx, owner, org, publicRepo, nil), util.ErrPermissionDenied)

	// Check the accepting actor under the current policy, even if the transfer predates it.
	policy.AllowedNetworks = "192.0.2.0/24"
	require.NoError(t, enterprise_model.SaveSecurityPolicy(ctx, policy))
	recipient := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	assert.ErrorIs(t, AcceptTransferOwnership(ctx, privateRepo, recipient), util.ErrPermissionDenied)
	assert.Equal(t, org.ID, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: privateRepo.ID}).OwnerID)
}
