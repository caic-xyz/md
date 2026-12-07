// Copyright 2025 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Tests for Unix 0700 per-user SSH ControlMaster socket directory enforcement.

//go:build !windows

package md

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureControlSocketDir(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "md-ctrl")
		if err := ensureControlSocketDir(dir); err != nil {
			t.Fatalf("ensureControlSocketDir(new) = %v", err)
		}
		info, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Fatalf("mode = %04o, want 0700", perm)
		}
		if err := ensureControlSocketDir(dir); err != nil {
			t.Fatalf("ensureControlSocketDir(reuse) = %v", err)
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		t.Run("symlink", func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			target := filepath.Join(base, "target")
			if err := os.Mkdir(target, 0o700); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(base, "link")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if err := ensureControlSocketDir(link); err == nil {
				t.Fatal("ensureControlSocketDir accepted symlink")
			}
		})
		t.Run("regular file", func(t *testing.T) {
			t.Parallel()
			file := filepath.Join(t.TempDir(), "not-a-dir")
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := ensureControlSocketDir(file); err == nil {
				t.Fatal("ensureControlSocketDir accepted regular file")
			}
		})
		t.Run("wide permissions", func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "wide")
			if err := os.Mkdir(dir, 0o755); err != nil { //nolint:gosec // Deliberately tests rejection of wide permissions.
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // Deliberately tests rejection of wide permissions.
				t.Fatal(err)
			}
			if err := ensureControlSocketDir(dir); err == nil {
				t.Fatal("ensureControlSocketDir accepted 0755 directory")
			}
		})
	})
}
