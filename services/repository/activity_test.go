// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	activities_model "gitea.dev/models/activities"
	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/cache"
	"gitea.dev/modules/git"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPulseGenerationAndCache(t *testing.T) {
	ctx := t.Context()
	c, err := cache.NewStringCache(setting.Cache{})
	require.NoError(t, err)
	var calls atomic.Int32
	start := make(chan struct{})
	scan := func(ctx context.Context) (*PulseResult, error) {
		calls.Add(1)
		select {
		case <-start:
			return &PulseResult{PulseCode: &PulseCode{CommitCountAll: 9, Authors: []*activities_model.ActivityAuthorData{{Name: "author"}}}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	_, err = cachedPulse(ctx, c, "code-key", 3, pulseGitTTL, 15*time.Millisecond, scan)
	require.ErrorIs(t, err, ErrAwaitGeneration)
	for range 5 {
		_, err := cachedPulse(ctx, c, "code-key", 3, pulseGitTTL, pulseGitWait, scan)
		require.ErrorIs(t, err, ErrAwaitGeneration)
	}
	_, err = cachedPulse(ctx, c, "another-period", 3, pulseGitTTL, pulseGitWait, scan)
	require.ErrorIs(t, err, ErrAwaitGeneration)
	// Holding a Git worker must not delay an independent SQL section.
	issues, err := cachedPulse(ctx, c, "issues", 3, pulseSQLTTL, pulseSQLWait, func(context.Context) (*PulseResult, error) {
		return &PulseResult{PulsePage: &activities_model.PulsePage{Total: 7}}, nil
	})
	if err == nil {
		assert.EqualValues(t, 7, issues.Total)
	} else {
		require.ErrorIs(t, err, ErrAwaitGeneration)
	}
	require.Eventually(t, func() bool { return c.IsExist("issues") }, 5*time.Second, 10*time.Millisecond)
	close(start)
	require.Eventually(t, func() bool { return c.IsExist("code-key") }, 5*time.Second, 10*time.Millisecond)
	result, err := cachedPulse(ctx, c, "code-key", 3, pulseGitTTL, pulseGitWait, scan)
	require.NoError(t, err)
	require.NotNil(t, result.PulseCode)
	assert.False(t, result.Generated)
	assert.EqualValues(t, 9, result.CommitCountAll)
	assert.Equal(t, "author", result.Authors[0].Name)
	assert.EqualValues(t, 1, calls.Load())
}

func TestPulseFastGitResult(t *testing.T) {
	assert.Equal(t, 2*time.Second, PulseRequest{Section: "code"}.wait())
	assert.Equal(t, 400*time.Millisecond, PulseRequest{Section: "code", AuthorsOnly: true}.wait())
	assert.Equal(t, 50*time.Millisecond, PulseRequest{Section: "summary"}.wait())
	c, err := cache.NewStringCache(setting.Cache{})
	require.NoError(t, err)
	got, err := cachedPulse(t.Context(), c, "fast-git", 90, pulseGitTTL, pulseGitWait, func(context.Context) (*PulseResult, error) {
		return &PulseResult{PulseCode: &PulseCode{CommitCountAll: 12}}, nil
	})
	require.NoError(t, err)
	require.NotNil(t, got.PulseCode)
	assert.True(t, got.Generated)
	assert.EqualValues(t, 12, got.CommitCountAll)
	assert.True(t, c.IsExist("fast-git"))
}

func TestPulseCancelOnlyStopsWaiting(t *testing.T) {
	c, err := cache.NewStringCache(setting.Cache{})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	_, err = cachedPulse(ctx, c, "cancelled", 91, pulseGitTTL, pulseGitWait, func(workerCtx context.Context) (*PulseResult, error) {
		cancel()
		select {
		case <-release:
			return &PulseResult{PulseCode: &PulseCode{}}, nil
		case <-workerCtx.Done():
			return nil, workerCtx.Err()
		}
	})
	close(release)
	require.ErrorIs(t, err, context.Canceled)
	require.Eventually(t, func() bool { return c.IsExist("cancelled") }, 5*time.Second, 10*time.Millisecond)
	var got PulseResult
	ok, cacheErr := c.GetJSON("cancelled", &got)
	require.Nil(t, cacheErr)
	require.True(t, ok)
	assert.NotNil(t, got.PulseCode)
}

func TestPulseCacheScope(t *testing.T) {
	ctx := t.Context()
	c := cache.GetCache()
	repo := &repo_model.Repository{ID: 17761, OwnerID: 201, DefaultBranch: "main"}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	p := PulseRequest{Period: "weekly", Section: "code", Access: activities_model.PulseAccess{Code: true, Pulls: true, Issues: true, Releases: true}}
	key := func() string {
		s, err := p.cacheKey(ctx, c, repo, now)
		require.NoError(t, err)
		return s
	}
	n := &activityNotifier{}
	original := key()
	now = now.Add(time.Second)
	assert.Equal(t, original, key())
	n.NewIssue(ctx, &issues_model.Issue{RepoID: repo.ID}, nil)
	assert.Equal(t, original, key())
	n.DeleteRef(ctx, nil, repo, git.RefNameFromBranch("other"))
	assert.NotEqual(t, original, key())
	afterDelete := key()
	repo.DefaultBranch = "other"
	assert.NotEqual(t, afterDelete, key())
	beforeExpiry := key()
	now = now.Add(pulseGitTTL)
	assert.NotEqual(t, beforeExpiry, key())
	p.Section = "summary"
	full := key()
	p.Access.Pulls = false
	assert.NotEqual(t, full, key())
	partial := key()
	n.NewRelease(ctx, nil, &repo_model.Release{RepoID: repo.ID})
	assert.NotEqual(t, partial, key())
	beforeWithdrawal := key()
	n.ReleaseWithdrawn(ctx, &repo_model.Release{RepoID: repo.ID, IsDraft: true})
	assert.NotEqual(t, beforeWithdrawal, key())
	p.Section = "unresolved"
	discussions := key()
	n.NewRelease(ctx, nil, &repo_model.Release{RepoID: repo.ID})
	assert.Equal(t, discussions, key())
	n.CreateIssueComment(ctx, nil, repo, &issues_model.Issue{RepoID: repo.ID}, nil, nil)
	assert.NotEqual(t, discussions, key())
	p.Section = "code"
	p.Access.Code = false
	_, err := GetPulse(ctx, c, repo, p)
	require.ErrorIs(t, err, util.ErrNotExist)
}

func TestPulseErrorIsScoped(t *testing.T) {
	c, err := cache.NewStringCache(setting.Cache{})
	require.NoError(t, err)
	fail := func(context.Context) (*PulseResult, error) { return nil, errors.New("test failure") }
	_, err = cachedPulse(t.Context(), c, "failed", 4, pulseGitTTL, pulseGitWait, fail)
	require.ErrorContains(t, err, "activity generation failed")
	require.Eventually(t, func() bool { return c.IsExist("failed") }, 5*time.Second, 10*time.Millisecond)
	_, err = cachedPulse(t.Context(), c, "failed", 4, pulseGitTTL, pulseGitWait, fail)
	require.ErrorContains(t, err, "activity generation failed")
}
