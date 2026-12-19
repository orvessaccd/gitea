// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"context"
	"net/http"

	"gitea.dev/models/db"
	quota_model "gitea.dev/models/quota"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/web"
	gitea_context "gitea.dev/services/context"
	quota_service "gitea.dev/services/quota"
)

func GetQuotaUsage(ctx *gitea_context.APIContext) {
	// swagger:operation GET /admin/quotas/usage admin adminGetQuotaUsage
	// ---
	// summary: Get current or monthly usage for one owner or enterprise
	// produces:
	// - application/json
	// parameters:
	// - name: owner_id
	//   in: query
	//   description: User or organization ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: enterprise_id
	//   in: query
	//   description: Enterprise ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: month
	//   in: query
	//   description: Billing month in YYYY-MM format. Defaults to the current month.
	//   type: string
	// responses:
	//   "200":
	//     "$ref": "#/responses/QuotaUsageSummary"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, false)
	if admin == nil {
		return
	}
	result, err := admin.Usage(ctx, ctx.FormTrim("month"))
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	ctx.JSON(http.StatusOK, result)
}

func ListQuotaEvents(ctx *gitea_context.APIContext) {
	// swagger:operation GET /admin/quotas/events admin adminListQuotaEvents
	// ---
	// summary: List usage entries for one owner or enterprise
	// produces:
	// - application/json
	// parameters:
	// - name: owner_id
	//   in: query
	//   description: User or organization ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: enterprise_id
	//   in: query
	//   description: Enterprise ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: month
	//   in: query
	//   description: Billing month in YYYY-MM format. Defaults to all months.
	//   type: string
	// - name: resource
	//   in: query
	//   description: Resource key in base units. Selecting storage_byte_seconds and a month includes open intervals with ID zero.
	//   type: string
	// - name: source
	//   in: query
	//   description: Exact source name
	//   type: string
	// - name: child_id
	//   in: query
	//   description: Filter a pool by organization ID
	//   type: integer
	//   format: int64
	// - name: repo_id
	//   in: query
	//   description: Repository ID
	//   type: integer
	//   format: int64
	// - name: actor_id
	//   in: query
	//   description: Acting user ID
	//   type: integer
	//   format: int64
	// - name: runner_id
	//   in: query
	//   description: Runner ID
	//   type: integer
	//   format: int64
	// - name: task_id
	//   in: query
	//   description: Task ID
	//   type: integer
	//   format: int64
	// - name: object_kind
	//   in: query
	//   description: Type of object referenced by the event
	//   type: string
	//   enum: [attachment, release_attachment, package_blob, package_version, lfs, artifact, task, repository]
	// - name: object_id
	//   in: query
	//   description: Numeric object ID. Requires object_kind.
	//   type: integer
	//   format: int64
	// - name: max_id
	//   in: query
	//   description: Inclusive upper ID for paging through settled events
	//   type: integer
	//   format: int64
	// - name: page
	//   in: query
	//   description: Page number, starting at 1
	//   type: integer
	// - name: limit
	//   in: query
	//   description: Number of results per page
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/QuotaEventList"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, false)
	if admin == nil {
		return
	}
	filter := quota_model.EventFilter{
		Month: ctx.FormTrim("month"), Resource: ctx.FormTrim("resource"), Source: ctx.FormTrim("source"),
		ObjectKind: ctx.FormTrim("object_kind"),
	}
	if err := quotaIDs(ctx.Req.URL.Query(), map[string]*int64{
		"child_id": &filter.OwnerID, "repo_id": &filter.RepoID, "actor_id": &filter.ActorID,
		"runner_id": &filter.RunnerID, "task_id": &filter.TaskID, "object_id": &filter.ObjectID, "max_id": &filter.MaxID,
	}); err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	quotaList(ctx, func(reqCtx context.Context, opts db.ListOptions) ([]api.QuotaEvent, int64, error) {
		filter.Page, filter.PageSize = opts.Page, opts.PageSize
		return admin.Events(reqCtx, filter)
	})
}

func AddQuotaEvent(ctx *gitea_context.APIContext) {
	// swagger:operation POST /admin/quotas/events admin adminAddQuotaEvent
	// ---
	// summary: Backfill measured monthly usage with a stable request key
	// consumes:
	// - application/json
	// parameters:
	// - name: owner_id
	//   in: query
	//   description: User or organization ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: enterprise_id
	//   in: query
	//   description: Enterprise ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/AddQuotaEventOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, false)
	if admin == nil {
		return
	}
	form := web.GetForm[*api.AddQuotaEventOption](ctx)
	quotaUpdated(ctx, admin.AddUsage(ctx, *form))
}

func ReverseQuotaEvent(ctx *gitea_context.APIContext) {
	// swagger:operation POST /admin/quotas/events/{id}/reverse admin adminReverseQuotaEvent
	// ---
	// summary: Reverse one recorded event without deleting history
	// consumes:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: Ledger event ID
	//   type: integer
	//   format: int64
	//   required: true
	// - name: owner_id
	//   in: query
	//   description: User or organization ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: enterprise_id
	//   in: query
	//   description: Enterprise ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/ReverseQuotaEventOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, false)
	if admin == nil {
		return
	}
	form := web.GetForm[*api.ReverseQuotaEventOption](ctx)
	quotaUpdated(ctx, admin.ReverseUsage(ctx, quotaID(ctx.PathParam("id")), form.Reason))
}

func ListQuotaPolicies(ctx *gitea_context.APIContext) {
	// swagger:operation GET /admin/quotas/policies admin adminListQuotaPolicies
	// ---
	// summary: List scoped rules, or site defaults and named templates
	// produces:
	// - application/json
	// parameters:
	// - name: site
	//   in: query
	//   description: Set true for defaults or named templates. Omit both account IDs.
	//   type: boolean
	// - name: owner_id
	//   in: query
	//   description: User or organization ID. With enterprise_id, selects a child organization rule.
	//   type: integer
	//   format: int64
	// - name: enterprise_id
	//   in: query
	//   description: Enterprise ID. With owner_id, selects a child organization rule.
	//   type: integer
	//   format: int64
	// - name: page
	//   in: query
	//   description: Page number, starting at 1
	//   type: integer
	// - name: limit
	//   in: query
	//   description: Number of results per page
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/QuotaPolicyList"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, false)
	if admin == nil {
		return
	}
	quotaList(ctx, admin.Policies)
}

func SetQuotaPolicy(ctx *gitea_context.APIContext) {
	// swagger:operation PUT /admin/quotas/policies/{resource} admin adminSetQuotaPolicy
	// ---
	// summary: Replace a resource rule, or remove it with mode inherit
	// consumes:
	// - application/json
	// parameters:
	// - name: resource
	//   in: path
	//   description: Resource key in base units
	//   type: string
	//   required: true
	// - name: site
	//   in: query
	//   description: Set true for defaults or named templates. Omit both account IDs.
	//   type: boolean
	// - name: owner_id
	//   in: query
	//   description: User or organization ID. With enterprise_id, selects a child organization rule.
	//   type: integer
	//   format: int64
	// - name: enterprise_id
	//   in: query
	//   description: Enterprise ID. With owner_id, selects a child organization rule.
	//   type: integer
	//   format: int64
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/SetQuotaPolicyOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, false)
	if admin == nil {
		return
	}
	form := web.GetForm[*api.SetQuotaPolicyOption](ctx)
	quotaUpdated(ctx, admin.SetPolicy(ctx, ctx.PathParam("resource"), *form))
}

func AssignQuotaPlan(ctx *gitea_context.APIContext) {
	// swagger:operation PUT /admin/quotas/plan admin adminAssignQuotaPlan
	// ---
	// summary: Assign a template or remove the current assignment
	// consumes:
	// - application/json
	// parameters:
	// - name: owner_id
	//   in: query
	//   description: User or organization ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: enterprise_id
	//   in: query
	//   description: Enterprise ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/AssignQuotaPlanOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, false)
	if admin == nil {
		return
	}
	form := web.GetForm[*api.AssignQuotaPlanOption](ctx)
	quotaUpdated(ctx, admin.AssignPlan(ctx, *form))
}

func ListQuotaGrants(ctx *gitea_context.APIContext) {
	// swagger:operation GET /admin/quotas/grants admin adminListQuotaGrants
	// ---
	// summary: List direct quota adjustments and exemptions
	// produces:
	// - application/json
	// parameters:
	// - name: status
	//   in: query
	//   description: Filter by adjustment status
	//   type: string
	//   enum: [approved, revoked, expired]
	// - name: site
	//   in: query
	//   description: Set true to list all direct site adjustments. Omit both account IDs.
	//   type: boolean
	// - name: owner_id
	//   in: query
	//   description: User or organization ID. Omit enterprise_id.
	//   type: integer
	//   format: int64
	// - name: enterprise_id
	//   in: query
	//   description: Enterprise ID. Omit owner_id.
	//   type: integer
	//   format: int64
	// - name: page
	//   in: query
	//   description: Page number, starting at 1
	//   type: integer
	// - name: limit
	//   in: query
	//   description: Number of results per page
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/QuotaGrantList"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, false)
	if admin == nil {
		return
	}
	quotaList(ctx, func(reqCtx context.Context, opts db.ListOptions) ([]api.QuotaGrant, int64, error) {
		return admin.Grants(reqCtx, ctx.FormTrim("status"), opts)
	})
}

func CreateQuotaGrant(ctx *gitea_context.APIContext) {
	// swagger:operation POST /admin/quotas/grants admin adminCreateQuotaGrant
	// ---
	// summary: Apply a direct quota adjustment or exemption
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner_id
	//   in: query
	//   description: User or organization ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: enterprise_id
	//   in: query
	//   description: Enterprise ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/CreateQuotaGrantOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/QuotaGrant"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, false)
	if admin == nil {
		return
	}
	form := web.GetForm[*api.CreateQuotaGrantOption](ctx)
	result, err := admin.CreateGrant(ctx, *form)
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	ctx.JSON(http.StatusCreated, result)
}

func ReviewQuotaGrant(ctx *gitea_context.APIContext) {
	// swagger:operation POST /admin/quotas/grants/{id}/review admin adminReviewQuotaGrant
	// ---
	// summary: Revoke an active direct quota adjustment or exemption
	// consumes:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: Grant ID
	//   type: integer
	//   format: int64
	//   required: true
	// - name: owner_id
	//   in: query
	//   description: User or organization ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: enterprise_id
	//   in: query
	//   description: Enterprise ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/ReviewQuotaGrantOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, false)
	if admin == nil {
		return
	}
	form := web.GetForm[*api.ReviewQuotaGrantOption](ctx)
	quotaUpdated(ctx, admin.ReviewGrant(ctx, quotaID(ctx.PathParam("id")), *form))
}

func ListQuotaAudit(ctx *gitea_context.APIContext) {
	// swagger:operation GET /admin/quotas/audit admin adminListQuotaAudit
	// ---
	// summary: List quota management operations
	// produces:
	// - application/json
	// parameters:
	// - name: site
	//   in: query
	//   description: Set true to list records from all accounts. Omit both account IDs.
	//   type: boolean
	// - name: owner_id
	//   in: query
	//   description: User or organization ID. With enterprise_id, selects a child organization rule.
	//   type: integer
	//   format: int64
	// - name: enterprise_id
	//   in: query
	//   description: Enterprise ID. With owner_id, selects a child organization rule.
	//   type: integer
	//   format: int64
	// - name: page
	//   in: query
	//   description: Page number, starting at 1
	//   type: integer
	// - name: limit
	//   in: query
	//   description: Number of results per page
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/QuotaPolicyChangeList"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, false)
	if admin == nil {
		return
	}
	quotaList(ctx, admin.Audit)
}

func GetQuotaHealth(ctx *gitea_context.APIContext) {
	// swagger:operation GET /admin/quotas/health admin adminGetQuotaHealth
	// ---
	// summary: Get current site metering and reservation health
	// produces:
	// - application/json
	// responses:
	//   "200":
	//     "$ref": "#/responses/QuotaHealth"
	//   default:
	//     "$ref": "#/responses/error"

	result, err := quota_service.AdminHealth(ctx, quotaActor(ctx))
	if err != nil {
		ctx.APIErrorAuto(err)
		return
	}
	ctx.JSON(http.StatusOK, result)
}

func RecalculateQuota(ctx *gitea_context.APIContext) {
	// swagger:operation POST /admin/quotas/recalculate admin adminRecalculateQuota
	// ---
	// summary: Rebuild one monthly balance from recorded usage
	// consumes:
	// - application/json
	// parameters:
	// - name: owner_id
	//   in: query
	//   description: User or organization ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: enterprise_id
	//   in: query
	//   description: Enterprise ID. Supply exactly one account ID.
	//   type: integer
	//   format: int64
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/RecalculateQuotaOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, false)
	if admin == nil {
		return
	}
	form := web.GetForm[*api.RecalculateQuotaOption](ctx)
	quotaUpdated(ctx, admin.Recalculate(ctx, form.Month, form.Reason))
}

func ImportQuotaTraffic(ctx *gitea_context.APIContext) {
	// swagger:operation POST /admin/quotas/traffic admin adminImportQuotaTraffic
	// ---
	// summary: Record one measured transfer from trusted gateway or object storage logs
	// consumes:
	// - application/json
	// parameters:
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/QuotaTrafficEvent"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, true)
	if admin == nil {
		return
	}
	form := web.GetForm[*api.QuotaTrafficEvent](ctx)
	quotaUpdated(ctx, admin.ImportTrafficEvent(ctx, *form))
}

func ListQuotaRunnerRates(ctx *gitea_context.APIContext) {
	// swagger:operation GET /admin/quotas/runner-rates admin adminListQuotaRunnerRates
	// ---
	// summary: List site runner multipliers
	// produces:
	// - application/json
	// parameters:
	// - name: page
	//   in: query
	//   description: Page number, starting at 1
	//   type: integer
	// - name: limit
	//   in: query
	//   description: Number of results per page
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/QuotaRunnerRateList"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, true)
	if admin == nil {
		return
	}
	quotaList(ctx, admin.RunnerRates)
}

func SetQuotaRunnerRate(ctx *gitea_context.APIContext) {
	// swagger:operation PUT /admin/quotas/runner-rates admin adminSetQuotaRunnerRate
	// ---
	// summary: Set a multiplier for a runner group, label and hosting type
	// consumes:
	// - application/json
	// parameters:
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/SetQuotaRunnerRateOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, true)
	if admin == nil {
		return
	}
	form := web.GetForm[*api.SetQuotaRunnerRateOption](ctx)
	quotaUpdated(ctx, admin.SetRunnerRate(ctx, *form))
}

func DeleteQuotaRunnerRate(ctx *gitea_context.APIContext) {
	// swagger:operation DELETE /admin/quotas/runner-rates/{id} admin adminDeleteQuotaRunnerRate
	// ---
	// summary: Remove a runner multiplier
	// consumes:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: Runner rate ID
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/DeleteQuotaRunnerRateOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   default:
	//     "$ref": "#/responses/error"

	admin := quotaAdmin(ctx, true)
	if admin == nil {
		return
	}
	form := web.GetForm[*api.DeleteQuotaRunnerRateOption](ctx)
	quotaUpdated(ctx, admin.DeleteRunnerRate(ctx, quotaID(ctx.PathParam("id")), form.Reason))
}
