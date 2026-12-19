// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issue

import (
	"context"
	"errors"

	"gitea.dev/models/db"
	issues_model "gitea.dev/models/issues"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/log"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
	notify_service "gitea.dev/services/notify"
)

var ErrInvalidState = errors.New("invalid issue state")

func SetState(ctx context.Context, issue *issues_model.Issue, doer *user_model.User, state api.StateType) error {
	switch state {
	case api.StateClosed:
		if !issue.IsClosed {
			return CloseIssue(ctx, issue, doer, "")
		}
	case api.StateOpen:
		if issue.IsClosed {
			return ReopenIssue(ctx, issue, doer, "")
		}
	default:
		return util.ErrorWrap(ErrInvalidState, "unknown state: %s", state)
	}
	return nil
}

// CloseIssue close an issue.
func CloseIssue(ctx context.Context, issue *issues_model.Issue, doer *user_model.User, commitID string) error {
	var comment *issues_model.Comment
	var stopwatchFinished bool
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		var err error
		comment, err = issues_model.CloseIssue(ctx, issue, doer)
		if err != nil {
			if issues_model.IsErrDependenciesLeft(err) {
				if _, err := issues_model.FinishIssueStopwatch(ctx, doer, issue); err != nil {
					log.Error("Unable to stop stopwatch for issue[%d]#%d: %v", issue.ID, issue.Index, err)
				}
			}
			return err
		}

		stopwatchFinished, err = issues_model.FinishIssueStopwatch(ctx, doer, issue)
		return err
	}); err != nil {
		return err
	}

	afterEdit(ctx, func(ctx context.Context) {
		if stopwatchFinished {
			notify_service.StopwatchChanged(ctx, doer)
		}
		notify_service.IssueChangeStatus(ctx, doer, commitID, issue, comment, true)
	})

	return nil
}

// ReopenIssue reopen an issue.
// FIXME: If some issues dependent this one are closed, should we also reopen them?
func ReopenIssue(ctx context.Context, issue *issues_model.Issue, doer *user_model.User, commitID string) error {
	comment, err := issues_model.ReopenIssue(ctx, issue, doer)
	if err != nil {
		return err
	}

	afterEdit(ctx, func(ctx context.Context) {
		notify_service.IssueChangeStatus(ctx, doer, commitID, issue, comment, false)
	})

	return nil
}
