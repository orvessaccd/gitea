// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	quota "gitea.dev/models/quota"
	"gitea.dev/modules/process"
	quota_service "gitea.dev/services/quota"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTrafficSSHStreams(t *testing.T) {
	var output bytes.Buffer
	traffic := &sshTraffic{}
	command := process.CommandContext(t.Context(), "git", "hash-object", "--stdin")
	command.Stdout = traffic.output(&output)
	require.NoError(t, traffic.runGit(command, strings.NewReader("sample")))
	assert.Positive(t, output.Len())
	assert.Equal(t, int64(output.Len()), traffic.sent.Load())
	assert.Equal(t, int64(6), traffic.reader.Received.Load())

	// A client waiting for SSH exit status has not closed the input stream.
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	command = process.CommandContext(ctx, "git", "--version")
	command.Stdout = traffic.output(io.Discard)
	require.NoError(t, traffic.runGit(command, r))
}

func TestTrafficSSHUploadLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	traffic := &sshTraffic{}
	traffic.reader.Window = &quota_service.TrafficWindow{
		Held: 1, Cancel: cancel,
		Grow: func(held, need int64) (int64, error) {
			if need > 5 {
				return 0, quota.ErrExceeded
			}
			return 5, nil
		},
	}
	command := process.CommandContext(ctx, "git", "hash-object", "--stdin")
	command.Stdout = traffic.output(io.Discard)
	require.ErrorIs(t, traffic.runGit(command, strings.NewReader("oversized")), quota.ErrExceeded)
	assert.ErrorIs(t, ctx.Err(), context.Canceled)
	assert.Equal(t, int64(6), traffic.reader.Received.Load())
}

func TestTrafficSSHDownloadLimit(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	traffic := &sshTraffic{download: &quota_service.TrafficWindow{
		Held: 4, Cancel: cancel,
		Grow: func(held, need int64) (int64, error) {
			return 0, quota.ErrExceeded
		},
	}}
	var output bytes.Buffer
	_, err := traffic.output(&output).Write([]byte("1234"))
	require.NoError(t, err)
	n, err := traffic.output(&output).Write([]byte("over"))
	require.ErrorIs(t, err, quota.ErrExceeded)
	assert.Zero(t, n)
	assert.Equal(t, "1234", output.String())
	assert.Equal(t, int64(4), traffic.sent.Load())
	assert.ErrorIs(t, ctx.Err(), context.Canceled)
	_, err = traffic.input(strings.NewReader("next")).Read(make([]byte, 1))
	require.ErrorIs(t, err, quota.ErrExceeded)
}
