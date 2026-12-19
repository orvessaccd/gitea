// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"errors"
	"fmt"

	auth_model "gitea.dev/models/auth"
	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

type IdentitySource struct {
	ID   int64
	Name string
}

// IdentitySources exposes display names only. Provider configuration stays under site administration.
func IdentitySources(ctx context.Context) ([]*IdentitySource, error) {
	var result []*IdentitySource
	err := db.GetEngine(ctx).Table("login_source").Where("is_active = ? AND type = ?", true, auth_model.OAuth2).
		Cols("id", "name").Asc("name").Find(&result)
	return result, err
}

func syncEnterpriseIdentities(ctx context.Context, enterpriseID int64) (string, error) {
	policy, err := enterprise_model.GetSecurityPolicy(ctx, enterpriseID)
	if err != nil {
		return "", err
	}
	if policy.LoginSourceID == 0 {
		return "", ErrIdentitySource
	}
	total, linked, err := enterprise_model.SyncIdentitySnapshot(ctx, enterpriseID, policy.LoginSourceID)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("source=%d linked=%d members=%d", policy.LoginSourceID, linked, total), nil
}

func SyncIdentities(ctx context.Context, actor *user_model.User, enterpriseID int64) error {
	return securityChange(ctx, actor, enterpriseID, "security.identities.sync", func(ctx context.Context) (string, error) {
		return syncEnterpriseIdentities(ctx, enterpriseID)
	})
}

// SyncAllIdentities reconciles the results of Gitea's site-wide external user sync.
// These snapshots do not grant enterprise membership or promote users.
func SyncAllIdentities(ctx context.Context) error {
	ids, err := db.FindIDs(ctx, "enterprise_security_policy", "enterprise_id", builder.Gt{"login_source_id": 0})
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := db.WithTx(ctx, func(ctx context.Context) error {
			if _, err := enterprise_model.Lock(ctx, id); err != nil {
				return err
			}
			detail, err := syncEnterpriseIdentities(ctx, id)
			if err != nil {
				return err
			}
			return enterprise_model.Log(ctx, id, 0, "security.identities.sync", detail)
		})
		if err != nil && !errors.Is(err, util.ErrNotExist) && !errors.Is(err, ErrIdentitySource) {
			failures = append(failures, fmt.Errorf("enterprise %d: %w", id, err))
		}
	}
	return errors.Join(failures...)
}
