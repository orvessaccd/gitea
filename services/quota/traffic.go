// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sync/atomic"
	"time"

	"gitea.dev/models/db"
	quota "gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/graceful"
	"gitea.dev/modules/json"
	"gitea.dev/modules/log"
	"gitea.dev/modules/queue"
	"gitea.dev/modules/setting"
	api "gitea.dev/modules/structs"
	"gitea.dev/modules/util"
)

type TrafficEvent = api.QuotaTrafficEvent

const trafficLease = 2 * time.Hour

// TrafficTransfer tracks one request across admission, cancellation and settlement.
// Keep this queue payload free of request URLs, credentials and headers.
type TrafficTransfer struct {
	Event                            TrafficEvent
	UploadHard, DownloadHard         bool
	ReservedUpload, ReservedDownload bool
}

var (
	trafficQueue                                            *queue.WorkerPoolQueue[TrafficTransfer]
	trafficFailures, trafficLastImport, trafficLastRecorded atomic.Int64
	trafficRequestID                                        = regexp.MustCompile(`^[a-zA-Z0-9_.:/-]{1,128}$`)
)

type TrafficStatus struct {
	External                           bool
	Failures, LastImport, LastRecorded int64
}

// TrafficHealth reports instance-local signals. A zero timestamp means unknown.
func TrafficHealth() TrafficStatus {
	status := TrafficStatus{
		Failures:     trafficFailures.Load(),
		LastImport:   trafficLastImport.Load(),
		LastRecorded: trafficLastRecorded.Load(),
	}
	for _, storage := range []*setting.Storage{setting.Actions.ArtifactStorage, setting.Packages.Storage, setting.Attachment.Storage, setting.LFS.Storage} {
		if storage != nil && storage.ServeDirect() {
			status.External = true
		}
	}
	return status
}

func InitTraffic() error {
	trafficQueue = queue.CreateSimpleQueue(graceful.GetManager().ShutdownContext(), "quota_traffic", flushTraffic)
	if trafficQueue == nil {
		return errors.New("unable to create quota traffic queue")
	}
	go graceful.GetManager().RunWithCancel(trafficQueue)
	return nil
}

func (t *TrafficTransfer) entry(resource string, amount int64) quota.Event {
	e := t.Event
	return quota.Event{
		Key: "traffic:" + resource + ":" + e.RequestID, Resource: resource, Amount: amount, Source: e.Source,
		OwnerID: e.OwnerID, RepoID: e.RepoID, ActorID: e.ActorID, TaskID: e.TaskID, RunnerID: e.RunnerID,
		Start: e.Start, At: e.At,
	}
}

// CheckGrant checks that a future transfer is allowed without charging for a URL.
func (t *TrafficTransfer) CheckGrant(ctx context.Context, upload bool) error {
	resource, hard := "download_bytes", &t.DownloadHard
	if upload {
		resource, hard = "upload_bytes", &t.UploadHard
	}
	var err error
	*hard, err = quota.HasHardLimit(ctx, t.Event.OwnerID, resource)
	if err != nil || !*hard {
		return err
	}
	return quota.Check(ctx, t.Event.OwnerID, resource, 1)
}

// Admit reserves a known payload or probes for capacity before a stream starts.
// Streaming callers grow this reservation before forwarding additional bytes.
func (t *TrafficTransfer) Admit(ctx context.Context, upload bool, size int64) error {
	resource, hard, reserved := "download_bytes", &t.DownloadHard, &t.ReservedDownload
	if upload {
		resource, hard, reserved = "upload_bytes", &t.UploadHard, &t.ReservedUpload
	}
	if !*reserved {
		limited, err := quota.HasHardLimit(ctx, t.Event.OwnerID, resource)
		if err != nil || !limited {
			return err
		}
		*hard = true
	}
	e := t.entry(resource, max(size, 1))
	e.Start = time.Time{} // reserve now, split the measured interval only at settlement
	if err := quota.Reserve(ctx, e, time.Now().Add(trafficLease)); err != nil {
		return err
	}
	*reserved = true
	return nil
}

func (t *TrafficTransfer) settle(ctx context.Context, resource string, amount int64, reserved bool) error {
	e := t.entry(resource, amount)
	if reserved {
		if amount == 0 {
			return quota.Release(ctx, e.Key)
		}
		return quota.Settle(ctx, e.Key, e)
	}
	if amount == 0 {
		return nil
	}
	return quota.Record(ctx, e)
}

// Commit both directions together. The request ID is generated at the edge and
// is stable on queue replay and when importing the corresponding gateway log.
func recordTraffic(ctx context.Context, t TrafficTransfer) error {
	err := db.WithTx(ctx, func(tx context.Context) error {
		if err := t.settle(tx, "upload_bytes", t.Event.UploadBytes, t.ReservedUpload); err != nil {
			return err
		}
		return t.settle(tx, "download_bytes", t.Event.DownloadBytes, t.ReservedDownload)
	})
	if err == nil {
		trafficLastRecorded.Store(time.Now().Unix())
	} else {
		trafficFailures.Add(1)
	}
	return err
}

func flushTraffic(items ...TrafficTransfer) []TrafficTransfer {
	var retry []TrafficTransfer
	for _, t := range items {
		if err := recordTraffic(graceful.GetManager().HammerContext(), t); err != nil {
			log.Error("Settle traffic %q: %v", t.Event.RequestID, err)
			retry = append(retry, t)
		}
	}
	return retry
}

// Finish runs even after a client disconnect. Hard limits become visible
// synchronously, while normal HTTP requests use the site's managed queue.
func (t TrafficTransfer) Finish(ctx context.Context) error {
	if t.Event.OwnerID <= 0 || (t.Event.UploadBytes == 0 && t.Event.DownloadBytes == 0 && !t.ReservedUpload && !t.ReservedDownload) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if trafficQueue == nil || trafficQueue.GetType() == "dummy" || trafficQueue.GetType() == "immediate" {
		return recordTraffic(ctx, t)
	}
	if t.UploadHard || t.DownloadHard {
		if err := recordTraffic(ctx, t); err == nil {
			return nil
		} else {
			log.Error("Retrying traffic settlement %q: %v", t.Event.RequestID, err)
		}
	}
	if err := trafficQueue.Push(t); err != nil {
		log.Error("Traffic queue unavailable, recording %q synchronously: %v", t.Event.RequestID, err)
		return recordTraffic(ctx, t)
	}
	return nil
}

func validateTraffic(e TrafficEvent) error {
	switch e.Source {
	case "web", "api", "git_http", "git_ssh", "lfs", "lfs_ssh", "package", "attachment", "release", "artifact", "log", "object", "gateway":
	default:
		return util.NewInvalidArgumentErrorf("unknown traffic source")
	}
	if !trafficRequestID.MatchString(e.RequestID) || e.OwnerID <= 0 || e.ActorID < 0 || e.RepoID < 0 || e.RunnerID < 0 || e.TaskID < 0 {
		return util.NewInvalidArgumentErrorf("invalid request or account identifiers")
	}
	if e.UploadBytes < 0 || e.DownloadBytes < 0 || (e.UploadBytes == 0 && e.DownloadBytes == 0) {
		return util.NewInvalidArgumentErrorf("expected actual transfer bytes")
	}
	if e.At.Unix() <= 0 || e.At.After(time.Now().Add(5*time.Minute)) || (!e.Start.IsZero() && (e.Start.Unix() <= 0 || e.Start.After(e.At))) {
		return util.NewInvalidArgumentErrorf("invalid transfer interval")
	}
	return nil
}

// ImportTrafficEvent accepts measured bodies from a trusted administrator,
// never the requested object size or the creation of a signed URL.
func ImportTrafficEvent(ctx context.Context, e TrafficEvent) error {
	if err := validateTraffic(e); err != nil {
		return err
	}
	exists, err := db.ExistByID[user_model.User](ctx, e.OwnerID)
	if err != nil {
		return err
	}
	if !exists {
		return util.NewInvalidArgumentErrorf("traffic owner does not exist")
	}
	if e.RepoID > 0 {
		repo, exists, err := db.GetByID[repo_model.Repository](ctx, e.RepoID)
		if err != nil {
			return err
		}
		if !exists || repo.OwnerID != e.OwnerID {
			return util.NewInvalidArgumentErrorf("traffic repository does not belong to this owner")
		}
	}
	// Gateway logs can race the application worker. Settle any matching
	// in-flight reservation even if this copy of the event arrives first.
	if err := recordTraffic(ctx, TrafficTransfer{Event: e, ReservedUpload: e.UploadBytes > 0, ReservedDownload: e.DownloadBytes > 0}); err != nil {
		return err
	}
	trafficLastImport.Store(time.Now().Unix())
	return nil
}

// ImportTraffic streams one JSON object per line. The count includes replays,
// so an interrupted import can safely restart from the beginning.
func ImportTraffic(ctx context.Context, r io.Reader) (int, error) {
	scanner := bufio.NewScanner(r)
	n := 0
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		var e TrafficEvent
		if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
			return n, util.NewInvalidArgumentErrorf("invalid traffic JSON at line %d", n+1)
		}
		if err := ImportTrafficEvent(ctx, e); err != nil {
			return n, fmt.Errorf("traffic line %d: %w", n+1, err)
		}
		n++
	}
	return n, scanner.Err()
}
