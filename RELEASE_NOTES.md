# Pending md release notes

- `md stop`, the stop before `md fork`, and runtime shutdown return immediately instead of waiting 10 seconds for the
  runtime to kill the container. Containers created by an earlier md keep the old entrypoint and still wait; recreate
  them to get the fix.
- Library: `Container.FetchUnmapped` fetches an unmapped repository's branches and HEAD into a caller-chosen host repository under `refs/md/containers/<container>/unmapped/<directory>/`; `Container.RemoveUnmappedRefs` deletes them.
- `md purge` refuses to purge a container that holds unmapped repositories, even clean ones, and prints for each the `md pull` command that saves its work. `-f` purges anyway; `-force` is an alias.
- `md pull`, run in a checkout that no container maps, commits and fetches the repository of the same directory name that an agent cloned under `/home/user/src` onto local `<container>/<branch>` branches. `-unmapped <name>` and a container name argument select another one.
- Changing the cache set, SSH keys, or mount targets no longer reinstalls coding agents: the specialized image build
  reuses the agent layer from the builder cache. Agents are refreshed when the base image or md's container scripts
  change, and when a library caller forces a warmup (`WarmupOpts.Force`).
