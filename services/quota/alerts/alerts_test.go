// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package alerts

import (
	"math"
	"testing"

	"gitea.dev/models/db"
	"gitea.dev/models/enterprise"
	"gitea.dev/models/quota"
	"gitea.dev/models/unittest"
	webhook_model "gitea.dev/models/webhook"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"
	"gitea.dev/modules/translation"
	"gitea.dev/modules/util"
	"gitea.dev/modules/webhook"
	"gitea.dev/services/mailer"
	"gitea.dev/services/mailer/sender"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	unittest.MainTest(m, &unittest.TestOptions{SkipRepoFixtures: true})
}

func TestQuotaAlertMail(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	defer test.MockVariableValue(&setting.Langs, []string{"en-US"})()
	defer test.MockVariableValue(&setting.Names, []string{"English"})()
	translation.InitLocales(ctx)
	defer test.MockVariableValue(&setting.AppURL, "http://localhost:3000/forge/")()
	defer test.MockVariableValue(&setting.AppSubURL, "/forge")()
	defer test.MockVariableValue(&setting.MailService, &setting.Mailer{FromEmail: "admin@example.org"})()
	defer test.MockVariableValue(&setting.Service.EnableNotifyMail, true)()
	defer test.MockVariableValue(&setting.DisableWebhooks, true)()
	var delivered []*sender.Message
	defer test.MockVariableValue(&mailer.SendAsync, func(msgs ...*sender.Message) {
		delivered = append(delivered, msgs...)
	})()

	p := quota.Policy{OwnerID: 2, Mode: "soft", Resource: "runner_seconds", Limit: 100}
	require.NoError(t, quota.SetPolicy(ctx, 1, p, "notify on usage"))
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: 2, Resource: p.Resource, Amount: 82}))
	require.NoError(t, DispatchAlerts(ctx))
	require.NoError(t, DispatchAlerts(ctx))
	require.Len(t, delivered, 1)
	assert.Contains(t, delivered[0].To, "user2@example.com")
	assert.Contains(t, delivered[0].Body, "/forge/user/settings/usage?tab=alerts")
	assert.NotContains(t, delivered[0].Body, "/forge/forge")
	assert.NotContains(t, delivered[0].Body, "%!")
	pending, err := quota.PendingAlerts(ctx)
	require.NoError(t, err)
	assert.Empty(t, pending)

	setting.Service.EnableNotifyMail = false
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: 2, Resource: p.Resource, Amount: 10}))
	require.NoError(t, DispatchAlerts(ctx))
	assert.Len(t, delivered, 1)
	inbox, err := quota.ListAlerts(ctx, quota.Account{OwnerID: 2}, 10)
	require.NoError(t, err)
	require.Len(t, inbox, 2)
	assert.Positive(t, inbox[0].SentUnix)
	assert.Equal(t, int64(90), inbox[0].Threshold)
}

func TestQuotaAlertRecipients(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	e := &enterprise.Enterprise{Slug: "quota-alerts", Name: "Quota", CreatorID: 1}
	require.NoError(t, db.Insert(ctx, e))
	require.NoError(t, db.Insert(ctx, &enterprise.Member{EnterpriseID: e.ID, UserID: 1, Role: enterprise.RoleOwner},
		&enterprise.Member{EnterpriseID: e.ID, UserID: 2, Role: enterprise.RoleMember}))
	a, err := recipients(ctx, &quota.Alert{EnterpriseID: e.ID})
	require.NoError(t, err)
	assert.Equal(t, []int64{1}, a.ids)
	assert.Equal(t, e.Link()+"/quotas?tab=alerts", a.link)
	require.NoError(t, db.Insert(ctx, &enterprise.Org{EnterpriseID: e.ID, OrgID: 3}))
	a, err = recipients(ctx, &quota.Alert{OwnerID: 3, EnterpriseID: e.ID})
	require.NoError(t, err)
	assert.NotEmpty(t, a.ids)
	assert.Contains(t, a.link, "/settings/usage?tab=alerts")
	assert.NotContains(t, a.link, "audience=site")
	_, err = recipients(ctx, &quota.Alert{OwnerID: 3, EnterpriseID: e.ID + 1})
	require.ErrorIs(t, err, util.ErrNotExist)
	a, err = recipients(ctx, &quota.Alert{OwnerID: 3})
	require.NoError(t, err)
	assert.Contains(t, a.link, "audience=site")
}

func TestQuotaAlertDetachedHook(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	defer test.MockVariableValue(&setting.DisableWebhooks, false)()
	defer test.MockVariableValue(&setting.Service.EnableNotifyMail, false)()
	hook := &webhook_model.Webhook{IsSystemWebhook: true, IsActive: true, Type: webhook.GITEA, Events: `{"send_everything":true}`}
	require.NoError(t, db.Insert(ctx, hook))
	p := quota.Policy{OwnerID: 2, Mode: "soft", Resource: "runner_seconds", Limit: 100, WebhookID: hook.ID}
	require.NoError(t, quota.SetPolicy(ctx, 1, p, "notify system"))
	require.NoError(t, quota.Record(ctx, quota.Event{OwnerID: 2, Resource: p.Resource, Amount: 90}))
	pending, err := quota.PendingAlerts(ctx)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	active, err := pending[0].UsesCurrentHook(ctx)
	require.NoError(t, err)
	assert.True(t, active)
	p.WebhookID = 0
	require.NoError(t, quota.SetPolicy(ctx, 1, p, "unsubscribe"))
	active, err = pending[0].UsesCurrentHook(ctx)
	require.NoError(t, err)
	assert.False(t, active)
	require.NoError(t, DispatchAlerts(ctx))
	unittest.AssertNotExistsBean(t, &webhook_model.HookTask{HookID: hook.ID})
}

func TestQuotaAlertWebhookExactAmounts(t *testing.T) {
	alert := &quota.Alert{
		ID: 1, OwnerID: 2, Resource: "storage_byte_seconds", Month: "2026-01", Threshold: 80,
		Limit: math.MaxInt64, LimitExact: "13392000000000000000", Used: math.MaxInt64, UsedExact: "10713600000000000000",
	}
	body, err := payloadForAlert(alert).JSONPayload()
	require.NoError(t, err)
	assert.Contains(t, string(body), `"limit_exact":"13392000000000000000"`)
	assert.Contains(t, string(body), `"used_exact":"10713600000000000000"`)
}
