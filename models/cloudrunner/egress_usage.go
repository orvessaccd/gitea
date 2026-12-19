// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"math"
	"time"

	"gitea.dev/modules/json"
	"gitea.dev/modules/util"
)

func monthKey(unix int64) string { return time.Unix(unix, 0).UTC().Format("2006-01") }

// The host's monotonic counter is the only source for procurement spend.
// The provider monitor is independent and may include a different interface.
func egressBuckets(l *Lease) (map[string]int64, error) {
	m := map[string]int64{}
	if l.EgressMonthlyJSON != "" {
		if err := json.Unmarshal([]byte(l.EgressMonthlyJSON), &m); err != nil || m == nil {
			return nil, util.ErrInvalidArgument
		}
	} else if l.EgressBytes > 0 {
		m[monthKey(max(l.CreatedUnix, l.EgressReportedUnix))] = l.EgressBytes
	}
	return m, nil
}

func applyEgress(next, update *Lease) error {
	if update.EgressBytes < next.EgressBytes || update.EgressReportedUnix < next.EgressReportedUnix ||
		update.EgressFinalUnix < next.EgressFinalUnix || next.EgressFinalUnix > 0 && update.EgressBytes != next.EgressBytes {
		return ErrConflict
	}
	if update.EgressBytes > next.EgressBytes {
		if update.EgressReportedUnix <= 0 || update.EgressReportedUnix < next.CreatedUnix || update.EgressBytes > next.EgressLimitBytes {
			return util.ErrInvalidArgument
		}
		buckets, err := egressBuckets(next)
		if err != nil {
			return err
		}
		key := monthKey(update.EgressReportedUnix)
		delta := update.EgressBytes - next.EgressBytes
		if buckets[key] < 0 || buckets[key] > math.MaxInt64-delta {
			return util.ErrInvalidArgument
		}
		buckets[key] += delta
		encoded, err := json.Marshal(buckets)
		if err != nil {
			return err
		}
		next.EgressMonthlyJSON = string(encoded)
	}
	next.EgressBytes, next.EgressReportedUnix, next.EgressFinalUnix = update.EgressBytes, update.EgressReportedUnix, update.EgressFinalUnix
	next.EgressLimited = next.EgressLimited || update.EgressLimited
	next.EgressDenied = next.EgressDenied || update.EgressDenied
	return nil
}

func leaseCost(l *Lease, end, bytes int64) (int64, error) {
	compute, err := CostMicros(l.HourlyMicros, max(0, end-l.CreatedUnix))
	if err != nil {
		return 0, err
	}
	egress, err := EgressMicros(l.EgressCostMicros, bytes)
	if err != nil {
		return 0, err
	}
	if egress > math.MaxInt64-compute {
		return 0, util.NewInvalidArgumentErrorf("cloud runner procurement cost overflow")
	}
	return compute + egress, nil
}

// Split cumulative rounded spend, not individually rounded network samples.
// An instance crossing midnight can send all its remaining bytes on either
// side. Hold the remaining allowance in each overlapping month until known.
func monthEgressCost(l *Lease, beg int64, hold bool) (accrued, reserved int64, err error) {
	if l.EgressCostMicros == 0 {
		return 0, 0, nil
	}
	if l.EgressBytes > 0 {
		buckets, err := egressBuckets(l)
		if err != nil {
			return 0, 0, err
		}
		key := monthKey(beg)
		var before int64
		for month, b := range buckets {
			if b < 0 || b > l.EgressBytes {
				return 0, 0, util.ErrInvalidArgument
			}
			if month < key {
				if b > l.EgressBytes-before {
					return 0, 0, util.ErrInvalidArgument
				}
				before += b
			}
		}
		if buckets[key] > l.EgressBytes-before {
			return 0, 0, util.ErrInvalidArgument
		}
		prior, err := EgressMicros(l.EgressCostMicros, before)
		if err != nil {
			return 0, 0, err
		}
		total, err := EgressMicros(l.EgressCostMicros, before+buckets[key])
		if err != nil {
			return 0, 0, err
		}
		accrued = total - prior
	}
	if hold && l.EgressFinalUnix == 0 && l.EgressBytes < l.EgressLimitBytes {
		capCost, err := EgressMicros(l.EgressCostMicros, l.EgressLimitBytes)
		if err != nil {
			return 0, 0, err
		}
		used, err := EgressMicros(l.EgressCostMicros, l.EgressBytes)
		if err != nil {
			return 0, 0, err
		}
		reserved = capCost - used
	}
	return accrued, reserved, nil
}
