// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	user_model "gitea.dev/models/user"

	"xorm.io/builder"
)

type DirectoryEntry struct {
	*enterprise_model.Enterprise
	Role                             string
	CanManage                        bool
	OrgCount, RepoCount, MemberCount int64
}

// PortalDirectory batches the counts for one page with the same scope as each destination.
func PortalDirectory(ctx context.Context, actor *user_model.User, entries []*enterprise_model.Enterprise) ([]*DirectoryEntry, error) {
	rows := make([]*DirectoryEntry, 0, len(entries))
	if len(entries) == 0 {
		return rows, nil
	}
	ids := make([]int64, 0, len(entries))
	byID := make(map[int64]*DirectoryEntry, len(entries))
	admin := user_model.DoerIsSiteAdminFullAccess(actor)
	for _, ent := range entries {
		row := &DirectoryEntry{Enterprise: ent, CanManage: admin}
		ids = append(ids, ent.ID)
		rows = append(rows, row)
		byID[ent.ID] = row
	}

	var membership []enterprise_model.Member
	if err := db.GetEngine(ctx).Cols("enterprise_id", "role").In("enterprise_id", ids).
		Where("user_id = ?", actor.ID).Find(&membership); err != nil {
		return nil, err
	}
	for _, m := range membership {
		if enterprise_model.ValidRole(m.Role) {
			row := byID[m.EnterpriseID]
			row.Role = m.Role
			row.CanManage = admin || enterprise_model.CanManage(m.Role)
		}
	}

	type count struct {
		EnterpriseID int64
		Total        int64
	}
	var orgs, repos, members []count
	visibleOrgs := builder.Select("id").From("`user`").Where(portalOrganizationCondition(ctx, actor))
	if err := db.GetEngine(ctx).Table("enterprise_org").Select("enterprise_id, COUNT(*) AS total").
		In("enterprise_id", ids).In("org_id", visibleOrgs).GroupBy("enterprise_id").Find(&orgs); err != nil {
		return nil, err
	}
	for _, n := range orgs {
		byID[n.EnterpriseID].OrgCount = n.Total
	}

	if err := db.GetEngine(ctx).Table("repository").
		Join("INNER", "enterprise_org", "enterprise_org.org_id = repository.owner_id").
		Select("enterprise_org.enterprise_id, COUNT(*) AS total").
		Where(portalRepositoryCondition(ctx, actor)).In("enterprise_org.enterprise_id", ids).
		GroupBy("enterprise_org.enterprise_id").Find(&repos); err != nil {
		return nil, err
	}
	for _, n := range repos {
		byID[n.EnterpriseID].RepoCount = n.Total
	}

	if err := db.GetEngine(ctx).Table("enterprise_member").Select("enterprise_id, COUNT(*) AS total").
		Where(activeMemberCondition()).In("enterprise_id", ids).GroupBy("enterprise_id").Find(&members); err != nil {
		return nil, err
	}
	for _, n := range members {
		byID[n.EnterpriseID].MemberCount = n.Total
	}
	return rows, nil
}
