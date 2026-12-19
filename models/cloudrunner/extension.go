// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"unicode/utf8"

	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

const (
	RequiredTimeouts      = 5
	DefaultJobSeconds     = 3600
	ResultPlatformTimeout = ReasonPlatformTimeout
	ResultSuccess         = "success"
	ResultFailure         = "failure"
	ResultIgnored         = "ignored"
)

type TaskResult struct {
	TaskID, RepoID, OwnerID, EnterpriseID, RunID, Attempt int64
	WorkflowRepoID                                        int64
	StartedUnix, StoppedUnix, DeadlineUnix                int64
	WorkflowID, JobKey, Outcome                           string
	Cloud                                                 bool
}

type ExtensionScope struct {
	OwnerID, EnterpriseID int64
}

type ExtensionEvidence struct {
	TaskID, RunID, Attempt, StartedUnix, StoppedUnix int64
}

type ExtensionCandidate struct {
	ID                int64  `xorm:"pk autoincr"`
	Fingerprint       string `xorm:"CHAR(64) UNIQUE NOT NULL"`
	OwnerID           int64  `xorm:"INDEX(owner_time)"`
	EnterpriseID      int64  `xorm:"INDEX(enterprise_time)"`
	RepoID            int64  `xorm:"INDEX"`
	WorkflowID        string `xorm:"VARCHAR(255)"`
	JobKey            string `xorm:"VARCHAR(255)"`
	Count             int64  `xorm:"'streak'"`
	LastTaskID        int64
	LastStoppedUnix   int64               `xorm:"INDEX(owner_time) INDEX(enterprise_time)"`
	Evidence          []ExtensionEvidence `xorm:"JSON TEXT"`
	ActiveExtensionID int64               `xorm:"-"`
	ActiveStatus      string              `xorm:"-"`
}

func (ExtensionCandidate) TableName() string { return "cloud_runner_ext_candidate" }

type ExtensionResult struct {
	TaskID      int64 `xorm:"pk"`
	CandidateID int64 `xorm:"INDEX(run_attempt) INDEX(terminal)"`
	RunID       int64 `xorm:"INDEX(run_attempt)"`
	Attempt     int64 `xorm:"INDEX(run_attempt)"`
	Effective   bool  `xorm:"INDEX(run_attempt) INDEX(terminal)"`
	TimedOut    bool  `xorm:"INDEX(terminal)"`
	StartedUnix int64
	StoppedUnix int64 `xorm:"INDEX(terminal)"`
}

func (ExtensionResult) TableName() string { return "cloud_runner_ext_result" }

type Extension struct {
	ID                                            int64 `xorm:"pk autoincr"`
	OwnerID                                       int64 `xorm:"INDEX(scope)"`
	EnterpriseID                                  int64 `xorm:"INDEX(scope)"`
	CandidateID                                   int64 `xorm:"INDEX"`
	RepoID, EvidenceOwnerID, EvidenceEnterpriseID int64
	WorkflowID                                    string              `xorm:"VARCHAR(255)"`
	JobKey                                        string              `xorm:"VARCHAR(255)"`
	Count                                         int64               `xorm:"'streak'"`
	Evidence                                      []ExtensionEvidence `xorm:"JSON TEXT"`
	ActorID, ReviewerID, ClosedBy                 int64
	CreatedUnix, ReviewedUnix, ClosedUnix         int64
	Status                                        string `xorm:"VARCHAR(16) INDEX(scope) INDEX"`
	Reason                                        string `xorm:"TEXT"`
	ReviewReason                                  string `xorm:"TEXT"`
	CloseReason                                   string `xorm:"TEXT"`
}

func (Extension) TableName() string { return "cloud_runner_extension" }

type ExtensionLock db.ResourceIndex

func (ExtensionLock) TableName() string { return "cloud_runner_ext_lock" }

func init() {
	db.RegisterModel(new(ExtensionCandidate))
	db.RegisterModel(new(ExtensionResult))
	db.RegisterModel(new(Extension))
	db.RegisterModel(new(ExtensionLock))
}

func lockExtension(ctx context.Context, key int64) error {
	_, err := db.GetNextResourceIndex(ctx, ExtensionLock{}.TableName(), key)
	return err
}

// RecordResult uses the persisted cloud lease, never a runner-supplied timeout report.
func RecordResult(ctx context.Context, r TaskResult) error {
	if !r.Cloud {
		return nil
	}
	if r.TaskID <= 0 || r.OwnerID <= 0 || r.EnterpriseID < 0 || r.RepoID <= 0 {
		return util.ErrInvalidArgument
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockExtension(ctx, r.OwnerID); err != nil {
			return err
		}
		recorded, err := db.Exist[ExtensionResult](ctx, builder.Eq{"task_id": r.TaskID})
		if err != nil || recorded {
			return err
		}
		var lease Lease
		ok, err := db.GetEngine(ctx).Where("task_id = ?", r.TaskID).
			Cols("owner_id", "enterprise_id", "repo_id", "state", "started_unix", "stopped_unix", "deadline_unix",
				"outcome", "release_reason", "platform_deadline", "extended").Get(&lease)
		if err != nil || !ok {
			return err
		}
		if lease.OwnerID != r.OwnerID || lease.EnterpriseID != r.EnterpriseID || lease.RepoID != r.RepoID ||
			lease.StartedUnix != r.StartedUnix || lease.StoppedUnix != r.StoppedUnix || lease.Outcome != r.Outcome ||
			(lease.State != StateReleasing && lease.State != StateReleased) {
			return nil
		}
		event := &ExtensionResult{TaskID: r.TaskID, RunID: r.RunID, Attempt: r.Attempt, StartedUnix: r.StartedUnix, StoppedUnix: r.StoppedUnix}
		switch r.Outcome {
		case ResultSuccess, ResultFailure:
			if lease.ReleaseReason != ReasonCompleted {
				return db.Insert(ctx, event)
			}
		case ResultPlatformTimeout:
			event.TimedOut = lease.ReleaseReason == ReasonPlatformTimeout && lease.PlatformDeadline && !lease.Extended && lease.DeadlineUnix == r.DeadlineUnix &&
				r.DeadlineUnix-r.StartedUnix == DefaultJobSeconds && r.StoppedUnix >= r.DeadlineUnix
			if !event.TimedOut {
				return db.Insert(ctx, event)
			}
		default:
			return db.Insert(ctx, event)
		}
		if r.RunID <= 0 || r.WorkflowRepoID < 0 || r.Attempt < 0 || r.StartedUnix <= 0 || r.StoppedUnix < r.StartedUnix ||
			strings.TrimSpace(r.WorkflowID) == "" || strings.TrimSpace(r.JobKey) == "" ||
			utf8.RuneCountInString(r.WorkflowID) > 255 || utf8.RuneCountInString(r.JobKey) > 255 {
			return db.Insert(ctx, event)
		}

		key := fmt.Sprintf("%d/%d/%d/%d/%q/%q", r.OwnerID, r.EnterpriseID, r.RepoID, util.IfZero(r.WorkflowRepoID, r.RepoID), r.WorkflowID, r.JobKey)
		fp := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
		candidate, exists, err := db.Get[ExtensionCandidate](ctx, builder.Eq{"fingerprint": fp})
		if err != nil {
			return err
		}
		if !exists {
			candidate = &ExtensionCandidate{Fingerprint: fp, RepoID: r.RepoID, OwnerID: r.OwnerID, EnterpriseID: r.EnterpriseID, WorkflowID: r.WorkflowID, JobKey: r.JobKey}
			if err := db.Insert(ctx, candidate); err != nil {
				return err
			}
		}
		event.CandidateID = candidate.ID
		prev, exists, err := db.Get[ExtensionResult](ctx, builder.Eq{"candidate_id": candidate.ID, "run_id": r.RunID, "attempt": r.Attempt, "effective": true})
		if err != nil {
			return err
		}
		if exists {
			// A normal matrix variant resets the logical attempt regardless of reporting order.
			if !prev.TimedOut && event.TimedOut || prev.TimedOut == event.TimedOut && !event.after(prev) {
				return db.Insert(ctx, event)
			}
			if _, err := db.GetEngine(ctx).ID(prev.TaskID).Cols("effective").Update(new(ExtensionResult)); err != nil {
				return err
			}
		}
		event.Effective = true
		if err := db.Insert(ctx, event); err != nil {
			return err
		}
		return refreshStreak(ctx, candidate)
	})
}

func (r *ExtensionResult) after(other *ExtensionResult) bool {
	return r.StoppedUnix > other.StoppedUnix || r.StoppedUnix == other.StoppedUnix && r.TaskID > other.TaskID
}

func refreshStreak(ctx context.Context, c *ExtensionCandidate) error {
	base := builder.Eq{"candidate_id": c.ID, "effective": true}
	var reset ExtensionResult
	found, err := db.GetEngine(ctx).Where(base).And("timed_out = ?", false).Desc("stopped_unix", "task_id").Get(&reset)
	if err != nil {
		return err
	}
	sess := db.GetEngine(ctx).Where(base).And("timed_out = ?", true)
	if found {
		sess.And("(stopped_unix > ? OR (stopped_unix = ? AND task_id > ?))", reset.StoppedUnix, reset.StoppedUnix, reset.TaskID)
	}
	var rows []*ExtensionResult
	count, err := sess.Desc("stopped_unix", "task_id").Limit(RequiredTimeouts).FindAndCount(&rows)
	if err != nil {
		return err
	}
	c.Count, c.LastTaskID, c.LastStoppedUnix = count, reset.TaskID, reset.StoppedUnix
	c.Evidence = make([]ExtensionEvidence, 0, len(rows))
	for _, row := range rows {
		c.Evidence = append(c.Evidence, ExtensionEvidence{TaskID: row.TaskID, RunID: row.RunID, Attempt: row.Attempt, StartedUnix: row.StartedUnix, StoppedUnix: row.StoppedUnix})
	}
	if len(rows) > 0 {
		c.LastTaskID, c.LastStoppedUnix = rows[0].TaskID, rows[0].StoppedUnix
	}
	_, err = db.GetEngine(ctx).ID(c.ID).Cols("streak", "last_task_id", "last_stopped_unix", "evidence").Update(c)
	return err
}

// IsExtended checks the requested scopes only. A supplied owner/enterprise pair
// must still represent a current membership before it can inherit an approval.
func IsExtended(ctx context.Context, ownerID, enterpriseID int64) (bool, error) {
	if ownerID < 0 || enterpriseID < 0 {
		return false, util.ErrInvalidArgument
	}
	if ownerID == 0 && enterpriseID == 0 {
		return false, nil
	}
	var scopes []builder.Cond
	if ownerID > 0 {
		scopes = append(scopes, builder.Eq{"owner_id": ownerID, "enterprise_id": 0})
	}
	if enterpriseID > 0 {
		scopes = append(scopes, builder.Eq{"enterprise_id": enterpriseID, "owner_id": 0})
	}
	approved, err := db.Exist[Extension](ctx, builder.Or(scopes...).And(builder.Eq{"status": "approved"}, extensionOrigin(ctx, nil, false)))
	if err != nil || !approved || ownerID == 0 || enterpriseID == 0 {
		return approved, err
	}
	return db.Exist[enterprise.Org](ctx, builder.Eq{"org_id": ownerID, "enterprise_id": enterpriseID})
}

func (s ExtensionScope) valid() bool {
	return s.OwnerID > 0 && s.EnterpriseID == 0 || s.EnterpriseID > 0 && s.OwnerID == 0
}

func (s ExtensionScope) filter() builder.Cond {
	return builder.Eq{"owner_id": s.OwnerID, "enterprise_id": s.EnterpriseID}
}

func (s ExtensionScope) candidateFilter() builder.Cond {
	if s.OwnerID > 0 {
		return builder.Eq{"owner_id": s.OwnerID}
	}
	return builder.Eq{"enterprise_id": s.EnterpriseID}
}

func extensionActor(ctx context.Context, actorID int64) (*user_model.User, error) {
	if actorID <= 0 {
		return nil, util.ErrPermissionDenied
	}
	u, err := user_model.GetUserByID(ctx, actorID)
	if err != nil {
		return nil, err
	}
	if !u.IsIndividual() || !u.IsActive || u.ProhibitLogin {
		return nil, util.ErrPermissionDenied
	}
	return u, nil
}

func (s ExtensionScope) authorize(ctx context.Context, actor *user_model.User) error {
	if !s.valid() {
		return util.ErrInvalidArgument
	}
	admin := user_model.DoerIsSiteAdminFullAccess(actor)
	if s.OwnerID > 0 {
		owner, err := user_model.GetUserByID(ctx, s.OwnerID)
		if err != nil {
			return err
		}
		if owner.IsOrganization() {
			owns, err := organization.IsOrganizationOwner(ctx, s.OwnerID, actor.ID)
			if err != nil {
				return err
			}
			if admin || owns {
				return nil
			}
		} else if owner.IsIndividual() && actor.ID == s.OwnerID {
			return nil
		}
	} else {
		if _, err := enterprise.GetByID(ctx, s.EnterpriseID); err != nil {
			return err
		}
		role, err := enterprise.GetRole(ctx, s.EnterpriseID, actor.ID)
		if err != nil {
			return err
		}
		if admin || enterprise.CanManage(role) {
			return nil
		}
	}
	return util.ErrPermissionDenied
}

// Keep the evidence tied to both levels of ownership. Repository visibility is
// part of the SQL predicate so inaccessible jobs cannot leak through page counts.
func extensionOrigin(ctx context.Context, actor *user_model.User, candidate bool) builder.Cond {
	table := Extension{}.TableName()
	owner, parent := table+".evidence_owner_id", table+".evidence_enterprise_id"
	if candidate {
		table = ExtensionCandidate{}.TableName()
		owner, parent = table+".owner_id", table+".enterprise_id"
	}
	repos := builder.Select("repository.id").From("repository").Where(builder.Expr("repository.owner_id = " + owner))
	if actor != nil && !user_model.DoerIsSiteAdminFullAccess(actor) {
		repos.And(repo_model.UnitReadableRepositoryCondition(actor, unit.TypeActions)).And(repo_model.AllowedOwnerRequestCond(ctx, actor))
	}
	membership := builder.Or(
		builder.Eq{parent: 0}.And(builder.NotIn(owner, builder.Select("org_id").From("enterprise_org"))),
		builder.In(owner, builder.Select("org_id").From("enterprise_org").Where(builder.Expr("enterprise_org.enterprise_id = "+parent))),
	)
	return builder.In(table+".repo_id", repos).And(membership)
}

func extensionPage[T any](ctx context.Context, cond builder.Cond, page, pageSize int, order ...string) ([]*T, int64, error) {
	limit, offset, err := pageBounds(page, pageSize, false)
	if err != nil {
		return nil, 0, err
	}
	sess := db.GetEngine(ctx).Desc(order...).Limit(limit, offset)
	if cond.IsValid() {
		sess.Where(cond)
	}
	var rows []*T
	total, err := sess.FindAndCount(&rows)
	return rows, total, err
}

func activeExtension(ctx context.Context, scope ExtensionScope) (*Extension, bool, error) {
	return db.Get[Extension](ctx, scope.filter().And(builder.In("status", "pending", "approved"), extensionOrigin(ctx, nil, false)))
}

func ListCandidates(ctx context.Context, actorID int64, scope ExtensionScope, page, pageSize int) ([]*ExtensionCandidate, int64, error) {
	actor, err := extensionActor(ctx, actorID)
	if err != nil {
		return nil, 0, err
	}
	if err := scope.authorize(ctx, actor); err != nil {
		return nil, 0, err
	}
	cond := scope.candidateFilter().And(builder.Gt{"streak": 0}, extensionOrigin(ctx, actor, true))
	rows, total, err := extensionPage[ExtensionCandidate](ctx, cond, page, pageSize, "last_stopped_unix", "id")
	if err != nil || len(rows) == 0 {
		return rows, total, err
	}
	active, ok, err := activeExtension(ctx, scope)
	if err != nil || !ok {
		return rows, total, err
	}
	readable, err := db.Exist[Extension](ctx, builder.Eq{"id": active.ID}.And(extensionOrigin(ctx, actor, false)))
	if err != nil {
		return nil, 0, err
	}
	for _, row := range rows {
		row.ActiveStatus = active.Status
		if readable {
			row.ActiveExtensionID = active.ID
		}
	}
	return rows, total, nil
}

func ListExtensions(ctx context.Context, actorID int64, scope ExtensionScope, status string, page, pageSize int) ([]*Extension, int64, error) {
	actor, err := extensionActor(ctx, actorID)
	if err != nil {
		return nil, 0, err
	}
	cond := builder.NewCond()
	if scope == (ExtensionScope{}) {
		if !user_model.DoerIsSiteAdminFullAccess(actor) {
			return nil, 0, util.ErrPermissionDenied
		}
	} else {
		if err := scope.authorize(ctx, actor); err != nil {
			return nil, 0, err
		}
		cond = scope.filter().And(extensionOrigin(ctx, actor, false))
	}
	switch status {
	case "":
	case "pending", "approved", "rejected", "revoked", "withdrawn":
		cond = cond.And(builder.Eq{"status": status})
	default:
		return nil, 0, util.ErrInvalidArgument
	}
	return extensionPage[Extension](ctx, cond, page, pageSize, "id")
}

func extensionReasonValid(reason string) bool {
	return reason != "" && utf8.ValidString(reason) && utf8.RuneCountInString(reason) <= 1024 && !strings.ContainsRune(reason, 0)
}

// Both application and review lock the evidence owner before its shared enterprise.
func lockExtensionOrigin(ctx context.Context, ownerID, enterpriseID int64) error {
	if err := lockExtension(ctx, ownerID); err != nil {
		return err
	}
	if enterpriseID > 0 {
		return lockExtension(ctx, -enterpriseID)
	}
	return nil
}

func extensionEvidence(ctx context.Context, actorID int64, scope ExtensionScope, id int64) (*ExtensionCandidate, error) {
	actor, err := extensionActor(ctx, actorID)
	if err != nil {
		return nil, err
	}
	if err := scope.authorize(ctx, actor); err != nil {
		return nil, err
	}
	c, ok, err := db.Get[ExtensionCandidate](ctx, scope.candidateFilter().And(builder.Eq{"id": id}, extensionOrigin(ctx, actor, true)))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, util.ErrNotExist
	}
	if c.EnterpriseID > 0 {
		ent, err := enterprise.GetByID(ctx, c.EnterpriseID)
		if err != nil {
			return nil, err
		}
		if ent.Suspended {
			return nil, util.ErrPermissionDenied
		}
	}
	if c.Count < RequiredTimeouts || len(c.Evidence) != RequiredTimeouts {
		return nil, util.NewInvalidArgumentErrorf("five consecutive cloud job timeouts are required")
	}
	return c, nil
}

// Evidence must still belong to the same unbroken streak when approval arrives.
func verifyEvidence(ctx context.Context, candidateID int64, evidence []ExtensionEvidence) error {
	if len(evidence) != RequiredTimeouts {
		return util.ErrInvalidArgument
	}
	ids := make([]int64, 0, len(evidence))
	for _, ev := range evidence {
		ids = append(ids, ev.TaskID)
	}
	var events []*ExtensionResult
	err := db.GetEngine(ctx).Where("candidate_id = ? AND timed_out = ?", candidateID, true).
		In("task_id", ids).Desc("stopped_unix", "task_id").Find(&events)
	if err != nil {
		return err
	}
	if len(events) != len(evidence) {
		return util.ErrInvalidArgument
	}
	var attempts []builder.Cond
	for i, event := range events {
		ev := evidence[i]
		if event.TaskID != ev.TaskID || event.RunID != ev.RunID || event.Attempt != ev.Attempt ||
			event.StartedUnix != ev.StartedUnix || event.StoppedUnix != ev.StoppedUnix ||
			event.StoppedUnix-event.StartedUnix < DefaultJobSeconds {
			return util.ErrInvalidArgument
		}
		attempts = append(attempts, builder.Eq{"run_id": ev.RunID, "attempt": ev.Attempt})
	}
	// A later matrix timeout can represent the same attempt while the original
	// evidence remains valid. A normal completion of any variant invalidates it.
	count, err := db.GetEngine(ctx).Where("candidate_id = ? AND timed_out = ? AND effective = ?", candidateID, true, true).
		And(builder.Or(attempts...)).Count(new(ExtensionResult))
	if err != nil {
		return err
	}
	if count != RequiredTimeouts {
		return util.ErrInvalidArgument
	}
	first := events[len(events)-1]
	reset, err := db.GetEngine(ctx).Where("candidate_id = ? AND timed_out = ? AND effective = ?", candidateID, false, true).
		And("(stopped_unix > ? OR (stopped_unix = ? AND task_id > ?))", first.StoppedUnix, first.StoppedUnix, first.TaskID).
		Exist(new(ExtensionResult))
	if err != nil {
		return err
	}
	if reset {
		return util.NewInvalidArgumentErrorf("the timeout streak has ended")
	}
	return nil
}

func (e *Extension) audit(ctx context.Context, actorID int64) error {
	return enterprise.Log(ctx, e.EnterpriseID, actorID, "cloud_runner.extension."+e.Status,
		fmt.Sprintf("extension=%d owner=%d", e.ID, e.OwnerID))
}

// RequestExtension takes its entire evidence snapshot from the server's records.
func RequestExtension(ctx context.Context, actorID int64, scope ExtensionScope, candidateID int64, reason string) (*Extension, error) {
	reason = strings.TrimSpace(reason)
	if !scope.valid() || candidateID <= 0 || !extensionReasonValid(reason) {
		return nil, util.ErrInvalidArgument
	}
	initial, err := extensionEvidence(ctx, actorID, scope, candidateID)
	if err != nil {
		return nil, err
	}
	return db.WithTx2(ctx, func(ctx context.Context) (*Extension, error) {
		if err := lockExtensionOrigin(ctx, initial.OwnerID, initial.EnterpriseID); err != nil {
			return nil, err
		}
		c, err := extensionEvidence(ctx, actorID, scope, candidateID)
		if err != nil {
			return nil, err
		}
		if _, exists, err := activeExtension(ctx, scope); err != nil {
			return nil, err
		} else if exists {
			return nil, util.ErrAlreadyExist
		}
		if scope.OwnerID > 0 && c.EnterpriseID > 0 {
			extended, err := IsExtended(ctx, 0, c.EnterpriseID)
			if err != nil {
				return nil, err
			}
			if extended {
				return nil, util.ErrAlreadyExist
			}
		}
		if err := verifyEvidence(ctx, c.ID, c.Evidence); err != nil {
			return nil, err
		}
		e := &Extension{
			OwnerID: scope.OwnerID, EnterpriseID: scope.EnterpriseID, ActorID: actorID,
			CandidateID: c.ID, RepoID: c.RepoID, EvidenceOwnerID: c.OwnerID, EvidenceEnterpriseID: c.EnterpriseID,
			WorkflowID: c.WorkflowID, JobKey: c.JobKey, Count: c.Count, Evidence: c.Evidence,
			Status: "pending", Reason: reason, CreatedUnix: unixNow(),
		}
		if err := db.Insert(ctx, e); err != nil {
			return nil, err
		}
		if err := e.audit(ctx, actorID); err != nil {
			return nil, err
		}
		return e, nil
	})
}

func ReviewExtension(ctx context.Context, reviewerID, id int64, decision, reason string) error {
	switch decision {
	case "approved", "rejected", "revoked":
	default:
		return util.ErrInvalidArgument
	}
	return changeExtension(ctx, reviewerID, ExtensionScope{}, id, decision, reason)
}

func WithdrawExtension(ctx context.Context, actorID int64, scope ExtensionScope, id int64, reason string) error {
	if !scope.valid() {
		return util.ErrInvalidArgument
	}
	return changeExtension(ctx, actorID, scope, id, "withdrawn", reason)
}

func extensionForReview(ctx context.Context, actorID int64, scope ExtensionScope, id int64) (*Extension, error) {
	actor, err := extensionActor(ctx, actorID)
	if err != nil {
		return nil, err
	}
	var cond builder.Cond = builder.Eq{"id": id}
	if scope.valid() {
		if err := scope.authorize(ctx, actor); err != nil {
			return nil, err
		}
		cond = cond.And(scope.filter(), extensionOrigin(ctx, actor, false))
	} else if !user_model.DoerIsSiteAdminFullAccess(actor) {
		return nil, util.ErrPermissionDenied
	}
	e, ok, err := db.Get[Extension](ctx, cond)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, util.ErrNotExist
	}
	return e, nil
}

func changeExtension(ctx context.Context, actorID int64, scope ExtensionScope, id int64, decision, reason string) error {
	reason = strings.TrimSpace(reason)
	if id <= 0 || !extensionReasonValid(reason) {
		return util.ErrInvalidArgument
	}
	initial, err := extensionForReview(ctx, actorID, scope, id)
	if err != nil {
		return err
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockExtensionOrigin(ctx, initial.EvidenceOwnerID, initial.EvidenceEnterpriseID); err != nil {
			return err
		}
		e, err := extensionForReview(ctx, actorID, scope, id)
		if err != nil {
			return err
		}
		expected := "pending"
		if decision == "revoked" {
			expected = "approved"
		}
		if e.Status != expected {
			return util.ErrAlreadyExist
		}
		if decision == "approved" {
			if e.ActorID == actorID {
				return util.ErrPermissionDenied
			}
			if err := e.verifyApplication(ctx); err != nil {
				return err
			}
		}
		e.Status = decision
		if decision == "approved" || decision == "rejected" {
			e.ReviewerID, e.ReviewReason, e.ReviewedUnix = actorID, reason, unixNow()
		} else {
			e.ClosedBy, e.CloseReason, e.ClosedUnix = actorID, reason, unixNow()
		}
		affected, err := db.GetEngine(ctx).ID(e.ID).Where("status = ?", expected).
			Cols("status", "reviewer_id", "review_reason", "reviewed_unix", "closed_by", "close_reason", "closed_unix").Update(e)
		if err != nil {
			return err
		}
		if affected != 1 {
			return util.ErrAlreadyExist
		}
		return e.audit(ctx, actorID)
	})
}

func (e *Extension) verifyApplication(ctx context.Context) error {
	scope := ExtensionScope{OwnerID: e.OwnerID, EnterpriseID: e.EnterpriseID}
	c, err := extensionEvidence(ctx, e.ActorID, scope, e.CandidateID)
	if err != nil {
		return err
	}
	if c.RepoID != e.RepoID || c.OwnerID != e.EvidenceOwnerID || c.EnterpriseID != e.EvidenceEnterpriseID ||
		c.WorkflowID != e.WorkflowID || c.JobKey != e.JobKey {
		return util.ErrInvalidArgument
	}
	if err := verifyEvidence(ctx, e.CandidateID, e.Evidence); err != nil {
		return err
	}
	extended, err := IsExtended(ctx, e.OwnerID, e.EvidenceEnterpriseID)
	if err != nil {
		return err
	}
	if extended {
		return util.ErrAlreadyExist
	}
	return nil
}
