// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"encoding/hex"

	"gitea.dev/modules/base"
	"gitea.dev/modules/util"
)

// NewEgressToken creates a per-instance capability limited to counter updates.
func NewEgressToken() (token, hash string) {
	token = hex.EncodeToString(util.CryptoRandomBytes(32))
	return token, base.EncodeSha256(token)
}
