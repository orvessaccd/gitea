// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package usage

import (
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitea.dev/models/quota"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/json"
	"gitea.dev/modules/log"
	"gitea.dev/modules/util"
	"gitea.dev/services/context"
)

const exportBatch = 1000

type eventRow struct {
	ID                                     int64  `json:"id"`
	When                                   string `json:"at"`
	Started                                string `json:"start,omitempty"`
	OwnerID                                int64  `json:"owner_id,omitempty"`
	EnterpriseID                           int64  `json:"enterprise_id,omitempty"`
	RepoID                                 int64  `json:"repo_id,omitempty"`
	ActorID                                int64  `json:"actor_id,omitempty"`
	RunnerID                               int64  `json:"runner_id,omitempty"`
	TaskID                                 int64  `json:"task_id,omitempty"`
	ObjectKind                             string `json:"object_kind,omitempty"`
	ObjectID                               int64  `json:"object_id,omitempty"`
	Attempt                                int64  `json:"attempt,omitempty"`
	RunnerClass                            string `json:"runner_class,omitempty"`
	Resource                               string `json:"resource"`
	Unit                                   string `json:"unit"`
	Month                                  string `json:"month"`
	Amount                                 string `json:"amount"`
	RawAmount                              string `json:"raw_amount"`
	MultiplierMilli                        int64  `json:"multiplier_milli"`
	Source                                 string `json:"source,omitempty"`
	Key                                    string `json:"key,omitempty"`
	PolicyVersion                          string `json:"policy_version,omitempty"`
	AmountCNY                              string `json:"amount_cny,omitempty"`
	QuantityExact                          string `json:"quantity_exact,omitempty"`
	QuantityUnit                           string `json:"quantity_unit,omitempty"`
	UnitPriceMicros                        string `json:"unit_price_micros,omitempty"`
	UnitPriceCNY                           string `json:"unit_price_cny,omitempty"`
	PriceUnit                              string `json:"price_unit,omitempty"`
	ChargeOfID                             int64  `json:"charge_of_id,omitempty"`
	SourceLabel, PriceLabel, QuantityLabel string `json:"-"`
	ReverseID                              int64  `json:"-"`
	ReverseResource                        string `json:"-"`
	Display, Rate                          string `json:"-"`
	AtUnix                                 int64  `json:"-"`
}

// Apply the same visibility rules to the page and both export formats.
func visibleEvent(s scope, e *quota.Entry) eventRow {
	r := eventRow{
		ID: e.ID, AtUnix: e.At, When: time.Unix(e.At, 0).UTC().Format(time.RFC3339),
		OwnerID: e.OwnerID, EnterpriseID: e.EnterpriseID,
		Resource: e.Resource, Month: e.Month, Amount: exact(e.AmountExact, e.Amount),
		RawAmount: strconv.FormatInt(e.RawAmount, 10), MultiplierMilli: e.MultiplierMilli,
	}
	if e.Start != 0 {
		r.Started = time.Unix(e.Start, 0).UTC().Format(time.RFC3339)
	}
	if e.Resource == "storage_byte_seconds" {
		r.RawAmount = r.Amount
	}
	if s.Area != enterprise {
		r.RepoID, r.ActorID, r.RunnerID, r.TaskID = e.RepoID, e.ActorID, e.RunnerID, e.TaskID
		r.ObjectKind, r.ObjectID = e.ObjectKind, e.ObjectID
		r.Attempt, r.RunnerClass = e.Attempt, e.RunnerClass
		r.Source = e.Source
	} else if e.Resource == quota.RunnerEgressBytes && e.Source == "actions.cloud_egress" {
		r.Source = e.Source
	}
	if e.Resource == quota.CNYMicros {
		r.chargeDetails(s, e)
	}
	if s.Site() {
		r.Key, r.PolicyVersion = e.Key, e.PolicyVersion
		if e.ID > 0 && !e.ParentOnly && !strings.HasPrefix(e.Key, "reverse:") {
			r.ReverseID, r.ReverseResource = e.ID, e.Resource
			if r.ChargeOfID > 0 {
				r.ReverseID, r.ReverseResource = r.ChargeOfID, r.Source
			}
		}
	}
	if s.Area == personal || s.Area == organization {
		r.EnterpriseID = 0
	}
	r.Unit = baseUnit(r.Resource)
	if r.Unit == "" {
		r.Unit = "count"
	}
	return r
}

func events(ctx *context.Context, s scope, month, resource string, page int) error {
	if month == "" {
		u, err := quota.GetUsage(ctx, s.Account, resource, "")
		if err != nil {
			return err
		}
		month = u.Month
	}
	f := quota.EventFilter{Account: s.Account, Resource: resource, Month: month, Page: page, PageSize: pageLimit(ctx)}
	q := targetValues(s)
	q.Set("month", month)
	q.Set("resource", resource)
	q.Set("tab", "events")
	if group := ctx.FormString("group"); group != "" {
		q.Set("group", group)
	}
	if ctx.Data["FromAllocation"] == true {
		q.Set("from", "allocation")
	}
	filters := map[string]*int64{}
	if s.Area != enterprise {
		f.ObjectKind = ctx.FormTrim("object_kind")
		if f.ObjectKind != "" {
			if !slices.Contains(quota.ObjectKinds, f.ObjectKind) {
				return util.ErrInvalidArgument
			}
			q.Set("object_kind", f.ObjectKind)
		} else if ctx.FormTrim("object_id") != "" {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "usage.object_help")
		}
		f.Source = ctx.FormTrim("source")
		if len(f.Source) > 255 {
			return util.ErrInvalidArgument
		}
		if f.Source != "" {
			q.Set("source", f.Source)
		}
		filters["object_id"] = &f.ObjectID
		filters["repo"] = &f.RepoID
		filters["actor"] = &f.ActorID
		filters["runner"] = &f.RunnerID
		filters["task"] = &f.TaskID
	}
	if s.Account.EnterpriseID > 0 {
		filters["origin"] = &f.OwnerID
	}
	for name, id := range filters {
		if v := ctx.FormTrim(name); v != "" {
			val, err := strconv.ParseInt(v, 10, 64)
			if err != nil || val <= 0 {
				return util.ErrInvalidArgument
			}
			*id = val
			q.Set(name, v)
		}
	}
	if kind := ctx.FormString("format"); kind != "" {
		if kind != "csv" && kind != "json" {
			return util.ErrInvalidArgument
		}
		return exportEvents(ctx, s, f, kind)
	}
	events, total, err := quota.ListEvents(ctx, f)
	if err != nil {
		return err
	}
	rows := make([]eventRow, 0, len(events))
	for _, event := range events {
		row := visibleEvent(s, event)
		row.prepareDisplay(ctx)
		rows = append(rows, row)
	}
	ctx.Data["Events"] = rows
	ctx.Data["ObjectKinds"] = quota.ObjectKinds
	ctx.Data["Filter"] = f
	ctx.Data["FilterSource"] = sourceLabel(ctx, resource, f.Source)
	if resource == quota.CNYMicros && s.Area != enterprise {
		var sources []string
		for _, key := range quota.Resources {
			if priceUnit(key) != "" {
				sources = append(sources, key)
			}
		}
		sources = append(sources, "manual")
		ctx.Data["ChargeSources"] = sources
		ctx.Data["CustomSource"] = f.Source != "" && !slices.Contains(sources, f.Source)
	}
	ctx.Data["ExportURL"] = ctx.Link + "?" + q.Encode()
	ctx.Data["Month"] = month
	paginate(ctx, total, page)
	return nil
}

func csvCell(s string) string {
	if v := strings.TrimSpace(s); v != "" && strings.ContainsAny(v[:1], "=+-@") {
		return "'" + s
	}
	return s
}

func (e eventRow) row() []string {
	id := func(v int64) string {
		if v == 0 {
			return ""
		}
		return strconv.FormatInt(v, 10)
	}
	fields := []string{
		id(e.ID), e.When, e.Started, e.Month, id(e.OwnerID), id(e.EnterpriseID), id(e.RepoID), id(e.ActorID), id(e.RunnerID), id(e.TaskID),
		e.Resource, e.Amount, e.RawAmount, strconv.FormatInt(e.MultiplierMilli, 10), csvCell(e.Source), csvCell(e.Key), csvCell(e.PolicyVersion), e.Unit,
		csvCell(e.ObjectKind), id(e.ObjectID), id(e.Attempt), csvCell(e.RunnerClass),
	}
	if e.Resource == quota.CNYMicros {
		fields = append(fields, e.AmountCNY, e.QuantityExact, e.QuantityUnit, e.UnitPriceMicros, e.UnitPriceCNY, e.PriceUnit, id(e.ChargeOfID))
	}
	return fields
}

func exportEvents(ctx *context.Context, s scope, f quota.EventFilter, kind string) error {
	f.Page, f.PageSize = 1, exportBatch
	f, err := quota.FreezeEvents(ctx, f)
	if err != nil {
		return err
	}
	events, total, err := quota.ListEvents(ctx, f)
	if err != nil {
		return err
	}
	contentType := "application/json"
	if kind == "csv" {
		contentType = "text/csv; charset=utf-8"
	}
	httplib.ServeSetHeaders(ctx.Resp, httplib.ServeHeaderOptions{
		ContentType:        contentType,
		Filename:           fmt.Sprintf("usage-%s-%s.%s", f.Month, f.Resource, kind),
		ContentDisposition: httplib.ContentDispositionAttachment,
	})
	ctx.SetTotalCountHeader(total)
	ctx.RespHeader().Set("Cache-Control", "no-store")
	ctx.Resp.WriteHeader(http.StatusOK)
	if err := writeEvents(ctx, s, f, events, total, kind); err != nil {
		log.Error("Unable to complete usage export: %v", err)
	}
	return nil
}

func writeEvents(ctx *context.Context, s scope, f quota.EventFilter, events []*quota.Entry, total int64, kind string) error {
	var out *csv.Writer
	if kind == "csv" {
		out = csv.NewWriter(ctx.Resp)
		headers := []string{
			"id", "at", "start", "month", "owner_id", "enterprise_id", "repo_id", "actor_id", "runner_id", "task_id",
			"resource", "amount", "raw_amount", "multiplier_milli", "source", "key", "policy_version", "unit",
			"object_kind", "object_id", "attempt", "runner_class",
		}
		if f.Resource == quota.CNYMicros {
			headers = append(headers, "amount_cny", "quantity_exact", "quantity_unit", "unit_price_micros", "unit_price_cny", "price_unit", "charge_of_id")
		}
		if err := out.Write(headers); err != nil {
			return err
		}
	} else if _, err := io.WriteString(ctx.Resp, "["); err != nil {
		return err
	}
	var written int64
	encoder := json.NewEncoder(ctx.Resp)
	for {
		for _, e := range events {
			row := visibleEvent(s, e)
			if out != nil {
				if err := out.Write(row.row()); err != nil {
					return err
				}
			} else {
				if written > 0 {
					if _, err := io.WriteString(ctx.Resp, ","); err != nil {
						return err
					}
				}
				if err := encoder.Encode(row); err != nil {
					return err
				}
			}
			written++
		}
		if out != nil {
			out.Flush()
			if err := out.Error(); err != nil {
				return err
			}
		}
		if written >= total || len(events) == 0 {
			break
		}
		f.Page++
		var err error
		events, _, err = quota.ListEvents(ctx, f)
		if err != nil {
			return err
		}
	}
	if written != total {
		return io.ErrUnexpectedEOF
	}
	if out == nil {
		_, err := io.WriteString(ctx.Resp, "]")
		return err
	}
	return nil
}
