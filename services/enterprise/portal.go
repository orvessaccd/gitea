// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"time"

	activities_model "gitea.dev/models/activities"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	"gitea.dev/models/perm"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

func portalEnterpriseIDs(ctx context.Context, userID int64) *builder.Builder {
	return builder.Select("enterprise_id").From("enterprise_member").
		Where(builder.Eq{"user_id": userID}).
		And(enterprise_model.AllowedEnterpriseRequestCondition(ctx, userID, "enterprise_member.enterprise_id"))
}

// CountPortalEnterprises counts the unfiltered directory visible to this viewer.
func CountPortalEnterprises(ctx context.Context, actor *user_model.User) (int64, error) {
	if user_model.DoerIsSiteAdminFullAccess(actor) {
		return db.GetEngine(ctx).Count(new(enterprise_model.Enterprise))
	}
	return db.GetEngine(ctx).In("id", portalEnterpriseIDs(ctx, actor.ID)).Count(new(enterprise_model.Enterprise))
}

func PortalEnterprises(ctx context.Context, actor *user_model.User, keyword string, page db.ListOptions) ([]*enterprise_model.Enterprise, int64, error) {
	if user_model.DoerIsSiteAdminFullAccess(actor) {
		return enterprise_model.ListAll(ctx, keyword, page.Page, page.PageSize)
	}
	sess := db.GetEngine(ctx).In("id", portalEnterpriseIDs(ctx, actor.ID))
	if keyword != "" {
		sess.And(builder.Or(db.BuildCaseInsensitiveLike("slug", keyword), db.BuildCaseInsensitiveLike("name", keyword)))
	}
	db.SetSessionPagination(sess, &page)
	var result []*enterprise_model.Enterprise
	total, err := sess.Asc("slug").FindAndCount(&result)
	return result, total, err
}

func portalOrgIDs(enterpriseID int64) *builder.Builder {
	return builder.Select("org_id").From("enterprise_org").Where(builder.Eq{"enterprise_id": enterpriseID})
}

func activeMemberCondition() builder.Cond {
	users := builder.Select("id").From("`user`").Where(builder.Eq{
		"`type`": user_model.UserTypeIndividual, "is_active": true, "prohibit_login": false,
	})
	return builder.In("user_id", users).And(builder.In("`role`", enterprise_model.RoleOwner, enterprise_model.RoleAdmin, enterprise_model.RoleSecurity, enterprise_model.RoleMember))
}

func CountActiveMembers(ctx context.Context, enterpriseID int64) (int64, error) {
	return db.GetEngine(ctx).Where("enterprise_id = ?", enterpriseID).And(activeMemberCondition()).Count(new(enterprise_model.Member))
}

func portalRepositoryCondition(ctx context.Context, actor *user_model.User) builder.Cond {
	return repo_model.SearchRepositoryCondition(repo_model.SearchRepoOptions{Actor: actor, Private: true}).
		And(repo_model.AllowedOwnerRequestCond(ctx, actor))
}

func CountPortalRepositories(ctx context.Context, actor *user_model.User, enterpriseID int64) (int64, error) {
	return db.GetEngine(ctx).Where(portalRepositoryCondition(ctx, actor)).In("owner_id", portalOrgIDs(enterpriseID)).Count(new(repo_model.Repository))
}

// PortalActivity applies the dashboard's actor privacy, repository and unit
// permissions before taking the latest five original (non-subscriber) events.
func PortalActivity(ctx context.Context, actor *user_model.User, ent *enterprise_model.Enterprise) (activities_model.ActionList, error) {
	cond, err := activities_model.ActivityQueryCondition(ctx, activities_model.GetFeedsOptions{
		Actor: actor, IncludePrivate: true,
	})
	if err != nil {
		return nil, err
	}
	repos := builder.Select("id").From("repository").Where(builder.In("owner_id", portalOrgIDs(ent.ID))).
		And(repo_model.AllowedOwnerRequestCond(ctx, actor))
	cond = cond.And(builder.In("repo_id", repos)).
		And(builder.Expr("`action`.user_id = `action`.act_user_id")).
		And(builder.NotIn("op_type", activities_model.ActionStarRepo, activities_model.ActionWatchRepo, activities_model.ActionPullRequestReadyForReview))
	var actions activities_model.ActionList
	if err := db.GetEngine(ctx).Where(cond).Desc("created_unix", "id").Limit(5).Find(&actions); err != nil || len(actions) == 0 {
		return actions, err
	}

	// The compact feed needs only repositories, actors and owners. Batch them
	// without fetching comments, issue bodies or individual commit authors.
	repoIDs := make([]int64, 0, len(actions))
	userIDs := make([]int64, 0, 2*len(actions))
	for _, action := range actions {
		repoIDs = append(repoIDs, action.RepoID)
		userIDs = append(userIDs, action.ActUserID)
	}
	repositories, err := repo_model.GetRepositoriesMapByIDs(ctx, repoIDs)
	if err != nil {
		return nil, err
	}
	for _, repo := range repositories {
		userIDs = append(userIDs, repo.OwnerID)
	}
	users, err := user_model.GetUsersMapByIDs(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	result := make(activities_model.ActionList, 0, len(actions))
	for _, action := range actions {
		repo := repositories[action.RepoID]
		if repo == nil || users[repo.OwnerID] == nil {
			continue
		}
		repo.Owner = users[repo.OwnerID]
		repo.Owner.SetEnterpriseWebPath(ent)
		action.Repo = repo
		action.ActUser = user_model.GetPossibleUserFromMap(action.ActUserID, users)
		if action.ActUser != nil {
			result = append(result, action)
		}
	}
	return result, nil
}

func portalOrganizationCondition(ctx context.Context, actor *user_model.User) builder.Cond {
	return user_model.BuildCanSeeUserCondition(actor).
		And(enterprise_model.AllowedOrgRequestCondition(ctx, actor.ID, "`user`.id")).
		And(builder.Eq{"`user`.`type`": user_model.UserTypeOrganization})
}

func PortalOrganizations(ctx context.Context, actor *user_model.User, ent *enterprise_model.Enterprise, keyword, visibility string, page db.ListOptions) (organization.OrgList, int64, error) {
	sess := db.GetEngine(ctx).Where(portalOrganizationCondition(ctx, actor)).In("`user`.id", portalOrgIDs(ent.ID))
	if keyword != "" {
		sess.And(builder.Or(db.BuildCaseInsensitiveLike("name", keyword), db.BuildCaseInsensitiveLike("full_name", keyword)))
	}
	if mode, ok := structs.OrgVisibilityMode(structs.VisibilityString(visibility)); ok {
		sess.And(builder.Eq{"visibility": mode})
	}
	db.SetSessionPagination(sess, &page)
	var result organization.OrgList
	total, err := sess.Asc("lower_name").FindAndCount(&result)
	if err != nil {
		return nil, 0, err
	}
	for _, org := range result {
		org.AsUser().SetEnterpriseWebPath(ent)
	}
	return result, total, nil
}

func PortalRepositories(ctx context.Context, actor *user_model.User, ent *enterprise_model.Enterprise, opts repo_model.SearchRepoOptions) (repo_model.RepositoryList, int64, error) {
	opts.Actor, opts.Private = actor, true
	cond := repo_model.SearchRepositoryCondition(opts).And(builder.In("owner_id", portalOrgIDs(ent.ID)))
	repos, total, err := repo_model.SearchRepositoryByCondition(ctx, opts, cond, true)
	if err != nil {
		return nil, 0, err
	}
	for _, repo := range repos {
		if repo.Owner != nil {
			repo.Owner.SetEnterpriseWebPath(ent)
		}
	}
	return repos, total, nil
}

type PortalNotices struct {
	DeniedRequests, ExpiringInvites, ExpiringGrants int64
}

// GetPortalNotices limits the overview to actionable counts. Repository grants
// use the same visibility check as the external collaborators tab.
func GetPortalNotices(ctx context.Context, actor *user_model.User, enterpriseID int64) (*PortalNotices, error) {
	role, err := enterprise_model.GetRole(ctx, enterpriseID, actor.ID)
	if err != nil {
		return nil, err
	}
	admin := user_model.DoerIsSiteAdminFullAccess(actor)
	if !admin && (!enterprise_model.CanSecure(role) || !enterprise_model.AllowEnterpriseRequest(ctx, enterpriseID, actor.ID)) {
		return nil, util.ErrPermissionDenied
	}
	notices := &PortalNotices{}
	now := timeutil.TimeStampNow()
	notices.DeniedRequests, err = db.GetEngine(ctx).
		Where("enterprise_id = ? AND result = ? AND created_unix >= ?", enterpriseID, "denied", now.AddDuration(-24*time.Hour)).
		Count(new(enterprise_model.Audit))
	if err != nil || (!admin && !enterprise_model.CanManage(role)) {
		return notices, err
	}
	expiring := builder.Eq{"enterprise_id": enterpriseID}.
		And(builder.Gt{"expires_unix": now}).
		And(builder.Lte{"expires_unix": now.AddDuration(7 * 24 * time.Hour)})
	notices.ExpiringInvites, err = db.GetEngine(ctx).Where(expiring).Count(new(enterprise_model.Invite))
	if err != nil {
		return nil, err
	}
	visible := builder.Select("id").From("repository").Where(builder.In("owner_id", portalOrgIDs(enterpriseID))).
		And(repo_model.SearchRepositoryCondition(repo_model.SearchRepoOptions{Actor: actor, Private: true}))
	notices.ExpiringGrants, err = db.GetEngine(ctx).Where(expiring).And("team_id = 0").In("repo_id", visible).
		Count(new(enterprise_model.Grant))
	return notices, err
}

func transferManagerIDs(ctx context.Context, actor *user_model.User, departing bool) *builder.Builder {
	managed := builder.Select("enterprise_id").From("enterprise_member").
		Where(builder.Eq{"user_id": actor.ID}).
		And(builder.In("`role`", enterprise_model.RoleOwner, enterprise_model.RoleAdmin)).
		And(enterprise_model.AllowedEnterpriseRequestCondition(ctx, actor.ID, "enterprise_member.enterprise_id"))
	if departing {
		blocked := builder.Select("enterprise_id").From("enterprise_security_policy").Where(builder.Eq{"block_org_departure": true})
		managed.And(builder.Eq{"`role`": enterprise_model.RoleOwner}.Or(builder.NotIn("enterprise_id", blocked)))
	}
	return managed
}

func transferOwnedOrgs(uid int64) *builder.Builder {
	return builder.Select("team_user.org_id").From("team_user").
		InnerJoin("team", "team.id = team_user.team_id AND team.org_id = team_user.org_id").
		Where(builder.Eq{"team_user.uid": uid, "team.authorize": perm.AccessModeOwner})
}

type TransferSourceOption struct {
	Name, FullName, EnterpriseName string
}

// Restrict suggestions to visible organizations the actor can move. A name
// entered manually still goes through TransferSource and the locked write.
func TransferSources(ctx context.Context, actor *user_model.User, fromID, toID int64, detach bool, page db.ListOptions) ([]TransferSourceOption, int64, error) {
	cond := user_model.BuildCanSeeUserCondition(actor).
		And(enterprise_model.AllowedOrgRequestCondition(ctx, actor.ID, "`user`.id")).
		And(builder.Eq{"`user`.`type`": user_model.UserTypeOrganization})
	independent := builder.IsNull{"enterprise_org.org_id"}
	if !user_model.DoerIsSiteAdminFullAccess(actor) {
		cond = cond.And(builder.Or(
			builder.In("enterprise_org.enterprise_id", transferManagerIDs(ctx, actor, true)),
			independent.And(builder.In("`user`.id", transferOwnedOrgs(actor.ID))),
		))
	}
	if fromID > 0 {
		cond = cond.And(builder.Eq{"enterprise_org.enterprise_id": fromID})
	}
	if toID > 0 {
		cond = cond.And(independent.Or(builder.Neq{"enterprise_org.enterprise_id": toID}))
	}
	if detach {
		cond = cond.And(builder.NotNull{"enterprise_org.org_id"})
	}
	var entries []TransferSourceOption
	sess := db.GetEngine(ctx).Table("`user`").
		Join("LEFT", "enterprise_org", "enterprise_org.org_id = `user`.id").
		Join("LEFT", "enterprise", "enterprise.id = enterprise_org.enterprise_id").
		Where(cond).And(independent.Or(builder.Eq{"enterprise.suspended": false})).
		Select("`user`.name, `user`.full_name, COALESCE(enterprise.name, '') AS enterprise_name").
		Asc("`user`.lower_name")
	db.SetSessionPagination(sess, &page)
	total, err := sess.FindAndCount(&entries)
	return entries, total, err
}

// Exclude ineligible destinations before pagination so eligible enterprises
// remain selectable even when a whole page of earlier names is suspended.
func TransferTargets(ctx context.Context, actor *user_model.User, fromID int64, page db.ListOptions) ([]*enterprise_model.Enterprise, int64, error) {
	sess := db.GetEngine(ctx).Where(builder.Eq{"suspended": false}).And(builder.Neq{"id": fromID})
	if !user_model.DoerIsSiteAdminFullAccess(actor) {
		sess.In("id", portalEnterpriseIDs(ctx, actor.ID))
	}
	db.SetSessionPagination(sess, &page)
	var entries []*enterprise_model.Enterprise
	total, err := sess.Cols("id", "name", "slug").Asc("slug").FindAndCount(&entries)
	return entries, total, err
}

func portalTransferCondition(ctx context.Context, actor *user_model.User, side string) builder.Cond {
	if user_model.DoerIsSiteAdminFullAccess(actor) {
		return builder.NewCond()
	}
	return builder.Or(
		builder.In(side, transferManagerIDs(ctx, actor, false)),
		builder.Eq{side: 0}.And(builder.In("org_id", transferOwnedOrgs(actor.ID))).
			And(enterprise_model.AllowedOrgRequestCondition(ctx, actor.ID, "enterprise_transfer.org_id")),
	)
}

func portalTransferAccess(ctx context.Context, actor *user_model.User) builder.Cond {
	return builder.Or(portalTransferCondition(ctx, actor, "from_id"), portalTransferCondition(ctx, actor, "to_id"))
}

func CountPortalTransfers(ctx context.Context, actor *user_model.User, enterpriseID int64) (int64, error) {
	cond := portalTransferAccess(ctx, actor).And(builder.Eq{"status": enterprise_model.TransferPending})
	if enterpriseID > 0 {
		cond = cond.And(builder.Or(builder.Eq{"to_id": enterpriseID}, builder.Eq{"from_id": enterpriseID}))
	}
	return db.GetEngine(ctx).Where(cond).Count(new(enterprise_model.Transfer))
}

type TransferScope struct {
	OrgID, EnterpriseID int64
}

func (s TransferScope) Includes(t *enterprise_model.Transfer) bool {
	return (s.OrgID == 0 || t.OrgID == s.OrgID) &&
		(s.EnterpriseID == 0 || t.FromID == s.EnterpriseID || t.ToID == s.EnterpriseID)
}

func PortalTransfers(ctx context.Context, actor *user_model.User, history bool, page db.ListOptions, filter ...TransferScope) ([]*enterprise_model.Transfer, int64, error) {
	cond := portalTransferAccess(ctx, actor)
	scope := util.OptionalArg(filter)
	if scope.OrgID != 0 {
		cond = cond.And(builder.Eq{"org_id": scope.OrgID})
	}
	if scope.EnterpriseID != 0 {
		cond = cond.And(builder.Or(builder.Eq{"from_id": scope.EnterpriseID}, builder.Eq{"to_id": scope.EnterpriseID}))
	}
	if history {
		cond = cond.And(builder.Neq{"status": enterprise_model.TransferPending})
	} else {
		cond = cond.And(builder.Eq{"status": enterprise_model.TransferPending})
	}
	sess := db.GetEngine(ctx).Where(cond).Desc("id")
	db.SetSessionPagination(sess, &page)
	var transfers []*enterprise_model.Transfer
	total, err := sess.FindAndCount(&transfers)
	return transfers, total, err
}

type PortalTransfer struct {
	*enterprise_model.Transfer
	CanRequest bool
	CanDecide  bool
}

// PendingPortalTransfer directs either authorized party to an existing request.
func PendingPortalTransfer(ctx context.Context, actor *user_model.User, orgID, toID int64) (*enterprise_model.Transfer, error) {
	cond := portalTransferAccess(ctx, actor).And(builder.Eq{
		"org_id": orgID, "to_id": toID, "status": enterprise_model.TransferPending,
	})
	transfer, ok, err := db.Get[enterprise_model.Transfer](ctx, cond)
	if !ok {
		return nil, err
	}
	return transfer, err
}

func GetPortalTransfer(ctx context.Context, actor *user_model.User, id int64) (*PortalTransfer, error) {
	transfer, err := enterprise_model.GetTransfer(ctx, id)
	if err != nil {
		return nil, err
	}
	t := &PortalTransfer{Transfer: transfer}
	t.CanRequest, err = db.Exist[enterprise_model.Transfer](ctx, portalTransferCondition(ctx, actor, "from_id").And(builder.Eq{"id": id}))
	if err != nil {
		return nil, err
	}
	t.CanDecide, err = db.Exist[enterprise_model.Transfer](ctx, portalTransferCondition(ctx, actor, "to_id").And(builder.Eq{"id": id}))
	if err != nil {
		return nil, err
	}
	if !t.CanDecide && !t.CanRequest {
		return nil, util.ErrNotExist
	}
	return t, nil
}

type PortalTransferParties struct {
	OrgNames, Slugs, Names map[int64]string
	suspended              map[int64]bool
}

func (p *PortalTransferParties) Suspended(t *enterprise_model.Transfer) bool {
	return p.suspended[t.FromID] || p.suspended[t.ToID]
}

// Load names and suspension flags together for all authorized transfers.
func PortalTransferNames(ctx context.Context, transfers []*enterprise_model.Transfer) (*PortalTransferParties, error) {
	parties := &PortalTransferParties{
		OrgNames: make(map[int64]string), Slugs: make(map[int64]string), Names: make(map[int64]string), suspended: make(map[int64]bool),
	}
	if len(transfers) == 0 {
		return parties, nil
	}
	orgIDs := make([]int64, 0, len(transfers))
	enterpriseIDs := make([]int64, 0, 2*len(transfers))
	for _, t := range transfers {
		orgIDs = append(orgIDs, t.OrgID)
		enterpriseIDs = append(enterpriseIDs, t.FromID, t.ToID)
	}
	var orgs []*organization.Organization
	if err := db.GetEngine(ctx).In("id", orgIDs).Cols("id", "name").Find(&orgs); err != nil {
		return nil, err
	}
	for _, org := range orgs {
		parties.OrgNames[org.ID] = org.Name
	}
	var enterprises []*enterprise_model.Enterprise
	if err := db.GetEngine(ctx).In("id", enterpriseIDs).Cols("id", "slug", "name", "suspended").Find(&enterprises); err != nil {
		return nil, err
	}
	for _, e := range enterprises {
		parties.Slugs[e.ID] = e.Slug
		parties.Names[e.ID] = e.Name
		parties.suspended[e.ID] = e.Suspended
	}
	return parties, nil
}
