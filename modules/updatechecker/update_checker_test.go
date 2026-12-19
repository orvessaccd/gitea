// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package updatechecker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"gitea.dev/modules/json"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/system"
	"gitea.dev/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdatesRequireExplicitFeed(t *testing.T) {
	defer test.MockVariableValue(&setting.CfgProvider)()
	for _, config := range []string{
		"",
		"[cron.update_checker]\nENABLED = true",
		"[cron.update_checker]\nHTTP_ENDPOINT = https://updates.example.com",
		"[cron.update_checker]\nENABLED = false\nHTTP_ENDPOINT = https://updates.example.com",
		"[cron.update_checker]\nENABLED = true\nHTTP_ENDPOINT = https://dl.gitea.com/gitea/version.json",
		"[cron.update_checker]\nENABLED = true\nHTTP_ENDPOINT = https://DL.GITEA.IO.:443/gitea/version.json",
		"[cron.update_checker]\nENABLED = true\nHTTP_ENDPOINT = file:///version.json",
	} {
		cfg, err := setting.NewConfigProviderFromData(config)
		require.NoError(t, err)
		setting.CfgProvider = cfg
		assert.False(t, Enabled(), "config: %s", config)
		assert.Empty(t, AvailableVersion(t.Context()), "config: %s", config)
	}
}

type testStore struct {
	data []byte
}

func (s *testStore) Get(_ context.Context, item system.StateItem) error {
	return json.Unmarshal(s.data, item)
}

func (s *testStore) Set(_ context.Context, item system.StateItem) error {
	var err error
	s.data, err = json.Marshal(item)
	return err
}

func TestCustomFeed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://dl.gitea.com/gitea/version.json", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(`{"latest":{"version":"2.0.0"}}`))
	}))
	defer server.Close()

	cfg, err := setting.NewConfigProviderFromData("[cron.update_checker]\nENABLED = true\nHTTP_ENDPOINT = " + server.URL + "/version.json?token=secret")
	require.NoError(t, err)
	defer test.MockVariableValue(&setting.CfgProvider, cfg)()
	defer test.MockVariableValue(&setting.AppVer, "1.0.0")()
	store := &testStore{data: []byte(`{"LatestVersion":"3.0.0"}`)}
	defer test.MockVariableValue[system.StateStore](&system.AppState, store)()

	assert.True(t, Enabled())
	assert.Empty(t, AvailableVersion(t.Context()), "ignore legacy cache")
	require.NoError(t, Check(t.Context()))
	assert.NotContains(t, string(store.data), "secret")
	assert.Equal(t, "2.0.0", AvailableVersion(t.Context()))
	setting.AppVer = "2.0.0"
	assert.Empty(t, AvailableVersion(t.Context()))
	setting.AppVer = "1.0.0"
	cfg.Section("cron.update_checker").Key("HTTP_ENDPOINT").SetValue(server.URL + "/redirect")
	assert.Empty(t, AvailableVersion(t.Context()), "ignore data from a previous feed")
	assert.ErrorContains(t, Check(t.Context()), "302")
}
