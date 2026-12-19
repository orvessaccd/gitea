// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package v29

import (
	"context"

	"gitea.dev/modelmigration/base"
)

func AddResourceMetering(_ context.Context, x base.EngineMigration) error {
	type QuotaGrant struct {
		ID                                     int64 `xorm:"pk autoincr"`
		OwnerID                                int64 `xorm:"INDEX(scope) NOT NULL"`
		EnterpriseID                           int64 `xorm:"INDEX(scope) INDEX(pool) NOT NULL"`
		ActorID, ReviewerID                    int64
		Resource                               string `xorm:"VARCHAR(48) INDEX(scope) NOT NULL"`
		Status                                 string `xorm:"VARCHAR(16) INDEX(scope) NOT NULL"`
		Reason                                 string `xorm:"TEXT"`
		ReviewReason                           string `xorm:"TEXT"`
		Amount                                 int64
		AmountExact                            string `xorm:"VARCHAR(64)"`
		Exempt                                 bool
		CreatedUnix, ExpiresUnix, ReviewedUnix int64
	}
	type QuotaInventory struct {
		OwnerID                  int64 `xorm:"pk"`
		StartedUnix, CheckedUnix int64
	}
	type QuotaAccount struct {
		GroupID  int64 `xorm:"pk"`
		MaxIndex int64
	}
	type QuotaPeriod struct {
		ID                 int64  `xorm:"pk autoincr"`
		GroupID            int64  `xorm:"unique(cycle)"`
		Month              string `xorm:"'cycle_month' VARCHAR(7) unique(cycle)"`
		Zone               string `xorm:"VARCHAR(80)"`
		BeginUnix, EndUnix int64
	}
	type QuotaEvent struct {
		ID                                 int64  `xorm:"pk autoincr"`
		Key                                string `xorm:"'event_key' VARCHAR(255)"`
		Digest                             string `xorm:"CHAR(64) UNIQUE"`
		OwnerID                            int64  `xorm:"index(owner_period)"`
		EnterpriseID                       int64  `xorm:"index(pool_period)"`
		Month                              string `xorm:"'cycle_month' VARCHAR(7) index(owner_period) index(pool_period)"`
		Resource                           string `xorm:"VARCHAR(48) index(owner_period) index(pool_period)"`
		Source                             string `xorm:"VARCHAR(255)"`
		RepoID, ActorID, RunnerID          int64
		TaskID                             int64  `xorm:"INDEX"`
		ObjectKind                         string `xorm:"VARCHAR(32) INDEX(subject)"`
		ObjectID                           int64  `xorm:"INDEX(subject)"`
		Attempt                            int64
		RunnerClass                        string `xorm:"VARCHAR(16)"`
		Amount, RawAmount, MultiplierMilli int64
		AmountExact                        string `xorm:"VARCHAR(64)"`
		PolicyVersion                      string `xorm:"TEXT"`
		At                                 int64  `xorm:"'at_unix' INDEX"`
		Start                              int64  `xorm:"'start_unix'"`
		ParentOnly                         bool
	}
	type QuotaBalance struct {
		ID                                      int64  `xorm:"pk autoincr"`
		GroupID                                 int64  `xorm:"unique(account_period)"`
		Resource                                string `xorm:"VARCHAR(48) unique(account_period)"`
		Month                                   string `xorm:"'cycle_month' VARCHAR(7) unique(account_period)"`
		Opening, Used, RawUsed, Peak, FirstUnix int64
		UsedExact                               string `xorm:"VARCHAR(64)"`
	}
	type QuotaGauge struct {
		ID           int64  `xorm:"pk autoincr"`
		GroupID      int64  `xorm:"unique(item)"`
		RepoID       int64  `xorm:"unique(item)"`
		Resource     string `xorm:"VARCHAR(48) unique(item)"`
		EnterpriseID int64  `xorm:"index"`
		Amount, AsOf int64
	}
	type QuotaReservation struct {
		ID              int64  `xorm:"pk autoincr"`
		Key             string `xorm:"'event_key' VARCHAR(255)"`
		Digest          string `xorm:"CHAR(64) UNIQUE"`
		OwnerID         int64  `xorm:"index"`
		EnterpriseID    int64  `xorm:"index"`
		RepoID, ActorID int64
		Resource        string `xorm:"VARCHAR(48)"`
		Amount          int64
		AmountExact     string `xorm:"VARCHAR(64)"`
		ExpiresUnix     int64  `xorm:"index"`
	}
	type QuotaTransfer struct {
		ID                    int64 `xorm:"pk autoincr"`
		OwnerID               int64 `xorm:"index(owner_time)"`
		At                    int64 `xorm:"'at_unix' index(owner_time)"`
		FromID, ToID, ActorID int64
	}
	type QuotaPhysical struct {
		ID            int64 `xorm:"pk autoincr"`
		StartedNano   int64 `xorm:"INDEX"`
		CollectedUnix int64
		Kind          string `xorm:"VARCHAR(32)"`
		Backend       string `xorm:"VARCHAR(16)"`
		State         string `xorm:"VARCHAR(16)"`
		Objects       int64
		StoredBytes   int64
		LogicalBytes  int64
		LogicalKnown  bool
		PendingBytes  int64
		GzipInput     int64
		GzipStored    int64
		DatabaseBytes int64
		Skipped       int64
	}
	type QuotaPolicy struct {
		ID            int64  `xorm:"pk autoincr"`
		OwnerID       int64  `xorm:"UNIQUE(scope) NOT NULL"`
		EnterpriseID  int64  `xorm:"UNIQUE(scope) INDEX(pool) NOT NULL"`
		Resource      string `xorm:"VARCHAR(48) UNIQUE(scope) INDEX(pool) NOT NULL"`
		Plan          string `xorm:"'plan_name' VARCHAR(64) UNIQUE(scope) NOT NULL"`
		Mode          string `xorm:"VARCHAR(16) NOT NULL"`
		Limit         int64  `xorm:"'cap_value' NOT NULL"`
		LimitExact    string `xorm:"VARCHAR(64)"`
		ItemLimit     int64  `xorm:"NOT NULL DEFAULT 0"`
		RetentionDays int64  `xorm:"NOT NULL DEFAULT 0"`
		Share         int64  `xorm:"'protected_share' NOT NULL"`
		ShareExact    string `xorm:"VARCHAR(64)"`
		Thresholds    string `xorm:"VARCHAR(320)"`
		WebhookID     int64
		Revision      int64
		UpdatedUnix   int64
	}
	type QuotaPlanAssignment struct {
		ID           int64  `xorm:"pk autoincr"`
		OwnerID      int64  `xorm:"UNIQUE(scope) NOT NULL"`
		EnterpriseID int64  `xorm:"UNIQUE(scope) NOT NULL"`
		Plan         string `xorm:"'plan_name' VARCHAR(64) INDEX NOT NULL"`
		ExpiresUnix  int64
	}
	type QuotaPolicyChange struct {
		ID            int64 `xorm:"pk autoincr"`
		OwnerID       int64 `xorm:"INDEX(scope)"`
		EnterpriseID  int64 `xorm:"INDEX(scope) INDEX(pool)"`
		ActorID       int64
		CreatedUnix   int64 `xorm:"INDEX INDEX(scope) INDEX(pool)"`
		EffectiveUnix int64
		Action        string `xorm:"VARCHAR(96)"`
		Resource      string `xorm:"VARCHAR(48)"`
		Before        string `xorm:"'before_value' TEXT"`
		After         string `xorm:"'after_value' TEXT"`
		Reason        string `xorm:"TEXT"`
		SnapshotKind  string `xorm:"VARCHAR(12) INDEX(scope) INDEX(pool)"`
		SnapshotID    int64  `xorm:"INDEX(scope) INDEX(pool)"`
		Snapshot      string `xorm:"TEXT"`
	}
	type QuotaAlert struct {
		ID                               int64  `xorm:"pk autoincr"`
		OwnerID                          int64  `xorm:"UNIQUE(crossing) NOT NULL"`
		EnterpriseID                     int64  `xorm:"UNIQUE(crossing) NOT NULL"`
		Resource                         string `xorm:"VARCHAR(48) UNIQUE(crossing) NOT NULL"`
		Month                            string `xorm:"'cycle_month' VARCHAR(7) UNIQUE(crossing) NOT NULL"`
		Threshold                        int64  `xorm:"UNIQUE(crossing) NOT NULL"`
		Limit                            int64  `xorm:"'cap_value'"`
		LimitExact                       string `xorm:"VARCHAR(64)"`
		UsedExact                        string `xorm:"VARCHAR(64)"`
		Used, CreatedUnix                int64
		WebhookID                        int64
		SentUnix                         int64 `xorm:"INDEX(queue)"`
		RetryUnix                        int64 `xorm:"INDEX(queue)"`
		AcknowledgedUnix, AcknowledgedBy int64
	}
	type QuotaRunnerRate struct {
		ID              int64  `xorm:"pk autoincr"`
		SelfHosted      bool   `xorm:"UNIQUE(selector) NOT NULL"`
		GroupID         int64  `xorm:"UNIQUE(selector) NOT NULL"`
		Label           string `xorm:"VARCHAR(160) UNIQUE(selector) NOT NULL"`
		MultiplierMilli int64  `xorm:"NOT NULL"`
	}
	type ActionQuotaSlot struct {
		ID                 int64  `xorm:"pk autoincr"`
		Resource           string `xorm:"VARCHAR(32) UNIQUE(subject) NOT NULL"`
		ObjectID           int64  `xorm:"UNIQUE(subject) NOT NULL"`
		RepoID             int64  `xorm:"INDEX"`
		OwnerID            int64
		EnterpriseID       int64
		ActorID            int64
		RunnerID           int64
		Attempt            int64
		RunnerClass        string `xorm:"VARCHAR(16)"`
		MultiplierMilli    int64
		Started, Accounted int64
	}
	type ActionQuotaHistory struct {
		ID           int64 `xorm:"pk"`
		CutoffUnix   int64
		MaxTaskID    int64
		LastTaskID   int64
		Imported     int64
		Skipped      int64
		FinishedUnix int64
	}
	return x.Sync(
		new(ActionQuotaHistory),
		new(ActionQuotaSlot),
		new(QuotaAccount),
		new(QuotaAlert),
		new(QuotaBalance),
		new(QuotaEvent),
		new(QuotaGauge),
		new(QuotaGrant),
		new(QuotaInventory),
		new(QuotaPeriod),
		new(QuotaPhysical),
		new(QuotaPlanAssignment),
		new(QuotaPolicy),
		new(QuotaPolicyChange),
		new(QuotaReservation),
		new(QuotaRunnerRate),
		new(QuotaTransfer),
	)
}
