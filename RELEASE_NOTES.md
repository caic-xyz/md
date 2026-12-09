# Pending md release notes

- `md start`, `md run`, and warmup builds remove the specialized image and base image they replaced when nothing
  still uses them; `md prune` reclaims the rest.
- `md prune` keeps images used by any container, not only md containers, keeps specialized images and fork snapshots
  younger than 15 minutes, and untags a fork snapshot that still backs a container.
- md processes sharing a config directory, such as the md CLI and caic, serialize image builds, pruning, and launches
  through `~/.config/md/build.lock`, so `md prune` cannot remove an image another process is about to start. A
  waiting process reports which lock it waits for.
- `md fork` names its snapshot `md-fork-<container>-<random>` so concurrent forks of one container do not collide.
