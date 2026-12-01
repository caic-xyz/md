# Pending md release notes

## Features

- Repository lookup searches both Docker and Podman when both are available.
- Before purging a running container, `md purge` checks unmapped repositories for work at risk and refuses to discard it unless you pass `-force`. The check requires a running container and a successful scan.
- Running `md diff` inside a submodule compares it with the commit pinned by its immediate host superproject. This also works with a detached checkout or a branch without an upstream.
- The Go client measures readable local Linux overlay layers directly. When that scan is unavailable, it captures writable-layer sizes from Docker or Podman, including VM-backed and remote runtimes. `DiskUsage` returns `-1` with an error when neither method succeeds. `DiskUsageBatch` keeps successful measurements alongside errors.

## Fixes

- Tailscale-enabled containers can start with underscores in their names. Revived containers can log in again after Tailscale removes their ephemeral node. Create a fresh container with the new md version to pick up the updated startup script. Forks retain their source container's script.
- Downloaded CLI binaries report the published tag in `md version`, without a `+dirty` suffix.

## Breaking changes

- Use `containers.Discover` in place of `containers.New`. Pass an explicit runtime name, executable path, or CLI environment overrides through `containers.DiscoverOptions`.
- Pass a context as the first argument to `md.New`. Use `containers.RuntimeName` and its constants in place of `md.Runtime` and its constants.
- md runtime discovery requires the Docker Buildx plugin and enabled BuildKit. Install Buildx and unset `DOCKER_BUILDKIT` or set it to `1` to use Docker. In automatic mode, md falls back to Podman when Docker fails the check.
- Go callers of `containers.Runtime.StatsAll` must switch to `StatsBatch`. Custom runtime implementations must also implement `DiskUsageBatch`, which returns available writable-layer sizes for the requested containers.

## Documentation updates

- Document the Buildx requirement and automatic Podman fallback in `docs.caic.xyz/md/installation.md`.
- Update the purge and submodule sections of `docs.caic.xyz/md/commands.md`. Explain how to preserve an unmapped clone before purging and that a stopped container or failed scan bypasses the check. Distinguish the plain submodule diff from an explicit branch comparison and from pull/push.
- In the “Disk management” section of `docs.caic.xyz/md/architecture.md`, describe the Go client's writable-layer size fallback and how batch callers handle partial measurements.
