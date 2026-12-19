// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runnercloud

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gitea.dev/modules/json"
)

const (
	aliyunMetricAction = "DescribeMetricList"
	aliyunEgressMetric = "VPC_PublicIP_InternetOutRate"
)

var errAliyunEgress = errors.New("Alibaba Cloud public egress data unavailable")

type aliyunMetricPage struct {
	Code       string `json:"Code"`
	Success    bool   `json:"Success"`
	Period     string `json:"Period"`
	Datapoints string `json:"Datapoints"`
	NextToken  string `json:"NextToken"`
}

type aliyunMetricPoint struct {
	InstanceID string   `json:"instanceId"`
	IP         string   `json:"ip"`
	Timestamp  int64    `json:"timestamp"`
	Average    *float64 `json:"Average"`
}

func (p *aliyunProvider) egressPage(ctx context.Context, region string, params url.Values) ([]aliyunMetricPoint, string, error) {
	status, data, err := p.rpc(ctx, region, aliyunMetricAction, params)
	if err != nil {
		return nil, "", err
	}
	var result aliyunMetricPage
	err = json.Unmarshal(data, &result)
	switch {
	case strings.HasPrefix(result.Code, "Throttling"):
		return nil, "", errAliyunEgress
	case status == http.StatusUnauthorized || status == http.StatusForbidden || result.Code == "401" || result.Code == "403" ||
		result.Code == "Forbidden" || result.Code == "Forbidden.RAM" || result.Code == "NoPermission" || result.Code == "NotAuthorized" || result.Code == "AccessDenied":
		return nil, "", ErrEgressDenied
	case status == http.StatusNotFound && result.Code == "ResourceNotFound":
		return nil, "", nil
	case err != nil || status != http.StatusOK || !result.Success || result.Code != "200":
		return nil, "", errAliyunEgress
	}

	var points []aliyunMetricPoint
	if result.Datapoints != "" {
		if err := json.Unmarshal([]byte(result.Datapoints), &points); err != nil || (len(points) > 0 && result.Period != "60") {
			return nil, "", errAliyunEgress
		}
	}
	return points, result.NextToken, nil
}

// Query CloudMonitor by the recorded ID even after ECS no longer lists the instance.
// https://help.aliyun.com/zh/cms/cloudmonitor-1-0/developer-reference/api-cms-2019-01-01-describemetriclist
func (p *aliyunProvider) Egress(ctx context.Context, region, instanceID string, from, until time.Time) ([]EgressPoint, error) {
	if !aliyunID.MatchString(instanceID) || from.IsZero() || until.Before(from) || until.Sub(from) > 31*24*time.Hour ||
		!from.Equal(from.Truncate(time.Minute)) || !until.Equal(until.Truncate(time.Minute)) {
		return nil, errors.New("invalid Alibaba Cloud egress query")
	}
	if from.Equal(until) {
		return nil, nil
	}
	start, end := from.UnixMilli(), until.UnixMilli()
	params := url.Values{
		"Namespace":  {"acs_ecs_dashboard"},
		"MetricName": {aliyunEgressMetric},
		"Dimensions": {`[{"instanceId":"` + instanceID + `"}]`},
		"Period":     {"60"},
		"StartTime":  {strconv.FormatInt(start, 10)},
		"EndTime":    {strconv.FormatInt(end, 10)},
		"Length":     {"1440"},
	}

	type sample struct {
		minute int64
		ip     netip.Addr
	}
	seen := make(map[sample]float64)
	rates := make(map[int64]float64)
	cursors := make(map[string]bool)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rows, next, err := p.egressPage(ctx, region, params)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			// CMS returns (start, end] in milliseconds, timestamped at the end of each minute.
			if row.InstanceID != instanceID || row.Timestamp <= start || row.Timestamp > end || row.Average == nil {
				continue
			}
			ip, err := netip.ParseAddr(row.IP)
			if err != nil || row.Timestamp%60_000 != 0 || *row.Average < 0 {
				return nil, errAliyunEgress
			}
			ip = ip.Unmap()
			if !ip.IsGlobalUnicast() || ip.IsPrivate() {
				continue
			}
			key := sample{minute: row.Timestamp/1000 - 60, ip: ip}
			if previous, ok := seen[key]; ok {
				if previous != *row.Average {
					return nil, errAliyunEgress
				}
				continue
			}
			seen[key] = *row.Average
			rates[key.minute] += *row.Average
		}
		if next == "" {
			break
		}
		if cursors[next] {
			return nil, errAliyunEgress
		}
		cursors[next] = true
		params.Set("NextToken", next)
	}

	var points []EgressPoint
	for stamp := from.Unix(); stamp < until.Unix(); stamp += 60 {
		rate, ok := rates[stamp]
		if !ok {
			continue
		}
		// VPC_PublicIP_InternetOutRate is an average in bits/s, per public IP.
		bytes := math.Round(rate * 60 / 8)
		if bytes >= math.MaxInt64 {
			return nil, errAliyunEgress
		}
		points = append(points, EgressPoint{StartUnix: stamp, Bytes: int64(bytes)})
	}
	return points, nil
}
