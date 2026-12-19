// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"context"

	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/modules/structs"

	"xorm.io/builder"
)

func CanInheritEnterpriseAccess(doer *User) bool {
	return DoerCanViewPrivate(doer) && doer.ID > 0 && doer.IsActive && !doer.ProhibitLogin && !doer.IsRestricted
}

// InternalOrgVisible does not infer enterprise membership from org or repo access.
func InternalOrgVisible(ctx context.Context, orgID int64, doer *User) bool {
	if DoerIsSiteAdminFullAccess(doer) {
		return true
	}
	if !CanInheritEnterpriseAccess(doer) {
		return false
	}
	if !enterprise_model.AllowOrgRequest(ctx, orgID, doer.ID) {
		return false
	}
	ok, err := enterprise_model.IsOrgEnterpriseMember(ctx, orgID, doer.ID)
	return err == nil && ok
}

// InternalOrgVisibilityCond keeps internal organizations out of otherwise broader queries.
func InternalOrgVisibilityCond(doer *User) builder.Cond {
	if DoerIsSiteAdminFullAccess(doer) {
		return builder.NewCond()
	}
	var cond builder.Cond = builder.Neq{"`user`.visibility": structs.VisibleTypeInternal}
	if CanInheritEnterpriseAccess(doer) {
		cond = cond.Or(builder.In("`user`.id", enterprise_model.MemberOrgIDsQuery(doer.ID)))
	}
	return cond
}
