// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"

	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/cache"
	"gitea.dev/modules/git"
	repo_module "gitea.dev/modules/repository"
	notify_service "gitea.dev/services/notify"
)

// Drop the revision, not individual pages. In-flight workers can only populate their old keys.
type activityNotifier struct{ notify_service.NullNotifier }

func invalidateRef(repoID int64, ref git.RefName) {
	if ref.IsBranch() {
		cache.Remove(pulseRevisionKey(repoID, "code"))
	}
	if ref.IsTag() {
		cache.Remove(pulseRevisionKey(repoID, "releases"))
	}
}

func (*activityNotifier) ChangeDefaultBranch(_ context.Context, repo *repo_model.Repository) {
	cache.Remove(pulseRevisionKey(repo.ID, "code"))
}

func (*activityNotifier) PushCommits(_ context.Context, _ *user_model.User, repo *repo_model.Repository, opts *repo_module.PushUpdateOptions, _ *repo_module.PushCommits) {
	invalidateRef(repo.ID, opts.RefFullName)
}

func (*activityNotifier) CreateRef(_ context.Context, _ *user_model.User, repo *repo_model.Repository, ref git.RefName, _ string) {
	invalidateRef(repo.ID, ref)
}

func (*activityNotifier) DeleteRef(_ context.Context, _ *user_model.User, repo *repo_model.Repository, ref git.RefName) {
	invalidateRef(repo.ID, ref)
}

func (*activityNotifier) SyncPushCommits(_ context.Context, _ *user_model.User, repo *repo_model.Repository, opts *repo_module.PushUpdateOptions, _ *repo_module.PushCommits) {
	invalidateRef(repo.ID, opts.RefFullName)
}

func (*activityNotifier) SyncCreateRef(_ context.Context, _ *user_model.User, repo *repo_model.Repository, ref git.RefName, _ string) {
	invalidateRef(repo.ID, ref)
}

func (*activityNotifier) SyncDeleteRef(_ context.Context, _ *user_model.User, repo *repo_model.Repository, ref git.RefName) {
	invalidateRef(repo.ID, ref)
}

func (*activityNotifier) NewRelease(_ context.Context, _ *user_model.User, rel *repo_model.Release) {
	cache.Remove(pulseRevisionKey(rel.RepoID, "releases"))
}

func (*activityNotifier) UpdateRelease(_ context.Context, _ *user_model.User, rel, _ *repo_model.Release) {
	cache.Remove(pulseRevisionKey(rel.RepoID, "releases"))
}

func (*activityNotifier) DeleteRelease(_ context.Context, _ *user_model.User, rel *repo_model.Release) {
	cache.Remove(pulseRevisionKey(rel.RepoID, "releases"))
}

func (*activityNotifier) ReleaseWithdrawn(_ context.Context, rel *repo_model.Release) {
	cache.Remove(pulseRevisionKey(rel.RepoID, "releases"))
}

func invalidateIssue(issue *issues_model.Issue) {
	if issue.IsPull {
		cache.Remove(pulseRevisionKey(issue.RepoID, "pulls"))
	} else {
		cache.Remove(pulseRevisionKey(issue.RepoID, "issues"))
	}
}

func (*activityNotifier) NewIssue(_ context.Context, issue *issues_model.Issue, _ []*user_model.User) {
	invalidateIssue(issue)
}

func (*activityNotifier) IssueChangeStatus(_ context.Context, _ *user_model.User, _ string, issue *issues_model.Issue, _ *issues_model.Comment, _ bool) {
	invalidateIssue(issue)
}

func (*activityNotifier) DeleteIssue(_ context.Context, _ *user_model.User, issue *issues_model.Issue) {
	invalidateIssue(issue)
}

func (*activityNotifier) IssueChangeContent(_ context.Context, _ *user_model.User, issue *issues_model.Issue, _ string) {
	invalidateIssue(issue)
}

func (*activityNotifier) IssueChangeTitle(_ context.Context, _ *user_model.User, issue *issues_model.Issue, _ string) {
	invalidateIssue(issue)
}

func (*activityNotifier) IssueChangeRef(_ context.Context, _ *user_model.User, issue *issues_model.Issue, _ string) {
	invalidateIssue(issue)
}

func (*activityNotifier) IssueChangeMilestone(_ context.Context, _ *user_model.User, issue *issues_model.Issue, _ int64) {
	invalidateIssue(issue)
}

func (*activityNotifier) IssueChangeAssignee(_ context.Context, _ *user_model.User, issue *issues_model.Issue, _ *user_model.User, _ bool, _ *issues_model.Comment) {
	invalidateIssue(issue)
}

func (*activityNotifier) IssueClearLabels(_ context.Context, _ *user_model.User, issue *issues_model.Issue) {
	invalidateIssue(issue)
}

func (*activityNotifier) IssueChangeLabels(_ context.Context, _ *user_model.User, issue *issues_model.Issue, _, _ []*issues_model.Label) {
	invalidateIssue(issue)
}

func (*activityNotifier) IssueChangeProjects(_ context.Context, _ *user_model.User, issue *issues_model.Issue, _, _ []int64) {
	invalidateIssue(issue)
}

func (*activityNotifier) CreateIssueComment(_ context.Context, _ *user_model.User, _ *repo_model.Repository, issue *issues_model.Issue, _ *issues_model.Comment, _ []*user_model.User) {
	invalidateIssue(issue)
}

func (*activityNotifier) UpdateComment(ctx context.Context, _ *user_model.User, c *issues_model.Comment, _ string) {
	if c.LoadIssue(ctx) == nil {
		invalidateIssue(c.Issue)
	}
}

func (*activityNotifier) DeleteComment(ctx context.Context, _ *user_model.User, c *issues_model.Comment) {
	if c.LoadIssue(ctx) == nil {
		invalidateIssue(c.Issue)
	}
}

func (*activityNotifier) NewPullRequest(_ context.Context, pr *issues_model.PullRequest, _ []*user_model.User) {
	cache.Remove(pulseRevisionKey(pr.BaseRepoID, "pulls"))
}

func (*activityNotifier) MergePullRequest(_ context.Context, _ *user_model.User, pr *issues_model.PullRequest) {
	cache.Remove(pulseRevisionKey(pr.BaseRepoID, "pulls"))
	cache.Remove(pulseRevisionKey(pr.BaseRepoID, "code"))
}

func (*activityNotifier) PullRequestSynchronized(_ context.Context, _ *user_model.User, pr *issues_model.PullRequest, _, _ string) {
	cache.Remove(pulseRevisionKey(pr.BaseRepoID, "pulls"))
}

func (*activityNotifier) PullRequestReview(_ context.Context, pr *issues_model.PullRequest, _ *issues_model.Review, _ *issues_model.Comment, _ []*user_model.User) {
	cache.Remove(pulseRevisionKey(pr.BaseRepoID, "pulls"))
}

func (*activityNotifier) PullRequestCodeComment(_ context.Context, pr *issues_model.PullRequest, _ *issues_model.Comment, _ []*user_model.User) {
	cache.Remove(pulseRevisionKey(pr.BaseRepoID, "pulls"))
}

func (*activityNotifier) PullRequestPushCommits(_ context.Context, _ *user_model.User, pr *issues_model.PullRequest, _ *issues_model.Comment) {
	cache.Remove(pulseRevisionKey(pr.BaseRepoID, "pulls"))
}
