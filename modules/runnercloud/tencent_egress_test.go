// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runnercloud

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const tencentEgressBase = 1704067200 // 2024-01-01 00:00 UTC

func tencentEgressData(stamps, values string) string {
	return fmt.Sprintf(`{"Response":{"RequestId":"mock","Period":60,"MetricName":"AccOuttraffic","DataPoints":[{"Dimensions":[{"Name":"InstanceId","Value":"ins-abcdefgh"}],"Timestamps":[%s],"Values":[%s]}]}}`, stamps, values)
}

func tencentEgressMock(t *testing.T, status int, reply func(string) string) *tencentProvider {
	t.Helper()
	client := &http.Client{Transport: tencentTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		require.Equal(t, "https://monitor.tencentcloudapi.com/", req.URL.String())
		assert.Equal(t, "GetMonitorData", req.Header.Get("X-TC-Action"))
		assert.Equal(t, "2018-07-24", req.Header.Get("X-TC-Version"))
		assert.Equal(t, "ap-shanghai", req.Header.Get("X-TC-Region"))
		assert.Contains(t, req.Header.Get("Authorization"), "/monitor/tc3_request,")
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(reply(string(body))))}, nil
	})}
	return &tencentProvider{keys: Credentials{AccessKey: "test-id", SecretKey: "test-key"}, client: client}
}

func TestTencentEgress(t *testing.T) {
	start := time.Unix(tencentEgressBase, 0).In(time.FixedZone("CST", 8*3600))
	p := tencentEgressMock(t, http.StatusOK, func(body string) string {
		assert.JSONEq(t, `{
			"Namespace":"QCE/CVM","MetricName":"AccOuttraffic","Period":60,
			"StartTime":"2024-01-01T00:00:00Z","EndTime":"2024-01-01T00:04:00Z",
			"Instances":[{"Dimensions":[{"Name":"InstanceId","Value":"ins-abcdefgh"}]}]
		}`, body)
		return tencentEgressData(
			"1704067320,1704067200,1704067380,1704067260,1704067440,1704067320,1704067140",
			"1.25,0,null,0.5,99,1.25,99")
	})
	got, err := p.Egress(t.Context(), "ap-shanghai", tencentTestID, start, start.Add(4*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, []EgressPoint{
		{StartUnix: tencentEgressBase, Bytes: 0},
		{StartUnix: tencentEgressBase + 60, Bytes: 512 * 1024},
		{StartUnix: tencentEgressBase + 120, Bytes: 1280 * 1024},
	}, got)
}

func TestTencentEgressBackfill(t *testing.T) {
	start := time.Unix(tencentEgressBase, 0).UTC()
	boundary := start.Add(7199 * time.Minute)
	calls := 0
	p := tencentEgressMock(t, http.StatusOK, func(body string) string {
		calls++
		if calls == 1 {
			assert.Contains(t, body, `"EndTime":"`+boundary.Format(time.RFC3339)+`"`)
			return tencentEgressData(fmt.Sprint(boundary.Unix()), "1")
		}
		assert.Contains(t, body, `"StartTime":"`+boundary.Format(time.RFC3339)+`"`)
		return tencentEgressData(fmt.Sprint(boundary.Unix()), "1.5")
	})
	got, err := p.Egress(t.Context(), "ap-shanghai", tencentTestID, start, boundary.Add(2*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	assert.Equal(t, []EgressPoint{{StartUnix: boundary.Unix(), Bytes: 1536 * 1024}}, got)
}

func TestTencentEgressCoverage(t *testing.T) {
	start := time.Unix(tencentEgressBase, 0)
	for _, tc := range []struct {
		name          string
		status        int
		data          string
		denied, empty bool
	}{
		{"no samples", 200, tencentEgressData("", ""), false, true},
		{"delayed", 200, tencentEgressData("1704067200", "null"), false, true},
		{"no access", 403, "private-details", true, false},
		{"CAM rejection", 200, `{"Response":{"Error":{"Code":"UnauthorizedOperation","Message":"private-details"}}}`, true, false},
		{"no CAM permission", 200, `{"Response":{"Error":{"Code":"AuthFailure.UnauthorizedOperation","Message":"private-details"}}}`, true, false},
		{"signature expired", 200, `{"Response":{"Error":{"Code":"AuthFailure.SignatureExpire","Message":"private-details"}}}`, false, false},
		{"released or denied", 200, `{"Response":{"Error":{"Code":"UnauthorizedOperation","Message":"Unauthorized operation or the instance has been destroyed private-details"}}}`, false, false},
		{"inbound", 200, strings.Replace(tencentEgressData("1704067200", "2"), "AccOuttraffic", "WanIntraffic", 1), false, false},
		{"internal", 200, strings.Replace(tencentEgressData("1704067200", "2"), "AccOuttraffic", "LanOuttraffic", 1), false, false},
		{"different instance", 200, strings.Replace(tencentEgressData("1704067200", "2"), tencentTestID, "ins-ijklmnop", 1), false, false},
		{"misaligned", 200, tencentEgressData("1704067201", "1"), false, false},
		{"negative", 200, tencentEgressData("1704067200", "-1"), false, false},
		{"inconsistent", 200, tencentEgressData("1704067200,1704067200", "1,2"), false, false},
		{"malformed", 200, tencentEgressData("1704067200", ""), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tencentEgressMock(t, tc.status, func(string) string { return tc.data })
			got, err := p.Egress(t.Context(), "ap-shanghai", tencentTestID, start, start.Add(time.Minute))
			assert.Nil(t, got)
			if tc.empty {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "private-details")
			if tc.denied {
				assert.ErrorIs(t, err, ErrEgressDenied)
			} else {
				assert.NotErrorIs(t, err, ErrEgressDenied)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := (&tencentProvider{}).Egress(ctx, "ap-shanghai", tencentTestID, start, start.Add(time.Minute))
	require.ErrorIs(t, err, context.Canceled)
}
