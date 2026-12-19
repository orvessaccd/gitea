// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package context

import (
	"context"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
)

// RepoAssignmentForActivityData applies normal repository authorization on every
// poll without preparing navigation, opening Git or enumerating refs for JSON.
func RepoAssignmentForActivityData(ctx *Context) {
	data := repoAssignmentPrepareData(ctx)
	for _, step := range []func(*Context, *repoAssignmentPrepareDataStruct){
		repoAssignmentPrepareOwner,
		repoAssignmentAutoRedirectWiki,
		repoAssignmentPrepareRepo,
		repoAssignmentLegacy,
	} {
		step(ctx, data)
		if ctx.Written() {
			return
		}
	}
	if ctx.Repo.RepoLink == "" {
		ctx.Repo.RepoLink = data.repo.Link()
	}
	repoAssignmentAutoRedirectNotReady(ctx, data)
}

// CanStillReadActivityCode rechecks a request that waited for a Git scan. A fresh
// transaction bypasses request-cached enterprise policy and membership decisions
// while preserving the request's IP, identity and cancellation.
func (ctx *Context) CanStillReadActivityCode() (bool, error) {
	if ctx.DoerNeedTwoFactorAuth() {
		return false, nil
	}
	return db.WithTx2(ctx, func(tx context.Context) (bool, error) {
		original := ctx.Repo.Repository
		repo, err := repo_model.GetRepositoryByID(tx, original.ID)
		if err != nil {
			return false, err
		}
		if repo.OwnerID != original.OwnerID || repo.Name != original.Name || repo.OwnerName != original.OwnerName ||
			repo.DefaultBranch != original.DefaultBranch || repo.IsBeingCreated() || repo.IsBroken() || repo.IsEmpty {
			return false, nil
		}
		if route := getEnterpriseRoute(ctx); route != nil {
			current, err := enterprise_model.GetByOrgID(tx, repo.OwnerID)
			if err != nil {
				return false, err
			}
			if route.enterprise == nil || current.ID != route.enterprise.ID || current.Slug != route.enterprise.Slug {
				return false, nil
			}
		}
		doer := ctx.Doer
		if doer != nil && doer.ID > 0 {
			doer, err = user_model.GetValidDoerUserByID(tx, doer.ID)
			if err != nil {
				return false, err
			}
			doer.ExtDoerData = ctx.Doer.ExtDoerData
		}
		perm, err := access_model.GetDoerRepoPermission(tx, repo, doer)
		return perm.CanRead(unit.TypeCode), err
	})
}
