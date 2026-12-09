// Copyright 2025 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Tests for client.go

package md

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/caic-xyz/md/containers"
	"github.com/caic-xyz/md/internal/logtest"
)

const (
	fakeRuntimeEnv          = "MD_TEST_FAKE_RUNTIME"
	fakeRuntimeErrorEnv     = "MD_TEST_FAKE_RUNTIME_ERROR"
	fakeRuntimeInfoEnv      = "MD_TEST_FAKE_RUNTIME_INFO"
	fakeRuntimeStateEnv     = "MD_TEST_FAKE_RUNTIME_STATE"
	fakeRuntimeLocalBaseEnv = "MD_TEST_FAKE_RUNTIME_LOCAL_BASE"
	fakeRuntimeLogEnv       = "MD_TEST_FAKE_RUNTIME_LOG"
	fakeGitDiffFailureEnv   = "MD_TEST_FAKE_GIT_DIFF_FAILURE"
	fakeGitExecutableEnv    = "MD_TEST_FAKE_GIT_EXECUTABLE"
	fakeGitMarkerEnv        = "MD_TEST_FAKE_GIT_MARKER"
	fakeGitVanishPathEnv    = "MD_TEST_FAKE_GIT_VANISH_PATH"
	fakeSSHEnv              = "MD_TEST_FAKE_SSH"
	fakeSSHFailureMatchEnv  = "MD_TEST_FAKE_SSH_FAILURE_MATCH"
	fakeSSHFailureStatusEnv = "MD_TEST_FAKE_SSH_FAILURE_STATUS"
	fakeSSHFailureTextEnv   = "MD_TEST_FAKE_SSH_FAILURE_TEXT"
	fakeSSHLogEnv           = "MD_TEST_FAKE_SSH_LOG"
	fakeSSHSrcEnv           = "MD_TEST_FAKE_SSH_SRC"
	realSSHEnv              = "MD_TEST_REAL_SSH"
)

var (
	testExecutablePath   string
	sharedFakeDockerPath string
)

func testRuntime(t testing.TB, name string, logger *slog.Logger, env []string) containers.Runtime {
	if name == "docker" || name == "podman" {
		path := filepath.Join(t.TempDir(), name+filepath.Ext(sharedFakeDockerPath))
		if err := linkOrCopyExecutable(testExecutablePath, path); err != nil {
			t.Fatal(err)
		}
		name = path
		env = append(slices.Clone(env), fakeRuntimeEnv+"=1", fakeRuntimeLogEnv+"="+filepath.Join(t.TempDir(), "runtime.log"))
	}
	if base := strings.TrimSuffix(filepath.Base(name), ".exe"); base != "docker" && base != "podman" {
		src, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if src == testExecutablePath && sharedFakeDockerPath != "" {
			name = sharedFakeDockerPath
		} else {
			name = filepath.Join(t.TempDir(), "docker")
			if runtime.GOOS == "windows" {
				name += ".exe"
			}
			if err := linkOrCopyExecutable(src, name); err != nil {
				t.Fatal(err)
			}
		}
	}
	kind := containers.RuntimeName(strings.TrimSuffix(filepath.Base(name), ".exe"))
	env = append(slices.Clone(env), "DOCKER_BUILDKIT=1")
	runtimes, err := containers.Discover(t.Context(), logger, containers.DiscoverOptions{
		Name: kind, Executable: name, Env: env,
	})
	if err != nil {
		t.Fatal(err)
	}
	return runtimes[0]
}

func testRunningRuntime(t testing.TB, logger *slog.Logger) containers.Runtime {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := []string{
		fakeRuntimeEnv + "=1",
		fakeRuntimeLogEnv + "=" + filepath.Join(t.TempDir(), "runtime.log"),
		fakeRuntimeStateEnv + "=running",
	}
	return testRuntime(t, executable, logger, env)
}

func testClient(t testing.TB) *Client {
	logger := logtest.New(t)
	return &Client{Logger: logger, Runtime: testRuntime(t, "docker", logger, nil)}
}

func TestMain(m *testing.M) {
	if os.Getenv(fakeGitDiffFailureEnv) == "1" && isFakeGitExecutable(os.Args[0]) {
		os.Exit(runFakeGit(os.Args[1:]))
	}
	if isFakeSSHExecutable(os.Args[0]) {
		if os.Getenv(fakeSSHEnv) == "1" {
			os.Exit(runFakeSSH(os.Args[1:]))
		}
		os.Exit(runRealSSH(os.Args[1:]))
	}
	if os.Getenv(fakeRuntimeEnv) == "1" {
		os.Exit(runFakeRuntime(os.Args[1:], os.Getenv(fakeRuntimeLogEnv), os.Getenv(fakeRuntimeLocalBaseEnv) == "1", os.Getenv(fakeRuntimeStateEnv), os.Getenv(fakeRuntimeErrorEnv)))
	}

	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	testExecutablePath = exe

	dir, err := os.MkdirTemp("", "md-test-env-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	config := filepath.Join(dir, "config")
	if err := os.WriteFile(config, nil, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	exeSuffix := ""
	if runtime.GOOS == "windows" {
		exeSuffix = ".exe"
	}
	sshBinDir := filepath.Join(dir, "ssh-bin")
	runtimeBinDir := filepath.Join(dir, "runtime-bin")
	for _, sub := range []string{sshBinDir, runtimeBinDir} {
		if err := os.MkdirAll(sub, 0o750); err != nil {
			_ = os.RemoveAll(dir)
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	if err := linkOrCopyExecutable(exe, filepath.Join(sshBinDir, "ssh"+exeSuffix)); err != nil {
		_ = os.RemoveAll(dir)
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	sharedFakeDockerPath = filepath.Join(runtimeBinDir, "docker"+exeSuffix)
	if err := linkOrCopyExecutable(exe, sharedFakeDockerPath); err != nil {
		_ = os.RemoveAll(dir)
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	realSSH, _ := exec.LookPath("ssh")
	for _, entry := range [][2]string{
		{"GIT_CONFIG_COUNT", "0"},
		{"GIT_CONFIG_GLOBAL", config},
		{"GIT_CONFIG_NOSYSTEM", "1"},
		{realSSHEnv, realSSH},
		{"PATH", sshBinDir + string(os.PathListSeparator) + os.Getenv("PATH")},
	} {
		if err := os.Setenv(entry[0], entry[1]); err != nil {
			_ = os.RemoveAll(dir)
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	exitCode := m.Run()
	if err := removeAllWithRetry(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if exitCode == 0 {
			exitCode = 1
		}
	}
	os.Exit(exitCode)
}

func isFakeGitExecutable(name string) bool {
	base := filepath.Base(name)
	return strings.EqualFold(base, "git") || strings.EqualFold(base, "git.exe")
}

func isFakeSSHExecutable(name string) bool {
	base := filepath.Base(name)
	return strings.EqualFold(base, "ssh") || strings.EqualFold(base, "ssh.exe")
}

func runRealSSH(args []string) int {
	realSSH := os.Getenv(realSSHEnv)
	if realSSH == "" {
		_, _ = fmt.Fprintln(os.Stderr, "ssh executable not found")
		return 127
	}
	cmd := exec.CommandContext(context.Background(), realSSH, args...) //nolint:gosec // real ssh path captured by TestMain before prepending fake bin dir.
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return exitErr.ExitCode()
		}
		_, _ = fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func TestNew(t *testing.T) {
	bin := t.TempDir()
	suffix := filepath.Ext(sharedFakeDockerPath)
	for _, name := range []string{"docker", "podman"} {
		if err := linkOrCopyExecutable(testExecutablePath, filepath.Join(bin, name+suffix)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	t.Setenv(fakeRuntimeEnv, "1")
	home := t.TempDir()
	t.Setenv(fakeRuntimeLogEnv, filepath.Join(home, "runtime.log"))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Run("valid", func(t *testing.T) {
		for _, tc := range []struct{ name, buildkit, want string }{
			{"docker_first", "", "docker"},
			{"podman_fallback", "0", "podman"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("DOCKER_BUILDKIT", tc.buildkit)
				c, err := New(t.Context(), logtest.New(t), nil, io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				if got := c.Runtime.Name(); got != tc.want {
					t.Fatalf("discovered %q, want %q", got, tc.want)
				}
			})
		}
	})
	t.Run("error", func(t *testing.T) {
		//nolint:paralleltest // Parent calls t.Setenv.
		t.Run("nil_logger", func(t *testing.T) {
			if _, err := New(t.Context(), nil, nil, io.Discard); err == nil {
				t.Fatal("expected error for nil logger")
			}
		})
		t.Run("canceled_discovery", func(t *testing.T) {
			t.Setenv("DOCKER_BUILDKIT", "")
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := New(ctx, logtest.New(t), nil, io.Discard); !errors.Is(err, context.Canceled) {
				t.Fatalf("New error = %v, want context.Canceled", err)
			}
		})
	})
}

func TestSanitizeDockerName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"simple", "simple", "simple"},
		{"slash", "with/slash", "with-slash"},
		{"at", "with@at", "with-at"},
		{"feature_branch", "feature/my-branch", "feature-my-branch"},
		{"double_slash", "a//b", "a-b"},
		{"only_dashes", "---", "unnamed"},
		{"empty", "", "unnamed"},
		{"bang", "hello world!", "helloworld"},
		{"leading_dot", ".leading", "leading"},
		{"trailing_dot", "trailing.", "trailing"},
		{"collapse", "a--b..c__d", "a-b-c-d"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := sanitizeDockerName(tt.in); got != tt.want {
				t.Errorf("sanitizeDockerName(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestContainerName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		repo, branch string
		want         string
	}{
		{"simple", "myrepo", "main", "md-myrepo-main"},
		{"slashes", "my/repo", "feature/branch", "md-my-repo-feature-branch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := containerName(tt.repo, tt.branch); got != tt.want {
				t.Errorf("containerName(%q, %q) = %q, want %q", tt.repo, tt.branch, got, tt.want)
			}
		})
	}
}

func TestHarnessMounts(t *testing.T) {
	t.Parallel()
	if len(HarnessMounts) == 0 {
		t.Fatal("HarnessMounts must not be empty")
	}
	for harness, paths := range HarnessMounts {
		if paths.Description == "" {
			t.Errorf("HarnessMounts[%q]: Description is empty", harness)
		}
	}
}

func TestAgentContainerPaths(t *testing.T) {
	t.Parallel()
	paths := agentContainerPaths()
	for _, want := range []string{"/home/user/src", "/home/user/.agents", "/home/user/.dsh"} {
		if !slices.Contains(paths, want) {
			t.Errorf("agentContainerPaths() = %v, want %s", paths, want)
		}
	}
}

func TestWellKnownCaches(t *testing.T) {
	t.Parallel()
	if len(WellKnownCaches) == 0 {
		t.Fatal("WellKnownCaches must not be empty")
	}
	for name, mounts := range WellKnownCaches {
		if len(mounts) == 0 {
			t.Errorf("WellKnownCaches[%q] is empty", name)
		}
		for _, m := range mounts {
			if m.Name == "" {
				t.Errorf("WellKnownCaches[%q]: CacheMount.Name is empty", name)
			}
			if !strings.HasPrefix(m.HostPath, "~/") {
				t.Errorf("WellKnownCaches[%q] %q: HostPath should start with ~/; got %q", name, m.Name, m.HostPath)
			}
			if !strings.HasPrefix(m.ContainerPath, "/home/user/") {
				t.Errorf("WellKnownCaches[%q] %q: ContainerPath should start with /home/user/; got %q", name, m.Name, m.ContainerPath)
			}
		}
		if mounts[0].Description == "" {
			t.Errorf("WellKnownCaches[%q]: first CacheMount.Description is empty", name)
		}
	}
}

func TestClient(t *testing.T) {
	t.Parallel()
	t.Run("Logger", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(io.MultiWriter(&buf, t.Output()), logtest.Options()))
		c := &Client{Logger: logger, Runtime: testRuntime(t, "docker", logger, nil)}
		c.Logger.Log(t.Context(), slog.LevelDebug, "client")
		ct, err := c.Container()
		if err != nil {
			t.Fatal(err)
		}
		ct.Logger.Log(t.Context(), slog.LevelDebug, "container")

		got := buf.String()
		for _, want := range []string{`msg=client`, `msg=container`, `cntr=md-agent-`} {
			if !strings.Contains(got, want) {
				t.Fatalf("log output = %q, want %q", got, want)
			}
		}
	})
	t.Run("SSHOptions", func(t *testing.T) {
		t.Parallel()
		findEnv := func(env []string, key string) (string, bool) {
			prefix := key + "="
			for _, kv := range env {
				if val, ok := strings.CutPrefix(kv, prefix); ok {
					return val, true
				}
			}
			return "", false
		}

		t.Run("empty", func(t *testing.T) {
			t.Parallel()
			c := &Client{env: []string{"GIT_SSH_COMMAND="}}
			env := c.commandEnv()
			if got, ok := findEnv(env, "GIT_SSH_COMMAND"); !ok || got != "" {
				t.Fatalf("GIT_SSH_COMMAND = %q (ok=%v), want empty", got, ok)
			}
		})

		t.Run("appends_options", func(t *testing.T) {
			t.Parallel()
			c := &Client{
				SSHOptions: []string{"-o", "ControlMaster=auto", "-o", "ControlPath=/tmp/caic-42-%C", "-o", "ControlPersist=5s"},
				env:        []string{"GIT_SSH_COMMAND="},
			}
			env := c.commandEnv()
			got, _ := findEnv(env, "GIT_SSH_COMMAND")
			want := "ssh -o ControlMaster=auto -o ControlPath=/tmp/caic-42-%C -o ControlPersist=5s"
			if got != want {
				t.Fatalf("GIT_SSH_COMMAND = %q, want %q", got, want)
			}
		})

		t.Run("preserves_existing_git_ssh_command", func(t *testing.T) {
			t.Parallel()
			c := &Client{
				SSHOptions: []string{"-o", "ControlMaster=auto", "-o", "ControlPath=/tmp/my dir/caic-42-%C", "-o", "ControlPersist=5s"},
				env:        []string{"GIT_SSH_COMMAND=ssh -F /custom/ssh.conf"},
			}
			env := c.commandEnv()
			got, _ := findEnv(env, "GIT_SSH_COMMAND")
			want := "ssh -F /custom/ssh.conf -o ControlMaster=auto -o 'ControlPath=/tmp/my dir/caic-42-%C' -o ControlPersist=5s"
			if got != want {
				t.Fatalf("GIT_SSH_COMMAND = %q, want %q", got, want)
			}
		})
	})
	t.Run("AgentMounts", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		logger := logtest.New(t)
		c, err := newClient(t.Context(), home, logger, testRuntime(t, "docker", logger, nil), io.Discard)
		if err != nil {
			t.Fatalf("newClient: %v", err)
		}
		mounts, err := c.AgentMounts(
			HarnessMounts[HarnessClaude],
			HarnessMounts[HarnessDsh],
			AgentPaths{HomePaths: []string{"custom-ro"}, ReadOnly: true},
		)
		if err != nil {
			t.Fatalf("AgentMounts: %v", err)
		}
		wantDirs := []string{
			filepath.Join(home, ".agents"),
			filepath.Join(home, ".claude"),
			filepath.Join(home, ".config", "md"),
			filepath.Join(home, ".dsh"),
			filepath.Join(home, "custom-ro"),
		}
		for _, d := range wantDirs {
			info, err := os.Stat(d)
			if err != nil {
				t.Fatalf("stat %s: %v", d, err)
			}
			if !info.IsDir() {
				t.Fatalf("%s is not a directory", d)
			}
		}
		if !slices.ContainsFunc(mounts, func(m Mount) bool {
			return m.HostPath == filepath.Join(home, ".agents") && m.ContainerPath == "/home/user/.agents"
		}) {
			t.Fatalf("AgentMounts missing shared agent skills mount: %+v", mounts)
		}
		if slices.ContainsFunc(mounts, func(m Mount) bool {
			return m.HostPath == filepath.Join(home, ".config", "agents") || m.ContainerPath == "/home/user/.config/agents"
		}) {
			t.Fatalf("AgentMounts contains non-standard agents config mount: %+v", mounts)
		}
		if !slices.ContainsFunc(mounts, func(m Mount) bool {
			return m.HostPath == filepath.Join(home, ".claude") && m.ContainerPath == "/home/user/.claude"
		}) {
			t.Fatalf("AgentMounts missing Claude mount: %+v", mounts)
		}
		if !slices.ContainsFunc(mounts, func(m Mount) bool {
			return m.HostPath == filepath.Join(home, ".dsh") && m.ContainerPath == "/home/user/.dsh" && !m.ReadOnly
		}) {
			t.Fatalf("AgentMounts missing writable DeepSeek Harness mount: %+v", mounts)
		}
		if !slices.ContainsFunc(mounts, func(m Mount) bool {
			return m.HostPath == filepath.Join(home, ".config", "md") && m.ContainerPath == "/home/user/.config/md" && m.ReadOnly
		}) {
			t.Fatalf("AgentMounts missing read-only md mount: %+v", mounts)
		}
		if !slices.ContainsFunc(mounts, func(m Mount) bool {
			return m.HostPath == filepath.Join(home, "custom-ro") && m.ContainerPath == "/home/user/custom-ro" && m.ReadOnly
		}) {
			t.Fatalf("AgentMounts missing custom read-only mount: %+v", mounts)
		}
		target, err := os.Readlink(filepath.Join(home, ".claude.json"))
		if err != nil {
			t.Fatalf("Readlink .claude.json: %v", err)
		}
		if target != filepath.Join(home, ".claude", "claude.json") {
			t.Fatalf(".claude.json target = %q, want %q", target, filepath.Join(home, ".claude", "claude.json"))
		}
	})
	t.Run("AgentMountsSymlinkTargets", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		logger := logtest.New(t)
		c, err := newClient(t.Context(), home, logger, testRuntime(t, "docker", logger, nil), io.Discard)
		if err != nil {
			t.Fatalf("newClient: %v", err)
		}
		fooSkills := filepath.Join(home, "foo_skills")
		barSkills := filepath.Join(home, "bar_skills")
		if err := os.MkdirAll(barSkills, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("bar_skills", fooSkills); err != nil {
			t.Fatal(err)
		}
		piDir := filepath.Join(home, ".pi")
		if err := os.MkdirAll(piDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../foo_skills", filepath.Join(piDir, "skills")); err != nil {
			t.Fatal(err)
		}
		sharedSkill := filepath.Join(home, "shared_skill")
		if err := os.MkdirAll(sharedSkill, 0o700); err != nil {
			t.Fatal(err)
		}
		agentSkills := filepath.Join(home, ".agents", "skills")
		if err := os.MkdirAll(agentSkills, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../shared_skill", filepath.Join(agentSkills, "shared")); err != nil {
			t.Fatal(err)
		}

		mounts, err := c.AgentMounts(HarnessMounts[HarnessPi])
		if err != nil {
			t.Fatalf("AgentMounts: %v", err)
		}
		resolvedBarSkills, err := filepath.EvalSymlinks(barSkills)
		if err != nil {
			t.Fatal(err)
		}
		resolvedSharedSkill, err := filepath.EvalSymlinks(sharedSkill)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []Mount{
			{HostPath: resolvedBarSkills, ContainerPath: "/home/user/foo_skills"},
			{HostPath: resolvedSharedSkill, ContainerPath: "/home/user/shared_skill"},
		} {
			if !slices.ContainsFunc(mounts, func(m Mount) bool {
				return m.HostPath == want.HostPath && m.ContainerPath == want.ContainerPath
			}) {
				t.Fatalf("AgentMounts missing symlink target mount %+v: %+v", want, mounts)
			}
		}
	})
	t.Run("AgentMountsSymlinkInsideMount", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		logger := logtest.New(t)
		c, err := newClient(t.Context(), home, logger, testRuntime(t, "docker", logger, nil), io.Discard)
		if err != nil {
			t.Fatalf("newClient: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(home, ".agents", "skills"), 0o700); err != nil {
			t.Fatal(err)
		}
		piDir := filepath.Join(home, ".pi")
		if err := os.MkdirAll(piDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../.agents/skills", filepath.Join(piDir, "skills")); err != nil {
			t.Fatal(err)
		}
		mounts, err := c.AgentMounts(HarnessMounts[HarnessPi])
		if err != nil {
			t.Fatalf("AgentMounts: %v", err)
		}
		if i := slices.IndexFunc(mounts, func(m Mount) bool { return m.ContainerPath == "/home/user/.agents/skills" }); i >= 0 {
			t.Fatalf("AgentMounts mounts %+v separately from its covering root: %+v", mounts[i], mounts)
		}
	})
	t.Run("Container", func(t *testing.T) {
		t.Parallel()
		c := testClient(t)
		tests := []struct {
			name     string
			gitRoot  string
			wantRepo string
			wantName string
		}{
			{"regular", "/home/user/src/myrepo", "/home/user/src/myrepo", "md-myrepo-main"},
			{"bare", "/home/user/src/myrepo.git", "/home/user/src/myrepo", "md-myrepo-main"},
			{"no_git_suffix", "/home/user/src/myrepo.git.git", "/home/user/src/myrepo.git", "md-myrepo.git-main"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				ct, err := c.Container(Repo{GitRoot: tt.gitRoot, Branches: []string{"main"}})
				if err != nil {
					t.Fatal(err)
				}
				if ct.Repos[0].ContainerPath != tt.wantRepo {
					t.Errorf("ContainerPath = %q, want %q", ct.Repos[0].ContainerPath, tt.wantRepo)
				}
				if ct.Name != tt.wantName {
					t.Errorf("Name = %q, want %q", ct.Name, tt.wantName)
				}
			})
		}
	})
	t.Run("Runtime", func(t *testing.T) {
		t.Parallel()
		t.Run("explicit", func(t *testing.T) {
			t.Parallel()
			logger := logtest.New(t)
			c := &Client{Logger: logger, Runtime: testRuntime(t, "podman", logger, nil)}
			if c.Runtime.Name() != "podman" {
				t.Errorf("Runtime.Name() = %q, want %q", c.Runtime.Name(), "podman")
			}
		})
	})
	t.Run("lockBuild", func(t *testing.T) {
		t.Parallel()
		// Two clients sharing a config directory stand in for two md processes.
		home := t.TempDir()
		logger := logtest.New(t)
		holder, err := newClient(t.Context(), home, logger, testRuntime(t, "docker", logger, nil), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		waiter, err := newClient(t.Context(), home, logger, testRuntime(t, "docker", logger, nil), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if err := holder.lockBuild(t.Context(), io.Discard, false); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		t.Cleanup(cancel)
		var out strings.Builder
		if err := waiter.lockBuild(ctx, &out, false); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("lockBuild while held = %v, want %v", err, context.DeadlineExceeded)
		}
		if !strings.Contains(out.String(), "Waiting for another md process") {
			t.Errorf("output = %q, want wait notice", out.String())
		}
		holder.unlockBuild(t.Context())
		if err := waiter.lockBuild(t.Context(), io.Discard, false); err != nil {
			t.Fatalf("lockBuild after release: %v", err)
		}
		waiter.unlockBuild(t.Context())
	})
	t.Run("PruneImages", func(t *testing.T) {
		t.Parallel()
		t.Run("untagged", func(t *testing.T) {
			t.Parallel()
			// Docker 29 omits untagged images from a listing without --all;
			// dangling=true still lists them. sha256:old is a specialized
			// build on md-user, so it carries both labels; sha256:base is an
			// earlier md-user pull, which has no md.image_type label.
			// sha256:recent was just built, so another process may be about to
			// create a container from it.
			rt := &danglingImageRuntime{
				tagged: "md-specialized-current",
				dangling: map[string]string{
					"label=md.image_type": "sha256:old\nsha256:snapshot\nsha256:inuse\nsha256:recent",
					"label=org.opencontainers.image.source=" + mdSourceURL: "sha256:base\nsha256:old",
				},
				imageTypes: map[string]string{
					"md-specialized-current": imageTypeSpecialized,
					"sha256:inuse":           imageTypeSpecialized,
					"sha256:old":             imageTypeSpecialized,
					"sha256:recent":          imageTypeSpecialized,
					"sha256:snapshot":        imageTypeForkSnapshot,
				},
				inUse:  "sha256:inuse",
				recent: "sha256:recent",
			}
			c, err := newClient(t.Context(), t.TempDir(), logtest.New(t), rt, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			removed, err := c.PruneImages(t.Context(), io.Discard, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"md-specialized-current", "sha256:base", "sha256:old", "sha256:snapshot"}; !slices.Equal(removed, want) {
				t.Errorf("removed = %v, want %v", removed, want)
			}
			if want := []string{"md-specialized-current", "sha256:old", "sha256:snapshot", "sha256:base"}; !slices.Equal(rt.removed, want) {
				t.Errorf("rmi = %v, want %v", rt.removed, want)
			}
		})
		for _, operation := range []string{"Fork", "Launch"} {
			t.Run(operation, func(t *testing.T) {
				t.Parallel()
				const baseImage = "local/launch-test:v1"
				name := userImageName(baseImage, activeCacheKey(nil, ""), PlatformLinuxAMD64.String())
				c, original := newImageDecisionTestClient(t, name, baseImage)
				original.localBase = true
				original.baseDigest = original.baseID
				rt := &launchPruneRuntime{
					imageDecisionRuntime: original,
					entered:              make(chan struct{}),
					release:              make(chan struct{}),
					pruning:              make(chan struct{}),
					launchErr:            errors.New("container creation failed"),
				}
				c.Runtime = rt
				ct, err := c.Container()
				if err != nil {
					t.Fatal(err)
				}
				launchDone := make(chan error, 1)
				if operation == "Fork" {
					ct.Name = "md-source"
					rt.source = &containers.Container{Name: ct.Name, State: "running"}
					configDir := filepath.Join(c.Home, ".ssh", "config.d")
					if err := os.MkdirAll(configDir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(configDir, ct.Name+".conf"), nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				go func() {
					if operation == "Fork" {
						_, err := ct.Fork(t.Context(), io.Discard, io.Discard, &ForkOpts{})
						launchDone <- err
					} else {
						launchDone <- ct.Launch(t.Context(), io.Discard, io.Discard, &StartOpts{BaseImage: baseImage, Platform: PlatformLinuxAMD64.String()})
					}
				}()
				select {
				case <-rt.entered:
				case err := <-launchDone:
					t.Fatalf("launch did not reach container creation: %v", err)
				}
				pruneStarted := make(chan struct{})
				pruneDone := make(chan error, 1)
				go func() {
					close(pruneStarted)
					_, err := c.PruneImages(t.Context(), io.Discard, io.Discard)
					pruneDone <- err
				}()
				<-pruneStarted
				select {
				case <-rt.pruning:
					t.Error("pruning reached the runtime while container creation was in progress")
				case <-time.After(50 * time.Millisecond):
				}
				close(rt.release)
				if err := <-launchDone; !errors.Is(err, rt.launchErr) {
					t.Fatalf("Launch = %v, want container creation failure", err)
				}
				if err := <-pruneDone; err != nil {
					t.Fatal(err)
				}
				if !original.missing {
					t.Fatal("pruning did not resume after failed container creation")
				}
			})
		}
	})
	t.Run("Warmup", func(t *testing.T) {
		t.Parallel()
		t.Run("server_info_error", func(t *testing.T) {
			t.Parallel()
			c, rt := newImageDecisionTestClient(t, "md-specialized-test", "base")
			rt.infoErr = errors.New("server offline")
			built, err := c.Warmup(t.Context(), io.Discard, io.Discard, &WarmupOpts{BaseImage: "base"})
			if err == nil || !strings.Contains(err.Error(), "server offline") || built || rt.builds != 0 {
				t.Fatalf("Warmup = %t, %v; builds = %d; want server error without a build", built, err, rt.builds)
			}
		})

		t.Run("remote_update_during_cached_digest", func(t *testing.T) {
			t.Parallel()
			const baseImage = "ghcr.io/caic-xyz/md-user:latest"
			c, rt := newImageDecisionTestClient(t, "", baseImage)
			c.DigestCacheTTL = 6 * time.Hour
			c.digestCache = make(map[string]remoteDigestEntry)
			rt.storedManifest = "sha256:old"
			rt.remoteManifest = "sha256:old"
			opts := WarmupOpts{BaseImage: baseImage, Platform: PlatformLinuxAMD64.String(), Quiet: true}
			if built, err := c.Warmup(t.Context(), io.Discard, io.Discard, &opts); err != nil || built {
				t.Fatalf("initial Warmup = %t, %v; want warm image", built, err)
			}

			// A forced rebuild observes a registry update before the cached
			// digest expires, as does a build triggered by other changed inputs.
			rt.remoteManifest = "sha256:new"
			opts.Force = true
			if built, err := c.Warmup(t.Context(), io.Discard, io.Discard, &opts); err != nil || !built {
				t.Fatalf("forced Warmup = %t, %v; want rebuilt image", built, err)
			}
			if rt.storedManifest != "sha256:new" {
				t.Fatalf("built manifest = %q, want updated registry digest", rt.storedManifest)
			}
			opts.Force = false
			for range 2 {
				if built, err := c.Warmup(t.Context(), io.Discard, io.Discard, &opts); err != nil || built {
					t.Fatalf("subsequent Warmup = %t, %v; want warm image", built, err)
				}
			}
			if rt.builds != 1 {
				t.Fatalf("builds = %d, want only the forced rebuild", rt.builds)
			}
			if rt.remoteManifestCalls != 2 {
				t.Fatalf("registry queries = %d, want initial check and rebuild only", rt.remoteManifestCalls)
			}
		})

		for _, change := range []string{"deleted", "pruned", "retagged"} {
			t.Run("rebuild_after_"+change, func(t *testing.T) {
				t.Parallel()
				const baseImage = "local/warmup-test:v1"
				name := userImageName(baseImage, activeCacheKey(nil, ""), PlatformLinuxAMD64.String())
				c, rt := newImageDecisionTestClient(t, name, baseImage)
				rt.localBase = true
				rt.baseDigest = rt.baseID
				opts := &WarmupOpts{BaseImage: baseImage, Platform: PlatformLinuxAMD64.String(), Quiet: true}
				if built, err := c.Warmup(t.Context(), io.Discard, io.Discard, opts); err != nil || built {
					t.Fatalf("initial Warmup = %t, %v; want current image", built, err)
				}
				switch change {
				case "deleted":
					rt.missing = true
				case "pruned":
					removed, err := c.PruneImages(t.Context(), io.Discard, io.Discard)
					if err != nil || !slices.Equal(removed, []string{name}) {
						t.Fatalf("PruneImages = %v, %v; want image removed", removed, err)
					}
				case "retagged":
					rt.imageID = "sha256:replacement"
					rt.contextSHA = "stale-context"
				}
				if built, err := c.Warmup(t.Context(), io.Discard, io.Discard, opts); err != nil || !built {
					t.Fatalf("Warmup after %s = %t, %v; want rebuild", change, built, err)
				}
				if rt.builds != 1 {
					t.Fatalf("builds = %d, want 1", rt.builds)
				}
				if built, err := c.Warmup(t.Context(), io.Discard, io.Discard, opts); err != nil || built {
					t.Fatalf("Warmup after rebuild = %t, %v; want current image", built, err)
				}
			})
		}

		const baseImage = "local/warmup-test:v1"
		imageName := userImageName(baseImage, activeCacheKey(nil, ""), PlatformLinuxAMD64.String())
		c, rt := newImageDecisionTestClient(t, imageName, baseImage)
		rt.localBase = true
		rt.baseDigest = rt.baseID
		for _, tc := range []struct {
			name       string
			opts       WarmupOpts
			wantBuilds int
		}{
			{name: "current_image", opts: WarmupOpts{BaseImage: baseImage, Platform: PlatformLinuxAMD64.String()}, wantBuilds: 0},
			{name: "forced", opts: WarmupOpts{BaseImage: baseImage, Platform: PlatformLinuxAMD64.String(), Force: true}, wantBuilds: 1},
		} {
			_, err := c.Warmup(t.Context(), io.Discard, io.Discard, &tc.opts)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if rt.builds != tc.wantBuilds {
				t.Errorf("%s: builds = %d, want %d", tc.name, rt.builds, tc.wantBuilds)
			}
		}
	})
}

// TestContainerNotListening checks the failure md reports when a started
// container is not reachable. Docker drops the port bindings of a container that
// exited before md read them, so the container's own log has to carry the reason.
func TestContainerNotListening(t *testing.T) { //nolint:paralleltest // fakeRuntime uses t.Setenv, which cannot run in parallel tests.
	home := t.TempDir()
	c := newTestClient(t, home, fakeRuntime(t, filepath.Join(t.TempDir(), "runtime.log"), true))
	ct, err := c.Container()
	if err != nil {
		t.Fatal(err)
	}
	ct.Name = "md-one"
	ct.State = "exited"
	err = ct.containerNotListening(t.Context(), "has no SSH port mapping")
	if err == nil {
		t.Fatal("containerNotListening: got nil error")
	}
	for _, want := range []string{"has no SSH port mapping", "state exited", "md startup is missing sshd"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
	// A running container has no exit to explain, so no log is attached.
	ct.State = "running"
	err = ct.containerNotListening(t.Context(), "has no SSH port mapping")
	if err == nil || strings.Contains(err.Error(), "last container log lines") {
		t.Errorf("running container error = %v, want the plain port-mapping error", err)
	}
}

func TestBuildSpecializedImage(t *testing.T) { //nolint:tparallel // fakeRuntime uses t.Setenv, which cannot run in parallel tests.
	t.Run("uses_local_remote_base_when_pull_fails", func(t *testing.T) { //nolint:paralleltest // fakeRuntime uses t.Setenv, which cannot run in parallel tests.
		home := t.TempDir()
		logPath := filepath.Join(home, "runtime.log")
		c := newTestClient(t, home, fakeRuntime(t, logPath, true))
		var stdout strings.Builder
		var stderr strings.Builder

		imageID, err := c.buildSpecializedImage(t.Context(), &stdout, &stderr, "md-specialized-test", "ghcr.io/caic-xyz/md-user:latest", PlatformLinuxAMD64.String(), nil, nil, false, false)
		if err != nil {
			t.Fatalf("buildSpecializedImage: %v", err)
		}
		if imageID != "sha256:specialized" {
			t.Fatalf("imageID = %q, want sha256:specialized", imageID)
		}
		if !strings.Contains(stdout.String(), "using local copy") {
			t.Fatalf("stdout = %q, want offline fallback warning", stdout.String())
		}
		logData, err := os.ReadFile(logPath) //nolint:gosec // path is from t.TempDir
		if err != nil {
			t.Fatal(err)
		}
		log := string(logData)
		if !strings.Contains(log, "pull --platform linux/amd64 ghcr.io/caic-xyz/md-user:latest") {
			t.Fatalf("runtime log missing pull command:\n%s", log)
		}
		// Without --no-cache, builders reuse the coding-agent layer.
		if !strings.Contains(log, "build --platform linux/amd64 -t md-specialized-test") {
			t.Fatalf("runtime log missing build command:\n%s", log)
		}
		if strings.Contains(log, "manifest inspect") {
			t.Fatalf("runtime log should not inspect remote manifest after pull failure:\n%s", log)
		}
	})

	t.Run("warmup_force_rebuilds_every_layer", func(t *testing.T) { //nolint:paralleltest // fakeRuntime uses t.Setenv, which cannot run in parallel tests.
		home := t.TempDir()
		logPath := filepath.Join(home, "runtime.log")
		c := newTestClient(t, home, fakeRuntime(t, logPath, true))
		opts := &WarmupOpts{BaseImage: "ghcr.io/caic-xyz/md-user:latest", Platform: PlatformLinuxAMD64.String(), Quiet: true, Force: true}
		if _, err := c.Warmup(t.Context(), io.Discard, io.Discard, opts); err != nil {
			t.Fatalf("Warmup: %v", err)
		}
		logData, err := os.ReadFile(logPath) //nolint:gosec // path is from t.TempDir
		if err != nil {
			t.Fatal(err)
		}
		// Force reinstalls current coding agents instead of reusing their layer.
		if log := string(logData); !strings.Contains(log, "build --no-cache --platform linux/amd64 -t md-specialized-") {
			t.Fatalf("runtime log missing --no-cache build:\n%s", log)
		}
	})

	t.Run("fails_when_pull_fails_without_local_base", func(t *testing.T) { //nolint:paralleltest // fakeRuntime uses t.Setenv, which cannot run in parallel tests.
		home := t.TempDir()
		logPath := filepath.Join(home, "runtime.log")
		c := newTestClient(t, home, fakeRuntime(t, logPath, false))

		_, err := c.buildSpecializedImage(t.Context(), io.Discard, io.Discard, "md-specialized-test", "ghcr.io/caic-xyz/md-user:latest", PlatformLinuxAMD64.String(), nil, nil, false, false)
		if err == nil {
			t.Fatal("buildSpecializedImage succeeded, want pull failure")
		}
		if !strings.Contains(err.Error(), "pulling base image") {
			t.Fatalf("err = %v, want pull failure", err)
		}
	})

	t.Run("untags_stale_specialized_image_after_base_pull_changes", func(t *testing.T) {
		t.Parallel()
		const (
			imageName = "md-specialized-test"
			baseImage = "ghcr.io/caic-xyz/md-user:latest"
		)
		c, rt := newImageDecisionTestClient(t, imageName, baseImage)
		rt.baseID = "sha256:old-base"
		rt.baseDigest = "ghcr.io/caic-xyz/md-user@sha256:old-base"
		rt.pulledBaseID = "sha256:new-base"
		rt.pulledBaseDigest = "ghcr.io/caic-xyz/md-user@sha256:new-base"
		rt.remoteManifest = "sha256:new-manifest"

		imageID, err := c.buildSpecializedImage(t.Context(), io.Discard, io.Discard, imageName, baseImage, PlatformLinuxAMD64.String(), nil, nil, true, false)
		if err != nil {
			t.Fatalf("buildSpecializedImage: %v", err)
		}
		if imageID != "sha256:specialized" {
			t.Fatalf("imageID = %q, want sha256:specialized", imageID)
		}
		if !slices.Equal(rt.untagged, []string{imageName}) {
			t.Fatalf("untagged = %v, want [%s]", rt.untagged, imageName)
		}
		if rt.builds != 1 {
			t.Fatalf("builds = %d, want 1", rt.builds)
		}
	})
	t.Run("removes_stale_tag_if_harness_install_fails_after_base_pull", func(t *testing.T) {
		t.Parallel()
		const (
			imageName = "md-specialized-test"
			baseImage = "ghcr.io/caic-xyz/md-user:latest"
		)
		c, rt := newImageDecisionTestClient(t, imageName, baseImage)
		rt.baseID = "sha256:old-base"
		rt.baseDigest = "ghcr.io/caic-xyz/md-user@sha256:old-base"
		rt.pulledBaseID = "sha256:new-base"
		rt.pulledBaseDigest = "ghcr.io/caic-xyz/md-user@sha256:new-base"
		rt.buildErr = errors.New("harness install failed")
		_, err := c.buildSpecializedImage(t.Context(), io.Discard, io.Discard, imageName, baseImage, PlatformLinuxAMD64.String(), nil, nil, true, false)
		if err == nil {
			t.Fatal("build succeeded, want harness install failure")
		}
		if !slices.Equal(rt.untagged, []string{imageName}) {
			t.Errorf("untagged = %v, want stale tag removed", rt.untagged)
		}
	})
}

func TestCurrentImageID(t *testing.T) {
	t.Parallel()
	const (
		imageName = "md-specialized-test"
		baseImage = "ghcr.io/caic-xyz/md-user:latest"
	)
	tests := []struct {
		name            string
		localBase       bool
		storedManifest  string
		remoteManifest  string
		wantNeeded      bool
		wantUntagged    bool
		wantRemoteCalls int
	}{
		{
			name:            "remote_manifest_stale_reports_needed_without_untag",
			storedManifest:  "sha256:old",
			remoteManifest:  "sha256:new",
			wantNeeded:      true,
			wantRemoteCalls: 1,
		},
		{
			name:            "local_base_skips_remote_staleness",
			localBase:       true,
			storedManifest:  "sha256:old",
			remoteManifest:  "sha256:new",
			wantRemoteCalls: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c, rt := newImageDecisionTestClient(t, imageName, baseImage)
			rt.localBase = tt.localBase
			rt.storedManifest = tt.storedManifest
			rt.remoteManifest = tt.remoteManifest

			got, err := c.currentImageID(t.Context(), imageName, baseImage, PlatformLinuxAMD64.String(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if (got == "") != tt.wantNeeded {
				t.Fatalf("currentImageID() = %q, want rebuild needed %t", got, tt.wantNeeded)
			}
			if got := len(rt.untagged) > 0; got != tt.wantUntagged {
				t.Fatalf("untagged = %v, want untagged %t", rt.untagged, tt.wantUntagged)
			}
			if rt.remoteManifestCalls != tt.wantRemoteCalls {
				t.Fatalf("remote manifest calls = %d, want %d", rt.remoteManifestCalls, tt.wantRemoteCalls)
			}
		})
	}
}

func TestEnsureImageLocked(t *testing.T) {
	t.Parallel()
	t.Run("tag_replaced_during_inspection", func(t *testing.T) {
		t.Parallel()
		const baseImage = "local/launch-test:v1"
		name := userImageName(baseImage, activeCacheKey(nil, ""), PlatformLinuxAMD64.String())
		c, original := newImageDecisionTestClient(t, name, baseImage)
		original.localBase = true
		original.baseDigest = original.baseID
		rt := &retagRuntime{imageDecisionRuntime: original}
		c.Runtime = rt
		ct := &Container{Client: c}
		c.buildMu.Lock()
		defer c.buildMu.Unlock()
		id, err := ct.ensureImageLocked(t.Context(), io.Discard, io.Discard, baseImage, PlatformLinuxAMD64.String(), nil, true)
		if err != nil || id != "sha256:specialized" || original.builds != 0 {
			t.Fatalf("ensureImageLocked = %q, %v; builds = %d; want verified original image", id, err, original.builds)
		}
		if rt.tagInspections != 1 {
			t.Fatalf("tag inspections = %d, want image resolved once", rt.tagInspections)
		}
	})
	for _, change := range []string{"current", "deleted", "failed_rebuild", "pruned"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			const baseImage = "local/launch-test:v1"
			name := userImageName(baseImage, activeCacheKey(nil, ""), PlatformLinuxAMD64.String())
			c, rt := newImageDecisionTestClient(t, name, baseImage)
			rt.localBase = true
			rt.baseDigest = rt.baseID
			if built, err := c.Warmup(t.Context(), io.Discard, io.Discard, &WarmupOpts{BaseImage: baseImage, Platform: PlatformLinuxAMD64.String()}); err != nil || built {
				t.Fatalf("Warmup = %t, %v; want current image", built, err)
			}
			if change == "pruned" {
				if _, err := c.PruneImages(t.Context(), io.Discard, io.Discard); err != nil {
					t.Fatal(err)
				}
			} else if change != "current" {
				rt.missing = true
			}
			ct := &Container{Client: c}
			c.buildMu.Lock()
			defer c.buildMu.Unlock()
			if change == "failed_rebuild" {
				rt.buildErr = errors.New("build failed")
				if _, err := ct.ensureImageLocked(t.Context(), io.Discard, io.Discard, baseImage, PlatformLinuxAMD64.String(), nil, true); !errors.Is(err, rt.buildErr) {
					t.Fatalf("ensureImageLocked = %v; want build failure", err)
				}
				rt.buildErr = nil
			}
			got, err := ct.ensureImageLocked(t.Context(), io.Discard, io.Discard, baseImage, PlatformLinuxAMD64.String(), nil, true)
			if err != nil || got != "sha256:specialized" {
				t.Fatalf("ensureImageLocked = %q, %v; want usable immutable image ID", got, err)
			}
			wantBuilds := 1
			switch change {
			case "current":
				wantBuilds = 0
			case "failed_rebuild":
				wantBuilds = 2
			}
			if rt.builds != wantBuilds {
				t.Fatalf("builds = %d, want %d", rt.builds, wantBuilds)
			}
		})
	}
}

// authOrderRuntime records image preparation and container creation around auth.
type authOrderRuntime struct {
	*launchPruneRuntime

	events *[]string
}

func (r *authOrderRuntime) Run(ctx context.Context, dir string, args ...string) (string, error) {
	if args[0] == "commit" {
		*r.events = append(*r.events, "commit")
	}
	return r.launchPruneRuntime.Run(ctx, dir, args...)
}

func (r *authOrderRuntime) RunOut(ctx context.Context, dir string, stdout, stderr io.Writer, args ...string) error {
	if args[0] == "build" || args[0] == "run" {
		*r.events = append(*r.events, args[0])
	}
	if args[0] == "run" && !slices.Contains(args, "TAILSCALE_AUTHKEY=test-key") {
		return errors.New("container did not receive generated auth key")
	}
	return r.launchPruneRuntime.RunOut(ctx, dir, stdout, stderr, args...)
}

type authKeyTransport struct {
	events *[]string
	// tags, when set, receives the tags of each requested key.
	tags *[][]string
}

func (r *authKeyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.String() != "https://api.tailscale.com/api/v2/tailnet/-/keys" {
		return nil, fmt.Errorf("unexpected request: %s %s", req.Method, req.URL)
	}
	*r.events = append(*r.events, "key")
	var want tailscaleKey
	dec := json.NewDecoder(req.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&want); err != nil {
		return nil, err
	}
	if want.Capabilities == nil {
		return nil, errors.New("auth key request without capabilities")
	}
	if r.tags != nil {
		*r.tags = append(*r.tags, want.Capabilities.Devices.Create.Tags)
	}
	created := want
	created.ID = "kTEST1CNTRL"
	created.Key = "test-key"
	created.KeyType = "auth"
	body, err := json.Marshal(&created)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
}

func TestContainerAuthKeyOrdering(t *testing.T) { //nolint:paralleltest // replaces the process-wide default HTTP transport.
	originalTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = originalTransport })
	for _, operation := range []string{"Fork", "Launch"} { //nolint:paralleltest // shares the process-wide default HTTP transport.
		t.Run(operation, func(t *testing.T) {
			var events []string
			http.DefaultTransport = &authKeyTransport{events: &events}
			const baseImage = "local/auth-test:v1"
			name := userImageName(baseImage, activeCacheKey(nil, ""), PlatformLinuxAMD64.String())
			c, original := newImageDecisionTestClient(t, name, baseImage)
			original.localBase = true
			original.missing = true
			original.baseDigest = original.baseID
			paused := &launchPruneRuntime{
				imageDecisionRuntime: original,
				entered:              make(chan struct{}),
				release:              make(chan struct{}),
				pruning:              make(chan struct{}),
				launchErr:            errors.New("stop after container creation"),
			}
			close(paused.release)
			rt := &authOrderRuntime{launchPruneRuntime: paused, events: &events}
			c.Runtime = rt
			ct, err := c.Container()
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"build", "key", "run"}
			if operation == "Fork" {
				ct.Name = "md-source"
				paused.source = &containers.Container{Name: ct.Name, State: "running"}
				configDir := filepath.Join(c.Home, ".ssh", "config.d")
				if err := os.MkdirAll(configDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(configDir, ct.Name+".conf"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				_, err = ct.Fork(t.Context(), io.Discard, io.Discard, &ForkOpts{TailscaleAPIKey: "test-api-key"})
				want = []string{"commit", "key", "run"}
			} else {
				err = ct.Launch(t.Context(), io.Discard, io.Discard, &StartOpts{BaseImage: baseImage, Platform: PlatformLinuxAMD64.String(), TailscaleAPIKey: "test-api-key"})
			}
			if !errors.Is(err, paused.launchErr) {
				t.Fatalf("%s = %v, want stopped container creation", operation, err)
			}
			if !slices.Equal(events, want) {
				t.Fatalf("events = %v, want %v so the key is fresh at container creation", events, want)
			}
		})
	}
}

// retagRuntime replaces the image tag immediately after its ID is resolved.
type retagRuntime struct {
	*imageDecisionRuntime

	tagInspections int
}

func (r *retagRuntime) Run(ctx context.Context, dir string, args ...string) (string, error) {
	if image, format, ok := testImageInspectArgs(args); ok && image == r.imageName {
		if format != "{{.Id}}" {
			return "", errors.New("label inspection used the mutable image tag")
		}
		r.tagInspections++
		if r.tagInspections > 1 {
			return "sha256:unchecked", nil
		}
	}
	return r.imageDecisionRuntime.Run(ctx, dir, args...)
}

// danglingImageRuntime lists md images the way Docker 29 does: untagged images
// appear only under the dangling=true filter. dangling maps a label filter to
// the IDs of the untagged images it selects. imageTypes maps an image to its
// md.image_type label. recent names the one image created just now; the others
// are old enough to prune.
type danglingImageRuntime struct {
	containers.Runtime

	tagged     string
	dangling   map[string]string
	imageTypes map[string]string
	inUse      string
	recent     string
	removed    []string
}

func (r *danglingImageRuntime) Run(_ context.Context, _ string, args ...string) (string, error) {
	switch args[0] {
	case "images":
		if !slices.Contains(args, "dangling=true") {
			return r.tagged, nil
		}
		for i, a := range args {
			if a == "--filter" && strings.HasPrefix(args[i+1], "label=") {
				return r.dangling[args[i+1]], nil
			}
		}
	case "image":
		if args[1] != "inspect" {
			break
		}
		switch format := args[len(args)-1]; format {
		case "{{.Id}}":
			return args[2], nil
		case `{{index .Config.Labels "md.image_type"}}`:
			return r.imageTypes[args[2]], nil
		case `{{index .Config.Labels "md.created_unix"}}`:
			if args[2] == r.recent {
				return strconv.FormatInt(time.Now().Unix(), 10), nil
			}
			return "1", nil
		}
	case "ps":
		if slices.Contains(args, "--quiet") {
			return "", nil
		}
		return r.inUse, nil
	case "rmi":
		r.removed = append(r.removed, args[1])
		return "", nil
	case "builder":
		return "", nil
	}
	return "", fmt.Errorf("unexpected command: %s", strings.Join(args, " "))
}

func (r *danglingImageRuntime) Name() string {
	return "docker"
}

// launchPruneRuntime pauses container creation to exercise concurrent pruning.
type launchPruneRuntime struct {
	*imageDecisionRuntime

	entered   chan struct{}
	release   chan struct{}
	pruning   chan struct{}
	launchErr error
	source    *containers.Container
}

func (r *launchPruneRuntime) Run(ctx context.Context, dir string, args ...string) (string, error) {
	if args[0] == "images" && slices.Contains(args, "dangling=false") {
		close(r.pruning)
	}
	if args[0] == "commit" {
		r.imageName = args[len(args)-1]
		r.missing = false
		return r.imageID, nil
	}
	return r.imageDecisionRuntime.Run(ctx, dir, args...)
}

func (r *launchPruneRuntime) InspectInfo(ctx context.Context, name string) (*containers.InspectInfo, error) {
	if r.source != nil && name == r.source.Name {
		return &containers.InspectInfo{}, nil
	}
	return r.imageDecisionRuntime.InspectInfo(ctx, name)
}

func (r *launchPruneRuntime) InspectContainer(ctx context.Context, name string) (*containers.Container, error) {
	if r.source != nil && name == r.source.Name {
		return r.source, nil
	}
	return r.imageDecisionRuntime.InspectContainer(ctx, name)
}

func (r *launchPruneRuntime) RunOut(ctx context.Context, dir string, stdout, stderr io.Writer, args ...string) error {
	if args[0] != "run" {
		return r.imageDecisionRuntime.RunOut(ctx, dir, stdout, stderr, args...)
	}
	close(r.entered)
	select {
	case <-r.release:
		return r.launchErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func newImageDecisionTestClient(t *testing.T, imageName, baseImage string) (*Client, *imageDecisionRuntime) {
	home := t.TempDir()
	rt := &imageDecisionRuntime{
		imageName:  imageName,
		baseImage:  baseImage,
		imageID:    "sha256:specialized",
		baseID:     "sha256:base",
		baseDigest: "ghcr.io/caic-xyz/md-user@sha256:base",
		arch:       "amd64",
	}
	c, err := newClient(t.Context(), home, logtest.New(t), rt, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	user, err := c.userIdentity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	contextSHA, err := keysSHA(c.keysDir, user.owner())
	if err != nil {
		t.Fatal(err)
	}
	rt.contextSHA = contextSHA
	return c, rt
}

type imageDecisionRuntime struct {
	missing             bool
	infoErr             error
	imageName           string
	baseImage           string
	imageID             string
	baseID              string
	baseDigest          string
	contextSHA          string
	storedManifest      string
	remoteManifest      string
	arch                string
	localBase           bool
	pulled              bool
	pulledBaseID        string
	pulledBaseDigest    string
	builds              int
	buildErr            error
	remoteManifestCalls int
	untagged            []string
}

func (r *imageDecisionRuntime) Name() string {
	return "docker"
}

func (r *imageDecisionRuntime) Executable() string {
	return "docker"
}

func (r *imageDecisionRuntime) RemoveContainer(ctx context.Context, name string) error {
	_, err := r.Run(ctx, "", "rm", "-f", "-v", name)
	return err
}

func (r *imageDecisionRuntime) Run(_ context.Context, _ string, args ...string) (string, error) {
	switch args[0] {
	case "images":
		if r.missing || slices.Contains(args, "dangling=true") {
			return "", nil
		}
		return r.imageName, nil
	case "ps", "builder":
		return "", nil
	case "rmi":
		if args[1] != r.imageName {
			return "", fmt.Errorf("unexpected image removal: %s", args[1])
		}
		r.missing = true
		return "", nil
	}
	if len(args) > 0 && args[0] == "pull" {
		r.pulled = true
		return "", nil
	}
	if len(args) > 0 && args[0] == "build" {
		r.builds++
		if err := writeFakeIIDFile(args, r.imageID); err != nil {
			return "", err
		}
		return "", nil
	}
	if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
		image, format, ok := testImageInspectArgs(args)
		if !ok {
			return "", fmt.Errorf("unsupported image inspect args: %s", strings.Join(args, " "))
		}
		if image == r.baseImage {
			return r.inspectBaseImage(format)
		}
		if r.imageName == "" || image == r.imageName || image == r.imageID {
			return r.inspectSpecializedImage(format)
		}
	}
	return "", fmt.Errorf("unexpected runtime command: %s", strings.Join(args, " "))
}

func (r *imageDecisionRuntime) RunOut(_ context.Context, _ string, _, _ io.Writer, args ...string) error {
	if len(args) > 0 && args[0] == "build" {
		r.builds++
		if r.buildErr != nil {
			return r.buildErr
		}
		r.missing = false
		df, err := os.ReadFile(filepath.Join(args[len(args)-1], "Dockerfile"))
		if err != nil {
			return err
		}
		for line := range strings.SplitSeq(string(df), "\n") {
			if value, ok := strings.CutPrefix(line, "LABEL md.context_sha="); ok {
				r.contextSHA, err = strconv.Unquote(value)
				if err != nil {
					return err
				}
			}
			if value, ok := strings.CutPrefix(line, "LABEL md.base_manifest_digest="); ok {
				r.storedManifest, err = strconv.Unquote(value)
				if err != nil {
					return err
				}
			}
		}
		return writeFakeIIDFile(args, r.imageID)
	}
	return fmt.Errorf("unexpected runtime command: %s", strings.Join(args, " "))
}

func (r *imageDecisionRuntime) List(context.Context) ([]containers.Container, error) {
	return nil, nil
}

func (r *imageDecisionRuntime) Info(context.Context) (containers.Info, error) {
	return containers.Info{CPUs: 14, MemTotal: 16 << 30, MemoryLimit: true}, r.infoErr
}

func (r *imageDecisionRuntime) InspectContainer(context.Context, string) (*containers.Container, error) {
	return nil, errors.New("not implemented")
}

func (r *imageDecisionRuntime) InspectInfo(context.Context, string) (*containers.InspectInfo, error) {
	return nil, errors.New("not implemented")
}

func (r *imageDecisionRuntime) HostPort(context.Context, string, string) (int32, error) {
	return 0, errors.New("not implemented")
}

func (r *imageDecisionRuntime) ImageArchitecture(context.Context, string) (string, error) {
	return r.arch, nil
}

func (r *imageDecisionRuntime) RemoteManifestDigest(context.Context, string, string) (string, error) {
	r.remoteManifestCalls++
	return r.remoteManifest, nil
}

func (r *imageDecisionRuntime) BaseImageIsLocal(context.Context, string) bool {
	return r.localBase
}

func (r *imageDecisionRuntime) UntagImage(_ context.Context, image string) error {
	r.untagged = append(r.untagged, image)
	return nil
}

func (r *imageDecisionRuntime) Stats(context.Context, string) (*containers.Stats, error) {
	return nil, errors.New("not implemented")
}

func (r *imageDecisionRuntime) DiskUsage(context.Context, string) (int64, error) {
	return 0, errors.New("not implemented")
}

func (r *imageDecisionRuntime) DiskUsageBatch(context.Context, []string) (map[string]int64, error) {
	return map[string]int64{}, nil
}

func (r *imageDecisionRuntime) StatsBatch(context.Context, []string) (map[string]*containers.Stats, error) {
	return nil, errors.New("not implemented")
}

func (r *imageDecisionRuntime) WatchStats(context.Context, []string) (iter.Seq2[containers.StatsSample, error], error) {
	return nil, errors.New("not implemented")
}

func (r *imageDecisionRuntime) WatchDieEvents(context.Context, string) (iter.Seq2[containers.Event, error], error) {
	return nil, errors.New("not implemented")
}

func (r *imageDecisionRuntime) inspectSpecializedImage(format string) (string, error) {
	if r.missing {
		return "", fmt.Errorf("No such image: %s", r.imageName)
	}
	switch format {
	case "{{.Id}}":
		return r.imageID, nil
	case `{{index .Config.Labels "md.base_digest"}}`:
		return r.baseDigest, nil
	case `{{index .Config.Labels "md.context_sha"}}`:
		return r.contextSHA, nil
	case `{{index .Config.Labels "md.base_manifest_digest"}}`:
		return r.storedManifest, nil
	case `{{index .Config.Labels "md.cache_key"}}`:
		return "", nil
	case `{{index .Config.Labels "md.image_type"}}`:
		if strings.HasPrefix(r.imageName, "md-fork-") {
			return imageTypeForkSnapshot, nil
		}
		return imageTypeSpecialized, nil
	case `{{index .Config.Labels "md.created_unix"}}`:
		return "1", nil
	default:
		return "", fmt.Errorf("unexpected specialized image format: %s", format)
	}
}

func (r *imageDecisionRuntime) inspectBaseImage(format string) (string, error) {
	switch format {
	case "{{index .RepoDigests 0}}":
		if r.pulled && r.pulledBaseDigest != "" {
			return r.pulledBaseDigest, nil
		}
		return r.baseDigest, nil
	case "{{.Id}}":
		if r.pulled && r.pulledBaseID != "" {
			return r.pulledBaseID, nil
		}
		return r.baseID, nil
	default:
		return "", fmt.Errorf("unexpected base image format: %s", format)
	}
}

func testImageInspectArgs(args []string) (image, format string, ok bool) {
	if len(args) != 5 {
		return "", "", false
	}
	if args[2] == "--format" {
		return args[4], args[3], true
	}
	if args[3] == "--format" {
		return args[2], args[4], true
	}
	return "", "", false
}

func newTestClient(t *testing.T, home, runtimePath string) *Client {
	logger := logtest.New(t)
	c, err := newClient(t.Context(), home, logger, testRuntime(t, runtimePath, logger, nil), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func fakeRuntime(t *testing.T, logPath string, localBase bool) string {
	t.Setenv(fakeRuntimeEnv, "1")
	t.Setenv(fakeRuntimeLogEnv, logPath)
	if localBase {
		t.Setenv(fakeRuntimeLocalBaseEnv, "1")
	} else {
		t.Setenv(fakeRuntimeLocalBaseEnv, "0")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func removeAllWithRetry(path string) error {
	const attempts = 100
	var err error
	for range attempts {
		err = os.RemoveAll(path)
		if err == nil || runtime.GOOS != "windows" {
			return err
		}
		time.Sleep(50 * time.Millisecond) //nolint:idiomcheck // Windows holds exited fake executable handles briefly before RemoveAll succeeds.
	}
	return err
}

func linkOrCopyExecutable(src, dst string) error {
	// A Windows hardlink to the running test binary stays locked by this process.
	if runtime.GOOS != "windows" {
		if err := os.Link(src, dst); err == nil {
			return nil
		}
	}
	in, err := os.Open(src) //nolint:gosec // test helper copies the current test binary.
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755) //nolint:gosec // fake executable in private temp dir must be executable.
	if err != nil {
		return errors.Join(err, in.Close())
	}
	_, copyErr := io.Copy(out, in)
	return errors.Join(copyErr, out.Close(), in.Close())
}

func runFakeGit(args []string) int {
	if len(args) != 0 && args[0] == "diff" {
		marker, err := os.OpenFile(os.Getenv(fakeGitMarkerEnv), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // private path comes from the parent test process.
		if err == nil {
			_ = marker.Close()
			if path := os.Getenv(fakeGitVanishPathEnv); path != "" {
				if err := os.Remove(path); err != nil { //nolint:gosec // private path comes from the parent test process.
					_, _ = fmt.Fprintf(os.Stderr, "removing test path: %v\n", err)
					return 1
				}
				_, _ = fmt.Fprintf(os.Stderr, "fatal: stat '%s': No such file or directory\n", filepath.Base(path))
			} else {
				_, _ = fmt.Fprintln(os.Stderr, "fatal: simulated diff failure")
			}
			return 128
		}
		if !errors.Is(err, os.ErrExist) {
			_, _ = fmt.Fprintf(os.Stderr, "creating fake Git marker: %v\n", err)
			return 1
		}
		if path := os.Getenv(fakeGitVanishPathEnv); path != "" {
			check := exec.CommandContext(context.Background(), os.Getenv(fakeGitExecutableEnv), "ls-files", "--error-unmatch", "--", filepath.Base(path)) //nolint:gosec // executable and path come from the parent test process.
			check.Stdout = io.Discard
			check.Stderr = io.Discard
			if check.Run() == nil {
				_, _ = fmt.Fprintln(os.Stderr, "fatal: vanished path remains in the temporary index")
				return 128
			}
		}
	}
	cmd := exec.CommandContext(context.Background(), os.Getenv(fakeGitExecutableEnv), args...) //nolint:gosec // executable and arguments come from the parent test process.
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return exitErr.ExitCode()
		}
		_, _ = fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func runFakeSSH(args []string) int {
	if logPath := os.Getenv(fakeSSHLogEnv); logPath != "" {
		if err := appendFakeCommandLog(logPath, args); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "writing fake ssh log: %v\n", err)
			return 1
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	hostIndex := 0
	for hostIndex < len(args) && strings.HasPrefix(args[hostIndex], "-") {
		switch args[hostIndex] {
		case "-F", "-i", "-o", "-p":
			hostIndex += 2
		default:
			hostIndex++
		}
	}
	if hostIndex >= len(args) {
		_, _ = fmt.Fprintln(os.Stderr, "missing ssh host")
		return 1
	}
	if hostIndex+1 >= len(args) {
		return 0
	}
	if match := os.Getenv(fakeSSHFailureMatchEnv); match != "" && strings.Contains(strings.Join(args[hostIndex+1:], " "), match) {
		_, _ = fmt.Fprintln(os.Stderr, os.Getenv(fakeSSHFailureTextEnv))
		status := 255
		if value := os.Getenv(fakeSSHFailureStatusEnv); value != "" {
			parsed, err := strconv.Atoi(value)
			if err != nil {
				_, _ = fmt.Fprintf(os.Stderr, "invalid fake SSH failure status %q: %v\n", value, err)
				return 1
			}
			status = parsed
		}
		return status
	}
	remote := strings.Join(args[hostIndex+1:], " ")
	if src := os.Getenv(fakeSSHSrcEnv); src != "" {
		// Map the container's repository directory to a host directory.
		remote = strings.ReplaceAll(remote, unmappedReposRoot, src)
	}
	cmd := exec.CommandContext(ctx, "bash", "-c", remote) //nolint:gosec // test fake executes trusted test commands.
	cmd.Env = append(os.Environ(), "LANG=C")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		exitErr, ok := errors.AsType[*exec.ExitError](err)
		if ok {
			return exitErr.ExitCode()
		}
		_, _ = fmt.Fprintf(os.Stderr, "fake ssh: %v\n", err)
		return 1
	}
	return 0
}

func runFakeRuntime(args []string, logPath string, localBase bool, containerState, runtimeError string) int {
	if slices.Equal(args, []string{"buildx", "version"}) {
		return 0
	}
	if err := appendFakeCommandLog(logPath, args); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "writing fake runtime log: %v\n", err)
		return 1
	}
	if len(args) > 0 && args[0] == "info" {
		out := os.Getenv(fakeRuntimeInfoEnv)
		if out == "" {
			out = `{"NCPU":14,"MemTotal":17179869184,"MemoryLimit":true}`
		}
		_, _ = fmt.Fprintln(os.Stdout, out)
		return 0
	}
	if len(args) >= 2 && args[0] == "inspect" {
		if runtimeError != "" {
			_, _ = fmt.Fprintln(os.Stderr, runtimeError)
			return 1
		}
		return fakeRuntimeContainerInspect(args, containerState)
	}
	if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
		return fakeRuntimeInspect(args, localBase)
	}
	if len(args) >= 2 && args[0] == "image" && args[1] == "untag" {
		return 0
	}
	if len(args) >= 1 && args[0] == "pull" {
		_, _ = fmt.Fprintln(os.Stderr, "network unreachable")
		return 1
	}
	if len(args) >= 1 && args[0] == "build" {
		if err := writeFakeIIDFile(args, "sha256:specialized"); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "writing fake iidfile: %v\n", err)
			return 1
		}
		return 0
	}
	if len(args) >= 1 && args[0] == "rmi" {
		return 0
	}
	if len(args) >= 1 && args[0] == "rm" {
		return 0
	}
	if len(args) >= 1 && args[0] == "exec" && containerState == "exited" {
		_, _ = fmt.Fprintln(os.Stderr, "container is not running")
		return 1
	}
	if len(args) >= 1 && args[0] == "stats" {
		_, _ = fmt.Fprintln(os.Stdout, `{"Name":"md-one","CPUPerc":"1.5%","MemUsage":"10MiB / 1GiB","MemPerc":"1%","PIDs":"3","NetIO":"2kB / 3kB","BlockIO":"4kB / 5kB"}`)
		return 0
	}
	if len(args) >= 2 && args[0] == "manifest" && args[1] == "inspect" {
		_, _ = fmt.Fprintln(os.Stdout, `{"manifests":[{"digest":"sha256:remote","platform":{"architecture":"amd64","os":"linux"}}]}`)
		return 0
	}
	if len(args) >= 1 && args[0] == "logs" {
		_, _ = fmt.Fprintln(os.Stdout, "[start.sh] ERROR: md startup is missing sshd, requested by md start")
		return 0
	}
	if len(args) >= 1 && args[0] == "builder" {
		return 0
	}
	_, _ = fmt.Fprintf(os.Stderr, "unexpected command: %s\n", strings.Join(args, " "))
	return 1
}

func writeFakeIIDFile(args []string, imageID string) error {
	for i, arg := range args {
		if arg == "--iidfile" && i+1 < len(args) {
			return os.WriteFile(args[i+1], []byte(imageID+"\n"), 0o600) //nolint:gosec // test path comes from private temp dir.
		}
		if path, ok := strings.CutPrefix(arg, "--iidfile="); ok {
			return os.WriteFile(path, []byte(imageID+"\n"), 0o600) //nolint:gosec // test path comes from private temp dir.
		}
	}
	return nil
}

func fakeRuntimeContainerInspect(args []string, state string) int {
	if raw, ok := strings.CutPrefix(state, "raw:"); ok {
		_, _ = fmt.Fprintln(os.Stdout, raw)
		return 0
	}
	if state == "" {
		state = "running"
	}
	if len(args) == 4 && args[1] == "md-test" && args[2] == "--format" && args[3] == "{{.Os}}/{{.Architecture}}" {
		_, _ = fmt.Fprintln(os.Stdout, "linux/amd64")
		return 0
	}
	if len(args) == 2 {
		_, _ = fmt.Fprintf(os.Stdout, `[{"Name":%q,"Id":"ctr","Image":"sha256:image","Platform":"linux","Config":{"Image":"base:latest","Labels":{}},"State":{"Status":%q}}]`+"\n", "/"+args[1], state)
		return 0
	}
	_, _ = fmt.Fprintf(os.Stderr, "unexpected inspect command: %s\n", strings.Join(args, " "))
	return 1
}

func appendFakeCommandLog(logPath string, args []string) error {
	if logPath == "" {
		return errors.New("missing fake runtime log path")
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // test log path comes from t.TempDir.
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(f, strings.Join(args, " ")); err != nil {
		return errors.Join(err, f.Close())
	}
	return f.Close()
}

func fakeRuntimeInspect(args []string, localBase bool) int {
	argLine := strings.Join(args, " ")
	if strings.Contains(argLine, "md-specialized-test") && strings.Contains(argLine, "{{.Id}}") {
		_, _ = fmt.Fprintln(os.Stdout, "sha256:specialized")
		return 0
	}
	if strings.Contains(argLine, "{{.Id}}") {
		if localBase {
			_, _ = fmt.Fprintln(os.Stdout, "sha256:local")
			return 0
		}
		return 1
	}
	if strings.Contains(argLine, "{{index .RepoDigests 0}}") {
		if localBase {
			_, _ = fmt.Fprintln(os.Stdout, "ghcr.io/caic-xyz/md-user@sha256:local")
			return 0
		}
		return 1
	}
	if strings.Contains(argLine, "md.version") {
		return 0
	}
	_, _ = fmt.Fprintf(os.Stderr, "unexpected image inspect command: %s\n", argLine)
	return 1
}

func TestBaseImageIsLocal(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	logger := logtest.New(t)
	env := []string{
		fakeRuntimeEnv + "=1",
		fakeRuntimeLogEnv + "=" + filepath.Join(t.TempDir(), "runtime.log"),
	}
	present := testRuntime(t, exe, logger, append(slices.Clone(env), fakeRuntimeLocalBaseEnv+"=1"))
	missing := testRuntime(t, exe, logger, append(slices.Clone(env), fakeRuntimeLocalBaseEnv+"=0"))
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		for _, image := range []string{
			"md-user-local",
			"md-user-local:latest",
			"md-user-local@sha256:0123456789abcdef",
			"ubuntu:latest",
			"myteam/image:latest",
		} {
			if !present.BaseImageIsLocal(t.Context(), image) {
				t.Errorf("BaseImageIsLocal(%q) = false, want true", image)
			}
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		for _, image := range []string{"ubuntu:latest", "md-user-local:latest", "myteam/image:latest"} {
			if missing.BaseImageIsLocal(t.Context(), image) {
				t.Errorf("BaseImageIsLocal(%q) = true, want false", image)
			}
		}
		for _, image := range []string{"docker.io/library/ubuntu:latest", "ghcr.io/caic-xyz/md-user:latest", "localhost:5000/md-user:latest"} {
			if present.BaseImageIsLocal(t.Context(), image) {
				t.Errorf("BaseImageIsLocal(%q) = true, want false", image)
			}
		}
	})
}

func TestRscFS(t *testing.T) {
	t.Parallel()
	t.Run("root_Dockerfile", func(t *testing.T) {
		t.Parallel()
		if _, err := rscFS.ReadFile("rsc/root/Dockerfile"); err != nil {
			t.Fatalf("embedded rsc/root/Dockerfile not found: %v", err)
		}
	})
	t.Run("user_Dockerfile", func(t *testing.T) {
		t.Parallel()
		if _, err := rscFS.ReadFile("rsc/user/Dockerfile"); err != nil {
			t.Fatalf("embedded rsc/user/Dockerfile not found: %v", err)
		}
		if _, err := rscFS.ReadFile("rsc/specialized/root/start.sh"); err != nil {
			t.Fatalf("embedded rsc/specialized/root/start.sh not found: %v", err)
		}
	})
}

//
