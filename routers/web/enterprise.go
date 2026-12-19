// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package web

import (
	"gitea.dev/modules/setting"
	"gitea.dev/modules/web"
	"gitea.dev/routers/web/enterprise"
	"gitea.dev/routers/web/usage"
	"gitea.dev/services/context"
)

func registerTransferRoutes(m *web.Router, path string) {
	m.Group(path, func() {
		m.Get("", enterprise.Transfers)
		m.Get("/preview", enterprise.PreviewTransfer)
		m.Post("", enterprise.RequestTransfer)
		m.Get("/{transferid}", enterprise.ReviewTransfer)
		m.Post("/{transferid}", enterprise.DecideTransfer)
	})
}

func registerEnterpriseRoutes(m *web.Router, reqSignIn, adminReq func(*context.Context)) {
	m.Group(context.EnterpriseRoutePrefix(), func() {
		m.Get("", enterprise.Index)
		m.Get("/new", enterprise.New)
		m.Post("/new", enterprise.NewPost)
		m.Get("/invitations", enterprise.Invitations)
		m.Post("/invitations/{invitationID}", enterprise.InvitationRespond)
		registerTransferRoutes(m, "/-/transfers")

		m.Group("/{enterprise}", func() {
			m.Get("", enterprise.Overview)
			m.Get("/orgs", enterprise.Organizations)
			m.Get("/repositories", enterprise.Repositories)
			m.Get("/members", enterprise.Members)
			m.Post("/members/invite", enterprise.RequireActive, enterprise.InviteMembers)
			m.Get("/members/{userID}/remove", enterprise.MemberRemoval)
			m.Post("/members/{userID}/remove", enterprise.RemoveMember)
			m.Get("/teams", enterprise.Teams)
			m.Get("/teams/{teamID}", enterprise.Team)
			m.Group("", func() {
				m.Combo("/actions").Get(enterprise.Actions).Post(enterprise.ActionsPost)
				if setting.Actions.Enabled {
					m.Get("/actions/queue", enterprise.ActionsQueue)
					m.Post("/actions/queue/cancel", enterprise.ActionsCancel)
				}
				m.Get("/manage/orgs/new", enterprise.RequireActive, enterprise.NewOrganization)
				m.Post("/manage/orgs/new", enterprise.RequireActive, enterprise.NewOrganizationPost)
				registerTransferRoutes(m, "/manage/transfers")
				m.Post("/members/invitations/{invitationID}", enterprise.ReviewInvitation)
				m.Post("/members/{userID}/role", enterprise.ChangeMemberRole)
				m.Post("/members/collaborators", enterprise.RequireActive, enterprise.GrantCollaborator)
				m.Post("/members/collaborators/{grantID}/revoke", enterprise.RevokeCollaborator)
				m.Post("/teams/new", enterprise.RequireActive, enterprise.NewTeam)
				m.Post("/teams/{teamID}/edit", enterprise.EditTeam)
				m.Post("/teams/{teamID}/delete", enterprise.DeleteTeam)
				m.Post("/teams/{teamID}/members", enterprise.RequireActive, enterprise.AddTeamMember)
				m.Post("/teams/{teamID}/members/{userID}/remove", enterprise.RemoveTeamMember)
				m.Post("/teams/{teamID}/repositories", enterprise.RequireActive, enterprise.GrantTeamRepository)
				m.Post("/teams/{teamID}/repositories/{grantID}/revoke", enterprise.RevokeTeamRepository)
				m.Combo("/usage").Get(usage.Enterprise).Post(usage.EnterpriseRuntimePost)
				m.Combo("/quotas").Get(usage.EnterpriseQuotas).Post(usage.EnterpriseQuotasPost)
				m.Combo("/settings").Get(enterprise.Settings).Post(enterprise.SettingsPost)
				m.Post("/settings/transfer", enterprise.RequireOwner, enterprise.TransferOwnership)
				m.Post("/settings/dissolve", enterprise.RequireOwner, enterprise.Dissolve)
				m.Post("/settings/suspension", adminReq, enterprise.SetSuspended)
			}, enterprise.RequireManager)
			m.Group("", func() {
				m.Get("/audit", enterprise.Audit)
				m.Get("/audit/export", enterprise.ExportAudit)
				m.Combo("/security").Get(enterprise.Security).Post(enterprise.SecurityPost)
				m.Post("/security/revoke", enterprise.RevokeSessions)
				m.Post("/security/sync", enterprise.RequireActive, enterprise.SyncIdentities)
				m.Post("/security/domain", enterprise.RequireActive, enterprise.RequestDomain)
				m.Post("/security/domain/verify", enterprise.RequireActive, enterprise.VerifyDomain)
				m.Post("/security/domain/remove", enterprise.RemoveDomain)
			}, enterprise.RequireSecurity)
		}, enterprise.Load)
	}, reqSignIn)
}
