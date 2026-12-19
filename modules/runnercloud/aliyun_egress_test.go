// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runnercloud

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const aliyunEgressBase = 1704067200 // 2024-01-01 00:00 UTC

func aliyunMetricsClient(t *testing.T, respond func(url.Values) (int, string)) EgressProvider {
	t.Helper()
	transport := aliyunTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "https://metrics.cn-hangzhou.aliyuncs.com/", r.URL.String())
		require.Equal(t, "DescribeMetricList", r.Header.Get("X-Acs-Action"))
		require.Equal(t, "2019-01-01", r.Header.Get("X-Acs-Version"))
		require.True(t, strings.HasPrefix(r.Header.Get("Authorization"), "ACS3-HMAC-SHA256 "))
		require.NoError(t, r.ParseForm())
		assert.Equal(t, "acs_ecs_dashboard", r.PostForm.Get("Namespace"))
		assert.Equal(t, "VPC_PublicIP_InternetOutRate", r.PostForm.Get("MetricName"))
		assert.Equal(t, `[{"instanceId":"i-test123"}]`, r.PostForm.Get("Dimensions"))
		assert.Equal(t, "60", r.PostForm.Get("Period"))
		status, data := respond(r.PostForm)
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	p, err := New(Aliyun, Credentials{AccessKey: "test-id", SecretKey: "test-secret"}, &http.Client{Transport: transport})
	require.NoError(t, err)
	return p.(EgressProvider)
}

func aliyunMetricData(data, next string) string {
	return fmt.Sprintf(`{"Success":true,"Code":"200","Period":"60","Datapoints":%q,"NextToken":%q}`, data, next)
}

func TestAliyunEgress(t *testing.T) {
	from := time.Unix(aliyunEgressBase, 0).UTC()
	calls := 0
	p := aliyunMetricsClient(t, func(values url.Values) (int, string) {
		calls++
		assert.Equal(t, "1704067200000", values.Get("StartTime"))
		assert.Equal(t, "1704067440000", values.Get("EndTime"))
		if calls == 1 {
			assert.False(t, values.Has("NextToken"))
			return 200, aliyunMetricData(`[
				{"instanceId":"i-test123","ip":"192.0.2.1","timestamp":1704067440000,"Average":1.6,"Maximum":900},
				{"instanceId":"i-test123","ip":"192.0.2.1","timestamp":1704067320000,"Average":0},
				{"instanceId":"i-test123","ip":"192.0.2.1","timestamp":1704067380000,"Average":null},
				{"instanceId":"i-test123","ip":"192.0.2.1","timestamp":1704067260000,"Average":8}
			]`, "more+/=")
		}
		assert.Equal(t, "more+/=", values.Get("NextToken"))
		return 200, aliyunMetricData(`[
			{"instanceId":"i-test123","ip":"192.0.2.1","timestamp":1704067260000,"Average":8},
			{"instanceId":"i-test123","ip":"2001:db8::2","timestamp":1704067260000,"Average":8},
			{"instanceId":"i-test123","ip":"10.2.3.4","timestamp":1704067380000,"Average":999},
			{"instanceId":"i-test123","ip":"192.0.2.1","timestamp":1704067200000,"Average":999},
			{"instanceId":"i-test123","ip":"192.0.2.1","timestamp":1704067500000,"Average":999},
			{"instanceId":"i-foreign","ip":"192.0.2.1","timestamp":1704067380000,"Average":999}
		]`, "")
	})
	points, err := p.Egress(t.Context(), aliyunTestRegion, aliyunTestID, from, from.Add(4*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	assert.Equal(t, []EgressPoint{
		{StartUnix: aliyunEgressBase, Bytes: 120},
		{StartUnix: aliyunEgressBase + 60, Bytes: 0},
		{StartUnix: aliyunEgressBase + 180, Bytes: 12},
	}, points)
}

func TestAliyunEgressMissingAndErrors(t *testing.T) {
	from := time.Unix(aliyunEgressBase, 0).UTC()
	for _, tc := range []struct {
		name   string
		status int
		data   string
		want   error
	}{
		{"empty", 200, aliyunMetricData("[]", ""), nil},
		{"released", 404, `{"Code":"ResourceNotFound"}`, nil},
		{"access", 403, `{"Code":"Forbidden.RAM","Message":"private diagnostic"}`, ErrEgressDenied},
		{"denied", 200, `{"Success":false,"Code":"NoPermission"}`, ErrEgressDenied},
		{"throttle", 403, `{"Code":"Throttling.User"}`, errAliyunEgress},
		{"invalid", 200, `{"Code":"200","Success":true,"Datapoints":"private diagnostic"}`, errAliyunEgress},
		{"period", 200, `{"Code":"200","Success":true,"Period":"300","Datapoints":"[{}]"}`, errAliyunEgress},
		{"negative", 200, aliyunMetricData(`[{"instanceId":"i-test123","ip":"192.0.2.1","timestamp":1704067260000,"Average":-1}]`, ""), errAliyunEgress},
		{"overflow", 200, aliyunMetricData(`[{"instanceId":"i-test123","ip":"192.0.2.1","timestamp":1704067260000,"Average":1e99}]`, ""), errAliyunEgress},
		{"cursor loop", 200, aliyunMetricData("[]", "repeat"), errAliyunEgress},
		{"conflicting points", 200, aliyunMetricData(`[
			{"instanceId":"i-test123","ip":"192.0.2.1","timestamp":1704067260000,"Average":8},
			{"instanceId":"i-test123","ip":"192.0.2.1","timestamp":1704067260000,"Average":9}
		]`, ""), errAliyunEgress},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := aliyunMetricsClient(t, func(url.Values) (int, string) { return tc.status, tc.data })
			points, err := p.Egress(t.Context(), aliyunTestRegion, aliyunTestID, from, from.Add(time.Minute))
			assert.Nil(t, points)
			assert.ErrorIs(t, err, tc.want)
		})
	}
}

func TestAliyunEgressValidation(t *testing.T) {
	from := time.Unix(aliyunEgressBase, 0).UTC()
	p := aliyunMetricsClient(t, func(url.Values) (int, string) {
		t.Fatal("invalid queries must not call CloudMonitor")
		return 0, ""
	})
	_, err := p.Egress(t.Context(), "cn-hangzhou.invalid", aliyunTestID, from, from.Add(time.Minute))
	require.Error(t, err)
	_, err = p.Egress(t.Context(), aliyunTestRegion, `i-x"}]`, from, from.Add(time.Minute))
	require.Error(t, err)
	_, err = p.Egress(t.Context(), aliyunTestRegion, aliyunTestID, from, from.Add(30*time.Second))
	require.Error(t, err)
	_, err = p.Egress(t.Context(), aliyunTestRegion, aliyunTestID, from, from.Add(32*24*time.Hour))
	require.Error(t, err)
}
