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

// Invite is a nomination until an authorized manager approves it.
type Invite struct {
	ID           int64              `xorm:"pk autoincr"`
	EnterpriseID int64              `xorm:"UNIQUE(invitee) NOT NULL"`
	UserID       int64              `xorm:"INDEX UNIQUE(invitee) NOT NULL"`
	InvitedBy    int64              `xorm:"NOT NULL"`
	ApprovedBy   int64              `xorm:"NOT NULL DEFAULT 0"`
	Role         string             `xorm:"VARCHAR(16) NOT NULL"`
	CreatedUnix  timeutil.TimeStamp `xorm:"created"`
	ExpiresUnix  timeutil.TimeStamp `xorm:"NOT NULL"`
}

func (Invite) TableName() string { return "enterprise_invite" }

func init() {
	db.RegisterModel(new(Invite))
}

func GetInvitation(ctx context.Context, id int64) (*Invite, error) {
	invite, ok, err := db.Get[Invite](ctx, builder.Eq{"id": id}.And(builder.Gt{"expires_unix": timeutil.TimeStampNow()}))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, util.ErrNotExist
	}
	return invite, nil
}

func pendingInvitations(userID int64) builder.Cond {
	return builder.And(
		builder.Eq{"user_id": userID},
		builder.Gt{"approved_by": 0, "expires_unix": timeutil.TimeStampNow()},
		builder.In("enterprise_id", builder.Select("id").From("enterprise").Where(builder.Eq{"suspended": false})),
		builder.NotIn("enterprise_id", builder.Select("enterprise_id").From("enterprise_member").Where(builder.Eq{"user_id": userID})),
	)
}

func CountPendingInvitations(ctx context.Context, userID int64) (int64, error) {
	return db.GetEngine(ctx).Where(pendingInvitations(userID)).Count(new(Invite))
}

func ListPendingInvitations(ctx context.Context, userID int64, opts db.ListOptions) ([]*Invite, int64, error) {
	return listInvitations(ctx, pendingInvitations(userID), opts)
}

type AccessFilter struct {
	Keyword string
	Status  string
}

func matchingUserIDs(keyword string) *builder.Builder {
	return builder.Select("id").From("`user`").Where(builder.Or(
		db.BuildCaseInsensitiveLike("lower_name", keyword), db.BuildCaseInsensitiveLike("full_name", keyword)))
}

func ListEnterpriseInvitations(ctx context.Context, enterpriseID int64, opts db.ListOptions, filters ...AccessFilter) ([]*Invite, int64, error) {
	filter := util.OptionalArg(filters)
	cond := builder.Eq{"enterprise_id": enterpriseID}.And(builder.Gt{"expires_unix": timeutil.TimeStampNow()})
	if filter.Keyword != "" {
		cond = cond.And(builder.In("user_id", matchingUserIDs(filter.Keyword)))
	}
	switch filter.Status {
	case "approval":
		cond = cond.And(builder.Eq{"approved_by": 0})
	case "sent":
		cond = cond.And(builder.Gt{"approved_by": 0})
	}
	return listInvitations(ctx, cond, opts)
}

func listInvitations(ctx context.Context, cond builder.Cond, opts db.ListOptions) ([]*Invite, int64, error) {
	var invitations []*Invite
	sess := db.GetEngine(ctx).Where(cond).Asc("approved_by").Desc("id")
	db.SetSessionPagination(sess, &opts)
	count, err := sess.FindAndCount(&invitations)
	return invitations, count, err
}

func SearchMembers(ctx context.Context, enterpriseID, teamID int64, keyword string, opts db.ListOptions, roles ...string) ([]*Member, int64, error) {
	var members []*Member
	sess := db.GetEngine(ctx).Where("enterprise_id = ?", enterpriseID).Asc("id")
	if teamID > 0 {
		sess.In("user_id", builder.Select("user_id").From("enterprise_team_user").Where(builder.Eq{"team_id": teamID, "enterprise_id": enterpriseID}))
	}
	if keyword != "" {
		sess.In("user_id", matchingUserIDs(keyword))
	}
	if role := util.OptionalArg(roles); ValidRole(role) {
		sess.And(builder.Eq{"`role`": role})
	}
	db.SetSessionPagination(sess, &opts)
	count, err := sess.FindAndCount(&members)
	return members, count, err
}
