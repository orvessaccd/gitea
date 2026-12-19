// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"fmt"
	"strings"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/perm"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

type GrantOptions struct {
	EnterpriseID int64
	TeamID       int64
	Username     string
	Repository   string
	Mode         perm.AccessMode
	ExpiresUnix  timeutil.TimeStamp
}

func canManageGrant(ctx context.Context, actor *user_model.User, repo *repo_model.Repository) bool {
	return user_model.DoerIsSiteAdminFullAccess(actor) || access_model.IsUserRealRepoAdmin(ctx, repo, actor)
}

func GrantRepository(ctx context.Context, actor *user_model.User, opts GrantOptions) error {
	if opts.TeamID < 0 || (opts.TeamID == 0) == (opts.Username == "") || (opts.Mode != perm.AccessModeRead && opts.Mode != perm.AccessModeWrite) {
		return util.ErrInvalidArgument
	}
	owner, name, ok := strings.Cut(opts.Repository, "/")
	if !ok || name == "" || owner == "" || strings.Contains(name, "/") {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.teams.repository_required")
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := AuthorizeGrant(ctx, actor, opts.EnterpriseID, enterprise_model.RoleMember); err != nil {
			return err
		}
		repo, err := repo_model.GetRepositoryByOwnerAndName(ctx, owner, name)
		if repo_model.IsErrRepoNotExist(err) {
			return util.ErrorWrapTranslatable(util.ErrNotExist, "enterprise.teams.repository_required")
		}
		if err != nil {
			return err
		}
		owned, err := db.Exist[enterprise_model.Org](ctx, builder.Eq{"enterprise_id": opts.EnterpriseID, "org_id": repo.OwnerID})
		if err != nil {
			return err
		}
		if !owned || !canManageGrant(ctx, actor, repo) {
			return util.ErrorWrapTranslatable(util.ErrNotExist, "enterprise.teams.repository_required")
		}
		grant := &enterprise_model.Grant{
			EnterpriseID: opts.EnterpriseID, OrgID: repo.OwnerID, RepoID: repo.ID, TeamID: opts.TeamID,
			GrantedBy: actor.ID, AccessMode: opts.Mode, ExpiresUnix: opts.ExpiresUnix,
		}
		if grant.Expired() {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.members.invalid_expiry")
		}
		if opts.TeamID != 0 {
			if _, err := enterprise_model.GetTeam(ctx, opts.EnterpriseID, opts.TeamID); err != nil {
				return err
			}
			members := builder.Select("user_id").From("enterprise_team_user").Where(builder.Eq{"team_id": opts.TeamID})
			blocked, err := db.Exist[user_model.Blocking](ctx, builder.Or(
				builder.Eq{"blocker_id": repo.OwnerID}.And(builder.In("blockee_id", members)),
				builder.Eq{"blockee_id": repo.OwnerID}.And(builder.In("blocker_id", members)),
			))
			if err != nil {
				return err
			}
			if blocked {
				return user_model.ErrBlockedUser
			}
		} else {
			if ok, err := enterprise_model.AllowExternalCollaborators(ctx, opts.EnterpriseID); err != nil {
				return err
			} else if !ok {
				return util.ErrorWrapTranslatable(util.ErrPermissionDenied, "enterprise.members.external_blocked")
			}
			u, err := user_model.GetUserByName(ctx, opts.Username)
			if err != nil {
				return err
			}
			if !eligibleInvitee(ctx, actor, u) || user_model.HasBlocking(ctx, u.ID, repo.OwnerID) || user_model.HasBlocking(ctx, repo.OwnerID, u.ID) {
				return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.members.unavailable", opts.Username)
			}
			if member, err := enterprise_model.IsMember(ctx, opts.EnterpriseID, u.ID); err != nil {
				return err
			} else if member {
				return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.members.use_teams")
			}
			grant.UserID = u.ID
		}
		if err := enterprise_model.UpsertGrant(ctx, grant); err != nil {
			return err
		}
		return enterprise_model.Log(ctx, opts.EnterpriseID, actor.ID, "repository.grant", fmt.Sprintf("repo=%d team=%d user=%d mode=%s expires=%d",
			repo.ID, grant.TeamID, grant.UserID, opts.Mode.ToString(), grant.ExpiresUnix))
	})
}

func RevokeRepositoryGrant(ctx context.Context, actor *user_model.User, enterpriseID, teamID, grantID int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := enterprise_model.Lock(ctx, enterpriseID); err != nil {
			return err
		}
		if err := authorizeEnterprise(ctx, actor, enterpriseID, false); err != nil {
			return err
		}
		grant, found, err := db.Get[enterprise_model.Grant](ctx, builder.Eq{
			"enterprise_id": enterpriseID, "team_id": teamID, "id": grantID,
		})
		if err != nil {
			return err
		}
		if !found {
			return util.ErrNotExist
		}
		// This is a manual revocation. Transfers and member removal clean up
		// inherited rights separately, without depending on the actor's current role.
		if !user_model.DoerIsSiteAdminFullAccess(actor) {
			repo, matches, err := db.Get[repo_model.Repository](ctx, builder.Eq{"id": grant.RepoID, "owner_id": grant.OrgID}.
				And(builder.In("owner_id", portalOrgIDs(enterpriseID))))
			if err != nil {
				return err
			}
			if !matches || !canManageGrant(ctx, actor, repo) {
				return util.ErrNotExist
			}
		}
		if _, err := db.DeleteByID[enterprise_model.Grant](ctx, grantID); err != nil {
			return err
		}
		return enterprise_model.Log(ctx, enterpriseID, actor.ID, "repository.revoke",
			fmt.Sprintf("repo=%d team=%d user=%d", grant.RepoID, grant.TeamID, grant.UserID))
	})
}

type VisibleGrant struct {
	*enterprise_model.Grant
	Repository *repo_model.Repository
	User       *user_model.User
	CanRevoke  bool
}

func VisibleGrants(ctx context.Context, actor *user_model.User, ent *enterprise_model.Enterprise, teamID int64, page db.ListOptions, filters ...enterprise_model.AccessFilter) ([]VisibleGrant, int64, error) {
	if !activeUser(actor) || teamID < 0 {
		return nil, 0, util.ErrPermissionDenied
	}
	manager := user_model.DoerIsSiteAdminFullAccess(actor)
	if !manager {
		role, err := enterprise_model.GetRole(ctx, ent.ID, actor.ID)
		if err != nil {
			return nil, 0, err
		}
		manager = enterprise_model.CanManage(role)
		if !enterprise_model.ValidRole(role) || (teamID == 0 && !manager) {
			return nil, 0, util.ErrPermissionDenied
		}
	}
	visible := builder.Select("id").From("repository").Where(builder.In("owner_id", portalOrgIDs(ent.ID))).
		And(repo_model.AllowedOwnerRequestCond(ctx, actor)).
		And(repo_model.SearchRepositoryCondition(repo_model.SearchRepoOptions{Actor: actor, Private: true}))
	grants, count, err := enterprise_model.ListGrants(ctx, ent.ID, teamID, visible, page, filters...)
	if err != nil || len(grants) == 0 {
		return nil, count, err
	}
	repoIDs, userIDs := make([]int64, 0, len(grants)), make([]int64, 0, len(grants))
	for _, g := range grants {
		repoIDs = append(repoIDs, g.RepoID)
		if g.UserID > 0 {
			userIDs = append(userIDs, g.UserID)
		}
	}
	repos, err := repo_model.GetRepositoriesMapByIDs(ctx, repoIDs)
	if err != nil {
		return nil, 0, err
	}
	users, err := user_model.GetUsersMapByIDs(ctx, userIDs)
	if err != nil {
		return nil, 0, err
	}
	if err := repo_model.RepositoryListOfMap(repos).LoadOwners(ctx); err != nil {
		return nil, 0, err
	}
	canRevoke := make(map[int64]bool, len(repos))
	for id, repo := range repos {
		canRevoke[id] = manager && canManageGrant(ctx, actor, repo)
	}
	result := make([]VisibleGrant, 0, len(grants))
	for _, g := range grants {
		repo := repos[g.RepoID]
		if repo == nil || repo.OwnerID != g.OrgID || repo.Owner == nil {
			continue
		}
		repo.Owner.SetEnterpriseWebPath(ent)
		result = append(result, VisibleGrant{
			Grant: g, Repository: repo, User: user_model.GetPossibleUserFromMap(g.UserID, users), CanRevoke: canRevoke[g.RepoID],
		})
	}
	return result, count, nil
}
