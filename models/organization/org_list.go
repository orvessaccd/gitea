// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package organization

import (
	"context"
	"fmt"
	"strings"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/perm"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/structs"

	"xorm.io/builder"
)

type OrgList []*Organization

func (orgs OrgList) LoadTeams(ctx context.Context) (map[int64]TeamList, error) {
	if len(orgs) == 0 {
		return map[int64]TeamList{}, nil
	}

	orgIDs := make([]int64, len(orgs))
	for i, org := range orgs {
		orgIDs[i] = org.ID
	}

	teams, err := GetTeamsByOrgIDs(ctx, orgIDs)
	if err != nil {
		return nil, err
	}

	teamMap := make(map[int64]TeamList, len(orgs))
	for _, team := range teams {
		teamMap[team.OrgID] = append(teamMap[team.OrgID], team)
	}

	return teamMap, nil
}

// SearchOrganizationsOptions options to filter organizations
type SearchOrganizationsOptions struct {
	db.ListOptions
	All bool
}

// FindOrgOptions finds orgs options
type FindOrgOptions struct {
	db.ListOptions
	UserID                int64
	VisibleTo             builder.Cond
	IncludeVisibility     structs.VisibleType
	IncludeAllMemberships bool // account deletion must also remove hidden memberships
}

// OrgViewerCondition is used with FindOrgOptions, which separately restricts
// visible memberships and the original public, limited and private tiers.
func OrgViewerCondition(ctx context.Context, viewer *user_model.User) builder.Cond {
	var uid int64
	if viewer != nil {
		uid = viewer.ID
	}
	return user_model.InternalOrgVisibilityCond(viewer).And(enterprise_model.AllowedOrgRequestCondition(ctx, uid, "`user`.id"))
}

func queryUserOrgIDs(userID int64, includePrivate bool) *builder.Builder {
	cond := builder.Eq{"uid": userID}
	if !includePrivate {
		cond["is_public"] = true
	}
	return builder.Select("org_id").From("org_user").Where(cond)
}

func (opts FindOrgOptions) ToConds() builder.Cond {
	var cond builder.Cond = builder.Eq{"`user`.`type`": user_model.UserTypeOrganization}
	if opts.UserID != 0 {
		cond = cond.And(builder.In("`user`.`id`", queryUserOrgIDs(opts.UserID, opts.IncludeVisibility == structs.VisibleTypePrivate)))
	}
	// Internal is an enterprise relationship, not another level of public visibility.
	modes := []structs.VisibleType{structs.VisibleTypePublic}
	if opts.IncludeVisibility == structs.VisibleTypeLimited || opts.IncludeVisibility == structs.VisibleTypePrivate {
		modes = append(modes, structs.VisibleTypeLimited)
	}
	if opts.IncludeVisibility == structs.VisibleTypePrivate {
		modes = append(modes, structs.VisibleTypePrivate)
	}
	if opts.VisibleTo != nil {
		cond = cond.And(opts.VisibleTo)
		if opts.IncludeVisibility.IsLimited() || opts.IncludeVisibility.IsPrivate() {
			modes = append(modes, structs.VisibleTypeInternal)
		}
	} else if opts.IncludeAllMemberships || (opts.UserID == 0 && opts.IncludeVisibility.IsPrivate()) {
		modes = append(modes, structs.VisibleTypeInternal)
	}
	return cond.And(builder.In("`user`.visibility", modes))
}

func (opts FindOrgOptions) ToOrders() string {
	return "`user`.lower_name ASC"
}

func DoerViewOtherVisibility(doer, other *user_model.User) structs.VisibleType {
	if other == nil || !user_model.DoerCanViewPrivate(doer) {
		return structs.VisibleTypePublic
	}
	if doer.IsAdmin || doer.ID == other.ID {
		return structs.VisibleTypePrivate
	}
	if doer.IsRestricted {
		return structs.VisibleTypePublic
	}
	return structs.VisibleTypeLimited
}

// GetOrgsCanCreateRepoByUserID returns a list of organizations where given user ID
// are allowed to create repos.
func GetOrgsCanCreateRepoByUserID(ctx context.Context, userID int64) ([]*Organization, error) {
	orgs := make([]*Organization, 0, 10)

	return orgs, db.GetEngine(ctx).Where(builder.In("id", builder.Select("`user`.id").From("`user`").
		Join("INNER", "`team_user`", "`team_user`.org_id = `user`.id").
		Join("INNER", "`team`", "`team`.id = `team_user`.team_id").
		Where(builder.Eq{"`team_user`.uid": userID}).
		And(enterprise_model.AllowedOrgRequestCondition(ctx, userID, "`user`.id")).
		And(builder.Eq{"`team`.authorize": perm.AccessModeOwner}.Or(builder.Eq{"`team`.can_create_org_repo": true})).
		And(builder.Neq{"`user`.visibility": structs.VisibleTypeInternal}.Or(builder.In("`user`.id", enterprise_model.MemberOrgIDsQuery(userID)))))).
		Asc("`user`.name").
		Find(&orgs)
}

// MinimalOrg represents a simple organization with only the needed columns
type MinimalOrg = Organization

// GetUserOrgsList returns all organizations the given user has access to
func GetUserOrgsList(ctx context.Context, user *user_model.User) ([]*MinimalOrg, error) {
	outputCols := []string{
		"id",
		"name",
		"full_name",
		"visibility",
		"avatar",
		"avatar_email",
		"use_custom_avatar",
	}

	selectColumns := &strings.Builder{}
	for i, col := range outputCols {
		_, _ = fmt.Fprintf(selectColumns, "`user`.%s", col)
		if i < len(outputCols)-1 {
			selectColumns.WriteString(", ")
		}
	}
	columnsStr := selectColumns.String()

	var orgs []*MinimalOrg
	if err := db.GetEngine(ctx).Select(columnsStr).
		Table("user").
		Where(builder.In("`user`.`id`", queryUserOrgIDs(user.ID, true)).And(OrgViewerCondition(ctx, user))).
		OrderBy("`user`.lower_name ASC").
		Find(&orgs); err != nil {
		return nil, err
	}

	type orgCount struct {
		OrgID     int64
		RepoCount int
	}
	var orgCounts []orgCount
	if err := db.GetEngine(ctx).
		Select("owner_id AS org_id, COUNT(DISTINCT(repository.id)) as repo_count").
		Table("repository").
		Join("INNER", "org_user", "owner_id = org_user.org_id").
		Where("org_user.uid = ?", user.ID).
		And(builder.Or(
			builder.Eq{"repository.is_private": false},
			builder.In("repository.id", builder.Select("repo_id").From("team_repo").
				InnerJoin("team_user", "team_user.team_id = team_repo.team_id").
				Where(builder.Eq{"team_user.uid": user.ID})),
			builder.In("repository.id", builder.Select("repo_id").From("collaboration").
				Where(builder.Eq{"user_id": user.ID})),
		)).
		GroupBy("owner_id").Find(&orgCounts); err != nil {
		return nil, err
	}

	orgCountMap := make(map[int64]int, len(orgCounts))
	for _, orgCount := range orgCounts {
		orgCountMap[orgCount.OrgID] = orgCount.RepoCount
	}

	for _, org := range orgs {
		org.Type = user_model.UserTypeOrganization
		org.NumRepos = orgCountMap[org.ID]
	}

	return orgs, nil
}
