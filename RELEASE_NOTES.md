# Pending md release notes

## Features

- When Docker and Podman are both installed, repository lookup finds containers in either runtime.
- Before purging a running container, `md purge` checks unmapped repositories for work at risk and refuses to discard it unless you pass `-force`. The check requires a running container and a successful scan.
- Running `md diff` inside a submodule compares it with the commit pinned by its immediate host superproject. This also works with a detached checkout or a branch without an upstream.
- On Linux, the Go client measures the writable overlay directly, reducing the cost of polling disk usage. `DiskUsage` returns `-1` when the layer is inaccessible, including on VM-backed macOS runtimes.

## Breaking changes

- Go callers of `containers.Runtime.StatsAll` must switch to `StatsBatch`. Custom runtime implementations must also implement `DiskUsageBatch`, which returns available writable-layer sizes for the requested containers.

## Documentation updates

- Update the purge and submodule sections of `docs.caic.xyz/md/commands.md`. Explain how to preserve an unmapped clone before purging and that a stopped container or failed scan bypasses the check. Distinguish the plain submodule diff from an explicit branch comparison and from pull/push.
