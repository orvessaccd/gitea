// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runnercloud

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"
)

const (
	tencentEgressMetric    = "AccOuttraffic"
	tencentEgressNamespace = "QCE/CVM"
	tencentEgressPeriod    = 60
)

var _ EgressProvider = (*tencentProvider)(nil)

type tencentMonitorResponse struct {
	Period                int64
	Namespace, MetricName string
	Error                 *struct{ Code, Message string }
	DataPoints            []struct {
		Dimensions []struct{ Name, Value string }
		Timestamps []int64
		Values     []*float64
	}
}

// Egress queries the instance ID directly, even after CVM stops listing it.
// AccOuttraffic is a sum in MB. WanOuttraffic is a bandwidth peak at 60 seconds.
// https://cloud.tencent.com/document/product/248/6843
func (c *tencentProvider) Egress(ctx context.Context, region, instanceID string, from, until time.Time) ([]EgressPoint, error) {
	if !tencentIDPattern.MatchString(instanceID) || from.IsZero() || until.Before(from) ||
		!from.Equal(from.Truncate(time.Minute)) || !until.Equal(until.Truncate(time.Minute)) {
		return nil, errors.New("invalid Tencent Cloud egress query")
	}
	// GetMonitorData allows 7,200 points, including any point on the right boundary.
	const window = 7199 * time.Minute
	var points []EgressPoint
	for start := from.UTC(); start.Before(until); start = start.Add(window) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := start.Add(window)
		if end.After(until) {
			end = until.UTC()
		}
		batch, err := c.egressWindow(ctx, region, instanceID, start, end)
		if err != nil {
			return nil, err
		}
		points = append(points, batch...)
	}
	return points, nil
}

func (c *tencentProvider) egressWindow(ctx context.Context, region, id string, start, end time.Time) ([]EgressPoint, error) {
	params := map[string]any{
		"Namespace":  tencentEgressNamespace,
		"MetricName": tencentEgressMetric,
		"Instances":  []map[string]any{{"Dimensions": []map[string]string{{"Name": "InstanceId", "Value": id}}}},
		"Period":     tencentEgressPeriod,
		"StartTime":  start.Format(time.RFC3339),
		"EndTime":    end.Format(time.RFC3339),
	}
	var envelope struct{ Response *tencentMonitorResponse }
	err := c.request(ctx, region, "GetMonitorData", params, &envelope)
	if errors.Is(err, errTencentDenied) {
		return nil, ErrEgressDenied
	}
	if err != nil {
		return nil, err
	}
	res := envelope.Response
	if res == nil {
		return nil, errTencentResponse
	}
	if e := res.Error; e != nil {
		// The same diagnostic covers destroyed instances and missing access.
		// https://cloud.tencent.com/document/faq/248/54788
		destroyed := strings.Contains(strings.ToLower(e.Message), "destroyed") || strings.Contains(e.Message, "已销毁")
		denied := strings.HasPrefix(e.Code, "UnauthorizedOperation") || e.Code == "AuthFailure.UnauthorizedOperation" ||
			e.Code == "AuthFailure.AccessCAMFail" || e.Code == "AccessDenied"
		if !destroyed && denied {
			return nil, ErrEgressDenied
		}
		return nil, errors.New("Tencent Cloud egress data unavailable")
	}
	if res.Period != tencentEgressPeriod || res.MetricName != tencentEgressMetric || res.Namespace != "" && res.Namespace != tencentEgressNamespace {
		return nil, errTencentResponse
	}
	byMinute := map[int64]int64{}
	for _, series := range res.DataPoints {
		if len(series.Dimensions) != 1 || series.Dimensions[0].Name != "InstanceId" || series.Dimensions[0].Value != id ||
			len(series.Timestamps) != len(series.Values) {
			return nil, errTencentResponse
		}
		for i, stamp := range series.Timestamps {
			mb := series.Values[i]
			if stamp < start.Unix() || stamp >= end.Unix() || mb == nil {
				continue
			}
			bytes := math.Round(*mb * 1024 * 1024)
			if stamp%tencentEgressPeriod != 0 || *mb < 0 || bytes >= math.MaxInt64 {
				return nil, errTencentResponse
			}
			if prev, ok := byMinute[stamp]; ok && prev != int64(bytes) {
				return nil, errTencentResponse
			}
			byMinute[stamp] = int64(bytes)
		}
	}
	var points []EgressPoint
	for stamp := start.Unix(); stamp < end.Unix(); stamp += tencentEgressPeriod {
		if bytes, ok := byMinute[stamp]; ok {
			points = append(points, EgressPoint{StartUnix: stamp, Bytes: bytes})
		}
	}
	return points, nil
}
