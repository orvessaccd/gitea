// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package attachment

import (
	"os"
	"strings"
	"testing"

	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/storage"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInventoryAttachmentUpload(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	require.NoError(t, quota.ReconcileOwner(ctx, repo.OwnerID))
	account := quota.Account{OwnerID: repo.OwnerID}
	before, err := quota.GetUsage(ctx, account, "attachment_count", "")
	require.NoError(t, err)
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: repo.OwnerID, Resource: "attachment_count", Mode: "hard", Limit: before.Used + 1}, "test"))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: repo.OwnerID, Resource: "attachment_bytes", Mode: "track", ItemLimit: 8}, "test"))

	for _, size := range []int64{9, -1} {
		attachment := &repo_model.Attachment{RepoID: repo.ID, Name: "oversize.txt"}
		body := strings.NewReader(strings.Repeat("a", 4096))
		_, err := NewAttachment(ctx, attachment, body, size)
		require.ErrorIs(t, err, quota.ErrExceeded)
		require.ErrorIs(t, err, util.ErrContentTooLarge)
		assert.GreaterOrEqual(t, body.Len(), 4096-9, "never consume the full oversized stream")
		_, err = storage.Attachments.Stat(attachment.RelativePath())
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
	created, err := NewAttachment(ctx, &repo_model.Attachment{RepoID: repo.ID, Name: "ok.txt"}, strings.NewReader("12345678"), -1)
	require.NoError(t, err)
	_, err = NewAttachment(ctx, &repo_model.Attachment{RepoID: repo.ID, Name: "denied.txt"}, strings.NewReader("x"), 1)
	require.ErrorIs(t, err, quota.ErrExceeded)
	require.NoError(t, repo_model.DeleteAttachment(ctx, created, true))
	events, total, err := quota.ListEvents(ctx, quota.EventFilter{Account: account, Resource: "attachment_count", ObjectKind: "attachment", ObjectID: created.ID})
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	for _, event := range events {
		assert.NotContains(t, event.Key, created.UUID)
		assert.Equal(t, created.ID, event.ObjectID)
	}
	after, err := quota.GetUsage(ctx, account, "attachment_count", "")
	require.NoError(t, err)
	assert.Equal(t, before.Used, after.Used)
	assert.Zero(t, after.Reserved)
}
