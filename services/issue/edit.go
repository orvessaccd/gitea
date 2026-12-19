// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issue

import (
	"context"
	"errors"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/optional"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
)

type editNotificationsKey struct{}

// Standalone edits notify immediately. A multi-field edit publishes only after commit.
func afterEdit(ctx context.Context, notify func(context.Context)) {
	if pending, ok := ctx.Value(editNotificationsKey{}).(*[]func(context.Context)); ok {
		*pending = append(*pending, notify)
		return
	}
	notify(ctx)
}

func EditIssue(ctx context.Context, issue *issues_model.Issue, doer *user_model.User, form *api.EditIssueOption, canWrite bool, deadline timeutil.TimeStamp) error {
	var notifications []func(context.Context)
	err := db.WithTx(ctx, func(ctx context.Context) error {
		ctx = context.WithValue(ctx, editNotificationsKey{}, &notifications)
		if form.Title != "" {
			if err := ChangeTitle(ctx, issue, doer, form.Title); err != nil {
				return err
			}
		}
		if form.Body != nil {
			version := optional.FromPtr(form.ContentVersion).ValueOrDefault(issue.ContentVersion)
			if err := ChangeContent(ctx, issue, doer, *form.Body, version); err != nil {
				return err
			}
		}
		if form.Ref != nil {
			if err := ChangeIssueRef(ctx, issue, doer, *form.Ref); err != nil {
				return err
			}
		}
		if canWrite {
			if err := issues_model.UpdateIssueDeadline(ctx, issue, deadline, doer); err != nil {
				return err
			}
			if form.Assignees != nil || form.Assignee != nil {
				assignee := optional.FromPtr(form.Assignee).ValueOrDefault("")
				if err := UpdateAssignees(ctx, issue, assignee, form.Assignees, doer); err != nil {
					return err
				}
			}
			if form.Milestone != nil && issue.MilestoneID != *form.Milestone {
				oldID := issue.MilestoneID
				issue.MilestoneID = *form.Milestone
				issue.Milestone = nil
				if issue.MilestoneID > 0 {
					milestone, err := issues_model.GetMilestoneByRepoID(ctx, issue.RepoID, issue.MilestoneID)
					if err != nil {
						return err
					}
					issue.Milestone = milestone
				}
				if err := ChangeMilestoneAssign(ctx, issue, doer, oldID); err != nil {
					return err
				}
			}
		}
		if form.State != nil {
			if err := SetState(ctx, issue, doer, api.StateType(*form.State)); err != nil {
				return err
			}
		}
		if canWrite && form.Projects != nil {
			err := AssignOrRemoveProjects(ctx, issue, doer, *form.Projects)
			if errors.Is(err, util.ErrPermissionDenied) || errors.Is(err, util.ErrNotExist) {
				return util.NewInvalidArgumentErrorf("%s", err)
			}
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, notify := range notifications {
		notify(ctx)
	}
	return nil
}
