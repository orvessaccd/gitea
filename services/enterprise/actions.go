// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	access_model "gitea.dev/models/perm/access"
	repo_model "gitea.dev/models/repo"
	secret_model "gitea.dev/models/secret"
	user_model "gitea.dev/models/user"
	secret_module "gitea.dev/modules/secret"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	secret_service "gitea.dev/services/secrets"

	"xorm.io/builder"
)

type ActionInput struct {
	Kind, Name, Data, Targets string
	MaxConcurrent             int
}

func actionOrgAccess(ctx context.Context, actor *user_model.User, enterpriseID, orgID int64) (bool, error) {
	ok, err := db.Exist[enterprise_model.Org](ctx, builder.Eq{"enterprise_id": enterpriseID, "org_id": orgID})
	if err != nil || !ok {
		return false, err
	}
	if user_model.DoerIsSiteAdminFullAccess(actor) {
		return true, nil
	}
	return organization.IsOrganizationOwner(ctx, orgID, actor.ID)
}

func actionRepoAccess(ctx context.Context, actor *user_model.User, enterpriseID int64, repo *repo_model.Repository) (bool, error) {
	ok, err := db.Exist[enterprise_model.Org](ctx, builder.Eq{"enterprise_id": enterpriseID, "org_id": repo.OwnerID})
	if err != nil || !ok {
		return false, err
	}
	perm, err := access_model.GetDoerRepoPermission(ctx, repo, actor)
	return perm.IsAdmin(), err
}

func actionRepo(ctx context.Context, actor *user_model.User, enterpriseID int64, path string) (*repo_model.Repository, error) {
	owner, name, ok := strings.Cut(path, "/")
	if !ok || name == "" || owner == "" {
		return nil, util.ErrInvalidArgument
	}
	repo, err := repo_model.GetRepositoryByOwnerAndName(ctx, owner, name)
	if repo_model.IsErrRepoNotExist(err) {
		return nil, util.ErrPermissionDenied
	}
	if err != nil {
		return nil, err
	}
	if allowed, err := actionRepoAccess(ctx, actor, enterpriseID, repo); err != nil {
		return nil, err
	} else if !allowed || repo.IsFork || repo.IsArchived {
		return nil, util.ErrPermissionDenied
	}
	return repo, nil
}

func parseActionTargets(ctx context.Context, actor *user_model.User, enterpriseID int64, targets string) ([]*enterprise_model.ActionGrant, error) {
	names := strings.Fields(strings.ReplaceAll(targets, ",", " "))
	if len(names) == 0 || len(names) > 100 {
		return nil, util.ErrInvalidArgument
	}
	grants := make([]*enterprise_model.ActionGrant, 0, len(names))
	seen := map[[2]int64]bool{}
	for _, target := range names {
		g := &enterprise_model.ActionGrant{}
		if strings.Contains(target, "/") {
			repo, err := actionRepo(ctx, actor, enterpriseID, target)
			if err != nil {
				return nil, err
			}
			g.OrgID, g.RepoID = repo.OwnerID, repo.ID
		} else {
			org, err := organization.GetOrgByName(ctx, target)
			if err != nil {
				return nil, util.ErrPermissionDenied
			}
			if allowed, err := actionOrgAccess(ctx, actor, enterpriseID, org.ID); err != nil {
				return nil, err
			} else if !allowed {
				return nil, util.ErrPermissionDenied
			}
			g.OrgID = org.ID
		}
		key := [2]int64{g.OrgID, g.RepoID}
		if !seen[key] {
			grants = append(grants, g)
			seen[key] = true
		}
	}
	return grants, nil
}

func actionValue(kind, data string) (string, error) {
	data = util.NormalizeStringEOL(data)
	if data == "" {
		return "", util.ErrInvalidArgument
	}
	switch kind {
	case enterprise_model.ActionSecret:
		if len(data) > secret_model.SecretDataMaxLength {
			return "", util.ErrInvalidArgument
		}
		return secret_module.EncryptSecret(setting.SecretKey, data)
	case enterprise_model.ActionVariable:
		if utf8.RuneCountInString(data) > actions_model.VariableDataMaxLength {
			return "", util.ErrInvalidArgument
		}
		return data, nil
	}
	return "", util.ErrInvalidArgument
}

func createAction(ctx context.Context, actor *user_model.User, e *enterprise_model.Enterprise, input ActionInput) (*enterprise_model.Action, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" || utf8.RuneCountInString(name) > 200 {
		return nil, util.ErrInvalidArgument
	}
	a := &enterprise_model.Action{EnterpriseID: e.ID, Kind: input.Kind, Name: name}
	var err error
	switch a.Kind {
	case enterprise_model.ActionSecret, enterprise_model.ActionVariable:
		if err := secret_service.ValidateName(name); err != nil {
			return nil, err
		}
		a.Name = strings.ToUpper(name)
		a.Data, err = actionValue(a.Kind, input.Data)
		if err != nil {
			return nil, err
		}
	case enterprise_model.ActionWorkflow:
		repo, err := actionRepo(ctx, actor, e.ID, name)
		if err != nil {
			return nil, err
		}
		if err = repo.LoadOwner(ctx); err != nil {
			return nil, err
		}
		if repo.IsPrivate || repo.Owner.Visibility != structs.VisibleTypePublic || repo.IsMirror {
			return nil, util.ErrPermissionDenied
		}
		a.Name = repo.FullName()
		a.RefID, a.SourceOrgID = repo.ID, repo.OwnerID
	case enterprise_model.ActionRunnerGroup:
		if input.MaxConcurrent < 0 || input.MaxConcurrent > 10000 {
			return nil, util.ErrInvalidArgument
		}
		group, err := actions_model.CreateRunnerGroup(ctx, 0, e.Slug+"-"+name)
		if err != nil {
			return nil, err
		}
		a.Name, a.RefID, a.MaxConcurrent = group.Name, group.ID, input.MaxConcurrent
	default:
		return nil, util.ErrInvalidArgument
	}
	if exists, err := db.Exist[enterprise_model.Action](ctx, builder.Eq{"enterprise_id": e.ID, "kind": a.Kind, "name": a.Name}); err != nil {
		return nil, err
	} else if exists {
		return nil, util.ErrAlreadyExist
	}
	return a, db.Insert(ctx, a)
}

func replaceActionTargets(ctx context.Context, actor *user_model.User, a *enterprise_model.Action, targets string) error {
	grants, err := parseActionTargets(ctx, actor, a.EnterpriseID, targets)
	if err != nil {
		return err
	}
	if err = db.DeleteBeans(ctx, &enterprise_model.ActionGrant{ActionID: a.ID}); err != nil {
		return err
	}
	for _, g := range grants {
		g.ActionID = a.ID
	}
	return db.Insert(ctx, grants)
}

func actionGroup(ctx context.Context, a *enterprise_model.Action) (*actions_model.ActionRunnerGroup, error) {
	if a.Kind != enterprise_model.ActionRunnerGroup || a.RefID <= 0 {
		return nil, util.ErrInvalidArgument
	}
	group, ok, err := db.Get[actions_model.ActionRunnerGroup](ctx, builder.Eq{"id": a.RefID, "owner_id": 0})
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, util.ErrNotExist
	}
	return group, nil
}

func replaceActionValue(ctx context.Context, a *enterprise_model.Action, raw string) error {
	data, err := actionValue(a.Kind, raw)
	if err != nil {
		return err
	}
	_, err = db.GetEngine(ctx).ID(a.ID).Cols("data").Update(&enterprise_model.Action{Data: data})
	return err
}

func mutateAction(ctx context.Context, actor *user_model.User, a *enterprise_model.Action, op string, runnerID int64, input ActionInput) (string, error) {
	dbEngine := db.GetEngine(ctx)
	switch op {
	case "enable", "disable":
		a.Disabled = op == "disable"
		if a.Disabled && a.Kind == enterprise_model.ActionRunnerGroup {
			if _, err := dbEngine.Where("group_id = ?", a.RefID).Cols("is_active").Update(new(actions_model.ActionRunnerToken)); err != nil {
				return "", err
			}
		}
		_, err := dbEngine.ID(a.ID).Cols("disabled").Update(a)
		return "", err
	case "rotate":
		if a.Kind == enterprise_model.ActionRunnerGroup {
			if a.Disabled {
				return "", util.ErrInvalidArgument
			}
			group, err := actionGroup(ctx, a)
			if err != nil {
				return "", err
			}
			token, err := actions_model.NewRunnerGroupToken(ctx, group)
			if err != nil {
				return "", err
			}
			return token.Token, nil
		}
		return "", replaceActionValue(ctx, a, input.Data)
	case "scope":
		// Moving an existing secret into another project must not disclose its old value.
		if a.Kind == enterprise_model.ActionSecret {
			if err := replaceActionValue(ctx, a, input.Data); err != nil {
				return "", err
			}
		}
		if a.Kind == enterprise_model.ActionRunnerGroup {
			if input.MaxConcurrent < 0 || input.MaxConcurrent > 10000 {
				return "", util.ErrInvalidArgument
			}
			a.MaxConcurrent = input.MaxConcurrent
			if _, err := dbEngine.ID(a.ID).Cols("max_concurrent").Update(a); err != nil {
				return "", err
			}
		}
		return "", replaceActionTargets(ctx, actor, a, input.Targets)
	case "delete":
		if err := db.DeleteBeans(ctx, &enterprise_model.ActionGrant{ActionID: a.ID}, &enterprise_model.Action{ID: a.ID}); err != nil {
			return "", err
		}
		if a.Kind == enterprise_model.ActionRunnerGroup {
			group, err := actionGroup(ctx, a)
			if err != nil {
				return "", err
			}
			return "", actions_model.DeleteRunnerGroup(ctx, group)
		}
		return "", nil
	case "runner_disable", "runner_enable", "runner_delete":
		if a.Kind != enterprise_model.ActionRunnerGroup || runnerID <= 0 {
			return "", util.ErrInvalidArgument
		}
		runner, err := actions_model.GetRunnerByID(ctx, runnerID)
		if err != nil {
			return "", err
		}
		if runner.GroupID != a.RefID || runner.OwnerID != 0 || runner.RepoID != 0 {
			return "", util.ErrPermissionDenied
		}
		if op == "runner_delete" {
			active, err := db.Exist[actions_model.ActionTask](ctx, builder.Eq{"runner_id": runnerID}.And(builder.In("status", actions_model.StatusRunning, actions_model.StatusCancelling)))
			if err != nil {
				return "", err
			}
			if active || setting.Actions.Enabled && !runner.IsDisabled {
				return "", util.ErrInvalidArgument
			}
			return "", actions_model.DeleteRunner(ctx, runnerID)
		}
		_, err = actions_model.SetRunnerDisabled(ctx, runner, op == "runner_disable")
		return "", err
	}
	return "", util.ErrInvalidArgument
}

// ChangeAction returns a new registration token only to the manager who requested rotation.
func ChangeAction(ctx context.Context, actor *user_model.User, enterpriseID, id, runnerID int64, op string, input ActionInput) (string, error) {
	var token string
	err := db.WithTx(ctx, func(ctx context.Context) error {
		e, err := enterprise_model.Lock(ctx, enterpriseID)
		if err != nil {
			return err
		}
		if err = authorizeEnterprise(ctx, actor, e.ID, false); err != nil {
			return err
		}
		if !setting.Actions.Enabled && op != "delete" && op != "runner_delete" {
			return util.ErrPermissionDenied
		}
		if e.Suspended && op != "delete" && op != "disable" && op != "runner_delete" && op != "runner_disable" {
			return util.ErrPermissionDenied
		}
		var a *enterprise_model.Action
		if op == "create" && id == 0 {
			a, err = createAction(ctx, actor, e, input)
			if err != nil {
				return err
			}
			if err = replaceActionTargets(ctx, actor, a, input.Targets); err != nil {
				return err
			}
		} else {
			a, err = enterprise_model.GetAction(ctx, e.ID, id)
			if err != nil {
				return err
			}
			if input.Kind != a.Kind {
				return util.ErrPermissionDenied
			}
			if _, err = actionTargets(ctx, actor, a); err != nil {
				return err
			}
			token, err = mutateAction(ctx, actor, a, op, runnerID, input)
			if err != nil {
				return err
			}
		}
		if a.Kind == enterprise_model.ActionRunnerGroup {
			if err = actions_model.IncreaseTaskVersion(ctx, 0, 0); err != nil {
				return err
			}
		}
		return enterprise_model.Log(ctx, e.ID, actor.ID, "actions."+op, fmt.Sprintf("kind=%s id=%d runner_id=%d", a.Kind, a.ID, runnerID))
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// actionTargets checks access before showing a private name or rotating a group's credentials.
func actionTargets(ctx context.Context, actor *user_model.User, a *enterprise_model.Action) ([]string, error) {
	if a.Kind == enterprise_model.ActionWorkflow {
		source, err := repo_model.GetRepositoryByID(ctx, a.RefID)
		if err != nil && !repo_model.IsErrRepoNotExist(err) {
			return nil, err
		}
		if source != nil {
			ok, err := actionRepoAccess(ctx, actor, a.EnterpriseID, source)
			if err != nil {
				return nil, err
			}
			if !ok || source.OwnerID != a.SourceOrgID {
				return nil, util.ErrPermissionDenied
			}
			a.Name = source.FullName()
		}
	}
	var grants []*enterprise_model.ActionGrant
	if err := db.GetEngine(ctx).Where("action_id = ?", a.ID).Asc("id").Find(&grants); err != nil {
		return nil, err
	}
	var names []string
	for _, g := range grants {
		if g.RepoID == 0 {
			ok, err := actionOrgAccess(ctx, actor, a.EnterpriseID, g.OrgID)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, util.ErrPermissionDenied
			}
			org, err := organization.GetOrgByID(ctx, g.OrgID)
			if err != nil {
				return nil, err
			}
			names = append(names, org.Name)
		} else {
			repo, err := repo_model.GetRepositoryByID(ctx, g.RepoID)
			if repo_model.IsErrRepoNotExist(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			ok, err := actionRepoAccess(ctx, actor, a.EnterpriseID, repo)
			if err != nil {
				return nil, err
			}
			if !ok || repo.OwnerID != g.OrgID {
				return nil, util.ErrPermissionDenied
			}
			names = append(names, repo.FullName())
		}
	}
	return names, nil
}

type SharedAction struct {
	ID             int64
	Name, Kind     string
	Targets        []string
	VisibleTargets []string
	Disabled       bool
	MaxConcurrent  int
	Runners        []*actions_model.ActionRunner
	RunnerTotal    int64
}

type ActionListOptions struct {
	db.ListOptions
	Kind, Keyword string
	// A nonzero ShareID selects one resource's targets or runners.
	ShareID int64
	View    string
}

// All grants must pass the current repository and organization permission checks,
// even when only one page of targets is displayed. Never load secret values.
func walkVisibleActions(ctx context.Context, actor *user_model.User, enterpriseID int64, opts ActionListOptions, visit func(*enterprise_model.Action, []string) (bool, error)) error {
	cond := builder.Eq{"enterprise_id": enterpriseID}
	if opts.Kind != "" {
		cond["kind"] = opts.Kind
	}
	if opts.ShareID > 0 {
		cond["id"] = opts.ShareID
	}
	query := strings.ToLower(opts.Keyword)
	var afterID int64
	var afterName string
	for {
		var shares []*enterprise_model.Action
		sess := db.GetEngine(ctx).Where(cond).Omit("data").Asc("name", "id").Limit(db.DefaultMaxInSize)
		if afterID > 0 {
			sess.And(builder.Gt{"name": afterName}.Or(builder.And(builder.Eq{"name": afterName}, builder.Gt{"id": afterID})))
		}
		if err := sess.Find(&shares); err != nil {
			return err
		}
		for _, a := range shares {
			afterName, afterID = a.Name, a.ID
			names, err := actionTargets(ctx, actor, a)
			if errors.Is(err, util.ErrPermissionDenied) {
				continue
			}
			if err != nil {
				return err
			}
			if query != "" && opts.ShareID == 0 && !strings.Contains(strings.ToLower(a.Name), query) && !strings.Contains(strings.ToLower(strings.Join(names, ", ")), query) {
				continue
			}
			if stop, err := visit(a, names); err != nil || stop {
				return err
			}
		}
		if len(shares) < db.DefaultMaxInSize {
			return nil
		}
	}
}

// HasActionCleanup only exposes the cleanup entry if the manager can administer a remaining resource.
func HasActionCleanup(ctx context.Context, actor *user_model.User, enterpriseID int64) (bool, error) {
	if setting.Actions.Enabled {
		return false, nil
	}
	if err := authorizeEnterprise(ctx, actor, enterpriseID, false); err != nil {
		if errors.Is(err, util.ErrPermissionDenied) {
			return false, nil
		}
		return false, err
	}
	visible := false
	err := walkVisibleActions(ctx, actor, enterpriseID, ActionListOptions{}, func(*enterprise_model.Action, []string) (bool, error) {
		visible = true
		return true, nil
	})
	return visible, err
}

// SharedActions uses a one-row lookahead for the access-filtered resource list.
// A total of -1 means another visible page exists.
func SharedActions(ctx context.Context, actor *user_model.User, enterpriseID int64, opts ActionListOptions) ([]SharedAction, int64, error) {
	if err := authorizeEnterprise(ctx, actor, enterpriseID, false); err != nil {
		return nil, 0, err
	}
	if opts.ShareID < 0 || (opts.ShareID == 0) != (opts.View == "") ||
		opts.View != "" && opts.View != "targets" && !(opts.View == "runners" && opts.Kind == enterprise_model.ActionRunnerGroup) {
		return nil, 0, util.ErrInvalidArgument
	}
	skip, take := opts.GetSkipTake()
	var total int64
	var list []SharedAction
	err := walkVisibleActions(ctx, actor, enterpriseID, opts, func(a *enterprise_model.Action, names []string) (bool, error) {
		start, limit := 0, min(5, take)
		if opts.ShareID > 0 {
			start, limit = skip, take
		} else {
			total++
			if total <= int64(skip) {
				return false, nil
			}
			if len(list) == take {
				total = -1
				return true, nil
			}
		}
		info := SharedAction{ID: a.ID, Name: a.Name, Kind: a.Kind, Disabled: a.Disabled, MaxConcurrent: a.MaxConcurrent, Targets: names}
		if opts.View != "runners" {
			info.VisibleTargets = names[min(start, len(names)):min(start+limit, len(names))]
			if opts.View == "targets" {
				total = int64(len(names))
			}
		}
		if a.Kind == enterprise_model.ActionRunnerGroup && a.RefID > 0 && opts.View != "targets" {
			var err error
			info.RunnerTotal, err = db.GetEngine(ctx).Where("group_id = ?", a.RefID).
				Cols("id", "name", "is_disabled", "last_online", "last_active", "agent_labels").
				Asc("name", "id").Limit(limit, start).FindAndCount(&info.Runners)
			if err != nil {
				return false, err
			}
			if opts.View == "runners" {
				total = info.RunnerTotal
			}
		}
		list = append(list, info)
		return opts.ShareID > 0, nil
	})
	if err != nil {
		return nil, 0, err
	}
	if opts.ShareID > 0 && len(list) == 0 {
		return nil, 0, util.ErrNotExist
	}
	return list, total, nil
}

func init() {
	RegisterOrgRemovalHook(enterprise_model.RemoveOrgActions)
	RegisterDissolveHook(func(ctx context.Context, enterpriseID int64) error {
		exists, err := db.Exist[enterprise_model.Action](ctx, builder.Eq{"enterprise_id": enterpriseID})
		if err != nil {
			return err
		}
		if exists {
			return util.NewInvalidArgumentErrorf("remove shared Actions resources first")
		}
		return nil
	})
}
