// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runnercloud

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gitea.dev/modules/json"
)

const (
	aliyunRunnerPrefix = "gitea-ci-"
	aliyunOwnerTag     = "gitea-managed-by"
	aliyunTokenTag     = "gitea-ci-token"
)

var (
	aliyunRegion      = regexp.MustCompile(`^[a-z]{2}(-[a-z0-9]+)+$`)
	aliyunToken       = regexp.MustCompile(`^[0-9a-f]{32}$`)
	aliyunID          = regexp.MustCompile(`^i-[a-zA-Z0-9-]{1,64}$`)
	errAliyunMissing  = errors.New("ECS instance not found")
	errAliyunIdentity = errors.New("ECS runner identity mismatch")
	errAliyunResponse = errors.New("invalid ECS response")
	errAliyunQuote    = errors.New("ECS hourly compute price unavailable")
)

type aliyunProvider struct {
	keys   Credentials
	client *http.Client
}

func newAliyun(keys Credentials, client *http.Client) Provider {
	timeout := client.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	return &aliyunProvider{keys: keys, client: &http.Client{
		Transport:     client.Transport,
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

type aliyunInstance struct {
	ID     string `json:"InstanceId"`
	Name   string `json:"InstanceName"`
	Region string `json:"RegionId"`
	Status string `json:"Status"`
	Tags   struct {
		Tag []struct {
			Key   string `json:"TagKey"`
			Value string `json:"TagValue"`
		} `json:"Tag"`
	} `json:"Tags"`
}

type aliyunResponse struct {
	Code        string `json:"Code"`
	RequestID   string `json:"RequestId"`
	NextToken   string `json:"NextToken"`
	InstanceIDs struct {
		IDs []string `json:"InstanceIdSet"`
	} `json:"InstanceIdSets"`
	Instances struct {
		Instance []aliyunInstance `json:"Instance"`
	} `json:"Instances"`
	PriceInfo struct {
		Price struct {
			Currency    string `json:"Currency"`
			DetailInfos struct {
				DetailInfo []struct {
					Resource   string  `json:"Resource"`
					TradePrice float64 `json:"TradePrice"`
				} `json:"DetailInfo"`
			} `json:"DetailInfos"`
		} `json:"Price"`
	} `json:"PriceInfo"`
}

// https://help.aliyun.com/zh/sdk/product-overview/v3-request-structure-and-signature
func (p *aliyunProvider) sign(req *http.Request, action, body, date, nonce string) {
	const algorithm = "ACS3-HMAC-SHA256"
	hash := sha256.Sum256([]byte(body))
	digest := hex.EncodeToString(hash[:])
	req.Header.Set("X-Acs-Action", action)
	req.Header.Set("X-Acs-Content-Sha256", digest)
	req.Header.Set("X-Acs-Date", date)
	req.Header.Set("X-Acs-Signature-Nonce", nonce)
	version := req.Header.Get("X-Acs-Version")
	if version == "" {
		version = "2014-05-26"
		req.Header.Set("X-Acs-Version", version)
	}

	names := "host;x-acs-action;x-acs-content-sha256;x-acs-date;x-acs-signature-nonce;x-acs-version"
	headers := "host:" + req.URL.Host + "\n"
	if contentType := req.Header.Get("Content-Type"); contentType != "" {
		names = "content-type;" + names
		headers = "content-type:" + contentType + "\n" + headers
	}
	headers += "x-acs-action:" + action + "\nx-acs-content-sha256:" + digest + "\nx-acs-date:" + date +
		"\nx-acs-signature-nonce:" + nonce + "\nx-acs-version:" + version + "\n"
	canonical := strings.Join([]string{req.Method, "/", req.URL.RawQuery, headers, names, digest}, "\n")
	signature := hmac.New(sha256.New, []byte(p.keys.SecretKey))
	fmt.Fprintf(signature, "%s\n%x", algorithm, sha256.Sum256([]byte(canonical)))
	req.Header.Set("Authorization", algorithm+" Credential="+p.keys.AccessKey+",SignedHeaders="+names+",Signature="+hex.EncodeToString(signature.Sum(nil)))
}

func (p *aliyunProvider) rpc(ctx context.Context, region, action string, params url.Values) (int, []byte, error) {
	if len(region) > 63 || !aliyunRegion.MatchString(region) {
		return 0, nil, errors.New("invalid Alibaba Cloud region")
	}
	host := "ecs." + region + ".aliyuncs.com"
	if action == aliyunMetricAction {
		host = "metrics." + region + ".aliyuncs.com"
	} else if region == "cn-north-2-gov-1" || region == "cn-hangzhou-finance" {
		host = "ecs.aliyuncs.com"
	}
	// Keep user data out of the request URL and any URL-based diagnostics.
	body := params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+host+"/", strings.NewReader(body))
	if err != nil {
		return 0, nil, errors.New("invalid Alibaba Cloud request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if action == aliyunMetricAction {
		req.Header.Set("X-Acs-Version", "2019-01-01")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return 0, nil, errors.New("Alibaba Cloud signature nonce unavailable")
	}
	p.sign(req, action, body, time.Now().UTC().Format(time.RFC3339), hex.EncodeToString(nonce[:]))
	resp, err := p.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		return 0, nil, fmt.Errorf("Alibaba Cloud %s request failed", action)
	}
	defer resp.Body.Close()
	const maxResponse = 1024 * 1024
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse {
		return 0, nil, errors.New("invalid Alibaba Cloud response")
	}
	return resp.StatusCode, data, nil
}

func (p *aliyunProvider) call(ctx context.Context, region, action string, params url.Values) (*aliyunResponse, error) {
	if action != "DeleteInstance" {
		params.Set("RegionId", region)
	}
	status, data, err := p.rpc(ctx, region, action, params)
	if err != nil {
		return nil, err
	}
	var result aliyunResponse
	err = json.Unmarshal(data, &result)
	if status != http.StatusOK || result.Code != "" {
		if err == nil && status == http.StatusNotFound && strings.EqualFold(result.Code, "InvalidInstanceId.NotFound") {
			return nil, errAliyunMissing
		}
		// Provider messages may echo parameters and signed request details.
		return nil, fmt.Errorf("ECS %s failed (HTTP %d)", action, status)
	}
	if err != nil || result.RequestID == "" {
		return nil, errAliyunResponse
	}
	return &result, nil
}

func aliyunTags(params url.Values, token string) {
	params.Set("Tag.1.Key", aliyunOwnerTag)
	params.Set("Tag.1.Value", "gitea-ci")
	params.Set("Tag.2.Key", aliyunTokenTag)
	params.Set("Tag.2.Value", token)
}

func (i *aliyunInstance) ownedBy(name string) bool {
	if i.Name != name {
		return false
	}
	var owner, token string
	for _, tag := range i.Tags.Tag {
		switch tag.Key {
		case aliyunOwnerTag:
			owner = tag.Value
		case aliyunTokenTag:
			token = tag.Value
		}
	}
	return owner == "gitea-ci" && aliyunToken.MatchString(token) && name == aliyunRunnerPrefix+token
}

func (p *aliyunProvider) lookup(ctx context.Context, region, id, name string) (Instance, error) {
	params := url.Values{"MaxResults": {"10"}}
	if name != "" && (!strings.HasPrefix(name, aliyunRunnerPrefix) || !aliyunToken.MatchString(strings.TrimPrefix(name, aliyunRunnerPrefix))) {
		return Instance{}, errAliyunIdentity
	}
	if id != "" && aliyunID.MatchString(id) {
		params.Set("InstanceIds", `["`+id+`"]`)
	} else if id == "" && name != "" {
		params.Set("InstanceName", name)
		aliyunTags(params, strings.TrimPrefix(name, aliyunRunnerPrefix))
	} else {
		return Instance{}, errAliyunIdentity
	}
	result, err := p.call(ctx, region, "DescribeInstances", params)
	if errors.Is(err, errAliyunMissing) {
		return Instance{State: "missing"}, nil
	}
	if err != nil {
		return Instance{}, err
	}
	rows := result.Instances.Instance
	if result.NextToken != "" || rows == nil || len(rows) > 1 {
		return Instance{}, errAliyunResponse
	}
	if len(rows) == 0 {
		return Instance{State: "missing"}, nil
	}
	row := &rows[0]
	if !aliyunID.MatchString(row.ID) || (id != "" && id != row.ID) || (row.Region != "" && row.Region != region) || (name != "" && !row.ownedBy(name)) {
		return Instance{}, errAliyunIdentity
	}
	instance := Instance{ID: row.ID, Name: row.Name}
	switch row.Status {
	case "Pending", "Starting":
		instance.State = "pending"
	case "Running":
		instance.State = "running"
	case "Stopping", "Stopped":
		instance.State = "stopped"
	default:
		return Instance{}, errAliyunResponse
	}
	return instance, nil
}

func (p *aliyunProvider) Describe(ctx context.Context, region, id string) (Instance, error) {
	return p.lookup(ctx, region, id, "")
}

func (p *aliyunProvider) Find(ctx context.Context, region, name, token string) (Instance, error) {
	if !aliyunToken.MatchString(token) || name != aliyunRunnerPrefix+token {
		return Instance{}, errAliyunIdentity
	}
	return p.lookup(ctx, region, "", name)
}

func aliyunReleaseTime(at time.Time) (string, error) {
	now := time.Now()
	// ECS discards seconds and rejects deadlines less than 30 minutes away.
	at = at.UTC().Truncate(time.Minute)
	if at.Before(now.Add(30*time.Minute)) || at.After(now.AddDate(3, 0, 0)) {
		return "", errors.New("invalid ECS automatic release time")
	}
	return at.Format(time.RFC3339), nil
}

func aliyunSpec(spec Spec) (url.Values, error) {
	// Zone suffixes vary by region, for example cn-hangzhou-i and ap-southeast-1a.
	if spec.InstanceType == "" || (spec.Zone != "" && (!strings.HasPrefix(spec.Zone, spec.Region) || spec.Zone == spec.Region || !aliyunRegion.MatchString(spec.Zone))) {
		return nil, errors.New("invalid ECS instance type or zone")
	}
	params := url.Values{"InstanceType": {spec.InstanceType}, "Amount": {"1"}, "SpotStrategy": {"NoSpot"}}
	if spec.Zone != "" {
		params.Set("ZoneId", spec.Zone)
	}
	if spec.Spot {
		params.Set("SpotStrategy", "SpotAsPriceGo")
		params.Set("SpotDuration", "1")
	}
	return params, nil
}

func (p *aliyunProvider) Create(ctx context.Context, req Launch) (string, error) {
	params, err := aliyunSpec(req.Spec)
	if err != nil {
		return "", err
	}
	if req.Image == "" || req.Subnet == "" || req.SecurityGroup == "" || len(req.UserData) == 0 ||
		len(req.UserData) > 32*1024 || req.DiskGiB < 0 || req.BandwidthMbps < 0 || req.BandwidthMbps > 100 {
		return "", errors.New("invalid ECS runner configuration")
	}
	release, err := aliyunReleaseTime(req.ReleaseAt)
	if err != nil {
		return "", err
	}
	existing, err := p.Find(ctx, req.Region, req.Name, req.Token)
	if err != nil || existing.State != "missing" {
		return existing.ID, err
	}
	aliyunTags(params, req.Token)
	params.Set("ClientToken", req.Token)
	params.Set("InstanceName", req.Name)
	params.Set("ImageId", req.Image)
	params.Set("InstanceChargeType", "PostPaid")
	params.Set("AutoReleaseTime", release)
	params.Set("VSwitchId", req.Subnet)
	params.Set("SecurityGroupId", req.SecurityGroup)
	params.Set("InternetChargeType", "PayByTraffic")
	params.Set("InternetMaxBandwidthOut", strconv.Itoa(req.BandwidthMbps))
	params.Set("HttpTokens", "required")
	params.Set("UserData", base64.StdEncoding.EncodeToString(req.UserData))
	if req.DiskType != "" {
		params.Set("SystemDisk.Category", req.DiskType)
	}
	if req.DiskGiB > 0 {
		params.Set("SystemDisk.Size", strconv.Itoa(req.DiskGiB))
	}
	result, err := p.call(ctx, req.Region, "RunInstances", params)
	if err != nil {
		return "", err
	}
	ids := result.InstanceIDs.IDs
	if len(ids) != 1 || !aliyunID.MatchString(ids[0]) {
		return "", errAliyunResponse
	}
	return ids[0], nil
}

func (p *aliyunProvider) SetRelease(ctx context.Context, region, id, name string, at time.Time) error {
	if name == "" || id == "" {
		return errAliyunIdentity
	}
	release, err := aliyunReleaseTime(at)
	if err != nil {
		return err
	}
	instance, err := p.lookup(ctx, region, id, name)
	if err != nil {
		return err
	}
	if instance.State == "missing" {
		return errAliyunMissing
	}
	_, err = p.call(ctx, region, "ModifyInstanceAutoReleaseTime", url.Values{"InstanceId": {id}, "AutoReleaseTime": {release}})
	return err
}

func (p *aliyunProvider) Terminate(ctx context.Context, region, id, name string) error {
	if name == "" || id == "" {
		return errAliyunIdentity
	}
	instance, err := p.lookup(ctx, region, id, name)
	if err != nil || instance.State == "missing" {
		return err
	}
	_, err = p.call(ctx, region, "DeleteInstance", url.Values{"InstanceId": {id}, "Force": {"true"}})
	if errors.Is(err, errAliyunMissing) {
		return nil
	}
	return err
}

func (p *aliyunProvider) Price(ctx context.Context, spec Spec) (Quote, error) {
	params, err := aliyunSpec(spec)
	if err != nil {
		return Quote{}, err
	}
	if spec.Spot && spec.Zone == "" {
		return Quote{}, errAliyunQuote
	}
	params.Set("ResourceType", "instance")
	params.Set("InstanceNetworkType", "vpc")
	params.Set("PriceUnit", "Hour")
	params.Set("Period", "1")
	result, err := p.call(ctx, spec.Region, "DescribePrice", params)
	if err != nil {
		return Quote{}, err
	}
	price := result.PriceInfo.Price
	if price.Currency != "CNY" && price.Currency != "USD" {
		return Quote{}, errAliyunQuote
	}
	var micros int64
	for _, item := range price.DetailInfos.DetailInfo {
		if item.Resource != "instanceType" {
			continue
		}
		value := math.Round(item.TradePrice * 1_000_000)
		if micros != 0 || value < 1 || value >= math.MaxInt64 {
			return Quote{}, errAliyunQuote
		}
		micros = int64(value)
	}
	if micros == 0 {
		return Quote{}, errAliyunQuote
	}
	return Quote{HourlyMicros: micros, Currency: price.Currency, Scope: "compute"}, nil
}
