// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package quota

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/modules/git/gitrepo"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/storage"
)

func (s physicalStore) measure(ctx context.Context, scanRemote bool) *quota.Physical {
	row := &quota.Physical{Kind: s.kind, State: "unavailable"}
	if !s.enabled {
		row.State = "disabled"
		return row
	}
	if s.config == nil {
		return row
	}
	row.Backend = string(s.config.Type)
	switch s.config.Type {
	case setting.LocalStorageType:
		root, err := physicalRoot(s.config.Path)
		if err != nil {
			return row
		}
		defer root.Close()
		if err := scanLocal(ctx, root.FS(), ".", row); err != nil {
			return row
		}
	case setting.S3StorageType, setting.AzureBlobStorageType:
		if !scanRemote {
			row.State = "external"
			return row
		}
		prefix := s.config.S3Config.BasePath
		if s.config.Type == setting.AzureBlobStorageType {
			prefix = s.config.AzureBlobConfig.BasePath
		}
		prefix = strings.Trim(prefix, "/")
		if !fs.ValidPath(prefix) || prefix == "." || strings.Contains(prefix, "\\") || s.store == nil {
			return row
		}
		// Both object backends supply paths relative to the configured prefix and close the object.
		err := s.store.IterateObjects("", func(name string, obj storage.Object) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !managedObject(row.Kind, name, false) {
				row.Skipped++
				return nil
			}
			info, err := obj.Stat()
			if err != nil {
				return err
			}
			return countPhysical(row, info)
		})
		if err != nil {
			return row
		}
	default:
		row.Backend = ""
		return row
	}
	row.State = "ready"
	return row
}

// LocalStorage.IterateObjects opens objects before its callback. Walk metadata
// directly so symbolic links and special files are never opened as objects.
func physicalRoot(name string) (*os.Root, error) {
	name = filepath.Clean(name)
	if !filepath.IsAbs(name) || filepath.Dir(name) == name {
		return nil, fs.ErrInvalid
	}
	if rel, err := filepath.Rel(name, setting.AppDataPath); err == nil && filepath.IsLocal(rel) {
		return nil, fs.ErrInvalid
	}
	base := filepath.VolumeName(name) + string(os.PathSeparator)
	for part := range strings.SplitSeq(strings.TrimPrefix(name, base), string(os.PathSeparator)) {
		base = filepath.Join(base, part)
		info, err := os.Lstat(base)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
			return nil, fs.ErrInvalid
		}
	}
	return os.OpenRoot(name)
}

var (
	hexKey      = regexp.MustCompile("^[0-9a-fA-F]+$")
	artifactKey = regexp.MustCompile(`^([0-9]{1,3}/[0-9]{1,3}/[0-9]+[.]chunk([.]gz)?|tmp-upload/run-[0-9]+(-v4)?/[^/]+)$`)
	logKey      = regexp.MustCompile(`^[^/]+/[^/]+/[0-9a-f]{2}/[0-9]+[.]log([.]zst)?$`)
)

func managedObject(kind, name string, dir bool) bool {
	if kind == "git" || kind == "wiki" {
		return true
	}
	if !fs.ValidPath(name) || name == "." {
		return false
	}
	parts := strings.Split(name, "/")
	switch kind {
	case "avatars", "repo_avatars":
		return !dir && len(parts) == 1 && hexKey.MatchString(name)
	case "logs":
		if dir {
			return len(parts) < 3 || len(parts) == 3 && len(parts[2]) == 2 && hexKey.MatchString(parts[2])
		}
		return logKey.MatchString(name)
	case "artifacts":
		if dir {
			return len(parts) <= 2 && (parts[0] == "tmp-upload" || len(parts[0]) <= 3 && hexKey.MatchString(parts[0]))
		}
		return artifactKey.MatchString(name)
	case "lfs", "packages", "attachments":
		width := 2
		if kind == "attachments" {
			width = 1
		}
		if len(parts[0]) != width || !hexKey.MatchString(parts[0]) ||
			len(parts) >= 2 && (len(parts[1]) != width || !hexKey.MatchString(parts[1])) {
			return false
		}
		if dir {
			return len(parts) <= 2
		}
		if len(parts) != 3 {
			return false
		}
		switch kind {
		case "lfs":
			return len(parts[2]) == 60 && hexKey.MatchString(parts[2])
		case "packages":
			return len(parts[2]) == 64 && strings.HasPrefix(parts[2], parts[0]+parts[1]) && hexKey.MatchString(parts[2])
		default:
			return len(parts[2]) == 36 && strings.HasPrefix(parts[2], parts[0]+parts[1])
		}
	}
	return false
}

func countPhysical(row *quota.Physical, info fs.FileInfo) error {
	if !info.Mode().IsRegular() {
		row.Skipped++
		return nil
	}
	if info.Size() < 0 || info.Size() > math.MaxInt64-row.StoredBytes {
		return fs.ErrInvalid
	}
	row.StoredBytes += info.Size()
	row.Objects++
	return nil
}

func scanLocal(ctx context.Context, filesystem fs.FS, base string, row *quota.Physical) error {
	return fs.WalkDir(filesystem, base, func(name string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if name == base {
			if !entry.IsDir() {
				return fs.ErrInvalid
			}
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 || !managedObject(row.Kind, name, entry.IsDir()) {
			if name != "tmp" {
				row.Skipped++
			}
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			row.Skipped++
			return nil
		}
		if err != nil {
			return err
		}
		return countPhysical(row, info)
	})
}

func scanRepositories(ctx context.Context, git, wiki *quota.Physical) error {
	git.State, wiki.State = "unavailable", "unavailable"
	root, err := physicalRoot(setting.RepoRootPath)
	if err != nil {
		return nil
	}
	defer root.Close()
	git.State, wiki.State = "ready", "ready"
	var last int64
	const batch = 128
	for {
		var repos []*repo_model.Repository
		if err := db.GetEngine(ctx).Cols("id", "owner_name", "name").Where("id > ?", last).Asc("id").Limit(batch).Find(&repos); err != nil {
			return err
		}
		for _, repo := range repos {
			if err := ctx.Err(); err != nil {
				return err
			}
			last = repo.ID
			if !safeRepoName(repo.OwnerName) || !safeRepoName(repo.Name) {
				git.Skipped++
				wiki.Skipped++
				continue
			}
			code := repo.GitRepoLocation()
			docs := gitrepo.RepoWikiGitRepoRelativePath(repo.OwnerName, repo.Name)
			for row, name := range map[*quota.Physical]string{git: code, wiki: docs} {
				if row.State != "ready" {
					continue
				}
				err := scanRepoDirectory(ctx, root, name, row)
				if errors.Is(err, fs.ErrNotExist) {
					if row == git {
						row.Skipped++
					}
				} else if err != nil {
					row.State = "unavailable"
				}
			}
		}
		if len(repos) < batch {
			return ctx.Err()
		}
	}
}

func safeRepoName(s string) bool {
	return fs.ValidPath(s) && s != "." && !strings.ContainsAny(s, "/\\:") && filepath.IsLocal(s)
}

func scanRepoDirectory(ctx context.Context, root *os.Root, name string, row *quota.Physical) error {
	owner, _, ok := strings.Cut(name, "/")
	if !ok || !fs.ValidPath(name) {
		return fs.ErrInvalid
	}
	for _, part := range []string{owner, name} {
		info, err := root.Lstat(part)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
			row.Skipped++
			return nil
		}
	}
	return scanLocal(ctx, root.FS(), name, row)
}
