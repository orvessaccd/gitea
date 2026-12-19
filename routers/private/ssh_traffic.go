// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"errors"
	"net/http"
	"time"

	quota_model "gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/private"
	"gitea.dev/modules/util"
	"gitea.dev/modules/web"
	"gitea.dev/services/context"
	quota_service "gitea.dev/services/quota"
)

func admitSSHTraffic(ctx *context.PrivateContext, repo *repo_model.Repository, user *user_model.User, verb string, upload bool) *private.SSHTraffic {
	source := util.Iif(verb == git.CmdVerbLfsTransfer, "lfs_ssh", "git_ssh")
	transfer := quota_service.TrafficTransfer{Event: quota_service.TrafficEvent{
		RequestID: util.FastCryptoRandomHex(32), OwnerID: repo.OwnerID, RepoID: repo.ID,
		ActorID: max(user.ID, 0), Source: source, Start: time.Now(),
	}}
	if !user_model.DoerIsSiteAdminFullAccess(user) {
		if err := transfer.Admit(ctx, upload, 1); err != nil {
			rejectSSHTraffic(ctx, transfer, upload, err)
			return nil
		}
	}
	return &private.SSHTraffic{Event: transfer.Event, ReservedUpload: transfer.ReservedUpload, ReservedDownload: transfer.ReservedDownload}
}

func rejectSSHTraffic(ctx *context.PrivateContext, transfer quota_service.TrafficTransfer, upload bool, err error) {
	if errors.Is(err, quota_model.ErrExceeded) {
		message, _ := transfer.TrafficDenial(ctx, ctx.Locale, upload, err)
		ctx.PrivateUserErrorf(http.StatusTooManyRequests, "%s", message)
	} else {
		ctx.PrivateInternalErrorf("Check SSH traffic: %v", err)
	}
}

func ReportSSHTraffic(ctx *context.PrivateContext) {
	ticket := web.GetForm[*private.SSHTraffic](ctx)
	e := ticket.Event
	if (e.Source != "git_ssh" && e.Source != "lfs_ssh") || e.RequestID == "" || e.OwnerID <= 0 || e.RepoID <= 0 || e.UploadBytes < 0 || e.DownloadBytes < 0 || e.Start.IsZero() {
		ctx.PrivateUserErrorf(http.StatusBadRequest, "Invalid SSH traffic report")
		return
	}
	e.At = time.Now()
	transfer := quota_service.TrafficTransfer{
		Event: e, ReservedUpload: ticket.ReservedUpload, ReservedDownload: ticket.ReservedDownload,
		UploadHard: ticket.ReservedUpload, DownloadHard: ticket.ReservedDownload,
	}
	if ticket.Need != 0 || ticket.Held != 0 {
		if ticket.Held <= 0 || ticket.Need < ticket.Held || ticket.ReservedUpload == ticket.ReservedDownload || e.UploadBytes != 0 || e.DownloadBytes != 0 {
			ctx.PrivateUserErrorf(http.StatusBadRequest, "Invalid SSH traffic reservation")
			return
		}
		held, err := transfer.ExpandTraffic(ctx, ticket.ReservedUpload, ticket.Held, ticket.Need)
		if err != nil {
			rejectSSHTraffic(ctx, transfer, ticket.ReservedUpload, err)
			return
		}
		ctx.JSON(http.StatusOK, held)
		return
	}
	if err := transfer.Finish(ctx); err != nil {
		ctx.PrivateInternalErrorf("Record SSH traffic: %v", err)
		return
	}
	ctx.Status(http.StatusOK)
}
