// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"testing"
	"time"

	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/optional"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"
	"gitea.dev/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKeepLatestAttemptArtifacts(t *testing.T) {
	arts := []*ActionArtifact{
		{ID: 1, RunAttemptID: 1, ArtifactName: "inherited"},
		{ID: 2, RunAttemptID: 1, ArtifactName: "shadowed", ArtifactPath: "a.txt"},
		{ID: 3, RunAttemptID: 1, ArtifactName: "shadowed", ArtifactPath: "b.txt"},
		{ID: 4, RunAttemptID: 2, ArtifactName: "shadowed", ArtifactPath: "c.txt"},
		{ID: 5, RunAttemptID: 2, ArtifactName: "own"},
	}

	// the whole "shadowed" group of attempt 1 is dropped, its multi-file rows must not mix with attempt 2
	var ids []int64
	for _, art := range keepLatestAttemptArtifacts(arts) {
		ids = append(ids, art.ID)
	}
	assert.Equal(t, []int64{1, 4, 5}, ids)
}

func TestArtifactExpiry(t *testing.T) {
	defer timeutil.MockSet(time.Unix(1_000_000_000, 0))()
	now := timeutil.TimeStampNow()
	days := func(n int64) timeutil.TimeStamp { return now.Add(n * timeutil.Day) }
	requested := optional.Some[timeutil.TimeStamp]

	defer test.MockVariableValue(&setting.Actions.ArtifactRetentionDays, 90)()
	assert.Equal(t, days(90), artifactExpiry(optional.None[timeutil.TimeStamp](), 0))
	assert.Equal(t, days(5), artifactExpiry(requested(days(5)), 0))
	assert.Equal(t, days(1), artifactExpiry(requested(days(-2)), 0), "runner clock behind must not expire the artifact at once")
	assert.Equal(t, days(90), artifactExpiry(requested(days(1000)), 0), "runner must not exceed the instance retention")
	assert.Equal(t, days(90), artifactExpiry(requested(days(1000)), 120))
	assert.Equal(t, days(4), artifactExpiry(requested(days(7)), 4))
	assert.Equal(t, days(2), artifactExpiry(requested(days(2)), 4))

	setting.Actions.ArtifactRetentionDays = 0
	assert.Equal(t, artifactKeepForever, artifactExpiry(optional.None[timeutil.TimeStamp](), 0))
	assert.Equal(t, days(1000), artifactExpiry(requested(days(1000)), 0))
	assert.Equal(t, days(1), artifactExpiry(requested(now), 0))
	assert.Equal(t, days(3), artifactExpiry(optional.None[timeutil.TimeStamp](), 3))
}

func TestActionRetentionAtCreation(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	defer timeutil.MockSet(time.Date(2026, 7, 9, 10, 0, 0, 0, time.UTC))()
	defer test.MockVariableValue(&setting.Actions.LogRetentionDays, 0)()
	defer test.MockVariableValue(&setting.Actions.ArtifactRetentionDays, 0)()
	run := quotaRun(t, 1)
	runner := quotaRunner("retention")
	require.NoError(t, CreateRunner(ctx, runner))
	create := func(name string) (*ActionTask, *ActionArtifact) {
		t.Helper()
		require.NoError(t, InsertRunJob(ctx, quotaJob(run, name)))
		task := claimQuotaTask(t, runner)
		art, err := CreateArtifact(ctx, task, name, "build.zip", optional.None[timeutil.TimeStamp]())
		require.NoError(t, err)
		return task, art
	}
	apply := func(n int64) {
		t.Helper()
		for _, resource := range []string{"artifact_bytes", "log_bytes"} {
			require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: run.OwnerID, Resource: resource, Mode: "track", RetentionDays: n}, "retention"))
		}
	}
	original, unbounded := create("unbounded")
	require.EqualValues(t, -1, original.LogRetentionDays)
	require.Zero(t, unbounded.ExpiredUnix)
	apply(7)
	limited, week := create("weekly")
	assert.EqualValues(t, 7, limited.LogRetentionDays)
	assert.Equal(t, timeutil.TimeStampNow().Add(7*timeutil.Day), week.ExpiredUnix)
	apply(1)
	day, newArtifact := create("daily")
	assert.EqualValues(t, 1, day.LogRetentionDays)
	assert.Equal(t, timeutil.TimeStampNow().Add(timeutil.Day), newArtifact.ExpiredUnix)
	assert.EqualValues(t, 7, unittest.AssertExistsAndLoadBean(t, &ActionTask{ID: limited.ID}).LogRetentionDays)
	assert.Equal(t, week.ExpiredUnix, unittest.AssertExistsAndLoadBean(t, &ActionArtifact{ID: week.ID}).ExpiredUnix)
	assert.EqualValues(t, -1, unittest.AssertExistsAndLoadBean(t, &ActionTask{ID: original.ID}).LogRetentionDays)
	assert.Zero(t, unittest.AssertExistsAndLoadBean(t, &ActionArtifact{ID: unbounded.ID}).ExpiredUnix)
	apply(30)
	setting.Actions.LogRetentionDays = 2
	setting.Actions.ArtifactRetentionDays = 3
	site, siteArt := create("site")
	assert.EqualValues(t, 2, site.LogRetentionDays)
	assert.Equal(t, timeutil.TimeStampNow().Add(3*timeutil.Day), siteArt.ExpiredUnix)
}
