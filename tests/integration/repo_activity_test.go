// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"gitea.dev/models/db"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/test"
	repo_service "gitea.dev/services/repository"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepoActivity(t *testing.T) {
	onGiteaRun(t, func(t *testing.T, giteaURL *url.URL) {
		session := loginUser(t, "user1")

		// Create PRs (1 merged & 2 proposed)
		testRepoFork(t, session, "user2", "repo1", "user1", "repo1", "")
		testEditFile(t, session, "user1", "repo1", "master", "README.md", "Hello, World (Edited)\n")
		resp := testPullCreate(t, session, "user1", "repo1", false, "master", "master", "This is a pull title")
		elem := strings.Split(test.RedirectURL(resp), "/")
		assert.Equal(t, "pulls", elem[3])
		testPullMerge(t, session, elem[1], elem[2], elem[4], MergeOptions{
			Style:        repo_model.MergeStyleMerge,
			DeleteBranch: false,
		})

		testEditFileToNewBranch(t, session, "user1", "repo1", "master", "feat/better_readme", "README.md", "Hello, World (Edited Again)\n")
		testPullCreate(t, session, "user1", "repo1", false, "master", "feat/better_readme", "This is a pull title")

		testEditFileToNewBranch(t, session, "user1", "repo1", "master", "feat/much_better_readme", "README.md", "Hello, World (Edited More)\n")
		testPullCreate(t, session, "user1", "repo1", false, "master", "feat/much_better_readme", "This is a pull title")

		// Create issues (3 new issues)
		testNewIssue(t, session, "user2", "repo1", "Issue 1", "Description 1")
		testNewIssue(t, session, "user2", "repo1", "Issue 2", "Description 2")
		testNewIssue(t, session, "user2", "repo1", "Issue 3", "Description 3")

		// Create releases (1 new release)
		createNewRelease(t, session, "/user2/repo1", "v1.0.0", "v1.0.0", false, false)

		// The shell must stay independent of repository statistics.
		req := NewRequest(t, "GET", "/user2/repo1/activity")
		resp = session.MakeRequest(t, req, http.StatusOK)
		assert.NotContains(t, resp.Body.String(), "repoActivityTopAuthors")
		assert.NotContains(t, resp.Body.String(), "This is a pull title")
		htmlDoc := NewHTMLParser(t, resp.Body)
		assert.Equal(t, "weekly", htmlDoc.doc.Find("#repo-activity-pulse").AttrOr("data-period", ""))

		const prefix = "/user2/repo1/activity/weekly/data/"
		load := func(section string) repo_service.PulseResult {
			t.Helper()
			res := session.MakeRequest(t, NewRequest(t, "GET", prefix+section), NoExpectedStatus)
			if res.Code == http.StatusAccepted {
				assert.Equal(t, "1", res.Header().Get("Retry-After"))
				require.Eventually(t, func() bool {
					res = session.MakeRequest(t, NewRequest(t, "GET", prefix+section), NoExpectedStatus)
					return res.Code != http.StatusAccepted
				}, 10*time.Second, 25*time.Millisecond)
			}
			require.Equal(t, http.StatusOK, res.Code, section)
			assert.Contains(t, res.Header().Get("Cache-Control"), "no-store")
			assert.NotContains(t, res.Body.String(), "author_email")
			return DecodeJSON(t, res, repo_service.PulseResult{})
		}
		summary := load("summary")
		require.NotNil(t, summary.PulseSummary)
		require.NotNil(t, summary.New)
		require.NotNil(t, summary.Opened)
		require.NotNil(t, summary.Merged)
		require.NotNil(t, summary.Releases)
		assert.EqualValues(t, 3, summary.New.Count)
		assert.EqualValues(t, 2, summary.Opened.Count)
		assert.EqualValues(t, 1, summary.Merged.Count)
		assert.EqualValues(t, 1, summary.Releases.Count)
		for section, count := range map[string]int{"releases": 1, "merged": 1, "opened": 2, "new": 3} {
			page := load(section)
			require.NotNil(t, page.PulsePage)
			require.Len(t, page.Items, count)
			assert.EqualValues(t, count, page.Total)
			assert.True(t, strings.HasPrefix(page.Items[0].URL, "/user2/repo1/"))
		}
		page := load("new?page=2&limit=2")
		require.NotNil(t, page.PulsePage)
		require.Len(t, page.Items, 1)
		assert.Equal(t, "Issue 3", page.Items[0].Title)
		assert.EqualValues(t, 3, page.Total)
		code := load("code")
		require.NotNil(t, code.PulseCode)
		assert.GreaterOrEqual(t, code.CommitCountAll, code.CommitCount)
		assert.LessOrEqual(t, len(code.Authors), 10)
		session.MakeRequest(t, NewRequest(t, "GET", prefix+"new?page=0"), http.StatusBadRequest)
		session.MakeRequest(t, NewRequest(t, "GET", prefix+"new?limit=51"), http.StatusBadRequest)
		session.MakeRequest(t, NewRequest(t, "GET", prefix+"other"), http.StatusNotFound)
		MakeRequest(t, NewRequest(t, "GET", "/user2/repo2/activity/weekly/data/summary"), http.StatusNotFound)
		testNewIssue(t, session, "user2", "repo1", "Issue 4", "Description 4")
		assert.EqualValues(t, 4, load("summary").New.Count)

		// Non-existing default branch
		repo1 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{Name: "repo1"})
		repo1.DefaultBranch = "no-such-branch"
		_, _ = db.GetEngine(t.Context()).Cols("default_branch").Update(repo1)
		req = NewRequest(t, "GET", "/user2/repo1/activity")
		req.Header.Add("Accept", "text/html")
		resp = session.MakeRequest(t, req, http.StatusNotFound)
		assert.Contains(t, resp.Body.String(), `Default branch "no-such-branch" does not exist.`)
	})
}
