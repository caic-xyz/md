// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// End-to-end container lifecycle smoke tests.

//go:build smoke

package md

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/caic-xyz/md/containers"
	"github.com/caic-xyz/md/internal/logtest"
)

func newSmokeClient(t *testing.T, rt string) *Client {
	tmp := t.TempDir()
	tmpHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(tmpHome, 0o700); err != nil {
		t.Fatalf("create home: %v", err)
	}
	cfgDir := filepath.Join(tmpHome, ".config", "containers")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("create containers config dir: %v", err)
	}
	graphRoot := filepath.Join(tmpHome, ".local", "share", "containers", "storage")
	runRoot := filepath.Join(tmp, "runroot")
	storageConf := "[storage]\n"
	storageConf += "driver = \"overlay\"\n"
	storageConf += "graphroot = \"" + filepath.ToSlash(graphRoot) + "\"\n"
	storageConf += "runroot = \"" + filepath.ToSlash(runRoot) + "\"\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "storage.conf"), []byte(storageConf), 0o600); err != nil {
		t.Fatalf("write storage.conf: %v", err)
	}

	logger := logtest.New(t)
	clientEnv := []string{
		"HOME=" + tmpHome,
		"GIT_SSH_COMMAND=ssh -F " + filepath.Join(tmpHome, ".ssh", "config"),
		"XDG_CONFIG_HOME=" + filepath.Join(tmpHome, ".config"),
		// Force the private store for rootful Podman too, and override any
		// storage configuration inherited from the developer's environment.
		"CONTAINERS_STORAGE_CONF=" + filepath.Join(cfgDir, "storage.conf"),
	}
	runtimes, err := containers.Discover(t.Context(), logger, containers.DiscoverOptions{Name: containers.RuntimeName(rt), Env: clientEnv})
	if err != nil {
		t.Fatal(err)
	}
	client, err := newClient(t.Context(), tmpHome, logger, runtimes[0], io.Discard)
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	client.env = clientEnv

	// Remove the private store before t.TempDir removal: under rootless Podman
	// its files belong to subordinate IDs the test process cannot delete. `podman system reset`
	// would also kill the user's rootless pause process and delete the libpod
	// tmp dir, which every concurrent smoke store shares, so the cleanup
	// removes only this store's containers and directories. Removing a large
	// store can take over two minutes on a loaded CI runner.
	if rt == "podman" {
		if err := checkSmokePodmanStore(t.Context(), client); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
			defer cancel()
			if err := checkSmokePodmanStore(ctx, client); err != nil {
				t.Error(err)
				return
			}
			if _, err := client.Runtime.Run(ctx, "", "rm", "--all", "--force", "--time", "0"); err != nil {
				t.Errorf("remove smoke containers: %v", errors.Join(err, ctx.Err()))
			}
			info, err := client.Runtime.Info(ctx)
			if err != nil {
				t.Errorf("remove private smoke store: %v", err)
				return
			}
			if !info.Rootless {
				return // The test process owns the store and t.TempDir removes it.
			}
			// The overlay driver keeps graphroot/overlay mounted in the rootless
			// mount namespace; unmount it there before removing the store.
			script := `umount "$1/overlay" 2>/dev/null; rm -rf "$1" "$2"`
			if _, err := client.Runtime.Run(ctx, "", "unshare", "sh", "-c", script, "sh", graphRoot, runRoot); err != nil {
				t.Errorf("remove private smoke store: %v", errors.Join(err, ctx.Err()))
			}
		})
	}
	// Fork commits a container; it reads only the writable layer when the
	// status reports "Native Overlay Diff" true, and walks the image otherwise.
	storageFormat := "{{.Driver}} {{json .DriverStatus}}"
	if rt == "podman" {
		storageFormat = "{{.Store.GraphDriverName}} {{json .Store.GraphStatus}}"
	}
	storage, err := client.Runtime.Run(t.Context(), "", "info", "--format", storageFormat)
	if err != nil {
		t.Fatalf("%s info: %v", rt, err)
	}
	t.Logf("%s storage: %s", rt, storage)
	return client
}

// newSmokeSiblingClient returns a second client over c's home and store, as a
// second md process on the same host would use. Each client serializes only its
// own builds and launches, so siblings build different images concurrently. The
// store cleanup stays with c.
func newSmokeSiblingClient(t *testing.T, c *Client) *Client {
	sibling, err := newClient(t.Context(), c.Home, logtest.New(t), c.Runtime, io.Discard)
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	sibling.env = c.env
	return sibling
}

// checkSmokePodmanStore refuses remote connections and inherited storage overrides
// before any image work and immediately before destructive store cleanup.
func checkSmokePodmanStore(ctx context.Context, c *Client) error {
	out, err := c.Runtime.Run(ctx, "", "info", "--format", "{{.Host.ServiceIsRemote}}\n{{.Store.GraphRoot}}")
	if err != nil {
		return fmt.Errorf("verify private Podman smoke store: %w", err)
	}
	want := "false\n" + filepath.ToSlash(filepath.Join(c.Home, ".local", "share", "containers", "storage"))
	if strings.TrimSpace(out) != want {
		return fmt.Errorf("smoke tests require local Podman with private storage: got %q, want %q", out, want)
	}
	return nil
}

func TestCheckSmokePodmanStore(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	store := filepath.ToSlash(filepath.Join(home, ".local", "share", "containers", "storage"))
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		c, err := newClient(t.Context(), home, logtest.New(t), testRuntime(t, exe, logtest.New(t), []string{
			fakeRuntimeEnv + "=1",
			fakeRuntimeInfoEnv + "=false\n" + store,
			fakeRuntimeLogEnv + "=" + filepath.Join(t.TempDir(), "runtime.log"),
		}), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if err := checkSmokePodmanStore(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct{ name, remote, graphRoot string }{
			{"remote", "true", ""},
			{"wrong_store", "false", "/var/lib/containers/storage"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				home := t.TempDir()
				graphRoot := tc.graphRoot
				if graphRoot == "" {
					graphRoot = filepath.ToSlash(filepath.Join(home, ".local", "share", "containers", "storage"))
				}
				c, err := newClient(t.Context(), home, logtest.New(t), testRuntime(t, exe, logtest.New(t), []string{
					fakeRuntimeEnv + "=1",
					fakeRuntimeInfoEnv + "=" + tc.remote + "\n" + graphRoot,
					fakeRuntimeLogEnv + "=" + filepath.Join(t.TempDir(), "runtime.log"),
				}), io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				if err := checkSmokePodmanStore(t.Context(), c); err == nil {
					t.Fatal("accepted Podman outside the private local store")
				}
			})
		}
	})
}

// hasImage checks whether a container image exists in the local store.
func hasImage(ctx context.Context, c *Client, name string) bool {
	_, err := c.Runtime.Run(ctx, "", "image", "inspect", "--format", "{{.Id}}", name)
	return err == nil
}

func removeSmokeContainerIfPresent(t testing.TB, ctx context.Context, c *Client, name string) {
	out, err := c.Runtime.Run(ctx, "", "ps", "-a", "--format", "{{.Names}}", "--filter", "name=^"+name+"$")
	if err != nil {
		t.Errorf("list container %s before cleanup: %v", name, err)
		return
	}
	if !slices.Contains(strings.Fields(out), name) {
		return
	}
	if err := c.Runtime.RemoveContainer(ctx, name); err != nil {
		t.Errorf("remove container %s: %v", name, err)
	}
}

func removeSmokeImageIfPresent(t testing.TB, ctx context.Context, c *Client, name string) {
	if !hasImage(ctx, c, name) {
		return
	}
	if _, err := c.Runtime.Run(ctx, "", "rmi", "-f", name); err != nil {
		t.Errorf("remove image %s: %v", name, err)
	}
}

// ensureImages ensures md-root-local and md-user-local exist. When they don't
// and -short is passed, pulls the remote default image and pins a local tag
// instead of building. Returns the base image to use.
func ensureImages(t *testing.T, ctx context.Context, c *Client) string {
	if hasImage(ctx, c, "md-root-local") && hasImage(ctx, c, "md-user-local") {
		t.Log("local images already present, skipping build")
		return "md-user-local"
	}
	if testing.Short() {
		remote := DefaultBaseImage + ":latest"
		t.Log("short mode: pulling remote image " + remote)
		if out, err := c.Runtime.Run(ctx, "", "pull", "--platform", PlatformDefault.Resolve().String(), remote); err != nil {
			t.Fatalf("pull smoke base: %v\n%s", err, out)
		}
		// Use a local tag throughout the run: a registry update must not rebuild
		// specialized images between subtests or in a separate CLI process.
		base := "md-smoke-base-" + c.Runtime.Name()
		if _, err := c.Runtime.Run(ctx, "", "tag", remote, base); err != nil {
			t.Fatalf("tag smoke base: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			// Podman's isolated store may already have been pruned.
			if hasImage(ctx, c, base) {
				if err := c.Runtime.UntagImage(ctx, base); err != nil {
					t.Errorf("untag smoke base: %v", err)
				}
			}
		})
		return base
	}
	t.Log("building local images (md-root-local → md-user-local) ...")
	if err := c.BuildImage(ctx, io.Discard, io.Discard, PlatformDefault); err != nil {
		t.Fatalf("BuildImage: %v", err)
	}
	t.Log("images built successfully")
	return "md-user-local"
}

// prebuildSpecializedImage builds the specialized image so that subsequent
// subtests can reuse it without racing on the build.
func prebuildSpecializedImage(t *testing.T, ctx context.Context, c *Client, baseImage string, caches []CacheMount) {
	opts := &WarmupOpts{BaseImage: baseImage, Quiet: true, Caches: caches}
	if _, err := c.Warmup(ctx, io.Discard, io.Discard, opts); err != nil {
		t.Fatalf("prebuild specialized image: %v", err)
	}
}

// launchSmokeContainer creates a Container with the given name suffix and
// calls Launch+Connect. Returns the live container (caller must Purge via
// t.Cleanup).
func launchSmokeContainer(t *testing.T, ctx context.Context, c *Client, baseImage, nameSuffix string, sudo bool, caches ...CacheMount) *Container {
	user, err := c.userIdentity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sudo && user.keepID {
		t.Skip("skipping: sudo is not supported with rootless podman")
	}
	ct, err := c.Container()
	if err != nil {
		t.Fatalf("Container: %v", err)
	}
	ct.Name = "md-smoke-" + nameSuffix

	removeSmokeContainerIfPresent(t, ctx, c, ct.Name)

	opts := &StartOpts{
		BaseImage: baseImage,
		Sudo:      sudo,
		Quiet:     true,
		Caches:    caches,
	}

	t.Logf("launching container %s ...", ct.Name)
	if err := ct.Launch(ctx, os.Stdout, os.Stderr, opts); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := ct.Purge(cleanupCtx, io.Discard, io.Discard); err != nil {
			t.Logf("cleanup %s: %v", ct.Name, err)
		}
	})

	if _, err := ct.Connect(ctx, io.Discard, io.Discard, opts); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	return ct
}

// smokeForeignBaseDockerfile builds the reference Debian-family base image used
// by the foreign_base subtests. It carries only what the md startup contract
// needs beyond sshd itself: git for post-SSH provisioning, curl with CA
// certificates for coding agent installation, libatomic for Node.js, and su for
// user setup. It deliberately has none of the md-specific packages (no Xvnc, no tailscaled,
// no DBus, no sudo) and no `user` account, so the specialized build provisions
// the account and startup tolerates the subsystems md did not request.
const smokeForeignBaseDockerfile = `FROM debian:stable-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl git libatomic1 openssh-server util-linux \
 && rm -rf /var/lib/apt/lists/*
`

// smokeForeignUserDockerfile adds a `user` account at UID/GID 1000 whose home
// mixes md-user's layout with a foreign base's: a tree, a Git repository and a
// read-only module cache shared with md-share as md-user's build shares them,
// next to a private file and the account's default dotfiles, which only the
// owner can write. The specialized build must move the account without
// re-owning the shared content.
const smokeForeignUserDockerfile = smokeForeignBaseDockerfile + `RUN groupadd --gid 65520 md-share && groupadd --gid 1000 user \
 && useradd --uid 1000 --gid 1000 -G md-share -m -s /bin/bash user
USER user
WORKDIR /home/user
RUN mkdir -p -m 0700 .ssh .config/tool \
 && mkdir -p .local/bin go/pkg/mod/example.com/m@v1 \
 && printf '#!/bin/sh\n' >.local/bin/shared && chmod 0755 .local/bin/shared \
 && printf 'secret\n' >.config/tool/token && chmod 0600 .config/tool/token \
 && printf 'module example.com/m\n' >go/pkg/mod/example.com/m@v1/go.mod \
 && git init -q repo && git -C repo -c user.name=md -c user.email=md@example.invalid commit -q --allow-empty -m init \
 && chgrp -R md-share .local go repo && chmod -R g=u .local go repo \
 && chmod -R a-w go/pkg/mod
USER root
`

// smokeMovedAccountCheck runs as root in /home/user of a specialized image
// whose account moved from 1000:1000 to 1001:1001. It prints the account and
// the owners of representative paths, then every entry that breaks the
// contract: world-writable, unsafe for sshd StrictModes, or unusable by the
// account as its owner could use it. It ends with writes the account must be
// able to make.
const smokeMovedAccountCheck = `set -e
id -u user; id -g user; id -G user
stat -c '%u:%g %n' .local/bin/shared .config/tool/token .profile repo repo/.git go/pkg/mod/example.com
find . -xdev ! -type l -perm -o=w -printf 'world-writable %p\n'
find . .ssh -maxdepth 0 \( ! -uid 1001 -o -perm /022 \) -printf 'unsafe for sshd %p\n'
find . -xdev ! -type l ! -uid 1001 \( \( ! -gid 65520 ! -gid 1001 \) -o \( -perm -u=r ! -perm -g=r \) -o \( -perm -u=w ! -perm -g=w \) -o \( -perm -u=x ! -perm -g=x \) \) -printf 'unusable %p\n'
su user -c 'git -C repo status --porcelain && touch .local/bin/shared && find go/pkg/mod -type d -exec chmod u+w {} + && rm -r go/pkg/mod'
`

// smokeForeignMetadataDockerfile adds an inherited ENTRYPOINT and a non-root
// USER, which md resets: the base image's USER would otherwise run the build's
// own layers and its ENTRYPOINT would run instead of the md entrypoint. Its
// `app` account deliberately differs from the account md maps to the host, so
// this fixture isolates metadata handling from the separate collision
// rejection, which uses the returned identity of `app`.
func smokeForeignMetadataDockerfile(uid, gid int) (string, userIdentity) {
	app := userIdentity{uid: 1001, gid: 1001}
	if app.uid == uid {
		app.uid++
	}
	if app.gid == gid {
		app.gid++
	}
	return fmt.Sprintf(smokeForeignBaseDockerfile+`RUN groupadd --gid %d app && useradd --uid %d --gid %d -m -s /bin/sh app
USER app
ENTRYPOINT ["/bin/false"]
CMD ["/bin/false"]
`, app.gid, app.uid, app.gid), app
}

// buildSmokeSpecializedDockerfile builds the specialized Dockerfile for base
// and user directly, bypassing md's identity policy, and returns the image ID
// or the build error with its output. The image never starts sshd, so the SSH
// files are placeholders.
func buildSmokeSpecializedDockerfile(t *testing.T, ctx context.Context, c *Client, base string, user userIdentity, dirs []string) (string, error) {
	dir := t.TempDir()
	if err := extractEmbeddedTreeTo("rsc/specialized", dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"authorized_keys", "ssh_host_ed25519_key", "ssh_host_ed25519_key.pub"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("build-only fixture\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	df := generateDockerfile(base, nil, dirs, user, "", "", "", "")
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(df), 0o600); err != nil {
		t.Fatal(err)
	}
	iidFile := filepath.Join(t.TempDir(), "iid")
	if out, err := c.Runtime.Run(ctx, dir, "build", "--iidfile", filepath.ToSlash(iidFile), "."); err != nil {
		return "", fmt.Errorf("%w\n%s", err, out)
	}
	id, err := os.ReadFile(iidFile) //nolint:gosec // iidFile is a test temp path.
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(id)), nil
}

// ensureSmokeFixture builds (or reuses) a fixture image from dockerfile. The tag
// carries a hash of the Dockerfile so editing the fixture rebuilds it instead of
// silently reusing a stale image. These builds are small enough to also run with
// -short, which only skips the multi-gigabyte md-root/md-user builds.
func ensureSmokeFixture(t *testing.T, ctx context.Context, c *Client, name, dockerfile string) string {
	sum := sha256.Sum256([]byte(dockerfile))
	image := fmt.Sprintf("md-smoke-%s-%x", name, sum[:4])
	if hasImage(ctx, c, image) {
		t.Log("reusing fixture image " + image)
		return image
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		t.Fatalf("writing %s Dockerfile: %v", name, err)
	}
	t.Log("building fixture image " + image + " ...")
	if out, err := c.Runtime.Run(ctx, dir, "build", "-t", image, "."); err != nil {
		t.Fatalf("building fixture image %s: %v\n%s", name, err, out)
	}
	return image
}

// newSmokeContainer creates a named container without launching it, removing a
// leftover container with the same name and registering cleanup.
func newSmokeContainer(t *testing.T, ctx context.Context, c *Client, name string) *Container {
	ct, err := c.Container()
	if err != nil {
		t.Fatalf("Container: %v", err)
	}
	ct.Name = name
	removeSmokeContainerIfPresent(t, ctx, c, name)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := ct.Purge(cleanupCtx, io.Discard, io.Discard); err != nil {
			t.Logf("cleanup %s: %v", name, err)
		}
	})
	return ct
}

// smokeContainerUser returns the UID/GID the md account has inside a container
// for this host and runtime: the host identity, which the specialized build
// moved the account to, or the fixed contract identity for a root host, Docker
// Desktop, and rootless Podman, which maps the host user onto it.
func smokeContainerUser(t *testing.T, c *Client) (uid, gid int) {
	user, err := c.userIdentity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return user.uid, user.gid
}

// waitForSmokeContainerExit waits for a container to stop and returns its exit
// code and combined logs. start.sh answers a missing capability by exiting
// nonzero with the capability and the requesting option on stderr, and md would
// otherwise wait out its two-minute SSH timeout for a container that is already
// gone.
func waitForSmokeContainerExit(t *testing.T, ctx context.Context, c *Client, name string) (code int, logs string) {
	deadline := time.Now().Add(2 * time.Minute)
	for {
		out, err := c.Runtime.Run(ctx, "", "inspect", "--format", "{{.State.Running}}", name)
		if err != nil {
			t.Fatalf("inspect %s: %v", name, err)
		}
		if strings.TrimSpace(out) == "false" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("container %s is still running", name)
		}
		time.Sleep(100 * time.Millisecond) //nolint:idiomcheck // Smoke test polls an external container runtime until the container exits.
	}
	out, err := c.Runtime.Run(ctx, "", "inspect", "--format", "{{.State.ExitCode}}", name)
	if err != nil {
		t.Fatalf("inspect exit code of %s: %v", name, err)
	}
	code, err = strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		t.Fatalf("parsing exit code %q of %s: %v", out, name, err)
	}
	// Both streams are needed: start.sh logs to stdout and writes capability
	// errors to stderr.
	var b strings.Builder
	if err := c.Runtime.RunOut(ctx, "", &b, &b, "logs", name); err != nil {
		t.Fatalf("logs of %s: %v", name, err)
	}
	return code, b.String()
}

func launchSmokeRepoContainer(t *testing.T, ctx context.Context, c *Client, baseImage string, caches []CacheMount, repo *Repo) *Container {
	ct, err := c.Container(*repo)
	if err != nil {
		t.Fatalf("Container: %v", err)
	}

	removeSmokeContainerIfPresent(t, ctx, c, ct.Name)

	opts := &StartOpts{
		BaseImage: baseImage,
		Quiet:     true,
		Caches:    caches,
	}

	t.Logf("launching repo container %s ...", ct.Name)
	var stdout, stderr strings.Builder
	if err := ct.Launch(ctx, &stdout, &stderr, opts); err != nil {
		t.Fatalf("Launch: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}

	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := ct.Purge(cleanupCtx, io.Discard, io.Discard); err != nil {
			t.Logf("cleanup %s: %v", ct.Name, err)
		}
	})

	if _, err := ct.Connect(ctx, &stdout, &stderr, opts); err != nil {
		t.Fatalf("Connect: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	return ct
}

func createSmokeGitRepo(t *testing.T) string {
	return createSmokeGitRepoWithRemote(t, "origin", "main", "main", false)
}

func createSmokeGitRepoWithRemote(t *testing.T, remoteName, defaultBranch, workBranch string, unpushedWorkCommit bool) string {
	ctx := t.Context()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "smoke-repo")
	remote := filepath.Join(tmp, remoteName+".git")

	runSmokeGit(t, ctx, "", "init", "-q", "--bare", remote)
	runSmokeGit(t, ctx, "", "init", "-q", "--initial-branch="+defaultBranch, repo)
	runSmokeGit(t, ctx, repo, "config", "user.name", "Smoke Test")
	runSmokeGit(t, ctx, repo, "config", "user.email", "smoke@example.invalid")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("initial\n"), 0o600); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	runSmokeGit(t, ctx, repo, "add", ".")
	runSmokeGit(t, ctx, repo, "commit", "-q", "-m", "initial")
	runSmokeGit(t, ctx, repo, "remote", "add", remoteName, remote)
	runSmokeGit(t, ctx, repo, "push", "-q", "-u", remoteName, defaultBranch)
	runSmokeGit(t, ctx, remote, "symbolic-ref", "HEAD", "refs/heads/"+defaultBranch)
	runSmokeGit(t, ctx, repo, "remote", "set-head", remoteName, "-a")
	if workBranch != defaultBranch {
		runSmokeGit(t, ctx, repo, "checkout", "-q", "-b", workBranch)
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("remote "+workBranch+"\n"), 0o600); err != nil {
			t.Fatalf("write work branch README.md: %v", err)
		}
		runSmokeGit(t, ctx, repo, "commit", "-q", "-am", "remote "+workBranch)
		runSmokeGit(t, ctx, repo, "push", "-q", "-u", remoteName, workBranch)
	}
	if unpushedWorkCommit {
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("local "+workBranch+"\n"), 0o600); err != nil {
			t.Fatalf("write unpushed README.md: %v", err)
		}
		runSmokeGit(t, ctx, repo, "commit", "-q", "-am", "local "+workBranch)
	}
	return repo
}

func runSmokeGit(t *testing.T, ctx context.Context, wd string, args ...string) string {
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // args are test-controlled.
	cmd.Dir = wd
	cmd.Env = append(os.Environ(), "LANG=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func runSmokeMD(t *testing.T, binary string, c *Client, args ...string) string {
	cliArgs := append([]string{"--runtime", c.Runtime.Name()}, args...)
	cmd := exec.CommandContext(t.Context(), binary, cliArgs...) //nolint:gosec // binary and args are test-controlled.
	overrides := append([]string(nil), c.env...)
	overrides = append(overrides, "LANG=C")
	cmd.Env = containers.EnvWithOverrides(os.Environ(), overrides)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("md %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

func runSmokeContainerGit(t *testing.T, ct *Container, repoPath string, args ...string) string {
	gitArgs := append([]string{"git", "-C", repoPath}, args...)
	out, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, shellQuoteArgs(gitArgs)))
	if err != nil {
		t.Fatalf("container git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(out)
}

func assertSmokeContainerGitRef(t *testing.T, ct *Container, repoPath, ref, want string) {
	got := runSmokeContainerGit(t, ct, repoPath, "rev-parse", "--verify", ref)
	if got != want {
		t.Fatalf("container %s = %q, want %q", ref, got, want)
	}
}

func assertSmokeContainerGitRefMissing(t *testing.T, ct *Container, repoPath, ref string) {
	gitArgs := []string{"git", "-C", repoPath, "rev-parse", "--verify", ref}
	out, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, shellQuoteArgs(gitArgs)))
	if err == nil {
		t.Fatalf("container %s exists unexpectedly at %q", ref, strings.TrimSpace(out))
	}
}

func assertSmokeContainerNoDiff(t *testing.T, ct *Container, target RepoTarget) {
	var stdout, stderr strings.Builder
	err := ct.Diff(t.Context(), &stdout, &stderr, target, &DiffOpts{Args: []string{"--exit-code"}})
	if err != nil {
		t.Fatalf("container diff since synchronization is not empty: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("container diff since synchronization produced output:\n%s", stdout.String())
	}
}

// TestSmoke verifies end-to-end: build images, start containers, confirm sudo
// and nested podman where supported, pull from registries, and exercise the
// container lifecycle. Runs under each available container runtime.
func TestSmoke(t *testing.T) {
	t.Parallel()
	binary := filepath.Join(t.TempDir(), "md")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./cmd/md").CombinedOutput(); err != nil { //nolint:gosec // binary is a test temp path.
		t.Fatalf("build smoke CLI: %v\n%s", err, out)
	}
	for _, rt := range []string{"docker", "podman"} {
		t.Run(rt, func(t *testing.T) {
			if _, err := exec.LookPath(rt); err != nil {
				t.Skipf("skipping: %s not in PATH", rt)
			}
			t.Parallel()

			// md_user and foreign_base share no image, so they run concurrently,
			// each with its own client and, on Podman, its own private store.
			// foreign_base therefore never sees md-user content and needs no prune.
			t.Run("md_user", func(t *testing.T) {
				t.Parallel()
				client := newSmokeClient(t, rt)

				info, err := client.Runtime.Info(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				rootlessRuntime := info.Rootless

				// Rootless Podman adds --userns=keep-id, which puts the inner
				// container in a user namespace. Nested newuidmap then fails
				// with EPERM — user namespace stacking is not supported.
				// Rootful Docker and rootful Podman do not have this limitation.
				// Error: "newuidmap: write to uid_map failed: Operation not permitted"
				nestedOK := !rootlessRuntime

				// Fetch md-user upfront so all subtests can reuse it.
				baseImage := ensureImages(t, t.Context(), client)

				// Share one cache-bearing specialized image across API and CLI tests.
				// Distinct images reuse the agent layer, but rootless Podman prepares
				// an expensive ID mapping for each one.
				smokeCacheSource := filepath.Join(t.TempDir(), "smoke-cache")
				if err := os.Mkdir(smokeCacheSource, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(smokeCacheSource, "hello.txt"), []byte("cache-works"), 0o600); err != nil {
					t.Fatal(err)
				}
				sharedCaches := []CacheMount{{
					Name:          "smoke-cache",
					HostPath:      smokeCacheSource,
					ContainerPath: "/home/user/.cache/smoke",
				}}

				// Pre-build the specialized image once so subtests reuse it.
				prebuildSpecializedImage(t, t.Context(), client, baseImage, sharedCaches)

				// Serialized group: these subtests share the same
				// specialized image, so running them sequentially avoids
				// redundant image-build checks.
				t.Run("serialized", func(t *testing.T) {
					t.Run("launch", func(t *testing.T) {
						ct := launchSmokeContainer(t, t.Context(), client, baseImage, rt+"-launch", false, sharedCaches...)

						// Startup must not copy the image's home into the
						// container: on overlay storage every re-owned file
						// lands whole in the writable layer.
						t.Run("writable_layer", func(t *testing.T) {
							size, err := client.Runtime.DiskUsage(t.Context(), ct.Name)
							if err != nil {
								t.Fatalf("measure writable layer: %v", err)
							}
							t.Logf("writable layer after startup: %d bytes", size)
							const limit = 100 << 20
							if size > limit {
								t.Fatalf("writable layer after startup is %d bytes, want at most %d", size, limit)
							}
						})

						t.Run("sudo", func(t *testing.T) {
							ct := launchSmokeContainer(t, t.Context(), client, baseImage, rt+"-sudo", true, sharedCaches...)
							out, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, "echo '"+ct.sudoPassword+"' | sudo -S whoami"))
							if err != nil {
								t.Fatalf("sudo whoami: %v", err)
							}
							if got := strings.TrimSpace(out); got != "root" {
								t.Fatalf("sudo whoami expected 'root', got %q", got)
							}
							t.Log("sudo works inside the container")

							t.Run("fork_removes_sudo", func(t *testing.T) {
								cleanupImage := "md-fork-" + ct.Name
								t.Cleanup(func() {
									cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
									defer cancel()
									removeSmokeImageIfPresent(t, cleanupCtx, client, cleanupImage)
								})

								var forkStdout, forkStderr strings.Builder
								forkRepos := make([]ForkRepo, len(ct.Repos))
								for i, r := range ct.Repos {
									forkRepos[i] = ForkRepo{GitRoot: r.GitRoot, SourceBranches: r.Branches, DestPrimary: r.Branches[0] + "-0"}
								}
								fork, err := ct.Fork(t.Context(), &forkStdout, &forkStderr, &ForkOpts{
									Repos:   forkRepos,
									Quiet:   true,
									Sudo:    false,
									MaxCPUs: DefaultMaxCPUs,
								})
								if err != nil {
									t.Fatalf("Fork without sudo: %v\nstdout:\n%s\nstderr:\n%s", err, forkStdout.String(), forkStderr.String())
								}
								t.Cleanup(func() {
									cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
									defer cancel()
									if err := fork.Purge(cleanupCtx, io.Discard, io.Discard); err != nil {
										t.Logf("cleanup %s: %v", fork.Name, err)
									}
								})

								if fork.Sudo {
									t.Fatal("fork reports sudo enabled, want disabled")
								}
								verifyCmd := "if id -nG | tr ' ' '\\n' | grep -qx sudo; then echo user-still-in-sudo-group; exit 1; fi" +
									"; if sudo -n true >/tmp/md-sudo-check 2>&1; then echo sudo-still-works; exit 1; fi" +
									"; cat /tmp/md-sudo-check"
								out, err = fork.runCmd(t.Context(), "", fork.SSHCommand(nil, verifyCmd))
								if err != nil {
									t.Fatalf("verify sudo removed: %v\n%s", err, out)
								}
							})
						})

						t.Run("file_io", func(t *testing.T) {
							if _, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, "echo hello > /tmp/smoke-test && cat /tmp/smoke-test")); err != nil {
								t.Fatalf("file I/O: %v", err)
							}
						})

						t.Run("timezone", func(t *testing.T) {
							// The host /etc/localtime mount must not follow a symlink and
							// clobber /usr/share/zoneinfo/Etc/UTC.
							out, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, "TZ=UTC date +%z"))
							if err != nil {
								t.Fatalf("TZ=UTC date: %v", err)
							}
							if out != "+0000" {
								t.Fatalf("TZ=UTC date +%%z = %q, want +0000", out)
							}
						})

						t.Run("list", func(t *testing.T) {
							list, err := client.List(t.Context())
							if err != nil {
								t.Fatalf("List: %v", err)
							}
							var found *Container
							for _, c := range list {
								if c.Name == ct.Name {
									found = c
									break
								}
							}
							if found == nil {
								t.Fatalf("container %s not found in list output", ct.Name)
							}
							if found.SSHPort <= 0 {
								t.Errorf("SSHPort is %d, expected positive", found.SSHPort)
							} else {
								t.Logf("SSHPort=%d", found.SSHPort)
							}
							if found.VNCPort > 0 {
								t.Logf("VNCPort=%d", found.VNCPort)
							}
							if found.Sudo != ct.Sudo {
								t.Errorf("Sudo = %v, want %v", found.Sudo, ct.Sudo)
							}
							t.Logf("Sudo=%v", found.Sudo)
						})
					})

					t.Run("mounts", func(t *testing.T) {
						// Bind-mount two host directories: one writable, one
						// read-only. This guards the runtime -v mount contract,
						// which is distinct from cache injection (caches are
						// COPYed into the image at build time, not mounted). The
						// unprivileged "user" account must read and write a
						// writable mount while the host keeps ownership of the
						// files, and a read-only mount must be readable but reject
						// writes. Under rootless podman this depends on
						// --userns=keep-id mapping the host user to "user".
						//
						// The mount directories are left host-user-owned at 0700,
						// mirroring how AgentMounts exposes the host's real config
						// dirs (e.g. ~/.claude), so the test exercises the actual
						// invariant rather than a permissive world-writable dir.
						hostRW := t.TempDir()
						hostRO := t.TempDir()
						if err := os.WriteFile(filepath.Join(hostRW, "seed.txt"), []byte("rw-seed\n"), 0o600); err != nil {
							t.Fatalf("seed writable mount: %v", err)
						}
						if err := os.WriteFile(filepath.Join(hostRO, "seed.txt"), []byte("ro-seed\n"), 0o600); err != nil {
							t.Fatalf("seed read-only mount: %v", err)
						}

						ct, err := client.Container()
						if err != nil {
							t.Fatalf("Container: %v", err)
						}
						ct.Name = "md-smoke-" + rt + "-mounts"
						removeSmokeContainerIfPresent(t, t.Context(), client, ct.Name)
						opts := &StartOpts{
							BaseImage: baseImage,
							Quiet:     true,
							Caches:    sharedCaches,
							Mounts: []Mount{
								{HostPath: hostRW, ContainerPath: "/home/user/mnt-rw"},
								{HostPath: hostRO, ContainerPath: "/home/user/mnt-ro", ReadOnly: true},
							},
						}
						if err := ct.Launch(t.Context(), os.Stdout, os.Stderr, opts); err != nil {
							t.Fatalf("Launch: %v", err)
						}
						t.Cleanup(func() {
							cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
							defer cancel()
							if err := ct.Purge(cleanupCtx, io.Discard, io.Discard); err != nil {
								t.Logf("cleanup %s: %v", ct.Name, err)
							}
						})
						if _, err := ct.Connect(t.Context(), io.Discard, io.Discard, opts); err != nil {
							t.Fatalf("Connect: %v", err)
						}

						t.Run("writable", func(t *testing.T) {
							// Read the host-seeded file and write a new one, all as
							// the unprivileged "user" account.
							writeCmd := `test "$(id -un)" = user || { echo "unexpected user: $(id -un)"; exit 1; }`
							if rootlessRuntime {
								writeCmd += ` && test "$(id -u)" = 1000 || { echo "unexpected uid: $(id -u)"; exit 1; }`
							}
							writeCmd += ` && cat /home/user/mnt-rw/seed.txt` +
								` && printf 'from-container\n' > /home/user/mnt-rw/written.txt`
							out, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, writeCmd))
							if err != nil {
								t.Fatalf("read+write writable mount: %v\n%s", err, out)
							}
							if !strings.Contains(out, "rw-seed") {
								t.Fatalf("writable mount read = %q, want to contain %q", out, "rw-seed")
							}
							// The container's write must be visible back on the
							// host with the expected content.
							data, err := os.ReadFile(filepath.Join(hostRW, "written.txt")) //nolint:gosec // hostRW is a test temp dir.
							if err != nil {
								t.Fatalf("read container-written file on host: %v", err)
							}
							if strings.TrimSpace(string(data)) != "from-container" {
								t.Fatalf("host content = %q, want %q", strings.TrimSpace(string(data)), "from-container")
							}
							// The host user must retain ownership: it can still
							// overwrite the file the container created. A mount mode
							// that chowned the tree to a subuid (e.g. dropping
							// keep-id in favor of ":U") would make this fail with
							// EACCES.
							if err := os.WriteFile(filepath.Join(hostRW, "written.txt"), []byte("from-host\n"), 0o600); err != nil {
								t.Fatalf("host cannot overwrite container-created file (mount lost host ownership): %v", err)
							}
						})

						t.Run("readonly", func(t *testing.T) {
							out, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, "cat /home/user/mnt-ro/seed.txt"))
							if err != nil {
								t.Fatalf("read read-only mount: %v\n%s", err, out)
							}
							if !strings.Contains(out, "ro-seed") {
								t.Fatalf("read-only mount read = %q, want to contain %q", out, "ro-seed")
							}
							// A write must be rejected by the read-only mount and
							// must not leak to the host.
							if _, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, "printf x > /home/user/mnt-ro/blocked.txt")); err == nil {
								t.Fatal("write to read-only mount succeeded, want failure")
							}
							if _, err := os.Stat(filepath.Join(hostRO, "blocked.txt")); !os.IsNotExist(err) {
								t.Fatalf("read-only mount leaked a write to the host: err=%v", err)
							}
						})
					})

					t.Run("nested", func(t *testing.T) {
						if !nestedOK {
							t.Skip("skipping: nested newuidmap fails with rootless podman (user namespace stacking)")
						}
						ct := launchSmokeContainer(t, t.Context(), client, baseImage, rt+"-nested", true, sharedCaches...)

						t.Run("version", func(t *testing.T) {
							out, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, "podman version --format '{{.Version}}'"))
							if err != nil {
								t.Fatalf("podman version: %v", err)
							}
							if out == "" {
								t.Fatal("podman returned empty version")
							} else {
								t.Logf("nested podman version: %s", out)
							}
						})

						t.Run("info", func(t *testing.T) {
							out, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, "podman info --format '{{.Host.RemoteSocket.Path}}'"))
							if err != nil {
								t.Fatalf("podman info: %v", err)
							}
							t.Logf("nested podman socket: %s", out)
						})

						t.Run("run_alpine", func(t *testing.T) {
							subCtx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
							t.Cleanup(cancel)
							out, err := ct.runCmd(subCtx, "", ct.SSHCommand(nil, "podman run --rm docker.io/alpine:latest echo hello-from-nested-podman"))
							if err != nil {
								t.Fatalf("podman run alpine: %v", err)
							}
							if out != "hello-from-nested-podman" {
								t.Fatalf("expected 'hello-from-nested-podman', got %q", out)
							}
							t.Logf("nested podman run: %s", out)
						})

						t.Run("run_alpine_id", func(t *testing.T) {
							subCtx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
							t.Cleanup(cancel)
							out, err := ct.runCmd(subCtx, "", ct.SSHCommand(nil, "podman run --rm docker.io/alpine:latest id -u"))
							if err != nil {
								t.Fatalf("podman run id: %v", err)
							}
							got := strings.TrimSpace(out)
							if got != "0" {
								t.Logf("nested container UID: %s (may be 0 via user namespace)", got)
							}
						})

						t.Run("pull_busybox", func(t *testing.T) {
							subCtx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
							t.Cleanup(cancel)
							out, err := ct.runCmd(subCtx, "", ct.SSHCommand(nil, "podman pull docker.io/busybox:latest"))
							if err != nil {
								t.Fatalf("podman pull busybox: %v", err)
							}
							t.Logf("pull output: %s", out)
						})

						t.Run("run_busybox", func(t *testing.T) {
							subCtx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
							t.Cleanup(cancel)
							out, err := ct.runCmd(subCtx, "", ct.SSHCommand(nil, "podman run --rm docker.io/busybox:latest echo ok"))
							if err != nil {
								t.Fatalf("podman run busybox: %v", err)
							}
							if out != "ok" {
								t.Fatalf("expected 'ok', got %q", out)
							}
						})
					})

					t.Run("lifecycle", func(t *testing.T) {
						ct := launchSmokeContainer(t, t.Context(), client, baseImage, rt+"-lifecycle", false, sharedCaches...)

						// Verify Status returns "running" after launch.
						if s := ct.Status(t.Context()); s != "running" {
							t.Fatalf("Status after launch: expected 'running', got %q", s)
						}

						if _, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, "echo persisted > /tmp/smoke-test")); err != nil {
							t.Fatalf("write file: %v", err)
						}

						t.Log("stopping container ...")
						if err := ct.Stop(t.Context()); err != nil {
							t.Fatalf("Stop: %v", err)
						}

						// Verify Status returns "exited" after stop.
						if s := ct.Status(t.Context()); s != "exited" {
							t.Fatalf("Status after stop: expected 'exited', got %q", s)
						}

						t.Log("reviving container (like md start on stopped container) ...")
						if err := ct.Revive(t.Context(), io.Discard, io.Discard, &ReviveOpts{}); err != nil {
							t.Fatalf("Revive: %v", err)
						}

						// Verify Status returns "running" after revive.
						if s := ct.Status(t.Context()); s != "running" {
							t.Fatalf("Status after revive: expected 'running', got %q", s)
						}

						// Verify SSH works and container state is preserved.
						out, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, "cat /tmp/smoke-test"))
						if err != nil {
							t.Fatalf("read file after revive: %v", err)
						}
						if got := strings.TrimSpace(out); got != "persisted" {
							t.Fatalf("expected 'persisted', got %q", got)
						}
					})
				})

				t.Run("repo_workflow", func(t *testing.T) {
					repo := createSmokeGitRepo(t)
					cp := "/home/user/src/smoke-" + rt + "-repo"
					ct := launchSmokeRepoContainer(t, t.Context(), client, baseImage, sharedCaches, &Repo{
						GitRoot:       repo,
						Branches:      []string{"main"},
						ContainerPath: cp,
					})

					t.Run("origin_refs", func(t *testing.T) {
						mainCommit := runSmokeGit(t, t.Context(), repo, "rev-parse", "refs/remotes/origin/main")
						assertSmokeContainerGitRef(t, ct, cp, "refs/remotes/origin/main", mainCommit)
						assertSmokeContainerGitRefMissing(t, ct, cp, containerIncomingRefPrefix+"main")
						assertSmokeContainerGitRefMissing(t, ct, cp, "refs/remotes/host/main")
						assertSmokeContainerGitRefMissing(t, ct, cp, "base")
						assertSmokeContainerGitRefMissing(t, ct, cp, "refs/remotes/origin/HEAD")
						assertSmokeContainerGitRefMissing(t, ct, cp, "refs/remotes/host/HEAD")
					})

					t.Run("push_pull", func(t *testing.T) {
						if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("local-push\n"), 0o600); err != nil {
							t.Fatalf("write local README.md: %v", err)
						}
						runSmokeGit(t, t.Context(), repo, "commit", "-q", "-am", "local push")

						backupBranch, err := ct.Push(t.Context(), io.Discard, io.Discard, RepoTarget{})
						if err != nil {
							t.Fatalf("Push: %v", err)
						}
						if backupBranch != "" {
							t.Fatalf("backup branch = %q, want none for fast-forward", backupBranch)
						}
						out, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, "cat "+shellQuote(cp+"/README.md")))
						if err != nil {
							t.Fatalf("read pushed README.md: %v", err)
						}
						if got := strings.TrimSpace(out); got != "local-push" {
							t.Fatalf("container README.md = %q, want local-push", got)
						}
						assertSmokeContainerNoDiff(t, ct, RepoTarget{})

						if _, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, "printf 'container-pull\n' > "+shellQuote(cp+"/README.md"))); err != nil {
							t.Fatalf("write container README.md: %v", err)
						}
						if err := ct.Pull(t.Context(), io.Discard, io.Discard, RepoTarget{}, nil); err != nil {
							t.Fatalf("Pull: %v", err)
						}
						data, err := os.ReadFile(filepath.Join(repo, "README.md")) //nolint:gosec // repo is a test temp dir.
						if err != nil {
							t.Fatalf("read local README.md: %v", err)
						}
						if got := strings.TrimSpace(string(data)); got != "container-pull" {
							t.Fatalf("local README.md = %q, want container-pull", got)
						}
						if got := runSmokeGit(t, t.Context(), repo, "status", "--short"); got != "" {
							t.Fatalf("local repo is dirty after Pull:\n%s", got)
						}
						assertSmokeContainerNoDiff(t, ct, RepoTarget{})
					})

					t.Run("fork", func(t *testing.T) {
						staleForkName := containerName(sanitizeDockerName(filepath.Base(cp)), "main-0")
						removeSmokeContainerIfPresent(t, t.Context(), client, staleForkName)
						removeSmokeImageIfPresent(t, t.Context(), client, "md-fork-"+ct.Name)
						t.Cleanup(func() {
							cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
							defer cancel()
							removeSmokeImageIfPresent(t, cleanupCtx, client, "md-fork-"+ct.Name)
						})

						if _, err := client.Runtime.Run(t.Context(), "", "exec", "--user", "0:0", ct.Name, "touch", "/tmp/fork-root-owned"); err != nil {
							t.Fatalf("prepare root-owned symlink target: %v", err)
						}
						prepareForkCmd := "printf snapshot > /tmp/fork-marker" +
							" && mkdir /home/user/fork-links" +
							" && printf target > /home/user/fork-links/target" +
							" && ln -s target /home/user/fork-links/valid" +
							" && ln -s missing /home/user/fork-links/dangling" +
							" && ln -s /tmp/fork-root-owned /home/user/fork-links/external" +
							" && cd " + shellQuote(cp) +
							" && printf 'fork-committed\n' > fork-committed.txt" +
							" && git add fork-committed.txt" +
							" && git commit -q -m 'fork committed'" +
							" && printf 'fork-uncommitted\n' > README.md"
						if _, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, prepareForkCmd)); err != nil {
							t.Fatalf("prepare source for Fork: %v", err)
						}

						if err := ct.Stop(t.Context()); err != nil {
							t.Fatalf("stop source before Fork: %v", err)
						}
						if got := ct.Status(t.Context()); got != "exited" {
							t.Fatalf("source state after Stop = %q, want exited", got)
						}
						sourceStartedAt, err := client.Runtime.Run(t.Context(), "", "inspect", "--format", "{{.State.StartedAt}}", ct.Name)
						if err != nil {
							t.Fatalf("inspect source start time: %v", err)
						}

						var forkStdout, forkStderr strings.Builder
						mounts, err := ct.AgentMounts(slices.Collect(maps.Values(HarnessMounts))...)
						if err != nil {
							t.Fatalf("AgentMounts: %v", err)
						}
						// Add a brand-new repo (not in the source container) at an explicit
						// container path to exercise ForkRepo.ContainerPath.
						extraRepo := createSmokeGitRepo(t)
						extraMountedPath := "/home/user/src/smoke-" + rt + "-fork-extra"
						fork, err := ct.Fork(t.Context(), &forkStdout, &forkStderr, &ForkOpts{
							Repos: []ForkRepo{
								{GitRoot: repo, SourceBranches: ct.Repos[0].Branches, DestPrimary: "main-0"},
								{GitRoot: extraRepo, SourceBranches: []string{"main"}, ContainerPath: extraMountedPath, DestPrimary: "extra-0"},
							},
							Quiet:   true,
							Mounts:  mounts,
							MaxCPUs: DefaultMaxCPUs,
						})
						if err != nil {
							state, stateErr := client.Runtime.Run(t.Context(), "", "inspect", "--format", "{{json .State}}", staleForkName)
							if stateErr != nil {
								state = fmt.Sprintf("inspect state failed: %v", stateErr)
							}
							logs, logsErr := client.Runtime.Run(t.Context(), "", "logs", staleForkName)
							if logsErr != nil {
								logs = fmt.Sprintf("logs failed: %v", logsErr)
							}
							sshDiag, sshDiagErr := client.Runtime.Run(t.Context(), "", "exec", staleForkName, "bash", "-lc", strings.Join([]string{
								"stat -c '%U:%G %a %n' /home/user /home/user/.ssh /home/user/.ssh/authorized_keys /etc/ssh/ssh_host_ed25519_key 2>&1",
								"pgrep -a sshd 2>&1 || true",
								"tail -120 /var/log/auth.log 2>&1 || true",
								"/usr/sbin/sshd -T 2>&1 | head -80 || true",
							}, "; "))
							if sshDiagErr != nil {
								sshDiag = fmt.Sprintf("ssh diagnostics failed: %v", sshDiagErr)
							}
							t.Fatalf("Fork: %v\nstdout:\n%s\nstderr:\n%s\nstate:\n%s\nlogs:\n%s\nssh diagnostics:\n%s", err, forkStdout.String(), forkStderr.String(), state, logs, sshDiag)
						}
						t.Cleanup(func() {
							cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
							defer cancel()
							if err := fork.Purge(cleanupCtx, io.Discard, io.Discard); err != nil {
								t.Logf("cleanup %s: %v", fork.Name, err)
							}
						})

						if _, err := client.Runtime.Run(t.Context(), "", "image", "inspect", "md-fork-"+ct.Name); err == nil {
							t.Fatalf("temporary fork snapshot tag md-fork-%s still exists", ct.Name)
						}
						links, err := fork.runCmd(t.Context(), "", fork.SSHCommand(nil, "stat -c '%U:%G' /home/user/fork-links/{target,valid,dangling,external} /tmp/fork-root-owned && readlink /home/user/fork-links/{valid,dangling,external}"))
						if err != nil {
							t.Fatalf("inspect fork symlinks: %v", err)
						}
						if want := strings.Repeat("user:user\n", 4) + "root:root\ntarget\nmissing\n/tmp/fork-root-owned"; links != want {
							t.Fatalf("fork symlink ownership and targets = %q, want %q", links, want)
						}

						if got := ct.Status(t.Context()); got != "exited" {
							t.Fatalf("source state after Fork = %q, want exited", got)
						}
						if got, err := client.Runtime.Run(t.Context(), "", "inspect", "--format", "{{.State.StartedAt}}", ct.Name); err != nil {
							t.Fatalf("inspect source start time after Fork: %v", err)
						} else if got != sourceStartedAt {
							t.Fatalf("source start time changed from %q to %q", sourceStartedAt, got)
						}

						if len(fork.Repos) != 2 {
							t.Fatalf("fork repos = %d, want 2", len(fork.Repos))
						}
						if fork.Repos[0].Branches[0] != "main-0" {
							t.Fatalf("fork branch = %q, want main-0", fork.Repos[0].Branches[0])
						}
						if fork.Repos[1].ContainerPath != extraMountedPath {
							t.Fatalf("fork extra repo path = %q, want %q", fork.Repos[1].ContainerPath, extraMountedPath)
						}
						if got := runSmokeGit(t, t.Context(), repo, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "main-0@{upstream}"); got != "origin/main" {
							t.Fatalf("host fork upstream = %q, want origin/main", got)
						}
						out, err := fork.runCmd(t.Context(), "", fork.SSHCommand(nil, "cat /tmp/fork-marker && printf '\n' && git -C "+shellQuote(cp)+" branch --show-current && git -C "+shellQuote(cp)+" rev-parse --abbrev-ref --symbolic-full-name '@{upstream}' && cat "+shellQuote(cp+"/fork-committed.txt")+" && cat "+shellQuote(cp+"/README.md")+" && git -C "+shellQuote(cp)+" diff --name-only "+shellQuote(containerSyncRefPrefix+"main-0")))
						if err != nil {
							t.Fatalf("inspect fork: %v", err)
						}
						for _, want := range []string{"snapshot", "main-0", "origin/main", "fork-committed", "fork-uncommitted", "README.md"} {
							if !strings.Contains(out, want) {
								t.Fatalf("fork output missing %q:\n%s", want, out)
							}
						}
						// The extra repo was initialized at its explicit ContainerPath, on its
						// own branch, with the pushed content.
						extraOut, err := fork.runCmd(t.Context(), "", fork.SSHCommand(nil, "git -C "+shellQuote(extraMountedPath)+" branch --show-current && cat "+shellQuote(extraMountedPath+"/README.md")))
						if err != nil {
							t.Fatalf("inspect fork extra repo at %s: %v", extraMountedPath, err)
						}
						for _, want := range []string{"extra-0", "initial"} {
							if !strings.Contains(extraOut, want) {
								t.Fatalf("fork extra repo output missing %q:\n%s", want, extraOut)
							}
						}
					})
				})

				t.Run("run_apply_patch", func(t *testing.T) {
					repo := createSmokeGitRepo(t)
					runSmokeMD(t, binary, client,
						"run",
						"-image", baseImage,
						"-repo", repo,
						"-branch", "main",
						"-no-caches",
						"-cache", smokeCacheSource+":/home/user/.cache/smoke",
						"-apply-patch",
						"bash", "-c", "echo foo > bar.txt",
					)
					data, err := os.ReadFile(filepath.Join(repo, "bar.txt")) //nolint:gosec // repo is a test temp dir.
					if err != nil {
						t.Fatalf("read applied file: %v", err)
					}
					if got := strings.TrimSpace(string(data)); got != "foo" {
						t.Fatalf("bar.txt = %q, want foo", got)
					}
					if got := runSmokeGit(t, t.Context(), repo, "status", "--short"); got != "" {
						t.Fatalf("local repo is dirty after md run -apply-patch:\n%s", got)
					}
				})

				t.Run("diff_rebase_in_progress", func(t *testing.T) {
					repo := createSmokeGitRepo(t)
					cp := "/home/user/src/smoke-" + rt + "-rebase"
					ct := launchSmokeRepoContainer(t, t.Context(), client, baseImage, sharedCaches, &Repo{
						GitRoot:       repo,
						Branches:      []string{"main"},
						ContainerPath: cp,
					})

					prepareRebaseCmd := strings.Join([]string{
						"cd " + shellQuote(cp),
						"git config user.name 'Smoke Test'",
						"git config user.email smoke@example.invalid",
						"git checkout -q -b rebase-target",
						"printf 'target\n' > README.md",
						"git commit -q -am target",
						"git checkout -q main",
						"printf 'container\n' > README.md",
						"git commit -q -am container",
						"if git rebase rebase-target >/tmp/md-rebase.out 2>/tmp/md-rebase.err; then echo 'rebase unexpectedly succeeded' >&2; exit 1; fi",
						"test -s .git/rebase-merge/head-name",
					}, " && ")
					if _, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, prepareRebaseCmd)); err != nil {
						t.Fatalf("prepare in-progress rebase: %v", err)
					}

					out := runSmokeMD(t, binary, client,
						"diff",
						"-repo", repo,
						"-branch", "main",
						"--name-only",
					)
					if got := strings.TrimSpace(out); got != "README.md" {
						t.Fatalf("md diff --name-only = %q, want README.md", got)
					}
				})

				t.Run("repo_remote_refs_non_default_base_branch", func(t *testing.T) {
					repo := createSmokeGitRepoWithRemote(t, "upstream", "release", "feature", true)
					cp := "/home/user/src/smoke-" + rt + "-non-default-base"
					ct := launchSmokeRepoContainer(t, t.Context(), client, baseImage, sharedCaches, &Repo{
						GitRoot:       repo,
						Branches:      []string{"feature"},
						ContainerPath: cp,
					})

					releaseCommit := runSmokeGit(t, t.Context(), repo, "rev-parse", "refs/remotes/upstream/release")
					upstreamFeatureCommit := runSmokeGit(t, t.Context(), repo, "rev-parse", "refs/remotes/upstream/feature")
					localFeatureCommit := runSmokeGit(t, t.Context(), repo, "rev-parse", "feature")
					assertSmokeContainerGitRef(t, ct, cp, "refs/remotes/upstream/release", releaseCommit)
					assertSmokeContainerGitRef(t, ct, cp, "refs/remotes/upstream/feature", upstreamFeatureCommit)
					assertSmokeContainerGitRefMissing(t, ct, cp, containerIncomingRefPrefix+"release")
					assertSmokeContainerGitRefMissing(t, ct, cp, containerIncomingRefPrefix+"feature")
					assertSmokeContainerGitRefMissing(t, ct, cp, "refs/remotes/host/release")
					assertSmokeContainerGitRefMissing(t, ct, cp, "refs/remotes/host/feature")
					assertSmokeContainerGitRef(t, ct, cp, "feature", localFeatureCommit)
					assertSmokeContainerGitRefMissing(t, ct, cp, "base")
					if upstreamFeatureCommit == localFeatureCommit {
						t.Fatal("test setup error: upstream feature equals local feature; expected an unpushed commit")
					}
					assertSmokeContainerGitRefMissing(t, ct, cp, "refs/remotes/upstream/HEAD")
					assertSmokeContainerGitRefMissing(t, ct, cp, "refs/remotes/origin/release")
					assertSmokeContainerGitRefMissing(t, ct, cp, "refs/remotes/host/HEAD")
				})

				// Verify the cache baked into the shared specialized image.
				t.Run("cache", func(t *testing.T) {
					ct := launchSmokeContainer(t, t.Context(), client, baseImage, rt+"-cache", false, sharedCaches...)

					out, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, "cat /home/user/.cache/smoke/hello.txt"))
					if err != nil {
						t.Fatalf("read cached file: %v", err)
					}
					if got := strings.TrimSpace(out); got != "cache-works" {
						t.Fatalf("expected 'cache-works', got %q", got)
					}
					t.Log("cache injection works")
				})

				// Clean rebuild test: independent, runs in parallel.
				t.Run("build_image", func(t *testing.T) {
					t.Parallel()
					if testing.Short() {
						t.Skip("skipping: clean rebuild in short mode")
					}
					subCtx, cancel := context.WithTimeout(t.Context(), 45*time.Minute)
					t.Cleanup(cancel)

					for _, img := range []string{"md-root-local", "md-user-local"} {
						if hasImage(subCtx, client, img) {
							t.Logf("removing existing image %s for clean build test", img)
							removeSmokeImageIfPresent(t, subCtx, client, img)
						}
					}

					t.Log("building images from scratch ...")
					if err := client.BuildImage(subCtx, os.Stdout, os.Stderr, PlatformDefault); err != nil {
						t.Fatalf("BuildImage: %v", err)
					}

					for _, img := range []string{"md-root-local", "md-user-local"} {
						if !hasImage(subCtx, client, img) {
							t.Errorf("image %s not found after build", img)
						}
					}

					labels := []string{
						"org.opencontainers.image.source",
						"org.opencontainers.image.licenses",
					}
					for _, label := range labels {
						out, err := client.Runtime.Run(subCtx, "", "image", "inspect", "--format",
							fmt.Sprintf("{{index .Config.Labels %q}}", label), "md-user-local")
						if err != nil {
							t.Errorf("inspecting label %s: %v", label, err)
						} else if out == "" || out == "<no value>" {
							t.Errorf("label %s missing from md-user-local", label)
						}
					}
				})
			})

			// Foreign base images: md must run on an image it does not control.
			// debian:stable-slim is the reference Debian-family base for both halves
			// of the md startup capability contract: an image that satisfies it reaches
			// SSH however hostile the metadata it inherited, and an image that cannot
			// carry md fails its own build, naming the missing capability.
			t.Run("foreign_base", func(t *testing.T) {
				t.Parallel()
				client := newSmokeClient(t, rt)
				// A Client serializes its builds and launches through container
				// creation, as one md process would. The metadata fixture's
				// specialized build runs beside the reduced one on a second client
				// over the same store, as a concurrent md process would.
				metadataClient := newSmokeSiblingClient(t, client)
				slim := "debian:stable-slim"
				// The fixtures share their first layer, so build them in sequence.
				reduced := ensureSmokeFixture(t, t.Context(), client, "debian-slim", smokeForeignBaseDockerfile)
				metadataUID, metadataGID := smokeContainerUser(t, client)
				metadataDockerfile, app := smokeForeignMetadataDockerfile(metadataUID, metadataGID)
				metadata := ensureSmokeFixture(t, t.Context(), client, "debian-slim-metadata", metadataDockerfile)
				owned := ensureSmokeFixture(t, t.Context(), client, "debian-slim-user", smokeForeignUserDockerfile)

				// The subtests below run concurrently. Those that launch the
				// reduced fixture share its specialized image: the first launch
				// builds it under the client's build lock and the others reuse it.
				t.Run("host_owned_build_setup", func(t *testing.T) {
					t.Parallel()
					// Exercise Docker's foreign-host identity even on rootless Podman.
					// The build moves the account from 1000:1000 to 1001:1001 before the
					// real setup runner installs agents into the existing home, and
					// host-owned dirs follow the install.
					id, err := buildSmokeSpecializedDockerfile(t, t.Context(), client, owned,
						userIdentity{uid: 1001, gid: 1001}, []string{"/home/user/.claude", "/home/user/.local/share"})
					if err != nil {
						t.Fatalf("building with host owner 1001:1001: %v", err)
					}
					// This build-only image has no consumer. Remove it and its unused
					// parent layers as soon as the check ends to bound store size.
					t.Cleanup(func() { removeSmokeImageIfPresent(t, context.WithoutCancel(t.Context()), client, id) })
					// The image carries the final ownership, so startup rewrites nothing.
					// Content shared with md-share keeps its owner; the rest moves, and
					// re-owned md-share entries keep that group.
					out, err := client.Runtime.Run(t.Context(), "", "run", "--rm", "-w", "/home/user", id, "sh", "-c", smokeMovedAccountCheck)
					if err != nil {
						t.Fatalf("inspecting the host-owned build: %v\n%s", err, out)
					}
					want := "1001\n1001\n1001 65520\n" +
						"1000:65520 .local/bin/shared\n1001:1001 .config/tool/token\n1001:1001 .profile\n" +
						"1001:65520 repo\n1001:65520 repo/.git\n1001:65520 go/pkg/mod/example.com"
					if got := strings.TrimSpace(out); got != want {
						t.Errorf("moved account state = %q, want %q", got, want)
					}
				})

				t.Run("identity_collision", func(t *testing.T) {
					t.Parallel()
					// Mapping md's account onto an identity that another account holds
					// would share that account's files: the build must fail naming it,
					// whether it creates the account or moves the existing one.
					for _, tc := range []struct {
						name, base string
						user       userIdentity
						owner      string
					}{
						{"created", metadata, app, "app"},
						{"moved", owned, userIdentity{uid: 65534, gid: 1001}, "nobody"},
					} {
						t.Run(tc.name, func(t *testing.T) {
							id, err := buildSmokeSpecializedDockerfile(t, t.Context(), client, tc.base, tc.user, nil)
							if err == nil {
								removeSmokeImageIfPresent(t, t.Context(), client, id)
								t.Fatalf("building with the UID/GID of %s (%s) succeeded", tc.owner, tc.user.owner())
							}
							if want := fmt.Sprintf("md cannot map user to host UID %d: it is already used by '%s'", tc.user.uid, tc.owner); !strings.Contains(err.Error(), want) {
								t.Errorf("build error does not contain %q:\n%v", want, err)
							}
						})
					}
				})

				t.Run("reduced_image_reaches_ssh", func(t *testing.T) {
					t.Parallel()
					ct := launchSmokeContainer(t, t.Context(), client, reduced, rt+"-debian-slim", false)

					// The specialized build provisions the account, since the base image has none.
					logs, err := client.Runtime.Run(t.Context(), "", "logs", ct.Name)
					if err != nil {
						t.Fatalf("logs: %v", err)
					}
					// The specialized build placed the account at md's identity, so
					// startup only verifies it.
					wantUID, wantGID := smokeContainerUser(t, client)
					for _, want := range []string{
						fmt.Sprintf("using existing user account (UID/GID %d:%d)", wantUID, wantGID),
						// The reduced image has neither Xvnc nor DBus: unrequested
						// subsystems must be skipped, not fail startup.
						"MD_DISPLAY not set, skipping X/VNC startup",
						"Skipping DBus",
					} {
						if !strings.Contains(logs, want) {
							t.Errorf("container log does not contain %q:\n%s", want, logs)
						}
					}

					sshdCommand, err := client.Runtime.Run(t.Context(), "", "exec", ct.Name, "bash", "-lc",
						`pid=$(</run/sshd.pid); tr '\0' '\n' <"/proc/$pid/cmdline"`)
					if err != nil {
						t.Fatalf("reading sshd command line: %v", err)
					}
					for _, want := range []string{"MaxSessions=64", "MaxStartups=64:30:128"} {
						if !strings.Contains(sshdCommand, want) {
							t.Errorf("sshd command line does not contain %q:\n%s", want, sshdCommand)
						}
					}

					wantOwner := fmt.Sprintf("%d:%d", wantUID, wantGID)
					out, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil,
						"id -un; id -u; id -g; stat -c %u:%g /home/user /home/user/.ssh/authorized_keys; git --version"))
					if err != nil {
						t.Fatalf("inspecting reduced container: %v", err)
					}
					lines := strings.Split(strings.TrimSpace(out), "\n")
					if len(lines) != 6 {
						t.Fatalf("expected 6 lines of container state, got %d:\n%s", len(lines), out)
					}
					for i, want := range []string{"user", strconv.Itoa(wantUID), strconv.Itoa(wantGID), wantOwner, wantOwner} {
						if got := strings.TrimSpace(lines[i]); got != want {
							t.Errorf("container state line %d = %q, want %q", i+1, got, want)
						}
					}
					if got := strings.TrimSpace(lines[5]); !strings.HasPrefix(got, "git version") {
						t.Errorf("git --version = %q, want a git version (md's post-SSH provisioning needs git)", got)
					}
				})

				t.Run("repo_workflow", func(t *testing.T) {
					t.Parallel()
					// md pushes a repository over SSH into a tree it initializes as
					// `user`, so this covers a home the specialized build created for an account
					// the base image never had.
					repo := createSmokeGitRepo(t)
					cp := "/home/user/src/smoke-" + rt + "-debian-slim-repo"
					ct := launchSmokeRepoContainer(t, t.Context(), client, reduced, nil, &Repo{
						GitRoot:       repo,
						Branches:      []string{"main"},
						ContainerPath: cp,
					})

					// The refs md pushed and the resulting working tree survived the
					// transfer.
					mainCommit := runSmokeGit(t, t.Context(), repo, "rev-parse", "refs/remotes/origin/main")
					assertSmokeContainerGitRef(t, ct, cp, "refs/remotes/origin/main", mainCommit)
					assertSmokeContainerNoDiff(t, ct, RepoTarget{})

					// Everything md created for the account must belong to `user`: the
					// base image has no `user`; the specialized build creates it before
					// installing coding agents.
					out, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil,
						"stat -c %U:%G "+cp+" && find "+cp+" -not -user user -print"))
					if err != nil {
						t.Fatalf("checking ownership of %s: %v\n%s", cp, err, out)
					}
					lines := strings.Split(strings.TrimSpace(out), "\n")
					if len(lines) == 0 || lines[0] != "user:user" {
						t.Errorf("%s owner = %q, want user:user", cp, out)
					} else if len(lines) > 1 {
						t.Errorf("paths not owned by user:\n%s", strings.Join(lines[1:], "\n"))
					}

					// A clone and a commit in the container prove `user` can read and
					// write the repository, not merely have refs pushed at it. The
					// identity is explicit because the host identity may be unset.
					runSmokeContainerGit(t, ct, cp, "-c", "user.name=smoke", "-c", "user.email=smoke@example.invalid",
						"commit", "-q", "--allow-empty", "-m", "smoke commit")
					head := runSmokeContainerGit(t, ct, cp, "rev-parse", "HEAD")
					clone := "/home/user/src/smoke-" + rt + "-debian-slim-clone"
					runSmokeContainerGit(t, ct, cp, "clone", "--quiet", ".", clone)
					if got := runSmokeContainerGit(t, ct, clone, "rev-parse", "HEAD"); got != head {
						t.Errorf("clone HEAD = %q, want %q", got, head)
					}
				})

				// md resets the ENTRYPOINT and USER it inherits, so a base image that
				// sets both still reaches SSH instead of failing its build layer or
				// running /bin/false as its entrypoint.
				t.Run("inherited_metadata_reset", func(t *testing.T) {
					t.Parallel()
					ct := launchSmokeContainer(t, t.Context(), metadataClient, metadata, rt+"-debian-slim-metadata", false)
					out, err := ct.runCmd(t.Context(), "", ct.SSHCommand(nil, "id -un; id -u"))
					if err != nil {
						t.Fatalf("inspecting container from the metadata fixture: %v", err)
					}
					wantUID, _ := smokeContainerUser(t, client)
					want := fmt.Sprintf("user\n%d", wantUID)
					if got := strings.TrimSpace(out); got != want {
						logs, logsErr := client.Runtime.Run(t.Context(), "", "logs", ct.Name)
						if logsErr != nil {
							t.Errorf("account = %q, want %q; reading startup log: %v", got, want, logsErr)
						} else {
							t.Errorf("account = %q, want %q; startup log:\n%s", got, want, logs)
						}
					}
				})

				t.Run("missing_requested_capability", func(t *testing.T) {
					t.Parallel()
					// -display on an image without Xvnc must leave a container that exited
					// nonzero, naming the capability and the option. Launch itself may fail:
					// Docker drops the port bindings of a container that exited before md
					// read them, so md reports that failure with the container log attached.
					ct := newSmokeContainer(t, t.Context(), client, "md-smoke-debian-slim-display")
					opts := &StartOpts{BaseImage: reduced, Display: true, Quiet: true}
					launchErr := ct.Launch(t.Context(), io.Discard, io.Discard, opts)
					if launchErr != nil && !strings.Contains(launchErr.Error(), "desktop capability") {
						// The container never came to exist, so this is not the rejection
						// under test: fail with the original error.
						t.Fatalf("Launch: %v", launchErr)
					}
					code, logs := waitForSmokeContainerExit(t, t.Context(), client, ct.Name)
					if code != 1 {
						t.Errorf("exit code = %d, want 1:\n%s", code, logs)
					}
					for _, want := range []string{"the desktop capability is missing", "startxfce4", "-display"} {
						if !strings.Contains(logs, want) {
							t.Errorf("container log does not contain %q:\n%s", want, logs)
						}
					}
				})

				t.Run("missing_mandatory_capability", func(t *testing.T) {
					t.Parallel()
					// Plain debian:stable-slim has no sshd at all, so the specialized image
					// must not build: failing here names what is missing before any
					// container exists.
					platform := Platform("").Resolve()
					removeSmokeImageIfPresent(t, t.Context(), client, userImageName(slim, activeCacheKey(nil, client.Home), platform.String()))
					_, err := client.Warmup(t.Context(), io.Discard, io.Discard, &WarmupOpts{BaseImage: slim, Quiet: true})
					if err == nil {
						t.Fatal("expected the specialized image build to fail for a base image without sshd")
					}
					if !strings.Contains(err.Error(), "sshd") {
						t.Errorf("build failure does not name the missing capability:\n%v", err)
					}
				})
			})
		})
	}
}

// TestSmokeSubmodules exercises real container SSH transport without installing
// coding agents: the fixture supplies only md's startup and Git capabilities.
func TestSmokeSubmodules(t *testing.T) {
	t.Parallel()
	for _, rt := range []string{"docker", "podman"} {
		t.Run(rt, func(t *testing.T) {
			if _, err := exec.LookPath(rt); err != nil {
				t.Skipf("%s unavailable", rt)
			}
			t.Parallel()
			ctx := t.Context()
			c := newSmokeClient(t, rt)
			dir := t.TempDir()
			if err := extractEmbeddedTreeTo("rsc/specialized", dir); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"authorized_keys", "ssh_host_ed25519_key", "ssh_host_ed25519_key.pub"} {
				data, err := os.ReadFile(filepath.Join(c.keysDir, name)) //nolint:gosec // name is a fixed key file name.
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil { //nolint:gosec // name is a fixed key file name.
					t.Fatal(err)
				}
			}
			user, err := c.userIdentity(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// Mirror the per-path ownership and modes of the generated
			// specialized Dockerfile instead of copying the context onto /. Like
			// that build, create the account at md's identity, without agents.
			df := smokeForeignBaseDockerfile + fmt.Sprintf(`COPY --chown=root:root --chmod=755 root/ /root/
RUN /root/setup/identity.sh %d %d
COPY --chown=root:root --chmod=600 ssh_host_ed25519_key /etc/ssh/ssh_host_ed25519_key
COPY --chown=root:root --chmod=644 ssh_host_ed25519_key.pub /etc/ssh/ssh_host_ed25519_key.pub
COPY --chmod=600 authorized_keys /home/user/.ssh/authorized_keys
RUN mkdir -p /run/sshd
CMD ["/root/start.sh"]
`, user.uid, user.gid)
			if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(df), 0o600); err != nil {
				t.Fatal(err)
			}
			image := "md-smoke-submodules"
			out, err := c.Runtime.Run(ctx, dir, "build", "-t", image, ".")
			if err != nil {
				t.Fatalf("build fixture: %v\n%s", err, out)
			}
			leaf := createSmokeGitRepo(t)
			child := createSmokeGitRepo(t)
			root := createSmokeGitRepo(t)
			runSmokeGit(t, ctx, child, "-c", "protocol.file.allow=always", "submodule", "add", "--name", "nested-name", leaf, "inner/leaf")
			runSmokeGit(t, ctx, child, "commit", "-qam", "nested module")
			runSmokeGit(t, ctx, root, "-c", "protocol.file.allow=always", "submodule", "add", "--name", "different-name", child, "lib/dep")
			runSmokeGit(t, ctx, root, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive")
			runSmokeGit(t, ctx, root, "commit", "-qam", "module")
			hm := filepath.Join(root, "lib", "dep")
			runSmokeGit(t, ctx, hm, "branch", "--set-upstream-to=origin/main", "main")
			ct, err := c.Container(Repo{GitRoot: root, Branches: []string{"main"}, ContainerPath: "/home/user/src/submodules"})
			if err != nil {
				t.Fatal(err)
			}
			opts := &StartOpts{Quiet: true}
			if err := ct.createContainer(ctx, os.Stdout, os.Stderr, opts, image); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { removeSmokeContainerIfPresent(t, context.WithoutCancel(ctx), c, ct.Name) })
			if err := ct.configureLaunchedContainer(ctx, os.Stdout, os.Stderr, opts); err != nil {
				var logs strings.Builder
				logsErr := c.Runtime.RunOut(ctx, "", &logs, &logs, "logs", ct.Name)
				t.Fatalf("%v\ncontainer logs (err=%v):\n%s", err, logsErr, logs.String())
			}
			if _, err := ct.Connect(ctx, os.Stdout, os.Stderr, opts); err != nil {
				t.Fatal(err)
			}
			subs, err := ct.DiscoverSubmodules(ctx, 0)
			if err != nil || len(subs) != 1 || len(subs[0].Children) != 1 {
				t.Fatalf("submodules: %+v, %v", subs, err)
			}
			for p, s := range subs.ParentFirst() {
				if got := runSmokeContainerGit(t, ct, s.ContainerPath, "remote", "get-url", "origin"); got == "" {
					t.Fatalf("missing origin for %s", p)
				}
			}
			target := RepoTarget{Submodule: "lib/dep"}
			dep, ok := subs.Find(target.Submodule)
			if !ok {
				t.Fatalf("missing discovered submodule %q", target.Submodule)
			}
			assertSmokeContainerNoDiff(t, ct, RepoTarget{Submodule: "lib/dep/inner/leaf", Branch: "main"})
			cp := dep.ContainerPath
			script := "printf 'container work\\n' > " + shellQuote(cp+"/work.txt")
			if _, err := ct.runCmd(ctx, "", ct.SSHCommand(nil, script)); err != nil {
				t.Fatal(err)
			}
			var diff strings.Builder
			if err := ct.Diff(ctx, &diff, os.Stderr, target, &DiffOpts{}); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(diff.String(), "container work") {
				t.Fatalf("missing child diff: %s", diff.String())
			}
			allFetched, err := ct.FetchRecursive(ctx, os.Stdout, os.Stderr, 0, &FetchOpts{Commit: true})
			if err != nil {
				t.Fatal(err)
			}
			fetched, ok := allFetched.Submodules.Find("lib/dep")
			if !ok || fetched.BranchName != "" {
				t.Fatalf("detached fetch attached branch: %+v", fetched)
			}
			if got := runSmokeGit(t, ctx, hm, "show", fetched.CommitHash+":work.txt"); got != "container work" {
				t.Fatalf("fetched content %q", got)
			}
			if len(allFetched.Branches) != 1 {
				t.Fatalf("recursive fetch branches = %+v", allFetched.Branches)
			}
			runSmokeGit(t, ctx, root, "merge", "--ff-only", allFetched.Branches[0].CommitHash)
			if err := ct.Pull(ctx, os.Stdout, os.Stderr, target, &PullOpts{}); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(filepath.Join(hm, "work.txt")); err != nil || string(data) != "container work\n" { //nolint:gosec // hm is a test temp dir.
				t.Fatalf("pulled work: %q, %v", data, err)
			}
			assertSmokeContainerNoDiff(t, ct, target)
			if err := os.WriteFile(filepath.Join(hm, "work.txt"), []byte("host work\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runSmokeGit(t, ctx, hm, "-c", "user.name=Smoke Test", "-c", "user.email=smoke@example.invalid", "commit", "-qam", "host work")
			if _, err := ct.Push(ctx, os.Stdout, os.Stderr, target); err != nil {
				t.Fatal(err)
			}
			if got := runSmokeContainerGit(t, ct, cp, "show", "HEAD:work.txt"); got != "host work" {
				t.Fatalf("pushed content %q", got)
			}
			assertSmokeContainerNoDiff(t, ct, RepoTarget{Submodule: target.Submodule, Branch: "main"})
			// The plain diff compares against the superproject's committed gitlink.
			diff.Reset()
			diffOpts := &DiffOpts{Args: []string{"--exit-code", "--name-status"}}
			if err := ct.Diff(ctx, &diff, os.Stderr, target, diffOpts); !errors.Is(err, ErrDiffFound) {
				t.Fatalf("diff against the previous gitlink: got %v, want ErrDiffFound", err)
			}
			if got := diff.String(); got != "M\twork.txt\n" {
				t.Fatalf("diff against the previous gitlink: got %q, want a modification to work.txt", got)
			}
			// A superproject push refreshes child cached upstreams while
			// preserving their branches and independent integration points.
			hostTip := runSmokeGit(t, ctx, hm, "rev-parse", "HEAD")
			runSmokeGit(t, ctx, hm, "update-ref", "refs/remotes/origin/main", hostTip)
			runSmokeGit(t, ctx, root, "commit", "-qam", "updated child gitlink")
			assertSmokeContainerNoDiff(t, ct, target)
			childBase := runSmokeContainerGit(t, ct, cp, "rev-parse", containerSyncRefPrefix+"main")
			if _, err := ct.Push(ctx, os.Stdout, os.Stderr, RepoTarget{}); err != nil {
				t.Fatal(err)
			}
			assertSmokeContainerGitRef(t, ct, cp, "refs/remotes/origin/main", hostTip)
			assertSmokeContainerGitRef(t, ct, cp, containerSyncRefPrefix+"main", childBase)

			fetchedRepo, err := ct.FetchRecursive(ctx, os.Stdout, os.Stderr, 0, nil)
			if err != nil {
				t.Fatal(err)
			}
			dependency, ok := fetchedRepo.Submodules.Find("lib/dep")
			if !ok || dependency.CommitHash != hostTip {
				t.Fatalf("recursive fetch dependency = %+v, want HEAD %s", dependency, hostTip)
			}
			if len(fetchedRepo.Gitlinks) != 2 || fetchedRepo.Gitlinks[0].CommitHash != hostTip || fetchedRepo.Gitlinks[1].Path != "lib/dep/inner/leaf" {
				t.Fatalf("recursive fetch Gitlinks = %+v", fetchedRepo.Gitlinks)
			}

			// A fetched module can have retained metadata before the host
			// checkout has declarations for it.
			runSmokeGit(t, ctx, root, "rm", ".gitmodules")
			runSmokeGit(t, ctx, hm, "update-ref", "refs/remotes/origin/task", hostTip)
			if err := ct.SyncDefaultBranch(ctx, 0); err != nil {
				t.Fatal(err)
			}
			assertSmokeContainerGitRef(t, ct, cp, "refs/remotes/origin/task", hostTip)
		})
	}
}
