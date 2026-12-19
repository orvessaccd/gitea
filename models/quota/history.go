// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitea.dev/models/db"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

func validMonth(month string) bool {
	_, err := time.Parse(monthFormat, month)
	return err == nil
}

func eventCond(f EventFilter) (builder.Cond, error) {
	if !f.Account.valid() || f.Month != "" && !validMonth(f.Month) || f.Resource != "" && !validResource(f.Resource) || !validObject(f.ObjectKind, f.ObjectID, true) {
		return nil, util.ErrInvalidArgument
	}
	cond := f.Account.filter()
	if f.Account.OwnerID > 0 {
		cond = cond.And(builder.Eq{"parent_only": false})
	}
	if f.Month != "" {
		cond = cond.And(builder.Eq{"cycle_month": f.Month})
	}
	if f.Source != "" {
		cond = cond.And(builder.Eq{"source": f.Source})
	}
	if f.ObjectKind != "" {
		cond = cond.And(builder.Eq{"object_kind": f.ObjectKind})
		if f.ObjectID > 0 {
			cond = cond.And(builder.Eq{"object_id": f.ObjectID})
		}
	}
	if f.Resource == "storage_bytes" {
		cond = cond.And(builder.In("resource", storageResources).Or(builder.Eq{"resource": "storage_bytes"}))
	} else if f.Resource != "" {
		cond = cond.And(builder.Eq{"resource": f.Resource})
	}
	for key, id := range map[string]int64{"owner_id": f.OwnerID, "repo_id": f.RepoID, "actor_id": f.ActorID, "runner_id": f.RunnerID, "task_id": f.TaskID} {
		if id > 0 {
			cond = cond.And(builder.Eq{key: id})
		}
	}
	if f.MaxID > 0 {
		cond = cond.And(builder.Lte{"id": f.MaxID})
	}
	if f.snapshot != nil {
		if f.snapshot.scope != eventScope(f) {
			return nil, util.ErrInvalidArgument
		}
		cond = cond.And(builder.Lte{"id": f.snapshot.upper})
	}
	return cond, nil
}

func pageBounds(page, size int) (int, int) {
	if size < 1 {
		size = 50
	}
	size = min(size, 1000)
	return size, min(max(1, page)-1, (math.MaxInt-size)/size) * size
}

func ListBalances(ctx context.Context, month, resource string, page, pageSize int) ([]*Balance, int64, error) {
	if !validMonth(month) || (resource != "" && !validResource(resource)) {
		return nil, 0, util.ErrInvalidArgument
	}
	if resource == "storage_byte_seconds" || resource == CNYMicros {
		return storageBalances(ctx, month, resource, page, pageSize)
	}
	return persistedBalances(ctx, month, resource, page, pageSize)
}

func persistedBalances(ctx context.Context, month, resource string, page, pageSize int) ([]*Balance, int64, error) {
	var cond builder.Cond = builder.Eq{"cycle_month": month}
	if !IsMonthly(resource) {
		// A quiet repository keeps its last known size even if no write has
		// created a balance row for the requested month.
		cond = cond.Or(builder.NotIn("resource", monthlyResources).And(builder.Expr(`cycle_month < ? AND used > 0
			AND NOT EXISTS (SELECT 1 FROM quota_balance newer
				WHERE newer.group_id = quota_balance.group_id AND newer.resource = quota_balance.resource
				AND newer.cycle_month > quota_balance.cycle_month AND newer.cycle_month <= ?)`, month, month)))
	}
	if resource != "" {
		cond = cond.And(builder.Eq{"resource": resource})
	}
	var rows []*Balance
	size, offset := pageBounds(page, pageSize)
	total, err := db.GetEngine(ctx).Where(cond).Desc("used", "id").Limit(size, offset).FindAndCount(&rows)
	for _, item := range rows {
		if item.Month != month {
			item.Month, item.Opening, item.Peak = month, item.Used, item.Used
		}
	}
	return rows, total, err
}

func ListEvents(ctx context.Context, f EventFilter) ([]*Entry, int64, error) {
	f, err := withOpenIntervals(ctx, f)
	if err != nil {
		return nil, 0, err
	}
	cond, err := eventCond(f)
	if err != nil {
		return nil, 0, err
	}
	var open []*Entry
	if f.snapshot != nil {
		open = f.snapshot.open
	}
	var rows []*Entry
	size, offset := pageBounds(f.Page, f.PageSize)
	total, err := db.GetEngine(ctx).Where(cond).Desc("id").Limit(size, offset).FindAndCount(&rows)
	if err != nil {
		return nil, 0, err
	}
	for _, row := range rows {
		row.forAccount(f.Account)
	}
	if len(rows) < size && len(open) > 0 {
		start := min(max(offset-int(total), 0), len(open))
		rows = append(rows, open[start:min(start+size-len(rows), len(open))]...)
	}
	return rows, total + int64(len(open)), nil
}

func GetEvent(ctx context.Context, a Account, id int64) (*Entry, error) {
	cond, err := eventCond(EventFilter{Account: a})
	if err != nil {
		return nil, err
	}
	event, ok, err := db.Get[Entry](ctx, cond.And(builder.Eq{"id": id}))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, util.ErrNotExist
	}
	event.forAccount(a)
	return event, nil
}

func FindEventByKey(ctx context.Context, key string) (*Entry, bool, error) {
	return db.Get[Entry](ctx, builder.Eq{"digest": digest(key, 0)})
}

// Process in key order to bound memory and keep the export stable during new writes.
func walkEvents(ctx context.Context, f EventFilter, visit func(*Entry) error) error {
	cond, err := eventCond(f)
	if err != nil {
		return err
	}
	var last int64
	var maxEvent Entry
	found, err := db.GetEngine(ctx).Where(cond).Desc("id").Cols("id").Get(&maxEvent)
	if err != nil || !found {
		return err
	}
	for last < maxEvent.ID {
		var events []Entry
		err := db.GetEngine(ctx).Where(cond.And(builder.Gt{"id": last}, builder.Lte{"id": maxEvent.ID})).Asc("id").Limit(500).Find(&events)
		if err != nil || len(events) == 0 {
			return err
		}
		for i := range events {
			events[i].forAccount(f.Account)
			if err := visit(&events[i]); err != nil {
				return err
			}
			last = events[i].ID
		}
	}
	return nil
}

func GroupUsage(ctx context.Context, f EventFilter, group string) ([]Breakdown, error) {
	if !f.Account.valid() || !validResource(f.Resource) || !slices.Contains([]string{"day", "owner", "repo", "actor", "runner", "task", "source"}, group) {
		return nil, util.ErrInvalidArgument
	}
	f, err := withOpenIntervals(ctx, f)
	if err != nil {
		return nil, err
	}
	zone := time.UTC
	now := nowUTC()
	if group == "day" {
		_, period, err := billingPeriod(ctx, f.Account, f.Month, now)
		if err != nil {
			return nil, err
		}
		zone, err = time.LoadLocation(period.Zone)
		if err != nil {
			return nil, err
		}
	}
	rows := map[string]*Breakdown{}
	add := func(label string, id int64, n *big.Int) {
		if rows[label] == nil {
			rows[label] = &Breakdown{ID: id, Label: label}
		}
		b := rows[label]
		n.Add(n, exact(b.AmountExact, b.Amount))
		b.Amount, b.AmountExact = saturated(n), n.String()
	}
	visit := func(e *Entry) error {
		n := exact(e.AmountExact, e.Amount)
		var id int64
		switch group {
		case "owner":
			id = e.OwnerID
		case "actor":
			id = e.ActorID
		case "runner":
			id = e.RunnerID
		case "task":
			id = e.TaskID
		case "repo":
			id = e.RepoID
		case "source":
			add(e.Source, 0, n)
			return nil
		case "day":
			if e.Start == 0 || e.Start >= e.At {
				add(time.Unix(e.At, 0).In(zone).Format(time.DateOnly), 0, n)
				return nil
			}
			for start := e.Start; start < e.At; {
				t := time.Unix(start, 0).In(zone)
				end := min(e.At, time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, zone).Unix())
				if end <= start {
					return util.ErrInvalidArgument
				}
				add(t.Format(time.DateOnly), 0, portion(n, start-e.Start, end-e.Start, e.At-e.Start))
				start = end
			}
			return nil
		}
		add(strconv.FormatInt(id, 10), id, n)
		return nil
	}
	if err := walkEvents(ctx, f, visit); err != nil {
		return nil, err
	}
	if f.snapshot != nil {
		for _, pending := range f.snapshot.open {
			if err := visit(pending); err != nil {
				return nil, err
			}
		}
	}
	out := make([]Breakdown, 0, len(rows))
	for _, b := range rows {
		out = append(out, *b)
	}
	slices.SortFunc(out, func(a, b Breakdown) int {
		if group != "day" {
			if c := exact(b.AmountExact, b.Amount).Cmp(exact(a.AmountExact, a.Amount)); c != 0 {
				return c
			}
		}
		return strings.Compare(a.Label, b.Label)
	})
	return out, nil
}

// Recalculate replays the immutable month's events with the previous closing
// gauges. It never reopens reservations or emits duplicate notifications.
func Recalculate(ctx context.Context, a Account, month string) error {
	if !validMonth(month) {
		return util.ErrInvalidArgument
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := LockAccount(ctx, a); err != nil {
			return err
		}
		prior, _ := time.Parse(monthFormat, month)
		rows := map[string]*Balance{}
		for _, resource := range Resources {
			b := &Balance{GroupID: a.group(), Resource: resource, Month: month, UsedExact: "0"}
			if !IsMonthly(resource) {
				prev, err := balance(ctx, a.group(), resource, prior.AddDate(0, -1, 0).Format(monthFormat))
				if err != nil {
					return err
				}
				b.Used, b.Peak, b.Opening, b.RawUsed, b.UsedExact, b.FirstUnix = prev.Used, prev.Used, prev.Used, prev.RawUsed, prev.UsedExact, prev.FirstUnix
			}
			rows[resource] = b
		}
		err := walkEvents(ctx, EventFilter{Account: a, Month: month}, func(e *Entry) error {
			if rows[e.Resource] == nil {
				return util.ErrInvalidArgument
			}
			applyDelta(rows[e.Resource], e)
			if isStorage(e.Resource) {
				applyDelta(rows["storage_bytes"], e)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if _, err := db.GetEngine(ctx).Where("group_id = ? AND cycle_month = ?", a.group(), month).Delete(new(Balance)); err != nil {
			return err
		}
		for _, b := range rows {
			if b.FirstUnix != 0 || b.Used != 0 {
				if err := saveBalance(ctx, b); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// A correction is a new entry. Reverse identifies one exact slice of a split
// charge and preserves the original billing account even after a transfer.
// Keep usage attributed to the consumer. The audit log identifies the operator.
func Reverse(ctx context.Context, actorID int64, a Account, id int64, reason string) error {
	if actorID <= 0 || strings.TrimSpace(reason) == "" || len(reason) > 1024 {
		return util.ErrInvalidArgument
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		orig, err := GetEvent(ctx, a, id)
		if err != nil {
			return err
		}
		if orig.ParentOnly || orig.ChargeOfID > 0 || strings.HasPrefix(orig.Key, "reverse:") {
			return util.ErrInvalidArgument
		}
		target := Account{OwnerID: orig.OwnerID}
		if target.OwnerID == 0 {
			target.EnterpriseID = orig.EnterpriseID
		}
		if err := LockAccount(ctx, target); err != nil {
			return err
		}
		key := fmt.Sprintf("reverse:%d", id)
		if _, done, err := FindEventByKey(ctx, key); err != nil || done {
			return err
		}
		source := key + " " + reason
		if len(source) > 255 {
			source = key
		}
		if !IsMonthly(orig.Resource) {
			return writeEvent(ctx, Event{
				OwnerID: target.OwnerID, EnterpriseID: target.EnterpriseID, RepoID: orig.RepoID, ActorID: orig.ActorID,
				RunnerID: orig.RunnerID, TaskID: orig.TaskID, Resource: orig.Resource,
				ObjectKind: orig.ObjectKind, ObjectID: orig.ObjectID, Attempt: orig.Attempt, RunnerClass: orig.RunnerClass,
				Source: source, Key: key, Amount: -orig.Amount,
			}, false, false, "")
		}
		if orig.EnterpriseID > 0 {
			if err := lockGroup(ctx, -orig.EnterpriseID); err != nil {
				return err
			}
		}
		p, err := periodByMonth(ctx, clockGroup(target, orig.EnterpriseID), orig.Month, nowUTC())
		if err != nil {
			return err
		}
		n := exact(orig.AmountExact, orig.Amount)
		n.Neg(n)
		orig.ID = 0
		orig.Key, orig.Digest, orig.Source = key, digest(key, 0), source
		orig.Amount, orig.AmountExact, orig.RawAmount = saturated(n), n.String(), -orig.RawAmount
		orig.PolicyVersion = ""
		if err := appendEntry(ctx, orig, p); err != nil {
			return err
		}
		if chargeFactor(orig.Resource) != 0 {
			return reverseCharges(ctx, id, orig.ID, p)
		}
		return nil
	})
}
