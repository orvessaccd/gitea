// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package structs

import "time"

// QuotaTrafficEvent describes a completed transfer reported by an operator-controlled gateway or object store.
type QuotaTrafficEvent struct {
	// Use the same request ID when replaying a transfer or reporting it from another layer.
	// required: true
	RequestID string `json:"request_id" binding:"Required;MaxSize(128)"`
	// required: true
	OwnerID  int64 `json:"owner_id" binding:"Required"`
	RepoID   int64 `json:"repo_id,omitempty"`
	ActorID  int64 `json:"actor_id,omitempty"`
	TaskID   int64 `json:"task_id,omitempty"`
	RunnerID int64 `json:"runner_id,omitempty"`
	// One of web, api, git_http, git_ssh, lfs, lfs_ssh, package, attachment, release, artifact, log, object or gateway.
	// required: true
	Source        string `json:"source" binding:"Required"`
	UploadBytes   int64  `json:"upload_bytes"`
	DownloadBytes int64  `json:"download_bytes"`
	// Transfer completion time in RFC 3339 format.
	// required: true
	At    time.Time `json:"at"`
	Start time.Time `json:"start,omitzero"`
}

// QuotaHealth summarizes site-wide metering. A zero last event timestamp means no events have been recorded.
type QuotaHealth struct {
	LastEventUnix       int64 `json:"last_event_unix"`
	ActiveReservations  int64 `json:"active_reservations"`
	ExpiredReservations int64 `json:"expired_reservations"`
	PendingAlerts       int64 `json:"pending_alerts"`
	// Traffic counters describe the current process only.
	ExternalTraffic       bool  `json:"external_traffic"`
	TrafficFailures       int64 `json:"traffic_failures"`
	LastTrafficImportUnix int64 `json:"last_traffic_import_unix"`
	LastTrafficRecordUnix int64 `json:"last_traffic_record_unix"`
}

// QuotaUsageSummary describes a user, organization or enterprise for one billing month.
type QuotaUsageSummary struct {
	OwnerID      int64 `json:"owner_id,omitempty"`
	EnterpriseID int64 `json:"enterprise_id,omitempty"`
	// Active assignment at the end of the requested month or at the current time.
	Plan          string       `json:"plan,omitempty"`
	PlanExpiresAt *time.Time   `json:"plan_expires_at,omitempty"`
	Usage         []QuotaUsage `json:"usage"`
}

// QuotaUsage uses base units (seconds, bytes, byte-seconds or counts).
type QuotaUsage struct {
	Resource string `json:"resource"`
	Month    string `json:"month"`
	Zone     string `json:"zone"`
	Monthly  bool   `json:"monthly"`
	// Effective rule, including the distinction between disabled, hard, soft, notify, track and unlimited.
	Mode string `json:"mode"`
	Used int64  `json:"used"`
	// Decimal amount in base units, including values too large for a signed 64-bit integer.
	UsedExact     string `json:"used_exact"`
	RawUsed       int64  `json:"raw_used"`
	Peak          int64  `json:"peak"`
	Reserved      int64  `json:"reserved"`
	ReservedExact string `json:"reserved_exact,omitempty"`
	// Limit and remaining are -1 for unlimited resources.
	Limit                int64  `json:"limit"`
	LimitExact           string `json:"limit_exact,omitempty"`
	Remaining            int64  `json:"remaining"`
	RemainingExact       string `json:"remaining_exact,omitempty"`
	SharedRemaining      int64  `json:"shared_remaining"`
	SharedRemainingExact string `json:"shared_remaining_exact,omitempty"`
	SharedHard           bool   `json:"shared_hard"`
	Hard                 bool   `json:"hard"`
	// Effective quota ceiling in bytes per object or raw seconds per job. Zero means no extra ceiling.
	ItemLimit int64 `json:"item_limit"`
	// Effective retention ceiling in days for new artifacts or logs. Zero means no extra ceiling.
	RetentionDays int64      `json:"retention_days"`
	PolicyVersion string     `json:"policy_version"`
	PeriodStart   time.Time  `json:"period_start"`
	ResetAt       time.Time  `json:"reset_at"`
	MeteredSince  *time.Time `json:"metered_since,omitempty"`
}

// QuotaEvent is a single ledger entry in the selected account's usage history.
type QuotaEvent struct {
	// Zero identifies an in-progress storage interval. Only settled entries can be reversed.
	ID           int64  `json:"id"`
	Key          string `json:"key"`
	OwnerID      int64  `json:"owner_id,omitempty"`
	EnterpriseID int64  `json:"enterprise_id,omitempty"`
	// Enterprise pool adjustment that does not change the child organization's usage.
	ParentOnly bool  `json:"parent_only"`
	RepoID     int64 `json:"repo_id,omitempty"`
	ActorID    int64 `json:"actor_id,omitempty"`
	RunnerID   int64 `json:"runner_id,omitempty"`
	TaskID     int64 `json:"task_id,omitempty"`
	// Stable object type and numeric ID. Empty and zero for aggregates or unknown objects.
	ObjectKind string `json:"object_kind"`
	ObjectID   int64  `json:"object_id"`
	// One for the first run, zero if unknown.
	Attempt int64 `json:"attempt"`
	// site, self, or empty if unknown.
	RunnerClass     string     `json:"runner_class"`
	Month           string     `json:"month"`
	Resource        string     `json:"resource"`
	Source          string     `json:"source"`
	Amount          int64      `json:"amount"`
	AmountExact     string     `json:"amount_exact"`
	RawAmount       int64      `json:"raw_amount"`
	MultiplierMilli int64      `json:"multiplier_milli"`
	PolicyVersion   string     `json:"policy_version"`
	At              time.Time  `json:"at"`
	Start           *time.Time `json:"start,omitempty"`
}

// AddQuotaEventOption records previously unmetered consumption, using a stable key for retries.
type AddQuotaEventOption struct {
	// required: true
	Key string `json:"key" binding:"Required;MaxSize(128)"`
	// User who consumed the resource. Omit or set to zero if unknown. Must be the account owner or a current organization or enterprise member.
	ActorID int64 `json:"actor_id,omitempty"`
	// A monthly resource, such as runner_seconds or download_bytes.
	// required: true
	Resource string `json:"resource" binding:"Required"`
	// Positive amount in base units. Required unless amount_exact is provided.
	Amount int64 `json:"amount"`
	// Positive storage_byte_seconds only. Up to 48 decimal digits. Overrides amount.
	AmountExact string `json:"amount_exact,omitempty"`
	// When this usage occurred, in RFC 3339 format.
	// required: true
	At time.Time `json:"at"`
	// required: true
	Reason string `json:"reason" binding:"Required;MaxSize(255)"`
}

// ReverseQuotaEventOption cancels one ledger entry without deleting history.
type ReverseQuotaEventOption struct {
	// required: true
	Reason string `json:"reason" binding:"Required;MaxSize(255)"`
}

// RecalculateQuotaOption rebuilds one account's monthly balances from the recorded events.
type RecalculateQuotaOption struct {
	// Billing month in YYYY-MM format.
	// required: true
	Month string `json:"month" binding:"Required"`
	// required: true
	Reason string `json:"reason" binding:"Required;MaxSize(255)"`
}

// QuotaPolicy defines a resource rule for a specific scope or named site template.
type QuotaPolicy struct {
	ID           int64  `json:"id"`
	OwnerID      int64  `json:"owner_id,omitempty"`
	EnterpriseID int64  `json:"enterprise_id,omitempty"`
	Plan         string `json:"plan,omitempty"`
	Resource     string `json:"resource"`
	Mode         string `json:"mode"`
	Limit        int64  `json:"limit"`
	LimitExact   string `json:"limit_exact,omitempty"`
	// Per-object bytes or per-job raw runner seconds. Zero means no extra ceiling.
	ItemLimit int64 `json:"item_limit"`
	// Maximum retention for new artifacts or logs. Zero means no extra ceiling.
	RetentionDays int64     `json:"retention_days"`
	Share         int64     `json:"share"`
	ShareExact    string    `json:"share_exact,omitempty"`
	Thresholds    string    `json:"thresholds"`
	WebhookID     int64     `json:"webhook_id"`
	Revision      int64     `json:"revision"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// SetQuotaPolicyOption replaces one rule. Set mode to inherit to remove the override.
type SetQuotaPolicyOption struct {
	// hard, soft, notify, disabled, unlimited, track or inherit.
	// required: true
	Mode string `json:"mode" binding:"Required"`
	// Required for hard, soft and notify unless limit_exact is supplied. Zero is an explicit limit.
	Limit *int64 `json:"limit"`
	// For storage_byte_seconds only. Up to 48 decimal digits. Overrides limit.
	LimitExact string `json:"limit_exact,omitempty"`
	// Maximum size in bytes per Git blob, LFS object, package file, attachment, release asset or artifact.
	// For runner_seconds, maximum raw duration of one job in seconds. Omit to preserve, set zero to clear.
	ItemLimit *int64 `json:"item_limit,omitempty"`
	// Maximum days to retain new artifacts or logs. Omit to preserve, set zero to clear.
	RetentionDays *int64 `json:"retention_days,omitempty"`
	// Protected minimum, only for an organization in an enterprise.
	Share int64 `json:"share"`
	// For storage_byte_seconds only. Up to 48 decimal digits. Overrides share.
	ShareExact string `json:"share_exact,omitempty"`
	// Comma-separated percentages.
	Thresholds string `json:"thresholds"`
	// ID of an active system webhook that accepts all events. Zero disables webhook alerts.
	WebhookID int64 `json:"webhook_id"`
	// Template name, only for site rules.
	Plan string `json:"plan"`
	// required: true
	Reason string `json:"reason" binding:"Required;MaxSize(255)"`
}

// AssignQuotaPlanOption sets or removes the template assigned to an account.
type AssignQuotaPlanOption struct {
	// Pass an empty string to remove an existing assignment.
	// required: true
	Plan      *string    `json:"plan"`
	ExpiresAt *time.Time `json:"expires_at"`
	// required: true
	Reason string `json:"reason" binding:"Required;MaxSize(255)"`
}

// QuotaGrant is a direct allowance adjustment or temporary exemption.
type QuotaGrant struct {
	ID           int64      `json:"id"`
	OwnerID      int64      `json:"owner_id,omitempty"`
	EnterpriseID int64      `json:"enterprise_id,omitempty"`
	ActorID      int64      `json:"actor_id"`
	ReviewerID   int64      `json:"reviewer_id,omitempty"`
	Resource     string     `json:"resource"`
	Amount       int64      `json:"amount"`
	AmountExact  string     `json:"amount_exact,omitempty"`
	Exempt       bool       `json:"exempt"`
	Status       string     `json:"status"`
	Reason       string     `json:"reason"`
	ReviewReason string     `json:"review_reason,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	ReviewedAt   *time.Time `json:"reviewed_at,omitempty"`
}

// CreateQuotaGrantOption applies a direct quota adjustment or temporary exemption.
type CreateQuotaGrantOption struct {
	// required: true
	Resource string `json:"resource" binding:"Required"`
	Amount   int64  `json:"amount"`
	// For storage_byte_seconds only. Up to 48 decimal digits, negative only for a direct adjustment. Overrides amount.
	AmountExact string `json:"amount_exact,omitempty"`
	// Exemptions require an expiry.
	Exempt    bool       `json:"exempt"`
	ExpiresAt *time.Time `json:"expires_at"`
	// Set to true to apply immediately. Omitted or false values are rejected.
	// enum: [true]
	// required: true
	Direct bool `json:"direct"`
	// required: true
	Reason string `json:"reason" binding:"Required;MaxSize(255)"`
}

// ReviewQuotaGrantOption revokes an active direct quota adjustment or exemption.
type ReviewQuotaGrantOption struct {
	// Must be revoked.
	// enum: ["revoked"]
	// required: true
	Decision string `json:"decision" binding:"Required"`
	// required: true
	Reason string `json:"reason" binding:"Required;MaxSize(255)"`
}

// QuotaPolicyChange is an immutable record of a management operation.
type QuotaPolicyChange struct {
	ID           int64     `json:"id"`
	OwnerID      int64     `json:"owner_id,omitempty"`
	EnterpriseID int64     `json:"enterprise_id,omitempty"`
	ActorID      int64     `json:"actor_id"`
	Action       string    `json:"action"`
	Resource     string    `json:"resource"`
	Before       string    `json:"before"`
	After        string    `json:"after"`
	Reason       string    `json:"reason"`
	CreatedAt    time.Time `json:"created_at"`
	// When the change takes effect. A correction can apply to an earlier billing period.
	EffectiveAt time.Time `json:"effective_at"`
}

// QuotaRunnerRate is a runner billing multiplier.
type QuotaRunnerRate struct {
	ID              int64  `json:"id"`
	GroupID         int64  `json:"group_id"`
	Label           string `json:"label"`
	SelfHosted      bool   `json:"self_hosted"`
	MultiplierMilli int64  `json:"multiplier_milli"`
}

// SetQuotaRunnerRateOption replaces a rate for one runner group, label and hosting type.
type SetQuotaRunnerRateOption struct {
	// Zero matches all groups.
	GroupID int64 `json:"group_id"`
	// An empty label matches all labels.
	Label      string `json:"label"`
	SelfHosted bool   `json:"self_hosted"`
	// Thousandths of the rate. Zero tracks time only, 1000 charges the actual duration.
	// required: true
	MultiplierMilli *int64 `json:"multiplier_milli"`
	// required: true
	Reason string `json:"reason" binding:"Required;MaxSize(255)"`
}

// DeleteQuotaRunnerRateOption documents the reason for removing a rate.
type DeleteQuotaRunnerRateOption struct {
	// required: true
	Reason string `json:"reason" binding:"Required;MaxSize(255)"`
}
