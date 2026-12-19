// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/models/perm"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

// Grant is independent of repository collaborators and organization teams.
// Exactly one of TeamID (enterprise team) or UserID (external collaborator) is set.
type Grant struct {
	ID           int64 `xorm:"pk autoincr"`
	EnterpriseID int64 `xorm:"INDEX UNIQUE(target) NOT NULL"`
	OrgID        int64 `xorm:"INDEX NOT NULL"`
	RepoID       int64 `xorm:"INDEX UNIQUE(target) NOT NULL"`
	TeamID       int64 `xorm:"INDEX UNIQUE(target) NOT NULL"`
	UserID       int64 `xorm:"INDEX UNIQUE(target) NOT NULL"`
	GrantedBy    int64
	AccessMode   perm.AccessMode
	ExpiresUnix  timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix  timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix  timeutil.TimeStamp `xorm:"updated"`
}

func (Grant) TableName() string { return "enterprise_grant" }

func init() {
	db.RegisterModel(new(Grant))
}

func (g *Grant) Expired() bool {
	return g.ExpiresUnix != 0 && g.ExpiresUnix <= timeutil.TimeStampNow()
}

// Check membership and current ownership on every read, including repository lists.
func effectiveGrants(userID int64, column string) *builder.Builder {
	teams := builder.Select("enterprise_team_user.team_id").From("enterprise_team_user").
		InnerJoin("enterprise_member", "enterprise_member.enterprise_id = enterprise_team_user.enterprise_id AND enterprise_member.user_id = enterprise_team_user.user_id").
		InnerJoin("enterprise_team", "enterprise_team.id = enterprise_team_user.team_id AND enterprise_team.enterprise_id = enterprise_team_user.enterprise_id").
		Where(builder.Eq{"enterprise_team_user.user_id": userID}).
		And(builder.Expr("enterprise_team_user.enterprise_id = enterprise_grant.enterprise_id"))
	teamAccess := builder.And(
		builder.Eq{"enterprise_grant.user_id": 0},
		builder.Gt{"enterprise_grant.team_id": 0},
		builder.In("enterprise_grant.team_id", teams),
	)
	externalAccess := builder.And(
		builder.Eq{"enterprise_grant.team_id": 0, "enterprise_grant.user_id": userID},
		builder.Gt{"enterprise_grant.user_id": 0},
		builder.NotIn("enterprise_grant.enterprise_id", builder.Select("enterprise_id").From("enterprise_security_policy").
			Where(builder.Eq{"block_external_collaborators": true})),
	)
	return builder.Select("enterprise_grant."+column).From("enterprise_grant").
		InnerJoin("repository", "repository.id = enterprise_grant.repo_id AND repository.owner_id = enterprise_grant.org_id").
		InnerJoin("enterprise_org", "enterprise_org.org_id = enterprise_grant.org_id AND enterprise_org.enterprise_id = enterprise_grant.enterprise_id").
		Where(builder.In("enterprise_grant.access_mode", int(perm.AccessModeRead), int(perm.AccessModeWrite))).
		And(builder.Exists(builder.Select("1").From("`user`").Where(builder.Eq{"id": userID, "is_active": true, "prohibit_login": false}))).
		And(builder.NotIn("enterprise_grant.org_id", builder.Select("blocker_id").From("user_blocking").Where(builder.Eq{"blockee_id": userID}))).
		And(builder.NotIn("enterprise_grant.org_id", builder.Select("blockee_id").From("user_blocking").Where(builder.Eq{"blocker_id": userID}))).
		And(builder.Or(builder.Eq{"enterprise_grant.expires_unix": 0}, builder.Gt{"enterprise_grant.expires_unix": timeutil.TimeStampNow()})).
		And(builder.Or(teamAccess, externalAccess))
}

func GrantedRepoIDsQuery(userID int64) *builder.Builder {
	return effectiveGrants(userID, "repo_id")
}

func RepoGrantMode(ctx context.Context, repoID, ownerID, userID int64) (perm.AccessMode, error) {
	if repoID <= 0 || ownerID <= 0 || userID <= 0 {
		return perm.AccessModeNone, nil
	}
	ids := effectiveGrants(userID, "id").And(builder.Eq{"enterprise_grant.repo_id": repoID, "enterprise_grant.org_id": ownerID})
	var grant Grant
	_, err := db.GetEngine(ctx).In("id", ids).Desc("access_mode").Get(&grant)
	return grant.AccessMode, err
}

func UpsertGrant(ctx context.Context, grant *Grant) error {
	if grant.UserID < 0 || grant.TeamID < 0 || (grant.TeamID == 0) == (grant.UserID == 0) ||
		(grant.AccessMode != perm.AccessModeRead && grant.AccessMode != perm.AccessModeWrite) {
		return util.ErrInvalidArgument
	}
	original, ok, err := db.Get[Grant](ctx, builder.Eq{
		"enterprise_id": grant.EnterpriseID, "repo_id": grant.RepoID,
		"team_id": grant.TeamID, "user_id": grant.UserID,
	})
	if err != nil {
		return err
	}
	if !ok {
		return db.Insert(ctx, grant)
	}
	grant.ID = original.ID
	_, err = db.GetEngine(ctx).ID(grant.ID).Cols("org_id", "granted_by", "access_mode", "expires_unix").Update(grant)
	return err
}

func ListGrants(ctx context.Context, enterpriseID, teamID int64, visibleRepos *builder.Builder, opts db.ListOptions, filters ...AccessFilter) ([]*Grant, int64, error) {
	var grants []*Grant
	sess := db.GetEngine(ctx).Where("enterprise_id = ? AND team_id = ?", enterpriseID, teamID).
		In("repo_id", visibleRepos).Desc("id")
	filter := util.OptionalArg(filters)
	if q := filter.Keyword; q != "" {
		match := builder.Or(db.BuildCaseInsensitiveLike("owner_name", q), db.BuildCaseInsensitiveLike("lower_name", q))
		if owner, name, ok := strings.Cut(q, "/"); ok {
			match = builder.And(db.BuildCaseInsensitiveLike("owner_name", owner), db.BuildCaseInsensitiveLike("lower_name", name))
		}
		cond := builder.In("repo_id", builder.Select("id").From("repository").Where(match))
		if teamID == 0 {
			cond = cond.Or(builder.In("user_id", matchingUserIDs(q)))
		}
		sess.And(cond)
	}
	switch filter.Status {
	case "expiring":
		sess.And("expires_unix > ?", timeutil.TimeStampNow())
	case "permanent":
		sess.And("expires_unix = 0")
	case "expired":
		sess.And("expires_unix > 0 AND expires_unix <= ?", timeutil.TimeStampNow())
	}
	db.SetSessionPagination(sess, &opts)
	count, err := sess.FindAndCount(&grants)
	return grants, count, err
}

func RemoveRepositoryGrants(ctx context.Context, repoID int64) error {
	_, err := db.GetEngine(ctx).Where("repo_id = ?", repoID).Delete(new(Grant))
	return err
}
