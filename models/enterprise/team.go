// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"

	"gitea.dev/models/db"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

type Team struct {
	ID           int64  `xorm:"pk autoincr"`
	EnterpriseID int64  `xorm:"UNIQUE(team_name) NOT NULL"`
	Name         string `xorm:"VARCHAR(80) NOT NULL"`
	LowerName    string `xorm:"VARCHAR(80) UNIQUE(team_name) NOT NULL"`
	Description  string
	CreatedUnix  timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix  timeutil.TimeStamp `xorm:"updated"`
}

func (Team) TableName() string { return "enterprise_team" }

type TeamUser struct {
	ID           int64 `xorm:"pk autoincr"`
	EnterpriseID int64 `xorm:"INDEX NOT NULL"`
	TeamID       int64 `xorm:"UNIQUE(team_user) NOT NULL"`
	UserID       int64 `xorm:"INDEX UNIQUE(team_user) NOT NULL"`
}

func (TeamUser) TableName() string { return "enterprise_team_user" }

func init() {
	db.RegisterModel(new(Team))
	db.RegisterModel(new(TeamUser))
}

func GetTeam(ctx context.Context, enterpriseID, teamID int64) (*Team, error) {
	team, ok, err := db.Get[Team](ctx, builder.Eq{"enterprise_id": enterpriseID, "id": teamID})
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, util.ErrNotExist
	}
	return team, nil
}

func SearchTeams(ctx context.Context, enterpriseID int64, keyword string, opts db.ListOptions, memberIDs ...int64) ([]*Team, int64, error) {
	var teams []*Team
	sess := db.GetEngine(ctx).Where("enterprise_id = ?", enterpriseID).Asc("lower_name", "id")
	if memberID := util.OptionalArg(memberIDs); memberID > 0 {
		sess.In("id", builder.Select("team_id").From("enterprise_team_user").
			Where(builder.Eq{"enterprise_id": enterpriseID, "user_id": memberID}))
	}
	if keyword != "" {
		sess.And(builder.Or(db.BuildCaseInsensitiveLike("lower_name", keyword), db.BuildCaseInsensitiveLike("description", keyword)))
	}
	db.SetSessionPagination(sess, &opts)
	count, err := sess.FindAndCount(&teams)
	return teams, count, err
}

type MemberTeams struct {
	Teams []*Team
	Total int64
}

// Longer memberships open in the paginated team directory. Don't load the
// full roster of teams for every member on the current page.
func MemberTeamSummaries(ctx context.Context, enterpriseID int64, userIDs []int64) (map[int64]MemberTeams, error) {
	summaries := make(map[int64]MemberTeams, len(userIDs))
	if len(userIDs) == 0 {
		return summaries, nil
	}
	var counts []struct {
		UserID int64
		Total  int64
	}
	if err := db.GetEngine(ctx).Table("enterprise_team_user").Select("user_id, COUNT(*) AS total").
		Where("enterprise_id = ?", enterpriseID).In("user_id", userIDs).GroupBy("user_id").Find(&counts); err != nil {
		return nil, err
	}
	var inline []int64
	for _, row := range counts {
		if row.Total <= 3 {
			inline = append(inline, row.UserID)
		}
		summaries[row.UserID] = MemberTeams{Total: row.Total}
	}
	teams, err := TeamsByMember(ctx, enterpriseID, inline)
	if err != nil {
		return nil, err
	}
	for userID, items := range teams {
		summaries[userID] = MemberTeams{Teams: items, Total: int64(len(items))}
	}
	return summaries, nil
}

func TeamsByMember(ctx context.Context, enterpriseID int64, userIDs []int64) (map[int64][]*Team, error) {
	result := make(map[int64][]*Team)
	if len(userIDs) == 0 {
		return result, nil
	}
	type teamRow struct {
		Team   `xorm:"extends"`
		UserID int64
	}
	var rows []*teamRow
	err := db.GetEngine(ctx).Table("enterprise_team").Select("enterprise_team.*, enterprise_team_user.user_id").
		Join("INNER", "enterprise_team_user", "enterprise_team_user.team_id = enterprise_team.id AND enterprise_team_user.enterprise_id = enterprise_team.enterprise_id").
		Where("enterprise_team.enterprise_id = ?", enterpriseID).
		In("enterprise_team_user.user_id", userIDs).Asc("enterprise_team.lower_name").Find(&rows)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.UserID] = append(result[row.UserID], &row.Team)
	}
	return result, nil
}

func TeamMemberCounts(ctx context.Context, enterpriseID int64, teamIDs []int64) (map[int64]int64, error) {
	result := make(map[int64]int64, len(teamIDs))
	if len(teamIDs) == 0 {
		return result, nil
	}
	var rows []struct {
		TeamID int64
		Total  int64
	}
	err := db.GetEngine(ctx).Table("enterprise_team_user").Select("team_id, COUNT(*) AS total").
		Where("enterprise_id = ?", enterpriseID).In("team_id", teamIDs).GroupBy("team_id").Find(&rows)
	for _, row := range rows {
		result[row.TeamID] = row.Total
	}
	return result, err
}
