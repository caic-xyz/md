# Agent development guide

A file to [guide coding agents](https://agents.md/).

## Requirements

- Run `make fix`, `make verify`, and `make test` before handing off.
- `.editorconfig` is the source of truth for indentation and width.
- `make test` runs Go tests with coverage and benchmark smoke checks.
- `make verify` runs shellcheck over the container scripts, including the executable helpers under `rsc/`
  that carry no `.sh` suffix.
- Update AGENTS.md when changing instructions for agents working in this repository. Document runtime behavior in
  code or project docs.
- Update rsc/user/home/user/src/AGENTS.md only when a change materially affects the environment or workflow inside
  the container and changes what the agent needs to know or do. The container agent cannot inspect the host;
  keep host-side implementation details and runtime behavior in code or project docs.
- **Glob/find tools may skip dotfiles by default.** The `rsc/` tree contains important config under dot-directories (e.g. `rsc/user/home/user/.config/git/config`). Use Grep or explicit dot-inclusive patterns when searching for files under `rsc/`.
- When adding a new setup script in `rsc/root/root/setup/`, add a corresponding `RUN` command to `rsc/root/Dockerfile`. When adding a new setup script in `rsc/user/home/user/setup/`, add a corresponding `RUN` command to `rsc/user/Dockerfile`.
- No tests should be written for Python or shell script changes.
- **NEVER run `go build ./cmd/md/` without `-o`** — the repo root contains a Python script named `md` and `go build` will overwrite it. Always use `go build -o /tmp/md-test ./cmd/md/` or similar.
- **Cross-platform fake executables in Go tests**: Prefer re-entering the current test binary with `os.Executable()` plus `TestMain`/environment switches. Do not create POSIX shell-script fake executables for tests that must run on Windows CI; Windows cannot execute a temp `docker` shell script without a native `.exe`/`.cmd` wrapper.
- **Cross-platform paths**: When passing host paths to Docker CLI or SSH config files, always use `filepath.ToSlash()`.
  Docker Desktop on Windows expects forward slashes; SSH config uses POSIX convention.
- **Docker knowledge is outdated by default**: when a change depends on Docker behavior, run `git clone https://github.com/docker/docs` and read the relevant site documentation as the source of truth.
- **Podman knowledge is outdated by default**: when a change depends on Podman behavior, run `git clone https://github.com/containers/podman` and read the relevant documentation under `docs/source/markdown/` as the source of truth.
- Before changing what `md start`, `md run`, `md fork`, `md push`, `md pull` or `md diff` do to either checkout, read `docs/GIT_MODEL.md`. It describes the branch state on each side and the invariants behind it.
- When adding new tools to the system, they must also be added to `rsc/user/home/user/setup/generate_version_report.sh` to ensure they appear in version reports. The script generates `/home/user/src/tool_versions.md` which is used in release notes and build reports

## Release notes and live documentation

When changing user-visible behavior or a host contract, record the outcome and any upgrade steps
in [RELEASE_NOTES.md](RELEASE_NOTES.md) in the same change. Edits to `docs.caic.xyz/md/` go live
immediately, so queue guide edits for unreleased behavior by page under `## Documentation updates`.

## Git Hooks

Run `scripts/install-git-hooks.sh` after cloning or whenever Git hooks need to be restored.
Pre-commit rejects binary executables and stale file indexes; commit-msg requires a subject,
a blank separator before any body, and message lines no longer than 120 characters, and rejects
`Co-authored-by:` trailers; pre-push only allows the checked-out commit (deleting a remote ref
is the exception), rejecting dirty worktrees, unexpected binary files, WIP commits, and
multi-commit pushes to `main`, then runs `make verify`.

## Smoke Tests

Smoke tests verify end-to-end image build, container launch, cache injection, nested podman inside a sudo-enabled container, and md startup on a foreign base image. They are gated behind the `smoke` build tag:

```bash
# Fast: skip image builds, use pre-existing or remote images
go test -tags=smoke -run TestSmoke -short -v -timeout 30m

# Full: build images if needed, including clean rebuild test
go test -tags=smoke -run TestSmoke -v -timeout 30m
```

The test requires a container runtime (docker or podman) in PATH. Nested podman subtests are skipped under rootless podman due to user namespace stacking (`newuidmap` fails with `EPERM`).

The `foreign_base` subtest covers the md startup capability contract on an image md does not control, using
`debian:stable-slim` fixtures: a reduced fixture (`sshd` + `git` + `curl` + CA certificates + `su`, no `user` account,
no Xvnc/tailscaled/DBus, an inherited `ENTRYPOINT` and a non-root `USER`) must reach SSH with the account provisioned
by the specialized build, and md must be able to push a repository into it and clone, commit and diff it as `user`.
A fixture with an existing `user` account checks that the build moves it to another UID/GID; it runs on Docker only,
because rootless Podman never moves the account. A base image missing a mandatory capability (plain `debian:stable-slim` has no sshd) must fail its
specialized image build naming what is missing, and requesting a capability the image does not satisfy (`-display`
without Xvnc) must exit the container nonzero naming the capability and the md option. The fixtures are built from
Dockerfiles inside `smoke_test.go`, each tagged with a hash of its content so editing one rebuilds it instead of
silently reusing a stale image. They build even with `-short`, since they are small next to the `md-root`/`md-user`
builds that `-short` skips; `-short` therefore still needs registry and Debian package network access.

## md Tool: Image Build and Cache Injection

### Image hierarchy

- **`md-root-local`** — root image built locally from `rsc/root/Dockerfile` via `md build-image` (first step). `md build-image --platform` can build it for `linux/amd64` or `linux/arm64`; the local tag is overwritten by the requested platform build.
- **`md-user-local`** — user image built locally from `rsc/user/Dockerfile` on top of `md-root-local` via `md build-image` (second step). Used as base when `-image md-user-local` is passed. `md build-image --platform` can build it for `linux/amd64` or `linux/arm64`; the local tag is overwritten by the requested platform build.
- **`ghcr.io/caic-xyz/md-root:latest`** — remote root image with system packages. Rebuilt infrequently (when root setup scripts change). Built by `docker-build-root.yml`.
- **`ghcr.io/caic-xyz/md-user:latest`** (default) or any `-image`/`-tag` variant — remote user image with Go, Node, Rust, etc. Rebuilt weekly. Built by `docker-build-user.yml` on top of `md-root`.
- **`md-specialized-<hash>`** — specialized per-user image built on top of the chosen base via a generated Dockerfile + `docker build`. A Dockerfile is created at runtime with `COPY --chown` for SSH keys, a recursive copy of the embedded `rsc/specialized/` seed, and `COPY --from=<named-context> --chown` for cache directories. `RUN /root/setup/identity.sh <uid> <gid>` places `user` at md's identity before the agent install, and md-owned content uses that identity, so startup rewrites nothing and containers do not copy the home into their writable layer. On native Linux Docker and rootful Podman the identity is the host UID/GID; when it differs from the base account's, `identity.sh` renumbers the account and re-owns only the entries its header lists; md-user's home, shared with the `md-share` group, is not duplicated. Docker Desktop on macOS/Windows keeps UID/GID 1000 because file sharing translates ownership. Rootless Podman also keeps the image's UID/GID 1000 and maps the host user there with `--userns=keep-id:uid=1000,gid=1000`. A root host keeps 1000. Images are built with `--build-context cache-<name>=<hostpath>` and builder layer reuse. The Dockerfile runs the startup-contract check and the coding-agent install before any per-launch content (SSH keys, caches, mount targets, labels), so a rebuild for a cache or key change reuses the installed agents; an owner change reinstalls them. Agents are reinstalled only when the base image, the embedded `rsc/specialized/` seed, or the target user owner changes, when a library caller sets `WarmupOpts.Force` (built with `--no-cache`), or after the builder cache is pruned (`md prune` / `docker builder prune`). This approach was chosen over `docker create`/`cp`/`commit` (slower: `docker cp` uses API round-trips vs COPY's storage-driver-level tar streaming, and requires starting the container for permission fixes) and over a static Dockerfile (cannot adapt to dynamic cache sets). Built automatically by `md start` and `md run` when needed. The image name includes a 32-hex-char hash of (base image, active cache key, platform) so that different base images, cache sets, or CPU architectures get distinct images without clobbering each other. Computed by `userImageName()` in `client.go`.

### When the user image is rebuilt

`currentImageID` (`client.go`) returns the verified immutable image ID, or an empty ID (triggering a rebuild) when the image is missing or any of the following change. A rebuild reruns only the layers after the first changed input: trigger 4 and an SSH key change keep the coding-agent layer, while a change to the embedded `rsc/specialized/` seed or the target user owner (both in trigger 3) reinstalls agents:
1. `md.base_digest` label missing/empty, or differs from the current base image digest.
2. For remote base images: registry has a newer version than the local copy.
3. `md.context_sha` label differs from the SHA of the SSH keys, embedded `rsc/specialized/` seed, or target user owner.
4. `md.cache_key` label differs from `cacheSpecKey` of the **active** caches (those whose host directories currently exist). The key includes the cache name, resolved host path, container path, read-only flag, and shallow flag. `md.cache_spec` stores the same active cache specs as base64-encoded JSON for inspection; it is informational and not used for rebuild decisions.
5. When Docker exposes `ImageManifestDescriptor.platform.architecture`, the inspected architecture differs from the requested normalized platform (`linux/amd64` or `linux/arm64`).

### Cache injection

`md start` and `md run` bake host cache directories into the user image at build time via `COPY --from=<name>` in the Dockerfile. This avoids slow cold-start downloads inside the container.

**Default behaviour**: all `WellKnownCaches` entries are included. Caches whose host directory does not exist are silently skipped (no rebuild triggered for missing dirs).

**CLI flags** (on both `md start` and `md run`):
- `--platform <platform>` — run and build the specialized image for a specific Linux CPU architecture. Accepts only `linux/amd64` or `linux/arm64`. Empty/default uses the host architecture.
- `-no-cache <name>` — exclude a specific well-known cache (repeatable).
- `-no-caches` — disable all default caches; use `-cache` to add back specific ones.
- `-cache <spec>` — add a well-known name (re-adds when used with `-no-caches`) or a custom `host:container[:ro]` path.

**Well-known cache names** (defined in `WellKnownCaches`, `client.go`): android-keys, bun, cargo, go-mod, gradle, maven, npm, pip, pnpm, uv.

**Shallow caches**: setting `Shallow: true` on a `CacheMount` copies only top-level files from the host directory, ignoring subdirectories. This is useful for directories like `~/.android` where only a few files (debug.keystore, adbkey) are needed but subdirectories (avd/, cache/) are large and unwanted. The generated Dockerfile emits one `COPY` per file instead of `COPY . <dest>/`. If no top-level files exist, the cache is skipped.

**Adding a new well-known cache**: add an entry to `WellKnownCaches` in `client.go`, with `commands` when the tool reports where it keeps its cache. The entry is automatically picked up by `resolveCaches` and the flag help text.

### Key labels on user image

| Label | Value |
|---|---|
| `md.image_type` | Role of the image: `specialized` (per-user build) or `fork-snapshot` (transient fork commit). Used by `PruneImages` to find md-built images, including untagged fork snapshots. |
| `md.base_image` | Base image reference used at build time |
| `md.base_digest` | Digest (or image ID for local images) of the base |
| `md.context_sha` | SHA-256 of SSH keys, embedded `rsc/specialized/` seed, and target user owner |
| `md.cache_key` | 8-byte hex hash of the **active** (injected) cache names, resolved host paths, container paths, read-only flags, and shallow flags |
| `md.cache_spec` | Base64-encoded JSON array of the **active** cache specs baked into the image: name, description, resolved host path, container path, read-only flag, and shallow flag |
| `md.base_manifest_digest` | Per-platform manifest digest from the registry (remote bases only) |
| `md.created_unix` | Unix time md built the specialized image (set with `build --label` so it never changes a cached layer) or committed the fork snapshot. `PruneImages` keeps images younger than 15 minutes. |

## Adding a New Tool Checklist

When installing a new tool in the container, ensure you update:

1. Create setup script in `rsc/root/root/setup/` or `rsc/user/home/user/setup/` (with appropriate numbering)
2. Add `RUN measure_exec.sh` command to `rsc/root/Dockerfile` or `rsc/user/Dockerfile` accordingly
3. Add version check to `rsc/user/home/user/setup/generate_version_report.sh`
4. Update `rsc/user/home/user/src/AGENTS.md` "Preinstalled Tools" section to reflect the change
5. If the tool needs PATH setup, update `rsc/user/home/user/.config/bash.d/80-path.sh` (see [Shell Environment](#shell-environment-bash_env))

## Shell Environment (BASH_ENV)

The container uses `BASH_ENV=/etc/bash_env` to ensure PATH and environment variables are available in **all** bash invocations — interactive, non-interactive, login, and non-login. This solves the classic problem where `ssh host command` runs a non-interactive non-login shell that skips `.bashrc`'s interactive guard.

### How it works

1. **`/etc/bash_env`** — sourced by bash for non-interactive shells via the `BASH_ENV` env var (set in Dockerfile). It sources all `~/.config/bash.d/*.sh` scripts. Has a double-source guard.
2. **`/etc/profile.d/00-bash-env.sh`** — sources `/etc/bash_env` for login Bash shells such as `bash -lc`, which some agents use for tool commands.
3. **`/etc/bash.bashrc`** — system-wide bashrc, sources `/etc/bash_env` before the interactive guard. No patching of `/etc/skel/.bashrc` is needed.
4. **`~/.config/bash.d/*.sh`** — modular scripts for PATH and environment:
   - `10-env.sh` — sources `~/.env` and `~/.config/md/env` (API keys, etc.)
   - `20-android.sh` — Android SDK paths
   - `30-nvm.sh` — nvm-managed node PATH (loads nvm function only in interactive shells)
   - `40-dbus.sh` — DBus session address created by container startup
   - `80-path.sh` — common PATH entries and shell defaults
   - `90-git.sh` — git completions and prompt (self-guards for interactive only)
   - `95-shell.sh` — interactive aliases

Bash shells source `/etc/bash_env` for PATH and environment setup. This includes non-interactive shells via `BASH_ENV`, login Bash shells via `/etc/profile.d/00-bash-env.sh`, and interactive shells via `/etc/bash.bashrc`.

Container startup creates a DBus session and writes its address to `/home/user/.dbus-session-env`. Bash shells load it through `~/.config/bash.d/40-dbus.sh`; SSH sessions also receive it through `/etc/environment`.

### Adding a tool that modifies PATH

When installing a tool whose installer appends PATH lines to `.bashrc` (like nvm, bun, opencode):

1. Add the tool's bin directory to `~/.config/bash.d/80-path.sh`
2. If the installer supports `PROFILE=/dev/null` (like nvm), use it to prevent writing to `.bashrc`
3. Otherwise, add a cleanup pattern to `rsc/user/home/user/setup/bashrc_cleanup.sh` to remove the appended lines
4. Interactive-only features (completions, shell functions) should be guarded with `case $- in *i*) ... ;; esac`

## Chrome/Chromium Configuration

Initial preferences are configured via:
- `/opt/google/chrome/initial_preferences` - Chrome
- `/etc/chromium/initial_preferences` - Chromium

Reference for all available preference names. The file is large so first download it and then take a look:
https://chromium.googlesource.com/chromium/src/+/refs/heads/main/chrome/common/pref_names.h?format=TEXT

## Runtime Requirements

- **Chrome Sandbox**: To run Chrome/Chromium with the sandbox enabled, the container must be launched with `--security-opt seccomp=unconfined` and `--security-opt apparmor=unconfined`. The `md` script handles this automatically.
- **Debugging Tools**: strace requires `--cap-add=SYS_PTRACE`. The `md` script handles this automatically.
- **Tailscale**: Requires `--cap-add=NET_ADMIN` and `--cap-add=NET_RAW`. The host's `/dev/net/tun` is passed through via `--device=/dev/net/tun:/dev/net/tun` instead of creating it inside the container with `mknod` (which would require the `MKNOD` capability — a security liability). Requires the host to have the `tun` kernel module loaded. The `md` script handles this automatically when `--tailscale` is passed to `md start`.
- **USB Passthrough**: `-usb` bind-mounts `/dev/bus/usb` (including raw USB devices attached after startup) and maps attached `/dev/ttyUSB*` and `/dev/ttyACM*` serial adapters when the container starts. Restart the container after attaching a new serial adapter. The container user receives the mapped serial device's host group. Docker Desktop on macOS/Windows cannot pass through host USB devices.
- **Localtime**: md bind-mounts the host `/etc/localtime` into the container. Base images must keep `/etc/localtime` a regular file, not a symlink: mounting over a symlink follows it and clobbers `/usr/share/zoneinfo/Etc/UTC`, breaking `TZ=UTC` inside the container. The final `RUN` in `rsc/root/Dockerfile` enforces this after every `apt` step.
- **Nested Containers (rootless Podman inside md)**: Supported on **rootful Docker/Podman hosts** with `kernel.unprivileged_userns_clone=1` (default on most modern distros). Requires `-sudo` (`md start -sudo`) to grant `SYS_ADMIN` and `/dev/fuse`; `/dev/net/tun` is passed through when `-sudo` or `-tailscale` is set. `start.sh` remounts `/proc` without `nosuid` and unmounts Docker's tmpfs masks on `/proc` so the kernel allows mounting a new `/proc` inside nested user namespaces. Rootless Docker/Podman hosts are not supported: `newuidmap` fails with EPERM because the container itself already runs inside a user namespace, and `start.sh` logs a warning at startup. See: https://www.redhat.com/sysadmin/podman-inside-container, https://github.com/containers/podman/discussions/28307, https://github.com/containers/podman/issues/4131.

## Container Startup Capabilities

`rsc/specialized/root/start.sh` treats every subsystem beyond SSH as a capability instead of assuming the
bundled image's packages exist. A capability is either:

- **always required**: sshd, the md SSH key, and the `user` account at the UID/GID md passes in
  `MD_HOST_UID`/`MD_HOST_GID`. The specialized build owns the account: `verify_account` only checks that the
  image placed it at that identity and fails otherwise, and `ensure_directories` idempotently creates the
  directories md relies on. Startup never rewrites the account or home ownership: on overlay storage, each
  re-owned file would be copied whole into the container's writable layer.
- **requested by an md option**: `-display` (`MD_DISPLAY`), `-tailscale` (`MD_TAILSCALE`), `-sudo`
  (`MD_SUDO_PASSWORD`), `-usb` (`/dev/bus/usb`, serial adapters), and `/dev/kvm`.
- **optional**: DBus, which is skipped when `dbus-launch` is absent.

`preflight` validates every requested capability before any side effect, and `require_capability` reports all
missing requirements at once, naming the capability and the requesting option. Preserve this model when adding
startup steps: do not assume a bundled-image dependency exists, and add new requirements to `preflight`.

## Base Image Contract

`preflight` in `rsc/specialized/root/setup/check.sh` defines the startup capabilities an image must provide. Beyond the md-owned files the specialized build
copies in, a conforming base image provides bash, the POSIX userland `start.sh` drives (including the `passwd`
tooling the build uses to provision the account), `curl` with a CA trust store for HTTPS coding-agent installation,
`git` for md's post-SSH provisioning,
sshd with `/etc/ssh/sshd_config`, `su` to run the numbered `rsc/specialized/usr/local/share/md/user_setup/` scripts as the
development account, and the packages each requested capability needs. The reduced `debian:stable-slim` fixture
in `smoke_test.go` is the reference image; `smoke_test.go`'s `foreign_base` group is its verification.
`preflight` checks for `curl`, but not its CA trust store. HTTPS downloads during coding-agent installation
verify that the trust store works.

The generated specialized Dockerfile enforces that contract without restating it:

- `RUN /root/setup/check.sh` runs `preflight image` inside the build, before installing coding agents, so an
  image that cannot carry md fails to build with the missing entry named, before any container exists. The build
  also probes for bash first, because the contract check is a bash script. The image scope omits the md SSH keys,
  which the build copies after the agent install; runtime `preflight start` checks them.
- `USER root` keeps an inherited non-root `USER` from running md's own build layers, and `ENTRYPOINT []` keeps an
  inherited entrypoint from running instead of `/root/start.sh`.
- md owns the content it copies in numerically: the host UID/GID, or the fixed 1000:1000 contract identity when md
  runs as root, uses Docker Desktop on macOS/Windows, or uses rootless Podman.
  `user.go` resolves one identity policy for image ownership, startup, and namespace arguments.
  `RUN /root/setup/identity.sh <uid> <gid>` runs after the contract check: it creates `user` at that identity when
  the base lacks it and changes nothing when the account already has it. When they differ, it renumbers the account
  and its primary group and re-owns the entries its header lists. md-user's build makes `user` a member of
  `md-share` (GID 65520, defined in `rsc/user/Dockerfile`) and gives its home to that group with
  `rsc/user/home/user/setup/share_with_group.sh`, so most of that home is not re-owned. It fails the build, naming the account or group, when another
  base-image entry already holds that UID or GID, rather than creating an ambiguous shared identity.
  The build then runs `/usr/local/bin/md-run-user-setup`, which resolves `user`'s UID and home and executes the
  numbered user setup scripts in order as `user`, so agent files get the final owner. The build installs agents before injecting host-owned caches and directories, which
  can make the home unwritable to the account.

## For End Users: Remote GUI Access

The container runs Xvnc (TigerVNC) + XFCE4 on port 5901 accessible via any VNC client. Xvnc runs as root (unkillable by user), while the XFCE session runs as user:
- **Xvnc** (root): Combined X server + VNC server on :1, port 5901
- **XFCE4** (user): Desktop session, auto-restarts if killed

## Directory Layout (rsc/)

The `rsc/` directory is split into build contexts:

- `rsc/root/` — Build context for `md-root` (root image with system packages)
  - `rsc/root/Dockerfile` - Root image build file (FROM debian:stable)
  - `rsc/root/etc/`, `rsc/root/opt/` - System config files mirrored into the container
    - `rsc/root/etc/bash_env` - Environment bootstrap sourced by BASH_ENV (see Shell Environment below)
    - `rsc/root/etc/bash.bashrc` - System-wide bashrc, sources bash_env for interactive shells
    - `rsc/root/etc/profile.d/00-bash-env.sh` - Login Bash hook for the shared environment
  - `rsc/root/root/` - Root-context setup and utilities
    - `rsc/root/root/setup/` - Root-level installation scripts (numbered 1+)
  - `rsc/root/usr/` - Custom executables (measure_exec.sh)
- `rsc/specialized/` — Static seed copied into generated specialized images; its layout mirrors the image filesystem
  - `rsc/specialized/root/start.sh` - Container entrypoint
  - `rsc/specialized/root/setup/check.sh` - Startup contract check, run by the build and sourced by `start.sh`
  - `rsc/specialized/root/vnc-start.sh` - VNC/XFCE startup helper
  - `rsc/specialized/root/xfce-monitor.sh` - XFCE monitor
  - `rsc/specialized/root/xvnc-monitor.sh` - Xvnc monitor
  - `rsc/specialized/usr/local/bin/md-run-user-setup` - Build-time runner for the coding-agent setup scripts
  - `rsc/specialized/usr/local/share/md/user_setup/` - Numbered coding-agent setup scripts, run as the development account
- `rsc/user/` — Build context for `md-user` (user image with Go, Node, Rust, etc.)
  - `rsc/user/Dockerfile` - User image build file (FROM md-root)
  - `rsc/user/home/user/` - User-context setup (copied as user to `/home/user/`)
    - `rsc/user/home/user/.config/bash.d/` - Modular bash extensions sourced via `/etc/bash_env` (see Shell Environment below)
    - `rsc/user/home/user/setup/` - User-level installation scripts (numbered 1+)
    - `rsc/user/home/user/src/AGENTS.md` - Agent documentation inside container (keep in sync)

## Python tools

Run Python tools and repository scripts with `uv run --locked`.
Run `uv lock` after changing Python dependencies.

<!-- BEGIN FILE INDEX -->
## File Index

Autogenerated from first-line comments. Run scripts/update_agents_file_index.py to refresh.

- `.custom-gcl.yml`: Build the golangci-lint binary with the shared project linters.
- `.github/actionlint.yaml`: Configure actionlint for GitHub-hosted runner labels newer than its own list.
- `.github/scripts/cleanup_docker_images.py`: Cleans up old Docker images from GitHub Container Registry.
- `.github/scripts/merge_tool_versions.py`: Merges tool version reports from amd64 and arm64 architectures.
- `.github/workflows/ci.yml`: Run shared checks and container smoke tests on push.
- `.github/workflows/cleanup-docker-images.yml`: Cleans up old Docker images from GitHub Container Registry.
- `.github/workflows/docker-build-dispatch.yml`: Dispatch image builds from triggering events.
- `.github/workflows/docker-build-root.yml`: Build the root base image on schedule.
- `.github/workflows/docker-build-user.yml`: Build the user base image on schedule.
- `.github/workflows/release-start.yml`: Stage md CLI archives from the release commit and publish them after push CI.
- `.golangci.yml`: Static analysis and formatting rules for the Go code.
- `Makefile`: Test, lint, and format the repository.
- `README.md`: md: My Development containers
- `RELEASE_NOTES.md`: Pending md release notes
- `client.go`: Package md manages isolated Docker development containers for AI coding
- `client_build_test.go`: Tests build support in client.go.
- `client_test.go`: Tests for client.go
- `cmd/md/main.go`: Package main implements the md CLI for isolated development containers and resource limits.
- `cmd/md/main_test.go`: Tests for the md CLI tool.
- `cmd/md/memory.go`: CLI memory flags resolve byte sizes and percentages against the owning runtime's RAM.
- `cmd/md/memory_test.go`: Tests CLI memory flag defaults, exact size conversions, and runtime percentages.
- `container.go`: Container lifecycle, configuration, Git synchronization, and unmapped repository detection and fetch.
- `container_test.go`: Tests for container types, lifecycle, Git synchronization, and unmapped repository detection and fetch.
- `containers/base.go`: Runtime base implements shared Docker and Podman CLI operations.
- `containers/containers.go`: Package containers wraps Docker and Podman command-line runtimes.
- `containers/containers_test.go`: Tests for container runtime creation and shared helpers.
- `containers/containerstest/containerstest.go`: Package containerstest provides a stateful fake of [containers.Runtime].
- `containers/containerstest/store.go`: Store answers the image and container commands md issues against fake state.
- `containers/containerstest/store_test.go`: Tests the image commands Store answers.
- `containers/disk_usage.go`: Resolves writable-layer sizes from host overlay directories or the container runtime.
- `containers/disk_usage_linux.go`: Measures Linux overlay upper directories, using the caller’s filesystem namespace.
- `containers/disk_usage_linux_test.go`: Tests the size bound for Linux writable-layer scans.
- `containers/disk_usage_other.go`: Makes Linux overlay disk usage unavailable on other client hosts.
- `containers/docker.go`: Docker CLI runtime implementation.
- `containers/inspect.go`: Container runtime inspection types and parsers.
- `containers/inspect_test.go`: Tests fractional container inspection and metadata normalization.
- `containers/podman.go`: Podman CLI runtime implementation.
- `docs/GIT_MODEL.md`: Git model: host branches, container branches, and what each command does
- `docs/NETWORKING.md`: Container Outbound Network Restrictions
- `docs/PLAN_BRING_YOUR_OWN_IMAGE.md`: Run md on Conforming Base Images
- `docs/ROOTLESS.md`: Rootless Podman: keep-id, commit, and mount ownership
- `example_test.go`: Examples demonstrate using md as a library.
- `git/commitmsg.go`: Commit message generation and formatting.
- `git/commitmsg_test.go`: Tests for commit message generation.
- `git/git.go`: Package git provides git utility functions for repository introspection,
- `git/git_test.go`: Tests for git repository utilities.
- `internal/logtest/logtest.go`: Package logtest gives each test a logger that writes to its own output.
- `kvm_linux.go`: KVM availability detection for Linux.
- `kvm_other.go`: KVM stub for non-Linux platforms.
- `pyproject.toml`: Python development environment and tool configuration.
- `rsc/root/Dockerfile`: syntax=docker/dockerfile:1.6
- `rsc/root/etc/profile.d/00-bash-env.sh`: Source md's shared Bash environment for login shells.
- `rsc/root/root/setup/1_packages.sh`: Install core system packages (runs as root).
- `rsc/root/root/setup/2_neovim.sh`: Install the latest stable Neovim build and wire common aliases.
- `rsc/root/root/setup/3_extrepo.sh`: Install extrepo packages: Google Chrome (amd64 only), GitHub CLI, Tailscale.
- `rsc/root/root/setup/4_create_user.sh`: Create the unprivileged user account.
- `rsc/root/root/setup/5_kvm.sh`: Make sure kvm is accessible to user inside the container.
- `rsc/root/root/setup/6_radare2.sh`: Install the latest radare2 release from GitHub.
- `rsc/root/root/setup/7_podman.sh`: Configure Podman for rootless container-in-container support.
- `rsc/root/usr/local/bin/measure_exec.sh`: Wrapper script to measure execution time of a command and log it to a markdown table.
- `rsc/specialized/root/setup/check.sh`: Check the md startup contract; the specialized build runs it and start.sh sources it.
- `rsc/specialized/root/setup/identity.sh`: Place the development account at md's container UID/GID; the specialized build runs it once.
- `rsc/specialized/root/start.sh`: Container entrypoint: md runs this as root to prepare the container, then idles.
- `rsc/specialized/root/tailscale-up.sh`: Log tailscaled in with the pre-authorized key in TAILSCALE_AUTHKEY.
- `rsc/specialized/root/vnc-start.sh`: Start Xvnc and XFCE - runs synchronously during container startup.
- `rsc/specialized/root/xfce-monitor.sh`: Monitor XFCE session, restart if it dies
- `rsc/specialized/root/xvnc-monitor.sh`: Monitor Xvnc, restart if it dies
- `rsc/specialized/usr/local/share/md/user_setup/1_install-harnesses.sh`: Install current coding agents in a specialized image.
- `rsc/user/Dockerfile`: syntax=docker/dockerfile:1.6
- `rsc/user/home/user/.agents/skills/md-container-environment/SKILL.md`: Development environment and tool integration guide for the md container.
- `rsc/user/home/user/.config/bash.d/10-env.sh`: User environment files (API keys).
- `rsc/user/home/user/.config/bash.d/20-android.sh`: Android SDK paths.
- `rsc/user/home/user/.config/bash.d/30-nvm.sh`: NVM (Node Version Manager) paths.
- `rsc/user/home/user/.config/bash.d/40-dbus.sh`: DBus session environment created by container startup.
- `rsc/user/home/user/.config/bash.d/80-path.sh`: Common PATH entries and shell defaults.
- `rsc/user/home/user/.config/bash.d/90-git.sh`: Git completion and prompt helpers.
- `rsc/user/home/user/.config/bash.d/95-shell.sh`: Interactive shell aliases.
- `rsc/user/home/user/setup/1_go.sh`: Install the latest Go toolchain reported by go.dev and set up go tools.
- `rsc/user/home/user/setup/2_nodejs.sh`: Install nvm, node.js, standalone pnpm, and global Node packages (as user).
- `rsc/user/home/user/setup/3_bun.sh`: Install Bun (as user)
- `rsc/user/home/user/setup/4_android.sh`: Install Android SDK tools, emulator, and system images on x64 (runs as user).
- `rsc/user/home/user/setup/5_rust.sh`: Install the latest Rust toolchain via rustup.
- `rsc/user/home/user/setup/6_python.sh`: Install Python development tools (runs as user)
- `rsc/user/home/user/setup/7_llm_tools.sh`: Install Standalone LLM Tools: Amp, Claude (as user)
- `rsc/user/home/user/setup/bashrc_cleanup.sh`: Remove installer-appended lines from .bashrc.
- `rsc/user/home/user/setup/generate_version_report.sh`: Generate version report for installed tools
- `rsc/user/home/user/setup/share_with_group.sh`: Share new home files with the md-share group at the owner's access, run at the end of each md-user build step.
- `rsc/user/home/user/src/AGENTS.md`: Environment
- `scripts/check-staged.sh`: Checks staged files and the AGENTS.md index before committing.
- `scripts/install-git-hooks.sh`: Configures this checkout to run the repository's versioned Git hooks.
- `scripts/lint_binaries.py`: Lint git-tracked files for unexpected binary data and executable files.
- `scripts/package_release.sh`: Build md release archives on Linux, including a universal macOS executable.
- `scripts/update_agents_file_index.py`: AGENTS.md index generation and first-line summary validation.
- `smoke_test.go`: End-to-end container lifecycle smoke tests.
- `ssh.go`: SSH key generation and configuration.
- `ssh_test.go`: Tests for ssh.go
- `ssh_unix.go`: Per-user 0700 SSH ControlMaster socket directory enforcement on Unix.
- `ssh_unix_test.go`: Tests for Unix 0700 per-user SSH ControlMaster socket directory enforcement.
- `ssh_windows.go`: Windows stubs for SSH ControlMaster socket directory helpers.
- `tailscale.go`: Tailscale authentication and networking.
- `tailscale_test.go`: Tests for Tailscale tag validation and auth key minting.
- `user.go`: Container user identity for image ownership and runtime namespace mapping.
- `user_test.go`: Tests for runtime-specific container identity and ownership.
<!-- END FILE INDEX -->
