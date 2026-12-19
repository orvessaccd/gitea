// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"math/big"
	"time"

	"gitea.dev/modules/util"
)

// Seconds, decimal GB and GB-hours share this denominator in millionths of a yuan.
const chargeDivisor = 3600 * BillingGB

func chargeFactor(resource string) int64 {
	switch resource {
	case "runner_seconds":
		return BillingGB
	case RunnerEgressBytes, "upload_bytes", "download_bytes":
		return 3600
	case "storage_byte_seconds":
		return 1
	}
	return 0
}

func chargeUnits(resource string, quantity *big.Int, price int64) *big.Int {
	return new(big.Int).Mul(quantity, product(price, chargeFactor(resource)))
}

// Only admission rounds up: a positive price requires a nonempty budget.
// Actual usage posts whole microyuan with the remainder carried to the next charge.
func admissionMicros(units *big.Int) *big.Int {
	n := new(big.Int).Add(units, big.NewInt(chargeDivisor-1))
	return n.Quo(n, big.NewInt(chargeDivisor))
}

func estimateCharge(ctx context.Context, e Event) (*big.Int, error) {
	resource := e.Resource
	if isStorage(resource) || resource == "storage_bytes" {
		// A new file has no known retention time. Probe the budget without
		// charging for time until the storage interval actually elapses.
		resource, e.Amount, e.AmountExact = "storage_byte_seconds", 1, ""
	}
	if chargeFactor(resource) == 0 {
		return new(big.Int), nil
	}
	amount := exact(e.AmountExact, e.Amount)
	var price int64
	if e.UnitPriceMicros != nil {
		price = *e.UnitPriceMicros
		if resource == "runner_seconds" {
			amount.SetInt64(e.RawAmount)
		}
	} else {
		card, err := PricesAt(ctx, e.At)
		if err != nil {
			return nil, err
		}
		price = card.UnitPrice(resource)
	}
	return admissionMicros(chargeUnits(resource, amount, price)), nil
}

func checkBudget(ctx context.Context, a Account, parent int64, charge *big.Int, at time.Time, omit string) error {
	if charge.Sign() <= 0 {
		return nil
	}
	var p *Period
	for _, scope := range accounts(a, parent) {
		limit, hard, _, err := EffectiveLimit(ctx, scope, CNYMicros, at)
		if err != nil {
			return err
		}
		if !hard || limit < 0 {
			continue
		}
		if p == nil {
			p, err = periodAt(ctx, clockGroup(a, parent), at, false)
			if err != nil {
				return err
			}
		}
		if err := checkOne(ctx, scope, a.OwnerID, CNYMicros, charge, p, at, omit); err != nil {
			return err
		}
	}
	return nil
}

// CheckCharge uses a cloud lease price instead of the site's current rate.
func CheckCharge(ctx context.Context, ownerID int64, resource string, amount, unitPriceMicros int64) error {
	if resource != "runner_seconds" && resource != RunnerEgressBytes || amount < 0 || unitPriceMicros < 0 {
		return util.ErrInvalidArgument
	}
	return checkAccount(ctx, Account{OwnerID: ownerID}, resource, amount, &unitPriceMicros)
}

// CheckCloudCharges checks the first second and byte together before provisioning.
func CheckCloudCharges(ctx context.Context, ownerID, hourlyMicros, egressGBMicros int64) error {
	if ownerID <= 0 || hourlyMicros < 0 || egressGBMicros < 0 {
		return util.ErrInvalidArgument
	}
	a := Account{OwnerID: ownerID}
	parent, err := currentParent(ctx, a)
	if err != nil {
		return err
	}
	at := nowUTC()
	one := big.NewInt(1)
	for _, resource := range []string{"runner_seconds", RunnerEgressBytes} {
		if err := checkDelta(ctx, a, parent, resource, one, at, ""); err != nil {
			return err
		}
	}
	total := chargeUnits("runner_seconds", one, hourlyMicros)
	total.Add(total, chargeUnits(RunnerEgressBytes, one, egressGBMicros))
	return checkBudget(ctx, a, parent, admissionMicros(total), at, "")
}
