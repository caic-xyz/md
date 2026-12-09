# Pending md release notes

- `md start`, `md run`, and warmup builds remove the specialized image and base image they replaced when no tag,
  container, or child image still uses them; `md prune` reclaims the rest.
- `md prune` keeps images used by any container, not only md containers, and keeps specialized images and fork
  snapshots younger than 15 minutes.
- md processes sharing a config directory, such as the md CLI and caic, serialize image builds, pruning, and launches
  through `~/.config/md/build.lock`, so `md prune` cannot remove an image another process is about to start. A
  waiting process reports which lock it waits for. `md build-image` takes the lock only while pruning the build
  cache, so other processes keep launching during its builds.
- `md fork` names its snapshot `md-fork-<container>-<random>` so concurrent forks of one container do not collide.
- `md start` and `md run` fail with "encoding md.repos label" for a repository whose path is not valid UTF-8,
  instead of recording a mangled path that later commands could not find.
- `md list --json` writes `&`, `<` and `>` in strings literally instead of as `\u0026`, `\u003c` and `\u003e`.
- `md list`, `md prune`, and other commands that neither start nor fork a container no longer generate SSH keys
  or edit `~/.ssh/config`; `md prune` creates only `~/.config/md/build.lock`. `md start`, including when it revives
  a stopped container, `md run`, and `md fork` generate missing keys as before.
- Library: `md.New` creates no files and drops its `stdout` parameter. `Client.Warmup`, `Container.Launch`,
  `Container.Fork`, and `Container.Revive` create the SSH keys, `authorized_keys`, and the `~/.ssh/config` include
  on first use and report generated keys to their `stdout`. Upgrade: remove the last argument from `md.New` calls.
