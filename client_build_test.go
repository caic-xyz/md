// Copyright 2025 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Tests build support in client.go.

package md

import (
	"encoding/base64"
	"encoding/json/v2"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

var testUser = userIdentity{uid: 1001, gid: 1001}

func TestFormatBytes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{1023, "1023 B"},
		{1024, "1.0 KB"},
		{1536, "1.5 KB"},
		{1048576, "1.0 MB"},
		{1073741824, "1.0 GB"},
		{1610612736, "1.5 GB"},
	}
	for _, tt := range tests {
		if got := FormatBytes(tt.in); got != tt.want {
			t.Errorf("FormatBytes(%d) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestPlatform(t *testing.T) {
	t.Parallel()
	t.Run("Resolve", func(t *testing.T) {
		t.Parallel()
		if got := PlatformDefault.Resolve(); got != DefaultPlatform() {
			t.Errorf("PlatformDefault.Resolve() = %q, want %q", got, DefaultPlatform())
		}
		if got := PlatformLinuxAMD64.Resolve(); got != PlatformLinuxAMD64 {
			t.Errorf("PlatformLinuxAMD64.Resolve() = %q, want %q", got, PlatformLinuxAMD64)
		}
	})

	t.Run("Validate", func(t *testing.T) {
		t.Parallel()
		t.Run("valid", func(t *testing.T) {
			t.Parallel()
			for _, platform := range []Platform{PlatformDefault, PlatformLinuxAMD64, PlatformLinuxARM64} {
				if err := platform.Validate(); err != nil {
					t.Errorf("%q.Validate(): %v", platform, err)
				}
			}
		})

		t.Run("error", func(t *testing.T) {
			t.Parallel()
			for _, platform := range []Platform{"amd64", "x64", "x86_64", "arm64", "aarch64", "linux/arm64/v8", "linux/386"} {
				if err := platform.Validate(); err == nil {
					t.Errorf("%q.Validate(): expected unsupported platform error", platform)
				}
			}
		})
	})

	t.Run("Architecture", func(t *testing.T) {
		t.Parallel()
		t.Run("valid", func(t *testing.T) {
			t.Parallel()
			tests := []struct {
				in   Platform
				want string
			}{
				{PlatformLinuxAMD64, "amd64"},
				{PlatformLinuxARM64, "arm64"},
			}
			for _, tt := range tests {
				got, err := tt.in.Architecture()
				if err != nil || got != tt.want {
					t.Errorf("%q.Architecture() = %q, %v; want %q, nil", tt.in, got, err, tt.want)
				}
			}
		})

		t.Run("error", func(t *testing.T) {
			t.Parallel()
			if _, err := Platform("linux/386").Architecture(); err == nil {
				t.Fatal("expected unsupported platform error")
			}
		})
	})
}

func TestFormatCount(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{1, "1"},
		{999, "999"},
		{1000, "1,000"},
		{1234, "1,234"},
		{1234567, "1,234,567"},
		{1000000000, "1,000,000,000"},
	}
	for _, tt := range tests {
		if got := formatCount(tt.in); got != tt.want {
			t.Errorf("formatCount(%d) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestResolveHostPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		path, home, want string
	}{
		{"", "/home/alice", ""},
		{"~/go/pkg/mod", "/home/alice", "/home/alice/go/pkg/mod"},
		{"~/go/pkg/mod", "", "~/go/pkg/mod"},
		{"~/.cargo/registry", "/home/alice", "/home/alice/.cargo/registry"},
		{"~", "/home/alice", "/home/alice"},
		{"/absolute/path", "/home/alice", "/absolute/path"},
		{"/no/tilde", "/home/alice", "/no/tilde"},
	}
	if runtime.GOOS == "windows" {
		tests = append(tests, struct{ path, home, want string }{`~\go\pkg\mod`, `C:\Users\alice`, `C:/Users/alice/go/pkg/mod`})
	}
	for _, tt := range tests {
		if got := ResolveHostPath(tt.path, tt.home); got != tt.want {
			t.Errorf("ResolveHostPath(%q, %q) = %q, want %q", tt.path, tt.home, got, tt.want)
		}
	}
}

func TestResolveContainerPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		path string
		want string
	}{
		{"", ""},
		{"~", "/home/user"},
		{"~/src/project", "/home/user/src/project"},
		{"/home/user/src/project", "/home/user/src/project"},
		{"relative/path", "relative/path"},
	}
	for _, tt := range tests {
		if got := ResolveContainerPath(tt.path); got != tt.want {
			t.Errorf("ResolveContainerPath(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

func TestIsHomeRelativeHostPath(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		for _, p := range []string{"~", "~/.cache/tool", "~//tool"} {
			if !IsHomeRelativeHostPath(p) {
				t.Errorf("IsHomeRelativeHostPath(%q) = false, want true", p)
			}
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		for _, p := range []string{"", "cache/tool", "~/../../etc"} {
			if IsHomeRelativeHostPath(p) {
				t.Errorf("IsHomeRelativeHostPath(%q) = true, want false", p)
			}
		}
	})
}

func TestResolveMountTarget(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			hostPath      string
			containerPath string
			want          string
		}{
			{"~/.cache/tool", "", "~/.cache/tool"},
			{"~", "", "~"},
			{"/var/cache/tool", "/cache/tool", "/cache/tool"},
			{"/var/cache/tool", "~/cache/tool", "~/cache/tool"},
		}
		if runtime.GOOS == "windows" {
			cases = append(cases, struct {
				hostPath      string
				containerPath string
				want          string
			}{`~\Documents`, "", "~/Documents"})
		}
		for _, tc := range cases {
			got, err := ResolveMountTarget(tc.hostPath, tc.containerPath)
			if err != nil {
				t.Fatalf("ResolveMountTarget(%q, %q): %v", tc.hostPath, tc.containerPath, err)
			}
			if got != tc.want {
				t.Errorf("ResolveMountTarget(%q, %q) = %q, want %q", tc.hostPath, tc.containerPath, got, tc.want)
			}
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			hostPath      string
			containerPath string
			want          string
		}{
			{"", "/cache/tool", "host path is required"},
			{"cache/tool", "/cache/tool", "host path must be absolute or home-relative"},
			{"~/../../etc", "/cache/tool", "host path must not escape home"},
			{"/var/cache/tool", "", "container path is required"},
			{"/var/cache/tool", "cache/tool", "container path must be absolute or home-relative"},
			{"/var/cache/tool", "~/../../etc", "container path must not escape home"},
		} {
			t.Run(tc.want, func(t *testing.T) {
				t.Parallel()
				if _, err := ResolveMountTarget(tc.hostPath, tc.containerPath); err == nil || err.Error() != tc.want {
					t.Errorf("ResolveMountTarget(%q, %q) error = %v, want %q", tc.hostPath, tc.containerPath, err, tc.want)
				}
			})
		}
	})
}

func TestDirStats(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	files := []struct {
		name, content string
	}{
		{"a.txt", "hello"},
		{"b.txt", "world!"},
		{"sub/c.txt", "foo"},
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f.name), []byte(f.content), 0o644); err != nil { //nolint:gosec // test data, world-readable is fine
			t.Fatal(err)
		}
	}
	gotFiles, gotBytes := dirStats(dir)
	if gotFiles != 3 {
		t.Errorf("dirStats files = %d, want 3", gotFiles)
	}
	// "hello"=5, "world!"=6, "foo"=3 → 14
	if gotBytes != 14 {
		t.Errorf("dirStats bytes = %d, want 14", gotBytes)
	}
	// Non-existent dir returns zeros.
	f, b := dirStats(filepath.Join(dir, "nonexistent"))
	if f != 0 || b != 0 {
		t.Errorf("dirStats(nonexistent) = (%d, %d), want (0, 0)", f, b)
	}
}

func TestKeysSHA(t *testing.T) {
	t.Parallel()
	testKeys := []struct{ name, content string }{
		{"ssh_host_ed25519_key", "hostkey"},
		{"ssh_host_ed25519_key.pub", "hostkey.pub"},
		{"authorized_keys", "authkeys"},
	}
	writeTestKeys := func(t *testing.T) string {
		dir := t.TempDir()
		for _, f := range testKeys {
			if err := os.WriteFile(filepath.Join(dir, f.name), []byte(f.content), 0o644); err != nil { //nolint:gosec // test data
				t.Fatal(err)
			}
		}
		return dir
	}

	t.Run("deterministic", func(t *testing.T) {
		t.Parallel()
		keysDir := writeTestKeys(t)
		got1, err := keysSHA(keysDir, testUser.owner())
		if err != nil {
			t.Fatal(err)
		}
		got2, err := keysSHA(keysDir, testUser.owner())
		if err != nil {
			t.Fatal(err)
		}
		if got1 != got2 {
			t.Fatalf("expected deterministic hash, got %q then %q", got1, got2)
		}
	})

	t.Run("changes_with_keys", func(t *testing.T) {
		t.Parallel()
		keysDir := writeTestKeys(t)
		sha1, err := keysSHA(keysDir, testUser.owner())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(keysDir, "authorized_keys"), []byte("different"), 0o644); err != nil { //nolint:gosec // test data
			t.Fatal(err)
		}
		sha2, err := keysSHA(keysDir, testUser.owner())
		if err != nil {
			t.Fatal(err)
		}
		if sha1 == sha2 {
			t.Error("keysSHA should change when key content changes")
		}
	})

	t.Run("owner_change", func(t *testing.T) {
		t.Parallel()
		keysDir := writeTestKeys(t)
		sha1, err := keysSHA(keysDir, "1001:1001")
		if err != nil {
			t.Fatal(err)
		}
		sha2, err := keysSHA(keysDir, "1002:1002")
		if err != nil {
			t.Fatal(err)
		}
		if sha1 == sha2 {
			t.Error("keysSHA should change when user owner changes")
		}
	})
}

func TestCacheSpecKey(t *testing.T) {
	t.Parallel()
	t.Run("nil_returns_empty", func(t *testing.T) {
		t.Parallel()
		if got := cacheSpecKey(nil); got != "" {
			t.Errorf("cacheSpecKey(nil) = %q, want \"\"", got)
		}
	})
	t.Run("empty_returns_empty", func(t *testing.T) {
		t.Parallel()
		if got := cacheSpecKey([]CacheMount{}); got != "" {
			t.Errorf("cacheSpecKey([]) = %q, want \"\"", got)
		}
	})
	t.Run("non_empty_returns_hex", func(t *testing.T) {
		t.Parallel()
		cm := []CacheMount{{Name: "go-mod", HostPath: "~/go/pkg/mod", ContainerPath: "/home/user/go/pkg/mod"}}
		got := cacheSpecKey(cm)
		if len(got) != 16 {
			t.Errorf("cacheSpecKey len = %d, want 16", len(got))
		}
	})
	t.Run("order_independent", func(t *testing.T) {
		t.Parallel()
		a := []CacheMount{
			{Name: "go-mod", ContainerPath: "/home/user/go/pkg/mod"},
			{Name: "go-build", ContainerPath: "/home/user/.cache/go-build"},
		}
		b := []CacheMount{
			{Name: "go-build", ContainerPath: "/home/user/.cache/go-build"},
			{Name: "go-mod", ContainerPath: "/home/user/go/pkg/mod"},
		}
		if cacheSpecKey(a) != cacheSpecKey(b) {
			t.Error("cacheSpecKey should be order-independent")
		}
	})
	t.Run("different_specs_differ", func(t *testing.T) {
		t.Parallel()
		a := cacheSpecKey([]CacheMount{{Name: "go-mod", ContainerPath: "/home/user/go/pkg/mod"}})
		b := cacheSpecKey([]CacheMount{{Name: "cargo", ContainerPath: "/home/user/.cargo/registry"}})
		if a == b {
			t.Error("different caches should produce different keys")
		}
	})
	t.Run("host_path_differs", func(t *testing.T) {
		t.Parallel()
		a := cacheSpecKey([]CacheMount{{Name: "cache", HostPath: "/tmp/a", ContainerPath: "/home/user/.cache/tool"}})
		b := cacheSpecKey([]CacheMount{{Name: "cache", HostPath: "/tmp/b", ContainerPath: "/home/user/.cache/tool"}})
		if a == b {
			t.Error("different host paths with same name/container path should produce different keys")
		}
	})
	t.Run("shallow_differs_from_recursive", func(t *testing.T) {
		t.Parallel()
		a := cacheSpecKey([]CacheMount{{Name: "android-keys", ContainerPath: "/home/user/.android"}})
		b := cacheSpecKey([]CacheMount{{Name: "android-keys", ContainerPath: "/home/user/.android", Shallow: true}})
		if a == b {
			t.Error("shallow and recursive caches with same name/path should produce different keys")
		}
	})
	t.Run("readonly_differs_from_writable", func(t *testing.T) {
		t.Parallel()
		a := cacheSpecKey([]CacheMount{{Name: "go-mod", ContainerPath: "/home/user/go/pkg/mod"}})
		b := cacheSpecKey([]CacheMount{{Name: "go-mod", ContainerPath: "/home/user/go/pkg/mod", ReadOnly: true}})
		if a == b {
			t.Error("read-only and writable caches with same name/path should produce different keys")
		}
	})
}

func TestActiveCacheSpecLabel(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		active := []activeCM{
			{cm: CacheMount{Name: "npm", Description: "Node", HostPath: "~/npm", ContainerPath: "/home/user/.npm", ReadOnly: true}, hostPath: "/home/me/.npm"},
			{cm: CacheMount{Name: "go-mod", HostPath: "~/go/pkg/mod", ContainerPath: "/home/user/go/pkg/mod", Shallow: true}, hostPath: "/home/me/go/pkg/mod"},
		}
		got := activeCacheSpecLabel(active)
		if got == "" {
			t.Fatal("activeCacheSpecLabel returned empty")
		}
		data, err := base64.StdEncoding.DecodeString(got)
		if err != nil {
			t.Fatal(err)
		}
		var mounts []cacheSpecLabelMount
		if err := json.Unmarshal(data, &mounts); err != nil {
			t.Fatal(err)
		}
		if len(mounts) != 2 {
			t.Fatalf("len = %d, want 2", len(mounts))
		}
		if mounts[0].Name != "go-mod" || mounts[0].HostPath != "/home/me/go/pkg/mod" || !mounts[0].Shallow {
			t.Errorf("mounts[0] = %+v", mounts[0])
		}
		if mounts[1].Name != "npm" || mounts[1].Description != "Node" || mounts[1].HostPath != "/home/me/.npm" || !mounts[1].ReadOnly {
			t.Errorf("mounts[1] = %+v", mounts[1])
		}
	})
	t.Run("empty", func(t *testing.T) {
		t.Parallel()
		if got := activeCacheSpecLabel(nil); got != "" {
			t.Errorf("activeCacheSpecLabel(nil) = %q, want empty", got)
		}
	})
}

func TestActiveCacheKey(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		cacheDir := filepath.Join(home, ".android")
		if err := os.MkdirAll(cacheDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cacheDir, "adbkey"), []byte("key"), 0o600); err != nil {
			t.Fatal(err)
		}
		caches := []CacheMount{{
			Name:          "android-keys",
			HostPath:      "~/.android",
			ContainerPath: "/home/user/.android",
			Shallow:       true,
		}}

		got := activeCacheKey(caches, home)
		resolved := caches[0]
		resolved.HostPath = filepath.ToSlash(cacheDir)
		if want := cacheSpecKey([]CacheMount{resolved}); got != want {
			t.Fatalf("activeCacheKey = %q; want %q", got, want)
		}
	})

	t.Run("error", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		cacheDir := filepath.Join(home, ".android")
		if err := os.MkdirAll(filepath.Join(cacheDir, "avd"), 0o750); err != nil {
			t.Fatal(err)
		}
		caches := []CacheMount{{
			Name:          "android-keys",
			HostPath:      "~/.android",
			ContainerPath: "/home/user/.android",
			Shallow:       true,
		}}

		if got := activeCacheKey(caches, home); got != "" {
			t.Fatalf("activeCacheKey = %q; want empty for shallow cache with no top-level files", got)
		}
	})
}

func TestValidateCacheMounts(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		if err := validateCacheMounts([]CacheMount{
			{Name: "go-mod", HostPath: "~/go/pkg/mod", ContainerPath: "~/go/pkg/mod"},
			{Name: "custom-mount-0", HostPath: "/var/cache/custom", ContainerPath: "/cache/custom"},
			{Name: "a1", HostPath: "~", ContainerPath: "~"},
		}); err != nil {
			t.Fatalf("validateCacheMounts: %v", err)
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{"", "Custom", "custom_mount", "custom.mount", "custom:~/.cache/caic", "-custom"} {
			err := validateCacheMounts([]CacheMount{{Name: name}})
			if err == nil {
				t.Fatalf("validateCacheMounts(%q): want error", name)
			}
			if !strings.Contains(err.Error(), "cache mount name") {
				t.Errorf("error = %q, want cache mount name detail", err.Error())
			}
		}
	})
}

func TestResolveCaches(t *testing.T) {
	t.Parallel()
	t.Run("invalid_mapping_error", func(t *testing.T) {
		t.Parallel()
		_, _, _, err := resolveCaches([]CacheMount{{Name: "bad", HostPath: "cache", ContainerPath: "/cache"}}, "/home/user", nil)
		if err == nil || !strings.Contains(err.Error(), "host path must be absolute or home-relative") {
			t.Fatalf("resolveCaches() error = %v, want invalid host path", err)
		}
	})
	t.Run("existing_cache_resolved", func(t *testing.T) {
		t.Parallel()
		cacheDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(cacheDir, "file.txt"), []byte("data"), 0o644); err != nil { //nolint:gosec // test data
			t.Fatal(err)
		}

		caches := []CacheMount{{
			Name:          "mycache",
			HostPath:      cacheDir,
			ContainerPath: "/home/user/.cache/myapp",
		}}
		active, dirs, activeKey, err := resolveCaches(caches, "/home/user", nil)
		if err != nil {
			t.Fatal(err)
		}

		if len(active) != 1 || active[0].cm.Name != "mycache" {
			t.Errorf("active = %v, want 1 entry for mycache", active)
		}
		if activeKey == "" {
			t.Error("activeKey should be non-empty when cache dir exists")
		}
		// Should include the cache container path and its intermediary.
		if !slices.Contains(dirs, "/home/user/.cache/myapp") {
			t.Errorf("dirs = %v, want to contain /home/user/.cache/myapp", dirs)
		}
	})

	t.Run("container_path_tilde_resolved", func(t *testing.T) {
		t.Parallel()
		cacheDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(cacheDir, "file.txt"), []byte("data"), 0o644); err != nil { //nolint:gosec // test data
			t.Fatal(err)
		}
		caches := []CacheMount{{
			Name:          "mycache",
			HostPath:      cacheDir,
			ContainerPath: "~/.cache/myapp",
		}}
		active, dirs, activeKey, err := resolveCaches(caches, "/home/user", nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(active) != 1 || active[0].cm.ContainerPath != "/home/user/.cache/myapp" {
			t.Errorf("active = %v, want resolved container path", active)
		}
		if activeKey == "" {
			t.Error("activeKey should be non-empty when cache dir exists")
		}
		if !slices.Contains(dirs, "/home/user/.cache/myapp") {
			t.Errorf("dirs = %v, want to contain /home/user/.cache/myapp", dirs)
		}
	})

	t.Run("missing_cache_skipped", func(t *testing.T) {
		t.Parallel()
		caches := []CacheMount{{
			Name:          "missing",
			HostPath:      "/nonexistent/path/that/does/not/exist",
			ContainerPath: "/home/user/.cache/missing",
		}}
		active, _, activeKey, err := resolveCaches(caches, "/home/user", nil)
		if err != nil {
			t.Fatal(err)
		}

		if len(active) != 0 {
			t.Errorf("active = %v, want empty", active)
		}
		if activeKey != "" {
			t.Errorf("activeKey = %q, want \"\" for missing cache", activeKey)
		}
	})

	t.Run("mount_paths_included", func(t *testing.T) {
		t.Parallel()
		mountPaths := []string{"/home/user/.amp", "/home/user/.local/share/amp"}
		_, dirs, activeKey, err := resolveCaches(nil, "/home/user", mountPaths)
		if err != nil {
			t.Fatal(err)
		}

		if activeKey != "" {
			t.Errorf("activeKey = %q, want \"\" when no caches", activeKey)
		}
		for _, want := range mountPaths {
			if !slices.Contains(dirs, want) {
				t.Errorf("dirs = %v, want to contain %s", dirs, want)
			}
		}
		for _, want := range []string{"/home/user/.local", "/home/user/.local/share"} {
			if !slices.Contains(dirs, want) {
				t.Errorf("dirs = %v, want to contain parent %s", dirs, want)
			}
		}
	})

	t.Run("no_caches_no_mount_paths", func(t *testing.T) {
		t.Parallel()
		active, dirs, activeKey, err := resolveCaches(nil, "/home/user", nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(active) != 0 {
			t.Errorf("active = %v, want empty", active)
		}
		if len(dirs) != 0 {
			t.Errorf("dirs = %v, want empty", dirs)
		}
		if activeKey != "" {
			t.Errorf("activeKey = %q, want \"\"", activeKey)
		}
	})

	t.Run("shallow_copies_only_files", func(t *testing.T) {
		t.Parallel()
		cacheDir := t.TempDir()
		// Create top-level files and a subdirectory with a file.
		if err := os.WriteFile(filepath.Join(cacheDir, "debug.keystore"), []byte("ks"), 0o644); err != nil { //nolint:gosec // test data
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cacheDir, "adbkey"), []byte("key"), 0o644); err != nil { //nolint:gosec // test data
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(cacheDir, "avd", "Pixel_8"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cacheDir, "avd", "Pixel_8", "config.ini"), []byte("big"), 0o644); err != nil { //nolint:gosec // test data
			t.Fatal(err)
		}

		caches := []CacheMount{{
			Name:          "android-keys",
			HostPath:      cacheDir,
			ContainerPath: "/home/user/.android",
			Shallow:       true,
		}}
		active, _, activeKey, err := resolveCaches(caches, "/home/user", nil)
		if err != nil {
			t.Fatal(err)
		}

		if len(active) != 1 {
			t.Fatalf("active = %d, want 1", len(active))
		}
		if activeKey == "" {
			t.Error("activeKey should be non-empty")
		}
		// Only top-level files, not subdirectory contents.
		got := active[0].files
		if len(got) != 2 {
			t.Fatalf("files = %v, want 2 entries", got)
		}
		for _, want := range []string{"adbkey", "debug.keystore"} {
			if !slices.Contains(got, want) {
				t.Errorf("files = %v, want to contain %s", got, want)
			}
		}
	})

	t.Run("shallow_skipped_when_no_files", func(t *testing.T) {
		t.Parallel()
		cacheDir := t.TempDir()
		// Only a subdirectory, no top-level files.
		if err := os.MkdirAll(filepath.Join(cacheDir, "avd"), 0o750); err != nil {
			t.Fatal(err)
		}

		caches := []CacheMount{{
			Name:          "android-keys",
			HostPath:      cacheDir,
			ContainerPath: "/home/user/.android",
			Shallow:       true,
		}}
		active, _, _, err := resolveCaches(caches, "/home/user", nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(active) != 0 {
			t.Errorf("active = %d, want 0 (no top-level files)", len(active))
		}
	})

	t.Run("activeKey_differs_from_requested_when_dir_missing", func(t *testing.T) {
		t.Parallel()
		requested := []CacheMount{{
			Name:          "missing",
			HostPath:      "/nonexistent/path",
			ContainerPath: "/home/user/.cache/missing",
		}}
		_, _, activeKey, err := resolveCaches(requested, "/home/user", nil)
		if err != nil {
			t.Fatal(err)
		}
		requestedKey := cacheSpecKey(requested)
		if activeKey == requestedKey {
			t.Errorf("activeKey %q should differ from requestedKey %q when host dir is missing", activeKey, requestedKey)
		}
	})

	t.Run("activeKey_uses_resolved_host_path", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		hostPath := filepath.Join(home, ".cache", "tool")
		if err := os.MkdirAll(hostPath, 0o750); err != nil {
			t.Fatal(err)
		}
		caches := []CacheMount{{
			Name:          "tool",
			HostPath:      "~/.cache/tool",
			ContainerPath: "/home/user/.cache/tool",
		}}

		_, _, activeKey, err := resolveCaches(caches, home, nil)
		if err != nil {
			t.Fatal(err)
		}
		resolved := caches[0]
		resolved.HostPath = filepath.ToSlash(hostPath)
		if want := cacheSpecKey([]CacheMount{resolved}); activeKey != want {
			t.Errorf("activeKey = %q, want %q", activeKey, want)
		}
		if unresolved := cacheSpecKey(caches); activeKey == unresolved {
			t.Errorf("activeKey %q should use resolved host path, not unresolved key %q", activeKey, unresolved)
		}
	})
}

func TestGenerateDockerfile(t *testing.T) {
	t.Parallel()
	t.Run("agent_layer_precedes_per_launch_content", func(t *testing.T) {
		t.Parallel()
		// Builders reuse the agent install only while every instruction up to it
		// is identical, so per-launch inputs must not reach that prefix.
		const install = "RUN /usr/local/bin/md-run-user-setup\n"
		active := []activeCM{{cm: CacheMount{Name: "npm", ContainerPath: "/home/user/.npm"}}}
		got := generateDockerfile("mybase:latest", active, []string{"/home/user/.local/share"}, testUser, "dig", "ctx", "ckey", "mdig")
		other := generateDockerfile("mybase:latest", nil, nil, testUser, "", "", "", "")
		i := strings.Index(got, install)
		if i < 0 {
			t.Fatalf("missing agent install in:\n%s", got)
		}
		prefix := got[:i+len(install)]
		if !strings.HasPrefix(other, prefix) {
			t.Errorf("agent install prefix depends on per-launch inputs:\n%s\nvs:\n%s", got, other)
		}
		copyRoot := strings.Index(prefix, "COPY --chown=root:root --chmod=755 root/ /root/\n")
		copyUsr := strings.Index(prefix, "COPY --chown=root:root --chmod=755 usr/ /usr/\n")
		check := strings.Index(prefix, "RUN /root/setup/check.sh\n")
		if copyRoot < 0 || copyUsr < 0 || check <= copyRoot || check <= copyUsr {
			t.Errorf("agent install must follow the seed and the contract check:\n%s", prefix)
		}
		if strings.Contains(got, "USER user\n") {
			t.Errorf("user setup must not change the Dockerfile user:\n%s", got)
		}
		rest := got[len(prefix):]
		for _, want := range []string{
			"COPY --chown=root:root ssh_host_ed25519_key ssh_host_ed25519_key.pub authorized_keys /etc/ssh/\n",
			"chown 1001:1001 /home/user/.ssh /home/user/.ssh/authorized_keys",
			"COPY --from=cache-npm",
			"chown 1001:1001 /home/user/.local/share",
			"LABEL md.image_type",
		} {
			if !strings.Contains(rest, want) {
				t.Errorf("%q must follow the agent install in:\n%s", want, got)
			}
		}
	})
	t.Run("identity_step", func(t *testing.T) {
		t.Parallel()
		// The account reaches md's identity before the agent install so agent
		// files are written with the final owner, after the contract check.
		got := generateDockerfile("mybase:latest", nil, nil, userIdentity{uid: 1001, gid: 1002}, "", "", "", "")
		step := strings.Index(got, "RUN /root/setup/identity.sh 1001 1002\n")
		check := strings.Index(got, "RUN /root/setup/check.sh\n")
		install := strings.Index(got, "RUN /usr/local/bin/md-run-user-setup\n")
		if step < 0 || check < 0 || step < check || step > install {
			t.Errorf("identity step must run between the contract check and the agent install:\n%s", got)
		}
	})
	t.Run("no_caches_no_dirs", func(t *testing.T) {
		t.Parallel()
		got := generateDockerfile("mybase:latest", nil, nil, testUser, "sha256:abc", "ctxsha", "", "")
		if !strings.Contains(got, "FROM mybase:latest\n") {
			t.Error("missing FROM line")
		}
		if !strings.Contains(got, "COPY --chown=root:root ssh_host_ed25519_key") {
			t.Error("missing SSH key COPY")
		}
		if !strings.Contains(got, "COPY --chown=root:root --chmod=755 root/ /root/") {
			t.Error("missing specialized root COPY")
		}
		if !strings.Contains(got, `LABEL md.base_digest="sha256:abc"`) {
			t.Errorf("missing base_digest label in:\n%s", got)
		}
		if strings.Contains(got, "mkdir") {
			t.Error("should not contain mkdir when dirs is empty")
		}
		if !strings.Contains(got, `CMD ["/root/start.sh"]`) {
			t.Error("missing CMD")
		}
	})

	t.Run("owns_startup_metadata", func(t *testing.T) {
		t.Parallel()
		got := generateDockerfile("mybase:latest", nil, nil, testUser, "", "", "", "")
		// The base image's USER must not run the layers below it, and its
		// ENTRYPOINT must not run instead of the md entrypoint.
		if !strings.Contains(got, "USER root\n") {
			t.Errorf("missing USER root in:\n%s", got)
		}
		if firstRun := strings.Index(got, "RUN "); firstRun < 0 || strings.Index(got, "USER root") > firstRun {
			t.Errorf("USER root must precede the first RUN in:\n%s", got)
		}
		if !strings.Contains(got, "ENTRYPOINT []\n") {
			t.Errorf("missing ENTRYPOINT reset in:\n%s", got)
		}
		// The base image must satisfy the md contract or fail this build.
		if !strings.Contains(got, "command -v bash") {
			t.Errorf("missing bash check in:\n%s", got)
		}
		if !strings.Contains(got, "RUN /root/setup/check.sh\n") {
			t.Errorf("missing contract check in:\n%s", got)
		}
	})

	t.Run("recursive_cache", func(t *testing.T) {
		t.Parallel()
		active := []activeCM{{
			cm: CacheMount{Name: "go-mod", ContainerPath: "/home/user/go/pkg/mod"},
		}}
		got := generateDockerfile("base:v1", active, []string{"/home/user/go/pkg/mod"}, testUser, "", "", "cachekey", "")
		if !strings.Contains(got, `COPY --from=cache-go-mod --chown=1001:1001 [".", "/home/user/go/pkg/mod/"]`) {
			t.Errorf("missing recursive COPY in:\n%s", got)
		}
		if !strings.Contains(got, "mkdir -p /home/user/go/pkg/mod") {
			t.Errorf("missing mkdir in:\n%s", got)
		}
	})

	t.Run("readonly_recursive_cache", func(t *testing.T) {
		t.Parallel()
		active := []activeCM{{
			cm: CacheMount{Name: "go-mod", ContainerPath: "/home/user/go/pkg/mod", ReadOnly: true},
		}}
		got := generateDockerfile("base:v1", active, []string{"/home/user/go/pkg/mod"}, testUser, "", "", "cachekey", "")
		if !strings.Contains(got, `COPY --from=cache-go-mod --chown=root:root [".", "/home/user/go/pkg/mod/"]`) {
			t.Errorf("missing read-only recursive COPY in:\n%s", got)
		}
		if !strings.Contains(got, "chown -R root:root /home/user/go/pkg/mod && chmod -R a-w /home/user/go/pkg/mod") {
			t.Errorf("missing read-only permission fix in:\n%s", got)
		}
	})

	t.Run("shallow_cache", func(t *testing.T) {
		t.Parallel()
		active := []activeCM{{
			cm:    CacheMount{Name: "android-keys", ContainerPath: "/home/user/.android"},
			files: []string{"debug.keystore", "adbkey"},
		}}
		got := generateDockerfile("base:v1", active, nil, testUser, "", "", "", "")
		if !strings.Contains(got, `COPY --from=cache-android-keys --chown=1001:1001 ["debug.keystore", "/home/user/.android/"]`) {
			t.Errorf("missing shallow COPY for debug.keystore in:\n%s", got)
		}
		if !strings.Contains(got, `COPY --from=cache-android-keys --chown=1001:1001 ["adbkey", "/home/user/.android/"]`) {
			t.Errorf("missing shallow COPY for adbkey in:\n%s", got)
		}
	})

	t.Run("readonly_shallow_cache", func(t *testing.T) {
		t.Parallel()
		active := []activeCM{{
			cm:    CacheMount{Name: "android-keys", ContainerPath: "/home/user/.android", ReadOnly: true},
			files: []string{"debug.keystore"},
		}}
		got := generateDockerfile("base:v1", active, []string{"/home/user/.android"}, testUser, "", "", "", "")
		if !strings.Contains(got, `COPY --from=cache-android-keys --chown=root:root ["debug.keystore", "/home/user/.android/"]`) {
			t.Errorf("missing read-only shallow COPY in:\n%s", got)
		}
		if !strings.Contains(got, "chown -R root:root /home/user/.android && chmod -R a-w /home/user/.android") {
			t.Errorf("missing read-only permission fix in:\n%s", got)
		}
	})

	t.Run("filename_with_spaces", func(t *testing.T) {
		t.Parallel()
		active := []activeCM{{
			cm:    CacheMount{Name: "keys", ContainerPath: "/home/user/.keys"},
			files: []string{"my key.pem"},
		}}
		got := generateDockerfile("base:v1", active, nil, testUser, "", "", "", "")
		// JSON form should properly quote the filename.
		if !strings.Contains(got, `"my key.pem"`) {
			t.Errorf("filename with spaces not properly quoted in:\n%s", got)
		}
	})

	t.Run("dir_with_spaces", func(t *testing.T) {
		t.Parallel()
		dirs := []string{"/home/user/my cache"}
		got := generateDockerfile("base:v1", nil, dirs, testUser, "", "", "", "")
		if !strings.Contains(got, "'/home/user/my cache'") {
			t.Errorf("dir with spaces not shell-quoted in:\n%s", got)
		}
	})

	t.Run("labels_set", func(t *testing.T) {
		t.Parallel()
		got := generateDockerfile("img", nil, nil, testUser, "dig", "ctx", "ckey", "mdig")
		for _, want := range []string{
			`LABEL md.image_type="specialized"`,
			`LABEL md.base_digest="dig"`,
			`LABEL md.context_sha="ctx"`,
			`LABEL md.cache_key="ckey"`,
			`LABEL md.cache_spec=""`,
			`LABEL md.base_manifest_digest="mdig"`,
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in:\n%s", want, got)
			}
		}
	})
}

func TestStageStartupScripts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := stageStartupScripts(dir); err != nil {
		t.Fatal(err)
	}
	var scripts int
	err := fs.WalkDir(rscFS, specializedBuildContextPrefix, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == specializedBuildContextPrefix {
			return err
		}
		if !d.IsDir() {
			scripts++
		}
		rel := strings.TrimPrefix(path, specializedBuildContextPrefix+"/")
		info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			t.Errorf("staged %s: %v", rel, err)
			return nil
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
			t.Errorf("staged %s mode = %v, want 0755", rel, info.Mode().Perm())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scripts == 0 {
		t.Fatal("no embedded specialized scripts")
	}
}

func TestIsExecutable(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("source file executable bits are unavailable on Windows")
	}
	var scripts int
	err := fs.WalkDir(rscFS, "rsc", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || (!strings.HasSuffix(path, ".sh") && !strings.Contains(path, "/bin/") && !strings.HasSuffix(path, "/xstartup")) {
			return err
		}
		scripts++
		data, err := rscFS.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := os.Stat(filepath.FromSlash(path))
		if err != nil {
			return err
		}
		if got, want := isExecutable(data), info.Mode().Perm()&0o111 != 0; got != want {
			t.Errorf("%s: staged executable = %t, source executable = %t", path, got, want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scripts == 0 {
		t.Fatal("no embedded commands")
	}
}

func TestConvertGitURLToHTTPS(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"https", "https://github.com/user/repo.git", "https://github.com/user/repo.git"},
		{"https_credentials", "https://token:secret@github.com/user/repo.git", "https://github.com/user/repo.git"},
		{"http_credentials", "http://token@example.com/repo.git", "http://example.com/repo.git"},
		{"git_at", "git@github.com:user/repo.git", "https://github.com/user/repo.git"},
		{"ssh_git", "ssh://git@github.com/user/repo.git", "https://github.com/user/repo.git"},
		{"git_proto", "git://github.com/user/repo.git", "https://github.com/user/repo.git"},
		{"unknown", "unknown://foo", "unknown://foo"},
		{"local_path", "/tmp/repo.git", "/tmp/repo.git"},
		{"local_path_space", "/tmp/my repo#1", "/tmp/my repo#1"},
		{"scp_like", "alice@example.com:repo.git", "alice@example.com:repo.git"},
		{"windows_path", `C:\Users\me\repo`, `C:\Users\me\repo`},
		{"invalid_url", "https://%zz", ""},
		{"whitespace", "  git@github.com:user/repo.git  ", "https://github.com/user/repo.git"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := convertGitURLToHTTPS(tt.in); got != tt.want {
				t.Errorf("convertGitURLToHTTPS(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
