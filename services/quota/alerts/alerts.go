// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package alerts

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"gitea.dev/models/enterprise"
	"gitea.dev/models/organization"
	"gitea.dev/models/quota"
	user_model "gitea.dev/models/user"
	webhook_model "gitea.dev/models/webhook"
	"gitea.dev/modules/httplib"
	"gitea.dev/modules/json"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/translation"
	"gitea.dev/modules/util"
	"gitea.dev/modules/webhook"
	"gitea.dev/services/mailer"
	"gitea.dev/services/mailer/sender"
	webhook_service "gitea.dev/services/webhook"
)

// DispatchAlerts only hands off committed alerts to existing Gitea queues.
func DispatchAlerts(ctx context.Context) error {
	rows, err := quota.PendingAlerts(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, alert := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := dispatch(ctx, alert); err != nil {
			failures = append(failures, fmt.Errorf("quota alert %d: %w", alert.ID, err))
		}
	}
	return errors.Join(failures...)
}

func dispatch(ctx context.Context, alert *quota.Alert) error {
	claimed, err := quota.ClaimAlert(ctx, alert)
	if err != nil || !claimed {
		return err
	}
	var msgs []*sender.Message
	if setting.MailService != nil && setting.Service.EnableNotifyMail {
		msgs, err = messages(ctx, alert)
		if err != nil {
			return err
		}
	}
	if !setting.DisableWebhooks && alert.WebhookID > 0 {
		if err = queueWebhook(ctx, alert); err != nil {
			return err
		}
	}
	if len(msgs) > 0 {
		mailer.SendAsync(msgs...)
	}
	return quota.CompleteAlert(ctx, alert)
}

type alertPayload struct {
	ID           int64  `json:"id"`
	OwnerID      int64  `json:"owner_id,omitempty"`
	EnterpriseID int64  `json:"enterprise_id,omitempty"`
	Resource     string `json:"resource"`
	Month        string `json:"month"`
	Threshold    int64  `json:"threshold"`
	Used         int64  `json:"used"`
	UsedExact    string `json:"used_exact,omitempty"`
	Limit        int64  `json:"limit"`
	LimitExact   string `json:"limit_exact,omitempty"`
}

func (p alertPayload) JSONPayload() ([]byte, error) { return json.Marshal(p) }

func payloadForAlert(alert *quota.Alert) alertPayload {
	return alertPayload{
		ID: alert.ID, OwnerID: alert.OwnerID, EnterpriseID: alert.EnterpriseID, Resource: alert.Resource,
		Month: alert.Month, Threshold: alert.Threshold, Used: alert.Used, UsedExact: alert.UsedExact,
		Limit: alert.Limit, LimitExact: alert.LimitExact,
	}
}

func queueWebhook(ctx context.Context, alert *quota.Alert) error {
	current, err := alert.UsesCurrentHook(ctx)
	if err != nil || !current {
		return err
	}
	hook, err := webhook_model.GetSystemOrDefaultWebhook(ctx, alert.WebhookID)
	if errors.Is(err, util.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !hook.IsActive || !hook.IsSystemWebhook || hook.Type != webhook.GITEA || !hook.SendEverything {
		return nil
	}
	return webhook_service.PrepareWebhook(ctx, hook, "quota_alert", payloadForAlert(alert))
}

type audience struct {
	account, link, email string
	ids                  []int64
}

func recipients(ctx context.Context, a *quota.Alert) (audience, error) {
	var list audience
	if a.OwnerID == 0 {
		e, err := enterprise.GetByID(ctx, a.EnterpriseID)
		if err != nil {
			return list, err
		}
		list.account, list.link, list.email = e.Slug, e.Link()+"/quotas?tab=alerts", e.NotificationEmail
		if list.email != "" {
			return list, nil
		}
		members, err := enterprise.ListMembers(ctx, e.ID)
		if err != nil {
			return list, err
		}
		for _, m := range members {
			if enterprise.CanManage(m.Role) {
				list.ids = append(list.ids, m.UserID)
			}
		}
		return list, nil
	}

	owner, err := user_model.GetUserByID(ctx, a.OwnerID)
	if err != nil {
		return list, err
	}
	list.account = owner.Name
	if !owner.IsOrganization() {
		list.link = setting.AppSubURL + "/user/settings/usage?tab=alerts"
		list.ids = []int64{owner.ID}
		return list, nil
	}
	list.link = owner.OrganisationLink() + "/settings/usage?tab=alerts"
	if a.EnterpriseID == 0 {
		list.link += "&audience=site"
	} else {
		e, err := enterprise.GetByOrgID(ctx, owner.ID)
		if err != nil {
			return list, err
		}
		if e.ID != a.EnterpriseID {
			return list, util.ErrNotExist
		}
	}
	owners, err := organization.GetOwnerTeam(ctx, owner.ID)
	if err != nil {
		return list, err
	}
	members, err := organization.GetTeamMembers(ctx, &organization.SearchMembersOptions{TeamID: owners.ID})
	if err != nil {
		return list, err
	}
	for _, m := range members {
		list.ids = append(list.ids, m.ID)
	}
	return list, nil
}

func messages(ctx context.Context, a *quota.Alert) ([]*sender.Message, error) {
	to, err := recipients(ctx, a)
	if errors.Is(err, util.ErrNotExist) || user_model.IsErrUserNotExist(err) {
		return []*sender.Message{}, nil
	}
	if err != nil {
		return nil, err
	}
	users, err := user_model.GetMailableUsersByIDs(ctx, to.ids, false)
	if err != nil {
		return nil, err
	}
	var result []*sender.Message
	add := func(address, language string) error {
		lang := translation.NewLocale(language)
		resource := lang.TrString("usage.resource." + a.Resource)
		subject := lang.TrString("mail.usage.subject", resource)
		var body bytes.Buffer
		if err := mailer.LoadedTemplates().BodyTemplates.ExecuteTemplate(&body, "mail/user/quota_alert", map[string]any{
			"locale": lang, "Subject": subject, "Resource": resource, "Account": to.account, "Month": a.Month,
			"Threshold": a.Threshold, "Link": httplib.MakeAbsoluteURL(ctx, to.link),
		}); err != nil {
			return err
		}
		message := sender.NewMessage(address, subject, body.String())
		message.Info = fmt.Sprintf("quota alert %d", a.ID)
		result = append(result, message)
		return nil
	}
	if to.email != "" {
		if err := add(to.email, ""); err != nil {
			return nil, err
		}
	}
	for _, u := range users {
		if err := add(u.EmailTo(), u.Language); err != nil {
			return nil, err
		}
	}
	return result, nil
}
