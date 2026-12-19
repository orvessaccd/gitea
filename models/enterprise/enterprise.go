// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

type Enterprise struct {
	ID                int64  `xorm:"pk autoincr"`
	Slug              string `xorm:"VARCHAR(40) UNIQUE NOT NULL"`
	Name              string `xorm:"VARCHAR(100) NOT NULL"`
	Description       string `xorm:"TEXT"`
	AvatarURL         string `xorm:"VARCHAR(2048)"`
	Website           string `xorm:"VARCHAR(2048)"`
	ContactEmail      string
	NotificationEmail string
	BrandColor        string             `xorm:"VARCHAR(7)"`
	DefaultVisibility string             `xorm:"VARCHAR(16)"`
	TimeZone          string             `xorm:"VARCHAR(64)"`
	CreatorID         int64              `xorm:"INDEX NOT NULL"`
	Suspended         bool               `xorm:"NOT NULL DEFAULT false"`
	Revision          int64              `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix       timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix       timeutil.TimeStamp `xorm:"updated"`
}

func (e *Enterprise) Link() string {
	return setting.AppSubURL + WebPrefix() + "/" + e.Slug
}

type SiteConfig struct {
	ID                int64 `xorm:"pk"`
	AllowUserCreation bool
	MaxPerUser        int64
	DefaultTemplate   string
}

func (SiteConfig) TableName() string { return "enterprise_site_config" }

type Org struct {
	OrgID        int64              `xorm:"pk"`
	EnterpriseID int64              `xorm:"INDEX NOT NULL"`
	CreatedUnix  timeutil.TimeStamp `xorm:"created"`
}

func (Org) TableName() string { return "enterprise_org" }

type Member struct {
	ID           int64              `xorm:"pk autoincr"`
	EnterpriseID int64              `xorm:"UNIQUE(enterprise_user) NOT NULL"`
	UserID       int64              `xorm:"INDEX UNIQUE(enterprise_user) NOT NULL"`
	Role         string             `xorm:"VARCHAR(16) NOT NULL"`
	CreatedUnix  timeutil.TimeStamp `xorm:"created"`
}

func (Member) TableName() string { return "enterprise_member" }

const (
	RoleOwner    = "owner"
	RoleAdmin    = "admin"
	RoleSecurity = "security"
	RoleMember   = "member"
)

func CanManage(role string) bool {
	return role == RoleOwner || role == RoleAdmin
}

func CanSecure(role string) bool {
	return CanManage(role) || role == RoleSecurity
}

func ValidRole(role string) bool {
	return CanSecure(role) || role == RoleMember
}

func init() {
	db.RegisterModel(new(Enterprise))
	db.RegisterModel(new(SiteConfig))
	db.RegisterModel(new(Org))
	db.RegisterModel(new(Member))
}

func GetSiteConfig(ctx context.Context) (*SiteConfig, error) {
	config, ok, err := db.GetByID[SiteConfig](ctx, 1)
	if err != nil {
		return nil, err
	}
	if !ok {
		config = &SiteConfig{ID: 1, MaxPerUser: -1}
	}
	return config, nil
}

func get(ctx context.Context, cond builder.Cond) (*Enterprise, error) {
	e, ok, err := db.Get[Enterprise](ctx, cond)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, util.ErrNotExist
	}
	return e, nil
}

func GetByID(ctx context.Context, id int64) (*Enterprise, error) {
	return get(ctx, builder.Eq{"id": id})
}

func GetBySlug(ctx context.Context, slug string) (*Enterprise, error) {
	return get(ctx, builder.Eq{"slug": strings.ToLower(slug)})
}

func GetByOrgID(ctx context.Context, orgID int64) (*Enterprise, error) {
	return get(ctx, builder.In("id", builder.Select("enterprise_id").From("enterprise_org").Where(builder.Eq{"org_id": orgID})))
}

// Lock serializes membership and ownership changes on every supported database.
// Call inside the transaction that performs the change.
func Lock(ctx context.Context, enterpriseID int64) (*Enterprise, error) {
	n, err := db.GetEngine(ctx).ID(enterpriseID).NoAutoTime().Incr("revision").Update(new(Enterprise))
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, util.ErrNotExist
	}
	return GetByID(ctx, enterpriseID)
}

func ListAll(ctx context.Context, keyword string, page, pageSize int) ([]*Enterprise, int64, error) {
	return ListAllWithStatus(ctx, keyword, optional.None[bool](), page, pageSize)
}

func ListAllWithStatus(ctx context.Context, keyword string, suspended optional.Option[bool], page, pageSize int) ([]*Enterprise, int64, error) {
	var results []*Enterprise
	sess := db.GetEngine(ctx).Asc("slug")
	if keyword = strings.TrimSpace(keyword); keyword != "" {
		sess.Where(builder.Or(db.BuildCaseInsensitiveLike("slug", keyword), db.BuildCaseInsensitiveLike("name", keyword)))
	}
	if suspended.Has() {
		sess.And(builder.Eq{"suspended": suspended.Value()})
	}
	if pageSize > 0 {
		db.SetSessionPagination(sess, &db.ListOptions{Page: page, PageSize: pageSize})
	}
	count, err := sess.FindAndCount(&results)
	return results, count, err
}

func ListForUser(ctx context.Context, userID int64) ([]*Enterprise, error) {
	var results []*Enterprise
	allowed := AllowedEnterpriseRequestCondition(ctx, userID, "id")
	err := db.GetEngine(ctx).In("id", builder.Select("enterprise_id").From("enterprise_member").Where(builder.Eq{"user_id": userID})).
		And(allowed).
		Asc("slug").Find(&results)
	return results, err
}

func ListOrgIDs(ctx context.Context, enterpriseID int64) ([]int64, error) {
	var ids []int64
	err := db.GetEngine(ctx).Table(new(Org)).Where("enterprise_id = ?", enterpriseID).
		Cols("org_id").Asc("org_id").Find(&ids)
	return ids, err
}

func ListMembers(ctx context.Context, enterpriseID int64) ([]*Member, error) {
	var members []*Member
	err := db.GetEngine(ctx).Where("enterprise_id = ?", enterpriseID).Asc("id").Find(&members)
	return members, err
}

func CountMembers(ctx context.Context, enterpriseID int64) (int64, error) {
	return db.GetEngine(ctx).Where("enterprise_id = ?", enterpriseID).Count(new(Member))
}

func GetRole(ctx context.Context, enterpriseID, userID int64) (string, error) {
	member, ok, err := db.Get[Member](ctx, builder.Eq{"enterprise_id": enterpriseID, "user_id": userID})
	if err != nil || !ok {
		return "", err
	}
	return member.Role, nil
}

func IsMember(ctx context.Context, enterpriseID, userID int64) (bool, error) {
	return db.Exist[Member](ctx, builder.Eq{"enterprise_id": enterpriseID, "user_id": userID})
}

func MemberOrgIDsQuery(userID int64) *builder.Builder {
	return builder.Select("org_id").From("enterprise_org").
		Where(builder.In("enterprise_id", builder.Select("enterprise_id").From("enterprise_member").Where(builder.Eq{"user_id": userID})))
}

func IsOrgEnterpriseMember(ctx context.Context, orgID, userID int64) (bool, error) {
	if orgID <= 0 || userID <= 0 {
		return false, nil
	}
	return db.Exist[Org](ctx, builder.Eq{"org_id": orgID}.And(
		builder.In("enterprise_id", builder.Select("enterprise_id").From("enterprise_member").Where(builder.Eq{"user_id": userID}))))
}

func CanDeleteAccount(ctx context.Context, userID int64) (bool, error) {
	member, err := db.Exist[Member](ctx, builder.Eq{"user_id": userID})
	if err != nil || member {
		return false, err
	}
	org, err := db.Exist[Org](ctx, builder.Eq{"org_id": userID})
	if err != nil || org {
		return false, err
	}
	pending, err := db.Exist[Transfer](ctx, builder.Eq{"org_id": userID, "status": TransferPending})
	return !pending, err
}

// LockAccount serializes enrollment with disabling or deleting the account.
func LockAccount(ctx context.Context, id int64) error {
	if id <= 0 {
		return util.ErrInvalidArgument
	}
	_, err := db.Exec(ctx, "UPDATE `user` SET num_repos = num_repos WHERE id = ?", id)
	return err
}

func CheckAccountDeletion(ctx context.Context, id int64) error {
	ok, err := CanDeleteAccount(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.account_delete")
	}
	return nil
}

func CheckAccountDeactivation(ctx context.Context, id int64) error {
	owns, err := db.Exist[Member](ctx, builder.Eq{"user_id": id, "role": RoleOwner})
	if err != nil {
		return err
	}
	if owns {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.account_disable")
	}
	return nil
}
