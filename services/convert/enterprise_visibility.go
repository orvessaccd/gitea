// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package convert

import (
	"context"

	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/web/middleware"
)

func requestViewer(ctx context.Context) *user_model.User {
	doer, _ := middleware.GetContextData(ctx)[middleware.ContextDataKeySignedUser].(*user_model.User)
	return doer
}

func visibleEnterpriseID(ctx context.Context, owner *user_model.User) int64 {
	if owner == nil || !owner.IsOrganization() {
		return 0
	}
	viewer := requestViewer(ctx)
	if !organization.HasOrgOrUserVisible(ctx, owner, viewer) {
		return 0
	}
	e, err := enterprise_model.GetByOrgID(ctx, owner.ID)
	if err != nil {
		return 0
	}
	return e.ID
}
