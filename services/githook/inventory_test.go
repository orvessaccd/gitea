// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package githook

import (
	"os"
	"testing"

	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/private"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInventoryGitPreReceive(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	require.NoError(t, quota.ReconcileOwner(ctx, repo.OwnerID))
	account := quota.Account{OwnerID: repo.OwnerID}
	before, err := quota.GetUsage(ctx, account, "git_bytes", "")
	require.NoError(t, err)
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: repo.OwnerID, Resource: "git_bytes", Mode: "hard", Limit: before.Used + 32}, "test"))
	// A final pre-receive batch may have no refs if earlier batches were full.
	opts := &ReceiveOptions{Repo: repo, HookOptions: private.HookOptions{QuotaPushID: "one", QuarantineSize: 32}}
	require.NoError(t, PreReceive(ctx, opts))
	require.NoError(t, PreReceive(ctx, opts))
	reserved, err := quota.GetUsage(ctx, account, "git_bytes", "")
	require.NoError(t, err)
	assert.EqualValues(t, 32, reserved.Reserved)
	other := *opts
	other.QuotaPushID = "two"
	require.ErrorIs(t, PreReceive(ctx, &other), util.ErrPermissionDenied)
	other.QuarantineSize = 0
	require.NoError(t, PreReceive(ctx, &other), "a delete with no new objects must still work")
	require.NoError(t, quota.Release(ctx, opts.pushReservationKey()))
	other.QuarantineSize = 32
	require.NoError(t, PreReceive(ctx, &other))
}

func TestInventoryGitBlobLimit(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	gitRepo, err := git.OpenRepository(ctx, repo)
	require.NoError(t, err)
	defer gitRepo.Close()
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: repo.OwnerID, Resource: "git_bytes", Mode: "track", ItemLimit: 3}, "test"))
	quarantine := t.TempDir()
	writeBlob := func(data string) {
		t.Helper()
		_, _, err := gitcmd.NewCommand("hash-object", "-w", "--stdin").WithRepo(repo).WithEnv(append(os.Environ(), private.GitObjectDirectory+"="+quarantine)).WithStdinBytes(data).RunStdString(ctx)
		require.NoError(t, err)
	}
	opts := &ReceiveOptions{Repo: repo, GitRepo: gitRepo, HookOptions: private.HookOptions{GitQuarantinePath: quarantine, QuarantineSize: 1}}
	writeBlob("abc")
	require.NoError(t, PreReceive(ctx, opts), "existing repository blobs must be ignored")
	writeBlob("abcd")
	require.ErrorIs(t, PreReceive(ctx, opts), util.ErrPermissionDenied)
}
