// Copyright 2025 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Per-user 0700 SSH ControlMaster socket directory enforcement on Unix.

//go:build !windows

package md

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// maxControlSocketDirLen leaves room for "/" plus the hashed socket filename
// ("md-<16hex>.sock", 24 bytes) inside maxControlSocketPathLen.
const maxControlSocketDirLen = maxControlSocketPathLen - 1 - 24

func controlSocketDir() string {
	name := fmt.Sprintf("md-%d", os.Getuid())
	if base := filepath.Clean(os.TempDir()); filepath.IsAbs(base) {
		cand := filepath.Join(base, name)
		if len(cand) <= maxControlSocketDirLen {
			return cand
		}
	}
	return "/tmp/" + name
}

func ensureControlSocketDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	return validateControlSocketDir(dir, info)
}

func validateControlSocketDir(dir string, info os.FileInfo) error {
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	st := info.Sys().(*syscall.Stat_t) //nolint:forcetypeassert // os.Lstat on Unix always populates *syscall.Stat_t.
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s is not owned by current user", dir)
	}
	if info.Mode().Perm() != 0o700 {
		return fmt.Errorf("%s has permissions %04o, want 0700", dir, info.Mode().Perm())
	}
	return nil
}
