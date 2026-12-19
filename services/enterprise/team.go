// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	"gitea.dev/models/perm"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

func init() {
	RegisterMemberRemovalHook(func(ctx context.Context, enterpriseID, userID int64) error {
		if _, err := db.GetEngine(ctx).Where("enterprise_id = ? AND user_id = ?", enterpriseID, userID).
			Delete(new(enterprise_model.TeamUser)); err != nil {
			return err
		}
		_, err := db.GetEngine(ctx).Where("enterprise_id = ? AND (user_id = ? OR invited_by = ? OR approved_by = ?)", enterpriseID, userID, userID, userID).
			Delete(new(enterprise_model.Invite))
		return err
	})
	RegisterOrgRemovalHook(func(ctx context.Context, enterpriseID, orgID int64) error {
		_, err := db.GetEngine(ctx).Where("enterprise_id = ? AND org_id = ?", enterpriseID, orgID).
			Delete(new(enterprise_model.Grant))
		return err
	})
	RegisterDissolveHook(func(ctx context.Context, enterpriseID int64) error {
		for _, bean := range []any{new(enterprise_model.Invite), new(enterprise_model.Grant), new(enterprise_model.TeamUser), new(enterprise_model.Team)} {
			if _, err := db.GetEngine(ctx).Where("enterprise_id = ?", enterpriseID).Delete(bean); err != nil {
				return err
			}
		}
		return nil
	})
}

type MemberRemovalPreview struct {
	User                                              *user_model.User
	Teams                                             []*enterprise_model.Team
	TeamCount                                         int64
	TeamGrants, DirectGrants, OrganizationMemberships int64
	Access                                            []MemberAccessSource
	VisibleRepositories                               int64
}

type MemberAccessSource struct {
	Repository  *repo_model.Repository
	Team        *enterprise_model.Team
	External    bool
	Mode        perm.AccessMode
	ExpiresUnix timeutil.TimeStamp
}

func PreviewMemberRemoval(ctx context.Context, actor *user_model.User, ent *enterprise_model.Enterprise, userID int64, page db.ListOptions) (*MemberRemovalPreview, error) {
	if !activeUser(actor) {
		return nil, util.ErrPermissionDenied
	}
	enterpriseID := ent.ID
	role, err := enterprise_model.GetRole(ctx, enterpriseID, userID)
	if err != nil {
		return nil, err
	}
	if role == "" || role == enterprise_model.RoleOwner {
		return nil, util.ErrNotExist
	}
	if userID != actor.ID {
		if err := authorizeEnterprise(ctx, actor, enterpriseID, role != enterprise_model.RoleMember); err != nil {
			return nil, err
		}
	}
	u, err := user_model.GetUserByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	teams, err := enterprise_model.MemberTeamSummaries(ctx, enterpriseID, []int64{userID})
	if err != nil {
		return nil, err
	}
	preview := &MemberRemovalPreview{User: u, Teams: teams[userID].Teams, TeamCount: teams[userID].Total}
	orgs := portalOrgIDs(enterpriseID)
	preview.OrganizationMemberships, err = db.GetEngine(ctx).Where("uid = ?", userID).In("org_id", orgs).Count(new(organization.OrgUser))
	if err != nil {
		return nil, err
	}
	repos := builder.Select("id").From("repository").Where(builder.In("owner_id", orgs))
	direct := builder.Eq{"user_id": userID}.And(builder.In("repo_id", repos))
	preview.DirectGrants, err = db.GetEngine(ctx).Where(direct).Count(new(repo_model.Collaboration))
	if err != nil {
		return nil, err
	}
	teamIDs := builder.Select("team_id").From("enterprise_team_user").Where(builder.Eq{"enterprise_id": enterpriseID, "user_id": userID})
	active := builder.Eq{"enterprise_id": enterpriseID}.
		And(builder.Or(builder.Eq{"expires_unix": 0}, builder.Gt{"expires_unix": timeutil.TimeStampNow()})).
		And(builder.In("repo_id", repos))
	external := builder.Eq{"team_id": 0, "user_id": userID}
	byTeam := builder.In("team_id", teamIDs)
	preview.TeamGrants, err = db.GetEngine(ctx).Where(active).And(byTeam).Count(new(enterprise_model.Grant))
	if err != nil {
		return nil, err
	}
	guest, err := db.GetEngine(ctx).Where(active).And(external).Count(new(enterprise_model.Grant))
	if err != nil {
		return nil, err
	}
	preview.DirectGrants += guest
	if preview.TeamGrants+preview.DirectGrants == 0 {
		return preview, nil
	}

	// Paginate repositories before resolving sources. Every grant for a repository
	// then appears together, and managers only see names they are allowed to see.
	opts := repo_model.SearchRepoOptions{Actor: actor, Private: true, ListOptions: page, OrderBy: db.SearchOrderBy("lower_name ASC, id ASC")}
	affected := builder.And(active, builder.Or(external, byTeam))
	cond := repo_model.SearchRepositoryCondition(opts).And(builder.Or(
		builder.In("id", builder.Select("repo_id").From("enterprise_grant").Where(affected)),
		builder.In("id", builder.Select("repo_id").From("collaboration").Where(direct)),
	))
	repositories, count, err := repo_model.SearchRepositoryByCondition(ctx, opts, cond, false)
	if err != nil {
		return nil, err
	}
	preview.VisibleRepositories = count
	if len(repositories) == 0 {
		return preview, nil
	}
	if err := repositories.LoadOwners(ctx); err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(repositories))
	for _, repo := range repositories {
		ids = append(ids, repo.ID)
	}
	var grants []*enterprise_model.Grant
	if err := db.GetEngine(ctx).Where(affected).In("repo_id", ids).Asc("team_id").Find(&grants); err != nil {
		return nil, err
	}
	var collaborators []*repo_model.Collaboration
	if err := db.GetEngine(ctx).Where(direct).In("repo_id", ids).Find(&collaborators); err != nil {
		return nil, err
	}
	byID := make(map[int64]*enterprise_model.Team, len(preview.Teams))
	for _, team := range preview.Teams {
		byID[team.ID] = team
	}
	if preview.TeamCount > int64(len(preview.Teams)) && len(grants) > 0 {
		pageTeams := builder.Select("team_id").From("enterprise_grant").Where(affected).And(builder.In("repo_id", ids))
		if err := db.GetEngine(ctx).Where("enterprise_id = ?", enterpriseID).In("id", pageTeams).Find(&byID); err != nil {
			return nil, err
		}
	}
	sources := make(map[int64][]MemberAccessSource, len(ids))
	for _, grant := range grants {
		sources[grant.RepoID] = append(sources[grant.RepoID], MemberAccessSource{
			Team: byID[grant.TeamID], External: grant.TeamID == 0, Mode: grant.AccessMode, ExpiresUnix: grant.ExpiresUnix,
		})
	}
	for _, c := range collaborators {
		sources[c.RepoID] = append(sources[c.RepoID], MemberAccessSource{Mode: c.Mode})
	}
	for _, repo := range repositories {
		if repo.Owner == nil {
			continue
		}
		repo.Owner.SetEnterpriseWebPath(ent)
		for _, source := range sources[repo.ID] {
			source.Repository = repo
			preview.Access = append(preview.Access, source)
		}
	}
	return preview, nil
}

func SaveTeam(ctx context.Context, actor *user_model.User, enterpriseID, teamID int64, name, description string) (*enterprise_model.Team, error) {
	name, description = strings.TrimSpace(name), strings.TrimSpace(description)
	if name == "" || utf8.RuneCountInString(name) > 80 || strings.ContainsFunc(name, unicode.IsControl) || utf8.RuneCountInString(description) > 255 {
		return nil, util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.teams.invalid_name")
	}
	team := &enterprise_model.Team{
		ID: teamID, EnterpriseID: enterpriseID, Name: name, LowerName: strings.ToLower(name), Description: description,
	}
	err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := AuthorizeGrant(ctx, actor, enterpriseID, enterprise_model.RoleMember); err != nil {
			return err
		}
		duplicate, err := db.Exist[enterprise_model.Team](ctx,
			builder.Eq{"enterprise_id": enterpriseID, "lower_name": team.LowerName}.And(builder.Neq{"id": teamID}))
		if err != nil {
			return err
		}
		if duplicate {
			return util.ErrorWrapTranslatable(util.ErrAlreadyExist, "enterprise.teams.duplicate")
		}
		action := "team.create"
		if teamID == 0 {
			if err := db.Insert(ctx, team); err != nil {
				return err
			}
		} else {
			action = "team.update"
			if _, err := enterprise_model.GetTeam(ctx, enterpriseID, teamID); err != nil {
				return err
			}
			if _, err := db.GetEngine(ctx).ID(teamID).Cols("name", "lower_name", "description").Update(team); err != nil {
				return err
			}
		}
		return enterprise_model.Log(ctx, enterpriseID, actor.ID, action, fmt.Sprintf("team=%d", team.ID))
	})
	return team, err
}

func DeleteTeam(ctx context.Context, actor *user_model.User, enterpriseID, teamID int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := enterprise_model.Lock(ctx, enterpriseID); err != nil {
			return err
		}
		if err := authorizeEnterprise(ctx, actor, enterpriseID, false); err != nil {
			return err
		}
		if _, err := enterprise_model.GetTeam(ctx, enterpriseID, teamID); err != nil {
			return err
		}
		if ok, err := canChangeTeamAccess(ctx, actor, nil, enterpriseID, teamID); err != nil {
			return err
		} else if !ok {
			return util.ErrorWrapTranslatable(util.ErrPermissionDenied, "enterprise.teams.admin_required")
		}
		if _, err := db.GetEngine(ctx).Where("enterprise_id = ? AND team_id = ?", enterpriseID, teamID).Delete(new(enterprise_model.Grant)); err != nil {
			return err
		}
		if _, err := db.GetEngine(ctx).Where("team_id = ?", teamID).Delete(new(enterprise_model.TeamUser)); err != nil {
			return err
		}
		if _, err := db.DeleteByID[enterprise_model.Team](ctx, teamID); err != nil {
			return err
		}
		return enterprise_model.Log(ctx, enterpriseID, actor.ID, "team.delete", fmt.Sprintf("team=%d", teamID))
	})
}

// CanManageTeamGrants is for the members and settings controls. Mutations
// recheck the same repository permissions under the enterprise lock.
func CanManageTeamGrants(ctx context.Context, actor *user_model.User, enterpriseID, teamID int64) (bool, error) {
	if err := authorizeEnterprise(ctx, actor, enterpriseID, false); err != nil {
		return false, err
	}
	return canChangeTeamAccess(ctx, actor, nil, enterpriseID, teamID)
}

// Adding a user extends all active grants. Deleting a team revokes them all.
func canChangeTeamAccess(ctx context.Context, actor, joining *user_model.User, enterpriseID, teamID int64) (bool, error) {
	if joining == nil && user_model.DoerIsSiteAdminFullAccess(actor) {
		return true, nil
	}
	var repos repo_model.RepositoryList
	if err := db.GetEngine(ctx).Table("repository").Select("repository.*").
		Join("INNER", "enterprise_grant", "enterprise_grant.repo_id = repository.id AND enterprise_grant.org_id = repository.owner_id").
		Join("INNER", "enterprise_org", "enterprise_org.org_id = enterprise_grant.org_id AND enterprise_org.enterprise_id = enterprise_grant.enterprise_id").
		Where("enterprise_grant.enterprise_id = ? AND enterprise_grant.team_id = ?", enterpriseID, teamID).
		And("enterprise_grant.expires_unix = 0 OR enterprise_grant.expires_unix > ?", timeutil.TimeStampNow()).Find(&repos); err != nil {
		return false, err
	}
	if err := repos.LoadOwners(ctx); err != nil {
		return false, err
	}
	for _, repo := range repos {
		if !canManageGrant(ctx, actor, repo) {
			return false, nil
		}
		if joining != nil && (user_model.HasBlocking(ctx, joining.ID, repo.OwnerID) || user_model.HasBlocking(ctx, repo.OwnerID, joining.ID)) {
			return false, user_model.ErrBlockedUser
		}
	}
	return true, nil
}

func AddTeamMember(ctx context.Context, actor *user_model.User, enterpriseID, teamID int64, username string) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := AuthorizeGrant(ctx, actor, enterpriseID, enterprise_model.RoleMember); err != nil {
			return err
		}
		if _, err := enterprise_model.GetTeam(ctx, enterpriseID, teamID); err != nil {
			return err
		}
		user, err := user_model.GetUserByName(ctx, username)
		if err != nil {
			return err
		}
		member, err := enterprise_model.IsMember(ctx, enterpriseID, user.ID)
		if err != nil {
			return err
		}
		if !member || !activeUser(user) {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.teams.member_required")
		}
		if exists, err := db.Exist[enterprise_model.TeamUser](ctx, builder.Eq{"team_id": teamID, "user_id": user.ID}); err != nil {
			return err
		} else if exists {
			return util.ErrorWrapTranslatable(util.ErrAlreadyExist, "org.teams.add_duplicate_users")
		}
		if ok, err := canChangeTeamAccess(ctx, actor, user, enterpriseID, teamID); err != nil {
			return err
		} else if !ok {
			return util.ErrorWrapTranslatable(util.ErrPermissionDenied, "enterprise.teams.admin_required")
		}
		if err := db.Insert(ctx, &enterprise_model.TeamUser{EnterpriseID: enterpriseID, TeamID: teamID, UserID: user.ID}); err != nil {
			return err
		}
		return enterprise_model.Log(ctx, enterpriseID, actor.ID, "team.member.add", fmt.Sprintf("team=%d user=%d", teamID, user.ID))
	})
}

func RemoveTeamMember(ctx context.Context, actor *user_model.User, enterpriseID, teamID, userID int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := enterprise_model.Lock(ctx, enterpriseID); err != nil {
			return err
		}
		if err := authorizeEnterprise(ctx, actor, enterpriseID, false); err != nil {
			return err
		}
		removed, err := db.GetEngine(ctx).Where("enterprise_id = ? AND team_id = ? AND user_id = ?", enterpriseID, teamID, userID).
			Delete(new(enterprise_model.TeamUser))
		if err != nil {
			return err
		}
		if removed != 1 {
			return util.ErrNotExist
		}
		return enterprise_model.Log(ctx, enterpriseID, actor.ID, "team.member.remove", fmt.Sprintf("team=%d user=%d", teamID, userID))
	})
}
