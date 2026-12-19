// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"gitea.dev/models/unittest"
	"gitea.dev/modules/json"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaAdminCLI(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	var out bytes.Buffer
	const line = `{"request_id":"cli:example","owner_id":2,"download_bytes":256,"at":"2025-06-15T00:00:00Z","source":"object"}`
	run := func(args string) error {
		out.Reset()
		cmd := newQuotaCommand()
		cmd.Writer = &out
		cmd.Reader = strings.NewReader(line + "\n" + line + "\n")
		return cmd.Run(t.Context(), strings.Fields("quota "+args))
	}
	require.ErrorIs(t, run("health --admin-id 2"), util.ErrPermissionDenied)
	require.ErrorIs(t, run("policies --admin-id 1"), util.ErrInvalidArgument)
	require.ErrorIs(t, run("policies --admin-id 1 --site --owner-id 2"), util.ErrInvalidArgument)

	const setPolicy = "set-policy --admin-id 1 --owner-id 2 --resource artifact_bytes --mode hard --reason maintenance"
	require.ErrorIs(t, run(setPolicy), util.ErrInvalidArgument)
	require.NoError(t, run(setPolicy+" --limit 8192 --item-limit 4096 --retention-days 7"))
	require.NoError(t, run(setPolicy+" --limit 0"))
	require.NoError(t, run("policies --admin-id 1 --owner-id 2 --page-size 1000"))
	var listed struct {
		PageSize int               `json:"page_size"`
		Total    int64             `json:"total"`
		Items    []api.QuotaPolicy `json:"items"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &listed))
	assert.Equal(t, min(1000, setting.API.MaxResponseItems), listed.PageSize)
	assert.EqualValues(t, 1, listed.Total)
	require.Len(t, listed.Items, 1)
	assert.Equal(t, "hard", listed.Items[0].Mode)
	assert.Zero(t, listed.Items[0].Limit)
	assert.EqualValues(t, 4096, listed.Items[0].ItemLimit)
	assert.EqualValues(t, 7, listed.Items[0].RetentionDays)
	require.NoError(t, run(setPolicy+" --limit 0 --item-limit 0 --retention-days 0"))
	require.NoError(t, run("policies --admin-id 1 --owner-id 2"))
	require.NoError(t, json.Unmarshal(out.Bytes(), &listed))
	require.Len(t, listed.Items, 1)
	assert.Zero(t, listed.Items[0].ItemLimit)
	assert.Zero(t, listed.Items[0].RetentionDays)

	const add = "add-usage --admin-id 1 --owner-id 2 --resource runner_seconds --key cli-job-42 --amount 90 --at 2025-06-15T00:00:00Z --reason recovery"
	require.ErrorIs(t, run(add+" --actor-id 1"), util.ErrInvalidArgument)
	require.NoError(t, run(add+" --actor-id 2"))
	require.ErrorIs(t, run("events --admin-id 1 --owner-id 2 --object-id 42"), util.ErrInvalidArgument)
	require.NoError(t, run("events --admin-id 1 --owner-id 2 --object-kind task --object-id 42"))

	const large = "13392000000000000000"
	const scope = " --admin-id 1 --owner-id 2 --resource storage_byte_seconds"
	require.NoError(t, run("set-policy"+scope+" --reason trial --mode hard --limit "+large))
	require.ErrorContains(t, run("grant"+scope+" --reason increase --amount "+large), "direct")
	require.ErrorIs(t, run("grant"+scope+" --reason increase --direct=false --amount "+large), util.ErrInvalidArgument)
	require.NoError(t, run("grant"+scope+" --reason increase --direct --amount "+large))
	var grant api.QuotaGrant
	require.NoError(t, json.Unmarshal(out.Bytes(), &grant))
	assert.Equal(t, large, grant.AmountExact)
	review := "review --admin-id 1 --owner-id 2 --id " + strconv.FormatInt(grant.ID, 10) + " --reason done --decision "
	require.ErrorIs(t, run(review+"approved"), util.ErrPermissionDenied)
	require.ErrorIs(t, run(review+"rejected"), util.ErrPermissionDenied)
	require.NoError(t, run(review+"revoked"))
	require.NoError(t, run("grants --admin-id 1 --site --status revoked"))
	var adjustments struct {
		Total int64            `json:"total"`
		Items []api.QuotaGrant `json:"items"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &adjustments))
	assert.EqualValues(t, 1, adjustments.Total)
	require.Len(t, adjustments.Items, 1)
	assert.Equal(t, grant.ID, adjustments.Items[0].ID)
	require.NoError(t, run("add-usage"+scope+" --reason recover --at 2025-06-15T00:00:00Z --key storage-cli --amount "+large))
	require.NoError(t, run("events"+scope+" --source manual"))
	assert.Contains(t, out.String(), `"amount_exact":"`+large+`"`)

	require.NoError(t, run("traffic-import --admin-id 1 --file -"))
	assert.JSONEq(t, `{"processed":2}`, out.String())
	require.NoError(t, run("events --admin-id 1 --owner-id 2 --month 2025-06 --resource download_bytes"))
	var events struct {
		Total int64            `json:"total"`
		Items []api.QuotaEvent `json:"items"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &events))
	assert.EqualValues(t, 1, events.Total)
	require.Len(t, events.Items, 1)
	assert.EqualValues(t, 256, events.Items[0].Amount)
}
