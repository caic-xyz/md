# Git model: host branches, container branches, and what each command does

`md` keeps two checkouts of one repository: yours on the host, and one inside
the container. They share nothing. Every transfer is an explicit Git push or
fetch over SSH, which is why a command that moves work between them names the
direction: `md push` writes into the container, `md pull` reads out of it.

## Branches on the host

`md` maps one or more of your branches into a container. The first one is the
primary: the container checks it out and its name goes into the container name.

Each mapped branch must have an upstream, because **the container branch is
configured to track the same upstream**. On start or revive, a missing host
branch is created by the `md start` CLI from the repository's cached default
remote branch and tracks that upstream. If that default is unavailable,
`md` reports the missing start point. The CLI also configures an existing branch
without an upstream to track that cached default, preserving its commits.
Configured upstreams are preserved. Synchronization and forking require the
mapped branches to exist and have upstreams.

A mapped branch may track another local branch through Git's `.` remote, and
`md` then mirrors that local branch into the container so the tracking resolves
there too. One case is refused: a non-primary mapped branch that tracks the
primary. `md fork` renames the primary, which would leave that branch tracking
a name the fork no longer has.

Per container, `md` adds two things to your checkout on the host:

- a Git remote named after the container, pointing at it over SSH;
- `refs/remotes/<container>/<branch>` for each mapped branch, holding what the
  container had at the last transfer. `md pull` integrates from these refs, so
  they are the record of what the host has seen.

`md pull` integrates container work into mapped branches, and `md fork` creates
new ones. Revive also recreates a deleted local upstream from the preserved
same-named container branch. It never moves an existing upstream or guesses a
start point when the container no longer has it.

## Branches in the container

The container's checkout is built by pushing into it, not by cloning from your
remote. It holds:

- the mapped branches, with the primary checked out;
- the same upstream, and the same effective push remote, on each mapped branch
  as its host branch has;
- every remote-tracking ref your host checkout had cached, and the tags
  selected by `--tags`;
- while a branch is being reset, `refs/md/incoming/<branch>`, an internal
  checkout seed containing the host branch's commit when no mirrored remote ref
  holds that exact commit; it is deleted after the reset succeeds;
- while a local upstream is being mirrored, `refs/md/incoming-upstreams/<branch>`,
  holding its incoming tip until the checkout has been replaced; it is deleted
  after the upstream update succeeds;
- `refs/md/sync/<branch>`, the integration point: the container commit most
  recently established in the host branch. This is what `md diff` compares
  against;
- your Git identity, so commits made in the container are attributed to you.
- the repository-local `core.hooksPath` when it is a relative path that stays
  within the repository, so its hooks run in the container too. Absolute,
  home-relative and repository-escaping hook paths are not transferred.

Several subtleties follow.

The mirrored remote refs make `git rebase origin/main` work inside the
container with no network and no credentials. Branch-based commands re-push
them from your checkout before doing their own work. Fetch on the host first
when a task needs the latest remote state.

The integration point is a ref, not a recorded commit ID, so it keeps its commit
reachable. An agent that amends, resets or rebases its branch does not destroy
the base of your next diff. The container's Git configuration also disables
pruning of unreachable objects, which trades a growing object store for the
same guarantee; container lifetimes are finite, so the leak is acceptable.

Ordinary operations do not delete old integration points, so a branch dropped
from the mapping leaves its ref behind. A fork is the exception: it deletes the
old primary name and records fresh integration points for the fork's mapped
branches.

Containers created by older versions may retain an unused synthetic `host`
remote and `refs/remotes/host/*`. Current commands neither read nor update that
state; it disappears when the container is purged and recreated.

## What each command does

### md start, md run

`md start` creates the container, pushes your mapped branches, cached remote
refs and selected tags into it, configures the remotes, upstreams and identity,
checks out the primary branch, and records an integration point per branch. On
the host it adds the container remote and creates any missing mapped branches
from the repository's cached default remote branch. Existing branches do not move.

For large repositories, `md` first
streams the host checkout's object store and temporary snapshot refs into the
newly initialized container repository without archive compression. The
ordinary push then transfers any missing objects and sets the current refs. `md`
removes the temporary refs after setup. Smaller repositories, shallow clones,
repositories using Git alternates, and containers without `tar` use the ordinary push
directly. `md start` and `md run` accept `-git-copy-min-bytes` to change this
threshold: `0` uses the default, `-1` disables copying, and `1`
includes every nonempty object store.

`md start` refuses a container that is already running and tells you to `ssh`
in. It revives a stopped one, without resetting its branches or its integration
points, so work in progress survives a stop.

`md run` provisions a temporary container the same way, runs a command, then
purges it. Whatever the command did is destroyed with the container unless you
pass `--apply-patch`, which pulls each repository back to the host first.

### md fork

`md fork` snapshots the source container's filesystem into an image and starts a
new container from it, so the fork inherits the source's work including
uncommitted changes. It then creates new host branches with the same upstreams,
renames the primary inside the fork, fetches every committed mapped branch tip
to the host, and records those tips as the fork's fresh integration points.
Therefore inherited committed work is already present in the new host branches
and does not appear in `md diff`; inherited uncommitted work still appears.

The source container is not modified. Each forked repository's primary branch
must have a new name; reusing any branch mapped by the source is refused. Its
non-primary mapped branches keep their existing names.

The new host branches are created before the fork's repository setup finishes,
so committed work has a host-side anchor while later steps run. If setup fails,
`md` removes the partial fork and rolls those branch changes back. A rollback
deletes a newly created branch or restores a pre-existing branch only while it
still points to the exact commit written by `md`; a concurrently moved branch
is preserved and reported instead.

### md push

`md push` overwrites the container with your host state. Before that it saves
the container's Git-visible work: it commits anything dirty, then checks whether
HEAD and every mapped branch are ancestors of their incoming host tips (HEAD is
compared with the primary branch's tip). When all are ancestors, including equal
tips, no backup is needed. Otherwise it creates `backup-<timestamp>` at the
container's HEAD and one `backup-<timestamp>-<n>-<branch>` per mapped branch.
Ignored untracked files are not committed and can be overwritten if the host branch tracks the same path.
The container's checked-out state is then replaced.

The mapped tips, cached remote refs, selected tags and local upstream tips
transfer in one push before the backup check. Local upstream tips go into
staging refs so a checked-out upstream cannot move HEAD before the check.
After backup handling, md resets the mapped branches, applies the staged local
upstream updates, and moves each integration point to the pushed commit. So `md diff` reports nothing immediately after a push.

It refuses to run when you have uncommitted changes on a mapped branch on the
host, since those would not reach the container.

### md pull

`md pull` brings the container's work into your branches. It commits the
container's pending changes first, with a message written by an AI provider
unless you pass `-no-describe`, fetches every mapped branch into
`refs/remotes/<container>/<branch>`, then integrates each host branch:

- fast-forward, when your branch is an ancestor of the container's;
- rebase, when you have commits the container does not;
- `reset --hard`, when the container rewrote history and your branch still
  points exactly at the old container tip. An untracked file that blocks a
  tracked path can be removed here;
- `rebase --onto`, when the container rewrote history and you also added
  commits on top of the old tip.

So `md pull` can rewrite host commit IDs. It refuses to start when the host has
staged or unstaged changes to tracked files, or when a rebase is in progress. It
does not reset container branches from host state. After every mapped branch is
integrated successfully, it updates the container's integration points. A
failed integration leaves them unchanged, so unapplied work remains visible.
It also updates the container's remote configuration and cached remote refs,
and commits pending container work before integrating it.

`md pull` also transfers the submodule commits that the pulled branches pin,
including commits that exist only in the container. It commits pending work in
each submodule initialized in the container, from the leaves up, so each
superproject commit records the new Gitlink. It then fetches every pinned
commit into the host's submodule store under
`refs/md/containers/<container>/submodule/pins/<commit>`, creating the store
when the host has not initialized the submodule yet. `md purge` deletes these
refs.

When a mapped branch is checked out on the host, the integration moves the host
worktree, and `md pull` then checks out those submodules, nested ones included,
as `git submodule update --init --no-fetch` would: each at the commit that the
new superproject checkout pins, on a detached HEAD. It initializes a submodule
the host has not initialized yet. It leaves a host submodule in place and says
so when its worktree has local changes or its HEAD is not the commit that the
previous superproject checkout pinned; the start-of-pull check for local
changes already refuses both unless the submodule is configured as ignored.
With any other branch, or a detached HEAD, checked out, `md pull` updates only
refs and checks out no submodule. Submodules not initialized in the container
are not transferred and not checked out. `md pull` moves no host submodule
branch; push a pinned commit from the host submodule to publish it.

Earlier md versions created that store as a bare repository, which `git
submodule update` cannot check out and which then breaks every host Git
command that recurses into submodules. `md diff`, `md pull`, `md push` and
`md purge` repair such a store before running Git on the host. When a failed
update left only a `.git` file in the submodule worktree, md removes it, so the
submodule can be checked out again.

Because that container commit runs in the repository checkout, it triggers the
repository's own `pre-commit` and `commit-msg` hooks. Pass `-no-verify` to
commit with `git commit --no-verify` instead, skipping both hooks. The flag
also applies to `md pull -all`.

A library caller that wants the host to take only what the container committed
can fetch without the commit step, with `Container.Fetch` and the zero
`FetchOpts`. The container's history and working tree then stay untouched, its
pending changes stay pending, and the exact fetched branch tips are returned.
Only the host's remote-tracking refs move; the integration points and host
branches do not.

### md diff

`md diff` reports the checked-out container branch's changes since its
integration point, including uncommitted and untracked files. `md diff -full`
reports the whole branch from its upstream merge base. A plain diff in a
submodule uses the superproject pin described below.

For branch comparisons, md first checks that every mapped branch still exists
on the host with the same upstream the container records. On a mismatch it
asks for `md pull` or `md push`, which reconfigure the container. Otherwise it
re-pushes the cached remote refs. Diff moves no branch on either side.

Two cases make the base something other than the last integration point, and
`md diff` says so on stderr:

- a branch created inside the container has no integration point, so the diff
  covers the whole branch;
- a branch moved onto a newer upstream carries the new upstream commits into the
  diff. Use `md diff -full` to see the branch against its upstream instead.

The second note fires when the upstream tip is reachable from the branch but not
from its integration point. A rebase that replays the upstream commits onto the
branch's own work produces new commit IDs, which that test cannot recognize, so
the note says the diff *may* include upstream commits rather than promising it.

An interrupted rebase leaves the container's HEAD detached. `md diff` then
recovers the branch being rebased from Git's rebase state, so it still compares
against that branch's integration point.

### md purge

`md purge` deletes the container with its checkouts. Only mapped repositories
synchronize with the host, so a repository that an agent cloned under
`/home/user/src` itself is lost. Before it purges a running container, `md
purge` lists such unmapped repositories directly in `/home/user/src` with
their uncommitted, untracked, unpushed, and stashed work, and refuses. For each
repository, it prints the `md pull` command that saves its work.
Pass `-f` to purge anyway. A stopped container is
purged without the check. Library callers get the same list from
[`Container.UnmappedRepos`](../container.go).

[`Container.FetchUnmapped`](../container.go) brings such a repository's work
to the host before a purge. It fetches the repository's local branches and
HEAD into a host repository that the caller chooses, by URL over the
container's SSH alias, without adding a remote. The refs land under
`refs/md/containers/<container>/unmapped/<directory>/`, as `heads/<branch>`
and `HEAD`, and each fetch force-updates them. `md purge` does not know which
host repositories received them, so the caller deletes them with
[`Container.RemoveUnmappedRefs`](../container.go).

### md pull of an unmapped repository

Run `md pull` in a host checkout of the same repository. When no container
maps that checkout, md looks in every running container for
`/home/user/src/<name>`, where `<name>` is the checkout's directory name;
`-unmapped <name>` overrides it and a container name argument selects the
container. md commits the repository's pending changes, fetches it with
`Container.FetchUnmapped`, then creates or fast-forwards the local branches
`<container>/<branch>`, plus `<container>/detached` when the container's HEAD
is detached. It never rewrites one of these branches or moves a checked-out
one, and it deletes the `refs/md/` refs afterwards. When the container
repository is a shallow clone whose base commit the checkout lacks, md fetches
the checkout's default remote and retries once.

## Operating on a submodule

Run `md diff`, `md pull`, or `md push` inside an initialized submodule, or
select it with `-repo=/path/to/submodule`. md finds the container through the
submodule's superprojects, including nested submodules, and uses the same
relative checkout path inside it. Submodule names need not match their paths.
The submodule must already have been initialized in the container.

The enclosing mapped repository's current branch selects the container.
If several containers match, md reports them so you can disambiguate.

Plain `md diff` compares the container submodule's working tree, including
untracked files, against the commit pinned in the immediate host
superproject's `HEAD`. It works with a detached HEAD or a local branch with
no upstream. Staging a gitlink change leaves the comparison base at the
committed pin until the superproject commit changes. If the pin is missing
in the container, md transfers it from the host submodule.

`md pull`, `md push`, and `md diff -full` use the host submodule's current
local branch and upstream. Use `-branch=<submodule-branch>` to select another
local branch, including when host HEAD is detached. A diff with an explicit
`-branch` uses the branch comparison rules above.

Provisioning transfers each available submodule's local branches, cached
remote-tracking refs, selected tags, remotes, and branch upstream/push
configuration. Checkout uses the superproject's gitlink and requires no remote
network access. Nested modules and names differing from checkout paths follow
the same rules. A checkout failure aborts provisioning.

The first branch-based operation configures the host-side submodule transport.
Each transferred branch has its own integration point. For a branch-based
diff, detached container work uses the submodule HEAD checked out by container
provisioning or advanced by a direct submodule push or pull. Containers
created by an older md version must be recreated to establish these integration
points for branch-based operations. `md pull` attaches detached container HEAD
to the selected branch before committing and integrating its work, provided
that branch is an ancestor of HEAD. Otherwise pull asks you to preserve the detached
work and cherry-pick or merge it onto the selected branch. A successful push or pull
advances the submodule's integration point independently of its superproject.
Purging the container removes its submodule transport remotes too.
Commit the changed gitlink in the superproject separately when needed.

`-all` operates on the container's explicitly mapped repositories. It
integrates no submodule branches; it only transfers their pinned commits.

Library callers can select an initialized descendant with
[`RepoTarget`](../container.go). Its integration point belongs to the selected
submodule branch.

Library callers can inspect initialized modules with
[`Container.DiscoverSubmodules`](../container.go). Each node's `GitlinkPath`
is relative to its immediate superproject. For example, the node for
`vendor/lib/deps/parser` uses `deps/parser` when its parent is `vendor/lib`.
Use `ParentFirst` to visit the topology or `ChildrenFirst` to roll changes
into each superproject after visiting its descendants. Both iterators yield
paths relative to the mapped repository.

[`Container.FetchRecursive`](../container.go) returns the mapped branch
tips, initialized submodule HEADs, and the Gitlinks it verified in specific
fetched parent commits. A submodule's HEAD can differ from the commit pinned
by one or more fetched branches. With `FetchOpts.Commit`, md commits changes
from the leaves up, preserving detached submodule HEADs. Callers that
publish commits should walk the Gitlinks in the commits they publish, which
can also include uninitialized submodules.
