// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"sync/atomic"

	"gitea.dev/models/db"
	"gitea.dev/modules/log"
)

var legacyEnterpriseName atomic.Bool

// DetectWebPrefix preserves existing accounts and aliases on upgraded sites.
func DetectWebPrefix(ctx context.Context) error {
	for _, table := range []string{"user", "user_redirect"} {
		found, err := db.GetEngine(ctx).Table(table).Where("lower_name = ?", "enterprise").Exist()
		if err != nil {
			return err
		}
		if found {
			legacyEnterpriseName.Store(true)
			log.Warn("Existing Enterprise name in %s. Keeping its URLs and serving enterprises under %s", table, WebPrefix())
			return nil
		}
	}
	legacyEnterpriseName.Store(false)
	return nil
}

// WebPrefix returns the route prefix without the site's sub-URL.
func WebPrefix() string {
	if legacyEnterpriseName.Load() {
		return "/-/enterprise"
	}
	return "/Enterprise"
}
