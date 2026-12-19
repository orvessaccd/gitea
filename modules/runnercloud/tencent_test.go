// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runnercloud

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gitea.dev/modules/json"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	tencentTestToken   = "dcba1234dcba1234dcba1234dcba1234"
	tencentTestName    = "gitea-ci-" + tencentTestToken
	tencentTestID      = "ins-abcdefgh"
	tencentTestVM      = `"TotalCount":1,"InstanceSet":[{"InstanceId":"ins-abcdefgh","InstanceName":"` + tencentTestName + `","InstanceState":"RUNNING","InstanceChargeType":"POSTPAID_BY_HOUR","Tags":[{"Key":"gitea-managed-by","Value":"gitea-ci"},{"Key":"gitea-ci-token","Value":"` + tencentTestToken + `"}]}]`
	tencentTestMissing = `"Error":{"Code":"InvalidInstanceId.NotFound"}`
)

type tencentTransport func(*http.Request) (*http.Response, error)

func (f tencentTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type tencentReply struct{ action, fields string }

func tencentTestProvider(t *testing.T, replies ...tencentReply) (Provider, *[]map[string]any) {
	t.Helper()
	var calls []map[string]any
	t.Cleanup(func() { assert.Len(t, calls, len(replies)) })
	client := &http.Client{Transport: tencentTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		require.Less(t, len(calls), len(replies))
		next := replies[len(calls)]
		assert.Equal(t, "https://cvm.tencentcloudapi.com/", r.URL.String())
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, next.action, r.Header.Get("X-TC-Action"))
		assert.Equal(t, "2017-03-12", r.Header.Get("X-TC-Version"))
		assert.Equal(t, "ap-shanghai", r.Header.Get("X-TC-Region"))
		assert.Contains(t, r.Header.Get("Authorization"), "TC3-HMAC-SHA256 Credential=test-id/")
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		calls = append(calls, body)
		result := `{"Response":{"RequestId":"test"`
		if next.fields != "" {
			result += "," + next.fields
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(result + "}}"))}, nil
	})}
	p, err := New(Tencent, Credentials{AccessKey: "test-id", SecretKey: "test-key"}, client)
	require.NoError(t, err)
	return p, &calls
}

func tencentSpec() Spec {
	return Spec{Region: "ap-shanghai", Zone: "ap-shanghai-2", Image: "img-example", InstanceType: "S5.MEDIUM4",
		VPC: "vpc-example", Subnet: "subnet-example", SecurityGroup: "sg-example", DiskType: "CLOUD_SSD", DiskGiB: 50, BandwidthMbps: 3}
}

func TestTencentSignature(t *testing.T) {
	c := tencentProvider{keys: Credentials{AccessKey: "test-id", SecretKey: "test-key"}}
	r := httptest.NewRequest(http.MethodPost, "https://cvm.tencentcloudapi.com/", nil)
	now := time.Unix(1551113065, 0).In(time.FixedZone("CST", 8*3600))
	c.sign(r, "DescribeInstances", "ap-shanghai", []byte(`{"InstanceIds":["ins-abcdefgh"]}`), now)
	assert.Equal(t, "1551113065", r.Header.Get("X-TC-Timestamp"))
	assert.Equal(t, "TC3-HMAC-SHA256 Credential=test-id/2019-02-25/cvm/tc3_request, SignedHeaders=content-type;host;x-tc-action, Signature=c41d54a96775bbc64676313bf11daa363866cb141506e7a9c79708efe1af65f0", r.Header.Get("Authorization"))
}

func TestTencentLaunch(t *testing.T) {
	ctx := t.Context()
	run := tencentReply{"RunInstances", `"InstanceIdSet":["ins-abcdefgh"]`}
	missing := tencentReply{"DescribeInstances", `"TotalCount":0,"InstanceSet":[]`}
	p, calls := tencentTestProvider(t, tencentReply{"DescribeInstances", `"Error":{"Code":"InvalidParameterValue.TagKeyNotFound"}`},
		run, tencentReply{"DescribeInstances", tencentTestVM}, missing, run)
	in := Launch{Spec: tencentSpec(), Name: tencentTestName, Token: tencentTestToken, UserData: []byte("#cloud-config\n"), ReleaseAt: time.Now().Add(time.Hour)}
	for range 2 {
		id, err := p.Create(ctx, in)
		require.NoError(t, err)
		assert.Equal(t, tencentTestID, id)
	}
	assert.Equal(t, (*calls)[0], (*calls)[2])
	body := (*calls)[1]
	assert.Equal(t, tencentTestToken, body["ClientToken"])
	assert.Equal(t, tencentTestName, body["InstanceName"])
	assert.Equal(t, base64.StdEncoding.EncodeToString(in.UserData), body["UserData"])
	assert.EqualValues(t, 1, body["InstanceCount"])
	assert.Equal(t, "POSTPAID_BY_HOUR", body["InstanceChargeType"])
	assert.Equal(t, map[string]any{"TimerAction": "TerminateInstances", "ActionTime": in.ReleaseAt.UTC().Format(time.RFC3339)}, body["ActionTimer"])
	assert.Equal(t, map[string]any{"VpcId": "vpc-example", "SubnetId": "subnet-example"}, body["VirtualPrivateCloud"])
	assert.Equal(t, []any{"sg-example"}, body["SecurityGroupIds"])
	assert.Equal(t, map[string]any{"DiskType": "CLOUD_SSD", "DiskSize": float64(50)}, body["SystemDisk"])
	assert.Equal(t, map[string]any{"InternetChargeType": "TRAFFIC_POSTPAID_BY_HOUR", "InternetMaxBandwidthOut": float64(3), "PublicIpAssigned": true}, body["InternetAccessible"])
	tags, err := json.Marshal(body["TagSpecification"])
	require.NoError(t, err)
	assert.JSONEq(t, `[{"ResourceType":"instance","Tags":[{"Key":"gitea-managed-by","Value":"gitea-ci"},{"Key":"gitea-ci-token","Value":"`+in.Token+`"}]}]`, string(tags))
	in.Spot = true
	_, err = p.Create(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, "SPOTPAID", (*calls)[4]["InstanceChargeType"])
	assert.NotContains(t, (*calls)[4], "ActionTimer")
	in.SecurityGroup = ""
	_, err = p.Create(ctx, in)
	require.Error(t, err)
}

func TestTencentLookupAndTermination(t *testing.T) {
	ctx := t.Context()
	const region = "ap-shanghai"
	vm := tencentReply{"DescribeInstances", tencentTestVM}
	wrong := tencentReply{"DescribeInstances", strings.Replace(tencentTestVM, "gitea-ci-token", "different-tag", 1)}
	p, calls := tencentTestProvider(t, vm, vm, wrong, wrong, vm, tencentReply{"TerminateInstances", tencentTestMissing},
		tencentReply{"DescribeInstances", tencentTestMissing}, tencentReply{"DescribeInstances", `"TotalCount":0,"InstanceSet":[]`})
	want := Instance{ID: tencentTestID, Name: tencentTestName, State: "running"}
	found, err := p.Find(ctx, region, tencentTestName, tencentTestToken)
	require.NoError(t, err)
	assert.Equal(t, want, found)
	assert.NotContains(t, (*calls)[0], "InstanceIds")
	assert.Contains(t, (*calls)[0], "Filters")
	instance, err := p.Describe(ctx, region, tencentTestID)
	require.NoError(t, err)
	assert.Equal(t, want, instance)
	_, err = p.Find(ctx, region, tencentTestName, tencentTestToken)
	require.ErrorIs(t, err, errTencentOwnership)
	require.ErrorIs(t, p.Terminate(ctx, region, tencentTestID, tencentTestName), errTencentOwnership)
	require.NoError(t, p.Terminate(ctx, region, tencentTestID, tencentTestName))
	assert.Equal(t, map[string]any{"InstanceIds": []any{tencentTestID}}, (*calls)[5])
	instance, err = p.Describe(ctx, region, tencentTestID)
	require.NoError(t, err)
	assert.Equal(t, Instance{State: "missing"}, instance)
	instance, err = p.Find(ctx, region, tencentTestName, tencentTestToken)
	require.NoError(t, err)
	assert.Equal(t, Instance{State: "missing"}, instance)
}

func TestTencentRelease(t *testing.T) {
	ctx := t.Context()
	vm := tencentReply{"DescribeInstances", tencentTestVM}
	spot := tencentReply{"DescribeInstances", strings.Replace(tencentTestVM, "POSTPAID_BY_HOUR", "SPOTPAID", 1)}
	at := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	timer := tencentReply{"DescribeInstancesActionTimer", fmt.Sprintf(`"ActionTimers":[{"InstanceId":"ins-abcdefgh","Status":"UNDO","TimerAction":"TerminateInstances","ActionTime":"%s","ActionTimerId":"timer"}]`, at.Format(time.RFC3339))}
	add := tencentReply{"ImportInstancesActionTimer", `"ActionTimerIds":["timer"]`}
	p, calls := tencentTestProvider(t, spot, vm, tencentReply{"DescribeInstancesActionTimer", `"ActionTimers":[]`}, add, vm, timer, vm, timer,
		tencentReply{"DeleteInstancesActionTimer", ""}, tencentReply{"ImportInstancesActionTimer", `"Error":{"Code":"UnsupportedOperation.NotSupportImportInstancesActionTimer"}`}, add)
	set := func(at time.Time) error { return p.SetRelease(ctx, "ap-shanghai", tencentTestID, tencentTestName, at) }
	require.ErrorIs(t, set(at), ErrUnsupported)
	require.NoError(t, set(at))
	require.NoError(t, set(at))
	require.ErrorIs(t, set(at.Add(time.Hour)), ErrUnsupported)
	assert.Equal(t, (*calls)[3], (*calls)[10], "restore the original deadline when replacement fails")
	assert.NotEqual(t, (*calls)[3], (*calls)[9])
}

func TestTencentQuote(t *testing.T) {
	quote := func(item string) tencentReply {
		return tencentReply{"InquiryPriceRunInstances", `"Price":{"InstancePrice":{` + item + `},"BandwidthPrice":{"ChargeUnit":"GB","UnitPrice":0.8}}`}
	}
	p, calls := tencentTestProvider(t, quote(`"ChargeUnit":"HOUR","UnitPrice":1.23,"UnitPriceDiscount":0.123456`), quote(`"ChargeUnit":"HOUR","UnitPrice":2.4`), quote(`"ChargeUnit":"GB","UnitPrice":1`), quote(`"ChargeUnit":"HOUR"`))
	spec := tencentSpec()
	spec.Spot = true
	q, err := p.Price(t.Context(), spec)
	require.NoError(t, err)
	assert.Equal(t, Quote{Currency: "CNY", Scope: "instance", HourlyMicros: 123456}, q)
	assert.Equal(t, "SPOTPAID", (*calls)[0]["InstanceChargeType"])
	assert.NotContains(t, (*calls)[0], "UserData")
	assert.NotContains(t, (*calls)[0], "ClientToken")
	spec.Spot = false
	q, err = p.Price(t.Context(), spec)
	require.NoError(t, err)
	assert.EqualValues(t, 2400000, q.HourlyMicros)
	for range 2 {
		_, err = p.Price(t.Context(), spec)
		require.Error(t, err)
	}
}

func TestTencentRequestSafety(t *testing.T) {
	const sensitive = "test-key test-id private-cloud-init"
	client := &http.Client{Transport: tencentTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "cvm.tencentcloudapi.com", r.URL.Host)
		return &http.Response{StatusCode: http.StatusTemporaryRedirect, Header: http.Header{"Location": []string{"https://example.invalid/"}}, Body: http.NoBody}, nil
	})}
	p := newTencent(Credentials{AccessKey: "test-id", SecretKey: "test-key"}, client)
	_, err := p.Price(t.Context(), tencentSpec())
	require.Error(t, err)
	client.Transport = tencentTransport(func(*http.Request) (*http.Response, error) { return nil, errors.New(sensitive) })
	p = newTencent(Credentials{AccessKey: "test-id", SecretKey: "test-key"}, client)
	_, err = p.Price(t.Context(), tencentSpec())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), sensitive)
	p, _ = tencentTestProvider(t, tencentReply{"DescribeInstances", `"TotalCount":0,"InstanceSet":[]`},
		tencentReply{"RunInstances", `"Error":{"Code":"unknown","Message":"` + sensitive + `"}`})
	_, err = p.Create(t.Context(), Launch{Spec: tencentSpec(), Name: tencentTestName, Token: tencentTestToken, UserData: []byte("private-cloud-init")})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), sensitive)
}
