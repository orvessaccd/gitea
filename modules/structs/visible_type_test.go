// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package structs

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOrganizationVisibilityModes(t *testing.T) {
	for n, name := range []VisibilityString{"public", "limited", "private", "internal"} {
		mode, ok := OrgVisibilityMode(name)
		assert.True(t, ok)
		assert.Equal(t, VisibleType(n), mode)
		assert.Equal(t, string(name), mode.String())
	}
	assert.NotContains(t, VisibilityModes, VisibilityStringInternal)
	_, ok := OrgVisibilityMode("unrecognized")
	assert.False(t, ok)
}
