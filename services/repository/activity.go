// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	activities_model "gitea.dev/models/activities"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/cache"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitrepo"
	"gitea.dev/modules/globallock"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/log"
	"gitea.dev/modules/panicx"
	"gitea.dev/modules/util"
)

const (
	pulseSQLTTL     = time.Minute
	pulseGitTTL     = 5 * time.Minute
	pulseGitWorkers = 4
	pulseSQLWait    = 50 * time.Millisecond
	pulseGitWait    = 2 * time.Second
)

var pulseSQLWorkers = make(chan struct{}, 16)

// PulseRequest contains no request-owned objects. Generation can outlive the HTTP request.
type PulseRequest struct {
	Period, Section string
	Page, Limit     int
	Access          activities_model.PulseAccess
	AuthorsOnly     bool
}

type PulseCode struct {
	AuthorCount    int64                                  `json:"author_count"`
	CommitCount    int64                                  `json:"commit_count"`
	CommitCountAll int64                                  `json:"commit_count_all"`
	ChangedFiles   int64                                  `json:"changed_files"`
	Additions      int64                                  `json:"additions"`
	Deletions      int64                                  `json:"deletions"`
	Authors        []*activities_model.ActivityAuthorData `json:"authors"`
}

type PulseResult struct {
	From      int64 `json:"from"`
	Until     int64 `json:"until"`
	UpdatedAt int64 `json:"updated_at"`
	Generated bool  `json:"-"` // This request waited for generation. Never shared via the cache.
	*activities_model.PulseSummary
	*activities_model.PulsePage
	*PulseCode
}

func PulseStart(period string, now time.Time) time.Time {
	switch period {
	case "daily":
		return now.Add(-24 * time.Hour)
	case "halfweekly":
		return now.Add(-72 * time.Hour)
	case "weekly":
		return now.Add(-168 * time.Hour)
	case "monthly":
		return now.AddDate(0, -1, 0)
	case "quarterly":
		return now.AddDate(0, -3, 0)
	case "semiyearly":
		return now.AddDate(0, -6, 0)
	case "yearly":
		return now.AddDate(-1, 0, 0)
	}
	return time.Time{}
}

func pulseRevisionKey(repoID int64, family string) string {
	return fmt.Sprintf("pulse:version:%d:%s", repoID, family)
}

// New generations use a fresh key even if the old revision was evicted or a stale worker is still running.
func pulseRevision(ctx context.Context, c cache.StringCache, repoID int64, family string) (string, error) {
	key := pulseRevisionKey(repoID, family)
	if version, ok := c.Get(key); ok {
		return version, nil
	}
	release, err := globallock.Lock(ctx, key)
	if err != nil {
		return "", err
	}
	defer release()
	if version, ok := c.Get(key); ok {
		return version, nil
	}
	version := util.FastCryptoRandomHex(8)
	return version, c.Put(key, version, int64((2*pulseGitTTL)/time.Second))
}

func (p PulseRequest) cacheKey(ctx context.Context, c cache.StringCache, repo *repo_model.Repository, now time.Time) (string, error) {
	// Include only the units used in this section. Code readers can share the Git scan
	// even if they have different permissions for issues or releases.
	var key strings.Builder
	fmt.Fprintf(&key, "%d/%d/%s/%s/%d/%d/%d", repo.ID, repo.OwnerID, p.Period, p.Section, now.Truncate(p.ttl()).Unix(), p.Page, p.Limit)
	var families []string
	switch p.Section {
	case "code":
		families = []string{"code"}
		key.WriteString("/" + repo.DefaultBranch)
	case "releases":
		families = []string{"releases"}
	case "merged", "opened":
		families = []string{"pulls"}
	case "closed", "new":
		families = []string{"issues"}
	case "summary", "unresolved":
		if p.Section == "summary" && p.Access.Releases {
			families = append(families, "releases")
		}
		if p.Access.Issues {
			families = append(families, "issues")
		}
		if p.Access.Pulls {
			families = append(families, "pulls")
		}
	}
	for _, family := range families {
		version, err := pulseRevision(ctx, c, repo.ID, family)
		if err != nil {
			return "", err
		}
		key.WriteString("/" + family + "-" + version)
	}
	return cache.SafeCacheKey("pulse:v1", key.String()), nil
}

func (p PulseRequest) ttl() time.Duration {
	if p.Section == "code" {
		return pulseGitTTL
	}
	return pulseSQLTTL
}

func (p PulseRequest) wait() time.Duration {
	if p.Section != "code" {
		return pulseSQLWait
	}
	if p.AuthorsOnly {
		return 400 * time.Millisecond // Preserve the legacy authors endpoint's wait budget.
	}
	return pulseGitWait
}

func (p PulseRequest) generate(ctx context.Context, repoID int64, storage gitrepo.RepositoryFacade, branch string, now time.Time) (*PulseResult, error) {
	from := PulseStart(p.Period, now)
	result := &PulseResult{From: from.Unix(), Until: now.Unix()}
	q := activities_model.PulseQuery{RepoID: repoID, Since: from.Unix(), Access: p.Access}
	var err error
	switch p.Section {
	case "code":
		gitRepo, openErr := git.OpenRepositoryFromContext(ctx, storage)
		if openErr != nil {
			return nil, openErr
		}
		defer gitRepo.Close()
		stats, gitErr := gitRepo.GetCodeActivityStats(ctx, from, branch)
		if gitErr != nil {
			return nil, gitErr
		}
		authors, rankErr := activities_model.RankActivityAuthors(ctx, stats.AuthorsInAllBranches, 10)
		if rankErr != nil {
			return nil, rankErr
		}
		result.PulseCode = &PulseCode{
			AuthorCount: stats.AuthorCount, CommitCount: stats.CommitCount,
			CommitCountAll: stats.CommitCountInAllBranches, ChangedFiles: stats.ChangedFiles,
			Additions: stats.Additions, Deletions: stats.Deletions, Authors: authors,
		}
	case "summary":
		result.PulseSummary, err = q.Summary(ctx)
	default:
		result.PulsePage, err = q.Detail(ctx, p.Section, p.Page, p.Limit)
	}
	result.UpdatedAt = time.Now().Unix()
	return result, err
}

// Use the configured global locker so Redis-backed installations also share the worker limits.
func reservePulseWorker(ctx context.Context, repoID int64, code bool) (func(), error) {
	if !code {
		select {
		case pulseSQLWorkers <- struct{}{}:
			return func() { <-pulseSQLWorkers }, nil
		default:
			return nil, ErrAwaitGeneration
		}
	}
	ok, unlockRepo, err := globallock.TryLock(ctx, fmt.Sprintf("pulse:git:repo:%d", repoID))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrAwaitGeneration
	}
	for slot := range pulseGitWorkers {
		ok, unlockSlot, err := globallock.TryLock(ctx, fmt.Sprintf("pulse:git:slot:%d", slot))
		if err != nil {
			unlockRepo()
			return nil, err
		}
		if ok {
			return func() { unlockSlot(); unlockRepo() }, nil
		}
	}
	unlockRepo()
	return nil, ErrAwaitGeneration
}

// GetPulse returns a cached section or starts one bounded generator and asks the client to retry.
func GetPulse(ctx context.Context, c cache.StringCache, repo *repo_model.Repository, p PulseRequest) (*PulseResult, error) {
	if !p.Access.CanRead(p.Section) {
		return nil, util.ErrNotExist
	}
	now := time.Now()
	if PulseStart(p.Period, now).IsZero() {
		return nil, util.ErrNotExist
	}
	if p.Section == "code" || p.Section == "summary" {
		p.Page, p.Limit = 0, 0
	}
	key, err := p.cacheKey(ctx, c, repo, now)
	if err != nil {
		return nil, err
	}
	id, ownerID, storage, branch := repo.ID, repo.OwnerID, repo.CodeStorageRepo(), repo.DefaultBranch
	return cachedPulse(ctx, c, key, id, p.ttl(), p.wait(), func(workerCtx context.Context) (*PulseResult, error) {
		result, err := p.generate(workerCtx, id, storage, branch, now)
		if err != nil {
			return nil, err
		}
		// A withdrawal or deletion during generation must invalidate the fast response too.
		current, err := p.cacheKey(workerCtx, c, &repo_model.Repository{ID: id, OwnerID: ownerID, DefaultBranch: branch}, now)
		if err != nil {
			return nil, err
		}
		if current != key {
			return nil, ErrAwaitGeneration
		}
		return result, nil
	})
}

func cachedPulse(ctx context.Context, c cache.StringCache, key string, id int64, ttl, wait time.Duration, generate func(context.Context) (*PulseResult, error)) (*PulseResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var result PulseResult
	if ok, err := c.GetJSON(key, &result); err != nil {
		return nil, err.ToError()
	} else if ok {
		return &result, nil
	}
	ok, unlock, err := globallock.TryLock(ctx, key)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrAwaitGeneration
	}
	// Another worker might have finished between the cache miss and lock acquisition.
	if ok, err := c.GetJSON(key, &result); err != nil {
		unlock()
		return nil, err.ToError()
	} else if ok {
		unlock()
		return &result, nil
	}
	release, err := reservePulseWorker(ctx, id, ttl == pulseGitTTL)
	if err != nil {
		unlock()
		return nil, err
	}
	ready := make(chan struct{})
	go graceful.GetManager().RunWithShutdownContext(func(parent context.Context) {
		defer close(ready)
		defer unlock()
		defer release()
		defer func() {
			if err := panicx.GuardRecovered(recover(), "generating repository activity"); err != nil {
				_ = c.PutJSON(key, errors.New("activity generation failed"), 3)
			}
		}()
		workerCtx, cancel := context.WithTimeout(parent, 90*time.Second)
		defer cancel()
		result, err := generate(workerCtx)
		if errors.Is(err, ErrAwaitGeneration) {
			return
		}
		if err != nil {
			log.Error("Failed to generate activity for repository %d: %v", id, err)
			_ = c.PutJSON(key, errors.New("activity generation failed"), 3)
			return
		}
		if err := c.PutJSON(key, result, int64(ttl/time.Second)); err != nil {
			log.Error("Failed to cache activity for repository %d: %v", id, err)
		}
	})
	// Only the initiating data request waits briefly. The worker can outlive it.
	select {
	case <-ready:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if hit, err := c.GetJSON(key, &result); err != nil {
			return nil, err.ToError()
		} else if hit {
			result.Generated = true
			return &result, nil
		}
	case <-time.After(wait):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return nil, ErrAwaitGeneration
}
