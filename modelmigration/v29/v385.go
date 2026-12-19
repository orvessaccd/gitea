// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package v29

import (
	"context"

	"gitea.dev/modelmigration/base"
)

func AddEnterpriseManagement(_ context.Context, x base.EngineMigration) error {
	type EnterpriseAction struct {
		ID            int64  `xorm:"pk autoincr"`
		EnterpriseID  int64  `xorm:"UNIQUE(enterprise_kind_name) NOT NULL"`
		Kind          string `xorm:"VARCHAR(20) UNIQUE(enterprise_kind_name) INDEX(kind_ref) NOT NULL"`
		Name          string `xorm:"VARCHAR(200) UNIQUE(enterprise_kind_name) NOT NULL"`
		RefID         int64  `xorm:"INDEX(kind_ref) NOT NULL DEFAULT 0"`
		SourceOrgID   int64
		Data          string `xorm:"LONGTEXT"`
		Disabled      bool   `xorm:"NOT NULL DEFAULT false"`
		MaxConcurrent int
		CreatedUnix   int64 `xorm:"created"`
		UpdatedUnix   int64 `xorm:"updated"`
	}
	type EnterpriseActionGrant struct {
		ID       int64 `xorm:"pk autoincr"`
		ActionID int64 `xorm:"UNIQUE(action_org_repo) NOT NULL"`
		OrgID    int64 `xorm:"INDEX UNIQUE(action_org_repo) NOT NULL"`
		RepoID   int64 `xorm:"UNIQUE(action_org_repo) NOT NULL DEFAULT 0"`
	}
	type EnterpriseAudit struct {
		ID           int64  `xorm:"pk autoincr"`
		EnterpriseID int64  `xorm:"INDEX(scope_time) NOT NULL"`
		ActorID      int64  `xorm:"INDEX NOT NULL"`
		Action       string `xorm:"VARCHAR(120) NOT NULL"`
		Detail       string `xorm:"TEXT"`
		Result       string `xorm:"VARCHAR(32) NOT NULL"`
		CreatedUnix  int64  `xorm:"INDEX(scope_time) created"`
	}
	type EnterpriseGrant struct {
		ID           int64 `xorm:"pk autoincr"`
		EnterpriseID int64 `xorm:"INDEX UNIQUE(target) NOT NULL"`
		OrgID        int64 `xorm:"INDEX NOT NULL"`
		RepoID       int64 `xorm:"INDEX UNIQUE(target) NOT NULL"`
		TeamID       int64 `xorm:"INDEX UNIQUE(target) NOT NULL"`
		UserID       int64 `xorm:"INDEX UNIQUE(target) NOT NULL"`
		GrantedBy    int64
		AccessMode   int
		ExpiresUnix  int64 `xorm:"NOT NULL DEFAULT 0"`
		CreatedUnix  int64 `xorm:"created"`
		UpdatedUnix  int64 `xorm:"updated"`
	}
	type EnterpriseDomainChallenge struct {
		EnterpriseID int64  `xorm:"pk"`
		Host         string `xorm:"VARCHAR(253) NOT NULL"`
		Challenge    string `xorm:"VARCHAR(64) NOT NULL"`
		ExpiresUnix  int64
	}
	type EnterpriseDomain struct {
		EnterpriseID int64  `xorm:"pk"`
		Host         string `xorm:"VARCHAR(253) UNIQUE NOT NULL"`
		VerifiedUnix int64
	}
	type Enterprise struct {
		ID                int64  `xorm:"pk autoincr"`
		Slug              string `xorm:"VARCHAR(40) UNIQUE NOT NULL"`
		Name              string `xorm:"VARCHAR(100) NOT NULL"`
		Description       string `xorm:"TEXT"`
		AvatarURL         string `xorm:"VARCHAR(2048)"`
		Website           string `xorm:"VARCHAR(2048)"`
		ContactEmail      string
		NotificationEmail string
		BrandColor        string `xorm:"VARCHAR(7)"`
		DefaultVisibility string `xorm:"VARCHAR(16)"`
		TimeZone          string `xorm:"VARCHAR(64)"`
		CreatorID         int64  `xorm:"INDEX NOT NULL"`
		Suspended         bool   `xorm:"NOT NULL DEFAULT false"`
		Revision          int64  `xorm:"NOT NULL DEFAULT 0"`
		CreatedUnix       int64  `xorm:"created"`
		UpdatedUnix       int64  `xorm:"updated"`
	}
	type EnterpriseSiteConfig struct {
		ID                int64 `xorm:"pk"`
		AllowUserCreation bool
		MaxPerUser        int64
		DefaultTemplate   string
	}
	type EnterpriseOrg struct {
		OrgID        int64 `xorm:"pk"`
		EnterpriseID int64 `xorm:"INDEX NOT NULL"`
		CreatedUnix  int64 `xorm:"created"`
	}
	type EnterpriseMember struct {
		ID           int64  `xorm:"pk autoincr"`
		EnterpriseID int64  `xorm:"UNIQUE(enterprise_user) NOT NULL"`
		UserID       int64  `xorm:"INDEX UNIQUE(enterprise_user) NOT NULL"`
		Role         string `xorm:"VARCHAR(16) NOT NULL"`
		CreatedUnix  int64  `xorm:"created"`
	}
	type EnterpriseIdentity struct {
		EnterpriseID int64 `xorm:"pk"`
		UserID       int64 `xorm:"pk"`
		SourceID     int64
		Linked       bool
		SyncedUnix   int64
	}
	type EnterpriseInvite struct {
		ID           int64  `xorm:"pk autoincr"`
		EnterpriseID int64  `xorm:"UNIQUE(invitee) NOT NULL"`
		UserID       int64  `xorm:"INDEX UNIQUE(invitee) NOT NULL"`
		InvitedBy    int64  `xorm:"NOT NULL"`
		ApprovedBy   int64  `xorm:"NOT NULL DEFAULT 0"`
		Role         string `xorm:"VARCHAR(16) NOT NULL"`
		CreatedUnix  int64  `xorm:"created"`
		ExpiresUnix  int64  `xorm:"NOT NULL"`
	}
	type EnterpriseSecurityPolicy struct {
		EnterpriseID               int64  `xorm:"pk"`
		AllowedNetworks            string `xorm:"TEXT"`
		RequireTwoFactor           bool
		LoginSourceID              int64
		RequireSSO                 bool `xorm:"'require_sso'"`
		BlockTokens                bool
		SessionHours               int
		RevokeBeforeUnix           int64
		BlockPublicRepos           bool
		BlockExternalForks         bool
		BlockExternalCollaborators bool
		BlockOrgDeparture          bool
		Revision                   int64
		UpdatedUnix                int64 `xorm:"updated"`
	}
	type EnterpriseTeam struct {
		ID           int64  `xorm:"pk autoincr"`
		EnterpriseID int64  `xorm:"UNIQUE(team_name) NOT NULL"`
		Name         string `xorm:"VARCHAR(80) NOT NULL"`
		LowerName    string `xorm:"VARCHAR(80) UNIQUE(team_name) NOT NULL"`
		Description  string
		CreatedUnix  int64 `xorm:"created"`
		UpdatedUnix  int64 `xorm:"updated"`
	}
	type EnterpriseTeamUser struct {
		ID           int64 `xorm:"pk autoincr"`
		EnterpriseID int64 `xorm:"INDEX NOT NULL"`
		TeamID       int64 `xorm:"UNIQUE(team_user) NOT NULL"`
		UserID       int64 `xorm:"INDEX UNIQUE(team_user) NOT NULL"`
	}
	type EnterpriseTransfer struct {
		ID          int64 `xorm:"pk autoincr"`
		OrgID       int64 `xorm:"INDEX(org_state) NOT NULL"`
		FromID      int64 `xorm:"INDEX NOT NULL"`
		ToID        int64 `xorm:"INDEX NOT NULL"`
		RequestedBy int64 `xorm:"NOT NULL"`
		DecidedBy   int64
		Status      string `xorm:"INDEX(org_state) VARCHAR(16) NOT NULL"`
		RequestKey  string `xorm:"UNIQUE VARCHAR(48) NOT NULL"`
		CreatedUnix int64  `xorm:"created"`
		UpdatedUnix int64  `xorm:"updated"`
	}
	return x.Sync(
		new(Enterprise),
		new(EnterpriseAction),
		new(EnterpriseActionGrant),
		new(EnterpriseAudit),
		new(EnterpriseDomain),
		new(EnterpriseDomainChallenge),
		new(EnterpriseGrant),
		new(EnterpriseIdentity),
		new(EnterpriseInvite),
		new(EnterpriseMember),
		new(EnterpriseOrg),
		new(EnterpriseSecurityPolicy),
		new(EnterpriseSiteConfig),
		new(EnterpriseTeam),
		new(EnterpriseTeamUser),
		new(EnterpriseTransfer),
	)
}
