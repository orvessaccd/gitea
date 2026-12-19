// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"context"
	"fmt"
	"net/url"

	asymkey_model "gitea.dev/models/asymkey"
	"gitea.dev/models/perm"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
)

// KeyAndOwner is the response from ServNoCommand
type KeyAndOwner struct {
	Key   *asymkey_model.PublicKey `json:"key"`
	Owner *user_model.User         `json:"user"`
}

// ServNoCommand returns information about the provided key
func ServNoCommand(ctx context.Context, keyID int64) (*asymkey_model.PublicKey, *user_model.User, error) {
	reqURL := setting.LocalURL + fmt.Sprintf("api/internal/serv/none/%d", keyID)
	req := newInternalRequestAPI(ctx, reqURL, "GET")
	keyAndOwner, extra := requestJSONResp(req, &KeyAndOwner{})
	if extra.HasError() {
		return nil, nil, extra.Error
	}
	return keyAndOwner.Key, keyAndOwner.Owner, nil
}

// ServCommandResults are the results of a call to the private route serv
type ServCommandResults struct {
	IsWiki bool

	OwnerName string
	RepoName  string
	RepoID    int64

	PublicKeyID int64

	UserName        string
	UserEmail       string
	UserID          int64
	UserExtDoerData string

	RepoStoragePath string
	Traffic         *SSHTraffic
}

// SSHTraffic is created by the authenticated serv endpoint. The SSH process
// returns this ticket with the byte counts even after an interrupted transfer.
type SSHTraffic struct {
	Event                            api.QuotaTrafficEvent
	ReservedUpload, ReservedDownload bool
	Held, Need                       int64
}

func GrowSSHTraffic(ctx context.Context, ticket SSHTraffic, held, need int64) (int64, ResponseExtra) {
	ticket.Held, ticket.Need = held, need
	req := newInternalRequestAPI(ctx, setting.LocalURL+"api/internal/ssh/traffic", "POST", ticket)
	var reserved int64
	_, extra := requestJSONResp(req, &reserved)
	return reserved, extra
}

func ReportSSHTraffic(ctx context.Context, t *SSHTraffic) error {
	req := newInternalRequestAPI(ctx, setting.LocalURL+"api/internal/ssh/traffic", "POST", t)
	_, extra := requestJSONResp(req, &ResponseText{})
	return extra.Error
}

// ServCommand preps for a serv call
func ServCommand(ctx context.Context, keyID int64, ownerName, repoName string, mode perm.AccessMode, verb, lfsVerb string) (*ServCommandResults, ResponseExtra) {
	reqURL := setting.LocalURL + fmt.Sprintf("api/internal/serv/command/%d/%s/%s?mode=%d",
		keyID,
		url.PathEscape(ownerName),
		url.PathEscape(repoName),
		mode,
	)
	reqURL += "&verb=" + url.QueryEscape(verb)
	// reqURL += "&lfs_verb=" + url.QueryEscape(lfsVerb) // TODO: actually there is no use of this parameter. In the future, the URL construction should be more flexible
	_ = lfsVerb
	req := newInternalRequestAPI(ctx, reqURL, "GET")
	return requestJSONResp(req, &ServCommandResults{})
}
