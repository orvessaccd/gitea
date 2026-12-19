// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package v29

import (
	"context"

	"gitea.dev/modelmigration/base"

	"xorm.io/xorm"
)

func AddCloudRunners(_ context.Context, x base.EngineMigration) error {
	type ActionRunner struct {
		CloudLeaseID int64 `xorm:"NOT NULL DEFAULT 0"`
	}
	if _, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreConstrains: true, IgnoreDropIndices: true}, new(ActionRunner)); err != nil {
		return err
	}
	type CloudRunnerExtLock struct {
		GroupID  int64 `xorm:"pk"`
		MaxIndex int64 `xorm:"index"`
	}
	type CloudRunnerAccount struct {
		ID                               int64  `xorm:"pk autoincr"`
		Name                             string `xorm:"VARCHAR(100) NOT NULL UNIQUE"`
		Provider                         string `xorm:"VARCHAR(16) NOT NULL"`
		EncryptedAccess, EncryptedSecret string `xorm:"TEXT"`
		Enabled                          bool
		Revision                         int64
		CreatedUnix, UpdatedUnix         int64
	}
	type CloudRunnerPool struct {
		ID                                               int64  `xorm:"pk autoincr"`
		AccountID                                        int64  `xorm:"INDEX NOT NULL"`
		Name                                             string `xorm:"VARCHAR(100) NOT NULL"`
		Label                                            string `xorm:"VARCHAR(128) NOT NULL UNIQUE"`
		Region, Zone, Image, InstanceType                string
		VPC, Subnet, SecurityGroup                       string
		DiskType                                         string
		DiskGiB, BandwidthMbps                           int
		JobImage                                         string `xorm:"VARCHAR(512)"`
		Enabled, AllowLong                               bool
		MaxConcurrent                                    int
		MonthlyBudgetMicros                              int64
		Currency                                         string `xorm:"VARCHAR(8)"`
		HourlyMicros, LongHourlyMicros                   int64
		PriceMode                                        string `xorm:"VARCHAR(16)"`
		BaseMicros, MarkupBPS, FixedMilli, AlignedMicros int64
		Revision                                         int64
		CreatedUnix, UpdatedUnix                         int64
	}
	type CloudRunnerLease struct {
		ID                                                                             int64 `xorm:"pk autoincr"`
		Revision                                                                       int64
		JobID                                                                          int64 `xorm:"UNIQUE NOT NULL"`
		RepoID                                                                         int64 `xorm:"INDEX NOT NULL"`
		OwnerID                                                                        int64 `xorm:"INDEX(owner_state)"`
		EnterpriseID                                                                   int64 `xorm:"INDEX(enterprise_state)"`
		AccountID                                                                      int64 `xorm:"INDEX NOT NULL"`
		PoolID                                                                         int64 `xorm:"INDEX(pool_state) NOT NULL"`
		RunnerID                                                                       int64 `xorm:"INDEX"`
		TaskID                                                                         int64 `xorm:"INDEX"`
		Provider, Region, InstanceType                                                 string
		Name, InstanceID                                                               string
		Token                                                                          string
		Label, JobImage                                                                string `xorm:"VARCHAR(512)"`
		State                                                                          string `xorm:"VARCHAR(32) INDEX(pool_state) INDEX(owner_state) INDEX(enterprise_state)"`
		RegistrationHash                                                               string `xorm:"VARCHAR(64) INDEX"`
		RegistrationExpiresUnix                                                        int64
		Extended, PlatformDeadline                                                     bool
		Currency, PriceMode                                                            string
		HourlyMicros, MultiplierMilli, ReservedMicros                                  int64
		ReservedUntilUnix                                                              int64
		AccruedMicros                                                                  int64
		CreatedUnix                                                                    int64 `xorm:"INDEX"`
		UpdatedUnix, StartedUnix, DeadlineUnix, ReleaseUnix, StoppedUnix, ReleasedUnix int64
		ReadyUnix, LastSeenUnix, MissingSinceUnix                                      int64
		NextTryUnix, Attempts                                                          int64
		Outcome                                                                        string `xorm:"VARCHAR(48)"`
		ReleaseReason                                                                  string `xorm:"VARCHAR(48)"`
		LastError                                                                      string `xorm:"VARCHAR(512)"`
	}
	type CloudRunnerExtCandidate struct {
		ID              int64  `xorm:"pk autoincr"`
		Fingerprint     string `xorm:"CHAR(64) UNIQUE NOT NULL"`
		OwnerID         int64  `xorm:"INDEX(owner_time)"`
		EnterpriseID    int64  `xorm:"INDEX(enterprise_time)"`
		RepoID          int64  `xorm:"INDEX"`
		WorkflowID      string `xorm:"VARCHAR(255)"`
		JobKey          string `xorm:"VARCHAR(255)"`
		Count           int64  `xorm:"'streak'"`
		LastTaskID      int64
		LastStoppedUnix int64  `xorm:"INDEX(owner_time) INDEX(enterprise_time)"`
		Evidence        string `xorm:"TEXT"`
	}
	type CloudRunnerExtResult struct {
		TaskID      int64 `xorm:"pk"`
		CandidateID int64 `xorm:"INDEX(run_attempt) INDEX(terminal)"`
		RunID       int64 `xorm:"INDEX(run_attempt)"`
		Attempt     int64 `xorm:"INDEX(run_attempt)"`
		Effective   bool  `xorm:"INDEX(run_attempt) INDEX(terminal)"`
		TimedOut    bool  `xorm:"INDEX(terminal)"`
		StartedUnix int64
		StoppedUnix int64 `xorm:"INDEX(terminal)"`
	}
	type CloudRunnerExtension struct {
		ID                                            int64 `xorm:"pk autoincr"`
		OwnerID                                       int64 `xorm:"INDEX(scope)"`
		EnterpriseID                                  int64 `xorm:"INDEX(scope)"`
		CandidateID                                   int64 `xorm:"INDEX"`
		RepoID, EvidenceOwnerID, EvidenceEnterpriseID int64
		WorkflowID                                    string `xorm:"VARCHAR(255)"`
		JobKey                                        string `xorm:"VARCHAR(255)"`
		Count                                         int64  `xorm:"'streak'"`
		Evidence                                      string `xorm:"TEXT"`
		ActorID, ReviewerID, ClosedBy                 int64
		CreatedUnix, ReviewedUnix, ClosedUnix         int64
		Status                                        string `xorm:"VARCHAR(16) INDEX(scope) INDEX"`
		Reason                                        string `xorm:"TEXT"`
		ReviewReason                                  string `xorm:"TEXT"`
		CloseReason                                   string `xorm:"TEXT"`
	}
	return x.Sync(
		new(CloudRunnerExtLock),
		new(CloudRunnerAccount),
		new(CloudRunnerPool),
		new(CloudRunnerLease),
		new(CloudRunnerExtCandidate),
		new(CloudRunnerExtResult),
		new(CloudRunnerExtension),
	)
}
