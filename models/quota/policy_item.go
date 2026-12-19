// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"
	"math"
	"time"

	"gitea.dev/modules/util"
)

// Durations must remain representable when scheduling cleanup or stopping a job.
const (
	MaxRetentionDays      = math.MaxInt64 / int64(24*time.Hour)
	MaxJobDurationSeconds = math.MaxInt64 / int64(time.Second)
)

func SupportsItemLimit(resource string) bool {
	switch resource {
	case "git_bytes", "lfs_bytes", "package_bytes", "attachment_bytes", "release_bytes", "artifact_bytes", "runner_seconds":
		return true
	}
	return false
}

func SupportsRetention(resource string) bool {
	return resource == "artifact_bytes" || resource == "log_bytes"
}

type ItemLimits struct {
	ItemLimit, RetentionDays int64
}

func smallerCeiling(current, candidate int64) int64 {
	if candidate > 0 && (current == 0 || candidate < current) {
		return candidate
	}
	return current
}

func (limits ItemLimits) withRules(rules policyRules) ItemLimits {
	for _, rule := range []*policyRule{rules.site, rules.child} {
		if rule != nil {
			limits.ItemLimit = smallerCeiling(limits.ItemLimit, rule.ItemLimit)
			limits.RetentionDays = smallerCeiling(limits.RetentionDays, rule.RetentionDays)
		}
	}
	return limits
}

// ItemPolicies loads all effective per-item constraints in a bounded number of queries.
func ItemPolicies(ctx context.Context, account Account) (map[string]ItemLimits, error) {
	return itemPolicies(ctx, account, "", time.Time{})
}

// ItemPoliciesAt uses the policies and organization membership in effect at the given instant.
func ItemPoliciesAt(ctx context.Context, account Account, at time.Time) (map[string]ItemLimits, error) {
	return itemPolicies(ctx, account, "", at)
}

func itemPolicies(ctx context.Context, account Account, resource string, at time.Time) (map[string]ItemLimits, error) {
	if !account.valid() {
		return nil, util.ErrInvalidArgument
	}
	now := nowUTC()
	if at.IsZero() {
		at = now
	}
	var parent int64
	var err error
	if at.Before(now) {
		parent, err = parentAt(ctx, account, at)
	} else {
		parent, err = currentParent(ctx, account)
	}
	if err != nil {
		return nil, err
	}
	limits := make(map[string]ItemLimits)
	for _, scope := range accounts(account, parent) {
		var s *policySnapshot
		if at.Before(now) {
			s, err = historicalRules(ctx, scope, parent, resource, at)
		} else {
			s, err = configuredPolicies(ctx, scope, resource, at)
		}
		if err != nil {
			return nil, err
		}
		for key, rules := range s.items {
			if next := limits[key].withRules(*rules); next != (ItemLimits{}) {
				limits[key] = next
			}
		}
	}
	return limits, nil
}

// ItemPolicy returns hard ceilings independent of aggregate allowances and grants.
// File sizes use bytes. A job timeout is measured in raw seconds, before runner multipliers.
func ItemPolicy(ctx context.Context, ownerID int64, resource string) (itemLimit, retentionDays int64, err error) {
	if !SupportsItemLimit(resource) && !SupportsRetention(resource) {
		return 0, 0, util.ErrInvalidArgument
	}
	limits, err := itemPolicies(ctx, Account{OwnerID: ownerID}, resource, time.Time{})
	if err != nil {
		return 0, 0, err
	}
	return limits[resource].ItemLimit, limits[resource].RetentionDays, nil
}

// CheckItem applies only to the incoming object. Native Gitea limits remain in force.
func CheckItem(ctx context.Context, ownerID int64, resource string, size int64) error {
	if size < 0 || !SupportsItemLimit(resource) {
		return util.ErrInvalidArgument
	}
	limit, _, err := ItemPolicy(ctx, ownerID, resource)
	if err != nil {
		return err
	}
	if limit > 0 && size > limit {
		return fmt.Errorf("%w: %s per-item limit %d, requested %d", ErrExceeded, resource, limit, size)
	}
	return nil
}
