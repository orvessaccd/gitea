// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package notify

import (
	"context"

	repo_model "gitea.dev/models/repo"
)

// ReleaseWithdrawn lets internal caches discard a previously public release
// without sending draft contents to hooks or publishing a deletion event.
func ReleaseWithdrawn(ctx context.Context, rel *repo_model.Release) {
	defer recoverPanic()
	for _, notifier := range notifiers {
		if watcher, ok := notifier.(interface {
			ReleaseWithdrawn(context.Context, *repo_model.Release)
		}); ok {
			watcher.ReleaseWithdrawn(ctx, rel)
		}
	}
}
