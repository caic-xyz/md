# Pending md release notes

- md warns during SSH startup when a container has `/dev/kvm` but the SSH user cannot open it. The task can still run
  without KVM. On rootless Podman, grant the host account a user ACL with `sudo setfacl -m "u:$(id -u):rw" /dev/kvm`
  or use a rootful runtime. If `setfacl` is missing on Debian or Ubuntu, run `sudo apt install acl` first.
  Device recreation and systemd's `uaccess` policy can remove a manually added ACL.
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
- Library: `Client.SSHOptions` appends caller-chosen SSH flags (such as private `ControlMaster` directives) to internal
  SSH and Git-over-SSH commands without writing `ControlMaster` directives into `~/.ssh/config.d/<container>.conf`,
  keeping interactive user SSH sessions isolated. When set, internal Git-over-SSH commands set `GIT_SSH_COMMAND`
  (appending to any existing `GIT_SSH_COMMAND` or defaulting to `ssh`, which takes precedence over `GIT_SSH` and
  `core.sshCommand`). The `-control-master` socket now lives in a `0700` per-user directory (`<tmpdir>/md-<uid>` or
  `/tmp/md-<uid>`) and stays within macOS's 104-byte Unix domain socket path limit under long `TMPDIR` values or
  container names.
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
- Building a specialized image installs coding agents one to two minutes faster: DeepSeek Harness (`dsh`) now
  installs through pnpm instead of npm, in its own pnpm global environment, so the executable moves from
  `~/.local/bin` to `~/.local/share/pnpm/bin`. Both directories are on md-user's `PATH`.

## Documentation updates

- In the `md start` section of `docs.caic.xyz/md/commands.md`, explain that rootless Podman can expose `/dev/kvm`
  even though the SSH account cannot use the host KVM group. An administrator can grant read/write access to the
  host UID that launches md with `sudo setfacl -m "u:$(id -u):rw" /dev/kvm`. Run the command from that user's
  shell. If `setfacl` is missing on Debian or Ubuntu, run `sudo apt install acl` first. The ACL applies to SSH
  sessions through the mapped UID. Device recreation removes the ACL, and
  systemd can remove it when local seat or device state changes on hosts that manage KVM through `uaccess`.
  For unattended tasks that need reliable KVM access, use a rootful runtime if the host cannot maintain the ACL.
- In the `md fork` section of `docs.caic.xyz/md/commands.md`, state which storage setups make forks fast. `md fork`
  commits the container, running or stopped, which takes seconds only when the runtime archives just the container's
  writable layer; otherwise it reads every file of the image, which takes minutes for md-user. Check with `docker info`
  or `podman info`: fast forks need the `overlay2` (Docker) or `overlay` (Podman) driver with
  `Native Overlay Diff: true`.
  - Docker Engine 29 and later use the containerd image store on a fresh install, and its commit always reads the
    whole image. Set `"features": {"containerd-snapshotter": false}` in `/etc/docker/daemon.json` and restart the
    daemon to use overlay2. Switching image stores hides the images and containers of the other store until you
    switch back.
  - Docker's overlay2 and rootful Podman use native diff only when the kernel's overlay `redirect_dir` feature is
    off. Check `/sys/module/overlay/parameters/redirect_dir` and `metacopy`; metacopy turns `redirect_dir` on. To keep
    both off across reboots, add `options overlay redirect_dir=N metacopy=N` to `/etc/modprobe.d/` when overlay is a
    module, or `overlay.redirect_dir=N overlay.metacopy=N` to the kernel command line when it is built in. As root,
    `echo N > /sys/module/overlay/parameters/redirect_dir` (and the same for `metacopy`) turns them off until reboot,
    but each runtime decides once: restart dockerd afterwards; rootful Podman caches its decision in its run root, so
    reboot with the persistent setting, or delete the `native-diff(…)-false` file in `/run/containers/storage/overlay`.
  - Rootless Podman uses native diff when it mounts overlay itself, which needs Linux 5.13 or later and a storage
    directory not on overlay or a network file system. With `fuse-overlayfs` as `mount_program`, for example when
    running Podman inside an md container, every commit reads the whole image.
  - Rootless Podman still takes minutes to start each fork on a large image such as md-user: `--userns=keep-id` makes
    it copy every new image into the container's ID mapping, and each fork snapshot is a new image. `md start` pays
    the same once per new image. Docker forks take seconds.
