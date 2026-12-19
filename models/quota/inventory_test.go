// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	git_model "gitea.dev/models/git"
	packages_model "gitea.dev/models/packages"
	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/lfs"
	"gitea.dev/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func inventoryUsed(t *testing.T, ownerID int64, resource string) int64 {
	t.Helper()
	u, err := quota.GetUsage(t.Context(), quota.Account{OwnerID: ownerID}, resource, "")
	require.NoError(t, err)
	return u.Used
}

func assertInventoryHistory(t *testing.T, ownerID int64, resource, kind string, id int64) {
	t.Helper()
	events, total, err := quota.ListEvents(t.Context(), quota.EventFilter{Account: quota.Account{OwnerID: ownerID}, Resource: resource, ObjectKind: kind, ObjectID: id})
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.Len(t, events, 2)
	assert.Equal(t, events[0].Amount, -events[1].Amount)
}

func TestInventoryFirstWriteAndReconcile(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	const ownerID = 91001
	now := time.Date(2026, time.March, 2, 0, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(now)()
	r := &repo_model.Repository{OwnerID: ownerID, Name: "one", LowerName: "one", GitSize: 100, Status: repo_model.RepositoryBeingMigrated}
	require.NoError(t, db.Insert(ctx, r))
	attachment := &repo_model.Attachment{RepoID: r.ID, Size: 13, UUID: "540b187f-39d5-44d3-bb73-741139d05123"}
	require.NoError(t, db.Insert(ctx, attachment))
	require.NoError(t, repo_model.UpdateRepoSize(ctx, r.ID, 109, 0))
	assert.EqualValues(t, 1, inventoryUsed(t, ownerID, "repositories"))
	assert.EqualValues(t, 1, inventoryUsed(t, ownerID, "attachment_count"))
	assert.EqualValues(t, 122, inventoryUsed(t, ownerID, "storage_bytes"))
	info, err := quota.InventoryStatus(ctx, ownerID)
	require.NoError(t, err)
	assert.Equal(t, now.Unix(), info.StartedUnix)

	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: ownerID, Resource: "storage_bytes", Mode: "hard", Limit: 122}, "test"))
	require.ErrorIs(t, repo_model.UpdateRepoSize(ctx, r.ID, 110, 0), quota.ErrExceeded)
	assert.EqualValues(t, 109, inventoryUsed(t, ownerID, "git_bytes"))
	rel := &repo_model.Release{RepoID: r.ID, TagName: "inventory", LowerTagName: "inventory"}
	require.NoError(t, db.Insert(ctx, rel))
	releaseLimit := quota.Policy{OwnerID: ownerID, Resource: "release_count", Mode: "hard", Limit: 0}
	require.NoError(t, quota.SetPolicy(ctx, 1, releaseLimit, "test"))
	require.ErrorIs(t, repo_model.AddReleaseAttachments(ctx, rel.ID, []string{attachment.UUID}), quota.ErrExceeded)
	assert.EqualValues(t, 1, inventoryUsed(t, ownerID, "attachment_count"))
	releaseLimit.Limit = 1
	require.NoError(t, quota.SetPolicy(ctx, 1, releaseLimit, "test"))
	fileLimit := quota.Policy{OwnerID: ownerID, Resource: "release_bytes", Mode: "track", ItemLimit: 12}
	require.NoError(t, quota.SetPolicy(ctx, 1, fileLimit, "test"))
	require.ErrorIs(t, repo_model.AddReleaseAttachments(ctx, rel.ID, []string{attachment.UUID}), quota.ErrExceeded)
	fileLimit.ItemLimit = 13
	require.NoError(t, quota.SetPolicy(ctx, 1, fileLimit, "test"))
	require.NoError(t, repo_model.AddReleaseAttachments(ctx, rel.ID, []string{attachment.UUID}))
	assert.Zero(t, inventoryUsed(t, ownerID, "attachment_count"))
	assert.EqualValues(t, 1, inventoryUsed(t, ownerID, "release_count"))
	assert.Zero(t, inventoryUsed(t, ownerID, "attachment_bytes"))
	assert.EqualValues(t, 13, inventoryUsed(t, ownerID, "release_bytes"))
	require.NoError(t, repo_model.DeleteAttachmentsByRelease(ctx, rel.ID))
	assert.Zero(t, inventoryUsed(t, ownerID, "release_count"))
	assertInventoryHistory(t, ownerID, "release_count", "release_attachment", attachment.ID)
	assert.Zero(t, inventoryUsed(t, ownerID, "release_bytes"))
	defer timeutil.MockSet(now.Add(time.Hour))()
	require.NoError(t, db.DeleteByIDs[repo_model.Repository](ctx, r.ID))
	for range 2 {
		require.NoError(t, quota.ReconcileOwner(ctx, ownerID))
	}
	assert.Zero(t, inventoryUsed(t, ownerID, "repositories"))
	assert.Zero(t, inventoryUsed(t, ownerID, "storage_bytes"))
	assert.EqualValues(t, 109*3600, inventoryUsed(t, ownerID, "storage_byte_seconds"))
}

func TestInventoryLFSSharedReferences(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	const ownerID = 91002
	one := &repo_model.Repository{OwnerID: ownerID, Name: "one", LowerName: "one"}
	two := &repo_model.Repository{OwnerID: ownerID, Name: "two", LowerName: "two"}
	require.NoError(t, db.Insert(ctx, one, two))
	p := lfs.Pointer{Oid: strings.Repeat("3", 64), Size: 50}
	verified := 0
	store := func() error { verified++; return nil }
	limit := quota.Policy{OwnerID: ownerID, Resource: "lfs_bytes", Mode: "hard", Limit: 50, ItemLimit: 49}
	require.NoError(t, quota.SetPolicy(ctx, 1, limit, "test"))
	require.ErrorIs(t, git_model.StoreLFSObject(ctx, ownerID, one.ID, p, store), quota.ErrExceeded)
	limit.ItemLimit = 50
	require.NoError(t, quota.SetPolicy(ctx, 1, limit, "test"))
	for _, id := range []int64{one.ID, two.ID, one.ID} {
		require.NoError(t, git_model.StoreLFSObject(ctx, ownerID, id, p, store))
	}
	err := git_model.StoreLFSObject(ctx, ownerID, one.ID, lfs.Pointer{Oid: strings.Repeat("4", 64), Size: 1}, store)
	require.ErrorIs(t, err, quota.ErrExceeded)
	assert.Equal(t, 3, verified, "shared objects still require a proof, excess uploads must never be stored")
	assert.EqualValues(t, 50, inventoryUsed(t, ownerID, "lfs_bytes"))
	_, err = git_model.RemoveLFSMetaObjectByOid(ctx, one.ID, p.Oid)
	require.NoError(t, err)
	charge, err := quota.GetGauge(ctx, ownerID, two.ID, "lfs_bytes")
	require.NoError(t, err)
	assert.EqualValues(t, 50, charge)
	_, err = git_model.RemoveLFSMetaObjectByOid(ctx, two.ID, p.Oid)
	require.NoError(t, err)
	assert.Zero(t, inventoryUsed(t, ownerID, "storage_bytes"))
}

func TestInventoryPackageSharedLayers(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	const ownerID = 91003
	p := &packages_model.Package{OwnerID: ownerID, Name: "layers", LowerName: "layers", Type: packages_model.TypeContainer}
	require.NoError(t, db.Insert(ctx, p))
	blob := &packages_model.PackageBlob{Size: 321, HashMD5: strings.Repeat("1", 32), HashSHA1: strings.Repeat("1", 40), HashSHA256: strings.Repeat("1", 64), HashSHA512: strings.Repeat("1", 128)}
	require.NoError(t, db.Insert(ctx, blob))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: ownerID, Resource: "package_count", Mode: "hard", Limit: 2}, "test"))
	var files []*packages_model.PackageFile
	for _, v := range []string{"1", "2"} {
		version, err := packages_model.GetOrInsertVersion(ctx, &packages_model.PackageVersion{PackageID: p.ID, Version: v, LowerVersion: v})
		require.NoError(t, err)
		if v == "1" {
			limit := quota.Policy{OwnerID: ownerID, Resource: "package_bytes", Mode: "track", ItemLimit: 320}
			require.NoError(t, quota.SetPolicy(ctx, 1, limit, "test"))
			_, err := packages_model.TryInsertFile(ctx, &packages_model.PackageFile{VersionID: version.ID, BlobID: blob.ID, Name: "layer", LowerName: "layer"})
			require.ErrorIs(t, err, quota.ErrExceeded)
			limit.ItemLimit = 321
			require.NoError(t, quota.SetPolicy(ctx, 1, limit, "test"))
		}
		f, err := packages_model.TryInsertFile(ctx, &packages_model.PackageFile{VersionID: version.ID, BlobID: blob.ID, Name: "layer", LowerName: "layer"})
		require.NoError(t, err)
		files = append(files, f)
	}
	_, err := packages_model.GetOrInsertVersion(ctx, &packages_model.PackageVersion{PackageID: p.ID, Version: "3", LowerVersion: "3"})
	require.ErrorIs(t, err, quota.ErrExceeded)
	assert.EqualValues(t, 2, inventoryUsed(t, ownerID, "package_count"))
	assert.EqualValues(t, 321, inventoryUsed(t, ownerID, "package_bytes"))
	require.NoError(t, packages_model.DeleteFileByID(ctx, files[0].ID))
	assert.EqualValues(t, 321, inventoryUsed(t, ownerID, "package_bytes"))
	require.NoError(t, packages_model.DeleteFileByID(ctx, files[1].ID))
	assert.Zero(t, inventoryUsed(t, ownerID, "package_bytes"))
	assertInventoryHistory(t, ownerID, "package_bytes", "package_blob", blob.ID)
}

func TestInventoryActionsAndReservationRollback(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	const ownerID = 91004
	r := &repo_model.Repository{OwnerID: ownerID, Name: "one", LowerName: "one"}
	require.NoError(t, db.Insert(ctx, r))
	task := &actions_model.ActionTask{OwnerID: ownerID, RepoID: r.ID, LogSize: 21, TokenHash: "actions-inventory"}
	require.NoError(t, db.Insert(ctx, task))
	artifact := &actions_model.ActionArtifact{RepoID: r.ID, OwnerID: ownerID, RunID: 91004, Status: actions_model.ArtifactStatusUploadPending, FileSize: 100, FileCompressedSize: 49}
	require.NoError(t, db.Insert(ctx, artifact))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: ownerID, Resource: "storage_bytes", Mode: "hard", Limit: 70}, "test"))
	event := quota.Event{OwnerID: ownerID, RepoID: r.ID, Amount: 50, Source: "test", Key: "inventory:test", Resource: "artifact_bytes"}
	err := quota.WithUpload(ctx, event, func() error { t.Fatal("over-quota object must not be written"); return nil }, nil)
	require.ErrorIs(t, err, quota.ErrExceeded)
	event.Amount = 49
	storeErr := errors.New("storage failed")
	err = quota.WithUpload(ctx, event, func() error { return storeErr }, nil)
	require.ErrorIs(t, err, storeErr)
	err = quota.WithUpload(ctx, event, func() error { return nil }, func(context.Context) error { return storeErr })
	require.ErrorIs(t, err, storeErr)
	usage, err := quota.GetUsage(ctx, quota.Account{OwnerID: ownerID}, "storage_bytes", "")
	require.NoError(t, err)
	assert.Zero(t, usage.Reserved)
	artifact.Status = actions_model.ArtifactStatusUploadConfirmed
	for range 2 {
		require.NoError(t, actions_model.UpdateArtifact(ctx, artifact, "status"))
	}
	assert.EqualValues(t, 70, inventoryUsed(t, ownerID, "storage_bytes"))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: ownerID, Resource: "storage_bytes", Mode: "unlimited"}, "test"))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: ownerID, Resource: "artifact_bytes", Mode: "track", ItemLimit: 49}, "test"))
	second := &actions_model.ActionArtifact{RepoID: r.ID, OwnerID: ownerID, RunID: artifact.RunID, ArtifactPath: "other", FileSize: 1, Status: actions_model.ArtifactStatusUploadPending}
	require.NoError(t, db.Insert(ctx, second))
	second.Status = actions_model.ArtifactStatusUploadConfirmed
	require.ErrorIs(t, actions_model.UpdateArtifact(ctx, second, "status"), quota.ErrExceeded)
	assert.EqualValues(t, 49, inventoryUsed(t, ownerID, "artifact_bytes"))
	require.NoError(t, actions_model.SetArtifactExpired(ctx, artifact.ID))
	assertInventoryHistory(t, ownerID, "artifact_bytes", "artifact", artifact.ID)
	assert.EqualValues(t, 21, inventoryUsed(t, ownerID, "storage_bytes"))
	for range 2 {
		require.NoError(t, actions_model.ExpireTaskLog(ctx, task))
	}
	assert.Zero(t, inventoryUsed(t, ownerID, "storage_bytes"))
}
