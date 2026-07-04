# Pending md release notes

- `md start`, `md run`, and warmup builds remove the specialized image and base image they replaced when nothing
  still uses them; `md prune` reclaims the rest.
- `md prune` keeps images used by any container, not only md containers, keeps fork snapshots younger than 15 minutes
  so it cannot race a concurrent `md fork`, and untags a fork snapshot that still backs a container.
- `md fork` names its snapshot `md-fork-<container>-<random>` so concurrent forks of one container do not collide.
