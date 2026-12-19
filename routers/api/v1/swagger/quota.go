// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package swagger

import api "gitea.dev/modules/structs"

// QuotaUsageSummary
// swagger:response QuotaUsageSummary
type swaggerResponseQuotaUsageSummary struct {
	// in:body
	Body api.QuotaUsageSummary `json:"body"`
}

// QuotaEventList
// swagger:response QuotaEventList
type swaggerResponseQuotaEventList struct {
	// in:body
	Body []api.QuotaEvent `json:"body"`
}

// QuotaPolicyList
// swagger:response QuotaPolicyList
type swaggerResponseQuotaPolicyList struct {
	// in:body
	Body []api.QuotaPolicy `json:"body"`
}

// QuotaGrantList
// swagger:response QuotaGrantList
type swaggerResponseQuotaGrantList struct {
	// in:body
	Body []api.QuotaGrant `json:"body"`
}

// QuotaGrant
// swagger:response QuotaGrant
type swaggerResponseQuotaGrant struct {
	// in:body
	Body api.QuotaGrant `json:"body"`
}

// QuotaPolicyChangeList
// swagger:response QuotaPolicyChangeList
type swaggerResponseQuotaPolicyChangeList struct {
	// in:body
	Body []api.QuotaPolicyChange `json:"body"`
}

// QuotaHealth
// swagger:response QuotaHealth
type swaggerResponseQuotaHealth struct {
	// in:body
	Body api.QuotaHealth `json:"body"`
}

// QuotaRunnerRateList
// swagger:response QuotaRunnerRateList
type swaggerResponseQuotaRunnerRateList struct {
	// in:body
	Body []api.QuotaRunnerRate `json:"body"`
}
