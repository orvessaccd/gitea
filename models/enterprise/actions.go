// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"

	"gitea.dev/models/db"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

const (
	ActionSecret      = "secret"
	ActionVariable    = "variable"
	ActionRunnerGroup = "runner_group"
	ActionWorkflow    = "workflow"
)

// Action binds a shared resource to its enterprise. RefID is a native runner group or workflow repository.
type Action struct {
	ID            int64  `xorm:"pk autoincr"`
	EnterpriseID  int64  `xorm:"UNIQUE(enterprise_kind_name) NOT NULL"`
	Kind          string `xorm:"VARCHAR(20) UNIQUE(enterprise_kind_name) INDEX(kind_ref) NOT NULL"`
	Name          string `xorm:"VARCHAR(200) UNIQUE(enterprise_kind_name) NOT NULL"`
	RefID         int64  `xorm:"INDEX(kind_ref) NOT NULL DEFAULT 0"`
	SourceOrgID   int64
	Data          string `xorm:"LONGTEXT" json:"-"` // secrets are encrypted with SECRET_KEY
	Disabled      bool   `xorm:"NOT NULL DEFAULT false"`
	MaxConcurrent int
	CreatedUnix   timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix   timeutil.TimeStamp `xorm:"updated"`
}

func (Action) TableName() string { return "enterprise_action" }

// ActionGrant always pins the owning organization, even for a single repository.
// A grant with RepoID zero covers the organization's current and future non-fork repositories.
type ActionGrant struct {
	ID       int64 `xorm:"pk autoincr"`
	ActionID int64 `xorm:"UNIQUE(action_org_repo) NOT NULL"`
	OrgID    int64 `xorm:"INDEX UNIQUE(action_org_repo) NOT NULL"`
	RepoID   int64 `xorm:"UNIQUE(action_org_repo) NOT NULL DEFAULT 0"`
}

func (ActionGrant) TableName() string { return "enterprise_action_grant" }

func init() {
	db.RegisterModel(new(Action))
	db.RegisterModel(new(ActionGrant))
}

func GetAction(ctx context.Context, enterpriseID, id int64) (*Action, error) {
	a, ok, err := db.Get[Action](ctx, builder.Eq{"id": id, "enterprise_id": enterpriseID})
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, util.ErrNotExist
	}
	return a, nil
}

// ActionScope rechecks both enterprise membership and current repo ownership on every dispatch.
func ActionScope(columns, kind string) *builder.Builder {
	scope := builder.Select(columns).From("enterprise_action").
		InnerJoin("enterprise", "enterprise.id = enterprise_action.enterprise_id").
		InnerJoin("enterprise_action_grant", "enterprise_action_grant.action_id = enterprise_action.id").
		InnerJoin("enterprise_org", "enterprise_org.enterprise_id = enterprise.id AND enterprise_org.org_id = enterprise_action_grant.org_id").
		InnerJoin("repository", "repository.owner_id = enterprise_org.org_id AND (enterprise_action_grant.repo_id = 0 OR enterprise_action_grant.repo_id = repository.id)").
		Where(builder.Eq{"enterprise_action.kind": kind, "enterprise.suspended": false, "enterprise_action.disabled": false, "repository.is_fork": false})
	if !setting.Actions.Enabled {
		scope.And(builder.Expr("1 = 0"))
	}
	return scope
}

func EffectiveActions(ctx context.Context, kind string, orgID, repoID int64) ([]*Action, error) {
	if !setting.Actions.Enabled || orgID <= 0 || repoID <= 0 {
		return nil, nil
	}
	ids := ActionScope("enterprise_action.id", kind).And(builder.Eq{"repository.id": repoID, "repository.owner_id": orgID})
	var rows []*Action
	err := db.GetEngine(ctx).Where(builder.In("id", ids)).Asc("id").Find(&rows)
	return rows, err
}

func runnerGroupAction(ctx context.Context, groupID int64) (*Action, bool, error) {
	if groupID <= 0 {
		return nil, false, nil
	}
	return db.Get[Action](ctx, builder.Eq{"kind": ActionRunnerGroup, "ref_id": groupID})
}

func RunnerEnterpriseID(ctx context.Context, groupID int64) (int64, error) {
	a, ok, err := runnerGroupAction(ctx, groupID)
	if err != nil || !ok {
		return 0, err
	}
	return a.EnterpriseID, nil
}

func RunnerRegistrationAllowed(ctx context.Context, groupID int64) (bool, error) {
	a, ok, err := runnerGroupAction(ctx, groupID)
	if err != nil {
		return false, err
	}
	if !ok {
		return true, nil
	}
	if !setting.Actions.Enabled || a.Disabled {
		return false, nil
	}
	return db.Exist[Enterprise](ctx, builder.Eq{"id": a.EnterpriseID, "suspended": false})
}

func removeWorkflowActions(ctx context.Context, cond builder.Cond) error {
	cond = builder.And(cond, builder.Eq{"kind": ActionWorkflow})
	ids := builder.Select("id").From("enterprise_action").Where(cond)
	if _, err := db.GetEngine(ctx).Where(builder.In("action_id", ids)).Delete(new(ActionGrant)); err != nil {
		return err
	}
	_, err := db.GetEngine(ctx).Where(cond).Delete(new(Action))
	return err
}

func RemoveOrgActions(ctx context.Context, enterpriseID, orgID int64) error {
	if orgID <= 0 || enterpriseID <= 0 {
		return util.ErrInvalidArgument
	}
	if err := db.DeleteBeans(ctx, &ActionGrant{OrgID: orgID}); err != nil {
		return err
	}
	return removeWorkflowActions(ctx, builder.Eq{"enterprise_id": enterpriseID, "source_org_id": orgID})
}

func RemoveRepositoryActions(ctx context.Context, repoID int64) error {
	if repoID <= 0 {
		return util.ErrInvalidArgument
	}
	if err := db.DeleteBeans(ctx, &ActionGrant{RepoID: repoID}); err != nil {
		return err
	}
	return removeWorkflowActions(ctx, builder.Eq{"ref_id": repoID})
}
