// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runnercloud

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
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

const (
	aliyunTestToken  = "0123456789abcdef0123456789abcdef"
	aliyunTestName   = "gitea-ci-" + aliyunTestToken
	aliyunTestRegion = "cn-hangzhou"
	aliyunTestID     = "i-test123"
	aliyunTestRow    = `{"InstanceId":"i-test123","InstanceName":"` + aliyunTestName + `","Status":"Running","RegionId":"cn-hangzhou","Tags":{"Tag":[{"TagKey":"gitea-managed-by","TagValue":"gitea-ci"},{"TagKey":"gitea-ci-token","TagValue":"` + aliyunTestToken + `"}]}}`
)

type aliyunTransport func(*http.Request) (*http.Response, error)

func (f aliyunTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func aliyunTestProvider(t *testing.T, respond func(string, url.Values) (int, string)) Provider {
	t.Helper()
	transport := aliyunTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		require.Equal(t, "https", req.URL.Scheme)
		require.Equal(t, "ecs.cn-hangzhou.aliyuncs.com", req.URL.Host)
		require.Equal(t, "/", req.URL.Path)
		require.True(t, req.URL.RawQuery == "")
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, "2014-05-26", req.Header.Get("X-Acs-Version"))
		require.Equal(t, "application/x-www-form-urlencoded", req.Header.Get("Content-Type"))
		require.True(t, strings.Contains(req.Header.Get("Authorization"), "SignedHeaders=content-type;host;"))
		body, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(body)), req.Header.Get("X-Acs-Content-Sha256"))
		values, err := url.ParseQuery(string(body))
		require.NoError(t, err)
		status, result := respond(req.Header.Get("X-Acs-Action"), values)
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(result))}, nil
	})
	p, err := New(Aliyun, Credentials{AccessKey: "test-id", SecretKey: "test-secret"}, &http.Client{Transport: transport})
	require.NoError(t, err)
	return p
}

func TestAliyunSignature(t *testing.T) {
	// Published ACS3 test vector, with the date and nonce from the canonical request.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://ecs.cn-shanghai.aliyuncs.com/?ImageId=win2019_1809_x64_dtc_zh-cn_40G_alibase_20230811.vhd&RegionId=cn-shanghai", nil)
	require.NoError(t, err)
	p := &aliyunProvider{keys: Credentials{AccessKey: "YourAccessKeyId", SecretKey: "YourAccessKeySecret"}}
	p.sign(req, "RunInstances", "", "2023-10-26T10:22:32Z", "3156853299f313e23d1673dc12e1703d")
	assert.True(t, strings.HasSuffix(req.Header.Get("Authorization"), ",Signature=06563a9e1b43f5dfe96b81484da74bceab24a1d853912eee15083a6f0f3283c0"))
}

func TestAliyunLifecycle(t *testing.T) {
	for _, spot := range []bool{true, false} {
		t.Run(fmt.Sprintf("spot=%t", spot), func(t *testing.T) {
			ctx := t.Context()
			launch := Launch{
				Spec: Spec{
					Region: aliyunTestRegion, Zone: "cn-hangzhou-i", InstanceType: "ecs.g6.large",
					Image: "m-test", Subnet: "vsw-test", SecurityGroup: "sg-test",
					Spot: spot, DiskType: "cloud_essd", DiskGiB: 40, BandwidthMbps: 5,
				},
				Name: aliyunTestName, Token: aliyunTestToken, UserData: []byte{0xfb, 0xff},
				ReleaseAt: time.Now().Add(time.Hour),
			}
			if !spot {
				launch.ReleaseAt = launch.ReleaseAt.Add(time.Hour)
			}
			next := launch.ReleaseAt.Add(time.Hour)
			var creates, deletes, schedules int
			p := aliyunTestProvider(t, func(action string, values url.Values) (int, string) {
				if action != "DeleteInstance" {
					assert.Equal(t, aliyunTestRegion, values.Get("RegionId"))
				}
				switch action {
				case "DescribeInstances":
					if values.Has("InstanceName") {
						assert.Equal(t, aliyunTestName, values.Get("InstanceName"))
						assert.Equal(t, "gitea-managed-by", values.Get("Tag.1.Key"))
						assert.Equal(t, aliyunTestToken, values.Get("Tag.2.Value"))
					} else {
						assert.Equal(t, `["i-test123"]`, values.Get("InstanceIds"))
					}
					if creates == 0 || deletes > 0 {
						return 200, `{"RequestId":"r","Instances":{"Instance":[]}}`
					}
					return 200, `{"RequestId":"r","Instances":{"Instance":[` + aliyunTestRow + `]}}`
				case "RunInstances":
					creates++
					assert.Equal(t, "1", values.Get("Amount"))
					assert.Equal(t, aliyunTestName, values.Get("InstanceName"))
					assert.Equal(t, aliyunTestToken, values.Get("ClientToken"))
					assert.Equal(t, "gitea-ci", values.Get("Tag.1.Value"))
					assert.Equal(t, "gitea-ci-token", values.Get("Tag.2.Key"))
					assert.Equal(t, aliyunTestToken, values.Get("Tag.2.Value"))
					assert.Equal(t, "PostPaid", values.Get("InstanceChargeType"))
					assert.Equal(t, "required", values.Get("HttpTokens"))
					assert.Equal(t, "40", values.Get("SystemDisk.Size"))
					assert.Equal(t, "vsw-test", values.Get("VSwitchId"))
					assert.Equal(t, launch.ReleaseAt.UTC().Truncate(time.Minute).Format(time.RFC3339), values.Get("AutoReleaseTime"))
					assert.True(t, values.Get("UserData") == base64.StdEncoding.EncodeToString(launch.UserData))
					if spot {
						assert.Equal(t, "SpotAsPriceGo", values.Get("SpotStrategy"))
						assert.Equal(t, "1", values.Get("SpotDuration"))
					} else {
						assert.Equal(t, "NoSpot", values.Get("SpotStrategy"))
						assert.False(t, values.Has("SpotDuration"))
					}
					return 200, `{"RequestId":"r","InstanceIdSets":{"InstanceIdSet":["i-test123"]}}`
				case "ModifyInstanceAutoReleaseTime":
					schedules++
					assert.Equal(t, next.UTC().Truncate(time.Minute).Format(time.RFC3339), values.Get("AutoReleaseTime"))
					assert.Equal(t, aliyunTestID, values.Get("InstanceId"))
				case "DeleteInstance":
					deletes++
					assert.Equal(t, "true", values.Get("Force"))
					assert.Equal(t, aliyunTestID, values.Get("InstanceId"))
				default:
					t.Fatalf("unexpected ECS action %s", action)
				}
				return 200, `{"RequestId":"r"}`
			})
			for range 2 {
				id, err := p.Create(ctx, launch)
				require.NoError(t, err)
				assert.Equal(t, aliyunTestID, id)
			}
			assert.Equal(t, 1, creates)
			instance, err := p.Describe(ctx, launch.Region, aliyunTestID)
			require.NoError(t, err)
			assert.Equal(t, Instance{ID: aliyunTestID, Name: aliyunTestName, State: "running"}, instance)
			require.NoError(t, p.SetRelease(ctx, launch.Region, instance.ID, instance.Name, next))
			assert.Equal(t, 1, schedules)
			for range 2 {
				require.NoError(t, p.Terminate(ctx, launch.Region, instance.ID, instance.Name))
			}
			assert.Equal(t, 1, deletes)
			missing, err := p.Describe(ctx, launch.Region, instance.ID)
			require.NoError(t, err)
			assert.Equal(t, Instance{State: "missing"}, missing)
		})
	}
}

func TestAliyunRefusesUnownedInstances(t *testing.T) {
	ctx := t.Context()
	for _, row := range []string{
		strings.Replace(aliyunTestRow, aliyunTestName, "unrelated", 1),
		strings.Replace(aliyunTestRow, "gitea-ci-token", "other-token", 1),
		strings.Replace(aliyunTestRow, "gitea-managed-by", "other", 1),
		aliyunTestRow + "," + aliyunTestRow,
	} {
		p := aliyunTestProvider(t, func(action string, _ url.Values) (int, string) {
			require.Equal(t, "DescribeInstances", action)
			return 200, `{"RequestId":"r","Instances":{"Instance":[` + row + `]}}`
		})
		_, err := p.Find(ctx, aliyunTestRegion, aliyunTestName, aliyunTestToken)
		require.Error(t, err)
		require.Error(t, p.Terminate(ctx, aliyunTestRegion, aliyunTestID, aliyunTestName))
		require.Error(t, p.SetRelease(ctx, aliyunTestRegion, aliyunTestID, aliyunTestName, time.Now().Add(time.Hour)))
	}
}

func TestAliyunPrice(t *testing.T) {
	spec := Spec{Region: aliyunTestRegion, Zone: "cn-hangzhou-i", InstanceType: "ecs.g6.large"}
	for _, spot := range []bool{true, false} {
		spec.Spot = spot
		p := aliyunTestProvider(t, func(action string, values url.Values) (int, string) {
			require.Equal(t, "DescribePrice", action)
			assert.Equal(t, "Hour", values.Get("PriceUnit"))
			assert.Equal(t, "1", values.Get("Period"))
			assert.Equal(t, "1", values.Get("Amount"))
			assert.Equal(t, spec.Zone, values.Get("ZoneId"))
			assert.Equal(t, spot, values.Get("SpotStrategy") == "SpotAsPriceGo")
			assert.Equal(t, spot, values.Get("SpotDuration") == "1")
			return 200, `{"RequestId":"r","PriceInfo":{"Price":{"Currency":"CNY","TradePrice":0.99,"DetailInfos":{"DetailInfo":[{"Resource":"systemDisk","TradePrice":0.1},{"Resource":"instanceType","TradePrice":0.037891}]}}}}`
		})
		quote, err := p.Price(t.Context(), spec)
		require.NoError(t, err)
		assert.Equal(t, Quote{Currency: "CNY", HourlyMicros: 37891, Scope: "compute"}, quote)
	}
	p := aliyunTestProvider(t, func(string, url.Values) (int, string) {
		return 200, `{"RequestId":"r","PriceInfo":{"Price":{"Currency":"USD","TradePrice":1.2}}}`
	})
	_, err := p.Price(t.Context(), spec)
	require.ErrorIs(t, err, errAliyunQuote)
}

func TestAliyunRejectsUnsafeRequests(t *testing.T) {
	ctx := t.Context()
	calls := 0
	transport := aliyunTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		calls++
		switch calls {
		case 1:
			return &http.Response{StatusCode: 307, Header: http.Header{"Location": {"https://example.org/"}}, Body: http.NoBody}, nil
		case 2:
			return nil, errors.New("sensitive transport detail")
		default:
			return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader(`{"Code":"sensitive code","Message":"sensitive parameter"}`))}, nil
		}
	})
	p := newAliyun(Credentials{AccessKey: "test-id", SecretKey: "test-secret"}, &http.Client{Transport: transport})
	for _, region := range []string{"", "https://example.org", "cn-hangzhou.example.org", "cn-hangzhou@other", "cn-hangzhou/"} {
		_, err := p.Describe(ctx, region, aliyunTestID)
		require.Error(t, err)
	}
	require.Error(t, p.Terminate(ctx, aliyunTestRegion, aliyunTestID, ""))
	require.Error(t, p.SetRelease(ctx, aliyunTestRegion, aliyunTestID, aliyunTestName, time.Now().Add(time.Minute)))
	require.Zero(t, calls)
	for i := range 3 {
		_, err := p.Describe(ctx, aliyunTestRegion, aliyunTestID)
		require.Error(t, err)
		assert.Equal(t, i+1, calls)
		assert.False(t, strings.Contains(err.Error(), "sensitive"))
	}
}
