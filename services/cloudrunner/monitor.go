// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"context"
	"errors"
	"math"
	"time"

	cloud_model "gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/modules/globallock"
	"gitea.dev/modules/runnercloud"

	"golang.org/x/sync/errgroup"
)

const (
	monitorDelay    = 2 * time.Minute
	monitorInterval = 5 * time.Minute
	monitorFinal    = 10 * time.Minute
	monitorBackfill = time.Hour
	monitorBatch    = 64
)

// ReconcileEgress samples purchase estimates independently of VM cleanup and billing.
func ReconcileEgress(ctx context.Context) error {
	if db.InTransaction(ctx) {
		return errors.New("cloud runner monitoring requires a non-transactional context")
	}
	c := controller{now: time.Now, provider: ProviderFor}
	_, err := globallock.TryLockAndDo(ctx, "cloud-runner:egress-monitor", c.reconcileEgress)
	return err
}

func (c controller) reconcileEgress(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, monitorInterval-time.Minute)
	defer cancel()
	now := c.now().UTC()
	settled := now.Add(-monitorDelay).Truncate(time.Minute)
	var lastSample, lastID int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var leases []*cloud_model.Lease
		// Even a complete series gets a late pass, as providers can revise recent points.
		err := db.GetEngine(ctx).Where("public_egress = ? AND instance_id <> ''", true).
			In("provider", runnercloud.Aliyun, runnercloud.Tencent).
			And("created_unix > 0 AND created_unix < ? AND egress_monitor_unix <= ?", settled.Unix(), now.Add(-monitorInterval).Unix()).
			And("(released_unix = 0 OR (released_unix > created_unix AND released_unix BETWEEN ? AND ?))", now.Add(-monitorBackfill).Unix(), settled.Unix()).
			And("(released_unix = 0 OR egress_monitor_state <> ? OR egress_monitor_unix < released_unix + ?)", "complete", int64(monitorFinal/time.Second)).
			And("(egress_monitor_unix > ? OR (egress_monitor_unix = ? AND id > ?))", lastSample, lastSample, lastID).
			Cols("id", "account_id", "provider", "region", "instance_id", "created_unix", "released_unix", "egress_monitor_unix", "egress_monitor_state", "provider_egress_bytes").
			Asc("egress_monitor_unix", "id").Limit(monitorBatch).Find(&leases)
		if err != nil {
			return errors.New("cloud runner monitoring leases unavailable")
		}
		if len(leases) == 0 {
			return nil
		}
		if err := c.sampleEgressBatch(ctx, leases, now, settled); err != nil {
			return err
		}
		if len(leases) < monitorBatch {
			return nil
		}
		last := leases[len(leases)-1]
		lastSample, lastID = last.EgressMonitorUnix, last.ID
	}
}

func (c controller) sampleEgressBatch(ctx context.Context, leases []*cloud_model.Lease, now, settled time.Time) error {
	ids := make([]int64, 0, len(leases))
	for _, l := range leases {
		ids = append(ids, l.AccountID)
	}
	accounts, err := cloud_model.GetAccountsByIDs(ctx, ids)
	if err != nil {
		return errors.New("cloud runner monitoring accounts unavailable")
	}
	sources := make(map[int64]runnercloud.EgressProvider, len(accounts))
	for id, account := range accounts {
		if account.Enabled {
			if p, err := c.provider(ctx, account); err == nil {
				sources[id], _ = p.(runnercloud.EgressProvider)
			}
		}
	}

	var workers errgroup.Group
	workers.SetLimit(4)
	for _, l := range leases {
		if ctx.Err() != nil {
			break
		}
		workers.Go(func() error {
			var source runnercloud.EgressProvider
			if account := accounts[l.AccountID]; account != nil && account.Provider == l.Provider {
				source = sources[l.AccountID]
			}
			return sampleEgress(ctx, l, source, now, settled)
		})
	}
	err = workers.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return errors.New("cloud runner monitoring incomplete")
	}
	return nil
}

func sampleEgress(ctx context.Context, l *cloud_model.Lease, source runnercloud.EgressProvider, now, until time.Time) error {
	from := time.Unix(l.CreatedUnix, 0).UTC().Truncate(time.Minute)
	if l.ReleasedUnix != 0 {
		until = time.Unix(l.ReleasedUnix, 0).UTC().Add(time.Minute - time.Second).Truncate(time.Minute)
	}
	total, state := readEgress(ctx, source, l.Region, l.InstanceID, from, until)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// A short or failed response cannot replace a complete series for the same window.
	// Across a growing window the previous observation is only a lower bound.
	if l.EgressMonitorState == "complete" || l.EgressMonitorState == "partial" {
		previousEnd := time.Unix(l.EgressMonitorUnix, 0).UTC().Add(-monitorDelay).Truncate(time.Minute)
		if l.EgressMonitorState == "complete" && !previousEnd.Before(until) && (state != "complete" || total < l.ProviderEgressBytes) {
			total, state = l.ProviderEgressBytes, "complete"
		} else if total < l.ProviderEgressBytes || state != "complete" {
			total, state = max(total, l.ProviderEgressBytes), "partial"
		}
	}
	// Another worker or a confirmed release can invalidate the sampled window.
	// Do not contend with the controller's revision or overwrite runner counters.
	_, err := db.GetEngine(ctx).ID(l.ID).
		Where("instance_id = ? AND public_egress = ? AND released_unix = ?", l.InstanceID, true, l.ReleasedUnix).
		And("egress_monitor_unix = ? AND egress_monitor_state = ? AND provider_egress_bytes = ?", l.EgressMonitorUnix, l.EgressMonitorState, l.ProviderEgressBytes).
		Cols("provider_egress_bytes", "egress_monitor_unix", "egress_monitor_state").
		Update(&cloud_model.Lease{ProviderEgressBytes: total, EgressMonitorUnix: now.Unix(), EgressMonitorState: state})
	return err
}

func readEgress(ctx context.Context, source runnercloud.EgressProvider, region, id string, from, until time.Time) (int64, string) {
	if source == nil || !until.After(from) || until.Sub(from) > 31*24*time.Hour {
		return 0, "unavailable"
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	points, err := source.Egress(ctx, region, id, from, until)
	if errors.Is(err, runnercloud.ErrEgressDenied) {
		return 0, "denied"
	}
	if err != nil {
		return 0, "unavailable"
	}
	var total int64
	seen := make(map[int64]int64)
	for _, point := range points {
		if point.StartUnix < from.Unix() || point.StartUnix >= until.Unix() {
			continue
		}
		if previous, ok := seen[point.StartUnix]; ok {
			if previous != point.Bytes {
				return 0, "unavailable"
			}
			continue
		}
		if point.StartUnix%60 != 0 || point.Bytes < 0 || point.Bytes > math.MaxInt64-total {
			return 0, "unavailable"
		}
		seen[point.StartUnix] = point.Bytes
		total += point.Bytes
	}
	if len(seen) == 0 {
		return 0, "missing"
	}
	if len(seen) != int(until.Sub(from)/time.Minute) {
		return total, "partial"
	}
	return total, "complete"
}
