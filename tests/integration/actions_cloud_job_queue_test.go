// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"fmt"
	"net/http"
	"testing"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestActionsCloudJobQueue(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	ctx := t.Context()
	run := &actions_model.ActionRun{RepoID: 1, OwnerID: 2, Index: 8891, Status: actions_model.StatusWaiting}
	require.NoError(t, db.Insert(ctx, run))
	add := func(name string) *actions_model.ActionRunJob {
		job := &actions_model.ActionRunJob{RunID: run.ID, RepoID: 1, Name: name, RunsOn: []string{"shared-linux"}, Status: actions_model.StatusWaiting}
		require.NoError(t, db.Insert(ctx, job))
		return job
	}
	cloud := add("prepared-environment")
	other := add("ordinary-runner")
	require.NoError(t, db.Insert(ctx, &cloudrunner.Lease{
		RepoID: 1, JobID: cloud.ID, OwnerID: 2, PoolID: 1, AccountID: 1, State: cloudrunner.StateBooting,
		Provider: "private-provider", Name: "private-instance", Token: "private-token", LastError: "private-error",
		EgressLimitBytes: 2_000_000_000, EgressBytes: 50_000_000, EgressReportedUnix: 100,
		EgressCostMicros: 987654, EgressTokenHash: "private-hash",
	}))
	session := loginUser(t, "user2")
	for _, suffix := range []string{"", "?refresh=1"} {
		resp := session.MakeRequest(t, NewRequest(t, http.MethodGet, "/user2/repo1/actions/job_queue"+suffix), http.StatusOK)
		body := resp.Body.String()
		assert.NotContains(t, body, "private-provider")
		assert.NotContains(t, body, "private-instance")
		assert.NotContains(t, body, "private-token")
		assert.NotContains(t, body, "private-error")
		assert.NotContains(t, body, "private-hash")
		doc := NewHTMLParser(t, resp.Body)
		jobLink := func(job *actions_model.ActionRunJob) string {
			return fmt.Sprintf(`#actions-job-queue a[href="/user2/repo1/actions/runs/%d/jobs/%d"]`, run.ID, job.ID)
		}
		row := doc.Find(jobLink(cloud)).Closest("tr")
		require.Equal(t, 1, row.Length())
		assert.Contains(t, row.Text(), "Cloud runner")
		assert.Contains(t, row.Text(), "Preparing the environment")
		assert.Contains(t, row.Text(), "50 MB of 2 GB per runner")
		assert.NotContains(t, row.Text(), "987654")
		assert.Equal(t, 1, row.Find(`a[href="/-/prices"]`).Length())
		assert.Empty(t, doc.Find(jobLink(other)).Nodes)
		assert.Contains(t, doc.Find("#actions-job-queue tbody").Text(), other.Name)
	}
}
