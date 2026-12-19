// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInventoryGitQuarantine(t *testing.T) {
	root := t.TempDir()
	incoming := filepath.Join(root, "objects", "incoming-current")
	require.NoError(t, os.MkdirAll(incoming, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(incoming, "pending"), []byte("pending"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "objects", "live"), []byte("live"), 0o600))
	committed, err := CalcGitDirectorySize(root)
	require.NoError(t, err)
	assert.EqualValues(t, 4, committed)
	reserved, err := CalcGitDirectorySize(incoming)
	require.NoError(t, err)
	assert.EqualValues(t, 7, reserved)
}
