// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package packages

import (
	"strings"
	"testing"

	"gitea.dev/models/db"
	packages_model "gitea.dev/models/packages"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInventoryPackageObjectHistory(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	p := &packages_model.Package{OwnerID: 2, Name: "inventory", LowerName: "inventory", Type: packages_model.TypeGeneric}
	require.NoError(t, db.Insert(ctx, p))
	v, err := packages_model.GetOrInsertVersion(ctx, &packages_model.PackageVersion{PackageID: p.ID, CreatorID: 2, Version: "1", LowerVersion: "1"})
	require.NoError(t, err)
	blob := &packages_model.PackageBlob{Size: 12, HashMD5: strings.Repeat("1", 32), HashSHA1: strings.Repeat("1", 40), HashSHA256: strings.Repeat("1", 64), HashSHA512: strings.Repeat("1", 128)}
	require.NoError(t, db.Insert(ctx, blob))
	_, err = packages_model.TryInsertFile(ctx, &packages_model.PackageFile{VersionID: v.ID, BlobID: blob.ID, Name: "private-name", LowerName: "private-name"})
	require.NoError(t, err)
	require.NoError(t, DeletePackageVersionAndReferences(ctx, v))
	for _, tc := range []struct {
		resource, kind string
		id             int64
	}{
		{"package_count", "package_version", v.ID}, {"package_bytes", "package_blob", blob.ID},
	} {
		events, total, err := quota.ListEvents(ctx, quota.EventFilter{Account: quota.Account{OwnerID: 2}, Resource: tc.resource, ObjectKind: tc.kind, ObjectID: tc.id})
		require.NoError(t, err)
		require.EqualValues(t, 2, total)
		require.Len(t, events, 2)
		assert.Equal(t, events[0].Amount, -events[1].Amount)
		for _, event := range events {
			assert.NotContains(t, event.Key, "private-name")
		}
	}
}
