// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import "gitea.dev/models/db"

type Account struct {
	ID                               int64  `xorm:"pk autoincr"`
	Name                             string `xorm:"VARCHAR(100) NOT NULL UNIQUE"`
	Provider                         string `xorm:"VARCHAR(16) NOT NULL"`
	EncryptedAccess, EncryptedSecret string `xorm:"TEXT" json:"-"`
	Enabled                          bool
	Revision                         int64
	CreatedUnix, UpdatedUnix         int64
}

func (Account) TableName() string { return "cloud_runner_account" }

type Pool struct {
	ID                                int64  `xorm:"pk autoincr"`
	AccountID                         int64  `xorm:"INDEX NOT NULL"`
	Name                              string `xorm:"VARCHAR(100) NOT NULL"`
	Label                             string `xorm:"VARCHAR(128) NOT NULL UNIQUE"`
	BillingGroup                      string `xorm:"VARCHAR(128) INDEX"`
	Region, Zone, Image, InstanceType string
	VPC, Subnet, SecurityGroup        string
	DiskType                          string
	DiskGiB, BandwidthMbps            int
	JobImage                          string `xorm:"VARCHAR(512)"`
	Enabled, AllowLong                bool
	MaxConcurrent                     int
	MonthlyBudgetMicros               int64
	// Amounts are millionths of one currency unit. The billing multiplier is in thousandths.
	Currency                                         string `xorm:"VARCHAR(8)"`
	HourlyMicros, LongHourlyMicros                   int64
	EgressCostMicros                                 int64
	PriceMode                                        string `xorm:"VARCHAR(16)"` // site, markup, fixed, or aligned
	BaseMicros, MarkupBPS, FixedMilli, AlignedMicros int64
	Revision                                         int64
	CreatedUnix, UpdatedUnix                         int64
}

func (Pool) TableName() string { return "cloud_runner_pool" }

const (
	StateCreating  = "creating"
	StateBooting   = "booting"
	StateReady     = "ready"
	StateRunning   = "running"
	StateReleasing = "releasing"
	StateReleased  = "released"
	StateFailed    = "failed"
)

type Lease struct {
	ID                                                                     int64 `xorm:"pk autoincr"`
	Revision                                                               int64
	JobID                                                                  int64 `xorm:"UNIQUE NOT NULL"`
	RepoID                                                                 int64 `xorm:"INDEX NOT NULL"`
	OwnerID                                                                int64 `xorm:"INDEX(owner_state)"`
	EnterpriseID                                                           int64 `xorm:"INDEX(enterprise_state)"`
	AccountID                                                              int64 `xorm:"INDEX NOT NULL"`
	PoolID                                                                 int64 `xorm:"INDEX(pool_state) NOT NULL"`
	RunnerID                                                               int64 `xorm:"INDEX"`
	TaskID                                                                 int64 `xorm:"INDEX"`
	Provider, Region, InstanceType                                         string
	Name, InstanceID                                                       string
	Token                                                                  string `json:"-"`
	Label, JobImage                                                        string `xorm:"VARCHAR(512)"`
	BillingGroup                                                           string `xorm:"VARCHAR(128)"`
	BilledHourlyMicros, EgressGBMicros, EgressCostMicros, EgressLimitBytes int64
	EgressBytes, EgressReportedUnix, EgressFinalUnix                       int64
	EgressTokenHash                                                        string `xorm:"VARCHAR(64) INDEX" json:"-"`
	EgressMonthlyJSON                                                      string `xorm:"TEXT" json:"-"`
	EgressLimited, EgressDenied                                            bool
	PublicEgress                                                           bool `xorm:"INDEX(egress_release)"`
	ProviderEgressBytes, EgressMonitorUnix                                 int64
	EgressMonitorState                                                     string `xorm:"VARCHAR(32)"`
	State                                                                  string `xorm:"VARCHAR(32) INDEX(pool_state) INDEX(owner_state) INDEX(enterprise_state)"`
	RegistrationHash                                                       string `xorm:"VARCHAR(64) INDEX" json:"-"`
	RegistrationExpiresUnix                                                int64
	Extended, PlatformDeadline                                             bool
	Currency, PriceMode                                                    string
	HourlyMicros, MultiplierMilli, ReservedMicros                          int64
	ReservedUntilUnix                                                      int64
	AccruedMicros                                                          int64
	CreatedUnix                                                            int64 `xorm:"INDEX"`
	UpdatedUnix, StartedUnix, DeadlineUnix, ReleaseUnix, StoppedUnix       int64
	ReleasedUnix                                                           int64 `xorm:"INDEX(egress_release)"`
	ReadyUnix, LastSeenUnix, MissingSinceUnix                              int64
	NextTryUnix, Attempts                                                  int64
	Outcome                                                                string `xorm:"VARCHAR(48)"`
	ReleaseReason                                                          string `xorm:"VARCHAR(48)"`
	LastError                                                              string `xorm:"VARCHAR(512)"`
}

func (Lease) TableName() string { return "cloud_runner_lease" }

func init() {
	db.RegisterModel(new(Account))
	db.RegisterModel(new(Pool))
	db.RegisterModel(new(Lease))
}
