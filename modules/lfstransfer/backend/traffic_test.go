// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package backend

import (
	"testing"

	"github.com/charmbracelet/git-lfs-transfer/transfer"
	"github.com/stretchr/testify/require"
)

func TestTrafficSSHObjectDirection(t *testing.T) {
	upload := &GiteaBackend{op: transfer.UploadOperation}
	_, _, err := upload.Download("oid", nil)
	require.ErrorIs(t, err, transfer.ErrForbidden)
	require.ErrorIs(t, upload.Upload("oid", 1, nil, nil), ErrMissingID)

	download := &GiteaBackend{op: transfer.DownloadOperation}
	require.ErrorIs(t, download.Upload("oid", 1, nil, nil), transfer.ErrForbidden)
	_, _, err = download.Download("oid", nil)
	require.ErrorIs(t, err, ErrMissingID)
}
