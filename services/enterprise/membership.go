// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"fmt"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/util"
)

var (
	memberRemovalHooks []func(context.Context, int64, int64) error
	orgRemovalHooks    []func(context.Context, int64, int64) error
	dissolveHooks      []func(context.Context, int64) error
)

// Register these hooks in init. They must use the caller's transaction.
func RegisterMemberRemovalHook(fn func(context.Context, int64, int64) error) {
	memberRemovalHooks = append(memberRemovalHooks, fn)
}

func RegisterOrgRemovalHook(fn func(context.Context, int64, int64) error) {
	orgRemovalHooks = append(orgRemovalHooks, fn)
}

func RegisterDissolveHook(fn func(context.Context, int64) error) {
	dissolveHooks = append(dissolveHooks, fn)
}

func lockedUser(ctx context.Context, id int64) (*user_model.User, error) {
	if err := enterprise_model.LockAccount(ctx, id); err != nil {
		return nil, err
	}
	return user_model.GetUserByID(ctx, id)
}

func lockActive(ctx context.Context, enterpriseID int64) error {
	e, err := enterprise_model.Lock(ctx, enterpriseID)
	if err != nil {
		return err
	}
	if e.Suspended {
		return util.ErrorWrapTranslatable(util.ErrPermissionDenied, "enterprise.core.suspended")
	}
	return nil
}

// AuthorizeGrant checks the issuer's current role while holding the enterprise lock.
// An invitation cannot be used to become an owner.
func AuthorizeGrant(ctx context.Context, actor *user_model.User, enterpriseID int64, role string) error {
	if role == enterprise_model.RoleOwner || !enterprise_model.ValidRole(role) {
		return util.ErrInvalidArgument
	}
	if err := lockActive(ctx, enterpriseID); err != nil {
		return err
	}
	return authorizeEnterprise(ctx, actor, enterpriseID, role != enterprise_model.RoleMember)
}

func insertMember(ctx context.Context, enterpriseID, actorID, userID int64, role string) error {
	if err := consume(ctx, enterpriseID, actorID, "seats", 1); err != nil {
		return err
	}
	if err := db.Insert(ctx, &enterprise_model.Member{
		EnterpriseID: enterpriseID,
		UserID:       userID,
		Role:         role,
	}); err != nil {
		return err
	}
	return enterprise_model.Log(ctx, enterpriseID, actorID, "member.add", fmt.Sprintf("user=%d role=%s", userID, role))
}

func addAccepted(ctx context.Context, enterpriseID, actorID, userID int64, role string) error {
	u, err := lockedUser(ctx, userID)
	if err != nil {
		return err
	}
	if !activeUser(u) {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.member")
	}
	if exists, err := enterprise_model.IsMember(ctx, enterpriseID, userID); err != nil {
		return err
	} else if exists {
		return util.ErrorWrapTranslatable(util.ErrAlreadyExist, "enterprise.core.already_joined")
	}
	return insertMember(ctx, enterpriseID, actorID, userID, role)
}

func AddMember(ctx context.Context, actor *user_model.User, enterpriseID, userID int64, role string) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := AuthorizeGrant(ctx, actor, enterpriseID, role); err != nil {
			return err
		}
		return addAccepted(ctx, enterpriseID, actor.ID, userID, role)
	})
}

// AcceptMembership is only for an already authorized invitation or identity synchronization.
func AcceptMembership(ctx context.Context, enterpriseID, userID int64, role string) error {
	if role == enterprise_model.RoleOwner || !enterprise_model.ValidRole(role) {
		return util.ErrInvalidArgument
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockActive(ctx, enterpriseID); err != nil {
			return err
		}
		return addAccepted(ctx, enterpriseID, userID, userID, role)
	})
}

func updateRole(ctx context.Context, enterpriseID, userID int64, role string) error {
	n, err := db.GetEngine(ctx).Where("enterprise_id = ? AND user_id = ?", enterpriseID, userID).
		Cols("role").Update(&enterprise_model.Member{Role: role})
	if err != nil {
		return err
	}
	if n != 1 {
		return util.ErrNotExist
	}
	return nil
}

func ChangeRole(ctx context.Context, actor *user_model.User, enterpriseID, userID int64, role string) error {
	if !enterprise_model.ValidRole(role) || role == enterprise_model.RoleOwner {
		return util.ErrInvalidArgument
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := lockActive(ctx, enterpriseID); err != nil {
			return err
		}
		if err := authorizeEnterprise(ctx, actor, enterpriseID, true); err != nil {
			return err
		}
		old, err := enterprise_model.GetRole(ctx, enterpriseID, userID)
		if err != nil || old == role {
			return err
		}
		if old == enterprise_model.RoleOwner {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.owner_role")
		}
		if err := updateRole(ctx, enterpriseID, userID, role); err != nil {
			return err
		}
		return enterprise_model.Log(ctx, enterpriseID, actor.ID, "member.role", fmt.Sprintf("user=%d from=%s to=%s", userID, old, role))
	})
}

func RemoveMember(ctx context.Context, actor *user_model.User, enterpriseID, userID int64) error {
	if !activeUser(actor) {
		return util.ErrPermissionDenied
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := enterprise_model.Lock(ctx, enterpriseID); err != nil {
			return err
		}
		role, err := enterprise_model.GetRole(ctx, enterpriseID, userID)
		if err != nil {
			return err
		}
		if actor.ID != userID {
			if err := authorizeEnterprise(ctx, actor, enterpriseID, role != enterprise_model.RoleMember); err != nil {
				return err
			}
		}
		if role == "" {
			return util.ErrNotExist
		}
		if role == enterprise_model.RoleOwner {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.owner_remove")
		}
		for _, hook := range memberRemovalHooks {
			if err := hook(ctx, enterpriseID, userID); err != nil {
				return err
			}
		}
		if _, err := db.DeleteByBean(ctx, &enterprise_model.Member{EnterpriseID: enterpriseID, UserID: userID}); err != nil {
			return err
		}
		if err := consume(ctx, enterpriseID, actor.ID, "seats", -1); err != nil {
			return err
		}
		return enterprise_model.Log(ctx, enterpriseID, actor.ID, "member.remove", fmt.Sprintf("user=%d role=%s", userID, role))
	})
}

func TransferOwnership(ctx context.Context, actor *user_model.User, enterpriseID, newOwnerID int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := enterprise_model.Lock(ctx, enterpriseID); err != nil {
			return err
		}
		if err := authorizeEnterprise(ctx, actor, enterpriseID, true); err != nil {
			return err
		}
		target, err := lockedUser(ctx, newOwnerID)
		if err != nil {
			return err
		}
		if !activeUser(target) {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.owner")
		}
		role, err := enterprise_model.GetRole(ctx, enterpriseID, newOwnerID)
		if err != nil {
			return err
		}
		if role == "" || role == enterprise_model.RoleOwner {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.core.choose_member")
		}
		var owner enterprise_model.Member
		found, err := db.GetEngine(ctx).Where("enterprise_id = ? AND `role` = ?", enterpriseID, enterprise_model.RoleOwner).Get(&owner)
		if err != nil {
			return err
		}
		if found {
			if err := updateRole(ctx, enterpriseID, owner.UserID, enterprise_model.RoleAdmin); err != nil {
				return err
			}
		}
		if err := updateRole(ctx, enterpriseID, target.ID, enterprise_model.RoleOwner); err != nil {
			return err
		}
		return enterprise_model.Log(ctx, enterpriseID, actor.ID, "enterprise.transfer", fmt.Sprintf("from=%d to=%d", owner.UserID, target.ID))
	})
}
