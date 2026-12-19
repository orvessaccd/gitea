// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package updatechecker

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gitea.dev/modules/jsonlimit"
	"gitea.dev/modules/proxy"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/system"

	"github.com/hashicorp/go-version"
)

type checkerState struct {
	LatestVersion string
	SourceHash    [sha256.Size]byte
}

func (checkerState) StateName() string {
	return "update-checker"
}

func allowedEndpoint(u *url.URL) bool {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	for _, domain := range []string{"gitea.com", "gitea.io"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return false
		}
	}
	return true
}

func configuredEndpoint() string {
	section, _ := setting.CfgProvider.GetSection("cron.update_checker")
	if !setting.ConfigSectionKeyBool(section, "ENABLED") {
		return ""
	}
	endpoint := strings.TrimSpace(setting.ConfigSectionKeyString(section, "HTTP_ENDPOINT"))
	u, err := url.Parse(endpoint)
	if err != nil || !allowedEndpoint(u) {
		return ""
	}
	return endpoint
}

func Enabled() bool {
	return configuredEndpoint() != ""
}

func Check(ctx context.Context) error {
	endpoint := configuredEndpoint()
	if endpoint == "" {
		return nil
	}
	httpClient := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			Proxy: proxy.Proxy(),
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 || !allowedEndpoint(req.URL) {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	defer httpClient.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected update feed status %d", resp.StatusCode)
	}

	type respType struct {
		Latest struct {
			Version string `json:"version"`
		} `json:"latest"`
	}
	respData := respType{}
	err = jsonlimit.DecodeWithLimit(resp.Body, 100*1024, &respData)
	if err != nil {
		return err
	}

	return system.AppState.Set(ctx, &checkerState{
		LatestVersion: respData.Latest.Version,
		SourceHash:    sha256.Sum256([]byte(endpoint)),
	})
}

// AvailableVersion only shows a newer release from the configured feed.
func AvailableVersion(ctx context.Context) string {
	endpoint := configuredEndpoint()
	if endpoint == "" {
		return ""
	}
	curVer, err := version.NewVersion(setting.AppVer)
	if err != nil {
		return ""
	}
	item := new(checkerState)
	if err := system.AppState.Get(ctx, item); err != nil || item.SourceHash != sha256.Sum256([]byte(endpoint)) {
		return ""
	}
	remoteVer, err := version.NewVersion(item.LatestVersion)
	if err != nil || !curVer.LessThan(remoteVer) {
		return ""
	}
	return item.LatestVersion
}
