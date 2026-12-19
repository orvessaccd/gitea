// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"
)

const (
	CNYMicros         = "cny_micros"
	RunnerEgressBytes = "runner_egress_bytes"
)

var Resources = []string{
	CNYMicros, "runner_seconds", RunnerEgressBytes, "concurrent", "queued", "git_bytes", "lfs_bytes", "package_bytes",
	"package_count", "artifact_bytes", "log_bytes", "cache_bytes", "attachment_bytes",
	"release_bytes", "attachment_count", "release_count", "storage_bytes", "storage_byte_seconds", "upload_bytes", "download_bytes",
	"repositories", "organizations", "enterprises", "seats", "runners",
}

var ObjectKinds = []string{
	"attachment", "release_attachment", "package_blob", "package_version",
	"lfs", "artifact", "task", "repository",
}

var ErrExceeded = util.NewPermissionDeniedErrorf("quota exceeded")

// ExceededResource identifies the limiting resource, including a shared
// monetary budget. A suspension or a generic denial has no resource key.
func ExceededResource(err error) string {
	if limit, ok := errors.AsType[limitError](err); ok {
		return limit.resource
	}
	return ""
}

var monthlyResources = []string{CNYMicros, "runner_seconds", RunnerEgressBytes, "storage_byte_seconds", "upload_bytes", "download_bytes"}

func IsMonthly(resource string) bool {
	return slices.Contains(monthlyResources, resource)
}

func isStorage(resource string) bool {
	return strings.HasSuffix(resource, "_bytes") && !IsMonthly(resource) && resource != "storage_bytes"
}

// IsInventoryResource reports whether a successful inventory also establishes
// a measured zero for this resource. Runner-local caches are not observable.
func IsInventoryResource(resource string) bool {
	return resource == "storage_bytes" || resource == "storage_byte_seconds" ||
		(resource != "cache_bytes" && inventoryReaders[resource] != nil)
}

// Only one ID is set for a ledger account. Organization charges are also visible in its shared pool.
type Account struct {
	OwnerID, EnterpriseID int64
}

func (a Account) valid() bool {
	return (a.OwnerID > 0 && a.EnterpriseID == 0) || (a.OwnerID == 0 && a.EnterpriseID > 0)
}

// Signed internal IDs keep the two ID spaces disjoint for locks and aggregates.
func (a Account) group() int64 {
	return a.OwnerID - a.EnterpriseID
}

func groupAccount(groupID int64) Account {
	if groupID < 0 {
		return Account{EnterpriseID: -groupID}
	}
	return Account{OwnerID: groupID}
}

type Event struct {
	Key, Source, Resource                                    string
	AmountExact                                              string
	ObjectKind, RunnerClass                                  string
	ObjectID, Attempt                                        int64
	OwnerID, EnterpriseID, RepoID, ActorID, RunnerID, TaskID int64
	Amount, RawAmount, MultiplierMilli                       int64
	UnitPriceMicros                                          *int64 // Cloud lease price snapshot. Nil selects the site's price at usage time.
	At, Start                                                time.Time
}

func (e Event) account() Account {
	return Account{OwnerID: e.OwnerID, EnterpriseID: e.EnterpriseID}
}

type Usage struct {
	Resource, Month, Zone, UsedExact, PolicyVersion                       string
	Mode, LimitExact, ReservedExact, RemainingExact, SharedRemainingExact string
	Used, RawUsed, Peak, Reserved, Limit, Remaining, SharedRemaining      int64
	Hard, SharedHard                                                      bool
	ResetAt, PeriodStart, MeteredSince                                    time.Time
}

type EventFilter struct {
	Account                                           Account
	Month, Resource, Source                           string
	ObjectKind                                        string
	ObjectID                                          int64
	OwnerID, RepoID, ActorID, RunnerID, TaskID, MaxID int64
	Page, PageSize                                    int
	snapshot                                          *eventSnapshot
}

type Breakdown struct {
	Label       string
	ID, Amount  int64
	AmountExact string
}

// AccountLock serializes admission decisions across all instances via db.GetNextResourceIndex.
type AccountLock struct {
	GroupID  int64 `xorm:"pk"`
	MaxIndex int64
}

func (AccountLock) TableName() string { return "quota_account" }

type Period struct {
	ID                 int64  `xorm:"pk autoincr"`
	GroupID            int64  `xorm:"unique(cycle)"`
	Month              string `xorm:"'cycle_month' VARCHAR(7) unique(cycle)"`
	Zone               string `xorm:"VARCHAR(80)"`
	BeginUnix, EndUnix int64
}

func (Period) TableName() string { return "quota_period" }

type Entry struct {
	ID                                               int64  `xorm:"pk autoincr"`
	Key                                              string `xorm:"'event_key' VARCHAR(255)"`
	Digest                                           string `xorm:"CHAR(64) UNIQUE"`
	OwnerID                                          int64  `xorm:"index(owner_period)"`
	EnterpriseID                                     int64  `xorm:"index(pool_period)"`
	Month                                            string `xorm:"'cycle_month' VARCHAR(7) index(owner_period) index(pool_period)"`
	Resource                                         string `xorm:"VARCHAR(48) index(owner_period) index(pool_period)"`
	Source                                           string `xorm:"VARCHAR(255)"`
	RepoID, ActorID, RunnerID                        int64
	TaskID                                           int64  `xorm:"INDEX"`
	ObjectKind                                       string `xorm:"VARCHAR(32) INDEX(subject)"`
	ObjectID                                         int64  `xorm:"INDEX(subject)"`
	Attempt                                          int64
	RunnerClass                                      string `xorm:"VARCHAR(16)"`
	Amount, RawAmount, MultiplierMilli               int64
	AmountExact                                      string `xorm:"VARCHAR(64)"`
	ChargeOfID                                       int64  `xorm:"INDEX"`
	QuantityExact                                    string `xorm:"VARCHAR(64)"`
	UnitPriceMicros, ChargeRemainder, PoolAdjustment int64
	PolicyVersion                                    string `xorm:"TEXT"`
	At                                               int64  `xorm:"'at_unix' INDEX"`
	Start                                            int64  `xorm:"'start_unix'"`
	ParentOnly                                       bool
}

func (Entry) TableName() string { return "quota_event" }

type Balance struct {
	ID                                      int64  `xorm:"pk autoincr"`
	GroupID                                 int64  `xorm:"unique(account_period)"`
	Resource                                string `xorm:"VARCHAR(48) unique(account_period)"`
	Month                                   string `xorm:"'cycle_month' VARCHAR(7) unique(account_period)"`
	Opening, Used, RawUsed, Peak, FirstUnix int64
	UsedExact                               string `xorm:"VARCHAR(64)"`
	ChargeRemainder                         int64
}

func (Balance) TableName() string { return "quota_balance" }

// Gauge is the current absolute quantity of a resource at one repository or owner.
type Gauge struct {
	ID           int64  `xorm:"pk autoincr"`
	GroupID      int64  `xorm:"unique(item)"`
	RepoID       int64  `xorm:"unique(item)"`
	Resource     string `xorm:"VARCHAR(48) unique(item)"`
	EnterpriseID int64  `xorm:"index"`
	Amount, AsOf int64
}

func (Gauge) TableName() string { return "quota_gauge" }

type Reservation struct {
	ID              int64  `xorm:"pk autoincr"`
	Key             string `xorm:"'event_key' VARCHAR(255)"`
	Digest          string `xorm:"CHAR(64) UNIQUE"`
	OwnerID         int64  `xorm:"index"`
	EnterpriseID    int64  `xorm:"index"`
	RepoID, ActorID int64
	Resource        string `xorm:"VARCHAR(48)"`
	Amount          int64
	AmountExact     string `xorm:"VARCHAR(64)"`
	ChargeMicros    int64
	ExpiresUnix     int64 `xorm:"index"`
}

func (Reservation) TableName() string { return "quota_reservation" }

type Transfer struct {
	ID                    int64 `xorm:"pk autoincr"`
	OwnerID               int64 `xorm:"index(owner_time)"`
	At                    int64 `xorm:"'at_unix' index(owner_time)"`
	FromID, ToID, ActorID int64
}

func (Transfer) TableName() string { return "quota_transfer" }

func init() {
	db.RegisterModel(new(AccountLock))
	db.RegisterModel(new(Period))
	db.RegisterModel(new(Entry))
	db.RegisterModel(new(Balance))
	db.RegisterModel(new(Gauge))
	db.RegisterModel(new(Reservation))
	db.RegisterModel(new(Transfer))
}

func validResource(resource string) bool { return slices.Contains(Resources, resource) }

func validObject(kind string, id int64, filter bool) bool {
	if kind == "" {
		return id == 0
	}
	return (id > 0 || (filter && id == 0)) && slices.Contains(ObjectKinds, kind)
}

func lockGroup(ctx context.Context, groupID int64) error {
	_, err := db.GetNextResourceIndex(ctx, "quota_account", groupID)
	return err
}

func LockAccount(ctx context.Context, a Account) error {
	_, err := lockAccountAndParent(ctx, a)
	return err
}

func lockAccountAndParent(ctx context.Context, a Account) (int64, error) {
	if !a.valid() || !db.InTransaction(ctx) {
		return 0, util.ErrInvalidArgument
	}
	if err := lockGroup(ctx, a.group()); err != nil {
		return 0, err
	}
	p, err := currentParent(ctx, a)
	if err != nil || p == 0 {
		return 0, err
	}
	return p, lockGroup(ctx, -p)
}

// A declined admission is expected when a runner polls. Returning an error from
// db.WithTx would abort the caller's entire transaction, including other jobs.
func admission(ctx context.Context, fn func(context.Context) error) error {
	var denied error
	err := db.WithTx(ctx, func(tx context.Context) error {
		err := fn(tx)
		if errors.Is(err, ErrExceeded) {
			denied = err
			return nil
		}
		return err
	})
	if err != nil {
		return err
	}
	return denied
}
