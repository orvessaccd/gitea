// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package enterprise

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"gitea.dev/models/db"
	enterprise_model "gitea.dev/models/enterprise"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"xorm.io/builder"
)

const (
	invitationLifetime = 7 * 24 * time.Hour
	maxInvitees        = 100
)

func eligibleInvitee(ctx context.Context, actor, user *user_model.User) bool {
	return activeUser(user) && user_model.IsUserVisibleToViewer(ctx, user, actor) &&
		!user_model.IsUserBlockedBy(ctx, user, actor.ID) && !user_model.IsUserBlockedBy(ctx, actor, user.ID)
}

// InviteMembers publishes manager invitations directly. A member can nominate a
// colleague, but that invitation needs approval before the recipient can see it.
func InviteMembers(ctx context.Context, actor *user_model.User, enterpriseID int64, input, role string) error {
	if !activeUser(actor) {
		return util.ErrPermissionDenied
	}
	if len(input) > 16*1024 {
		return util.ErrContentTooLarge
	}
	names := strings.FieldsFunc(strings.ToLower(input), func(r rune) bool {
		return unicode.IsSpace(r) || r == ',' || r == '，' || r == ';' || r == '；'
	})
	if len(names) == 0 || len(names) > maxInvitees {
		return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.members.batch_limit", maxInvitees)
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		ent, err := enterprise_model.Lock(ctx, enterpriseID)
		if err != nil {
			return err
		}
		actorRole, err := enterprise_model.GetRole(ctx, enterpriseID, actor.ID)
		if err != nil {
			return err
		}
		approvedBy := int64(0)
		if user_model.DoerIsSiteAdminFullAccess(actor) || enterprise_model.CanManage(actorRole) {
			if err := AuthorizeGrant(ctx, actor, enterpriseID, role); err != nil {
				return err
			}
			approvedBy = actor.ID
		} else if ent.Suspended || actorRole == "" || role != enterprise_model.RoleMember {
			return util.ErrPermissionDenied
		}
		var users []*user_model.User
		// Load exclusions once for the batch. Keep individual profile visibility
		// checks so restricted or private accounts cannot be enumerated.
		candidates := builder.In("lower_name", names).
			And(builder.NotIn("id", builder.Select("blockee_id").From("user_blocking").Where(builder.Eq{"blocker_id": actor.ID}))).
			And(builder.NotIn("id", builder.Select("blocker_id").From("user_blocking").Where(builder.Eq{"blockee_id": actor.ID})))
		if err := db.GetEngine(ctx).Where(candidates).Find(&users); err != nil {
			return err
		}
		if len(users) == 0 {
			return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.members.unavailable", names[0])
		}
		byName := make(map[string]*user_model.User, len(users))
		ids := make([]int64, 0, len(users))
		for _, u := range users {
			byName[u.LowerName] = u
			ids = append(ids, u.ID)
		}
		now := timeutil.TimeStampNow()
		scope := builder.Eq{"enterprise_id": enterpriseID}.And(builder.In("user_id", ids))
		members, err := db.FindIDs(ctx, "enterprise_member", "user_id", scope)
		if err != nil {
			return err
		}
		pending, err := db.FindIDs(ctx, "enterprise_invite", "user_id", builder.And(scope, builder.Gt{"expires_unix": now}))
		if err != nil {
			return err
		}
		invites := make([]*enterprise_model.Invite, 0, len(users))
		seen := make(map[string]bool, len(names))
		for _, name := range names {
			if seen[name] {
				continue
			}
			seen[name] = true
			u := byName[name]
			if !activeUser(u) || !user_model.IsUserVisibleToViewer(ctx, u, actor) {
				return util.ErrorWrapTranslatable(util.ErrInvalidArgument, "enterprise.members.unavailable", name)
			}
			if slices.Contains(members, u.ID) {
				return util.ErrorWrapTranslatable(util.ErrAlreadyExist, "enterprise.members.already_member", name)
			}
			if slices.Contains(pending, u.ID) {
				return util.ErrorWrapTranslatable(util.ErrAlreadyExist, "enterprise.members.already_invited", name)
			}
			invites = append(invites, &enterprise_model.Invite{
				EnterpriseID: enterpriseID, InvitedBy: actor.ID, ApprovedBy: approvedBy,
				UserID: u.ID, Role: role, ExpiresUnix: now.AddDuration(invitationLifetime),
			})
		}
		if _, err := db.GetEngine(ctx).Where(scope).And("expires_unix <= ?", now).Delete(new(enterprise_model.Invite)); err != nil {
			return err
		}
		if err := db.Insert(ctx, invites); err != nil {
			return err
		}
		action := util.Iif(approvedBy == 0, "invitation.request", "invitation.send")
		for _, invite := range invites {
			if err := enterprise_model.Log(ctx, enterpriseID, actor.ID, action, fmt.Sprintf("user=%d role=%s", invite.UserID, role)); err != nil {
				return err
			}
		}
		return nil
	})
}

func ReviewInvitation(ctx context.Context, actor *user_model.User, enterpriseID, invitationID int64, decision string) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := enterprise_model.Lock(ctx, enterpriseID); err != nil {
			return err
		}
		invite, err := enterprise_model.GetInvitation(ctx, invitationID)
		if err != nil {
			return err
		}
		if invite.EnterpriseID != enterpriseID {
			return util.ErrNotExist
		}
		switch decision {
		case "approve":
			if invite.ApprovedBy != 0 {
				return util.ErrInvalidArgument
			}
			if err := AuthorizeGrant(ctx, actor, enterpriseID, invite.Role); err != nil {
				return err
			}
			invite.ApprovedBy = actor.ID
			invite.ExpiresUnix = timeutil.TimeStampNow().AddDuration(invitationLifetime)
			_, err = db.GetEngine(ctx).ID(invitationID).Cols("approved_by", "expires_unix").Update(invite)
		case "reject", "revoke":
			if (decision == "reject") != (invite.ApprovedBy == 0) {
				return util.ErrInvalidArgument
			}
			if err := authorizeEnterprise(ctx, actor, enterpriseID, invite.Role != enterprise_model.RoleMember); err != nil {
				return err
			}
			_, err = db.DeleteByID[enterprise_model.Invite](ctx, invitationID)
		default:
			return util.ErrInvalidArgument
		}
		if err != nil {
			return err
		}
		return enterprise_model.Log(ctx, enterpriseID, actor.ID, "invitation."+decision, fmt.Sprintf("user=%d role=%s", invite.UserID, invite.Role))
	})
}

func RespondToInvitation(ctx context.Context, actor *user_model.User, invitationID int64, accept bool) error {
	if !activeUser(actor) {
		return util.ErrPermissionDenied
	}
	current, err := enterprise_model.GetInvitation(ctx, invitationID)
	if err != nil {
		return err
	}
	if current.UserID != actor.ID || current.ApprovedBy == 0 {
		return util.ErrNotExist
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := enterprise_model.Lock(ctx, current.EnterpriseID); err != nil {
			return err
		}
		invite, err := enterprise_model.GetInvitation(ctx, invitationID)
		if err != nil {
			return err
		}
		if invite.UserID != actor.ID || invite.ApprovedBy == 0 || invite.EnterpriseID != current.EnterpriseID {
			return util.ErrNotExist
		}
		if accept {
			approver, err := user_model.GetUserByID(ctx, invite.ApprovedBy)
			if err != nil {
				return err
			}
			if err := AuthorizeGrant(ctx, approver, invite.EnterpriseID, invite.Role); err != nil {
				return err
			}
			if err := AcceptMembership(ctx, invite.EnterpriseID, actor.ID, invite.Role); err != nil {
				return err
			}
		}
		if _, err := db.DeleteByID[enterprise_model.Invite](ctx, invite.ID); err != nil {
			return err
		}
		action := util.Iif(accept, "invitation.accept", "invitation.decline")
		return enterprise_model.Log(ctx, invite.EnterpriseID, actor.ID, action, fmt.Sprintf("role=%s approved_by=%d", invite.Role, invite.ApprovedBy))
	})
}
