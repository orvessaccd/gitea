// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package runnercloud

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gitea.dev/modules/json"
)

const (
	tencentContentType = "application/json; charset=utf-8"
	tencentSpot        = "SPOTPAID"
	tencentOnDemand    = "POSTPAID_BY_HOUR"
	tencentOwnerTag    = "gitea-managed-by"
	tencentTokenTag    = "gitea-ci-token"
)

var (
	tencentTokenPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
	tencentIDPattern    = regexp.MustCompile(`^ins-[a-z0-9]{1,64}$`)
	errTencentMissing   = errors.New("Tencent CVM instance not found")
	errTencentResponse  = errors.New("invalid Tencent Cloud response")
	errTencentDenied    = errors.New("Tencent Cloud authorization failed")
	errTencentOwnership = errors.New("Tencent CVM runner identity mismatch")
)

type tencentProvider struct {
	keys   Credentials
	client *http.Client
}

func newTencent(keys Credentials, client *http.Client) Provider {
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.Jar = nil
	if c.Timeout == 0 {
		c.Timeout = 30 * time.Second
	}
	return &tencentProvider{keys: keys, client: &c}
}

func tencentSHA256(data []byte) string {
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func tencentMAC(key []byte, value string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(value))
	return mac.Sum(nil)
}

func tencentAPI(action string) (service, version string) {
	if action == "GetMonitorData" {
		return "monitor", "2018-07-24"
	}
	return "cvm", "2017-03-12"
}

// https://cloud.tencent.com/document/api/213/30654
func (c *tencentProvider) sign(req *http.Request, action, region string, body []byte, now time.Time) {
	const signedHeaders = "content-type;host;x-tc-action"
	service, version := tencentAPI(action)
	stamp := strconv.FormatInt(now.Unix(), 10)
	date := now.UTC().Format(time.DateOnly)
	scope := date + "/" + service + "/tc3_request"
	canonical := "POST\n/\n\ncontent-type:" + tencentContentType + "\nhost:" + req.URL.Host +
		"\nx-tc-action:" + strings.ToLower(action) + "\n\n" + signedHeaders + "\n" + tencentSHA256(body)
	toSign := "TC3-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + tencentSHA256([]byte(canonical))
	dayKey := tencentMAC([]byte("TC3"+c.keys.SecretKey), date)
	key := tencentMAC(tencentMAC(dayKey, service), "tc3_request")
	signature := hex.EncodeToString(tencentMAC(key, toSign))
	req.Header.Set("Content-Type", tencentContentType)
	req.Header.Set("X-TC-Action", action)
	req.Header.Set("X-TC-Version", version)
	req.Header.Set("X-TC-Region", region)
	req.Header.Set("X-TC-Timestamp", stamp)
	req.Header.Set("Authorization", "TC3-HMAC-SHA256 Credential="+c.keys.AccessKey+"/"+scope+
		", SignedHeaders="+signedHeaders+", Signature="+signature)
}

type tencentTag struct {
	Key, Value string
}

type tencentVM struct {
	ID     string `json:"InstanceId"`
	Name   string `json:"InstanceName"`
	State  string `json:"InstanceState"`
	Charge string `json:"InstanceChargeType"`
	Tags   []tencentTag
}

type tencentTimer struct {
	ID                      string `json:"ActionTimerId,omitempty"`
	InstanceID              string `json:"InstanceId,omitempty"`
	Status                  string `json:",omitempty"`
	TimerAction, ActionTime string
}

type tencentResult struct {
	RequestID      string `json:"RequestId"`
	Error          *struct{ Code string }
	InstanceIDs    []string `json:"InstanceIdSet"`
	InstanceSet    []tencentVM
	TotalCount     *int
	ActionTimers   []tencentTimer
	ActionTimerIDs []string `json:"ActionTimerIds"`
	Price          struct {
		InstancePrice struct {
			ChargeUnit        string
			UnitPrice         float64
			UnitPriceDiscount *float64
		}
	}
}

func (c *tencentProvider) request(ctx context.Context, region, action string, params map[string]any, envelope any) error {
	if strings.TrimSpace(region) == "" {
		return errors.New("Tencent Cloud region required")
	}
	body, err := json.MarshalDeterministic(params)
	if err != nil {
		return errors.New("invalid Tencent Cloud parameters")
	}
	service, _ := tencentAPI(action)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+service+".tencentcloudapi.com/", bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid Tencent Cloud request")
	}
	c.sign(req, action, region, body, time.Now())
	res, err := c.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Tencent Cloud connection failed")
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return errTencentDenied
	}
	if res.StatusCode != http.StatusOK {
		return errors.New("Tencent Cloud HTTP request failed")
	}
	const maxResponse = 1024 * 1024
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil || len(raw) > maxResponse || json.Unmarshal(raw, envelope) != nil {
		return errTencentResponse
	}
	return nil
}

func (c *tencentProvider) call(ctx context.Context, region, action string, params map[string]any) (*tencentResult, error) {
	var envelope struct{ Response *tencentResult }
	if err := c.request(ctx, region, action, params, &envelope); err != nil {
		return nil, err
	}
	if envelope.Response == nil {
		return nil, errTencentResponse
	}
	out := envelope.Response
	if out.Error != nil {
		// The provider's message can echo request parameters including cloud-init.
		switch out.Error.Code {
		case "InvalidInstanceId.NotFound":
			return nil, errTencentMissing
		case "InvalidParameterValue.TagKeyNotFound":
			if action == "DescribeInstances" && params["Filters"] != nil {
				return nil, errTencentMissing
			}
		case "UnsupportedOperation.NotSupportImportInstancesActionTimer":
			return nil, ErrUnsupported
		}
		if strings.HasPrefix(out.Error.Code, "AuthFailure.") || strings.HasPrefix(out.Error.Code, "UnauthorizedOperation") {
			return nil, errTencentDenied
		}
		return nil, errors.New("Tencent CVM rejected " + action)
	}
	if out.RequestID == "" {
		return nil, errTencentResponse
	}
	return out, nil
}

func tencentParams(s Spec, launch bool) (map[string]any, error) {
	if s.Region == "" || s.Zone == "" || s.InstanceType == "" || s.Image == "" || s.VPC == "" || s.Subnet == "" ||
		s.SecurityGroup == "" || s.DiskGiB < 0 || s.BandwidthMbps < 0 {
		return nil, errors.New("invalid Tencent CVM instance configuration")
	}
	network := map[string]any{"InternetChargeType": "TRAFFIC_POSTPAID_BY_HOUR", "InternetMaxBandwidthOut": s.BandwidthMbps}
	if launch {
		network["PublicIpAssigned"] = s.BandwidthMbps > 0
	}
	params := map[string]any{
		"Placement":           map[string]string{"Zone": s.Zone},
		"InstanceCount":       1,
		"InstanceType":        s.InstanceType,
		"ImageId":             s.Image,
		"VirtualPrivateCloud": map[string]string{"VpcId": s.VPC, "SubnetId": s.Subnet},
		"SecurityGroupIds":    []string{s.SecurityGroup},
		"InternetAccessible":  network,
		"InstanceChargeType":  tencentOnDemand,
	}
	if s.Spot {
		// Omitting InstanceMarketOptions uses CVM's current market bid.
		params["InstanceChargeType"] = tencentSpot
	}
	disk := map[string]any{}
	if s.DiskType != "" {
		disk["DiskType"] = s.DiskType
	}
	if s.DiskGiB > 0 {
		disk["DiskSize"] = s.DiskGiB
	}
	if len(disk) > 0 {
		params["SystemDisk"] = disk
	}
	return params, nil
}

func tencentValidName(name, token string) bool {
	return tencentTokenPattern.MatchString(token) && name == "gitea-ci-"+token
}

func tencentDeadline(at time.Time) tencentTimer {
	return tencentTimer{TimerAction: "TerminateInstances", ActionTime: at.UTC().Format(time.RFC3339)}
}

func (c *tencentProvider) Create(ctx context.Context, req Launch) (string, error) {
	if !tencentValidName(req.Name, req.Token) || len(req.UserData) == 0 || len(req.UserData) > 16*1024 {
		return "", errors.New("invalid Tencent CVM runner data")
	}
	params, err := tencentParams(req.Spec, true)
	if err != nil {
		return "", err
	}
	params["ClientToken"] = req.Token
	params["InstanceName"] = req.Name
	params["UserData"] = base64.StdEncoding.EncodeToString(req.UserData)
	params["TagSpecification"] = []map[string]any{{
		"ResourceType": "instance",
		"Tags":         []tencentTag{{Key: tencentOwnerTag, Value: "gitea-ci"}, {Key: tencentTokenTag, Value: req.Token}},
	}}
	if !req.Spot && !req.ReleaseAt.IsZero() {
		if !req.ReleaseAt.Truncate(time.Second).After(time.Now().Add(5 * time.Minute)) {
			return "", ErrUnsupported
		}
		params["ActionTimer"] = tencentDeadline(req.ReleaseAt)
	}
	existing, err := c.Find(ctx, req.Region, req.Name, req.Token)
	if err != nil || existing.State != "missing" {
		return existing.ID, err
	}
	res, err := c.call(ctx, req.Region, "RunInstances", params)
	if err != nil {
		return "", err
	}
	if len(res.InstanceIDs) != 1 || !tencentIDPattern.MatchString(res.InstanceIDs[0]) {
		return "", errTencentResponse
	}
	return res.InstanceIDs[0], nil
}

func (vm tencentVM) owned(name, token string) bool {
	if vm.Name != name || !tencentValidName(name, token) || (vm.Charge != tencentOnDemand && vm.Charge != tencentSpot) {
		return false
	}
	var owner, tagged bool
	for _, tag := range vm.Tags {
		switch tag.Key {
		case tencentOwnerTag:
			owner = tag.Value == "gitea-ci"
		case tencentTokenTag:
			tagged = tag.Value == token
		}
	}
	return owner && tagged
}

func (vm tencentVM) instance() Instance {
	if vm.ID == "" {
		return Instance{State: "missing"}
	}
	state := "pending"
	switch vm.State {
	case "RUNNING":
		state = "running"
	case "STOPPED", "STOPPING", "SHUTDOWN", "LAUNCH_FAILED", "TERMINATING":
		state = "stopped"
	}
	return Instance{ID: vm.ID, Name: vm.Name, State: state}
}

func (c *tencentProvider) lookup(ctx context.Context, region, id, name, token string) (tencentVM, error) {
	params := map[string]any{}
	if id != "" {
		if !tencentIDPattern.MatchString(id) {
			return tencentVM{}, errTencentOwnership
		}
		params["InstanceIds"] = []string{id}
	} else {
		if !tencentValidName(name, token) {
			return tencentVM{}, errTencentOwnership
		}
		params["Filters"] = []map[string]any{
			{"Name": "instance-name", "Values": []string{name}},
			{"Name": "tag:" + tencentTokenTag, "Values": []string{token}},
		}
		params["Limit"] = 2
	}
	res, err := c.call(ctx, region, "DescribeInstances", params)
	if errors.Is(err, errTencentMissing) {
		return tencentVM{}, nil
	}
	if err != nil {
		return tencentVM{}, err
	}
	if res.TotalCount == nil || *res.TotalCount != len(res.InstanceSet) || len(res.InstanceSet) > 1 {
		return tencentVM{}, errTencentResponse
	}
	if len(res.InstanceSet) == 0 {
		return tencentVM{}, nil
	}
	vm := res.InstanceSet[0]
	if !tencentIDPattern.MatchString(vm.ID) || vm.State == "" || id != "" && id != vm.ID {
		return tencentVM{}, errTencentResponse
	}
	if name != "" && !vm.owned(name, token) {
		return tencentVM{}, errTencentOwnership
	}
	return vm, nil
}

func (c *tencentProvider) Describe(ctx context.Context, region, id string) (Instance, error) {
	vm, err := c.lookup(ctx, region, id, "", "")
	if err != nil {
		return Instance{}, err
	}
	return vm.instance(), nil
}

func (c *tencentProvider) Find(ctx context.Context, region, name, token string) (Instance, error) {
	vm, err := c.lookup(ctx, region, "", name, token)
	if err != nil {
		return Instance{}, err
	}
	return vm.instance(), nil
}

func (c *tencentProvider) managed(ctx context.Context, region, id, name string) (tencentVM, error) {
	token := strings.TrimPrefix(name, "gitea-ci-")
	if id == "" || !tencentValidName(name, token) {
		return tencentVM{}, errTencentOwnership
	}
	return c.lookup(ctx, region, id, name, token)
}

func (c *tencentProvider) Terminate(ctx context.Context, region, id, name string) error {
	vm, err := c.managed(ctx, region, id, name)
	if err != nil || vm.ID == "" || vm.State == "TERMINATING" {
		return err
	}
	_, err = c.call(ctx, region, "TerminateInstances", map[string]any{"InstanceIds": []string{id}})
	if errors.Is(err, errTencentMissing) {
		return nil
	}
	return err
}

func (c *tencentProvider) installTimer(ctx context.Context, region, id string, at time.Time) error {
	res, err := c.call(ctx, region, "ImportInstancesActionTimer", map[string]any{
		"InstanceIds": []string{id}, "ActionTimer": tencentDeadline(at),
	})
	if err != nil {
		return err
	}
	if len(res.ActionTimerIDs) != 1 || res.ActionTimerIDs[0] == "" {
		return errTencentResponse
	}
	return nil
}

func (c *tencentProvider) SetRelease(ctx context.Context, region, id, name string, at time.Time) error {
	vm, err := c.managed(ctx, region, id, name)
	if err != nil {
		return err
	}
	if vm.ID == "" {
		return errTencentMissing
	}
	at = at.Truncate(time.Second)
	if vm.Charge != tencentOnDemand || !at.After(time.Now().Add(5*time.Minute)) {
		return ErrUnsupported
	}
	res, err := c.call(ctx, region, "DescribeInstancesActionTimer", map[string]any{
		"InstanceIds": []string{id}, "TimerAction": "TerminateInstances", "StatusList": []string{"UNDO"},
	})
	if err != nil {
		return err
	}
	if len(res.ActionTimers) == 0 {
		return c.installTimer(ctx, region, id, at)
	}
	t := res.ActionTimers[0]
	old, err := time.Parse(time.RFC3339, t.ActionTime)
	if err != nil || len(res.ActionTimers) != 1 || t.ID == "" || t.InstanceID != id || t.Status != "UNDO" || t.TimerAction != "TerminateInstances" {
		return errTencentResponse
	}
	if old.Equal(at) {
		return nil
	}
	if !old.After(time.Now().Add(5 * time.Minute)) {
		return ErrUnsupported
	}
	// A lost response to either mutation may leave the instance without a timer.
	_, err = c.call(ctx, region, "DeleteInstancesActionTimer", map[string]any{"ActionTimerIds": []string{t.ID}})
	if err == nil {
		err = c.installTimer(ctx, region, id, at)
	}
	if err != nil {
		restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if restoreErr := c.installTimer(restore, region, id, old); restoreErr != nil {
			return errors.Join(err, errors.New("Tencent CVM release timer recovery could not be confirmed"))
		}
		return err
	}
	return nil
}

func (c *tencentProvider) Price(ctx context.Context, s Spec) (Quote, error) {
	params, err := tencentParams(s, false)
	if err != nil {
		return Quote{}, err
	}
	res, err := c.call(ctx, s.Region, "InquiryPriceRunInstances", params)
	if err != nil {
		return Quote{}, err
	}
	// InstancePrice is quoted in yuan for the initial usage tier. Traffic is billed separately per GB.
	p := res.Price.InstancePrice
	price := p.UnitPrice
	if p.UnitPriceDiscount != nil {
		price = *p.UnitPriceDiscount
	}
	micros := math.Round(price * 1_000_000)
	if p.ChargeUnit != "HOUR" || !(micros > 0 && micros < math.MaxInt64) {
		return Quote{}, errors.New("Tencent CVM hourly instance price unavailable")
	}
	return Quote{Currency: "CNY", Scope: "instance", HourlyMicros: int64(micros)}, nil
}
