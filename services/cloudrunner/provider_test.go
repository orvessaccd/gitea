// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"net/http"
	"testing"

	cloud_model "gitea.dev/models/cloudrunner"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCloudMachineEndpoint(t *testing.T) {
	defer test.MockVariableValue(&setting.AppURL, "https://git.test/code/")()
	require.NoError(t, CheckEndpoint())
	for _, endpoint := range []string{"http://git.test/", "https://localhost/", "https://127.0.0.1:3000/", "https://[::1]/", "https://login@git.test/"} {
		setting.AppURL = endpoint
		assert.Error(t, CheckEndpoint())
	}
	assert.ErrorIs(t, providerClient.CheckRedirect(nil, nil), http.ErrUseLastResponse)
	pool := &cloud_model.Pool{Region: "region-one", JobImage: "local/build:1"}
	assert.True(t, SpecFor(pool, false).Spot)
	assert.False(t, SpecFor(pool, true).Spot)
}
