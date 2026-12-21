// Copyright 2025 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Tests for client.go

package md

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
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
	"testing/synctest"
	"time"

	"github.com/caic-xyz/md/containers"
	"github.com/caic-xyz/md/containers/containerstest"
	"github.com/caic-xyz/md/internal/logtest"
)

const (
	// fakeCacheToolEnv makes the test binary act as runFakeCacheTool with its value.
	fakeCacheToolEnv        = "MD_TEST_FAKE_CACHE_TOOL"
	fakeRuntimeEnv          = "MD_TEST_FAKE_RUNTIME"
	fakeRuntimeErrorEnv     = "MD_TEST_FAKE_RUNTIME_ERROR"
	fakeRuntimeInfoEnv      = "MD_TEST_FAKE_RUNTIME_INFO"
	fakeRuntimeStateEnv     = "MD_TEST_FAKE_RUNTIME_STATE"
	fakeRuntimeStoreEnv     = "MD_TEST_FAKE_RUNTIME_STORE"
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
	// Each fake runtime keeps its own image store unless the test seeded one.
	if os.Getenv(fakeRuntimeStoreEnv) == "" && !slices.ContainsFunc(env, func(e string) bool { return strings.HasPrefix(e, fakeRuntimeStoreEnv+"=") }) {
		env = append(env, fakeRuntimeStoreEnv+"="+filepath.Join(t.TempDir(), "store.json"))
	}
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

// runFakeCacheTool prints dir, or the working directory when dir is ".", the
// way host tools report their cache: colored unless NO_COLOR is set, and with a
// store version when run as pnpm. It fails when run as npm.
func runFakeCacheTool(dir string) int {
	if dir == "." {
		wd, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		dir = wd
	}
	switch strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") {
	case "npm":
		return 1
	case "pnpm":
		dir += "/v11"
	}
	if os.Getenv("NO_COLOR") == "" {
		dir = "\x1b[36m" + dir + "\x1b[39m"
	}
	fmt.Println(dir)
	return 0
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
	if dir := os.Getenv(fakeCacheToolEnv); dir != "" {
		os.Exit(runFakeCacheTool(dir))
	}
	if os.Getenv(fakeRuntimeEnv) == "1" {
		os.Exit(runFakeRuntime(os.Args[1:], os.Getenv(fakeRuntimeLogEnv), os.Getenv(fakeRuntimeStoreEnv), os.Getenv(fakeRuntimeStateEnv), os.Getenv(fakeRuntimeErrorEnv)))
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
	// Process creation dominates the suite's runtime on Windows. A shared
	// identity saves configuring each repository, and disabling automatic
	// maintenance saves a process per commit, fetch, merge, and push.
	const gitConfig = "[user]\n\tname = Test\n\temail = test@test\n" +
		"[maintenance]\n\tauto = false\n" +
		"[core]\n\tfsync = none\n"
	if err := os.WriteFile(config, []byte(gitConfig), 0o600); err != nil {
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
				c, err := New(t.Context(), logtest.New(t), nil)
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
			if _, err := New(t.Context(), nil, nil); err == nil {
				t.Fatal("expected error for nil logger")
			}
		})
		t.Run("canceled_discovery", func(t *testing.T) {
			t.Setenv("DOCKER_BUILDKIT", "")
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := New(ctx, logtest.New(t), nil); !errors.Is(err, context.Canceled) {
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
	caches := WellKnownCaches()
	if len(caches) == 0 {
		t.Fatal("WellKnownCaches must not be empty")
	}
	if !slices.IsSortedFunc(caches, func(a, b WellKnownCache) int { return strings.Compare(a.Name, b.Name) }) {
		t.Error("WellKnownCaches must be sorted by name")
	}
	for i := range caches {
		c := &caches[i]
		if c.Description == "" {
			t.Errorf("%s: Description is empty", c.Name)
		}
		if len(c.mounts) == 0 {
			t.Errorf("%s: no mounts", c.Name)
		}
		for _, m := range c.mounts {
			if m.Name == "" {
				t.Errorf("%s: CacheMount.Name is empty", c.Name)
			}
			if !strings.HasPrefix(m.HostPath, "~/") {
				t.Errorf("%s %q: HostPath should start with ~/; got %q", c.Name, m.Name, m.HostPath)
			}
			if !strings.HasPrefix(m.ContainerPath, "/home/user/") {
				t.Errorf("%s %q: ContainerPath should start with /home/user/; got %q", c.Name, m.Name, m.ContainerPath)
			}
		}
	}
}

func TestToolCacheDir(t *testing.T) { //nolint:tparallel // a sibling subtest uses t.Setenv, which cannot run under a parallel parent.
	t.Run("absolute output", func(t *testing.T) {
		t.Parallel()
		p, err := toolCacheDir(t.Context(), "go", "env", "GOCACHE")
		if err != nil {
			t.Fatalf("toolCacheDir: %v", err)
		}
		if !filepath.IsAbs(p) {
			t.Errorf("toolCacheDir() = %q, want an absolute path", p)
		}
	})

	t.Run("color forced by the host", func(t *testing.T) {
		want := filepath.ToSlash(t.TempDir())
		t.Setenv(fakeCacheToolEnv, want)
		t.Setenv("NO_COLOR", "")
		p, err := toolCacheDir(t.Context(), testExecutablePath)
		if err != nil {
			t.Fatalf("toolCacheDir: %v", err)
		}
		if p != want {
			t.Errorf("toolCacheDir() = %q, want %q", p, want)
		}
	})

	t.Run("ignores the working directory", func(t *testing.T) {
		home, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv(fakeCacheToolEnv, ".")
		t.Chdir(t.TempDir())
		p, err := toolCacheDir(t.Context(), testExecutablePath)
		if err != nil {
			t.Fatalf("toolCacheDir: %v", err)
		}
		if want := filepath.ToSlash(home); p != want {
			t.Errorf("tool ran in %q, want the home directory %q", p, want)
		}
	})

	t.Run("tool not installed", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		if _, err := toolCacheDir(t.Context(), "go", "env", "GOCACHE"); !errors.Is(err, errToolNotInstalled) {
			t.Errorf("toolCacheDir() error = %v, want errToolNotInstalled", err)
		}
	})

	t.Run("unexpected output", func(t *testing.T) {
		t.Parallel()
		if _, err := toolCacheDir(t.Context(), "go", "env", "MD_TEST_NO_SUCH_VAR"); err == nil {
			t.Fatal("toolCacheDir() error = nil, want an error for empty output")
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := toolCacheDir(ctx, "go", "env", "GOCACHE"); err == nil {
			t.Fatal("toolCacheDir() error = nil, want a context error")
		}
	})
}

func TestWellKnownCache(t *testing.T) { //nolint:tparallel // a subtest uses t.Setenv, which cannot run under a parallel parent.
	t.Run("ContainerPaths", func(t *testing.T) {
		t.Parallel()
		caches := WellKnownCaches()
		i := slices.IndexFunc(caches, func(c WellKnownCache) bool { return c.Name == "cargo" })
		want := []string{"/home/user/.cargo/registry", "/home/user/.cargo/git"}
		if got := caches[i].ContainerPaths(); !slices.Equal(got, want) {
			t.Errorf("ContainerPaths() = %v, want %v", got, want)
		}
	})
	t.Run("Resolve", func(t *testing.T) {
		bin := t.TempDir()
		suffix := ""
		if runtime.GOOS == "windows" {
			suffix = ".exe"
		}
		// bun and uv are absent; pip3 stands in for pip; npm fails.
		for _, tool := range []string{"go", "npm", "pip3", "pnpm"} {
			if err := linkOrCopyExecutable(testExecutablePath, filepath.Join(bin, tool+suffix)); err != nil {
				t.Fatal(err)
			}
		}
		dir := filepath.ToSlash(t.TempDir())
		t.Setenv("PATH", bin)
		t.Setenv(fakeCacheToolEnv, dir)
		want := map[string]string{
			"android-keys": "~/.android",
			"bun":          "~/.bun/install/cache",
			"cargo":        "~/.cargo/registry",
			"go-mod":       dir,
			"gradle":       "~/.gradle/caches",
			"maven":        "~/.m2/repository",
			"npm":          "~/.npm",
			"pip":          dir,
			"pnpm":         dir,
			"uv":           "~/.cache/uv",
		}
		caches := WellKnownCaches()
		for i := range caches {
			c := &caches[i]
			mounts, err := c.Resolve(t.Context())
			if (err != nil) != (c.Name == "npm") {
				t.Errorf("%s: Resolve() error = %v, want an error only for npm", c.Name, err)
			}
			if got := mounts[0].HostPath; got != want[c.Name] {
				t.Errorf("%s: host path = %q, want %q", c.Name, got, want[c.Name])
			}
		}
	})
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
		c, err := newClient(t.Context(), home, logger, testRuntime(t, "docker", logger, nil))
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
		c, err := newClient(t.Context(), home, logger, testRuntime(t, "docker", logger, nil))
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
		c, err := newClient(t.Context(), home, logger, testRuntime(t, "docker", logger, nil))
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
		t.Run("other_process", func(t *testing.T) {
			t.Parallel()
			// Two clients sharing a config directory stand in for two md processes.
			home := t.TempDir()
			logger := logtest.New(t)
			holder, err := newClient(t.Context(), home, logger, testRuntime(t, "docker", logger, nil))
			if err != nil {
				t.Fatal(err)
			}
			waiter, err := newClient(t.Context(), home, logger, testRuntime(t, "docker", logger, nil))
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
		t.Run("same_process", func(t *testing.T) {
			t.Parallel()
			// A waiter gives up on its context while another operation of the
			// same client holds the lock, as behind a stalled base image pull.
			logger := logtest.New(t)
			c, err := newClient(t.Context(), t.TempDir(), logger, testRuntime(t, "docker", logger, nil))
			if err != nil {
				t.Fatal(err)
			}
			if err := c.lockBuild(t.Context(), io.Discard, false); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			t.Cleanup(cancel)
			var out strings.Builder
			if err := c.lockBuild(ctx, &out, false); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("lockBuild while held = %v, want %v", err, context.DeadlineExceeded)
			}
			if !strings.Contains(out.String(), "Waiting for another image build or launch") {
				t.Errorf("output = %q, want wait notice", out.String())
			}
			c.unlockBuild(t.Context())
			if err := c.lockBuild(t.Context(), io.Discard, false); err != nil {
				t.Fatalf("lockBuild after release: %v", err)
			}
			c.unlockBuild(t.Context())
		})
	})
	t.Run("BuildImage", func(t *testing.T) {
		t.Parallel()
		t.Run("build_lock_scope", func(t *testing.T) {
			t.Parallel()
			// Two clients sharing a config directory stand in for two md processes.
			home := t.TempDir()
			logger := logtest.New(t)
			rt := &buildImageRuntime{
				FakeRuntime: &containerstest.FakeRuntime{},
				building:    make(chan struct{}),
				pruning:     make(chan struct{}),
				release:     make(chan struct{}),
			}
			builder, err := newClient(t.Context(), home, logger, rt)
			if err != nil {
				t.Fatal(err)
			}
			other, err := newClient(t.Context(), home, logger, testRuntime(t, "docker", logger, nil))
			if err != nil {
				t.Fatal(err)
			}
			buildDone := make(chan error, 1)
			go func() {
				buildDone <- builder.BuildImage(t.Context(), io.Discard, io.Discard, PlatformDefault)
			}()
			select {
			case <-rt.building:
			case err := <-buildDone:
				t.Fatalf("BuildImage did not reach the image build: %v", err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			t.Cleanup(cancel)
			if err := other.lockBuild(ctx, io.Discard, false); err != nil {
				t.Fatalf("lockBuild during image build: %v", err)
			}
			other.unlockBuild(t.Context())
			rt.release <- struct{}{}
			select {
			case <-rt.pruning:
			case err := <-buildDone:
				t.Fatalf("BuildImage did not reach the builder cache prune: %v", err)
			}
			ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
			t.Cleanup(cancel)
			if err := other.lockBuild(ctx, io.Discard, false); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("lockBuild during builder cache prune = %v, want %v", err, context.DeadlineExceeded)
			}
			rt.release <- struct{}{}
			if err := <-buildDone; err != nil {
				t.Fatal(err)
			}
			if err := other.lockBuild(t.Context(), io.Discard, false); err != nil {
				t.Fatalf("lockBuild after BuildImage: %v", err)
			}
			other.unlockBuild(t.Context())
		})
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
			specialized := func(id string, tags ...string) *containerstest.Image {
				return &containerstest.Image{ID: id, Tags: tags, Labels: map[string]string{"md.image_type": imageTypeSpecialized, createdLabel: "1"}}
			}
			rt := &pruneInspectRuntime{FakeRuntime: &containerstest.FakeRuntime{}}
			rt.Add(specialized("sha256:current", "md-specialized-current"))
			old := specialized("sha256:old")
			old.Labels["org.opencontainers.image.source"] = mdSourceURL
			rt.Add(old)
			rt.Add(&containerstest.Image{ID: "sha256:snapshot", Labels: map[string]string{"md.image_type": imageTypeForkSnapshot, createdLabel: "1"}})
			rt.Add(specialized("sha256:inuse"))
			recent := specialized("sha256:recent")
			recent.Labels[createdLabel] = strconv.FormatInt(time.Now().Unix(), 10)
			rt.Add(recent)
			rt.Add(&containerstest.Image{ID: "sha256:base", Labels: map[string]string{"org.opencontainers.image.source": mdSourceURL}})
			rt.Add(&containerstest.Image{ID: "sha256:unrelated", Tags: []string{"debian:stable"}})
			rt.Store.Containers = []containerstest.Container{{ID: "ctr-inuse", Name: "md-inuse", ImageID: "sha256:inuse", State: "exited"}}
			c, err := newClient(t.Context(), t.TempDir(), logtest.New(t), rt)
			if err != nil {
				t.Fatal(err)
			}
			var stdout strings.Builder
			removed, err := c.PruneImages(t.Context(), &stdout, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"md-specialized-current", "sha256:base", "sha256:old", "sha256:snapshot"}; !slices.Equal(removed, want) {
				t.Errorf("removed = %v, want %v", removed, want)
			}
			// Each image is removed once: a second rmi would fail and warn.
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want no warnings", stdout.String())
			}
			remaining := make([]string, 0, len(rt.Store.Images))
			for _, img := range rt.Store.Images {
				remaining = append(remaining, img.ID)
			}
			if want := []string{"sha256:inuse", "sha256:recent", "sha256:unrelated"}; !slices.Equal(remaining, want) {
				t.Errorf("remaining images = %v, want %v", remaining, want)
			}
			if rt.inspections != 1 {
				t.Errorf("image inspections = %d, want one for all candidates", rt.inspections)
			}
		})
		t.Run("vanished", func(t *testing.T) {
			t.Parallel()
			// Another process removes sha256:gone between the listing and the
			// inspection; the other candidates are still pruned.
			rt := &pruneInspectRuntime{FakeRuntime: &containerstest.FakeRuntime{}, vanish: "sha256:gone"}
			for _, id := range []string{"sha256:first", "sha256:gone", "sha256:last"} {
				rt.Add(&containerstest.Image{ID: id, Labels: map[string]string{"md.image_type": imageTypeSpecialized, createdLabel: "1"}})
			}
			c, err := newClient(t.Context(), t.TempDir(), logtest.New(t), rt)
			if err != nil {
				t.Fatal(err)
			}
			removed, err := c.PruneImages(t.Context(), io.Discard, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"sha256:first", "sha256:last"}; !slices.Equal(removed, want) {
				t.Errorf("removed = %v, want %v", removed, want)
			}
			if rt.inspections != 1 {
				t.Errorf("image inspections = %d, want 1", rt.inspections)
			}
		})
		t.Run("vanished_container", func(t *testing.T) {
			t.Parallel()
			// Another process removes ctr-gone between the container listing
			// and its inspection; its image is no longer in use.
			rt := &pruneInspectRuntime{FakeRuntime: &containerstest.FakeRuntime{}, vanishContainer: "ctr-gone"}
			for _, id := range []string{"sha256:free", "sha256:inuse"} {
				rt.Add(&containerstest.Image{ID: id, Labels: map[string]string{"md.image_type": imageTypeSpecialized, createdLabel: "1"}})
			}
			rt.Store.Containers = []containerstest.Container{
				{ID: "ctr-gone", Name: "md-gone", ImageID: "sha256:free", State: "exited"},
				{ID: "ctr-inuse", Name: "md-inuse", ImageID: "sha256:inuse", State: "exited"},
			}
			c, err := newClient(t.Context(), t.TempDir(), logtest.New(t), rt)
			if err != nil {
				t.Fatal(err)
			}
			removed, err := c.PruneImages(t.Context(), io.Discard, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{"sha256:free"}; !slices.Equal(removed, want) {
				t.Errorf("removed = %v, want %v", removed, want)
			}
			if rt.Store.Image("sha256:inuse") == nil {
				t.Error("image of a remaining container removed")
			}
		})
		t.Run("inspect_error", func(t *testing.T) {
			t.Parallel()
			// An inspection that reports no image is a runtime failure, not
			// an empty prune.
			rt := &pruneInspectRuntime{FakeRuntime: &containerstest.FakeRuntime{}, inspectErr: errors.New("daemon unreachable")}
			rt.Add(&containerstest.Image{ID: "sha256:old", Labels: map[string]string{"md.image_type": imageTypeSpecialized, createdLabel: "1"}})
			c, err := newClient(t.Context(), t.TempDir(), logtest.New(t), rt)
			if err != nil {
				t.Fatal(err)
			}
			removed, err := c.PruneImages(t.Context(), io.Discard, io.Discard)
			if !errors.Is(err, rt.inspectErr) || removed != nil {
				t.Fatalf("PruneImages = %v, %v; want inspection error", removed, err)
			}
			if rt.Store.Image("sha256:old") == nil {
				t.Error("image removed despite the failed inspection")
			}
		})
		for _, operation := range []string{"Fork", "Launch"} {
			t.Run(operation, func(t *testing.T) {
				t.Parallel()
				const baseImage = "local/launch-test:v1"
				name := userImageName(baseImage, activeCacheKey(nil, ""), PlatformLinuxAMD64.String())
				c, original := newImageDecisionTestClient(t, name, testBaseImage(baseImage, true))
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
				if original.Store.Image(name) != nil {
					t.Fatal("pruning did not resume after failed container creation")
				}
			})
		}
	})
	t.Run("ensureSSH", func(t *testing.T) {
		t.Parallel()
		t.Run("retry", func(t *testing.T) {
			t.Parallel()
			c, _ := newImageDecisionTestClient(t, "", testBaseImage("local/ssh-test:v1", true))
			// A file where ~/.ssh belongs makes setup fail.
			sshDir := filepath.Join(c.Home, ".ssh")
			if err := os.WriteFile(sshDir, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := c.ensureSSH(io.Discard); err == nil {
				t.Fatal("ensureSSH succeeded with ~/.ssh as a file")
			}
			if err := os.Remove(sshDir); err != nil {
				t.Fatal(err)
			}
			if err := c.ensureSSH(io.Discard); err != nil {
				t.Fatalf("ensureSSH after the failure was fixed: %v", err)
			}
			if _, err := os.Stat(c.UserKeyPath); err != nil {
				t.Fatal(err)
			}
		})
		t.Run("lazy", func(t *testing.T) {
			t.Parallel()
			const baseImage = "local/ssh-test:v1"
			c, _ := newImageDecisionTestClient(t, "", testBaseImage(baseImage, true))
			homeFiles := func() []string {
				var files []string
				err := filepath.WalkDir(c.Home, func(p string, d os.DirEntry, err error) error {
					if err != nil {
						return err
					}
					if !d.IsDir() {
						rel, err := filepath.Rel(c.Home, p)
						files = append(files, filepath.ToSlash(rel))
						return err
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				return files
			}
			if _, err := c.List(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := c.PruneImages(t.Context(), io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			if got, want := homeFiles(), []string{".config/md/build.lock"}; !slices.Equal(got, want) {
				t.Fatalf("files after New, List, and PruneImages = %v, want %v", got, want)
			}
			// Invalid input fails before creating SSH material.
			if _, err := c.Warmup(t.Context(), io.Discard, io.Discard, &WarmupOpts{BaseImage: baseImage, Platform: "linux/s390x"}); err == nil || !strings.Contains(err.Error(), "s390x") {
				t.Fatalf("Warmup = %v, want unsupported platform error", err)
			}
			ct, err := c.Container()
			if err != nil {
				t.Fatal(err)
			}
			if err := ct.Launch(t.Context(), io.Discard, io.Discard, &StartOpts{BaseImage: baseImage, Caches: []CacheMount{{Name: "Bad"}}}); err == nil || !strings.Contains(err.Error(), "is invalid") {
				t.Fatalf("Launch = %v, want invalid cache name error", err)
			}
			if got, want := homeFiles(), []string{".config/md/build.lock"}; !slices.Equal(got, want) {
				t.Fatalf("files after invalid Warmup and Launch = %v, want %v", got, want)
			}
			var stdout strings.Builder
			if _, err := c.Warmup(t.Context(), &stdout, io.Discard, &WarmupOpts{BaseImage: baseImage, Platform: PlatformLinuxAMD64.String(), Quiet: true}); err != nil {
				t.Fatal(err)
			}
			want := []string{
				".config/md/authorized_keys",
				".config/md/build.lock",
				".config/md/ssh_host_ed25519_key",
				".config/md/ssh_host_ed25519_key.pub",
				".ssh/config",
				".ssh/md",
				".ssh/md.pub",
			}
			if got := homeFiles(); !slices.Equal(got, want) {
				t.Fatalf("files after Warmup = %v, want %v", got, want)
			}
			if info, err := os.Stat(filepath.Join(c.Home, ".ssh", "config.d")); err != nil || !info.IsDir() {
				t.Fatalf("~/.ssh/config.d after Warmup: %v", err)
			}
			if n := strings.Count(stdout.String(), "- Generating "); n != 2 {
				t.Errorf("Warmup reported %d generated keys, want 2:\n%s", n, stdout.String())
			}
		})
	})
	t.Run("Warmup", func(t *testing.T) {
		t.Parallel()
		t.Run("server_info_error", func(t *testing.T) {
			t.Parallel()
			c, rt := newImageDecisionTestClient(t, "md-specialized-test", testBaseImage("base", false))
			rt.infoErr = errors.New("server offline")
			built, err := c.Warmup(t.Context(), io.Discard, io.Discard, &WarmupOpts{BaseImage: "base"})
			if err == nil || !strings.Contains(err.Error(), "server offline") || built || rt.builds != 0 {
				t.Fatalf("Warmup = %t, %v; builds = %d; want server error without a build", built, err, rt.builds)
			}
		})

		t.Run("remote_update_during_cached_digest", func(t *testing.T) {
			t.Parallel()
			const baseImage = "ghcr.io/caic-xyz/md-user:latest"
			name := userImageName(baseImage, activeCacheKey(nil, ""), PlatformLinuxAMD64.String())
			c, rt := newImageDecisionTestClient(t, name, testBaseImage(baseImage, false))
			c.DigestCacheTTL = 6 * time.Hour
			c.digestCache = make(map[string]remoteDigestEntry)
			rt.Store.Image(name).Labels["md.base_manifest_digest"] = "sha256:old"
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
			if got := rt.Store.Image(name).Labels["md.base_manifest_digest"]; got != "sha256:new" {
				t.Fatalf("built manifest = %q, want updated registry digest", got)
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
				c, rt := newImageDecisionTestClient(t, name, testBaseImage(baseImage, true))
				opts := &WarmupOpts{BaseImage: baseImage, Platform: PlatformLinuxAMD64.String(), Quiet: true}
				if built, err := c.Warmup(t.Context(), io.Discard, io.Discard, opts); err != nil || built {
					t.Fatalf("initial Warmup = %t, %v; want current image", built, err)
				}
				switch change {
				case "deleted":
					if _, err := rt.Run(t.Context(), "", "rmi", name); err != nil {
						t.Fatal(err)
					}
				case "pruned":
					removed, err := c.PruneImages(t.Context(), io.Discard, io.Discard)
					if err != nil || !slices.Equal(removed, []string{name}) {
						t.Fatalf("PruneImages = %v, %v; want image removed", removed, err)
					}
				case "retagged":
					replacement := *rt.Store.Image(name)
					replacement.ID = "sha256:replacement"
					replacement.Labels = maps.Clone(replacement.Labels)
					replacement.Labels["md.context_sha"] = "stale-context"
					rt.Add(&replacement)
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
		c, rt := newImageDecisionTestClient(t, imageName, testBaseImage(baseImage, true))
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
		if err := c.ensureSSH(io.Discard); err != nil {
			t.Fatal(err)
		}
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

	t.Run("replaced_images", func(t *testing.T) {
		t.Parallel()
		const (
			imageName = "md-specialized-test"
			baseImage = "ghcr.io/caic-xyz/md-user:latest"
		)
		// A pull moves the base tag to sha256:new-base and the build moves
		// imageName from sha256:specialized to sha256:rebuilt.
		tests := []struct {
			name string
			// release, when set, is a second tag on the old base.
			release string
			// container, when set, is the ID of an image a container uses.
			container string
			want      []string
		}{
			{name: "removed", want: []string{"sha256:new-base", "sha256:rebuilt"}},
			{name: "base_tagged", release: "ghcr.io/caic-xyz/md-user:v0.22.1", want: []string{"sha256:new-base", "sha256:old-base", "sha256:rebuilt"}},
			{name: "base_in_use", container: "sha256:old-base", want: []string{"sha256:new-base", "sha256:old-base", "sha256:rebuilt"}},
		}
		// Docker's untag of the stale specialized tag already deletes an
		// unused image; Podman's keeps it for the build to remove.
		for _, kind := range []containers.RuntimeName{containers.RuntimeDocker, containers.RuntimePodman} {
			for _, tt := range tests {
				t.Run(string(kind)+"/"+tt.name, func(t *testing.T) {
					t.Parallel()
					base := &containerstest.Image{ID: "sha256:old-base", Tags: []string{baseImage}, RepoDigests: []string{"ghcr.io/caic-xyz/md-user@sha256:old-base"}, Architecture: "amd64"}
					if tt.release != "" {
						base.Tags = append(base.Tags, tt.release)
					}
					c, rt := newImageDecisionTestClient(t, imageName, base)
					rt.Kind = kind
					if tt.container != "" {
						rt.Store.Containers = []containerstest.Container{{ID: "ctr", Name: "md-ctr", ImageID: tt.container, State: "exited"}}
					}
					rt.buildID = "sha256:rebuilt"
					rt.pulledBaseID = "sha256:new-base"
					rt.pulledBaseDigest = "ghcr.io/caic-xyz/md-user@sha256:new-base"
					rt.remoteManifest = "sha256:new-manifest"

					imageID, err := c.buildSpecializedImage(t.Context(), io.Discard, io.Discard, imageName, baseImage, PlatformLinuxAMD64.String(), nil, nil, true, false)
					if err != nil {
						t.Fatalf("buildSpecializedImage: %v", err)
					}
					if imageID != "sha256:rebuilt" {
						t.Fatalf("imageID = %q, want sha256:rebuilt", imageID)
					}
					remaining := make([]string, 0, len(rt.Store.Images))
					for _, img := range rt.Store.Images {
						remaining = append(remaining, img.ID)
					}
					slices.Sort(remaining)
					if !slices.Equal(remaining, tt.want) {
						t.Errorf("remaining images = %v, want %v", remaining, tt.want)
					}
					if tt.release != "" {
						if img := rt.Store.Image(tt.release); img == nil || img.ID != "sha256:old-base" {
							t.Errorf("%s = %v, want sha256:old-base", tt.release, img)
						}
					}
				})
			}
		}
	})
	t.Run("removes_stale_tag_if_harness_install_fails_after_base_pull", func(t *testing.T) {
		t.Parallel()
		const (
			imageName = "md-specialized-test"
			baseImage = "ghcr.io/caic-xyz/md-user:latest"
		)
		c, rt := newImageDecisionTestClient(t, imageName, &containerstest.Image{ID: "sha256:old-base", Tags: []string{baseImage}, RepoDigests: []string{"ghcr.io/caic-xyz/md-user@sha256:old-base"}, Architecture: "amd64"})
		rt.pulledBaseID = "sha256:new-base"
		rt.pulledBaseDigest = "ghcr.io/caic-xyz/md-user@sha256:new-base"
		rt.buildErr = errors.New("harness install failed")
		_, err := c.buildSpecializedImage(t.Context(), io.Discard, io.Discard, imageName, baseImage, PlatformLinuxAMD64.String(), nil, nil, true, false)
		if err == nil {
			t.Fatal("build succeeded, want harness install failure")
		}
		if img := rt.Store.Image(imageName); img != nil {
			t.Errorf("%s still names %s, want stale tag removed", imageName, img.ID)
		}
	})

	t.Run("stalled_pull_uses_local_copy", func(t *testing.T) { //nolint:paralleltest // Sibling subtests use t.Setenv.
		synctest.Test(t, func(t *testing.T) {
			const baseImage = "ghcr.io/caic-xyz/md-user:latest"
			name := userImageName(baseImage, activeCacheKey(nil, ""), PlatformLinuxAMD64.String())
			c, rt := newImageDecisionTestClient(t, "", testBaseImage(baseImage, false))
			if err := c.ensureSSH(io.Discard); err != nil {
				t.Fatal(err)
			}
			rt.pullStalls = true
			start := time.Now()
			var stdout strings.Builder
			id, err := c.buildSpecializedImage(t.Context(), &stdout, io.Discard, name, baseImage, PlatformLinuxAMD64.String(), nil, nil, false, false)
			if err != nil || id != "sha256:specialized" {
				t.Fatalf("buildSpecializedImage = %q, %v; want build from the local base", id, err)
			}
			if d := time.Since(start); d != basePullTimeout {
				t.Errorf("pull gave up after %s, want %s", d, basePullTimeout)
			}
			if !strings.Contains(stdout.String(), "using local copy") {
				t.Errorf("stdout = %q, want local copy fallback warning", stdout.String())
			}
		})
	})

	t.Run("stalled_first_pull_waits_for_caller", func(t *testing.T) { //nolint:paralleltest // Sibling subtests use t.Setenv.
		synctest.Test(t, func(t *testing.T) {
			const baseImage = "ghcr.io/caic-xyz/other:latest"
			name := userImageName(baseImage, activeCacheKey(nil, ""), PlatformLinuxAMD64.String())
			c, rt := newImageDecisionTestClient(t, "", testBaseImage("ghcr.io/caic-xyz/md-user:latest", false))
			if err := c.ensureSSH(io.Discard); err != nil {
				t.Fatal(err)
			}
			rt.pullStalls = true
			// Without a local copy, a slow first pull is the only way to launch.
			ctx, cancel := context.WithTimeout(t.Context(), 2*basePullTimeout)
			t.Cleanup(cancel)
			if _, err := c.buildSpecializedImage(ctx, io.Discard, io.Discard, name, baseImage, PlatformLinuxAMD64.String(), nil, nil, true, false); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("buildSpecializedImage = %v, want caller deadline", err)
			}
			if ctx.Err() == nil {
				t.Error("pull gave up before the caller's deadline")
			}
		})
	})
}

func TestSameImageID(t *testing.T) {
	t.Parallel()
	const hex = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		for _, tt := range []struct {
			name, full, listed string
		}{
			{"docker_full", "sha256:" + hex, "sha256:" + hex},
			{"docker_short", "sha256:" + hex, hex[:12]},
			{"docker_prefixed_short", "sha256:" + hex, "sha256:" + hex[:12]},
			{"podman_full", hex, hex},
			{"podman_short", hex, hex[:12]},
			{"podman_inspect_docker_listing", hex, "sha256:" + hex},
		} {
			if !sameImageID(tt.full, tt.listed) {
				t.Errorf("%s: sameImageID(%q, %q) = false, want true", tt.name, tt.full, tt.listed)
			}
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		for _, tt := range []struct {
			name, full, listed string
		}{
			{"empty", "sha256:" + hex, ""},
			{"empty_prefixed", "sha256:" + hex, "sha256:"},
			{"other", "sha256:" + hex, "fedcba987654"},
			{"longer", hex[:12], hex},
		} {
			if sameImageID(tt.full, tt.listed) {
				t.Errorf("%s: sameImageID(%q, %q) = true, want false", tt.name, tt.full, tt.listed)
			}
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
			c, rt := newImageDecisionTestClient(t, imageName, testBaseImage(baseImage, tt.localBase))
			rt.Store.Image(imageName).Labels["md.base_manifest_digest"] = tt.storedManifest
			rt.remoteManifest = tt.remoteManifest

			got, err := c.currentImageID(t.Context(), imageName, baseImage, PlatformLinuxAMD64.String(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if (got == "") != tt.wantNeeded {
				t.Fatalf("currentImageID() = %q, want rebuild needed %t", got, tt.wantNeeded)
			}
			// Reporting a stale image leaves its tag for the rebuild to move.
			if img := rt.Store.Image(imageName); img == nil || img.ID != "sha256:specialized" {
				t.Fatalf("%s = %v, want sha256:specialized still tagged", imageName, img)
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
		c, original := newImageDecisionTestClient(t, name, testBaseImage(baseImage, true))
		rt := &retagRuntime{imageDecisionRuntime: original}
		c.Runtime = rt
		ct := &Container{Client: c}
		c.buildSem <- struct{}{}
		t.Cleanup(func() { <-c.buildSem })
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
			c, rt := newImageDecisionTestClient(t, name, testBaseImage(baseImage, true))
			if built, err := c.Warmup(t.Context(), io.Discard, io.Discard, &WarmupOpts{BaseImage: baseImage, Platform: PlatformLinuxAMD64.String()}); err != nil || built {
				t.Fatalf("Warmup = %t, %v; want current image", built, err)
			}
			if change == "pruned" {
				if _, err := c.PruneImages(t.Context(), io.Discard, io.Discard); err != nil {
					t.Fatal(err)
				}
			} else if change != "current" {
				if _, err := rt.Run(t.Context(), "", "rmi", name); err != nil {
					t.Fatal(err)
				}
			}
			ct := &Container{Client: c}
			c.buildSem <- struct{}{}
			t.Cleanup(func() { <-c.buildSem })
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
	if err := json.UnmarshalRead(req.Body, &want, json.RejectUnknownMembers(true)); err != nil {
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
			c, original := newImageDecisionTestClient(t, "", testBaseImage(baseImage, true))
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

// retagRuntime moves the image tag to another image immediately after the tag
// first resolves to an ID.
type retagRuntime struct {
	*imageDecisionRuntime

	tagInspections int
}

func (r *retagRuntime) Run(ctx context.Context, dir string, args ...string) (string, error) {
	image, format, ok := testImageInspectArgs(args)
	if !ok || image != r.imageName {
		return r.imageDecisionRuntime.Run(ctx, dir, args...)
	}
	if format != "{{.Id}}" {
		return "", errors.New("label inspection used the mutable image tag")
	}
	r.tagInspections++
	id, err := r.imageDecisionRuntime.Run(ctx, dir, args...)
	if err == nil && r.tagInspections == 1 {
		r.Add(&containerstest.Image{ID: "sha256:unchecked", Tags: []string{r.imageName}})
	}
	return id, err
}

// buildImageRuntime pauses the first base image build and the builder cache
// prune until the test sends on release.
type buildImageRuntime struct {
	*containerstest.FakeRuntime

	building chan struct{}
	pruning  chan struct{}
	release  chan struct{}
	builds   int
}

func (r *buildImageRuntime) Run(ctx context.Context, dir string, args ...string) (string, error) {
	if args[0] != "builder" {
		return r.FakeRuntime.Run(ctx, dir, args...)
	}
	close(r.pruning)
	if err := r.wait(ctx); err != nil {
		return "", err
	}
	return r.FakeRuntime.Run(ctx, dir, args...)
}

func (r *buildImageRuntime) RunOut(ctx context.Context, dir string, stdout, stderr io.Writer, args ...string) error {
	if args[0] != "build" {
		return r.FakeRuntime.RunOut(ctx, dir, stdout, stderr, args...)
	}
	r.builds++
	if r.builds > 1 {
		return nil
	}
	close(r.building)
	return r.wait(ctx)
}

func (r *buildImageRuntime) wait(ctx context.Context) error {
	select {
	case <-r.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// pruneInspectRuntime counts image inspections. Before the first one it
// removes vanish, as another process can between listing and inspection, and
// fails it with inspectErr when set.
type pruneInspectRuntime struct {
	*containerstest.FakeRuntime

	vanish string
	// vanishContainer is removed right before containers are inspected.
	vanishContainer string
	inspectErr      error
	inspections     int
}

func (r *pruneInspectRuntime) Run(ctx context.Context, dir string, args ...string) (string, error) {
	if len(args) > 1 && args[0] == "image" && args[1] == "inspect" {
		r.inspections++
		if r.vanish != "" {
			if _, err := r.FakeRuntime.Run(ctx, dir, "rmi", r.vanish); err != nil {
				return "", err
			}
			r.vanish = ""
		}
		if r.inspectErr != nil {
			return "", r.inspectErr
		}
	}
	if args[0] == "inspect" && r.vanishContainer != "" {
		// No runtime call is in flight: PruneImages runs commands in sequence.
		r.Store.Containers = slices.DeleteFunc(r.Store.Containers, func(c containerstest.Container) bool { return c.ID == r.vanishContainer })
		r.vanishContainer = ""
	}
	return r.FakeRuntime.Run(ctx, dir, args...)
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
		img := containerstest.Image{ID: "sha256:fork-snapshot", Tags: []string{args[len(args)-1]}, Labels: map[string]string{}}
		for i, a := range args {
			if a != "--change" {
				continue
			}
			if label, ok := strings.CutPrefix(args[i+1], "LABEL "); ok {
				k, v, _ := strings.Cut(label, "=")
				img.Labels[k] = v
			}
		}
		r.Add(&img)
		return img.ID, nil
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

// testBaseImage returns base image ref with ID sha256:base. A remote base
// carries the repository digest a pull records; a local one has none.
func testBaseImage(ref string, local bool) *containerstest.Image {
	img := &containerstest.Image{ID: "sha256:base", Tags: []string{ref}, Architecture: "amd64"}
	if !local {
		img.RepoDigests = []string{"ghcr.io/caic-xyz/md-user@sha256:base"}
	}
	return img
}

// newImageDecisionTestClient returns a client whose runtime holds base and,
// unless imageName is empty, a current specialized image tagged imageName
// built from it. The base is local when it has no repository digest.
func newImageDecisionTestClient(t *testing.T, imageName string, base *containerstest.Image) (*Client, *imageDecisionRuntime) {
	home := t.TempDir()
	rt := &imageDecisionRuntime{
		FakeRuntime: &containerstest.FakeRuntime{},
		imageName:   imageName,
		baseImage:   base.Tags[0],
		buildID:     "sha256:specialized",
		localBase:   len(base.RepoDigests) == 0,
	}
	rt.Add(base)
	c, err := newClient(t.Context(), home, logtest.New(t), rt)
	if err != nil {
		t.Fatal(err)
	}
	if imageName == "" {
		return c, rt
	}
	if err := c.ensureSSH(io.Discard); err != nil {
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
	baseDigest := base.ID
	if len(base.RepoDigests) != 0 {
		baseDigest = base.RepoDigests[0]
	}
	rt.Add(&containerstest.Image{
		ID:           rt.buildID,
		Tags:         []string{imageName},
		Architecture: "amd64",
		Labels: map[string]string{
			"md.base_digest": baseDigest,
			"md.context_sha": contextSHA,
			"md.image_type":  imageTypeSpecialized,
			createdLabel:     "1",
		},
	})
	return c, rt
}

// imageDecisionRuntime serves image state from the shared fake and adds the
// build, pull, server, and registry behavior specialized image decisions use.
type imageDecisionRuntime struct {
	*containerstest.FakeRuntime

	imageName string
	baseImage string
	// buildID is the ID of every image a build creates.
	buildID string
	infoErr error
	// remoteManifest is the registry's current base manifest digest.
	remoteManifest string
	localBase      bool
	// pulledBaseID and pulledBaseDigest, when set, describe the base image a
	// pull replaces the local one with.
	pulledBaseID     string
	pulledBaseDigest string
	// pullStalls makes a pull wait until its context ends, as when the
	// runtime cannot reach the registry.
	pullStalls          bool
	builds              int
	buildErr            error
	remoteManifestCalls int
}

func (r *imageDecisionRuntime) Run(ctx context.Context, dir string, args ...string) (string, error) {
	if args[0] == "pull" {
		if r.pullStalls {
			<-ctx.Done()
			return "", ctx.Err()
		}
		if r.pulledBaseID != "" {
			r.Add(&containerstest.Image{ID: r.pulledBaseID, Tags: []string{r.baseImage}, RepoDigests: []string{r.pulledBaseDigest}, Architecture: "amd64"})
		}
		return "", nil
	}
	return r.FakeRuntime.Run(ctx, dir, args...)
}

func (r *imageDecisionRuntime) RunOut(ctx context.Context, dir string, stdout, stderr io.Writer, args ...string) error {
	if args[0] == "pull" {
		_, err := r.Run(ctx, dir, args...)
		return err
	}
	if args[0] != "build" {
		return r.FakeRuntime.RunOut(ctx, dir, stdout, stderr, args...)
	}
	r.builds++
	if r.buildErr != nil {
		return r.buildErr
	}
	img, err := fakeBuildImage(args, r.buildID)
	if err != nil {
		return err
	}
	r.Add(&img)
	return nil
}

func (r *imageDecisionRuntime) Info(ctx context.Context) (containers.Info, error) {
	info, err := r.FakeRuntime.Info(ctx)
	return info, errors.Join(err, r.infoErr)
}

func (r *imageDecisionRuntime) RemoteManifestDigest(context.Context, string, string) (string, error) {
	r.remoteManifestCalls++
	return r.remoteManifest, nil
}

func (r *imageDecisionRuntime) BaseImageIsLocal(context.Context, string) bool {
	return r.localBase
}

// fakeBuildImage returns the image a runtime builds from args: its tags,
// platform architecture, and the labels of --label and the Dockerfile, if
// any. It writes id to the --iidfile path.
func fakeBuildImage(args []string, id string) (containerstest.Image, error) {
	img := containerstest.Image{ID: id, Labels: map[string]string{}}
	dockerfile := filepath.Join(args[len(args)-1], "Dockerfile")
	iidFile := ""
	for i := 1; i < len(args)-1; i++ {
		switch args[i] {
		case "-t":
			img.Tags = append(img.Tags, args[i+1])
		case "--label":
			k, v, _ := strings.Cut(args[i+1], "=")
			img.Labels[k] = v
		case "--platform":
			_, img.Architecture, _ = strings.Cut(args[i+1], "/")
		case "-f":
			dockerfile = args[i+1]
		case "--iidfile":
			iidFile = args[i+1]
		case "--build-arg", "--build-context", "--secret":
		default:
			continue
		}
		i++
	}
	// Tests that exercise only the command line build without a Dockerfile.
	df, err := os.ReadFile(dockerfile) //nolint:gosec // build context comes from the code under test.
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return img, err
	}
	for line := range strings.SplitSeq(string(df), "\n") {
		if label, ok := strings.CutPrefix(line, "LABEL "); ok {
			k, v, _ := strings.Cut(label, "=")
			if unquoted, err := strconv.Unquote(v); err == nil {
				v = unquoted
			}
			img.Labels[k] = v
		}
	}
	if iidFile != "" {
		if err := os.WriteFile(iidFile, []byte(id+"\n"), 0o600); err != nil { //nolint:gosec // the iidfile path comes from the code under test.
			return img, err
		}
	}
	return img, nil
}

func testImageInspectArgs(args []string) (image, format string, ok bool) {
	if len(args) != 5 || args[0] != "image" || args[1] != "inspect" {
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
	c, err := newClient(t.Context(), home, logger, testRuntime(t, runtimePath, logger, nil))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// fakeRuntime makes the test binary a fake runtime logging to logPath. Its
// image store holds the specialized image md-specialized-test and, when
// localBase, a pulled copy of md-user.
func fakeRuntime(t *testing.T, logPath string, localBase bool) string {
	store := &containerstest.Store{}
	store.Add(&containerstest.Image{ID: "sha256:specialized", Tags: []string{"md-specialized-test"}})
	if localBase {
		store.Add(&containerstest.Image{ID: "sha256:local", Tags: []string{"ghcr.io/caic-xyz/md-user:latest"}, RepoDigests: []string{"ghcr.io/caic-xyz/md-user@sha256:local"}})
	}
	t.Setenv(fakeRuntimeEnv, "1")
	t.Setenv(fakeRuntimeLogEnv, logPath)
	t.Setenv(fakeRuntimeStoreEnv, writeFakeRuntimeStore(t, store))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// writeFakeRuntimeStore saves s for fake runtime processes and returns its
// path, the value of fakeRuntimeStoreEnv.
func writeFakeRuntimeStore(t testing.TB, s *containerstest.Store) string {
	path := filepath.Join(t.TempDir(), "store.json")
	if err := s.SaveFile(path); err != nil {
		t.Fatal(err)
	}
	return path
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

// runFakeRuntime answers runtime commands as the test binary re-executed as
// docker or podman. Image and container state commands go to the image store
// saved at storePath.
func runFakeRuntime(args []string, logPath, storePath, containerState, runtimeError string) int {
	if slices.Equal(args, []string{"buildx", "version"}) {
		return 0
	}
	if err := appendFakeCommandLog(logPath, args); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "writing fake runtime log: %v\n", err)
		return 1
	}
	switch args[0] {
	case "info":
		out := os.Getenv(fakeRuntimeInfoEnv)
		if out == "" {
			out = `{"NCPU":14,"MemTotal":17179869184,"MemoryLimit":true}`
		}
		_, _ = fmt.Fprintln(os.Stdout, out)
		return 0
	case "inspect":
		if runtimeError != "" {
			_, _ = fmt.Fprintln(os.Stderr, runtimeError)
			return 1
		}
		if len(args) >= 2 && !strings.HasPrefix(args[1], "--format") {
			return fakeRuntimeContainerInspect(args, containerState)
		}
	case "pull":
		_, _ = fmt.Fprintln(os.Stderr, "network unreachable")
		return 1
	case "build":
		if err := fakeRuntimeBuild(args, storePath); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "fake build: %v\n", err)
			return 1
		}
		return 0
	case "rm":
		return 0
	case "exec":
		if containerState == "exited" {
			_, _ = fmt.Fprintln(os.Stderr, "container is not running")
			return 1
		}
	case "stats":
		_, _ = fmt.Fprintln(os.Stdout, `{"Name":"md-one","CPUPerc":"1.5%","MemUsage":"10MiB / 1GiB","MemPerc":"1%","PIDs":"3","NetIO":"2kB / 3kB","BlockIO":"4kB / 5kB"}`)
		return 0
	case "manifest":
		if len(args) >= 2 && args[1] == "inspect" {
			_, _ = fmt.Fprintln(os.Stdout, `{"manifests":[{"digest":"sha256:remote","platform":{"architecture":"amd64","os":"linux"}}]}`)
			return 0
		}
	case "logs":
		_, _ = fmt.Fprintln(os.Stdout, "[start.sh] ERROR: md startup is missing sshd, requested by md start")
		return 0
	}
	if storePath == "" {
		_, _ = fmt.Fprintf(os.Stderr, "unexpected command without %s: %s\n", fakeRuntimeStoreEnv, strings.Join(args, " "))
		return 1
	}
	return containerstest.RunFile(storePath, args, os.Stdout, os.Stderr)
}

// fakeRuntimeBuild stores the image the build args describe as
// sha256:specialized. Without a store, as when a test runs the fake directly,
// it only reports the image ID.
func fakeRuntimeBuild(args []string, storePath string) error {
	img, err := fakeBuildImage(args, "sha256:specialized")
	if err != nil || storePath == "" {
		return err
	}
	store, err := containerstest.LoadFile(storePath)
	if err != nil {
		return err
	}
	store.Add(&img)
	return store.SaveFile(storePath)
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
	store := &containerstest.Store{}
	store.Add(&containerstest.Image{ID: "sha256:user", Tags: []string{"md-user-local"}, RepoDigests: []string{"md-user-local@sha256:0123456789abcdef"}})
	store.Add(&containerstest.Image{ID: "sha256:ubuntu", Tags: []string{"ubuntu:latest", "docker.io/library/ubuntu:latest"}})
	store.Add(&containerstest.Image{ID: "sha256:team", Tags: []string{"myteam/image:latest"}})
	store.Add(&containerstest.Image{ID: "sha256:remote", Tags: []string{"ghcr.io/caic-xyz/md-user:latest", "localhost:5000/md-user:latest"}})
	present := testRuntime(t, exe, logger, append(slices.Clone(env), fakeRuntimeStoreEnv+"="+writeFakeRuntimeStore(t, store)))
	missing := testRuntime(t, exe, logger, env)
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
