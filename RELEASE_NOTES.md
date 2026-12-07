# Pending md release notes

- Runtime discovery no longer gives up on Docker after 5 seconds of `docker buildx version`. On a loaded host the
  check timed out and md silently fell back to Podman, so `md prune` and caic skipped Docker.
- `md prune` and `Client.PruneImages` remove untagged md images again on Docker 29, which stopped listing untagged
  images by default. Each rebuild of a specialized image left the previous build behind, so disk use grew by the
  image size per rebuild. Run `md prune` once after upgrading to reclaim them. It also removes earlier copies of
  `md-user` and `md-root` that a newer pull left untagged, and any other untagged image built from them that no
  container uses.
- `md stop`, the stop before `md fork`, and runtime shutdown return immediately instead of waiting 10 seconds for the
  runtime to kill the container. Containers created by an earlier md keep the old entrypoint and still wait; recreate
  them to get the fix.
- Library: `Container.FetchUnmapped` fetches an unmapped repository's branches and HEAD into a caller-chosen host repository under `refs/md/containers/<container>/unmapped/<directory>/`; `Container.RemoveUnmappedRefs` deletes them. It returns `ErrUnmappedShallow` when a shallow clone's base commit is missing from the host repository, which fetching that repository's origin usually fixes; `md pull` does so and retries once.
- `md purge` refuses to purge a container that holds unmapped repositories, even clean ones, and prints for each the `md pull` command that saves its work. `-f` purges anyway; `-force` is an alias.
- `md pull`, run in a checkout that no container maps, commits and fetches the repository of the same directory name that an agent cloned under `/home/user/src` onto local `<container>/<branch>` branches. `-unmapped <name>` and a container name argument select another one.
- Changing the cache set, SSH keys, or mount targets no longer reinstalls coding agents: the specialized image build
  reuses the agent layer from the builder cache. Agents are refreshed when the base image or md's container scripts
  change, and when a library caller forces a warmup (`WarmupOpts.Force`).
- Library: `Client.ControlPath` enables private SSH `ControlMaster` multiplexing on internal SSH and Git-over-SSH
  commands via `-o` without writing `ControlMaster` directives into `~/.ssh/config.d/<container>.conf`, keeping
  interactive user SSH sessions isolated. When set, internal Git-over-SSH commands set `GIT_SSH_COMMAND` (appending
  to any existing `GIT_SSH_COMMAND` or defaulting to `ssh`, which takes precedence over `GIT_SSH` and
  `core.sshCommand`). The `-control-master` socket path stays within macOS's 104-byte Unix domain socket path limit
  under long `TMPDIR` values or container names.
- Generated `~/.ssh/config.d/<container>.conf` files now set `ServerAliveInterval 0`, overriding any global `Host *`
  keepalive settings in `~/.ssh/config` so local container SSH sessions and `ControlMaster` sockets do not drop during
  host swap stalls.
- Native Linux Docker and rootful Podman hosts whose UID/GID is not 1000 no longer copy the image's home into every
  container: the specialized image build moves `user` to the host UID/GID once, before installing coding agents,
  instead of container startup re-owning the home. New containers start with a small writable layer, and `md fork`
  and container removal no longer copy or delete gigabytes. In md-user, `user` additionally belongs to the group
  `md-share` (GID 65520), which owns the image's home content, so the specialized image uses that home without
  re-owning or duplicating it. Debian reserves GID 65520 and systemd leaves it unused, so the group gives no access
  to host files on bind mounts, unlike a regular host GID. On a base image without `md-share`, the build re-owns the
  home, and the image grows by its size. Changing the host UID/GID reinstalls coding agents. A base image whose
  other account or group already holds the host UID/GID fails its image build naming that entry, instead of failing
  at container start. Containers created by an earlier md keep the old behavior; recreate them to get the fix.
- The container's `~/src/AGENTS.md` asks the agent to commit its work in repositories it clones under `~/src`, and no
  longer asks it to list them in its final reply.
- Library: `md.New` and `containers.Discover` now return an error when `logger` is `nil` instead of falling back to `slog.Default()`. Pass an explicit `*slog.Logger` (such as `slog.New(slog.DiscardHandler)` or `slog.Default()`).
