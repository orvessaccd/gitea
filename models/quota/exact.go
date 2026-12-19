// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"math/big"
	"strings"

	"gitea.dev/modules/util"
)

// ParseExact validates the optional byte-second amount before it reaches the
// ledger. Callers decide whether their operation permits negative amounts.
// A nonempty exact value takes precedence over the compatibility integer.
func ParseExact(resource string, amount int64, raw string) (value int64, normalized string, err error) {
	if raw == "" {
		return amount, "", nil
	}
	digits := strings.TrimPrefix(raw, "-")
	if resource != "storage_byte_seconds" || len(digits) == 0 || len(digits) > 48 {
		return 0, "", util.ErrInvalidArgument
	}
	for _, ch := range digits {
		if ch < '0' || ch > '9' {
			return 0, "", util.ErrInvalidArgument
		}
	}
	n, ok := new(big.Int).SetString(raw, 10)
	if !ok {
		return 0, "", util.ErrInvalidArgument
	}
	value, normalized = exactPair(n)
	return value, normalized, nil
}

func exactPair(n *big.Int) (int64, string) {
	if n.IsInt64() {
		return n.Int64(), ""
	}
	return saturated(n), n.String()
}

// Unlimited is represented by -1. Finite balances never go below zero, even
// while an already-running job or an existing file continues to accrue use.
func (u *Usage) deduct(n *big.Int) {
	if u.Remaining < 0 || n.Sign() <= 0 {
		return
	}
	left := exact(u.RemainingExact, u.Remaining)
	left.Sub(left, n)
	if left.Sign() < 0 {
		left.SetInt64(0)
	}
	u.Remaining, u.RemainingExact = exactPair(left)
}

func (u *Usage) remaining() *big.Int {
	return exact(u.RemainingExact, u.Remaining)
}
