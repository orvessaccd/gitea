// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"os"
	"path/filepath"
	"strings"

	"gitea.dev/modules/git/gitrepo"
)

const notRegularFileMode = os.ModeSymlink | os.ModeNamedPipe | os.ModeSocket | os.ModeDevice | os.ModeCharDevice | os.ModeIrregular

// CalcRepositorySize returns the disk consumption for a given path
func CalcRepositorySize(repo RepositoryFacade) (int64, error) {
	return CalcGitDirectorySize(gitrepo.RepoLocalPath(repo))
}

// CalcGitDirectorySize measures repository data or a local receive-pack
// quarantine. Never follow symlinks to files outside this directory.
func CalcGitDirectorySize(dir string) (int64, error) {
	var size int64
	objects := filepath.Join(dir, "objects")
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if os.IsNotExist(err) { // ignore the error because some files (like temp/lock file) may be deleted during traversing.
			return nil
		} else if err != nil {
			return err
		}
		if entry.IsDir() {
			// Concurrent pushes reserve their quarantined objects separately.
			if strings.HasPrefix(entry.Name(), "incoming-") && filepath.Dir(path) == objects {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if os.IsNotExist(err) { // ignore the error as above
			return nil
		} else if err != nil {
			return err
		}
		if (info.Mode() & notRegularFileMode) == 0 {
			size += info.Size()
		}
		return nil
	})
	return size, err
}
