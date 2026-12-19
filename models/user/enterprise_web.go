// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"context"
	"slices"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/modules/container"
)

// SetEnterpriseWebPath sets the current organization's web links on a request-local object.
func (u *User) SetEnterpriseWebPath(e *enterprise_model.Enterprise) {
	u.enterpriseWebPath = ""
	if e != nil && u.IsOrganization() && (u.Visibility.IsPrivate() || u.Visibility.IsInternal()) {
		u.enterpriseWebPath = e.Link() + "/orgs"
	}
}

// LoadEnterpriseWebPaths batches link lookups for an already authorized list of owners.
func (users UserList) LoadEnterpriseWebPaths(ctx context.Context) error {
	ids := container.FilterSlice(users, func(u *User) (int64, bool) {
		return u.ID, u.IsOrganization() && (u.Visibility.IsPrivate() || u.Visibility.IsInternal())
	})
	enterprises := make(map[int64]*enterprise_model.Enterprise, len(ids))
	for chunk := range slices.Chunk(ids, db.DefaultMaxInSize) {
		var rows []struct {
			OrgID int64
			Slug  string
		}
		if err := db.GetEngine(ctx).Table("enterprise_org").
			Join("INNER", "enterprise", "enterprise.id = enterprise_org.enterprise_id").
			Select("enterprise_org.org_id, enterprise.slug").
			In("enterprise_org.org_id", chunk).Find(&rows); err != nil {
			return err
		}
		for _, row := range rows {
			enterprises[row.OrgID] = &enterprise_model.Enterprise{Slug: row.Slug}
		}
	}
	for _, u := range users {
		u.SetEnterpriseWebPath(enterprises[u.ID])
	}
	return nil
}
