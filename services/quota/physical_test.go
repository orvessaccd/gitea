// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/storage"
	"gitea.dev/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPhysicalLocalScan(t *testing.T) {
	objects := fstest.MapFS{
		"aa/bb/" + strings.Repeat("a", 60): {Data: []byte("object")},
		"aa/bb/" + strings.Repeat("b", 60): {Mode: fs.ModeSymlink, Data: []byte("elsewhere")},
		"tmp/upload-1":                     {Data: []byte("temporary")},
		"outside/backups/file":             {Data: []byte("unmanaged")},
	}
	row := &quota.Physical{Kind: "lfs"}
	require.NoError(t, scanLocal(t.Context(), objects, ".", row))
	assert.EqualValues(t, 1, row.Objects)
	assert.EqualValues(t, 6, row.StoredBytes)
	assert.EqualValues(t, 2, row.Skipped)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, scanLocal(ctx, objects, ".", row), context.Canceled)
	_, err := physicalRoot(".")
	require.ErrorIs(t, err, fs.ErrInvalid)
	assert.False(t, safeRepoName(".."))
	assert.False(t, safeRepoName("other/repo"))
}

type physicalRemote struct {
	storage.ObjectStorage
	calls int
}

func (s *physicalRemote) IterateObjects(_ string, visit func(string, storage.Object) error) error {
	s.calls++
	info, err := fs.Stat(fstest.MapFS{"object": {Data: []byte("remote")}}, "object")
	if err != nil {
		return err
	}
	return visit("00/11/"+strings.Repeat("0", 60), physicalRemoteObject{info: info})
}

type physicalRemoteObject struct {
	storage.Object
	info fs.FileInfo
}

func (o physicalRemoteObject) Stat() (fs.FileInfo, error) { return o.info, nil }

func TestPhysicalRemoteOptIn(t *testing.T) {
	ctx := t.Context()
	remote := &physicalRemote{}
	cfg := &setting.Storage{Type: setting.S3StorageType}
	src := physicalStore{"lfs", true, cfg, remote}
	assert.Equal(t, "unavailable", src.measure(ctx, true).State, "never walk the root of a bucket")
	cfg.S3Config.BasePath = "lfs/"
	assert.Equal(t, "external", src.measure(ctx, false).State)
	assert.Zero(t, remote.calls)
	row := src.measure(ctx, true)
	assert.Equal(t, "ready", row.State)
	assert.EqualValues(t, 6, row.StoredBytes)
	assert.Equal(t, 1, remote.calls)
	cfg.Type = setting.AzureBlobStorageType
	cfg.AzureBlobConfig.BasePath = "../elsewhere"
	assert.Equal(t, "unavailable", src.measure(ctx, true).State)
	assert.Equal(t, 1, remote.calls)
}

func TestPhysicalReconciliation(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	root := t.TempDir()
	defer test.MockVariableValue(&setting.RepoRootPath, root)()
	local := func() *setting.Storage { return &setting.Storage{Type: setting.LocalStorageType, Path: t.TempDir()} }
	defer test.MockVariableValue(&setting.Avatar.Storage, local())()
	defer test.MockVariableValue(&setting.RepoAvatar.Storage, local())()
	defer test.MockVariableValue(&setting.Attachment.Enabled, false)()
	defer test.MockVariableValue(&setting.LFS.StartServer, false)()
	defer test.MockVariableValue(&setting.Packages.Enabled, false)()
	defer test.MockVariableValue(&setting.Actions.Enabled, true)()
	defer test.MockVariableValue(&setting.Actions.ArtifactStorage, local())()
	defer test.MockVariableValue(&setting.Actions.LogStorage, local())()
	for _, repo := range []string{"repo1.git", "not-registered.git"} {
		dir := filepath.Join(root, "user2", repo)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "HEAD"), []byte("main"), 0o600))
	}
	require.NoError(t, db.Insert(ctx,
		&quota.Gauge{GroupID: 2, Resource: "git_bytes", Amount: 19},
		&quota.Gauge{GroupID: -9, Resource: "git_bytes", Amount: 19},
		&actions_model.ActionArtifact{
			RunID: 900, ArtifactName: "zipped", Status: actions_model.ArtifactStatusUploadConfirmed,
			ContentEncodingOrType: actions_model.ContentEncodingV3Gzip, FileSize: 98, FileCompressedSize: 44,
		},
		&actions_model.ActionArtifact{
			RunID: 901, ArtifactName: "expired", Status: actions_model.ArtifactStatusExpired,
			StoragePath: "1/1/2.chunk", FileSize: 31,
		},
	))
	require.NoError(t, ReconcilePhysical(ctx))
	rows, err := quota.LatestPhysical(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 9)
	byKind := map[string]*quota.Physical{}
	for _, row := range rows {
		byKind[row.Kind] = row
	}
	assert.EqualValues(t, 4, byKind["git"].StoredBytes)
	assert.EqualValues(t, 19, byKind["git"].LogicalBytes)
	assert.False(t, byKind["git"].LogicalKnown)
	assert.Equal(t, "disabled", byKind["lfs"].State)
	assert.EqualValues(t, 98, byKind["artifacts"].GzipInput)
	assert.EqualValues(t, 44, byKind["artifacts"].GzipStored)
	assert.EqualValues(t, 31, byKind["artifacts"].PendingBytes)
	require.NoError(t, quota.SavePhysical(ctx, rows[0].StartedNano-1, []*quota.Physical{{Kind: "stale"}}))
	rows, err = quota.LatestPhysical(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 9)
}
