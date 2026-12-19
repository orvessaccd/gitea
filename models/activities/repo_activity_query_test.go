// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package activities_test

import (
	"testing"

	activities_model "gitea.dev/models/activities"
	"gitea.dev/models/db"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPulseSummaryAndDetails(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	// Tie the timestamps of issues #1 and #4. Both are new, one is also closed.
	_, err := db.GetEngine(ctx).Exec("UPDATE issue SET created_unix=?,closed_unix=? WHERE id=?", 2000000000, 2000000001, 5)
	require.NoError(t, err)
	_, err = db.GetEngine(ctx).Exec("UPDATE issue SET created_unix=? WHERE id=?", 2000000000, 1)
	require.NoError(t, err)
	q := activities_model.PulseQuery{RepoID: 1, Since: 1999999999, Access: activities_model.PulseAccess{Issues: true}}
	summary, err := q.Summary(ctx)
	require.NoError(t, err)
	require.NotNil(t, summary.ActiveIssues)
	assert.EqualValues(t, 2, *summary.ActiveIssues)
	assert.Equal(t, &activities_model.PulseCount{Count: 2, Authors: 1}, summary.New)
	assert.Equal(t, &activities_model.PulseCount{Count: 1, Authors: 1}, summary.Closed)
	assert.Nil(t, summary.Opened)
	assert.Nil(t, summary.Releases)

	for i, index := range []int64{1, 4} {
		page, err := q.Detail(ctx, "new", i+1, 1)
		require.NoError(t, err)
		assert.EqualValues(t, 2, page.Total)
		require.Len(t, page.Items, 1)
		assert.Equal(t, index, page.Items[0].Index)
		assert.NotEmpty(t, page.Items[0].Title)
		assert.EqualValues(t, 2000000000, page.Items[0].Time)
	}
	empty, err := q.Detail(ctx, "new", 3, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 2, empty.Total)
	assert.Empty(t, empty.Items)
	for _, section := range []string{"merged", "opened", "releases", "code", "invalid"} {
		_, err := q.Detail(ctx, section, 1, 20)
		require.ErrorIs(t, err, util.ErrInvalidArgument)
	}
	q.Access = activities_model.PulseAccess{Issues: true, Pulls: true, Releases: true}
	q.Since = 1
	summary, err = q.Summary(ctx)
	require.NoError(t, err)
	for section, count := range map[string]*activities_model.PulseCount{
		"merged": summary.Merged, "opened": summary.Opened, "releases": summary.Releases, "new": summary.New, "closed": summary.Closed,
	} {
		page, err := q.Detail(ctx, section, 1, 50)
		require.NoError(t, err)
		require.NotNil(t, count)
		assert.Equal(t, count.Count, page.Total, section)
		for _, item := range page.Items {
			assert.Equal(t, section == "merged" || section == "opened", item.IsPull)
			if section == "releases" {
				assert.NotEmpty(t, item.Tag)
				assert.NotEqual(t, "draft-release", item.Tag)
			}
		}
	}
}

func TestPulseUnresolvedUnitPermissions(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	for _, pulls := range []bool{true, false} {
		q := activities_model.PulseQuery{RepoID: 1, Since: 960000000, Access: activities_model.PulseAccess{Issues: !pulls, Pulls: pulls}}
		summary, err := q.Summary(ctx)
		require.NoError(t, err)
		require.NotNil(t, summary.Unresolved)
		page, err := q.Detail(ctx, "unresolved", 1, 20)
		require.NoError(t, err)
		assert.Equal(t, *summary.Unresolved, page.Total)
		require.NotEmpty(t, page.Items)
		for _, item := range page.Items {
			assert.Equal(t, pulls, item.IsPull)
		}
		if pulls {
			assert.Nil(t, summary.ActiveIssues)
			assert.Nil(t, summary.New)
		} else {
			assert.Nil(t, summary.Merged)
		}
	}
}
