// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"gitea.dev/modules/log"
	"gitea.dev/modules/private"
	"gitea.dev/modules/process"
	quota_service "gitea.dev/services/quota"
)

type sshTraffic struct {
	ticket   *private.SSHTraffic
	reader   quota_service.TrafficReader
	download *quota_service.TrafficWindow
	outputMu sync.Mutex
	sent     atomic.Int64
}

func newSSHTraffic(ctx context.Context, ticket *private.SSHTraffic, cancel context.CancelFunc) *sshTraffic {
	s := &sshTraffic{ticket: ticket}
	if ticket == nil || (!ticket.ReservedUpload && !ticket.ReservedDownload) {
		return s
	}
	window := &quota_service.TrafficWindow{
		Held: 1, Cancel: cancel,
		Renewed: time.Now(),
		Grow: func(held, need int64) (int64, error) {
			ctx, done := context.WithTimeout(ctx, 10*time.Second)
			defer done()
			n, extra := private.GrowSSHTraffic(ctx, *ticket, held, need)
			if extra.HasError() {
				return 0, errors.New(extra.UserMsg)
			}
			return n, nil
		},
	}
	if ticket.ReservedUpload {
		s.reader.Window = window
	} else {
		s.download = window
	}
	return s
}

func (s *sshTraffic) err() error {
	if err := s.reader.Window.Err(); err != nil {
		return err
	}
	return s.download.Err()
}

type sshCountingWriter struct {
	dst     io.Writer
	traffic *sshTraffic
}

func (w sshCountingWriter) Write(p []byte) (int, error) {
	s := w.traffic
	if s.download != nil {
		// stdout and stderr may be copied by separate os/exec goroutines.
		s.outputMu.Lock()
		defer s.outputMu.Unlock()
		if err := s.download.Ensure(s.sent.Load() + int64(len(p))); err != nil {
			return 0, err
		}
	}
	n, err := w.dst.Write(p)
	s.sent.Add(int64(n))
	return n, err
}

func (s *sshTraffic) Read(p []byte) (int, error) {
	// The LFS processor may continue its command loop after a failed write.
	if err := s.download.Err(); err != nil {
		return 0, err
	}
	return s.reader.Read(p)
}

func (s *sshTraffic) input(src io.Reader) io.Reader {
	s.reader.Reader = src
	return s
}

func (s *sshTraffic) output(dst io.Writer) io.Writer {
	return sshCountingWriter{dst, s}
}

func (s *sshTraffic) runGit(command *process.Cmd, src io.Reader) error {
	// SSH clients can wait for the server's exit before closing stdin.
	// Letting os/exec wait for an implicit stdin copy would deadlock here.
	pipe, err := command.StdinPipe()
	if err != nil {
		return err
	}
	if err = command.Start(); err != nil {
		_ = pipe.Close()
		return err
	}
	reader := s.input(src)
	go func() {
		defer pipe.Close()
		_, _ = io.Copy(pipe, reader)
	}()
	err = command.Wait()
	if denied := s.err(); denied != nil {
		return denied
	}
	return err
}

func (s *sshTraffic) finish(ctx context.Context) {
	if s.ticket == nil {
		return
	}
	ticket := *s.ticket
	ticket.Event.UploadBytes = s.reader.Received.Load()
	ticket.Event.DownloadBytes = s.sent.Load()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := private.ReportSSHTraffic(ctx, &ticket); err != nil {
		// A timeout can occur after the server accepted the event. Reuse its ID.
		if err = private.ReportSSHTraffic(ctx, &ticket); err != nil {
			log.Error("Report SSH traffic %q: %v", ticket.Event.RequestID, err)
		}
	}
}
