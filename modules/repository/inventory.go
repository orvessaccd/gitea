// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"bufio"
	"context"
	"errors"
	"strconv"
	"strings"

	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitcmd"
)

// CheckGitBlobLimit streams object headers, never blob contents. For pushes
// the caller restricts the object directory to the receive-pack quarantine.
// A thin pack can include a base object that already exists in the repository.
func CheckGitBlobLimit(ctx context.Context, repo *repo_model.Repository, existing *git.Repository, env []string) error {
	limit, _, err := quota.ItemPolicy(ctx, repo.OwnerID, "git_bytes")
	if err != nil || limit <= 0 {
		return err
	}
	cmd := gitcmd.NewCommand("cat-file", "--batch-all-objects", "--batch-check", "--unordered")
	reader, closeReader := cmd.MakeStdoutPipe()
	defer closeReader()
	return cmd.WithRepo(repo).WithEnv(env).WithPipelineFunc(func(gitCtx gitcmd.Context) error {
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			parts := strings.Fields(scanner.Text())
			if len(parts) != 3 {
				return gitCtx.CancelPipeline(errors.New("invalid object header from cat-file"))
			}
			if parts[1] != "blob" {
				continue
			}
			size, err := strconv.ParseInt(parts[2], 10, 64)
			if err != nil {
				return gitCtx.CancelPipeline(err)
			}
			if size <= limit || existing != nil && existing.IsObjectExist(ctx, parts[0]) {
				continue
			}
			if err := quota.CheckItem(ctx, repo.OwnerID, "git_bytes", size); err != nil {
				return gitCtx.CancelPipeline(err)
			}
		}
		return scanner.Err()
	}).RunWithStderr(ctx)
}
