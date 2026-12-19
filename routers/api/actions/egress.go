// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"gitea.dev/models/cloudrunner"
	"gitea.dev/modules/json"
	"gitea.dev/modules/util"
)

// ReportRunnerEgress is called exclusively by the trusted VM monitor. Its
// capability cannot register runners, fetch work or access repository data.
func ReportRunnerEgress(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || len(token) != 64 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var body struct {
		Bytes   *int64 `json:"bytes"`
		Final   bool   `json:"final"`
		Limited bool   `json:"limited"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
	if err != nil || json.Unmarshal(raw, &body) != nil || body.Bytes == nil || *body.Bytes < 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	stop, err := cloudrunner.ReportEgress(r.Context(), token, cloudrunner.EgressReport{
		Bytes: *body.Bytes, Final: body.Final, Limited: body.Limited,
	})
	switch {
	case errors.Is(err, util.ErrPermissionDenied):
		w.WriteHeader(http.StatusUnauthorized)
	case errors.Is(err, util.ErrInvalidArgument):
		w.WriteHeader(http.StatusBadRequest)
	case err != nil:
		w.WriteHeader(http.StatusServiceUnavailable)
	case stop:
		w.WriteHeader(http.StatusConflict)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
