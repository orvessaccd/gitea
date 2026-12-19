// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"net/url"
	"testing"

	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaAdminIDs(t *testing.T) {
	var owner, enterprise int64
	fields := map[string]*int64{"owner_id": &owner, "enterprise_id": &enterprise}
	for _, invalid := range [][]string{{""}, {"-1"}, {"0"}, {"two"}, {"1", "2"}, {"9223372036854775808"}} {
		require.ErrorIs(t, quotaIDs(url.Values{"owner_id": invalid}, fields), util.ErrInvalidArgument)
	}
	require.NoError(t, quotaIDs(url.Values{"owner_id": {"3"}, "enterprise_id": {"4"}}, fields))
	assert.EqualValues(t, 3, owner)
	assert.EqualValues(t, 4, enterprise)
}
