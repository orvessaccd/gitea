// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	cloud_model "gitea.dev/models/cloudrunner"
	"gitea.dev/modules/runnercloud"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
)

var cloudEndpointPattern = regexp.MustCompile(`^https://[A-Za-z0-9._:%/\[\]~+-]+$`)

// A cloud machine must be able to obtain a runner credential from the site securely.
func CheckEndpoint() error {
	return checkEndpointURL(setting.AppURL)
}

func checkEndpointURL(instanceURL string) error {
	u, err := url.Parse(instanceURL)
	if err != nil || !cloudEndpointPattern.MatchString(instanceURL) || u.User != nil ||
		strings.ContainsAny(u.Path, "\r\n\x00") || strings.HasSuffix(u.Host, ":") {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "cloud_runner.endpoint")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "cloud_runner.endpoint")
		}
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	ip := net.ParseIP(host)
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "cloud_runner.endpoint")
	}
	return nil
}

func SpecFor(pool *cloud_model.Pool, extended bool) runnercloud.Spec {
	return runnercloud.Spec{
		Region: pool.Region, Zone: pool.Zone, Image: pool.Image, InstanceType: pool.InstanceType,
		VPC: pool.VPC, Subnet: pool.Subnet, SecurityGroup: pool.SecurityGroup,
		DiskType: pool.DiskType, DiskGiB: pool.DiskGiB, BandwidthMbps: pool.BandwidthMbps,
		Spot: !extended,
	}
}

var providerClient = &http.Client{
	Timeout: 25 * time.Second,
	// A redirect must never replay signed requests or instance bootstrap data.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Disabled accounts remain usable by the controller for cleanup only.
func ProviderFor(ctx context.Context, account *cloud_model.Account) (runnercloud.Provider, error) {
	access, secret, err := cloud_model.GetCredentials(ctx, account.ID)
	if err != nil {
		return nil, err
	}
	return runnercloud.New(account.Provider, runnercloud.Credentials{AccessKey: access, SecretKey: secret}, providerClient)
}

func FetchQuote(ctx context.Context, pool *cloud_model.Pool, extended bool) (runnercloud.Quote, error) {
	if pool == nil || pool.ID <= 0 || pool.AccountID <= 0 {
		return runnercloud.Quote{}, util.ErrInvalidArgument
	}
	account, err := cloud_model.GetAccount(ctx, pool.AccountID)
	if err != nil {
		return runnercloud.Quote{}, err
	}
	if !account.Enabled {
		return runnercloud.Quote{}, util.ErrorWrapTranslatable(util.ErrPermissionDenied, "cloud_runner.enable_for_quote")
	}
	p, err := ProviderFor(ctx, account)
	if err != nil {
		return runnercloud.Quote{}, err
	}
	return p.Price(ctx, SpecFor(pool, extended))
}
