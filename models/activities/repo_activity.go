// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package activities

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"

	"gitea.dev/models/db"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/util"
)

// ActivityAuthorData represents statistical git commit count data
type ActivityAuthorData struct {
	Name       string `json:"name"`
	Login      string `json:"login"`
	AvatarLink string `json:"avatar_link"`
	HomeLink   string `json:"home_link"`
	Commits    int64  `json:"commits"`
}

// RankActivityAuthors combines commits by account before ranking the authors.
func RankActivityAuthors(ctx context.Context, authors []*git.CodeActivityAuthor, count int) ([]*ActivityAuthorData, error) {
	emails := make([]string, len(authors))
	for i, author := range authors {
		emails[i] = author.Email
	}
	users, err := user_model.GetUsersByEmails(ctx, emails)
	if err != nil {
		return nil, err
	}

	byUser := make(map[int64]*ActivityAuthorData)
	top := make([]*ActivityAuthorData, 0, len(authors))
	unknownUserAvatarLink := user_model.NewGhostUser().AvatarLink(ctx)
	for _, author := range authors {
		if author.Email == "" {
			continue
		}
		u := users.GetByEmail(author.Email)
		if u == nil || (!u.IsIndividual() && !u.IsTypeBot()) {
			top = append(top, &ActivityAuthorData{Name: author.Name, AvatarLink: unknownUserAvatarLink, Commits: author.Commits})
			continue
		}
		entry := byUser[u.ID]
		if entry == nil {
			entry = &ActivityAuthorData{Name: u.DisplayName(), Login: u.LowerName, AvatarLink: u.AvatarLink(ctx), HomeLink: u.HomeLink()}
			byUser[u.ID] = entry
			top = append(top, entry)
		}
		entry.Commits += author.Commits
	}

	slices.SortFunc(top, func(a, b *ActivityAuthorData) int { return cmp.Compare(b.Commits, a.Commits) })
	return top[:min(count, len(top))], nil
}

// PulseAccess is the subset of repository units that the viewer may read.
type PulseAccess struct {
	Releases, Issues, Pulls, Code bool
}

func (a PulseAccess) CanRead(section string) bool {
	switch section {
	case "summary":
		return a.Releases || a.Issues || a.Pulls || a.Code
	case "code":
		return a.Code
	case "releases":
		return a.Releases
	case "opened", "merged":
		return a.Pulls
	case "closed", "new":
		return a.Issues
	case "unresolved":
		return a.Issues || a.Pulls
	default:
		return false
	}
}

type PulseCount struct {
	Count   int64 `json:"count" xorm:"total"`
	Authors int64 `json:"authors"`
}

type PulseSummary struct {
	Releases     *PulseCount `json:"releases,omitempty"`
	Merged       *PulseCount `json:"merged,omitempty"`
	Opened       *PulseCount `json:"opened,omitempty"`
	Closed       *PulseCount `json:"closed,omitempty"`
	New          *PulseCount `json:"new,omitempty"`
	ActiveIssues *int64      `json:"active_issues,omitempty"`
	Unresolved   *int64      `json:"unresolved,omitempty"`
}

type PulseItem struct {
	Index  int64  `json:"index" xorm:"item_index"`
	Title  string `json:"title"`
	Time   int64  `json:"time" xorm:"item_time"`
	Tag    string `json:"tag"`
	IsTag  bool   `json:"-"`
	IsPull bool   `json:"is_pull"`
	URL    string `json:"url" xorm:"-"`
}

type PulsePage struct {
	Page  int         `json:"page"`
	Limit int         `json:"limit"`
	Total int64       `json:"total"`
	Items []PulseItem `json:"items"`
}

type PulseQuery struct {
	RepoID int64
	Since  int64
	Access PulseAccess
}

func (q PulseQuery) releases(ctx context.Context) db.Session {
	return db.GetEngine(ctx).Table("release").Where("repo_id=? AND is_draft=? AND published_unix>=?", q.RepoID, false, q.Since)
}

func (q PulseQuery) pulls(ctx context.Context, merged bool) db.Session {
	s := db.GetEngine(ctx).Table("pull_request").Join("INNER", "issue", "pull_request.issue_id = issue.id").Where("pull_request.base_repo_id=?", q.RepoID)
	if merged {
		return s.And("pull_request.has_merged=? AND pull_request.merged_unix>=?", true, q.Since)
	}
	return s.And("issue.is_closed=? AND issue.created_unix>=?", false, q.Since)
}

func (q PulseQuery) unresolved(ctx context.Context) db.Session {
	s := db.GetEngine(ctx).Table("issue").Where("repo_id=? AND is_closed=? AND created_unix<? AND updated_unix>=?", q.RepoID, false, q.Since, q.Since)
	if !q.Access.Issues || !q.Access.Pulls {
		s.And("is_pull=?", q.Access.Pulls)
	}
	return s
}

func (q PulseQuery) Summary(ctx context.Context) (*PulseSummary, error) {
	result := &PulseSummary{}
	if q.Access.Releases {
		result.Releases = new(PulseCount)
		if _, err := q.releases(ctx).Select("COUNT(*) AS total, COUNT(DISTINCT publisher_id) AS authors").Get(result.Releases); err != nil {
			return nil, fmt.Errorf("count releases: %w", err)
		}
	}
	if q.Access.Pulls {
		result.Merged, result.Opened = new(PulseCount), new(PulseCount)
		for _, section := range []struct {
			merged bool
			dest   *PulseCount
		}{{true, result.Merged}, {false, result.Opened}} {
			if _, err := q.pulls(ctx, section.merged).Select("COUNT(*) AS total, COUNT(DISTINCT issue.poster_id) AS authors").Get(section.dest); err != nil {
				return nil, fmt.Errorf("count pull requests: %w", err)
			}
		}
	}
	if q.Access.Issues {
		// New includes issues closed in the same period. The original author count only includes still-open issues.
		var counts struct {
			Active, Opened, OpeningAuthors, Closed, ClosingAuthors int64
		}
		_, err := db.GetEngine(ctx).SQL(`SELECT COUNT(*) AS active,
			COUNT(CASE WHEN created_unix>=? THEN 1 END) AS opened,
			COUNT(DISTINCT CASE WHEN created_unix>=? AND is_closed=? THEN poster_id END) AS opening_authors,
			COUNT(CASE WHEN closed_unix>=? AND is_closed=? THEN 1 END) AS closed,
			COUNT(DISTINCT CASE WHEN closed_unix>=? AND is_closed=? THEN poster_id END) AS closing_authors
			FROM issue WHERE repo_id=? AND is_pull=? AND (created_unix>=? OR closed_unix>=?)`,
			q.Since, q.Since, false, q.Since, true, q.Since, true, q.RepoID, false, q.Since, q.Since).Get(&counts)
		if err != nil {
			return nil, fmt.Errorf("count issues: %w", err)
		}
		result.ActiveIssues = &counts.Active
		result.New = &PulseCount{Count: counts.Opened, Authors: counts.OpeningAuthors}
		result.Closed = &PulseCount{Count: counts.Closed, Authors: counts.ClosingAuthors}
	}
	if q.Access.Issues || q.Access.Pulls {
		total, err := q.unresolved(ctx).Count()
		if err != nil {
			return nil, fmt.Errorf("count unresolved conversations: %w", err)
		}
		result.Unresolved = &total
	}
	return result, nil
}

// Detail retrieves only the columns displayed by Pulse, with a stable order even for tied timestamps.
func (q PulseQuery) Detail(ctx context.Context, section string, page, limit int) (*PulsePage, error) {
	if !q.Access.CanRead(section) || page < 1 || limit < 1 || limit > 50 || page > math.MaxInt/limit {
		return nil, util.ErrInvalidArgument
	}
	var query func() db.Session
	fields := "issue.`index` AS item_index, issue.name AS title, issue.is_pull, "
	var order string
	switch section {
	case "releases":
		query = func() db.Session { return q.releases(ctx) }
		fields = "tag_name AS tag, is_tag, title, created_unix AS item_time"
		order = "published_unix DESC, id DESC"
	case "merged":
		query = func() db.Session { return q.pulls(ctx, true) }
		fields += "pull_request.merged_unix AS item_time"
		order = "pull_request.merged_unix DESC, pull_request.id DESC"
	case "opened":
		query = func() db.Session { return q.pulls(ctx, false) }
		fields += "issue.created_unix AS item_time"
		order = "issue.created_unix ASC, issue.id ASC"
	case "closed":
		query = func() db.Session {
			return db.GetEngine(ctx).Table("issue").Where("repo_id=? AND is_pull=? AND is_closed=? AND closed_unix>=?", q.RepoID, false, true, q.Since)
		}
		fields += "issue.closed_unix AS item_time"
		order = "issue.closed_unix DESC, issue.id DESC"
	case "new":
		query = func() db.Session {
			return db.GetEngine(ctx).Table("issue").Where("repo_id=? AND is_pull=? AND created_unix>=?", q.RepoID, false, q.Since)
		}
		fields += "issue.created_unix AS item_time"
		order = "issue.created_unix ASC, issue.id ASC"
	case "unresolved":
		query = func() db.Session { return q.unresolved(ctx) }
		fields += "issue.updated_unix AS item_time"
		order = "issue.updated_unix DESC, issue.id DESC"
	default:
		return nil, util.ErrInvalidArgument
	}

	offset := (page - 1) * limit
	result := &PulsePage{Page: page, Limit: limit, Items: make([]PulseItem, 0, limit)}
	if err := query().Select(fields).OrderBy(order).Limit(limit, offset).Find(&result.Items); err != nil {
		return nil, err
	}
	for i := range result.Items {
		if result.Items[i].IsTag {
			result.Items[i].Title = ""
		}
	}
	if len(result.Items) == limit || (offset > 0 && len(result.Items) == 0) {
		total, err := query().Count()
		if err != nil {
			return nil, err
		}
		result.Total = total
	} else {
		result.Total = int64(offset + len(result.Items))
	}
	return result, nil
}
