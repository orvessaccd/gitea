// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

// Egress enforcement is independent of the platform runtime deadline.
const (
	ReasonEgressLimit  = "egress_limit"
	ReasonEgressDenied = "egress_denied"
)

// EgressReason reports the first recorded enforcement cause for a live
// instance. A late traffic report must not rewrite a completed task's result.
func EgressReason(lease *Lease) string {
	if lease.ReleaseReason == ReasonEgressLimit || lease.ReleaseReason == ReasonEgressDenied {
		return lease.ReleaseReason
	}
	if lease.EgressLimited {
		return ReasonEgressLimit
	}
	if lease.EgressDenied {
		return ReasonEgressDenied
	}
	return ""
}
