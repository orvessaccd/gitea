// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

// ReleaseReason describes why a running task relinquished its instance.
// Only ReasonPlatformTimeout can provide evidence for a runtime extension.
const (
	ReasonCompleted       = "completed"
	ReasonCancelled       = "cancelled"
	ReasonPlatformTimeout = "platform_timeout"
	ReasonTaskTimeout     = "task_timeout"
	ReasonInterrupted     = "interrupted"
	ReasonLost            = "lost"
)
