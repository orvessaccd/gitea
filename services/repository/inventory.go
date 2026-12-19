// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"

	"gitea.dev/models/quota"
)

// Transferring or deleting a repository can change the first chargeable LFS
// reference in other repositories, so remeasure each affected owner's shares.
func refreshRepositoryInventory(ctx context.Context, ownerID, repoID, actorID int64, enforce bool) error {
	origin := quota.Event{OwnerID: ownerID, RepoID: repoID, ActorID: actorID, ObjectKind: "repository", ObjectID: repoID}
	if err := quota.RefreshInventoryFor(ctx, origin, enforce, "repositories", "git_bytes"); err != nil {
		return err
	}
	return quota.RefreshInventory(ctx, ownerID, actorID, enforce,
		"lfs_bytes", "attachment_bytes", "release_bytes", "attachment_count", "release_count", "artifact_bytes", "log_bytes")
}
