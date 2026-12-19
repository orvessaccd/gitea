// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package v29

import (
	"context"

	"gitea.dev/modelmigration/base"

	"xorm.io/xorm"
)

func AddUsagePricing(_ context.Context, x base.EngineMigration) error {
	type QuotaRateCard struct {
		ID                                                      int64 `xorm:"pk autoincr"`
		PreviousID                                              int64 `xorm:"UNIQUE NOT NULL"`
		EffectiveUnix                                           int64 `xorm:"INDEX NOT NULL"`
		ActorID                                                 int64
		RunnerHourlyMicros, EgressGBMicros, StorageGBHourMicros int64
		UploadGBMicros, DownloadGBMicros, EgressLimitBytes      int64
	}
	type CloudRunnerGroupLock struct {
		GroupID  int64 `xorm:"pk"`
		MaxIndex int64 `xorm:"index"`
	}
	if err := x.Sync(new(QuotaRateCard), new(CloudRunnerGroupLock)); err != nil {
		return err
	}
	type CloudRunnerPool struct {
		BillingGroup     string `xorm:"VARCHAR(128) INDEX"`
		EgressCostMicros int64
	}
	type CloudRunnerLease struct {
		BillingGroup                                                           string `xorm:"VARCHAR(128)"`
		BilledHourlyMicros, EgressGBMicros, EgressCostMicros, EgressLimitBytes int64
		EgressBytes, EgressReportedUnix, EgressFinalUnix                       int64
		EgressTokenHash                                                        string `xorm:"VARCHAR(64) INDEX"`
		EgressMonthlyJSON                                                      string `xorm:"TEXT"`
		EgressLimited, EgressDenied                                            bool
		PublicEgress                                                           bool  `xorm:"INDEX(egress_release)"`
		ReleasedUnix                                                           int64 `xorm:"INDEX(egress_release)"`
		ProviderEgressBytes, EgressMonitorUnix                                 int64
		EgressMonitorState                                                     string `xorm:"VARCHAR(32)"`
	}
	type QuotaEvent struct {
		ChargeOfID                                       int64  `xorm:"INDEX"`
		QuantityExact                                    string `xorm:"VARCHAR(64)"`
		UnitPriceMicros, ChargeRemainder, PoolAdjustment int64
	}
	type QuotaBalance struct {
		ChargeRemainder int64
	}
	type QuotaReservation struct {
		ChargeMicros int64
	}
	type ActionQuotaSlot struct {
		CloudLeaseID, BilledHourlyMicros int64
	}
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreConstrains: true, IgnoreDropIndices: true},
		new(CloudRunnerPool), new(CloudRunnerLease), new(QuotaEvent), new(QuotaBalance),
		new(QuotaReservation), new(ActionQuotaSlot))
	return err
}
