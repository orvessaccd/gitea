// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"
	"gitea.dev/modules/validation"
)

var (
	slugPattern  = regexp.MustCompile("^[a-z0-9]+(-[a-z0-9]+)*$")
	colorPattern = regexp.MustCompile("^#[0-9a-fA-F]{6}$")
)

func validateProfile(e *enterprise_model.Enterprise) error {
	e.Name = strings.TrimSpace(e.Name)
	if e.Name == "" || utf8.RuneCountInString(e.Name) > 100 || utf8.RuneCountInString(e.Description) > 2000 {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.profile")
	}
	for _, address := range []string{e.Website, e.AvatarURL} {
		if address == "" {
			continue
		}
		u, err := url.Parse(address)
		if err != nil || u.Hostname() == "" || u.User != nil || !validation.IsValidURL(address) || len(address) > 2048 {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.address")
		}
	}
	for _, email := range []string{e.ContactEmail, e.NotificationEmail} {
		if email != "" && (len(email) > 254 || !validation.IsEmailAddressValid(email)) {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.email")
		}
	}
	if e.BrandColor != "" && !colorPattern.MatchString(e.BrandColor) {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.color")
	}
	if e.TimeZone == "" {
		e.TimeZone = "UTC"
	}
	if _, err := time.LoadLocation(e.TimeZone); err != nil || e.TimeZone == "Local" || len(e.TimeZone) > 64 {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.timezone")
	}
	switch e.DefaultVisibility {
	case "":
		e.DefaultVisibility = "private"
	case "private", "internal", "limited", "public":
	default:
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.visibility")
	}
	return nil
}

func activeUser(actor *user_model.User) bool {
	return actor != nil && actor.IsIndividual() && actor.IsActive && !actor.ProhibitLogin && user_model.DoerCanViewPrivate(actor)
}

func authorizeEnterprise(ctx context.Context, actor *user_model.User, id int64, ownerOnly bool) error {
	if !activeUser(actor) {
		return util.ErrPermissionDenied
	}
	if user_model.DoerIsSiteAdminFullAccess(actor) {
		return nil
	}
	role, err := enterprise_model.GetRole(ctx, id, actor.ID)
	if err != nil {
		return err
	}
	if role != enterprise_model.RoleOwner && (ownerOnly || role != enterprise_model.RoleAdmin) {
		return util.ErrPermissionDenied
	}
	return nil
}

func SetSiteConfig(ctx context.Context, actor *user_model.User, cfg *enterprise_model.SiteConfig) error {
	if !activeUser(actor) || !user_model.DoerIsSiteAdminFullAccess(actor) {
		return util.ErrPermissionDenied
	}
	if cfg == nil || cfg.MaxPerUser < -1 || len(cfg.DefaultTemplate) > 255 {
		return util.ErrInvalidArgument
	}
	cfg.ID = 1
	cfg.DefaultTemplate = strings.TrimSpace(cfg.DefaultTemplate)
	return db.WithTx(ctx, func(ctx context.Context) error {
		if cfg.DefaultTemplate != "" {
			if ok, err := quota.PlanExists(ctx, cfg.DefaultTemplate); err != nil {
				return err
			} else if !ok {
				return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.plan")
			}
		}
		exists, err := db.ExistByID[enterprise_model.SiteConfig](ctx, 1)
		if err != nil {
			return err
		}
		if exists {
			_, err = db.GetEngine(ctx).ID(1).Cols("allow_user_creation", "max_per_user", "default_template").Update(cfg)
		} else {
			err = db.Insert(ctx, cfg)
		}
		if err != nil {
			return err
		}
		return enterprise_model.Log(ctx, 0, actor.ID, "site.settings", fmt.Sprintf("creation=%t max_per_user=%d template=%s", cfg.AllowUserCreation, cfg.MaxPerUser, cfg.DefaultTemplate))
	})
}

func canCreateWith(ctx context.Context, actor *user_model.User, cfg *enterprise_model.SiteConfig) (bool, error) {
	if !activeUser(actor) {
		return false, nil
	}
	if user_model.DoerIsSiteAdminFullAccess(actor) {
		return true, nil
	}
	if !cfg.AllowUserCreation || actor.IsRestricted {
		return false, nil
	}
	if cfg.MaxPerUser < 0 {
		return true, nil
	}
	count, err := db.GetEngine(ctx).Where("creator_id = ?", actor.ID).Count(new(enterprise_model.Enterprise))
	return count < cfg.MaxPerUser, err
}

func CanCreate(ctx context.Context, actor *user_model.User) (bool, error) {
	cfg, err := enterprise_model.GetSiteConfig(ctx)
	if err != nil {
		return false, err
	}
	return canCreateWith(ctx, actor, cfg)
}

func Create(ctx context.Context, actor *user_model.User, e *enterprise_model.Enterprise) error {
	if !activeUser(actor) {
		return util.ErrPermissionDenied
	}
	if e == nil || e.ID != 0 {
		return util.ErrInvalidArgument
	}
	next := *e
	next.Slug = strings.ToLower(strings.TrimSpace(e.Slug))
	if len(next.Slug) > 40 || !slugPattern.MatchString(next.Slug) || next.Slug == "new" || next.Slug == "invitations" {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.slug")
	}
	if err := validateProfile(&next); err != nil {
		return err
	}
	next.CreatorID = actor.ID
	next.Suspended = false
	next.Revision = 0
	err := db.WithTx(ctx, func(ctx context.Context) error {
		creator, err := lockedUser(ctx, actor.ID)
		if err != nil {
			return err
		}
		cfg, err := enterprise_model.GetSiteConfig(ctx)
		if err != nil {
			return err
		}
		creator.ExtDoerData = actor.ExtDoerData
		if ok, err := canCreateWith(ctx, creator, cfg); err != nil {
			return err
		} else if !ok {
			return util.ErrPermissionDenied
		}
		if _, err = enterprise_model.GetBySlug(ctx, next.Slug); err == nil {
			return util.ErrorWrapTranslatable(util.ErrAlreadyExist, "enterprise.core.taken")
		} else if !errors.Is(err, util.ErrNotExist) {
			return err
		}
		if err := quota.Consume(ctx, quota.Event{OwnerID: creator.ID, ActorID: actor.ID, Resource: "enterprises", Amount: 1, Source: "enterprise"}); err != nil {
			return err
		}
		if err := db.Insert(ctx, &next); err != nil {
			return err
		}
		if cfg.DefaultTemplate != "" {
			if err := quota.AssignPlan(ctx, creator.ID, quota.Account{EnterpriseID: next.ID}, cfg.DefaultTemplate, 0, "Enterprise default plan"); err != nil {
				return err
			}
		}
		if err := insertMember(ctx, next.ID, actor.ID, actor.ID, enterprise_model.RoleOwner); err != nil {
			return err
		}
		return enterprise_model.Log(ctx, next.ID, actor.ID, "enterprise.create", next.Slug)
	})
	if err == nil {
		*e = next
	}
	return err
}

func Update(ctx context.Context, actor *user_model.User, e *enterprise_model.Enterprise) error {
	if e == nil {
		return util.ErrInvalidArgument
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		current, err := enterprise_model.Lock(ctx, e.ID)
		if err != nil {
			return err
		}
		if err := authorizeEnterprise(ctx, actor, e.ID, false); err != nil {
			return err
		}
		if e.Slug != "" && e.Slug != current.Slug {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.immutable")
		}
		if err := validateProfile(e); err != nil {
			return err
		}
		if current.TimeZone != e.TimeZone {
			if err := quota.FreezeEnterprisePeriod(ctx, current.ID); err != nil {
				return err
			}
		}
		_, err = db.GetEngine(ctx).ID(e.ID).Cols("name", "description", "avatar_url", "website", "contact_email", "notification_email", "brand_color", "default_visibility", "time_zone").Update(e)
		if err != nil {
			return err
		}
		return enterprise_model.Log(ctx, e.ID, actor.ID, "enterprise.update", current.Slug)
	})
}

func SetSuspended(ctx context.Context, actor *user_model.User, enterpriseID int64, suspended bool) error {
	if !activeUser(actor) || !user_model.DoerIsSiteAdminFullAccess(actor) {
		return util.ErrPermissionDenied
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		e, err := enterprise_model.Lock(ctx, enterpriseID)
		if err != nil || e.Suspended == suspended {
			return err
		}
		e.Suspended = suspended
		if _, err := db.GetEngine(ctx).ID(e.ID).Cols("suspended").Update(e); err != nil {
			return err
		}
		return enterprise_model.Log(ctx, e.ID, actor.ID, util.Iif(suspended, "enterprise.suspend", "enterprise.resume"), e.Slug)
	})
}

func Dissolve(ctx context.Context, actor *user_model.User, enterpriseID int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		e, err := enterprise_model.Lock(ctx, enterpriseID)
		if err != nil {
			return err
		}
		if err := authorizeEnterprise(ctx, actor, e.ID, true); err != nil {
			return err
		}
		if hasOrgs, err := db.GetEngine(ctx).Where("enterprise_id = ?", e.ID).Exist(new(enterprise_model.Org)); err != nil {
			return err
		} else if hasOrgs {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.move_orgs")
		}
		if pending, err := db.GetEngine(ctx).Where("(from_id = ? OR to_id = ?) AND status = ?", e.ID, e.ID, enterprise_model.TransferPending).Exist(new(enterprise_model.Transfer)); err != nil {
			return err
		} else if pending {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.resolve_transfers")
		}
		for _, hook := range dissolveHooks {
			if err := hook(ctx, e.ID); err != nil {
				return err
			}
		}
		n, err := db.DeleteByBean(ctx, &enterprise_model.Member{EnterpriseID: e.ID})
		if err != nil {
			return err
		}
		if err := consume(ctx, e.ID, actor.ID, "seats", -n); err != nil {
			return err
		}
		if err := quota.CloseEnterprise(ctx, e.ID); err != nil {
			return err
		}
		if err := quota.Consume(ctx, quota.Event{OwnerID: e.CreatorID, ActorID: actor.ID, Resource: "enterprises", Amount: -1, Source: "enterprise"}); err != nil {
			return err
		}
		if _, err := db.DeleteByID[enterprise_model.Enterprise](ctx, e.ID); err != nil {
			return err
		}
		return enterprise_model.Log(ctx, e.ID, actor.ID, "enterprise.dissolve", e.Slug)
	})
}

func consume(ctx context.Context, enterpriseID, actorID int64, resource string, amount int64) error {
	return quota.Consume(ctx, quota.Event{EnterpriseID: enterpriseID, ActorID: actorID, Resource: resource, Amount: amount, Source: "enterprise"})
}
