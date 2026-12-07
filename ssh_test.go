// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Tests for ssh.go

package md

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/caic-xyz/md/internal/logtest"
)

func TestWriteSSHConfig(t *testing.T) {
	t.Parallel()
	configDir := t.TempDir()
	identityFile := filepath.Join(configDir, "id_ed25519")
	knownHostsFile := filepath.Join(configDir, "known_hosts")
	if err := writeSSHConfig(configDir, "md-test", 2222, identityFile, knownHostsFile, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(configDir, "md-test.conf")) //nolint:gosec // path is under t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	want := "Host md-test\n" +
		"  HostName 127.0.0.1\n" +
		"  Port 2222\n" +
		"  User user\n" +
		"  IdentityFile " + filepath.ToSlash(identityFile) + "\n" +
		"  IdentitiesOnly yes\n" +
		"  BatchMode yes\n" +
		"  UserKnownHostsFile " + filepath.ToSlash(knownHostsFile) + "\n" +
		"  StrictHostKeyChecking yes\n" +
		"  AddressFamily inet\n" +
		"  GSSAPIAuthentication no\n" +
		"  ConnectTimeout 5\n" +
		"  # Disable keepalives on loopback so host swap stalls do not tear down\n" +
		"  # sessions or ControlMaster sockets.\n" +
		"  ServerAliveInterval 0\n" +
		"  PreferredAuthentications publickey\n" +
		"  HostKeyAlgorithms ssh-ed25519\n" +
		"  PubkeyAcceptedAlgorithms ssh-ed25519\n" +
		"  KexAlgorithms curve25519-sha256,curve25519-sha256@libssh.org\n" +
		"  Ciphers aes128-gcm@openssh.com,chacha20-poly1305@openssh.com\n" +
		"  Compression no\n" +
		"  RekeyLimit 16G\n"
	if string(data) != want {
		t.Fatalf("config = %q, want %q", data, want)
	}
}

func TestWriteSSHConfigControlMaster(t *testing.T) {
	t.Parallel()
	configDir := t.TempDir()
	if err := writeSSHConfig(configDir, "md-test", 2222, "identity", "known-hosts", true); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(configDir, "md-test.conf")) //nolint:gosec // path is under t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"  BatchMode yes\n",
		"  ControlMaster auto\n",
		"  ControlPersist 5s\n",
	} {
		if !strings.Contains(string(data), line) {
			t.Errorf("config is missing %q", line)
		}
	}
	var controlPath string
	for line := range strings.SplitSeq(string(data), "\n") {
		if after, ok := strings.CutPrefix(line, "  ControlPath "); ok {
			controlPath = after
			break
		}
	}
	if !strings.HasSuffix(controlPath, "/md-md-test.sock") {
		t.Fatalf("ControlPath = %q, want suffix %q", controlPath, "/md-md-test.sock")
	}
}

func TestControlSocketPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ControlMaster is not supported on Windows")
	}
	const (
		macosSunPathLimit  = 104
		opensshTempSuffix  = 17
		maxUsableSocketLen = macosSunPathLimit - 1 - opensshTempSuffix
	)
	checkLimit := func(t *testing.T, p string) {
		if len(p) > maxUsableSocketLen {
			t.Fatalf("controlSocketPath len = %d (%q), exceeds %d (104 - 1 - 17)", len(p), p, maxUsableSocketLen)
		}
		if strings.Contains(p, `\`) {
			t.Fatalf("controlSocketPath %q contains backslash", p)
		}
	}

	uidDir := fmt.Sprintf("md-%d", os.Getuid())
	t.Run("macos_tmpdir_long_container_name", func(t *testing.T) {
		// macOS per-user TMPDIR (~49 chars) plus /md-<uid> stays in TMPDIR via hashed name.
		dir := "/var/folders/xx/xxxxxxxxxxxxxxxxxxxxxxxxxxxxxx/T"
		t.Setenv("TMPDIR", dir)
		p := controlSocketPath("md-" + strings.Repeat("a", 50))
		checkLimit(t, p)
		wantPrefix := dir + "/" + uidDir + "/md-"
		if !strings.HasPrefix(p, wantPrefix) || !strings.HasSuffix(p, ".sock") {
			t.Fatalf("controlSocketPath = %q, want prefix %q and suffix %q", p, wantPrefix, ".sock")
		}
	})

	t.Run("long_tmpdir", func(t *testing.T) {
		t.Setenv("TMPDIR", "/var/folders/xx/"+strings.Repeat("a", 70)+"/T")
		p := controlSocketPath("md-my-project-12345678")
		checkLimit(t, p)
		wantPrefix := "/tmp/" + uidDir + "/md-"
		if !strings.HasPrefix(p, wantPrefix) || !strings.HasSuffix(p, ".sock") {
			t.Fatalf("controlSocketPath with long TMPDIR = %q, want prefix %q", p, wantPrefix)
		}
	})

	t.Run("relative_tmpdir", func(t *testing.T) {
		t.Setenv("TMPDIR", "rel")
		p := controlSocketPath("md-test")
		checkLimit(t, p)
		want := "/tmp/" + uidDir + "/md-md-test.sock"
		if p != want {
			t.Fatalf("controlSocketPath with relative TMPDIR = %q, want %q", p, want)
		}
	})

	t.Run("long_container_name", func(t *testing.T) {
		t.Setenv("TMPDIR", "/tmp")
		longA := "md-" + strings.Repeat("x", 90) + "-a"
		longB := "md-" + strings.Repeat("x", 90) + "-b"
		pA := controlSocketPath(longA)
		pB := controlSocketPath(longB)
		checkLimit(t, pA)
		checkLimit(t, pB)
		if pA != controlSocketPath(longA) {
			t.Fatalf("controlSocketPath is not deterministic for %q", longA)
		}
		if pA == pB {
			t.Fatalf("distinct long container names collided at %q", pA)
		}
	})

	t.Run("long_tmpdir_and_container_name", func(t *testing.T) {
		t.Setenv("TMPDIR", "/var/folders/xx/"+strings.Repeat("b", 70)+"/T")
		longName := "md-" + strings.Repeat("y", 90)
		p := controlSocketPath(longName)
		checkLimit(t, p)
		wantPrefix := "/tmp/" + uidDir + "/md-"
		if !strings.HasPrefix(p, wantPrefix) || !strings.HasSuffix(p, ".sock") {
			t.Fatalf("controlSocketPath = %q, want prefix %q", p, wantPrefix)
		}
	})
}

func TestCleanupControlSocketRemovesStaleSocket(t *testing.T) {
	t.Parallel()
	f, err := os.CreateTemp(t.TempDir(), "md-cleanup-test-*")
	if err != nil {
		t.Fatal(err)
	}
	containerName := strings.TrimPrefix(filepath.Base(f.Name()), "md-")
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.Name()); err != nil {
		t.Fatal(err)
	}
	sock := controlSocketPath(containerName)
	if err := ensureControlSocketDir(filepath.Dir(sock)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(sock); err != nil && !os.IsNotExist(err) {
			t.Error(err)
		}
	})
	client := &Client{Logger: logtest.New(t)}
	if err := cleanupControlSocket(t.Context(), client, containerName); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("stale control socket still exists: %v", err)
	}
}

func TestEnsureSSHConfigInclude(t *testing.T) {
	t.Parallel()
	t.Run("writes_relative_include", func(t *testing.T) {
		t.Parallel()
		sshDir := filepath.Join(t.TempDir(), ".ssh")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := ensureSSHConfigInclude(io.Discard, sshDir); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(sshDir, "config")) //nolint:gosec // path is under t.TempDir.
		if err != nil {
			t.Fatal(err)
		}
		want := "Include config.d/*.conf"
		if !strings.Contains(string(data), want) {
			t.Fatalf("config = %q, want containing %q", data, want)
		}
	})

	t.Run("accepts_relative_include", func(t *testing.T) {
		t.Parallel()
		sshDir := filepath.Join(t.TempDir(), ".ssh")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		configPath := filepath.Join(sshDir, "config")
		if err := os.WriteFile(configPath, []byte("Include config.d/*.conf\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ensureSSHConfigInclude(io.Discard, sshDir); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(configPath) //nolint:gosec // path is under t.TempDir.
		if err != nil {
			t.Fatal(err)
		}
		want := "Include config.d/*.conf"
		if string(data) != want+"\n" {
			t.Fatalf("config = %q, want %q", data, want+"\n")
		}
	})

	t.Run("accepts_absolute_include", func(t *testing.T) {
		t.Parallel()
		sshDir := filepath.Join(t.TempDir(), ".ssh")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		absoluteInclude := "Include " + filepath.ToSlash(filepath.Join(sshDir, "config.d", "*.conf"))
		configPath := filepath.Join(sshDir, "config")
		if err := os.WriteFile(configPath, []byte(absoluteInclude+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ensureSSHConfigInclude(io.Discard, sshDir); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(configPath) //nolint:gosec // path is under t.TempDir.
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != absoluteInclude+"\n" {
			t.Fatalf("config = %q, want %q", data, absoluteInclude+"\n")
		}
	})
}
