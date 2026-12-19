// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"time"

	"gitea.dev/models/db"
	quota_model "gitea.dev/models/quota"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/json"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/services/audit"
	quota_service "gitea.dev/services/quota"

	"github.com/urfave/cli/v3"
)

func newQuotaCommand() *cli.Command {
	resource := func() cli.Flag {
		return &cli.StringFlag{Name: "resource", Usage: "Resource key in base units", Required: true}
	}
	reason := func() cli.Flag {
		return &cli.StringFlag{Name: "reason", Usage: "Reason recorded in the quota audit log", Required: true}
	}
	expires := func() cli.Flag {
		return &cli.StringFlag{Name: "expires-at", Usage: "Expiry timestamp in RFC 3339 format"}
	}
	commands := []*cli.Command{
		{Name: "usage", Usage: "Show account usage and effective limits", Flags: []cli.Flag{
			&cli.StringFlag{Name: "month", Usage: "Billing month (YYYY-MM), defaults to this month"},
		}},
		{Name: "events", Usage: "Query the usage ledger", Flags: []cli.Flag{
			&cli.StringFlag{Name: "month", Usage: "Billing month (YYYY-MM), defaults to all months"},
			&cli.StringFlag{Name: "resource", Usage: "Filter by resource key (storage_byte_seconds with --month includes open intervals with ID zero)"},
			&cli.StringFlag{Name: "source", Usage: "Filter by usage source"},
			&cli.Int64Flag{Name: "child-id", Usage: "Filter a pool by organization ID"},
			&cli.Int64Flag{Name: "repo-id", Usage: "Filter by repository ID"},
			&cli.Int64Flag{Name: "actor-id", Usage: "Filter by actor ID"},
			&cli.Int64Flag{Name: "runner-id", Usage: "Filter by runner ID"},
			&cli.Int64Flag{Name: "task-id", Usage: "Filter by task ID"},
			&cli.StringFlag{Name: "object-kind", Usage: "Object type (attachment, release_attachment, package_blob, package_version, lfs, artifact, task or repository)"},
			&cli.Int64Flag{Name: "object-id", Usage: "Numeric object ID (requires --object-kind)"},
			&cli.Int64Flag{Name: "max-id", Usage: "Upper ID for paging through settled events"},
		}},
		{Name: "add-usage", Usage: "Backfill missing usage, replaying the same key only once", Flags: []cli.Flag{
			resource(), reason(),
			&cli.StringFlag{Name: "key", Usage: "Unique request key for this account", Required: true},
			&cli.Int64Flag{Name: "actor-id", Usage: "Account owner or current member who consumed the resource, zero if unknown"},
			&cli.StringFlag{Name: "amount", Usage: "Positive base units (storage byte-seconds accept up to 48 digits)", Required: true},
			&cli.StringFlag{Name: "at", Usage: "Observed usage time in RFC 3339 format", Required: true},
		}},
		{Name: "reverse", Usage: "Reverse one recorded event without deleting it", Flags: []cli.Flag{
			&cli.Int64Flag{Name: "id", Usage: "Usage event ID", Required: true}, reason(),
		}},
		{Name: "recalculate", Usage: "Rebuild balances for one billing month", Flags: []cli.Flag{
			&cli.StringFlag{Name: "month", Usage: "Billing month (YYYY-MM)", Required: true}, reason(),
		}},
		{Name: "policies", Usage: "List scoped quota rules or site defaults and templates"},
		{Name: "set-policy", Usage: "Replace one resource rule", Flags: []cli.Flag{
			resource(), reason(),
			&cli.StringFlag{Name: "mode", Usage: "hard, soft, notify, disabled, unlimited, track or inherit", Required: true},
			&cli.StringFlag{Name: "limit", Usage: "Base units for hard, soft and notify (storage byte-seconds accept up to 48 digits)"},
			&cli.Int64Flag{Name: "item-limit", Usage: "Maximum bytes per object or raw seconds per job, omit to preserve, zero to clear"},
			&cli.Int64Flag{Name: "retention-days", Usage: "Maximum days to keep new artifacts or logs, omit to preserve, zero to clear"},
			&cli.StringFlag{Name: "share", Usage: "Protected child share in base units (storage byte-seconds accept up to 48 digits)"},
			&cli.StringFlag{Name: "thresholds", Usage: "Alert percentages, e.g. 80,90,100"},
			&cli.Int64Flag{Name: "webhook-id", Usage: "System webhook for quota alerts"},
			&cli.StringFlag{Name: "plan", Usage: "Template name (site rules only)"},
		}},
		{Name: "assign-plan", Usage: "Assign or clear an account's plan", Flags: []cli.Flag{
			&cli.StringFlag{Name: "plan", Usage: "Template name, or an empty string to clear it", Required: true},
			expires(), reason(),
		}},
		{Name: "grants", Usage: "List direct quota adjustments and exemptions", Flags: []cli.Flag{
			&cli.StringFlag{Name: "status", Usage: "Filter by approved, revoked or expired"},
		}},
		{Name: "grant", Usage: "Apply a direct quota adjustment or exemption", Flags: []cli.Flag{
			resource(), reason(), expires(),
			&cli.StringFlag{Name: "amount", Usage: "Adjustment in base units (storage byte-seconds accept up to 48 digits)"},
			&cli.BoolFlag{Name: "direct", Usage: "Confirm that the adjustment applies immediately", Required: true},
			&cli.BoolFlag{Name: "exempt", Usage: "Grant a temporary exemption (requires --expires-at)"},
		}},
		{Name: "review", Usage: "Revoke an active direct quota adjustment or exemption", Flags: []cli.Flag{
			&cli.Int64Flag{Name: "id", Usage: "Grant ID", Required: true},
			&cli.StringFlag{Name: "decision", Usage: "Must be revoked", Required: true}, reason(),
		}},
		{Name: "audit", Usage: "List quota management actions"},
		{Name: "health", Usage: "Show metering health and pending work"},
		{Name: "runner-rates", Usage: "List runner multipliers"},
		{Name: "set-runner-rate", Usage: "Replace a runner multiplier", Flags: []cli.Flag{
			&cli.Int64Flag{Name: "group-id", Usage: "Runner group ID, zero matches all groups"},
			&cli.StringFlag{Name: "label", Usage: "Runner label, empty matches all labels"},
			&cli.BoolFlag{Name: "self-hosted", Usage: "Apply to self-hosted runners"},
			&cli.Int64Flag{Name: "multiplier-milli", Usage: "Rate in thousandths (1000 is 1x, 0 tracks only)", Required: true}, reason(),
		}},
		{Name: "delete-runner-rate", Usage: "Remove a runner multiplier", Flags: []cli.Flag{
			&cli.Int64Flag{Name: "id", Usage: "Rate ID", Required: true}, reason(),
		}},
		{Name: "traffic-import", Usage: "Import measured transfers from a trusted gateway log", Flags: []cli.Flag{
			&cli.StringFlag{Name: "file", Usage: "One JSON event per line, or '-' for stdin", Required: true},
		}},
	}
	for _, command := range commands {
		command.Action = runAdminQuota
		command.Flags = append(command.Flags, &cli.Int64Flag{Name: "admin-id", Required: true, Usage: "Active site administrator ID for attribution"})
		if !quotaSiteOperation(command.Name) {
			enterpriseUsage := "Enterprise ID"
			switch command.Name {
			case "policies", "set-policy", "audit":
				enterpriseUsage += ", combine with --owner-id for a child policy"
			}
			command.Flags = append(command.Flags,
				&cli.Int64Flag{Name: "owner-id", Usage: "User or organization ID"},
				&cli.Int64Flag{Name: "enterprise-id", Usage: enterpriseUsage},
			)
		}
		switch command.Name {
		case "policies", "set-policy", "grants", "audit":
			command.Flags = append(command.Flags, &cli.BoolFlag{Name: "site", Usage: "Target site defaults or query site-wide history"})
		}
		switch command.Name {
		case "events", "policies", "grants", "audit", "runner-rates":
			command.Flags = append(command.Flags,
				&cli.IntFlag{Name: "page", Value: 1, Usage: "Page number"},
				&cli.IntFlag{Name: "page-size", Value: 50, Usage: "Items per page, capped by the site API limit"},
			)
		}
	}
	return &cli.Command{
		Name: "quota", Usage: "Manage usage, quota policies, allowances and metering",
		Commands: commands,
	}
}

func quotaSiteOperation(name string) bool {
	switch name {
	case "health", "traffic-import", "runner-rates", "set-runner-rate", "delete-runner-rate":
		return true
	}
	return false
}

func quotaJSON[T any](c *cli.Command, value T, err error) error {
	if err != nil {
		return err
	}
	return json.NewEncoder(c.Writer).Encode(value)
}

func quotaOptionalLimit(c *cli.Command, name string) *int64 {
	if !c.IsSet(name) {
		return nil
	}
	return new(c.Int64(name))
}

func quotaAmount(c *cli.Command, name string) (int64, string, error) {
	if !c.IsSet(name) {
		return 0, "", nil
	}
	raw := c.String(name)
	if raw == "" {
		return 0, "", fmt.Errorf("--%s requires an integer", name)
	}
	if c.String("resource") == "storage_byte_seconds" {
		return quota_model.ParseExact("storage_byte_seconds", 0, raw)
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	return n, "", err
}

func quotaJSONPage[T any](ctx context.Context, c *cli.Command, list func(context.Context, db.ListOptions) ([]T, int64, error)) error {
	opts := db.ListOptions{Page: c.Int("page"), PageSize: c.Int("page-size")}
	if opts.PageSize <= 0 || opts.Page <= 0 || opts.Page > math.MaxInt/opts.PageSize {
		return errors.New("invalid page or page size")
	}
	opts.PageSize = min(opts.PageSize, 1000)
	opts.SetDefaultValues()
	items, total, err := list(ctx, opts)
	if err != nil {
		return err
	}
	return json.NewEncoder(c.Writer).Encode(struct {
		Page     int   `json:"page"`
		PageSize int   `json:"page_size"`
		Total    int64 `json:"total"`
		Items    []T   `json:"items"`
	}{opts.Page, opts.PageSize, total, items})
}

func runAdminQuota(ctx context.Context, c *cli.Command) error {
	if c.Args().Len() > 0 {
		return errors.New("unexpected arguments, use the named flags shown in --help")
	}
	if !setting.IsInTesting {
		if err := initDB(ctx); err != nil {
			return err
		}
	}
	ctx = audit.WithCLIDoer(ctx)
	actor, err := user_model.GetValidDoerUserByID(ctx, c.Int64("admin-id"))
	if err != nil {
		return err
	}
	target := quota_model.Account{OwnerID: c.Int64("owner-id"), EnterpriseID: c.Int64("enterprise-id")}
	if c.IsSet("owner-id") && target.OwnerID <= 0 || c.IsSet("enterprise-id") && target.EnterpriseID <= 0 {
		return errors.New("account IDs must be positive")
	}
	admin, err := quota_service.NewAdmin(ctx, actor, target, quotaSiteOperation(c.Name) || c.Bool("site"))
	if err != nil {
		return err
	}
	var expiresAt *time.Time
	if c.IsSet("expires-at") {
		t, err := time.Parse(time.RFC3339, c.String("expires-at"))
		if err != nil {
			return err
		}
		expiresAt = &t
	}
	switch c.Name {
	case "usage":
		usage, err := admin.Usage(ctx, c.String("month"))
		return quotaJSON(c, usage, err)
	case "health":
		health, err := quota_service.AdminHealth(ctx, actor)
		return quotaJSON(c, health, err)
	case "events":
		if c.IsSet("object-id") && c.Int64("object-id") <= 0 {
			return errors.New("--object-id must be positive")
		}
		return quotaJSONPage(ctx, c, func(ctx context.Context, opts db.ListOptions) ([]api.QuotaEvent, int64, error) {
			return admin.Events(ctx, quota_model.EventFilter{
				Resource: c.String("resource"), Source: c.String("source"), Month: c.String("month"),
				OwnerID: c.Int64("child-id"), RepoID: c.Int64("repo-id"), ActorID: c.Int64("actor-id"),
				RunnerID: c.Int64("runner-id"), TaskID: c.Int64("task-id"), MaxID: c.Int64("max-id"),
				ObjectKind: c.String("object-kind"), ObjectID: c.Int64("object-id"),
				Page: opts.Page, PageSize: opts.PageSize,
			})
		})
	case "policies":
		return quotaJSONPage(ctx, c, admin.Policies)
	case "grants":
		return quotaJSONPage(ctx, c, func(ctx context.Context, opts db.ListOptions) ([]api.QuotaGrant, int64, error) {
			return admin.Grants(ctx, c.String("status"), opts)
		})
	case "audit":
		return quotaJSONPage(ctx, c, admin.Audit)
	case "runner-rates":
		return quotaJSONPage(ctx, c, admin.RunnerRates)
	case "add-usage":
		at, err := time.Parse(time.RFC3339, c.String("at"))
		if err != nil {
			return err
		}
		amount, exact, err := quotaAmount(c, "amount")
		if err != nil {
			return err
		}
		return admin.AddUsage(ctx, api.AddQuotaEventOption{
			Key: c.String("key"), Resource: c.String("resource"), Amount: amount, AmountExact: exact, ActorID: c.Int64("actor-id"),
			At: at, Reason: c.String("reason"),
		})
	case "reverse":
		return admin.ReverseUsage(ctx, c.Int64("id"), c.String("reason"))
	case "recalculate":
		return admin.Recalculate(ctx, c.String("month"), c.String("reason"))
	case "set-policy":
		limit, limitExact, err := quotaAmount(c, "limit")
		if err != nil {
			return err
		}
		share, shareExact, err := quotaAmount(c, "share")
		if err != nil {
			return err
		}
		opt := api.SetQuotaPolicyOption{
			Mode: c.String("mode"), Plan: c.String("plan"), Share: share, ShareExact: shareExact,
			LimitExact: limitExact, ItemLimit: quotaOptionalLimit(c, "item-limit"),
			RetentionDays: quotaOptionalLimit(c, "retention-days"),
			Thresholds:    c.String("thresholds"), WebhookID: c.Int64("webhook-id"), Reason: c.String("reason"),
		}
		if c.IsSet("limit") {
			opt.Limit = &limit
		}
		return admin.SetPolicy(ctx, c.String("resource"), opt)
	case "assign-plan":
		return admin.AssignPlan(ctx, api.AssignQuotaPlanOption{Plan: new(c.String("plan")), ExpiresAt: expiresAt, Reason: c.String("reason")})
	case "grant":
		amount, exact, err := quotaAmount(c, "amount")
		if err != nil {
			return err
		}
		g, err := admin.CreateGrant(ctx, api.CreateQuotaGrantOption{
			Resource: c.String("resource"), Amount: amount, AmountExact: exact, Exempt: c.Bool("exempt"),
			Direct: c.Bool("direct"), ExpiresAt: expiresAt, Reason: c.String("reason"),
		})
		return quotaJSON(c, g, err)
	case "review":
		return admin.ReviewGrant(ctx, c.Int64("id"), api.ReviewQuotaGrantOption{Decision: c.String("decision"), Reason: c.String("reason")})
	case "set-runner-rate":
		return admin.SetRunnerRate(ctx, api.SetQuotaRunnerRateOption{
			GroupID: c.Int64("group-id"), Label: c.String("label"), SelfHosted: c.Bool("self-hosted"),
			MultiplierMilli: new(c.Int64("multiplier-milli")), Reason: c.String("reason"),
		})
	case "delete-runner-rate":
		return admin.DeleteRunnerRate(ctx, c.Int64("id"), c.String("reason"))
	case "traffic-import":
		input := c.Reader
		if filename := c.String("file"); filename != "-" {
			file, err := os.Open(filename)
			if err != nil {
				return err
			}
			defer file.Close()
			input = file
		}
		n, err := admin.ImportTraffic(ctx, input)
		if err != nil {
			return fmt.Errorf("processed %d records before failure: %w", n, err)
		}
		return json.NewEncoder(c.Writer).Encode(map[string]int{"processed": n})
	}
	return errors.New("unknown quota operation")
}
