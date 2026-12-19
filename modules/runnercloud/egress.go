// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runnercloud

import (
	"context"
	"errors"
	"time"
)

// EgressPoint is the provider's outbound byte count for a UTC minute.
// Missing points are not interchangeable with an observed zero.
type EgressPoint struct {
	StartUnix int64
	Bytes     int64
}

var ErrEgressDenied = errors.New("cloud monitoring access denied")

// EgressProvider retrieves [from, until) for an independent purchase-cost
// check. Provider monitoring can lag behind the VM's enforced counter.
type EgressProvider interface {
	Egress(ctx context.Context, region, instanceID string, from, until time.Time) ([]EgressPoint, error)
}
