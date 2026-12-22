// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Container client: specialized image build, cache injection, image labels, prune, SSH keys, Warmup

// Package md manages isolated Docker development containers for AI coding
// agents.
//
// It provides programmatic access to create, manage, and tear down containers
// with SSH access. Containers optionally receive a full git clone of one or
// more repositories; repo-less containers are also supported for general
// agent workloads.
package md

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/caic-xyz/md/containers"
	"github.com/gofrs/flock"
)

// DefaultMaxCPUs selects an automatic CPU limit at container launch: leave two
// CPUs available to the runtime, allowing at least two CPUs when available.
// The runtime's CPU count may differ from the host's with Docker Desktop or a
// remote daemon. Zero still means no limit in StartOpts and ForkOpts.
const DefaultMaxCPUs = -1

const (
	// PlatformDefault uses the host's native Linux container platform.
	PlatformDefault Platform = ""
	// PlatformLinuxARM64 is the Linux arm64 container platform.
	PlatformLinuxARM64 Platform = "linux/arm64"
	// PlatformLinuxAMD64 is the Linux amd64 container platform.
	PlatformLinuxAMD64 Platform = "linux/amd64"
)

// DefaultPlatform returns the host's native Linux container platform.
func DefaultPlatform() Platform {
	return Platform("linux/" + runtime.GOARCH)
}

// Platform is a Linux container platform.
type Platform string

// Resolve returns the host's native Linux container platform when p is empty.
func (p Platform) Resolve() Platform {
	if p == PlatformDefault {
		return DefaultPlatform()
	}
	return p
}

// String returns p as a Docker platform string.
func (p Platform) String() string {
	return string(p)
}

// Validate returns an error unless p is a supported Linux container platform or
// PlatformDefault.
func (p Platform) Validate() error {
	switch p {
	case PlatformDefault, PlatformLinuxAMD64, PlatformLinuxARM64:
		return nil
	default:
		return fmt.Errorf("unsupported platform %q; use linux/amd64 or linux/arm64", p)
	}
}

// Architecture returns the platform architecture component.
func (p Platform) Architecture() (string, error) {
	p = p.Resolve()
	if err := p.Validate(); err != nil {
		return "", err
	}
	return strings.TrimPrefix(p.String(), "linux/"), nil
}

//go:embed all:rsc
var rscFS embed.FS

// FormatBytes formats n bytes as a human-readable string (e.g. "1.2 GB").
func FormatBytes(n int64) string {
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

const (
	specializedBuildContextPrefix = "rsc/specialized"

	// createdLabel records the Unix time md built a specialized image or
	// committed a fork snapshot.
	createdLabel = "md.created_unix"
	// recentImageAge keeps PruneImages off an image created this recently, in
	// case a process that does not hold the build lock, such as an older md,
	// is about to create a container from it.
	recentImageAge = 15 * time.Minute
)

// newClient is like New but allows overriding the home and runtime. When
// home is empty, os.UserHomeDir() is used and XDG_* env vars are respected.
// When home is explicit, all paths derive from it unconditionally. When runtime
// is nil, Docker or Podman is auto-detected.
func newClient(ctx context.Context, home string, logger *slog.Logger, rt containers.Runtime) (*Client, error) {
	if logger == nil {
		return nil, errors.New("logger is required")
	}
	fromEnv := home == ""
	if fromEnv {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return nil, err
		}
	}
	xdgConfigHome := filepath.Join(home, ".config")
	xdgDataHome := filepath.Join(home, ".local", "share")
	xdgStateHome := filepath.Join(home, ".local", "state")
	if fromEnv {
		xdgConfigHome = envOr("XDG_CONFIG_HOME", xdgConfigHome)
		xdgDataHome = envOr("XDG_DATA_HOME", xdgDataHome)
		xdgStateHome = envOr("XDG_STATE_HOME", xdgStateHome)
	}
	if rt == nil {
		runtimes, err := containers.Discover(ctx, logger, containers.DiscoverOptions{})
		if err != nil {
			return nil, err
		}
		rt = runtimes[0]
	}
	c := &Client{
		Home:           home,
		XDGConfigHome:  xdgConfigHome,
		XDGDataHome:    xdgDataHome,
		XDGStateHome:   xdgStateHome,
		HostKeyPath:    filepath.Join(xdgConfigHome, "md", "ssh_host_ed25519_key"),
		UserKeyPath:    filepath.Join(home, ".ssh", "md"),
		Runtime:        rt,
		Logger:         logger,
		DigestCacheTTL: 12 * time.Hour,
		digestCache:    make(map[string]remoteDigestEntry),
		buildSem:       make(chan struct{}, 1),
	}
	c.keysDir = filepath.Join(c.XDGConfigHome, "md")
	c.buildLock = flock.New(filepath.Join(c.keysDir, "build.lock"))
	return c, nil
}

// Client holds global MD tool state (paths, image config, SSH keys). Create it
// with [New].
type Client struct {
	// Paths.
	Home          string
	XDGConfigHome string
	XDGDataHome   string
	XDGStateHome  string

	// SSH key paths. [Client.Warmup] and the operations that create or revive
	// a container generate missing keys on first use; see [New].
	HostKeyPath string // ~/.config/md/ssh_host_ed25519_key (generated)
	UserKeyPath string // ~/.ssh/md (generated)

	// Runtime is the Docker or Podman runtime.
	Runtime containers.Runtime

	// Logger receives md package logs. It must be non-nil.
	Logger *slog.Logger

	// ControlMaster enables SSH ControlMaster connection multiplexing in
	// generated ~/.ssh/config.d/<container>.conf files. When true, SSH
	// connections are shared via a persistent socket, reducing connection
	// overhead. Disabled by default because stale sockets can cause
	// connectivity issues that are hard to diagnose.
	ControlMaster bool

	// SSHOptions are extra SSH flags appended to this client's internal SSH
	// and Git-over-SSH commands without modifying ~/.ssh/config.d/<container>.conf.
	//
	// Callers typically pass isolated ControlMaster flags (for example,
	// "-o", "ControlMaster=auto", "-o", "ControlPath=<dir>/%C",
	// "-o", "ControlPersist=5s") and timeout/keepalive options so unrelated user
	// ssh sessions do not share the control socket.
	//
	// When non-empty, internal Git-over-SSH commands set GIT_SSH_COMMAND by
	// appending these flags to any existing GIT_SSH_COMMAND (or defaulting to
	// "ssh"), which takes precedence over GIT_SSH and core.sshCommand.
	SSHOptions []string

	// Tokens.
	GithubToken string // GitHub API token for Docker build secrets.

	// DigestCacheTTL controls how long remote image digest lookups are cached.
	// When zero, caching is disabled and the registry is queried on every start.
	DigestCacheTTL time.Duration

	// keysDir is the directory containing SSH host keys and authorized_keys
	// (~/.config/md/), used as a named Docker build context.
	keysDir string

	// sshMu serializes ensureSSH; sshReady records that it succeeded.
	sshMu    sync.Mutex
	sshReady bool

	// env holds extra environment variables appended to subprocess
	// environments (podman, ssh, git, etc.).
	env []string

	// buildSem and buildLock serialize builds, warmups, pruning, and launches
	// through container creation so pruning cannot remove an image being
	// prepared for launch: buildSem within this process, buildLock across md
	// processes sharing the config directory. buildSem is a one-slot channel
	// instead of a mutex so a waiter gives up when its context ends while
	// another operation holds it, for example during a stalled pull. Use
	// lockBuild and unlockBuild; BuildImage takes buildLock only to prune the
	// builder cache.
	buildSem  chan struct{}
	buildLock *flock.Flock

	// mu protects digestCache and imageBuildCache.
	mu sync.Mutex
	// digestCache caches remote image digest queries to avoid repeated
	// registry network round-trips. Entries expire after DigestCacheTTL.
	digestCache map[string]remoteDigestEntry
	// imageBuildCache stores the last verified image so that
	// back-to-back checks (e.g. Warmup then Launch) skip redundant
	// label inspections. Cache hits verify the image ID; builds and pruning
	// invalidate the decision. Protected by mu.
	imageBuildCache *imageBuildCacheEntry
}

// New creates a Client with global MD tool config. It writes no file: SSH keys,
// authorized_keys, and the ~/.ssh/config include are created on first use by
// [Client.Warmup], [Container.Launch], [Container.Fork], or [Container.Revive].
//
// logger must be non-nil. When rt is nil, New discovers Docker or Podman using
// ctx.
func New(ctx context.Context, logger *slog.Logger, rt containers.Runtime) (*Client, error) {
	return newClient(ctx, "", logger, rt)
}

// Close implements [io.Closer].
func (c *Client) Close() error {
	return nil
}

// Container returns a Container handle for the given repos.
// It populates ContainerPath on each repo from GitRoot if not already set
// (repos is mutated in place). The first repo is the primary. When called
// with no repos, the container has no associated git repository and a
// random name is generated automatically.
// It doesn't start it, it is just a reference.
func (c *Client) Container(repos ...Repo) (*Container, error) {
	// Set ContainerPath from GitRoot (base name), disambiguating repos
	// with the same basename using relative paths.
	if err := resolveContainerPaths(repos); err != nil {
		return nil, err
	}
	for i := range repos {
		if err := repos[i].Validate(); err != nil {
			return nil, fmt.Errorf("repos[%d]: %w", i, err)
		}
	}
	if len(repos) == 0 {
		var buf [4]byte
		_, _ = rand.Read(buf[:])
		name := fmt.Sprintf("md-agent-%x", buf)
		return &Container{
			Client: c,
			Logger: c.Logger.With(slog.String("cntr", name)),
			Name:   name,
		}, nil
	}
	name := containerName(sanitizeDockerName(filepath.Base(repos[0].ContainerPath)), repos[0].Branches[0])
	return &Container{
		Client: c,
		Logger: c.Logger.With(slog.String("cntr", name)),
		Repos:  repos,
		Name:   name,
	}, nil
}

// List returns running md containers sorted by name.
func (c *Client) List(ctx context.Context) ([]*Container, error) {
	runtimeContainers, err := c.Runtime.List(ctx)
	if err != nil {
		return nil, err
	}
	cts := make([]*Container, 0, len(runtimeContainers))
	for _, runtimeContainer := range runtimeContainers {
		ct, err := c.containerFromRuntime(ctx, runtimeContainer)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(ct.Name, "md-") {
			cts = append(cts, ct)
		}
	}
	sort.Slice(cts, func(i, j int) bool { return cts[i].Name < cts[j].Name })
	return cts, nil
}

// Get returns a single Container by name, or an error if not found.
// Uses docker inspect for a targeted lookup.
func (c *Client) Get(ctx context.Context, name string) (*Container, error) {
	runtimeContainer, err := c.Runtime.InspectContainer(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("inspecting container %s: %w", name, err)
	}
	ct, err := c.containerFromRuntime(ctx, *runtimeContainer)
	if err != nil {
		return nil, fmt.Errorf("parsing container %s: %w", name, err)
	}
	if ct.Name == "" {
		ct.Name = name
	}
	return ct, nil
}

// BuildImage builds the base Docker images locally for platform:
// first md-root-local, then md-user-local on top of it.
//
// It holds buildSem throughout but buildLock only while pruning the builder
// cache, so other md processes can launch and prune during the long builds.
// Their image listings omit this build's intermediate layers, while the builder
// prune can remove dangling images another process's build still needs.
func (c *Client) BuildImage(ctx context.Context, stdout, stderr io.Writer, platform Platform) (retErr error) {
	if err := c.acquireBuildSem(ctx, stdout, false); err != nil {
		return err
	}
	defer func() { <-c.buildSem }()
	platform = platform.Resolve()
	if err := platform.Validate(); err != nil {
		return err
	}
	platformString := platform.String()

	if c.GithubToken == "" {
		_, _ = fmt.Fprintln(stdout, "WARNING: GITHUB_TOKEN not found. Some tools (neovim, rust-analyzer, etc) might fail to install or hit rate limits.")
		_, _ = fmt.Fprintln(stdout, "Please set GITHUB_TOKEN to avoid issues:")
		_, _ = fmt.Fprintln(stdout, "  https://github.com/settings/personal-access-tokens/new?name=md-build-image&description=Token%20to%20help%20generating%20local%20docker%20images%20for%20https://github.com/caic-xyz/md")
		_, _ = fmt.Fprintln(stdout, "  export GITHUB_TOKEN=...")
	}

	// Step 1: build the root image.
	_, _ = fmt.Fprintf(stdout, "- Building root Docker image for %s from rsc/root/Dockerfile ...\n", platformString)
	rootCtx, err := prepareRootBuildContext()
	if err != nil {
		return err
	}
	defer func() {
		if err := errors.Join(retErr, os.RemoveAll(rootCtx)); err != nil && !os.IsNotExist(err) {
			retErr = errors.Join(retErr, err)
		}
	}()
	rootArgs := []string{
		"--platform", platformString,
		"-f", filepath.Join(rootCtx, "Dockerfile"),
		"-t", "md-root-local",
	}
	if c.GithubToken != "" {
		rootArgs = append(rootArgs, "--secret", "id=github_token,env=GITHUB_TOKEN")
	}
	rootArgs = append([]string{"build"}, rootArgs...)
	rootArgs = append(rootArgs, rootCtx)
	if err := c.Runtime.RunOut(ctx, "", stdout, stderr, rootArgs...); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stdout, "- Root image built as 'md-root-local'.")

	// Step 2: build the user image on top of the root image.
	_, _ = fmt.Fprintf(stdout, "- Building user Docker image for %s from rsc/user/Dockerfile ...\n", platformString)
	userCtx, err := prepareBuildContext()
	if err != nil {
		return err
	}
	defer func() {
		if err := errors.Join(retErr, os.RemoveAll(userCtx)); err != nil && !os.IsNotExist(err) {
			retErr = errors.Join(retErr, err)
		}
	}()
	userArgs := []string{
		"--platform", platformString,
		"-f", filepath.Join(userCtx, "Dockerfile"),
		"--build-arg", "BASE_ROOT_IMAGE=md-root-local",
		"-t", "md-user-local",
	}
	if c.GithubToken != "" {
		userArgs = append(userArgs, "--secret", "id=github_token,env=GITHUB_TOKEN")
	}
	userArgs = append([]string{"build"}, userArgs...)
	userArgs = append(userArgs, userCtx)
	if err := c.Runtime.RunOut(ctx, "", stdout, stderr, userArgs...); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stdout, "- User image built as 'md-user-local'.")
	c.invalidateImageBuildCache()
	// Clean up BuildKit cache (--mount=type=cache volumes from Dockerfiles).
	// These are only useful during the build itself; pruning avoids leaving
	// orphaned resources on disk.
	if err := c.lockBuildFileLocked(ctx, stdout, false); err != nil {
		return err
	}
	defer c.unlockBuildFileLocked(ctx)
	c.pruneBuilderCache(ctx, stdout)
	return nil
}

// WarmupOpts configures base image warmup.
type WarmupOpts struct {
	// BaseImage is the full Docker image reference. When empty,
	// [DefaultBaseImage]+":latest" is used.
	BaseImage string
	// Platform is the Linux container platform. Empty means use the host's
	// native platform.
	Platform string
	// Caches lists host directories to COPY into the image at build time.
	Caches []CacheMount
	// Quiet suppresses informational output.
	Quiet bool
	// Force rebuilds every layer of the specialized image, reinstalling current
	// coding agents, even when its inputs are unchanged.
	Force bool
}

// Warmup ensures the base image is pulled and a specialized image with coding
// agents is built, without starting a container. A build reuses the agent layer
// of an earlier build from the same base image and setup scripts; Force rebuilds
// every layer, reinstalling current coding agents. Returns true if a build ran.
func (c *Client) Warmup(ctx context.Context, stdout, stderr io.Writer, opts *WarmupOpts) (bool, error) {
	p := Platform(opts.Platform).Resolve()
	if err := p.Validate(); err != nil {
		return false, err
	}
	if err := validateCacheMounts(opts.Caches); err != nil {
		return false, err
	}
	if err := c.ensureSSH(stdout); err != nil {
		return false, err
	}
	if err := c.lockBuild(ctx, stdout, opts.Quiet); err != nil {
		return false, err
	}
	defer c.unlockBuild(ctx)
	baseImage := opts.BaseImage
	if baseImage == "" {
		baseImage = DefaultBaseImage + ":latest"
	}
	platform := p.String()
	imageName := userImageName(baseImage, activeCacheKey(opts.Caches, c.Home), platform)
	var id string
	if !opts.Force {
		var err error
		id, err = c.currentImageID(ctx, imageName, baseImage, platform, opts.Caches)
		if err != nil {
			return false, err
		}
	}
	if id != "" {
		if !opts.Quiet {
			_, _ = fmt.Fprintf(stdout, "- Docker image %s is up to date, skipping build.\n", imageName)
		}
		return false, nil
	}
	if _, err := c.buildSpecializedImage(ctx, stdout, stderr, imageName, baseImage, platform, opts.Caches, agentContainerPaths(), opts.Quiet, opts.Force); err != nil {
		return false, err
	}
	c.invalidateImageBuildCache()
	return true, nil
}

// PruneImages removes md-built images (specialized builds and fork snapshots)
// and untagged copies of md's published images that are not used by any
// container, then prunes runtime build cache. Returns the list of removed
// image names, or IDs for untagged images.
func (c *Client) PruneImages(ctx context.Context, stdout, stderr io.Writer) ([]string, error) {
	if err := c.lockBuild(ctx, stdout, false); err != nil {
		return nil, err
	}
	defer c.unlockBuild(ctx)
	defer c.invalidateImageBuildCache()
	candidates, err := c.mdImageCandidates(ctx)
	if err != nil {
		return nil, err
	}
	var removed []string
	if len(candidates) != 0 {
		inUse, err := c.containerImageIDs(ctx)
		if err != nil {
			return nil, err
		}
		for _, cand := range candidates {
			if slices.ContainsFunc(inUse, func(id string) bool { return sameImageID(cand.id, id) }) {
				continue
			}
			if _, err := c.Runtime.Run(ctx, "", "rmi", cand.ref); err != nil {
				_, _ = fmt.Fprintf(stdout, "- Warning: failed to remove %s: %v\n", cand.ref, err)
				continue
			}
			removed = append(removed, cand.ref)
		}
		slices.Sort(removed)
	}
	c.pruneBuilderCache(ctx, stdout)
	return removed, nil
}

// AgentMounts returns runtime mounts for the provided agent path groups.
//
// It creates the host directories before returning them. The shared agent
// directories are always included; pass values from [HarnessMounts] to include
// harness-specific directories.
func (c *Client) AgentMounts(paths ...AgentPaths) ([]Mount, error) {
	groups := allAgentPaths(paths)
	mounts := make([]Mount, 0, agentPathCount(groups))
	roots := make([]agentMountRoot, 0, cap(mounts))
	for _, group := range groups {
		for _, p := range group.HomePaths {
			hostPath := filepath.Join(c.Home, p)
			containerPath := "/home/user/" + p
			if err := os.MkdirAll(hostPath, 0o700); err != nil {
				return nil, err
			}
			mounts = append(mounts, Mount{HostPath: hostPath, ContainerPath: containerPath, ReadOnly: group.ReadOnly})
			roots = append(roots, agentMountRoot{hostPath: hostPath, containerPath: containerPath, readOnly: group.ReadOnly})
		}
		for _, p := range group.XDGConfigPaths {
			hostPath := filepath.Join(c.XDGConfigHome, p)
			containerPath := "/home/user/.config/" + p
			if err := os.MkdirAll(hostPath, 0o700); err != nil {
				return nil, err
			}
			mounts = append(mounts, Mount{HostPath: hostPath, ContainerPath: containerPath, ReadOnly: group.ReadOnly})
			roots = append(roots, agentMountRoot{hostPath: hostPath, containerPath: containerPath, readOnly: group.ReadOnly})
		}
		for _, p := range group.LocalSharePaths {
			hostPath := filepath.Join(c.XDGDataHome, p)
			containerPath := "/home/user/.local/share/" + p
			if err := os.MkdirAll(hostPath, 0o700); err != nil {
				return nil, err
			}
			mounts = append(mounts, Mount{HostPath: hostPath, ContainerPath: containerPath, ReadOnly: group.ReadOnly})
			roots = append(roots, agentMountRoot{hostPath: hostPath, containerPath: containerPath, readOnly: group.ReadOnly})
		}
		for _, p := range group.LocalStatePaths {
			hostPath := filepath.Join(c.XDGStateHome, p)
			containerPath := "/home/user/.local/state/" + p
			if err := os.MkdirAll(hostPath, 0o700); err != nil {
				return nil, err
			}
			mounts = append(mounts, Mount{HostPath: hostPath, ContainerPath: containerPath, ReadOnly: group.ReadOnly})
			roots = append(roots, agentMountRoot{hostPath: hostPath, containerPath: containerPath, readOnly: group.ReadOnly})
		}
	}
	seenMounts := make(map[string]struct{}, len(mounts))
	for _, m := range mounts {
		seenMounts[m.mountKey()] = struct{}{}
	}
	symlinkMounts, err := agentSymlinkTargetMounts(roots)
	if err != nil {
		return nil, err
	}
	for _, m := range symlinkMounts {
		key := m.mountKey()
		if _, ok := seenMounts[key]; ok {
			continue
		}
		mounts = append(mounts, m)
		seenMounts[key] = struct{}{}
	}
	for _, group := range groups {
		if !slices.Contains(group.HomePaths, ".claude") {
			continue
		}
		claudeJSON := filepath.Join(c.Home, ".claude.json")
		target := filepath.Join(c.Home, ".claude", "claude.json")
		if fi, err := os.Lstat(claudeJSON); err != nil {
			if !os.IsNotExist(err) {
				return nil, fmt.Errorf("checking claude.json symlink: %w", err)
			}
			if err := os.Symlink(target, claudeJSON); err != nil {
				return nil, fmt.Errorf("creating claude.json symlink: %w", err)
			}
		} else if fi.Mode()&os.ModeSymlink == 0 {
			return nil, fmt.Errorf("file %s exists but is not a symlink", claudeJSON)
		}
		break
	}
	return mounts, nil
}

func agentSymlinkTargetMounts(roots []agentMountRoot) ([]Mount, error) {
	const maxDepth = 3
	mounts := []Mount{}
	scanRoots := make([]string, len(roots))
	for i, root := range roots {
		scanRoot, err := filepath.EvalSymlinks(root.hostPath)
		if err != nil {
			return nil, err
		}
		scanRoots[i] = scanRoot
	}
	for i, root := range roots {
		scanRoot := scanRoots[i]
		err := filepath.WalkDir(scanRoot, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if p == scanRoot {
				return nil
			}
			rel, err := filepath.Rel(scanRoot, p)
			if err != nil {
				return err
			}
			if d.Type()&fs.ModeSymlink != 0 {
				m, ok, err := agentSymlinkTargetMount(root, p, rel)
				if err != nil {
					return err
				}
				if ok && !coveredByRoot(roots, scanRoots, m) {
					mounts = append(mounts, m)
				}
				return nil
			}
			if !d.IsDir() {
				return nil
			}
			// Skip .git and node_modules when searching for symlinks, and stop at maxDepth subdirectories depth.
			switch d.Name() {
			case ".git", "node_modules":
				return filepath.SkipDir
			default:
				if (strings.Count(filepath.ToSlash(rel), "/") + 1) >= maxDepth {
					return filepath.SkipDir
				}
				return nil
			}
		})
		if err != nil {
			return nil, fmt.Errorf("scan agent symlinks under %s: %w", root.hostPath, err)
		}
	}
	return mounts, nil
}

// coveredByRoot reports whether a root mount already exposes m at the same
// container path with the same access mode. scanRoots holds each root's
// symlink-resolved host path.
func coveredByRoot(roots []agentMountRoot, scanRoots []string, m Mount) bool {
	for i, root := range roots {
		if root.readOnly != m.ReadOnly {
			continue
		}
		rel, err := filepath.Rel(scanRoots[i], m.HostPath)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if path.Join(root.containerPath, filepath.ToSlash(rel)) == m.ContainerPath {
			return true
		}
	}
	return false
}

func agentSymlinkTargetMount(root agentMountRoot, linkHostPath, rel string) (Mount, bool, error) {
	info, err := os.Stat(linkHostPath)
	if err != nil {
		if os.IsNotExist(err) {
			return Mount{}, false, nil
		}
		return Mount{}, false, err
	}
	if !info.IsDir() {
		return Mount{}, false, nil
	}
	resolvedHostPath, err := filepath.EvalSymlinks(linkHostPath)
	if err != nil {
		return Mount{}, false, err
	}
	containerPath, err := agentSymlinkContainerPath(root, linkHostPath, rel)
	if err != nil {
		return Mount{}, false, err
	}
	if containerPath == "" {
		return Mount{}, false, nil
	}
	return Mount{HostPath: resolvedHostPath, ContainerPath: containerPath, ReadOnly: root.readOnly}, true, nil
}

func agentSymlinkContainerPath(root agentMountRoot, linkHostPath, rel string) (string, error) {
	target, err := os.Readlink(linkHostPath)
	if err != nil {
		return "", err
	}
	if filepath.VolumeName(target) != "" {
		return "", nil
	}
	target = filepath.ToSlash(target)
	if path.IsAbs(target) {
		return path.Clean(target), nil
	}
	linkContainerPath := path.Join(root.containerPath, filepath.ToSlash(rel))
	return path.Clean(path.Join(path.Dir(linkContainerPath), target)), nil
}

// pruneCandidate is an image [Client.PruneImages] may remove.
type pruneCandidate struct {
	// ref names the image for rmi: its repository when tagged, its listed ID
	// when untagged.
	ref string
	// id is the image ID: the full ID once inspected, the listed short ID
	// before.
	id string
}

// pruneInspectFormat prints one line per inspected image: its ID, a space, and
// its labels as JSON. JSON escapes whitespace inside labels, so the first
// space ends the ID and the line holds the complete label map; a missing label
// is absent from the map instead of rendering as "<no value>".
const pruneInspectFormat = "{{.Id}} {{json .Config.Labels}}"

// mdImageCandidates returns images that md is allowed to consider for removal.
//
// The list includes md-built specialized images, stale fork snapshots, and
// untagged copies of md-root and md-user whose tag a pull moved. Tagged images
// are returned by name; untagged ones by ID because Docker reports the
// repository of an image pulled by digest, and rmi would resolve that name to
// its :latest tag.
func (c *Client) mdImageCandidates(ctx context.Context) ([]pruneCandidate, error) {
	// Select images by label rather than by name so untagged (dangling) images
	// are still discovered: specialized builds whose tag a rebuild moved, fork
	// snapshots left behind after their container is removed, and earlier
	// md-root and md-user copies. Podman drops the repository name of such a
	// copy, so only its source label identifies it. Docker 29 omits untagged
	// images from a plain listing, so list tagged and dangling images
	// separately. --all would also list the labeled intermediate layers of
	// Podman and legacy Docker builds, which rmi refuses because they have
	// children.
	var listed []pruneCandidate
	out, err := c.Runtime.Run(ctx, "", "images", "--format", "{{.ID}} {{.Repository}}", "--filter", "label=md.image_type", "--filter", "dangling=false")
	if err != nil {
		return nil, fmt.Errorf("listing images: %w", err)
	}
	for line := range strings.SplitSeq(out, "\n") {
		id, name, _ := strings.Cut(strings.TrimSpace(line), " ")
		if name != "" && !slices.ContainsFunc(listed, func(l pruneCandidate) bool { return l.ref == name }) {
			listed = append(listed, pruneCandidate{ref: name, id: id})
		}
	}
	for _, label := range []string{"md.image_type", "org.opencontainers.image.source=" + mdSourceURL} {
		out, err := c.Runtime.Run(ctx, "", "images", "--format", "{{.ID}}", "--filter", "label="+label, "--filter", "dangling=true")
		if err != nil {
			return nil, fmt.Errorf("listing images: %w", err)
		}
		for id := range strings.SplitSeq(out, "\n") {
			if id = strings.TrimSpace(id); id != "" && !slices.ContainsFunc(listed, func(l pruneCandidate) bool { return l.ref == id }) {
				listed = append(listed, pruneCandidate{ref: id, id: id})
			}
		}
	}
	if len(listed) == 0 {
		return nil, nil
	}

	// Inspect every listed image in one call. Docker and Podman print the
	// images they find and exit nonzero when another process removed one
	// since the listing, so a partial output is usable. Lines are matched to
	// listed images by ID: a tag that moved since the listing then matches
	// nothing, and its image is skipped.
	args := make([]string, 0, 4+len(listed))
	args = append(args, "image", "inspect", "--format", pruneInspectFormat)
	for _, l := range listed {
		args = append(args, l.ref)
	}
	out, inspectErr := c.Runtime.Run(ctx, "", args...)
	var inspected []imageLabels
	for line := range strings.SplitSeq(out, "\n") {
		if line == "" {
			continue
		}
		id, labelsJSON, _ := strings.Cut(line, " ")
		img := imageLabels{id: id}
		if err := json.Unmarshal([]byte(labelsJSON), &img.labels); err != nil || id == "" {
			return nil, errors.Join(fmt.Errorf("parsing image inspect line %q: %w", line, err), inspectErr)
		}
		inspected = append(inspected, img)
	}
	if inspectErr != nil {
		if len(inspected) == 0 {
			return nil, fmt.Errorf("inspecting images: %w", inspectErr)
		}
		c.Logger.Log(ctx, slog.LevelDebug, "skipping images that vanished before inspection", "err", inspectErr)
	}

	now := time.Now()
	var candidates []pruneCandidate
	for _, l := range listed {
		i := slices.IndexFunc(inspected, func(img imageLabels) bool { return sameImageID(img.id, l.id) })
		if i < 0 {
			c.Logger.Log(ctx, slog.LevelDebug, "skipping image changed since listing", "image", l.ref)
			continue
		}
		img := &inspected[i]
		switch img.labels["md.image_type"] {
		case imageTypeSpecialized, imageTypeForkSnapshot:
			// An image without a valid creation label predates the label and
			// is not recent.
			created, err := strconv.ParseInt(img.labels[createdLabel], 10, 64)
			if err == nil && created > 0 && now.Before(time.Unix(created, 0).Add(recentImageAge)) {
				continue
			}
		case "":
			// Only the source-label query yields an image without
			// md.image_type: an untagged md-root or md-user copy.
		default:
			continue
		}
		candidates = append(candidates, pruneCandidate{ref: l.ref, id: img.id})
	}
	return candidates, nil
}

// imageLabels is one image's ID and labels as image inspect reports them.
type imageLabels struct {
	id     string
	labels map[string]string
}

// sameImageID reports whether the full image ID matches the listed ID, which
// Docker and Podman truncate. Either may carry the sha256: prefix; Podman's
// inspect omits it.
func sameImageID(full, listed string) bool {
	listed = strings.TrimPrefix(listed, "sha256:")
	return listed != "" && strings.HasPrefix(strings.TrimPrefix(full, "sha256:"), listed)
}

// containerImageIDs returns the full IDs of the images containers use.
//
// md creates containers from an image ID or a fork snapshot tag; either way
// the container records the image ID, so a moved or removed tag does not hide
// its image.
func (c *Client) containerImageIDs(ctx context.Context) ([]string, error) {
	out, err := c.Runtime.Run(ctx, "", "ps", "-a", "--quiet", "--no-trunc")
	if err != nil {
		return nil, fmt.Errorf("listing container IDs: %w", err)
	}
	ids := strings.Fields(out)
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]string, 0, 3+len(ids))
	args = append(args, "inspect", "--format", "{{.Image}}")
	args = append(args, ids...)
	// Docker and Podman print the containers they find and exit nonzero when
	// another process removed one since the listing; its image is then no
	// longer in use, so a partial output is usable.
	out, inspectErr := c.Runtime.Run(ctx, "", args...)
	var imageIDs []string
	for id := range strings.SplitSeq(out, "\n") {
		if id != "" {
			imageIDs = append(imageIDs, id)
		}
	}
	if inspectErr != nil {
		if len(imageIDs) == 0 {
			return nil, fmt.Errorf("inspecting container images: %w", inspectErr)
		}
		c.Logger.Log(ctx, slog.LevelDebug, "skipping containers that vanished before inspection", "err", inspectErr)
	}
	return imageIDs, nil
}

// lockBuild acquires buildSem, then buildLock. It returns an error wrapping
// the context's cause when ctx ends first.
func (c *Client) lockBuild(ctx context.Context, stdout io.Writer, quiet bool) error {
	if err := c.acquireBuildSem(ctx, stdout, quiet); err != nil {
		return err
	}
	if err := c.lockBuildFileLocked(ctx, stdout, quiet); err != nil {
		<-c.buildSem
		return err
	}
	return nil
}

// unlockBuild releases the locks lockBuild acquired.
func (c *Client) unlockBuild(ctx context.Context) {
	c.unlockBuildFileLocked(ctx)
	<-c.buildSem
}

// acquireBuildSem takes buildSem, waiting for another operation of this
// process that holds it and reporting the wait unless quiet.
func (c *Client) acquireBuildSem(ctx context.Context, stdout io.Writer, quiet bool) error {
	select {
	case c.buildSem <- struct{}{}:
		return nil
	default:
	}
	if !quiet {
		_, _ = fmt.Fprintln(stdout, "- Waiting for another image build or launch to finish ...")
	}
	select {
	case c.buildSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for another image build or launch: %w", context.Cause(ctx))
	}
}

// lockBuildFileLocked acquires buildLock, waiting for another md process that
// holds it and reporting the wait unless quiet. The caller holds buildSem.
func (c *Client) lockBuildFileLocked(ctx context.Context, stdout io.Writer, quiet bool) error {
	if err := os.MkdirAll(filepath.Dir(c.buildLock.Path()), 0o700); err != nil {
		return fmt.Errorf("creating build lock directory: %w", err)
	}
	ok, err := c.buildLock.TryLock()
	if err == nil && !ok {
		if !quiet {
			_, _ = fmt.Fprintf(stdout, "- Waiting for another md process to release %s ...\n", c.buildLock.Path())
		}
		// TryLockContext returns an error unless it acquires the lock.
		_, err = c.buildLock.TryLockContext(ctx, 250*time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("locking %s: %w", c.buildLock.Path(), err)
	}
	return nil
}

// unlockBuildFileLocked releases buildLock. The caller holds buildSem.
func (c *Client) unlockBuildFileLocked(ctx context.Context) {
	if err := c.buildLock.Unlock(); err != nil {
		c.Logger.Log(ctx, slog.LevelWarn, "unlocking build lock", "path", c.buildLock.Path(), "err", err)
	}
}

func (c *Client) pruneBuilderCache(ctx context.Context, stdout io.Writer) {
	args := []string{"builder", "prune", "-f"}
	if c.Runtime.Name() == "podman" {
		args = append(args, "--build-cache")
	}
	if _, err := c.Runtime.Run(ctx, "", args...); err != nil {
		_, _ = fmt.Fprintf(stdout, "- Warning: pruning build cache: %v\n", err)
	}
}

func (c *Client) containerFromRuntime(ctx context.Context, raw containers.Container) (*Container, error) {
	ct := &Container{
		Client:    c,
		Logger:    c.Logger.With(slog.String("cntr", raw.Name)),
		Name:      raw.Name,
		State:     raw.State,
		CreatedAt: raw.CreatedAt,
		Labels:    maps.Clone(raw.Labels),
		SSHPort:   raw.SSHPort,
		VNCPort:   raw.VNCPort,
	}
	if err := ct.loadMDLabels(ctx, raw.Labels); err != nil {
		return nil, err
	}
	ct.sshConfigPath = filepath.Join(c.Home, ".ssh", "config.d", ct.Name+".conf")
	return ct, nil
}

func (c *Client) commandEnv(extra ...string) []string {
	overrides := append([]string(nil), c.env...)
	overrides = append(overrides, extra...)
	env := containers.EnvWithOverrides(os.Environ(), overrides)
	if len(c.SSHOptions) > 0 {
		gitSSH := "ssh"
		for _, kv := range env {
			if val, ok := strings.CutPrefix(kv, "GIT_SSH_COMMAND="); ok && val != "" {
				gitSSH = val
			}
		}
		env = containers.EnvWithOverrides(env, []string{
			"GIT_SSH_COMMAND=" + gitSSH + " " + shellQuoteArgs(c.SSHOptions),
		})
	}
	return env
}

// globalGitIdentity returns the host user's Git identity. It intentionally
// reads only the global configuration so unrelated bind-mounted repositories
// receive the user's default identity rather than a project-specific override.
func (c *Client) globalGitIdentity(ctx context.Context) (gitIdentity, error) {
	name, err := c.globalGitConfig(ctx, "user.name")
	if err != nil {
		return gitIdentity{}, fmt.Errorf("read global Git user name: %w", err)
	}
	email, err := c.globalGitConfig(ctx, "user.email")
	if err != nil {
		return gitIdentity{}, fmt.Errorf("read global Git user email: %w", err)
	}
	return gitIdentity{name: name, email: email}, nil
}

func (c *Client) globalGitConfig(ctx context.Context, key string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "config", "--global", "--get", key) //nolint:gosec // key is a package constant.
	cmd.Env = c.commandEnv("HOME="+c.Home, "XDG_CONFIG_HOME="+c.XDGConfigHome)
	out, err := cmd.Output()
	if err == nil {
		return strings.TrimSpace(string(out)), nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() == 1 {
		return "", nil
	}
	return "", err
}

func commandErrorWithStderr(prefix string, err error, stderr string) error {
	diagnostic := strings.TrimSpace(stderr)
	if diagnostic != "" {
		if prefix == "" {
			return fmt.Errorf("%w: %s", err, diagnostic)
		}
		return fmt.Errorf("%s: %w: %s", prefix, err, diagnostic)
	}
	if prefix == "" {
		return err
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

// extractEmbeddedTree writes an embedded rsc/ subtree to a temp directory.
//
// prefix is the embedded path (e.g. "rsc/user"), tmpPattern is the os.MkdirTemp
// pattern. Returns the temp dir path (caller must clean up).
func extractEmbeddedTree(prefix, tmpPattern string) (dir string, retErr error) {
	tmp, err := os.MkdirTemp("", tmpPattern)
	if err != nil {
		return "", err
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, os.RemoveAll(tmp))
		}
	}()
	if err := extractEmbeddedTreeTo(prefix, tmp); err != nil {
		return "", err
	}
	return tmp, nil
}

func extractEmbeddedTreeTo(prefix, dir string) error {
	err := fs.WalkDir(rscFS, prefix, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(path, prefix+"/")
		if rel == "" || rel == path {
			return nil
		}
		target := filepath.Join(dir, rel)
		if d.IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil { //nolint:gosec // build-context directories must be traversable by the image user
				return err
			}
			return os.Chmod(target, 0o755) //nolint:gosec // restore permissions masked by the host umask
		}
		data, err := rscFS.ReadFile(path)
		if err != nil {
			return err
		}
		// Preserve executable bits for scripts (by extension, shebang, or bin-directory location).
		mode := os.FileMode(0o644)
		if isExecutable(data) {
			mode = 0o755
		}
		if err := os.WriteFile(target, data, mode); err != nil {
			return err
		}
		// The build context is copied into images whose setup runs as a
		// different user. Host service umasks must not hide its files.
		return os.Chmod(target, mode)
	})
	if err != nil {
		return fmt.Errorf("extracting %s: %w", prefix, err)
	}
	return nil
}

// isExecutable reports whether a file from the embedded rsc filesystem should
// be written with execute permission. Matches files starting with a #! shebang.
func isExecutable(data []byte) bool {
	return bytes.HasPrefix(data, []byte("#!"))
}

// prepareBuildContext writes the embedded rsc/user/ tree to a temp directory.
//
// Returns the temp dir path (caller must clean up).
func prepareBuildContext() (string, error) {
	return extractEmbeddedTree("rsc/user", "md-build-*")
}

// prepareRootBuildContext writes the embedded rsc/root/ tree to a temp
// directory.
//
// Returns the temp dir path (caller must clean up).
func prepareRootBuildContext() (string, error) {
	return extractEmbeddedTree("rsc/root", "md-build-root-*")
}

// keysSHA computes a deterministic SHA-256 hash over files copied into the
// specialized image build context. This is used to detect when SSH keys,
// startup scripts, or the target user owner change and trigger an image rebuild.
func keysSHA(keysDir, userOwner string) (string, error) {
	h := sha256.New()
	_, _ = io.WriteString(h, "user_owner")
	_, _ = io.WriteString(h, userOwner)
	for _, name := range []string{"ssh_host_ed25519_key", "ssh_host_ed25519_key.pub", "authorized_keys"} {
		data, err := os.ReadFile(filepath.Join(keysDir, name)) //nolint:gosec // name is from a hardcoded list
		if err != nil {
			return "", err
		}
		_, _ = io.WriteString(h, name)
		_, _ = h.Write(data)
	}
	if err := hashEmbeddedTree(h, specializedBuildContextPrefix); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashEmbeddedTree(w io.Writer, prefix string) error {
	return fs.WalkDir(rscFS, prefix, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == prefix {
			return nil
		}
		if _, err := fmt.Fprintf(w, "%d:%s\x00", len(p), p); err != nil {
			return err
		}
		if d.IsDir() {
			_, err := io.WriteString(w, "dir\x00")
			return err
		}
		data, err := rscFS.ReadFile(p)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(w, "file\x00"); err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	})
}

func (c *Client) getImageVersionLabel(ctx context.Context, imageName string) string {
	out, err := c.Runtime.Run(ctx, "", "image", "inspect", imageName, "--format", `{{index .Config.Labels "org.opencontainers.image.version"}}`)
	if err != nil || out == "" || out == "<no value>" {
		return ""
	}
	return out
}

type remoteDigestEntry struct {
	digest  string
	err     error
	expires time.Time
}

type activeCM struct {
	cm       CacheMount
	hostPath string
	// files lists top-level filenames for Shallow caches. nil for recursive.
	files []string
}

// imageBuildCacheEntry records a verified image and its build inputs so that
// back-to-back calls with the same inputs and image ID skip label inspections.
type imageBuildCacheEntry struct {
	imageID    string
	baseImage  string
	platform   string
	contextSHA string
	cacheKey   string
}

func (c *Client) remoteDigestCacheKey(image, arch string) string {
	return c.Runtime.Name() + "\x00" + image + "\x00" + arch
}

// remoteManifestTimeout bounds one registry manifest query. Callers hold the
// build lock and treat a failed query as unknown, so an unreachable registry
// must not stall every launch.
const remoteManifestTimeout = 30 * time.Second

// cachedRemoteManifestDigest returns the remote per-architecture manifest digest.
// When Client.DigestCacheTTL is non-zero, results are cached for that duration
// to skip repeated registry round-trips. When zero, the registry is always queried.
func (c *Client) cachedRemoteManifestDigest(ctx context.Context, image, arch string) (string, error) {
	if c.DigestCacheTTL == 0 {
		return c.remoteManifestDigest(ctx, image, arch)
	}
	key := c.remoteDigestCacheKey(image, arch)
	c.mu.Lock()
	if e, ok := c.digestCache[key]; ok && time.Now().Before(e.expires) {
		c.mu.Unlock()
		return e.digest, e.err
	}
	c.mu.Unlock()
	digest, err := c.remoteManifestDigest(ctx, image, arch)
	c.mu.Lock()
	c.digestCache[key] = remoteDigestEntry{digest: digest, err: err, expires: time.Now().Add(c.DigestCacheTTL)}
	c.mu.Unlock()
	return digest, err
}

// remoteManifestDigest queries the registry, giving up after
// remoteManifestTimeout.
func (c *Client) remoteManifestDigest(ctx context.Context, image, arch string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, remoteManifestTimeout)
	defer cancel()
	return c.Runtime.RemoteManifestDigest(ctx, image, arch)
}

// activeCacheKey filters caches to those whose host directories exist and
// returns the cache spec key for the active set.
func activeCacheKey(caches []CacheMount, home string) string {
	_, _, activeKey, _ := resolveCaches(caches, home, nil)
	return activeKey
}

// userImageName returns the Docker image name for a given base image and
// active cache configuration. The name includes a content hash so that
// different base images or cache sets produce distinct images without
// clobbering each other.
func userImageName(baseImage, cacheKey, platform string) string {
	h := sha256.Sum256([]byte(baseImage + "\x00" + cacheKey + "\x00" + platform))
	return "md-specialized-" + hex.EncodeToString(h[:16])
}

// cacheSpecKey returns a short hash over the requested cache specs. Returns
// empty string when caches is nil or empty. Only the spec is hashed, not the
// cache contents.
func cacheSpecKey(caches []CacheMount) string {
	if len(caches) == 0 {
		return ""
	}
	specs := make([]string, len(caches))
	for i, c := range caches {
		specs[i] = cacheSpecString(c)
	}
	sort.Strings(specs)
	h := sha256.Sum256([]byte(strings.Join(specs, ",")))
	return hex.EncodeToString(h[:8])
}

func cacheSpecString(c CacheMount) string {
	return strings.Join([]string{
		c.Name,
		filepath.ToSlash(c.HostPath),
		c.ContainerPath,
		strconv.FormatBool(c.ReadOnly),
		strconv.FormatBool(c.Shallow),
	}, "\x00")
}

type cacheSpecLabelMount struct {
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
	HostPath      string `json:"hostPath"`
	ContainerPath string `json:"containerPath"`
	ReadOnly      bool   `json:"readOnly,omitzero"`
	Shallow       bool   `json:"shallow,omitzero"`
}

// activeCacheSpecLabel returns a base64-encoded JSON list of active cache
// specs. It is stored as a label so callers can inspect which caches were
// actually baked into the specialized image, not just compare md.cache_key.
func activeCacheSpecLabel(active []activeCM) string {
	if len(active) == 0 {
		return ""
	}
	mounts := make([]CacheMount, len(active))
	for i, a := range active {
		mounts[i] = a.cm
		mounts[i].HostPath = a.hostPath
	}
	sort.Slice(mounts, func(i, j int) bool {
		return cacheSpecString(mounts[i]) < cacheSpecString(mounts[j])
	})
	labelMounts := make([]cacheSpecLabelMount, len(mounts))
	for i, m := range mounts {
		labelMounts[i] = cacheSpecLabelMount{
			Name:          m.Name,
			Description:   m.Description,
			HostPath:      filepath.ToSlash(m.HostPath),
			ContainerPath: m.ContainerPath,
			ReadOnly:      m.ReadOnly,
			Shallow:       m.Shallow,
		}
	}
	// The label is informational, so a host path that is not valid UTF-8 is
	// replaced with U+FFFD instead of failing the build.
	data, err := json.Marshal(labelMounts, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		panic("marshal active cache spec label: " + err.Error())
	}
	return base64.StdEncoding.EncodeToString(data)
}

// currentImageID returns the immutable ID of a specialized image matching its
// build inputs, or an empty ID when it needs rebuilding. Labels are inspected
// by ID so a concurrent tag replacement cannot change the image being checked.
func (c *Client) currentImageID(ctx context.Context, imageName, baseImage, platform string, caches []CacheMount) (string, error) {
	p := Platform(platform).Resolve()
	if err := p.Validate(); err != nil {
		return "", err
	}
	platform = p.String()
	user, err := c.userIdentity(ctx)
	if err != nil {
		return "", err
	}
	contextSHA, err := keysSHA(c.keysDir, user.owner())
	if err != nil {
		return "", err
	}
	activeKey := activeCacheKey(caches, c.Home)

	return c.matchingImageID(ctx, imageName, baseImage, platform, contextSHA, activeKey), nil
}

// invalidateImageBuildCache clears the cached image verification.
// Called after a successful image build or pruning so the next check re-evaluates.
func (c *Client) invalidateImageBuildCache() {
	c.mu.Lock()
	c.imageBuildCache = nil
	c.mu.Unlock()
}

// imageID returns the immutable ID for image.
func (c *Client) imageID(ctx context.Context, image string) (string, error) {
	id, err := c.Runtime.Run(ctx, "", "image", "inspect", image, "--format", "{{.Id}}")
	if err != nil {
		return "", fmt.Errorf("inspecting image %s ID: %w", image, err)
	}
	if id == "" {
		return "", fmt.Errorf("image %s has empty ID", image)
	}
	return id, nil
}

// baseImageDigest returns a stable digest label value for baseImage.
//
// It prefers the pulled repository digest because that records the registry
// artifact used as the base. Local-only images have no RepoDigests entry, so it
// falls back to the local image ID.
func (c *Client) baseImageDigest(ctx context.Context, baseImage string) (string, error) {
	if d, err := c.Runtime.Run(ctx, "", "image", "inspect", baseImage, "--format", "{{index .RepoDigests 0}}"); err == nil && d != "" && d != "<no value>" {
		return d, nil
	}
	if id, err := c.Runtime.Run(ctx, "", "image", "inspect", baseImage, "--format", "{{.Id}}"); err == nil && id != "" {
		return id, nil
	}
	return "", fmt.Errorf("cannot get base image digest for %s", baseImage)
}

// matchingImageID verifies the runtime image against its build inputs. A
// missing image or failed inspection requires a build, which reports runtime
// failures to the caller rather than treating an unverifiable image as current.
func (c *Client) matchingImageID(ctx context.Context, imageName, baseImage, platform, contextSHA, activeKey string) string {
	// Resolve the tag once and inspect this immutable image throughout.
	id, err := c.imageID(ctx, imageName)
	if err != nil {
		c.Logger.Log(ctx, slog.LevelDebug, "build needed: cannot resolve image", "image", imageName, "err", err)
		return ""
	}
	c.mu.Lock()
	e := c.imageBuildCache
	c.mu.Unlock()
	if e != nil && e.imageID == id && e.baseImage == baseImage && e.platform == platform && e.contextSHA == contextSHA && e.cacheKey == activeKey {
		return id
	}
	c.Logger.Log(ctx, slog.LevelDebug, "checking if image build needed", "image", imageName, "base", baseImage)
	// Quick check: does the specialized image have labels at all?
	currentDigest, err := c.Runtime.Run(ctx, "", "image", "inspect", id, "--format", `{{index .Config.Labels "md.base_digest"}}`)
	if err != nil || currentDigest == "" || currentDigest == "<no value>" {
		c.Logger.Log(ctx, slog.LevelDebug, "build needed: no base_digest label", "image", imageName)
		return ""
	}
	currentContext, err := c.Runtime.Run(ctx, "", "image", "inspect", id, "--format", `{{index .Config.Labels "md.context_sha"}}`)
	if err != nil || currentContext == "" || currentContext == "<no value>" {
		c.Logger.Log(ctx, slog.LevelDebug, "build needed: no context_sha label", "image", imageName)
		return ""
	}

	baseDigest, err := c.baseImageDigest(ctx, baseImage)
	if err != nil {
		c.Logger.Log(ctx, slog.LevelDebug, "build needed: cannot get base image digest", "base", baseImage)
		return ""
	}
	if currentDigest != baseDigest {
		c.Logger.Log(ctx, slog.LevelDebug, "build needed: base digest changed", "current", currentDigest, "base", baseDigest)
		return ""
	}

	currentArch, err := c.Runtime.ImageArchitecture(ctx, id)
	if err == nil && currentArch != "" {
		expectedArch, err := Platform(platform).Architecture()
		if err != nil {
			return ""
		}
		if currentArch != expectedArch {
			c.Logger.Log(ctx, slog.LevelDebug, "build needed: image architecture changed", "current", currentArch, "expected", expectedArch)
			return ""
		}
	}

	// For remote images, verify the local base is up to date with the registry.
	// Compare the per-platform manifest digest stored during the last build
	// against the current remote per-platform digest. This avoids the
	// manifest-list-vs-platform-manifest mismatch that occurs when comparing
	// RepoDigests[0] (manifest list digest) against the per-platform entry.
	// Errors are intentionally ignored: a registry failure is not a reason to rebuild;
	// the base digest label comparison above already catches locally-pulled updates.
	isLocal := c.Runtime.BaseImageIsLocal(ctx, baseImage)
	if !isLocal {
		c.Logger.Log(ctx, slog.LevelDebug, "checking remote manifest digest", "base", baseImage)
		storedManifest, err := c.Runtime.Run(ctx, "", "image", "inspect", id, "--format", `{{index .Config.Labels "md.base_manifest_digest"}}`)
		if err == nil && storedManifest != "" && storedManifest != "<no value>" {
			arch, err := Platform(platform).Architecture()
			if err != nil {
				return ""
			}
			remoteDigest, err := c.cachedRemoteManifestDigest(ctx, baseImage, arch)
			if err == nil && remoteDigest != storedManifest {
				c.Logger.Log(ctx, slog.LevelDebug, "build needed: remote manifest changed", "stored", storedManifest, "remote", remoteDigest)
				return ""
			}
		}
	}

	if currentContext != contextSHA {
		c.Logger.Log(ctx, slog.LevelDebug, "build needed: context SHA changed", "current", currentContext, "expected", contextSHA)
		return ""
	}

	currentKey, err := c.Runtime.Run(ctx, "", "image", "inspect", id, "--format", `{{index .Config.Labels "md.cache_key"}}`)
	if err != nil || currentKey == "<no value>" {
		currentKey = ""
	}
	if activeKey != currentKey {
		c.Logger.Log(ctx, slog.LevelDebug, "build needed: cache key changed", "current", currentKey, "expected", activeKey)
		return ""
	}

	c.Logger.Log(ctx, slog.LevelDebug, "image is up to date", "image", imageName)
	c.mu.Lock()
	c.imageBuildCache = &imageBuildCacheEntry{
		imageID:    id,
		baseImage:  baseImage,
		platform:   platform,
		contextSHA: contextSHA,
		cacheKey:   activeKey,
	}
	c.mu.Unlock()
	return id
}

// untagSpecializedImageIfBasedOn removes a specialized tag only when it still
// points at an image built from staleBaseDigest. A failed rebuild must not
// leave a tag advertising an image from the old base.
func (c *Client) untagSpecializedImageIfBasedOn(ctx context.Context, imageName, staleBaseDigest string) {
	// Another md process may have rebuilt the tag after the base pull.
	storedBaseDigest, err := c.Runtime.Run(ctx, "", "image", "inspect", imageName, "--format", `{{index .Config.Labels "md.base_digest"}}`)
	if err != nil || storedBaseDigest == "" || storedBaseDigest == "<no value>" || storedBaseDigest != staleBaseDigest {
		return
	}
	if err := c.Runtime.UntagImage(ctx, imageName); err != nil {
		c.Logger.Log(ctx, slog.LevelWarn, "failed to untag stale specialized image", "image", imageName, "err", err)
		return
	}
	c.Logger.Log(ctx, slog.LevelDebug, "untagged stale specialized image", "image", imageName, "base_digest", staleBaseDigest)
}

// resolveCaches determines which caches have existing host directories and
// computes the set of container directories that need to be pre-created.
// Returns the active caches (with resolved host paths), directories to
// pre-create, and the cache spec key. Caches whose host path does not exist
// are silently skipped. The caller receives an error for invalid mappings.
func resolveCaches(caches []CacheMount, home string, mountPaths []string) (active []activeCM, dirs []string, activeKey string, retErr error) {
	for _, cm := range caches {
		containerPath, err := ResolveMountTarget(cm.HostPath, cm.ContainerPath)
		if err != nil {
			return nil, nil, "", fmt.Errorf("cache mount %q: %w", cm.Name, err)
		}
		hostPath := ResolveHostPath(cm.HostPath, home)
		if _, err := os.Stat(hostPath); err != nil {
			continue
		}
		cm.ContainerPath = ResolveContainerPath(containerPath)
		a := activeCM{cm: cm, hostPath: hostPath}
		if cm.Shallow {
			entries, err := os.ReadDir(hostPath)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if !e.IsDir() {
					a.files = append(a.files, e.Name())
				}
			}
			if len(a.files) == 0 {
				continue
			}
		}
		active = append(active, a)
	}

	// activeKey reflects only the caches actually injected, not all requested.
	activeMounts := make([]CacheMount, len(active))
	for i, a := range active {
		activeMounts[i] = a.cm
		activeMounts[i].HostPath = a.hostPath
	}
	activeKey = cacheSpecKey(activeMounts)

	// Collect directories to pre-create:
	// - For cache destinations: intermediaries and the leaf itself.
	// - For runtime -v mount targets: intermediaries and the leaf itself.
	const base = "/home/user"
	seen := map[string]struct{}{}
	addDirWithParents := func(p string) {
		seen[p] = struct{}{}
		for dir := path.Dir(p); dir != base && dir != "." && dir != "/"; dir = path.Dir(dir) {
			seen[dir] = struct{}{}
		}
	}
	for _, a := range active {
		addDirWithParents(a.cm.ContainerPath)
	}
	for _, p := range mountPaths {
		addDirWithParents(p)
	}
	dirs = make([]string, 0, len(seen))
	for d := range seen {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	return active, dirs, activeKey, nil
}

// generateDockerfile produces the Dockerfile content for a specialized image.
//
// The instructions up to the coding-agent install depend only on the base image,
// rsc/specialized/, and the account identity, so builders reuse that layer when
// the SSH keys, cache set, or mount targets change. That content follows the
// install.
func generateDockerfile(baseImage string, active []activeCM, dirs []string, user userIdentity, baseDigest, contextSHA, activeKey, manifestDigest string) string {
	userOwner := user.owner()
	var df strings.Builder
	fmt.Fprintf(&df, "FROM %s\n", baseImage)
	// md owns the build-time identity and the startup metadata: an inherited
	// non-root USER would run the RUN layers below, and an inherited ENTRYPOINT
	// would run instead of the md entrypoint.
	df.WriteString("USER root\n")
	// The seed mirrors the image filesystem: root/ holds the entrypoint and the
	// contract check, usr/ the setup runner and scripts, which the development
	// account must read after the runner switches to it.
	df.WriteString("COPY --chown=root:root --chmod=755 root/ /root/\n")
	df.WriteString("COPY --chown=root:root --chmod=755 usr/ /usr/\n")
	// Refuse to build an image that cannot carry md, naming what the base image
	// is missing. check.sh owns the startup requirements; check bash first
	// because check.sh itself is a bash script.
	df.WriteString("RUN command -v bash >/dev/null 2>&1 || { echo \"md: the base image is missing bash, which the md startup contract requires\" >&2; exit 1; }\n")
	df.WriteString("RUN /root/setup/check.sh\n")
	// Place the account and its home at md's identity once, before the agent
	// install writes files as it. Rewriting ownership at startup would instead
	// copy the whole home into each container's writable layer. The line is
	// constant per host, so it keeps the agent layer reusable.
	fmt.Fprintf(&df, "RUN /root/setup/identity.sh %d %d\n", user.uid, user.gid)
	// Install before injecting host-owned caches and directories, which can make
	// the home unwritable to the account.
	df.WriteString("RUN /usr/local/bin/md-run-user-setup\n")
	// Each filesystem instruction after the agent install commits a layer on top
	// of it. Rootless Podman without native overlay diff took about 16 s per such
	// instruction on a 3.8 GB image, so copy the SSH files in one instruction and
	// move authorized_keys into place in the RUN below.
	df.WriteString("COPY --chown=root:root ssh_host_ed25519_key ssh_host_ed25519_key.pub authorized_keys /etc/ssh/\n")
	for _, a := range active {
		owner := userOwner
		if a.cm.ReadOnly {
			owner = "root:root"
		}
		if a.files != nil {
			// Shallow: copy only top-level files, skip subdirectories.
			// Flags must appear before the JSON array; the array contains only
			// sources and destination.
			for _, f := range a.files {
				fmt.Fprintf(&df, "COPY --from=cache-%s --chown=%s [%q, %q]\n", a.cm.Name, owner, f, a.cm.ContainerPath+"/")
			}
		} else {
			fmt.Fprintf(&df, "COPY --from=cache-%s --chown=%s [\".\", %q]\n", a.cm.Name, owner, a.cm.ContainerPath+"/")
		}
	}
	// Single RUN layer for file permissions and directory pre-creation.
	var run strings.Builder
	run.WriteString("chmod 0600 /etc/ssh/ssh_host_ed25519_key")
	run.WriteString(" && chmod 0644 /etc/ssh/ssh_host_ed25519_key.pub")
	run.WriteString(" && install -d -m 0700 /home/user/.ssh")
	run.WriteString(" && mv /etc/ssh/authorized_keys /home/user/.ssh/authorized_keys")
	fmt.Fprintf(&run, " && chown %s /home/user/.ssh /home/user/.ssh/authorized_keys", userOwner)
	run.WriteString(" && chmod 0400 /home/user/.ssh/authorized_keys")
	if len(dirs) > 0 {
		quoted := make([]string, len(dirs))
		for i, d := range dirs {
			quoted[i] = shellQuote(d)
		}
		joined := strings.Join(quoted, " ")
		fmt.Fprintf(&run, " && mkdir -p %s && chown %s %s", joined, userOwner, joined)
	}
	readOnlyPaths := readOnlyCachePaths(active)
	if len(readOnlyPaths) > 0 {
		quoted := make([]string, len(readOnlyPaths))
		for i, p := range readOnlyPaths {
			quoted[i] = shellQuote(p)
		}
		joined := strings.Join(quoted, " ")
		fmt.Fprintf(&run, " && chown -R root:root %s && chmod -R a-w %s", joined, joined)
	}
	fmt.Fprintf(&df, "RUN %s\n", run.String())
	fmt.Fprintf(&df, "LABEL md.image_type=%q\n", imageTypeSpecialized)
	fmt.Fprintf(&df, "LABEL md.base_image=%q\n", baseImage)
	fmt.Fprintf(&df, "LABEL md.base_digest=%q\n", baseDigest)
	fmt.Fprintf(&df, "LABEL md.context_sha=%q\n", contextSHA)
	fmt.Fprintf(&df, "LABEL md.cache_key=%q\n", activeKey)
	fmt.Fprintf(&df, "LABEL md.cache_spec=%q\n", activeCacheSpecLabel(active))
	fmt.Fprintf(&df, "LABEL md.base_manifest_digest=%q\n", manifestDigest)
	df.WriteString("ENTRYPOINT []\n")
	df.WriteString("CMD [\"/root/start.sh\"]\n")
	return df.String()
}

func readOnlyCachePaths(active []activeCM) []string {
	seen := make(map[string]struct{})
	for _, a := range active {
		if a.cm.ReadOnly {
			seen[a.cm.ContainerPath] = struct{}{}
		}
	}
	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// buildSpecializedImage builds the per-user Docker image by generating a
// Dockerfile and running the default runtime builder. It returns the immutable
// image ID for the built image.
//
// Specialized image build trade-offs:
//
//   - Docker's default build driver is the fastest and simplest path. It uses
//     the Docker daemon-local image store, so it can resolve base images such as
//     md-user-local that were created by `md build-image`, and the resulting
//     image is available locally without an explicit --load export/import step.
//     Its shared BuildKit cache is the reuse mechanism for the coding-agent
//     layer. Docker may garbage-collect those records, and md cannot delete
//     only its own without a broad `docker builder prune`.
//
//   - A temporary buildx docker-container builder isolates BuildKit state. Docker
//     documents docker-container builders as dedicated BuildKit containers whose
//     state is stored separately; removing the builder without --keep-state
//     removes that state, which would discard the coding-agent layer after each
//     build. Its other costs are builder creation/removal, possible BuildKit
//     image pull/boot, and --load export/import because non-default drivers do
//     not automatically load images into Docker's local image store.
//
//   - A docker-container builder cannot resolve images that exist only in the
//     Docker daemon-local image store. If the generated Dockerfile says
//     `FROM md-user-local`, BuildKit treats it as a registry reference and may
//     try docker.io/library/md-user-local:latest. Local bases and offline
//     fallback to an already-pulled remote base therefore need the default Docker
//     builder unless the base is made available another way.
//
//   - Fully isolated Docker builds for local bases are possible but heavy. Docker
//     documents additional build contexts, including container images via
//     docker-image:// and local OCI layout directories via oci-layout://. In
//     practice this means pushing/tagging the local base through a local registry,
//     or exporting/converting it to an OCI layout before the specialized build.
//     Both add IO, lifecycle management, and failure modes, so they are worse
//     when startup latency matters.
//
//   - Podman has no equivalent isolated buildx builder: `podman buildx build` is
//     documented as an alias for `podman build`. Its default --layers=true keeps
//     intermediate images in the local store; md relies on them to reuse the
//     coding-agent layer, and they share their layers with the specialized
//     images built on them.
//
// keysDir contains SSH host keys and authorized_keys. home resolves "~/" in
// cache HostPaths. mountPaths lists container-side -v mount targets to
// pre-create with user ownership. noCache rebuilds every layer, including the
// coding-agent install. The caller validates platform and caches.
func (c *Client) buildSpecializedImage(ctx context.Context, stdout, stderr io.Writer, imageName, baseImage, platform string, caches []CacheMount, mountPaths []string, quiet, noCache bool) (string, error) {
	c.Logger.Log(ctx, slog.LevelDebug, "building specialized image", "image", imageName, "base", baseImage)
	platform = Platform(platform).Resolve().String()
	arch, err := Platform(platform).Architecture()
	if err != nil {
		return "", err
	}
	user, err := c.userIdentity(ctx)
	if err != nil {
		return "", err
	}
	targetImageIDBefore, _ := c.imageID(ctx, imageName)
	var baseImageIDBefore string
	var baseImageIDAfter string
	// References without an explicit registry are ambiguous: they may name a
	// local image tag or a Docker Hub repository. Prefer an existing local
	// image; otherwise pull from the default registry.
	isLocal := c.Runtime.BaseImageIsLocal(ctx, baseImage)
	remoteBasePulled := false
	if isLocal {
		if _, err := c.Runtime.Run(ctx, "", "image", "inspect", baseImage, "--format", "{{.Id}}"); err != nil {
			return "", fmt.Errorf("local image %s not found; build it first with 'md build-image'", baseImage)
		}
		if !quiet {
			_, _ = fmt.Fprintf(stdout, "- Using local base image %s.\n", baseImage)
		}
	} else {
		// Compare the local image ID before and after pull to detect changes.
		baseImageIDBefore, _ = c.imageID(ctx, baseImage)
		baseDigestBefore, _ := c.baseImageDigest(ctx, baseImage)
		if !quiet {
			_, _ = fmt.Fprintf(stdout, "- Pulling base image %s ...\n", baseImage)
		}
		pullErr := c.pullBaseImage(ctx, stdout, stderr, baseImage, platform, baseImageIDBefore != "", quiet)
		if pullErr != nil {
			if baseImageIDBefore == "" {
				return "", pullErr
			}
			c.Logger.Log(ctx, slog.LevelWarn, "failed to pull base image; using local copy", "image", baseImage, "err", pullErr)
			if !quiet {
				_, _ = fmt.Fprintf(stdout, "- Warning: failed to pull base image %s; using local copy.\n", baseImage)
			}
		} else {
			remoteBasePulled = true
			baseImageIDAfter, _ = c.imageID(ctx, baseImage)
			if baseImageIDBefore != "" && baseImageIDAfter != "" && baseImageIDBefore != baseImageIDAfter {
				c.untagSpecializedImageIfBasedOn(ctx, imageName, baseDigestBefore)
			}
			if !quiet {
				if baseImageIDBefore != "" && baseImageIDBefore == baseImageIDAfter {
					_, _ = fmt.Fprintf(stdout, "  Base image is up to date.\n")
				} else if v := c.getImageVersionLabel(ctx, baseImage); strings.HasPrefix(v, "v") {
					_, _ = fmt.Fprintf(stdout, "  Version: %s\n", v)
				}
			}
		}
	}

	c.Logger.Log(ctx, slog.LevelDebug, "base image ready, fetching base image digest")
	// Get base image digest for label.
	baseDigest, err := c.baseImageDigest(ctx, baseImage)
	if err != nil {
		return "", err
	}
	var manifestDigest string
	if remoteBasePulled {
		// Pull may have advanced the base beyond the cached registry digest.
		// Discard that observation so the next warm check cannot reject this
		// build against an older digest until DigestCacheTTL expires.
		c.mu.Lock()
		delete(c.digestCache, c.remoteDigestCacheKey(baseImage, arch))
		c.mu.Unlock()
		manifestDigest, _ = c.cachedRemoteManifestDigest(ctx, baseImage, arch)
	}

	contextSHA, err := keysSHA(c.keysDir, user.owner())
	if err != nil {
		return "", fmt.Errorf("computing keys SHA: %w", err)
	}

	active, dirs, activeKey, err := resolveCaches(caches, c.Home, mountPaths)
	if err != nil {
		return "", err
	}

	if !quiet {
		_, _ = fmt.Fprintf(stdout, "- Building container image %s from %s ...\n", imageName, baseImage)
		// Report skipped caches (host dir does not exist).
		activeNames := make([]string, 0, len(active))
		for _, a := range active {
			activeNames = append(activeNames, a.cm.Name)
		}
		for _, cm := range caches {
			if !slices.Contains(activeNames, cm.Name) {
				_, _ = fmt.Fprintf(stdout, "  Cache %s: %s not found, skipping\n", cm.Name, ResolveHostPath(cm.HostPath, c.Home))
			}
		}
		for _, a := range active {
			var files int64
			var size int64
			if a.files != nil {
				// Shallow: only top-level files are copied.
				files = int64(len(a.files))
				for _, f := range a.files {
					if info, err := os.Stat(filepath.Join(a.hostPath, f)); err == nil {
						size += info.Size()
					}
				}
			} else {
				files, size = dirStats(a.hostPath)
			}
			_, _ = fmt.Fprintf(stdout, "  Cache %s: %s files, %s\n", a.cm.Name, formatCount(files), FormatBytes(size))
		}
	}

	// Generate a temporary build context containing SSH keys and a Dockerfile.
	// Cache directories are mounted via --build-context so their contents are
	// read directly from the host without copying into the context dir.
	tmpDir, err := os.MkdirTemp("", "md-specialized-*")
	if err != nil {
		return "", fmt.Errorf("creating build temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	contextDir := filepath.Join(tmpDir, "context")
	if err := os.Mkdir(contextDir, 0o700); err != nil {
		return "", fmt.Errorf("creating build context: %w", err)
	}

	for _, name := range []string{"ssh_host_ed25519_key", "ssh_host_ed25519_key.pub", "authorized_keys"} {
		data, err := os.ReadFile(filepath.Join(c.keysDir, name)) //nolint:gosec // name is from a hardcoded list
		if err != nil {
			return "", fmt.Errorf("reading %s: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(contextDir, filepath.Base(name)), data, 0o600); err != nil { //nolint:gosec // name is from a hardcoded list
			return "", fmt.Errorf("staging %s: %w", name, err)
		}
	}
	if err := stageStartupScripts(contextDir); err != nil {
		return "", err
	}

	df := generateDockerfile(baseImage, active, dirs, user, baseDigest, contextSHA, activeKey, manifestDigest)
	c.Logger.Log(ctx, slog.LevelDebug, "generated Dockerfile", "content", df)

	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte(df), 0o644); err != nil { //nolint:gosec // Dockerfile is ephemeral, world-readable is fine
		return "", fmt.Errorf("writing Dockerfile: %w", err)
	}

	// Build the image. Layer reuse keeps the coding-agent install across
	// per-launch changes; see generateDockerfile. We omit --pull so BuildKit
	// won't re-pull the base (we already pulled above).
	iidFile := filepath.Join(tmpDir, "iid")
	buildArgs := []string{"build"}
	if noCache {
		buildArgs = append(buildArgs, "--no-cache")
	}
	// The creation time is a build argument, not a Dockerfile LABEL, so it never
	// changes a cached layer.
	buildArgs = append(buildArgs, "--platform", platform, "-t", imageName, "--iidfile", filepath.ToSlash(iidFile), "--label", createdLabel+"="+strconv.FormatInt(time.Now().Unix(), 10))
	for _, a := range active {
		buildArgs = append(buildArgs, "--build-context", fmt.Sprintf("cache-%s=%s", a.cm.Name, filepath.ToSlash(a.hostPath)))
	}
	buildArgs = append(buildArgs, filepath.ToSlash(contextDir))

	runBuild := func() error {
		if quiet {
			// Capture both streams. A contract failure prints its reason from md's own
			// startup check, and the runtimes do not agree on whether build output
			// goes to stdout or stderr.
			var output strings.Builder
			if err := c.Runtime.RunOut(ctx, "", &output, &output, buildArgs...); err != nil {
				return buildImageError(err, output.String())
			}
			return nil
		}
		if err := c.Runtime.RunOut(ctx, "", stdout, stderr, buildArgs...); err != nil {
			return buildImageError(err, "")
		}
		return nil
	}
	buildErr := runBuild()
	if buildErr != nil && isStaleBuilderCacheErr(buildErr) {
		if !quiet {
			_, _ = fmt.Fprintln(stdout, "- Stale BuildKit cache detected; pruning and retrying ...")
		}
		if _, pruneErr := c.Runtime.Run(ctx, "", "builder", "prune", "-f"); pruneErr != nil {
			return "", buildErr
		}
		buildErr = runBuild()
	}
	if buildErr != nil {
		return "", buildErr
	}
	imageIDData, err := os.ReadFile(iidFile) //nolint:gosec // iidFile is created under our private temporary build context.
	if err != nil {
		return "", fmt.Errorf("reading built image ID: %w", err)
	}
	imageID := strings.TrimSpace(string(imageIDData))
	if imageID == "" {
		return "", errors.New("reading built image ID: empty iidfile")
	}
	// Remove the specialized image first: it is a child of the replaced base.
	c.removeReplacedImage(ctx, stdout, quiet, targetImageIDBefore, imageID, "specialized image")
	c.removeReplacedImage(ctx, stdout, quiet, baseImageIDBefore, baseImageIDAfter, "base image")
	return imageID, nil
}

// basePullTimeout bounds a base image pull when a local copy can stand in for
// it. The caller holds the build lock, so a pull that never completes, as when
// the runtime cannot reach the registry, would otherwise block every launch.
// A pull that runs past it resumes on a later build from the layers it
// completed.
const basePullTimeout = 5 * time.Minute

// pullBaseImage pulls baseImage for platform. When haveLocal reports a local
// copy to fall back on, it gives up after basePullTimeout; a first pull is
// bounded only by ctx.
func (c *Client) pullBaseImage(ctx context.Context, stdout, stderr io.Writer, baseImage, platform string, haveLocal, quiet bool) error {
	pullCtx := ctx
	if haveLocal {
		var cancel context.CancelFunc
		pullCtx, cancel = context.WithTimeout(ctx, basePullTimeout)
		defer cancel()
	}
	var err error
	if quiet {
		_, err = c.Runtime.Run(pullCtx, "", "pull", "--platform", platform, baseImage)
	} else {
		err = c.Runtime.RunOut(pullCtx, "", stdout, stderr, "pull", "--platform", platform, baseImage)
	}
	if err == nil {
		return nil
	}
	if ctx.Err() == nil && errors.Is(pullCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("pulling base image: no result after %s: %w", basePullTimeout, err)
	}
	return fmt.Errorf("pulling base image: %w", err)
}

// removeReplacedImage removes previousID when a build or pull replaced it with
// currentID and no tag names it anymore.
//
// Removing an image by ID deletes it with its remaining tags, so an image the
// user tagged separately, such as an older md-user release, is kept. The
// runtime refuses to remove an image that a container or a child image still
// uses; that image is kept for PruneImages to reclaim later.
func (c *Client) removeReplacedImage(ctx context.Context, stdout io.Writer, quiet bool, previousID, currentID, description string) {
	if previousID == "" || currentID == "" || previousID == currentID {
		return
	}
	tags, err := c.Runtime.Run(ctx, "", "image", "inspect", "--format", "{{len .RepoTags}}", previousID)
	if err != nil || tags != "0" {
		c.Logger.Log(ctx, slog.LevelDebug, "keeping replaced image", "image", previousID, "description", description, "tags", tags, "err", err)
		return
	}
	if _, err := c.Runtime.Run(ctx, "", "rmi", previousID); err != nil {
		c.Logger.Log(ctx, slog.LevelDebug, "keeping replaced image", "image", previousID, "description", description, "err", err)
		return
	}
	if !quiet {
		_, _ = fmt.Fprintf(stdout, "  Removed replaced %s %s.\n", description, shortImageID(previousID))
	}
}

func shortImageID(imageID string) string {
	id := strings.TrimPrefix(imageID, "sha256:")
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}

func stageStartupScripts(contextDir string) error {
	return extractEmbeddedTreeTo(specializedBuildContextPrefix, contextDir)
}

// ensureSSH creates the SSH keys, authorized_keys, ~/.ssh/config.d, and the
// ~/.ssh/config include that specialized images and per-container SSH configs
// depend on, reporting generated keys to stdout. It runs at most once
// successfully per Client; a failure is returned and retried by the next call.
//
// Warmup, Launch, Fork, and Revive call it before any other side effect: Warmup
// and Launch after validating the platform and caches, Launch, Fork, and Revive
// after checking their repositories. Checks that need the runtime or host
// state, such as memory limits and mount directories, run later. Operations on an existing container use the
// files its launch created.
func (c *Client) ensureSSH(stdout io.Writer) error {
	c.sshMu.Lock()
	defer c.sshMu.Unlock()
	if c.sshReady {
		return nil
	}
	if err := c.setupSSHLocked(stdout); err != nil {
		return fmt.Errorf("setting up SSH keys: %w", err)
	}
	c.sshReady = true
	return nil
}

// setupSSHLocked idempotently creates the files ensureSSH documents. The caller
// holds sshMu.
func (c *Client) setupSSHLocked(stdout io.Writer) error {
	for _, d := range []string{
		filepath.Dir(c.HostKeyPath), // ~/.config/md/
		filepath.Join(c.Home, ".ssh", "config.d"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	sshDir := filepath.Join(c.Home, ".ssh")
	if err := ensureSSHConfigInclude(stdout, sshDir); err != nil {
		return err
	}
	if err := ensureEd25519Key(stdout, c.UserKeyPath, "md-user"); err != nil {
		return err
	}
	if err := ensureEd25519Key(stdout, c.HostKeyPath, "md-host"); err != nil {
		return err
	}
	pubKey, err := os.ReadFile(c.UserKeyPath + ".pub")
	if err != nil {
		return err
	}
	authKeysPath := filepath.Join(c.keysDir, "authorized_keys")
	if existing, _ := os.ReadFile(authKeysPath); bytes.Equal(existing, pubKey) { //nolint:gosec // path is from trusted config dir
		return nil
	}
	return os.WriteFile(authKeysPath, pubKey, 0o600) //nolint:gosec // path is constructed from trusted config dir
}

func (c *Client) userIdentity(ctx context.Context) (userIdentity, error) {
	info, err := c.Runtime.Info(ctx)
	if err != nil {
		return userIdentity{}, err
	}
	return resolveUserIdentity(c.Runtime.Name(), runtime.GOOS, info, os.Getuid(), os.Getgid()), nil
}

// isStaleBuilderCacheErr reports whether err looks like a BuildKit cache
// corruption error caused by a file that existed in a previous build context
// snapshot but has since been deleted from the host. This most commonly affects
// shallow caches: because each file gets its own COPY instruction, BuildKit
// stores per-file refs; if any of those files is later deleted, the next build
// fails to checksum the stale ref. Non-shallow caches copy "." so deleted files
// fall out naturally without leaving dangling refs.
func isStaleBuilderCacheErr(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "failed to compute cache key") || strings.Contains(s, "failed to calculate checksum of ref")
}

// buildImageError wraps a failed image build with the tail of its output, so the
// reason is visible whichever stream the runtime used. A conforming base image
// failure is the md startup contract check, which exits naming what is missing.
func buildImageError(err error, output string) error {
	const maxLines = 100
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	if tail := strings.TrimSpace(strings.Join(lines, "\n")); tail != "" {
		return fmt.Errorf("building image: %w\n%s", err, tail)
	}
	return fmt.Errorf("building image: %w", err)
}

// dirStats returns the number of regular files and total byte size under dir.
// Unreadable entries are silently skipped.
func dirStats(dir string) (files, n int64) {
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				files++
				n += info.Size()
			}
		}
		return nil
	})
	return files, n
}

// formatCount formats n with comma thousands separators (e.g. 1234567 → "1,234,567").
func formatCount(n int64) string {
	s := strconv.FormatInt(n, 10)
	start := len(s) % 3
	var b strings.Builder
	b.Grow(len(s) + len(s)/3)
	if start > 0 {
		b.WriteString(s[:start])
	}
	for i := start; i < len(s); i += 3 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// ResolveContainerPath expands "~" or a leading "~/" to the container user's
// home directory; other paths are returned unchanged.
func ResolveContainerPath(p string) string {
	if p == "" {
		return ""
	}
	suffix, ok := homePathSuffix(p, false)
	if !ok {
		return path.Clean(p)
	}
	if suffix == "" {
		return "/home/user"
	}
	return path.Join("/home/user", suffix)
}

// ResolveHostPath expands "~" or a leading "~/" (or "~\" on Windows) to home;
// other paths are returned unchanged.
func ResolveHostPath(p, home string) string {
	if p == "" {
		return ""
	}
	if home == "" {
		return filepath.ToSlash(filepath.Clean(p))
	}
	suffix, ok := homePathSuffix(p, true)
	if !ok {
		return filepath.ToSlash(filepath.Clean(p))
	}
	return filepath.ToSlash(filepath.Join(home, suffix))
}

// IsHomeRelativeHostPath reports whether p is a path within the host user's
// home directory using md's supported home-relative syntax.
func IsHomeRelativeHostPath(p string) bool {
	suffix, ok := homePathSuffix(p, true)
	return ok && !escapesHome(filepath.ToSlash(filepath.Clean(suffix)))
}

// ResolveMountTarget validates a host-to-container mapping and returns its
// effective container path. An empty container path mirrors a home-relative
// host path. The returned path retains "~" notation so [ResolveContainerPath]
// can expand it against the container user's home directory later.
func ResolveMountTarget(hostPath, containerPath string) (string, error) {
	if hostPath == "" {
		return "", errors.New("host path is required")
	}
	hostSuffix, homeRelative := homePathSuffix(hostPath, true)
	if !filepath.IsAbs(hostPath) && !path.IsAbs(hostPath) && !homeRelative {
		return "", errors.New("host path must be absolute or home-relative")
	}
	if homeRelative && escapesHome(filepath.ToSlash(filepath.Clean(hostSuffix))) {
		return "", errors.New("host path must not escape home")
	}
	containerPath = defaultMountTarget(hostSuffix, homeRelative, containerPath)
	if containerPath == "" {
		return "", errors.New("container path is required")
	}
	containerSuffix, containerHomeRelative := homePathSuffix(containerPath, false)
	if !path.IsAbs(containerPath) && !containerHomeRelative {
		return "", errors.New("container path must be absolute or home-relative")
	}
	if containerHomeRelative && escapesHome(path.Clean(containerSuffix)) {
		return "", errors.New("container path must not escape home")
	}
	return containerPath, nil
}

func defaultMountTarget(hostSuffix string, hostHomeRelative bool, containerPath string) string {
	if containerPath != "" || !hostHomeRelative {
		return containerPath
	}
	if hostSuffix == "" {
		return "~"
	}
	return "~/" + path.Clean(filepath.ToSlash(hostSuffix))
}

func escapesHome(clean string) bool {
	return clean == ".." || strings.HasPrefix(clean, "../")
}

func homePathSuffix(p string, windowsBackslash bool) (string, bool) {
	if p == "~" {
		return "", true
	}
	if strings.HasPrefix(p, "~/") {
		return p[2:], true
	}
	if windowsBackslash && runtime.GOOS == "windows" && strings.HasPrefix(p, `~\`) {
		return p[2:], true
	}
	return "", false
}

// Harness identifies an agent harness whose config directories are mounted
// into a container.
type Harness string

// Known agent harnesses.
const (
	HarnessAmp         Harness = "amp"
	HarnessAndroid     Harness = "android"
	HarnessAntigravity Harness = "antigravity"
	HarnessClaude      Harness = "claude"
	HarnessCodex       Harness = "codex"
	HarnessDsh         Harness = "dsh"
	HarnessGoose       Harness = "goose"
	HarnessKilo        Harness = "kilo"
	HarnessKimi        Harness = "kimi"
	HarnessOpencode    Harness = "opencode"
	HarnessPi          Harness = "pi"
	HarnessQwen        Harness = "qwen"
)

// AgentPaths groups the relative host directory paths for one or more agent
// harnesses. Paths under HomePaths are relative to $HOME, XDGConfigPaths to
// $XDG_CONFIG_HOME (~/.config), LocalSharePaths to $XDG_DATA_HOME
// (~/.local/share), and LocalStatePaths to $XDG_STATE_HOME (~/.local/state).
type AgentPaths struct {
	// Description is a short human-readable label for the harness (e.g.
	// "Claude Code"). Displayed in settings UI.
	Description string
	// ReadOnly mounts all paths in this group read-only.
	ReadOnly bool

	HomePaths       []string
	XDGConfigPaths  []string
	LocalSharePaths []string
	LocalStatePaths []string
}

type agentMountRoot struct {
	hostPath      string
	containerPath string
	readOnly      bool
}

// HarnessMounts maps each known harness to its path configuration.
var HarnessMounts = map[Harness]AgentPaths{
	HarnessAmp:         {Description: "Amp", HomePaths: []string{".amp"}, XDGConfigPaths: []string{"amp"}, LocalSharePaths: []string{"amp"}},
	HarnessAndroid:     {Description: "Android Studio", HomePaths: []string{".android"}},
	HarnessAntigravity: {Description: "Antigravity", HomePaths: []string{".gemini"}},
	HarnessClaude:      {Description: "Claude Code", HomePaths: []string{".claude"}},
	HarnessCodex:       {Description: "Codex", HomePaths: []string{".codex"}},
	HarnessDsh:         {Description: "DeepSeek Harness", HomePaths: []string{".dsh"}},
	HarnessGoose:       {Description: "Goose", XDGConfigPaths: []string{"goose"}, LocalSharePaths: []string{"goose"}},
	HarnessKilo:        {Description: "Kilo Code", HomePaths: []string{".kilocode"}},
	HarnessKimi:        {Description: "Kimi", HomePaths: []string{".kimi"}},
	HarnessOpencode:    {Description: "OpenCode", XDGConfigPaths: []string{"opencode"}, LocalSharePaths: []string{"opencode"}, LocalStatePaths: []string{"opencode"}},
	HarnessPi:          {Description: "Pi", HomePaths: []string{".pi"}},
	HarnessQwen:        {Description: "Qwen Code", HomePaths: []string{".qwen"}},
}

// Mount defines a host directory to bind-mount into the running container.
type Mount struct {
	// HostPath is the absolute path on the host. "~" and "~/" resolve to the
	// host user's home directory.
	HostPath string
	// ContainerPath is the path inside the container. "~" and "~/" resolve to
	// the container user's home directory via [ResolveContainerPath]. When empty,
	// it mirrors a home-relative HostPath via [ResolveMountTarget].
	ContainerPath string
	// ReadOnly mounts the host path read-only.
	ReadOnly bool
}

func (m *Mount) mountKey() string {
	return m.HostPath + "\x00" + m.ContainerPath + "\x00" + strconv.FormatBool(m.ReadOnly)
}

func (m *Mount) dockerArg(home string) (string, error) {
	containerPath, err := ResolveMountTarget(m.HostPath, m.ContainerPath)
	if err != nil {
		return "", fmt.Errorf("mount paths: %w", err)
	}
	hostPath := ResolveHostPath(m.HostPath, home)
	info, err := os.Stat(hostPath)
	if err != nil {
		return "", fmt.Errorf("mount host path %q: %w", hostPath, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("mount host path %q is not a directory", hostPath)
	}
	containerPath = ResolveContainerPath(containerPath)
	arg := filepath.ToSlash(hostPath) + ":" + containerPath
	if m.ReadOnly {
		arg += ":ro"
	}
	return arg, nil
}

// CacheMount defines a host directory to copy into the specialized container
// image. Well-known caches are defined in [WellKnownCaches]; custom caches can
// be constructed directly.
type CacheMount struct {
	// Name identifies the cache in progress output and Docker build contexts.
	// It must match [a-z0-9][a-z0-9-]*, e.g. "go-mod".
	Name string
	// Description is a short human-readable label for the cache group (e.g.
	// "Go module cache"). Displayed in settings UI.
	Description string
	// HostPath is the absolute path on the host. "~" and "~/" resolve to the
	// host user's home directory.
	HostPath string
	// ContainerPath is the path inside the container. "~" and "~/" resolve to
	// the container user's home directory via [ResolveContainerPath]. When empty,
	// it mirrors a home-relative HostPath via [ResolveMountTarget].
	ContainerPath string
	// ReadOnly copies the cache into the image as root-owned, non-writable files.
	ReadOnly bool
	// Shallow copies only top-level files from HostPath, ignoring
	// subdirectories. Useful for directories like ~/.android where only a few
	// files (debug.keystore, adbkey) are needed but subdirectories (avd/,
	// cache/) are large and unwanted.
	Shallow bool
}

// validateCacheMounts rejects names that cannot be used as Docker build
// context and stage identifiers. Without this, invalid user-provided names fail
// later as opaque Docker "invalid reference format" errors.
func validateCacheMounts(caches []CacheMount) error {
	for _, c := range caches {
		if !reCacheMountName.MatchString(c.Name) {
			return fmt.Errorf("cache mount name %q is invalid; use [a-z0-9][a-z0-9-]*", c.Name)
		}
		if _, err := ResolveMountTarget(c.HostPath, c.ContainerPath); err != nil {
			return fmt.Errorf("cache mount %q: %w", c.Name, err)
		}
	}
	return nil
}

// errToolNotInstalled marks a probe whose tool is absent from PATH; the
// caller keeps the cache's default host path.
var errToolNotInstalled = errors.New("tool not installed")

var reStoreVersion = regexp.MustCompile(`/v\d+$`)

// pnpmDefaultStorePath returns the platform default pnpm store for hosts
// without a probeable pnpm: ~/Library/pnpm/store on macOS, hypothesized from
// the "Library/pnpm/store" string embedded in the darwin/arm64 pnpm
// executable; confirm against a macOS host before treating it as settled.
// ~/.local/share/pnpm/store elsewhere.
func pnpmDefaultStorePath() string {
	if runtime.GOOS == "darwin" {
		return "~/Library/pnpm/store"
	}
	return "~/.local/share/pnpm/store"
}

// toolCacheDir runs a host tool command that prints a directory the tool
// owns and returns it slash-normalized. It runs from the home directory:
// npm, pnpm, and go read the project configuration of the working directory,
// but the result must describe the host whatever repository md starts from.
func toolCacheDir(ctx context.Context, name string, args ...string) (string, error) {
	// Bound the probe so a hung tool cannot stall image builds.
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(probeCtx, name, args...) //nolint:gosec // G204: name is a fixed tool name from the probe call sites.
	cmd.Dir = home
	// uv colors the path when the host sets FORCE_COLOR or CLICOLOR_FORCE; NO_COLOR overrides both.
	cmd.Env = append(cmd.Environ(), "NO_COLOR=1")
	out, err := cmd.Output()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", errToolNotInstalled
		}
		return "", fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	p := lastLine(out)
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%s %s: unexpected output %q", name, strings.Join(args, " "), p)
	}
	return filepath.ToSlash(p), nil
}

// lastLine returns the last non-empty line of out, trimmed.
func lastLine(out []byte) string {
	lines := strings.Split(string(out), "\n")
	for line := range slices.Backward(lines) {
		if s := strings.TrimSpace(lines[line]); s != "" {
			return s
		}
	}
	return ""
}

// WellKnownCache is a predefined build-tool cache whose host location the tool
// decides. Call [WellKnownCache.Resolve] to get the mounts.
type WellKnownCache struct {
	// Name is the short name that selects the cache.
	Name string
	// Description is a human-readable summary.
	Description string

	// commands print the host directory of the first mount. Each is an
	// alternative for when the tool of the previous one is not installed.
	// Empty when no tool reports the location.
	commands [][]string
	// mounts hold the default host locations. Several are used when the tool
	// splits its cache, such as cargo's registry index and git sources.
	mounts []CacheMount
}

// ContainerPaths returns where the cache is mounted in the container.
func (c *WellKnownCache) ContainerPaths() []string {
	paths := make([]string, len(c.mounts))
	for i := range c.mounts {
		paths[i] = c.mounts[i].ContainerPath
	}
	return paths
}

// Resolve asks the host tool where it keeps the cache, so a custom
// configuration (PNPM_HOME, .npmrc, GOPATH, ...) lands in the image instead of
// a default the tool never uses. Each call runs the tool, for at most 5
// seconds.
//
// The mounts are usable even with an error: the cache keeps its default
// location when the lookup fails. A tool that is not installed is not an
// error.
func (c *WellKnownCache) Resolve(ctx context.Context) ([]CacheMount, error) {
	mounts := slices.Clone(c.mounts)
	for i := range mounts {
		mounts[i].Description = c.Description
	}
	for _, cmd := range c.commands {
		p, err := toolCacheDir(ctx, cmd[0], cmd[1:]...)
		if errors.Is(err, errToolNotInstalled) {
			continue
		}
		if err != nil {
			return mounts, err
		}
		if c.Name == "pnpm" {
			// pnpm store path ends in the store-format version (e.g. /v11);
			// the parent directory is the stable mount unit across upgrades.
			p = reStoreVersion.ReplaceAllString(p, "")
		}
		mounts[0].HostPath = p
		break
	}
	return mounts, nil
}

// WellKnownCaches returns the predefined build-tool caches sorted by name. It
// does not run any tool.
func WellKnownCaches() []WellKnownCache {
	return []WellKnownCache{
		{
			Name:        "android-keys",
			Description: "Android debug keystore and ADB keys",
			mounts:      []CacheMount{{Name: "android-keys", HostPath: "~/.android", ContainerPath: "/home/user/.android", Shallow: true}},
		},
		{
			Name:        "bun",
			Description: "Bun package manager",
			commands:    [][]string{{"bun", "pm", "cache"}},
			mounts:      []CacheMount{{Name: "bun", HostPath: "~/.bun/install/cache", ContainerPath: "/home/user/.bun/install/cache"}},
		},
		{
			Name:        "cargo",
			Description: "Rust cargo registry and git",
			mounts: []CacheMount{
				{Name: "cargo-registry", HostPath: "~/.cargo/registry", ContainerPath: "/home/user/.cargo/registry"},
				{Name: "cargo-git", HostPath: "~/.cargo/git", ContainerPath: "/home/user/.cargo/git"},
			},
		},
		{
			Name:        "go-mod",
			Description: "Go module cache",
			commands:    [][]string{{"go", "env", "GOMODCACHE"}},
			mounts:      []CacheMount{{Name: "go-mod", HostPath: "~/go/pkg/mod", ContainerPath: "/home/user/go/pkg/mod"}},
		},
		{
			Name:        "gradle",
			Description: "Gradle caches and wrapper",
			mounts: []CacheMount{
				{Name: "gradle-caches", HostPath: "~/.gradle/caches", ContainerPath: "/home/user/.gradle/caches"},
				{Name: "gradle-wrapper", HostPath: "~/.gradle/wrapper/dists", ContainerPath: "/home/user/.gradle/wrapper/dists"},
			},
		},
		{
			Name:        "maven",
			Description: "Maven repository",
			mounts:      []CacheMount{{Name: "maven", HostPath: "~/.m2/repository", ContainerPath: "/home/user/.m2/repository"}},
		},
		{
			Name:        "npm",
			Description: "npm cache",
			commands:    [][]string{{"npm", "config", "get", "cache"}},
			mounts:      []CacheMount{{Name: "npm", HostPath: "~/.npm", ContainerPath: "/home/user/.npm"}},
		},
		{
			Name:        "pip",
			Description: "Python pip cache",
			commands:    [][]string{{"pip", "cache", "dir"}, {"pip3", "cache", "dir"}},
			mounts:      []CacheMount{{Name: "pip", HostPath: "~/.cache/pip", ContainerPath: "/home/user/.cache/pip"}},
		},
		{
			Name:        "pnpm",
			Description: "pnpm store",
			commands:    [][]string{{"pnpm", "store", "path"}},
			mounts:      []CacheMount{{Name: "pnpm", HostPath: pnpmDefaultStorePath(), ContainerPath: "/home/user/.local/share/pnpm/store"}},
		},
		{
			Name:        "uv",
			Description: "UV Python package manager",
			commands:    [][]string{{"uv", "cache", "dir"}},
			mounts:      []CacheMount{{Name: "uv", HostPath: "~/.cache/uv", ContainerPath: "/home/user/.cache/uv"}},
		},
	}
}

//

var (
	reCacheMountName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	reInvalid        = regexp.MustCompile(`[/@#:~]+`)
	reStripRemaining = regexp.MustCompile(`[^a-zA-Z0-9_.-]`)
	reCollapse       = regexp.MustCompile(`[-_.]{2,}`)
	reGitAt          = regexp.MustCompile(`^git@([^:]+):(.+)$`)
	reSSHGit         = regexp.MustCompile(`^ssh://git@([^/]+)/(.+)$`)
	reGitProto       = regexp.MustCompile(`^git://([^/]+)/(.+)$`)
)

// alwaysPaths are merged into every container's mount set automatically.
// Callers do not need to include these; Client methods add them internally.
var alwaysPaths = []AgentPaths{
	{HomePaths: []string{".agents"}},
	{XDGConfigPaths: []string{"md"}, ReadOnly: true},
}

// allAgentPaths returns paths with alwaysPaths prepended.
func allAgentPaths(paths []AgentPaths) []AgentPaths {
	result := make([]AgentPaths, 0, len(alwaysPaths)+len(paths))
	result = append(result, alwaysPaths...)
	result = append(result, paths...)
	return result
}

func agentPathCount(groups []AgentPaths) int {
	n := 0
	for _, group := range groups {
		n += len(group.HomePaths) + len(group.XDGConfigPaths) + len(group.LocalSharePaths) + len(group.LocalStatePaths)
	}
	return n
}

// agentContainerPaths returns the container-side mount target paths for all
// agent config mounts. These are the -v targets that must be pre-created with
// user ownership in the Docker image before docker run creates them as root.
func agentContainerPaths() []string {
	groups := allAgentPaths(slices.Collect(maps.Values(HarnessMounts)))
	paths := make([]string, 0, 1+agentPathCount(groups))
	paths = append(paths, "/home/user/src")
	for _, group := range groups {
		for _, p := range group.HomePaths {
			paths = append(paths, "/home/user/"+p)
		}
		for _, p := range group.XDGConfigPaths {
			paths = append(paths, "/home/user/.config/"+p)
		}
		for _, p := range group.LocalSharePaths {
			paths = append(paths, "/home/user/.local/share/"+p)
		}
		for _, p := range group.LocalStatePaths {
			paths = append(paths, "/home/user/.local/state/"+p)
		}
	}
	return paths
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// sanitizeDockerName sanitizes a string for use in a Docker container name.
//
// Docker container names must match [a-zA-Z0-9][a-zA-Z0-9_.-].
func sanitizeDockerName(name string) string {
	s := reInvalid.ReplaceAllString(name, "-")
	s = reStripRemaining.ReplaceAllString(s, "")
	s = reCollapse.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_.")
	if s == "" {
		return "unnamed"
	}
	return s
}

// containerName returns the container name for a repo and branch.
func containerName(repoName, branchName string) string {
	return "md-" + sanitizeDockerName(repoName) + "-" + sanitizeDockerName(branchName)
}
