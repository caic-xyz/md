// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Container lifecycle, configuration, Git synchronization, and unmapped repository detection and fetch.

package md

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"log/slog"
	"maps"
	"math/big"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/maruel/genai"
	"golang.org/x/sync/errgroup"
	"golang.org/x/term"

	"github.com/caic-xyz/md/containers"
	"github.com/caic-xyz/md/git"
)

// DefaultBaseImage is the base image used when none is specified.
const DefaultBaseImage = "ghcr.io/caic-xyz/md-user"

// ErrDiffFound is returned by [Container.Diff] when its Git arguments request an
// exit status for differences and at least one difference is found.
var ErrDiffFound = errors.New("differences found")

// ErrUnmappedShallow is returned by [Container.FetchUnmapped] when the
// container repository is a shallow clone whose base commit the host
// repository lacks, so Git refused its refs. Fetching the host repository's
// origin usually provides that commit; otherwise run git fetch --unshallow in
// the container repository.
var ErrUnmappedShallow = errors.New("the host lacks the base commit of the shallow container clone")

const (
	// gitDiffCommand reserves this remote exit status so Container.Diff can
	// distinguish differences from command failures, including failures that
	// happen to exit with Git's ordinary difference status of 1.
	diffFoundSSHExitCode          = 79
	maxPushRefspecBytes           = 16 * 1024
	maxConcurrentRepoProvisioning = 4
)

var repoProvisionSlots = make(chan struct{}, maxConcurrentRepoProvisioning)

// Values for the "md.image_type" label, which tags md-built images with their
// role so they can be found for pruning, including after they are untagged.
const (
	// imageTypeSpecialized marks a per-user specialized image built on top of a
	// base image with SSH keys and caches baked in (md-specialized-<hash>).
	imageTypeSpecialized = "specialized"
	// imageTypeForkSnapshot marks a transient snapshot committed from a running
	// container to launch a fork. It is untagged once the fork starts, leaving a
	// dangling image discoverable only by this label.
	imageTypeForkSnapshot = "fork-snapshot"
)

// mdSourceURL is the org.opencontainers.image.source label of the md-root and
// md-user images published from rsc/root/Dockerfile and rsc/user/Dockerfile.
// Images built from them inherit it.
const mdSourceURL = "https://github.com/caic-xyz/md"

const (

	// containerHomeDir is the container user's home directory.
	containerHomeDir = "/home/user"
	// The image builds user as the conventional first regular Linux account at
	// 1000:1000. Rootless Podman maps the host user to this container identity;
	// these values are independent of the host user's UID and GID. Other
	// runtimes that match the host identity move the account in the specialized
	// build; see resolveUserIdentity.
	containerUserUID = 1000
	containerUserGID = 1000

	// start.sh starts sshd last, after the requested capabilities such as the
	// desktop and Tailscale.
	containerSSHReadyTimeout        = 2 * time.Minute
	containerSSHCommandRetryTimeout = 30 * time.Second

	// noOptionalLocks keeps the rest of a container script from taking index locks
	// that Git can do without. "git add" and "git diff" run "git status" in each
	// submodule, which otherwise refreshes its index under index.lock and makes a
	// concurrent commit of the agent there fail.
	noOptionalLocks = "export GIT_OPTIONAL_LOCKS=0"

	revokeSudoCommand = `if id -nG user | tr ' ' '\n' | grep -qx sudo; then
	deluser user sudo >/dev/null 2>&1 || true
fi
if id -nG user | tr ' ' '\n' | grep -qx sudo; then
	echo "user remains in sudo group"
	exit 1
fi
passwd -l user >/dev/null`

	// gitBaseRefCommand resolves base_ref and diff_base_ref for container diffs.
	// It resolves the current upstream, falls back to the upstream of the branch
	// recorded by an in-progress rebase, supports the legacy base branch, then
	// uses the merge-base with HEAD for diff_base_ref when possible.
	gitBaseRefCommandPrefix = `if ! base_ref=$(git rev-parse --abbrev-ref --symbolic-full-name '@{upstream}' 2>/dev/null); then
	base_ref=
fi
if [ -z "$base_ref" ]; then
	for rebase_head in "$(git rev-parse --git-path rebase-merge/head-name)" "$(git rev-parse --git-path rebase-apply/head-name)"; do
		if [ -s "$rebase_head" ]; then
			head_ref=$(cat "$rebase_head")
			base_ref=$(git for-each-ref --format='%(upstream:short)' "$head_ref")
			break
		fi
	done
fi
if [ -z "$base_ref" ] && git rev-parse --verify --quiet base >/dev/null; then
	base_ref=base
fi
if [ -z "$base_ref" ]; then
`
	gitBaseRefCommandSuffix = `fi
diff_base_ref=$base_ref
if merge_base=$(git merge-base HEAD "$base_ref" 2>/dev/null) && [ -n "$merge_base" ]; then
	diff_base_ref=$merge_base
fi`

	// containerSyncRefPrefix namespaces the container-side ref recording the
	// container commit most recently integrated into or established as the
	// mapped host branch. This is the base "md diff" reports from by default.
	//
	// Start and Push write these from host branch refs; Pull writes the exact
	// container commits it integrated. Fetch deliberately leaves them unchanged.
	// Git keeps the commits reachable, so the base survives the agent amending,
	// resetting or rebasing the branch afterwards. The refs live outside
	// refs/heads/, so they are neither branches nor matched by mapped branch
	// refspecs. They are separate from refs/md/incoming, which temporarily names
	// host branch tips used to seed container branches.
	containerSyncRefPrefix     = "refs/md/sync/"
	containerIncomingRefPrefix = "refs/md/incoming/"

	// Local upstream tips wait here until backup checks and checkout finish.
	containerIncomingUpstreamRefPrefix = "refs/md/incoming-upstreams/"

	// containerSubmoduleHeadRef retains the transferred host module HEAD for
	// later offline checkouts, even after the container switches branches.
	// Setup updates it; it intentionally survives submodule checkout.
	containerSubmoduleHeadRef = "refs/md/submodule-head"
	// Missing host superproject pins are copied into the container under one
	// ref per commit, retained for the lifetime of the container.
	containerSubmoduleDiffRefPrefix = "refs/md/diff-base/"
)

func gitBaseRefCommand() string {
	return gitBaseRefCommandPrefix + "\techo 'no upstream branch configured' >&2\n\texit 128\n" + gitBaseRefCommandSuffix
}

// gitIntegrationBaseRefCommand resolves diff_base_ref to the container commit
// most recently integrated into or established as the mapped host branch,
// which is what "md diff" reports by default.
//
// It falls back to gitDiffBaseRefCommand when that branch has no recorded sync
// point, as happens on a branch the agent created itself.
//
// Both cases report the base they chose on stderr. quiet drops those notes, as
// "git diff --quiet" asks for no output at all.
func gitIntegrationBaseRefCommand(primaryBranch, defaultRemote, defaultBranch string, quiet, submodule bool) string {
	// The upstream tip being reachable from HEAD but not from the integration
	// point means the branch moved onto upstream commits the point predates, so
	// the diff spans them. Replayed copies of those commits keep distinct
	// object IDs and stay undetected, hence "may".
	rebasedNote := `	upstream_ref=$(git rev-parse --abbrev-ref --symbolic-full-name '@{upstream}' 2>/dev/null) || upstream_ref=
	if [ -n "$upstream_ref" ] && git merge-base --is-ancestor "$upstream_ref" HEAD 2>/dev/null && ! git merge-base --is-ancestor "$upstream_ref" "$integration_base" 2>/dev/null; then
		echo 'note: the branch moved onto a newer upstream since its last host integration, so this diff may also show upstream commits; use md diff -full for the whole branch.' >&2
	fi
`
	missingNote := "\t" + `if [ -n "$current_branch" ]; then echo "note: branch \"$current_branch\" has no recorded host integration point, so this diff shows the whole branch." >&2; fi` + "\n"
	if quiet {
		rebasedNote = ""
		missingNote = ""
	}
	detachedFallback := ""
	if submodule {
		detachedFallback = "if [ -z \"$current_branch\" ]; then current_branch=HEAD; fi\n"
	}
	// An interrupted rebase leaves HEAD detached, so recover the branch being
	// rebased the way gitBaseRefCommandPrefix recovers its upstream. Without
	// this the integration point is missed for exactly the branch the agent is
	// rewriting.
	return `current_branch=$(git branch --show-current)
if [ -z "$current_branch" ]; then
	for rebase_head in "$(git rev-parse --git-path rebase-merge/head-name)" "$(git rev-parse --git-path rebase-apply/head-name)"; do
		if [ -s "$rebase_head" ]; then
			rebase_branch=$(cat "$rebase_head")
			current_branch=${rebase_branch#refs/heads/}
			break
		fi
	done
fi
` + detachedFallback + `integration_base=
if [ -n "$current_branch" ]; then
	integration_base=$(git rev-parse --verify -q "` + containerSyncRefPrefix + `$current_branch") || integration_base=
fi
if [ -n "$integration_base" ]; then
	diff_base_ref=$integration_base
` + rebasedNote + `else
` + gitDiffBaseRefCommand(primaryBranch, defaultRemote, defaultBranch, submodule) + `
` + missingNote + `fi`
}

func gitDiffBaseRefCommand(primaryBranch, defaultRemote, defaultBranch string, submodule bool) string {
	primaryBranchRef := shellQuote(primaryBranch)
	primaryBranchCommand := shellQuote(primaryBranch)
	defaultBranchCommand := shellQuote(defaultRemote + "/" + defaultBranch)
	prefix := gitBaseRefCommandPrefix
	if submodule {
		prefix = "base_ref=$(git rev-parse --abbrev-ref --symbolic-full-name '@{upstream}' 2>/dev/null) || base_ref=\n" +
			"if [ -z \"$base_ref\" ]; then base_ref=$(git for-each-ref --format='%(upstream:short)' " + shellQuote("refs/heads/"+primaryBranch) + "); fi\nif [ -z \"$base_ref\" ]; then\n"
	}
	return prefix + `	current_branch=$(git branch --show-current)
	if [ -z "$current_branch" ]; then
		echo 'cannot run md diff: HEAD is detached and has no upstream branch configured' >&2
		echo ` + shellQuote("Switch to the container's primary branch: git switch "+primaryBranchCommand) + ` >&2
	elif [ "$current_branch" = ` + primaryBranchRef + ` ]; then
		echo ` + shellQuote(`primary branch "`+primaryBranch+`" has no upstream branch configured`) + ` >&2
		echo ` + shellQuote("Configure it: git branch --set-upstream-to="+defaultBranchCommand+" "+primaryBranchCommand) + ` >&2
	else
		echo "current branch \"$current_branch\" has no upstream branch configured" >&2
		echo 'md diff compares the checked-out branch with its upstream.' >&2
		echo ` + shellQuote(`The container's primary branch is "`+primaryBranch+`".`) + ` >&2
		echo ` + shellQuote("Either switch back: git switch "+primaryBranchCommand) + ` >&2
		echo ` + shellQuote("Or configure this branch: git branch --set-upstream-to="+primaryBranchCommand) + ` >&2
	fi
	exit 128
` + gitBaseRefCommandSuffix
}

var forkSnapshotEnvKeys = [...]string{
	"MD_DISPLAY",
	"MD_HOST_GID",
	"MD_HOST_UID",
	"MD_SUDO_PASSWORD",
	"MD_TAILSCALE",
	// TODO: Rename TAILSCALE_AUTHKEY with an MD_ prefix so fork snapshots
	// can clear all MD_* runtime control env values generically.
	"TAILSCALE_AUTHKEY",
}

// Repo describes a git repository to push into a container.
type Repo struct {
	// GitRoot is the absolute path to the git repository root on the host.
	GitRoot string `json:"git_root"`
	// Branches lists the git branches to push into the container.
	// Branches[0] is the primary branch (checked out in the working tree,
	// used for container naming). Branches[1:] are also available as local
	// branches. Each branch tracks the same upstream as its host branch.
	Branches []string `json:"branches"`
	// ContainerPath is the absolute destination path inside the
	// container, e.g. "/home/user/src/github/caic". When empty,
	// populateContainerPath fills it from [filepath.Base](GitRoot).
	// When two repos share the same basename, resolveContainerPaths
	// disambiguates using relative paths from /home/user/src.
	// Callers may set it explicitly to override.
	ContainerPath string `json:"container_path,omitempty"`
	// Remotes lists the host remotes whose cached branches are mirrored into the container.
	Remotes []string `json:"remotes,omitempty"`
	// TagRegexp selects host tags to mirror into the container. Empty selects no tags.
	TagRegexp string `json:"tag_regexp,omitempty"`
	// DefaultRemote is the host's default git remote. When empty, the upstream
	// remote tracked by local main or master takes precedence over origin.
	DefaultRemote string `json:"default_remote,omitempty"`
	// DefaultBranch is the default branch for DefaultRemote.
	DefaultBranch string `json:"default_branch,omitempty"`

	submodule bool
}

// UnmarshalJSON decodes Repo, including legacy persisted labels.
func (r *Repo) UnmarshalJSON(data []byte) error {
	type repoJSON Repo
	var raw repoJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*r = Repo(raw)
	if r.ContainerPath == "" {
		var legacy struct {
			MountedPath string `json:"mounted_path"`
		}
		if err := json.Unmarshal(data, &legacy); err != nil {
			return err
		}
		r.ContainerPath = legacy.MountedPath
	}
	if len(r.Branches) == 0 {
		// TODO: Remove legacy branch label support by 2026-09-01.
		var legacy struct {
			Branch string `json:"branch"`
		}
		if err := json.Unmarshal(data, &legacy); err != nil {
			return err
		}
		if legacy.Branch != "" {
			r.Branches = []string{legacy.Branch}
		}
	}
	return nil
}

// Validate returns an error for invalid repo fields.
func (r *Repo) Validate() error {
	r.populateContainerPath()
	r.ContainerPath = ResolveContainerPath(r.ContainerPath)
	if r.GitRoot == "" {
		return errors.New("Repo.GitRoot is empty")
	}
	if len(r.Branches) == 0 {
		return errors.New("Repo.Branches is empty")
	}
	for i, remote := range r.Remotes {
		if remote == "" {
			return errors.New("Repo.Remotes contains an empty remote")
		}
		if strings.ContainsFunc(remote, unicode.IsSpace) {
			return fmt.Errorf("Repo.Remotes contains remote %q with whitespace", remote)
		}
		if slices.Contains(r.Remotes[i+1:], remote) {
			return fmt.Errorf("Repo.Remotes contains duplicate remote %q", remote)
		}
	}
	if len(r.Remotes) != 0 && r.DefaultRemote != "" && !slices.Contains(r.Remotes, r.DefaultRemote) {
		return fmt.Errorf("Repo.DefaultRemote %q is not in Repo.Remotes", r.DefaultRemote)
	}
	if r.TagRegexp != "" {
		if _, err := regexp.Compile(r.TagRegexp); err != nil {
			return fmt.Errorf("Repo.TagRegexp contains invalid tag regexp %q: %w", r.TagRegexp, err)
		}
	}
	for i, branch := range r.Branches {
		if branch == "" {
			return errors.New("Repo.Branches contains an empty branch")
		}
		if strings.ContainsFunc(branch, unicode.IsSpace) {
			return fmt.Errorf("Repo.Branches contains branch %q with whitespace", branch)
		}
		if slices.Contains(r.Branches[i+1:], branch) {
			return fmt.Errorf("Repo.Branches contains duplicate branch %q", branch)
		}
	}
	if r.ContainerPath == "" {
		return errors.New("Repo.ContainerPath could not be determined from GitRoot")
	}
	if !path.IsAbs(r.ContainerPath) {
		return fmt.Errorf("Repo.ContainerPath must be an absolute POSIX path, got %q", r.ContainerPath)
	}
	return nil
}

// ResolveDefaults populates Remotes, DefaultRemote, and DefaultBranch if not already set.
// It reads the host checkout without modifying its refs or configuration.
func (r *Repo) ResolveDefaults(ctx context.Context, logger *slog.Logger) error {
	return r.resolveDefaults(ctx, logger, nil)
}

// resolveDefaults reuses tracking already validated by the current operation.
func (r *Repo) resolveDefaults(ctx context.Context, logger *slog.Logger, upstreams map[string]branchUpstreamSpec) error {
	g := &git.Checkout{Root: r.GitRoot, Logger: logger}
	if len(r.Remotes) == 0 && r.DefaultRemote == "" {
		if err := r.resolveRemotes(ctx, logger, ""); err != nil {
			return err
		}
	}
	var upstreamEvidenceErr error
	if r.DefaultRemote == "" {
		// A local default branch's upstream is stronger evidence of the
		// canonical remote than the conventional "origin", especially for forks.
		for _, branch := range []string{"main", "master"} {
			spec, known := upstreams[branch]
			remote := spec.remote
			if !known {
				var err error
				remote, _, _, err = r.branchUpstream(ctx, logger, branch)
				if err != nil {
					upstreamEvidenceErr = errors.Join(upstreamEvidenceErr, fmt.Errorf("read upstream for default branch %q: %w", branch, err))
					continue
				}
			}
			if remote != "" && remote != "." && slices.Contains(r.Remotes, remote) {
				r.DefaultRemote = remote
				break
			}
		}
	}
	if r.DefaultRemote == "" {
		switch {
		case len(r.Remotes) == 1:
			r.DefaultRemote = r.Remotes[0]
		case slices.Contains(r.Remotes, "origin"):
			r.DefaultRemote = "origin"
		default:
			return errors.Join(fmt.Errorf("multiple remotes and no %q", "origin"), upstreamEvidenceErr)
		}
	}
	if len(r.Remotes) == 0 {
		// Repo labels created before Remotes was added only recorded the default.
		r.Remotes = []string{r.DefaultRemote}
	}
	// Legacy labels did not record all remotes. Recover the remotes needed by
	// mapped branches so triangular upstream/push configuration keeps working.
	for _, branch := range r.Branches {
		if spec, known := upstreams[branch]; known {
			for _, remote := range []string{spec.remote, spec.pushRemote} {
				if remote != "" && remote != "." && !slices.Contains(r.Remotes, remote) {
					r.Remotes = append(r.Remotes, remote)
				}
			}
			continue
		}
		remote, _, ok, err := r.branchUpstream(ctx, logger, branch)
		if err != nil {
			// Mapped-branch validation reports malformed upstream metadata with
			// repository-default repair guidance after defaults are resolved.
			continue
		}
		if ok && remote != "." && !slices.Contains(r.Remotes, remote) && !r.isMDTransportRemote(ctx, g, remote) {
			r.Remotes = append(r.Remotes, remote)
		}
		pushRemote, err := r.branchPushRemote(ctx, logger, branch)
		if err != nil {
			return err
		}
		if pushRemote != "" && pushRemote != "." && !slices.Contains(r.Remotes, pushRemote) && !r.isMDTransportRemote(ctx, g, pushRemote) {
			r.Remotes = append(r.Remotes, pushRemote)
		}
	}
	if r.DefaultBranch == "" {
		branch, err := g.DefaultBranch(ctx, r.DefaultRemote)
		if err != nil {
			return err
		}
		r.DefaultBranch = branch
	}
	return nil
}

// resolveRemotes records external remotes, excluding the named remote and any
// md container transport remote that targets this repository's mounted path.
func (r *Repo) resolveRemotes(ctx context.Context, logger *slog.Logger, excludedRemote string) error {
	g := &git.Checkout{Root: r.GitRoot, Logger: logger}
	remotes, err := g.Remotes(ctx)
	if err != nil {
		return err
	}
	r.Remotes = r.Remotes[:0]
	for _, remote := range remotes {
		if remote == excludedRemote {
			continue
		}
		if r.isMDTransportRemote(ctx, g, remote) {
			continue
		}
		r.Remotes = append(r.Remotes, remote)
	}
	return nil
}

// isMDTransportRemote reports whether remote is an md SSH transport targeting
// this repository. URL lookup errors return false because retaining an unknown
// remote is safer than discarding potentially useful cached refs or legacy
// configuration.
func (r *Repo) isMDTransportRemote(ctx context.Context, g *git.Checkout, remote string) bool {
	if remote == "" || remote == "." {
		return false
	}
	remoteURL, err := g.RunGit(ctx, "remote", "get-url", remote)
	return err == nil && remoteURL == "user@"+remote+":"+r.ContainerPath
}

// populateContainerPath sets ContainerPath from GitRoot if not already set.
func (r *Repo) populateContainerPath() {
	if r.ContainerPath == "" {
		r.ContainerPath = "/home/user/src/" + strings.TrimSuffix(filepath.Base(r.GitRoot), ".git")
	}
}

// containerTagRefspecs returns push refspecs for host tags selected by
// TagRegexp. An empty TagRegexp selects no tags and avoids invoking Git.
func (r *Repo) containerTagRefspecs(ctx context.Context, logger *slog.Logger) ([]string, error) {
	if r.TagRegexp == "" {
		return nil, nil
	}
	out, err := (&git.Checkout{Root: r.GitRoot, Logger: logger}).RunGit(ctx, "tag", "--list")
	if err != nil {
		return nil, err
	}
	return tagRefspecs(r.TagRegexp, out)
}

func (r *Repo) containerSyncRefspecs(ctx context.Context, logger *slog.Logger, upstreams map[string]branchUpstreamSpec) ([]string, error) {
	// Mirror every cached branch for the remotes that existed when the container
	// was created. This makes remote branches usable even when the container
	// cannot access the remote itself.
	if err := r.resolveDefaults(ctx, logger, upstreams); err != nil {
		return nil, fmt.Errorf("sync remote branches: %w", err)
	}
	g := &git.Checkout{Root: r.GitRoot, Logger: logger}
	refspecs := []string{}
	for _, remote := range r.Remotes {
		branches, err := g.ListBranches(ctx, remote)
		if err != nil {
			return nil, fmt.Errorf("list branches for remote %q: %w", remote, err)
		}
		for _, branch := range branches {
			ref := remoteTrackingRef(remote, branch[0])
			refspecs = appendUniqueRefspecs(refspecs, ref+":"+ref)
		}
	}
	for _, branch := range r.Branches {
		spec, known := upstreams[branch]
		if !known {
			var err error
			spec.remote, spec.branch, err = r.requiredMappedBranchUpstream(ctx, logger, branch)
			if err != nil {
				return nil, err
			}
		}
		if spec.remote != "." || slices.Contains(r.Branches, spec.branch) {
			continue
		}
		upstreamRef := "refs/heads/" + spec.branch
		exists, err := g.RefExists(ctx, upstreamRef)
		if err != nil {
			return nil, fmt.Errorf("check local upstream for mapped branch %q: %w", branch, err)
		}
		if !exists {
			return nil, r.upstreamRepairError(ctx, g, branch, fmt.Sprintf("mapped host branch %q tracks missing local branch %q", branch, spec.branch))
		}
		refspecs = appendUniqueRefspecs(refspecs, upstreamRef+":"+upstreamRef)
	}
	tagRefspecs, err := r.containerTagRefspecs(ctx, logger)
	if err != nil {
		return nil, fmt.Errorf("select tags: %w", err)
	}
	refspecs = appendUniqueRefspecs(refspecs, tagRefspecs...)

	// A repository can record a default branch that exists only as a local
	// branch. Preserve the historical fallback for that case.
	src, ok, err := defaultBranchPushSource(ctx, r)
	if err != nil {
		return nil, fmt.Errorf("sync default branch %q: %w", r.DefaultBranch, err)
	}
	if ok {
		refspecs = appendUniqueRefspecs(refspecs, src+":"+remoteTrackingRef(r.DefaultRemote, r.DefaultBranch))
	}
	return refspecs, nil
}

// resolveContainerBranchBase chooses the ref that should seed branch inside the
// container and the destination ref to push into the container remote.
//
// It prefers the branch's configured upstream when it matches the local branch,
// then the default remote's same-named tracking branch, and finally the local
// branch via refs/md/incoming when the local branch contains unpushed commits.
func (r *Repo) resolveContainerBranchBase(ctx context.Context, logger *slog.Logger, branch string) (containerBranchBase, error) {
	g := &git.Checkout{Root: r.GitRoot, Logger: logger}
	localRef := "refs/heads/" + branch
	localCommit, err := g.RevParse(ctx, localRef)
	if err != nil {
		return containerBranchBase{}, err
	}
	pushRemote, err := r.branchPushRemote(ctx, logger, branch)
	if err != nil {
		return containerBranchBase{}, err
	}
	if r.isMDTransportRemote(ctx, g, pushRemote) {
		pushRemote = ""
	}
	remote, upstreamBranch, err := r.requiredMappedBranchUpstream(ctx, logger, branch)
	if err != nil {
		return containerBranchBase{}, err
	}
	base := containerBranchBase{
		branch:         branch,
		upstreamRemote: remote,
		upstreamBranch: upstreamBranch,
		pushRemote:     pushRemote,
	}
	if remote != "." {
		remoteRef := remoteTrackingRef(remote, upstreamBranch)
		if remoteCommit, err := g.RevParse(ctx, remoteRef); err == nil && remoteCommit == localCommit {
			base.source = remoteRef
			base.ref = remote + "/" + upstreamBranch
			base.destination = remoteRef
			return base, nil
		}
	}
	remoteRef := remoteTrackingRef(r.DefaultRemote, branch)
	if remoteCommit, err := g.RevParse(ctx, remoteRef); err == nil && remoteCommit == localCommit {
		base.source = remoteRef
		base.ref = r.DefaultRemote + "/" + branch
		base.destination = remoteRef
		return base, nil
	}
	base.source = localRef
	base.ref = containerIncomingRefPrefix + branch
	base.destination = containerIncomingRefPrefix + branch
	return base, nil
}

// branchUpstream returns branch's configured upstream remote and branch name.
//
// ok is false when branch has no upstream. An error is returned when git reports
// malformed upstream metadata.
func (r *Repo) branchUpstream(ctx context.Context, logger *slog.Logger, branch string) (remote, upstreamBranch string, ok bool, err error) {
	g := &git.Checkout{Root: r.GitRoot, Logger: logger}
	values, err := gitConfigValues(ctx, g, "branch."+branch+".remote", "branch."+branch+".merge")
	if err != nil {
		return "", "", false, err
	}
	remote, remoteRef := values[0], values[1]
	if remote == "" && remoteRef == "" {
		return "", "", false, nil
	}
	if remote == "" || remoteRef == "" {
		return "", "", false, fmt.Errorf("incomplete upstream configuration for branch %q", branch)
	}
	upstreamBranch, ok = strings.CutPrefix(remoteRef, "refs/heads/")
	if !ok || upstreamBranch == "" {
		return "", "", false, fmt.Errorf("invalid upstream ref for branch %q: %q", branch, remoteRef)
	}
	return remote, upstreamBranch, true, nil
}

func (r *Repo) requiredMappedBranchUpstream(ctx context.Context, logger *slog.Logger, branch string) (remote, upstreamBranch string, err error) {
	g := &git.Checkout{Root: r.GitRoot, Logger: logger}
	exists, err := g.RefExists(ctx, "refs/heads/"+branch)
	if err != nil {
		return "", "", fmt.Errorf("checking mapped host branch %q: %w", branch, err)
	}
	if !exists {
		problem := fmt.Sprintf("mapped host branch %q no longer exists", branch)
		if command, reason, ok := r.defaultBranchCommand(ctx, g, branch); ok {
			return "", "", fmt.Errorf("%s; recreate it from the repository default with: %s", problem, command)
		} else {
			return "", "", fmt.Errorf("%s; cannot derive a safe start point because %s; choose a start point and recreate the branch before using md", problem, reason)
		}
	}
	remote, upstreamBranch, ok, err := r.branchUpstream(ctx, logger, branch)
	if err != nil {
		return "", "", r.upstreamRepairError(ctx, g, branch, err.Error())
	}
	if !ok {
		return "", "", r.upstreamRepairError(ctx, g, branch, fmt.Sprintf("mapped host branch %q has no upstream", branch))
	}
	if r.isMDTransportRemote(ctx, g, remote) {
		return "", "", r.upstreamRepairError(ctx, g, branch, fmt.Sprintf("mapped host branch %q tracks md container remote %q", branch, remote))
	}
	if len(r.Branches) > 1 && branch != r.Branches[0] && remote == "." && upstreamBranch == r.Branches[0] {
		return "", "", r.upstreamRepairError(ctx, g, branch, fmt.Sprintf("mapped host branch %q tracks primary branch %q locally", branch, r.Branches[0]))
	}
	return remote, upstreamBranch, nil
}

func (r *Repo) usableDefaultUpstream(ctx context.Context, g *git.Checkout) (upstream, reason string, ok bool) {
	if r.DefaultRemote == "" || r.DefaultBranch == "" {
		return "", "the repository default is incomplete", false
	}
	remotes, err := g.Remotes(ctx)
	if err != nil {
		return "", fmt.Sprintf("configured remotes could not be read: %v", err), false
	}
	if !slices.Contains(remotes, r.DefaultRemote) {
		return "", fmt.Sprintf("the recorded default remote %q is not configured", r.DefaultRemote), false
	}
	upstream = r.DefaultRemote + "/" + r.DefaultBranch
	exists, err := g.RefExists(ctx, remoteTrackingRef(r.DefaultRemote, r.DefaultBranch))
	if err != nil {
		return "", fmt.Sprintf("the default remote-tracking branch %q could not be checked: %v", upstream, err), false
	}
	if !exists {
		return "", fmt.Sprintf("the default remote-tracking branch %q does not exist", upstream), false
	}
	return upstream, "", true
}

func (r *Repo) defaultBranchCommand(ctx context.Context, g *git.Checkout, branch string) (command, reason string, ok bool) {
	upstream, reason, ok := r.usableDefaultUpstream(ctx, g)
	if !ok {
		return "", reason, false
	}
	command = shellQuoteArgs([]string{"git", "-C", r.GitRoot, "branch", "--track", branch, upstream})
	return command, "", true
}

func (r *Repo) upstreamRepairError(ctx context.Context, g *git.Checkout, branch, problem string) error {
	upstream, reason, ok := r.usableDefaultUpstream(ctx, g)
	if !ok {
		return fmt.Errorf("%s; cannot derive a safe upstream because %s; choose a remote branch and configure it as the upstream before using md", problem, reason)
	}
	command := shellQuoteArgs([]string{"git", "-C", r.GitRoot, "branch", "--set-upstream-to=" + upstream, branch})
	return fmt.Errorf("%s; to track the repository default %q instead, run: %s", problem, upstream, command)
}

func (r *Repo) validateMappedBranchUpstreams(ctx context.Context, logger *slog.Logger) error {
	for _, branch := range r.Branches {
		if _, _, err := r.requiredMappedBranchUpstream(ctx, logger, branch); err != nil {
			return err
		}
	}
	return nil
}

type branchUpstreamSpec struct {
	remote     string
	branch     string
	pushRemote string
}

func (r *Repo) mappedBranchUpstreamSpec(ctx context.Context, logger *slog.Logger, branch string) (branchUpstreamSpec, error) {
	remote, upstreamBranch, err := r.requiredMappedBranchUpstream(ctx, logger, branch)
	if err != nil {
		return branchUpstreamSpec{}, err
	}
	pushRemote, err := r.branchPushRemote(ctx, logger, branch)
	if err != nil {
		return branchUpstreamSpec{}, fmt.Errorf("reading push remote for mapped branch %q: %w", branch, err)
	}
	// requiredMappedBranchUpstream already rejected an md transport remote.
	if pushRemote != remote && r.isMDTransportRemote(ctx, &git.Checkout{Root: r.GitRoot, Logger: logger}, pushRemote) {
		pushRemote = ""
	}
	return branchUpstreamSpec{remote: remote, branch: upstreamBranch, pushRemote: pushRemote}, nil
}

func (r *Repo) resolveForkUpstreams(ctx context.Context, logger *slog.Logger) (map[string]branchUpstreamSpec, error) {
	upstreams := make(map[string]branchUpstreamSpec, len(r.Branches))
	for _, branch := range r.Branches {
		spec, err := r.mappedBranchUpstreamSpec(ctx, logger, branch)
		if err != nil {
			return nil, err
		}
		upstreams[branch] = spec
	}
	return upstreams, nil
}

func (r *Repo) containerBranchUpstreamCommands(ctx context.Context, logger *slog.Logger) ([]string, error) {
	commands := make([]string, 0, 4*len(r.Branches))
	for _, branch := range r.Branches {
		spec, err := r.mappedBranchUpstreamSpec(ctx, logger, branch)
		if err != nil {
			return nil, err
		}
		commands = append(commands, branchTrackingCommands(branch, spec)...)
	}
	return commands, nil
}

// branchPushRemote returns the remote Git would use to push branch.
func (r *Repo) branchPushRemote(ctx context.Context, logger *slog.Logger, branch string) (string, error) {
	out, err := (&git.Checkout{Root: r.GitRoot, Logger: logger}).RunGit(ctx, "for-each-ref", "--format=%(push:remotename)", "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	return out, nil
}

func (r *Repo) containerRemoteConfigs(ctx context.Context, logger *slog.Logger) ([]containerRemoteConfig, error) {
	g := &git.Checkout{Root: r.GitRoot, Logger: logger}
	out, err := g.RunGit(ctx, "remote")
	if err != nil {
		return nil, fmt.Errorf("list remotes: %w", err)
	}
	configured := make(map[string]struct{})
	for remote := range strings.SplitSeq(out, "\n") {
		if remote != "" {
			configured[remote] = struct{}{}
		}
	}
	configs := make([]containerRemoteConfig, 0, len(r.Remotes))
	for _, remote := range r.Remotes {
		config := containerRemoteConfig{name: remote}
		if _, ok := configured[remote]; ok {
			config.configured = true
			fetchURL, err := g.RunGit(ctx, "remote", "get-url", remote)
			if err != nil {
				return nil, fmt.Errorf("read URL for remote %q: %w", remote, err)
			}
			pushURL, err := g.RunGit(ctx, "remote", "get-url", "--push", remote)
			if err != nil {
				return nil, fmt.Errorf("read push URL for remote %q: %w", remote, err)
			}
			config.url = convertGitURLToHTTPS(fetchURL)
			config.pushURL = convertGitURLToHTTPS(pushURL)
		}
		configs = append(configs, config)
	}
	return configs, nil
}

func (r *Repo) gitIdentity(ctx context.Context, logger *slog.Logger) (gitIdentity, error) {
	g := &git.Checkout{Root: r.GitRoot, Logger: logger}
	values, err := gitConfigValues(ctx, g, "user.name", "user.email")
	if err != nil {
		return gitIdentity{}, fmt.Errorf("read Git identity for %s: %w", r.GitRoot, err)
	}
	name, email := values[0], values[1]
	if r.submodule && (name == "" || email == "") {
		parents, err := g.Superprojects(ctx)
		if err != nil {
			return gitIdentity{}, err
		}
		for _, root := range parents {
			identity, err := (&Repo{GitRoot: root}).gitIdentity(ctx, logger)
			if err != nil {
				return gitIdentity{}, err
			}
			if name == "" {
				name = identity.name
			}
			if email == "" {
				email = identity.email
			}
			if name != "" && email != "" {
				break
			}
		}
	}
	return gitIdentity{name: name, email: email}, nil
}

func (r *Repo) containerHooksPath(ctx context.Context, logger *slog.Logger) (string, error) {
	g := &git.Checkout{Root: r.GitRoot, Logger: logger}
	hooksPath, err := g.RunGit(ctx, "config", "--local", "--get", "core.hooksPath")
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() == 1 {
			return "", nil
		}
		return "", fmt.Errorf("read core.hooksPath for %s: %w", r.GitRoot, err)
	}
	if hooksPath == "" || filepath.IsAbs(hooksPath) || strings.HasPrefix(hooksPath, "~") {
		return "", nil
	}
	repoRoot, err := filepath.Abs(r.GitRoot)
	if err != nil {
		return "", fmt.Errorf("resolve repository root %s: %w", r.GitRoot, err)
	}
	resolvedPath, err := filepath.Abs(filepath.Join(repoRoot, hooksPath))
	if err != nil {
		return "", fmt.Errorf("resolve core.hooksPath %q: %w", hooksPath, err)
	}
	relativePath, err := filepath.Rel(repoRoot, resolvedPath)
	if err != nil {
		return "", fmt.Errorf("relativize core.hooksPath %q: %w", hooksPath, err)
	}
	if relativePath == ".." || strings.HasPrefix(relativePath, ".."+string(filepath.Separator)) {
		return "", nil
	}
	return filepath.ToSlash(hooksPath), nil
}

// gitConfigValues returns the effective value of each key, or "" when it is
// unset, reading every key in one git process. As with git config --get, the
// last value wins.
func gitConfigValues(ctx context.Context, g *git.Checkout, keys ...string) ([]string, error) {
	canonical := make([]string, len(keys))
	patterns := make([]string, len(keys))
	for i, k := range keys {
		canonical[i] = canonicalGitConfigKey(k)
		patterns[i] = regexp.QuoteMeta(canonical[i])
	}
	values := make([]string, len(keys))
	out, err := g.RunGit(ctx, "config", "--null", "--get-regexp", "^("+strings.Join(patterns, "|")+")$")
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() == 1 {
		return values, nil
	} else if err != nil {
		return nil, err
	}
	for entry := range strings.SplitSeq(out, "\x00") {
		key, value, _ := strings.Cut(entry, "\n")
		if i := slices.Index(canonical, key); i >= 0 {
			values[i] = value
		}
	}
	return values, nil
}

// canonicalGitConfigKey lowercases the section and variable names, which Git
// compares case-insensitively and prints in lowercase. A subsection keeps its
// case.
func canonicalGitConfigKey(key string) string {
	section, rest, ok := strings.Cut(key, ".")
	if !ok {
		return strings.ToLower(key)
	}
	i := strings.LastIndexByte(rest, '.')
	return strings.ToLower(section) + "." + rest[:i+1] + strings.ToLower(rest[i+1:])
}

// createForkHostBranch creates destinationBranch at startPoint and gives it the
// source branch's upstream. It returns enough prior state to roll the change
// back safely if the surrounding fork operation fails.
func (r *Repo) createForkHostBranch(ctx context.Context, logger *slog.Logger, destinationBranch, startPoint string, upstream branchUpstreamSpec) (forkHostBranchChange, error) {
	g := &git.Checkout{Root: r.GitRoot, Logger: logger}
	change := forkHostBranchChange{
		gitRoot: r.GitRoot,
		branch:  destinationBranch,
		written: forkHostBranchConfig{
			remote: []string{upstream.remote},
			merge:  []string{"refs/heads/" + upstream.branch},
		},
	}
	if upstream.pushRemote != "" {
		change.written.pushRemote = []string{upstream.pushRemote}
	}
	var err error
	change.writtenOID, err = g.RevParse(ctx, startPoint)
	if err != nil {
		return change, fmt.Errorf("resolving fork branch start point %q: %w", startPoint, err)
	}
	change.previouslySet, err = g.RefExists(ctx, "refs/heads/"+destinationBranch)
	if err != nil {
		return change, fmt.Errorf("checking fork branch %q: %w", destinationBranch, err)
	}
	if change.previouslySet {
		change.previousOID, err = g.RevParse(ctx, "refs/heads/"+destinationBranch)
		if err != nil {
			return change, fmt.Errorf("reading fork branch %q: %w", destinationBranch, err)
		}
	}
	change.previous, err = readForkHostBranchConfig(ctx, g, destinationBranch)
	if err != nil {
		return change, err
	}
	if _, err := g.RunGit(ctx, "branch", "--no-track", "-f", destinationBranch, startPoint); err != nil {
		return change, fmt.Errorf("creating fork branch %q: %w", destinationBranch, err)
	}
	change.refWritten = true
	if err := writeForkHostBranchConfig(ctx, g, destinationBranch, change.written); err != nil {
		return change, err
	}
	return change, nil
}

// forkHostBranchConfig preserves every value in the three Git configuration
// keys that define a host branch's fetch and push upstreams.
type forkHostBranchConfig struct {
	remote     []string
	merge      []string
	pushRemote []string
}

// forkHostBranchChange records a host branch before and after Fork mutates it.
// rollback uses both states to avoid overwriting a concurrent user change.
type forkHostBranchChange struct {
	gitRoot       string
	branch        string
	previousOID   string
	writtenOID    string
	previous      forkHostBranchConfig
	written       forkHostBranchConfig
	previouslySet bool
	refWritten    bool
}

func (c *forkHostBranchChange) rollback(ctx context.Context, logger *slog.Logger) error {
	if !c.refWritten {
		return nil
	}
	g := &git.Checkout{Root: c.gitRoot, Logger: logger}
	currentOID, err := g.RevParse(ctx, "refs/heads/"+c.branch)
	if err != nil {
		return fmt.Errorf("not rolling back host branch %q in %s because it changed after fork wrote it: %w", c.branch, c.gitRoot, err)
	}
	if currentOID != c.writtenOID {
		return fmt.Errorf("not rolling back host branch %q in %s because it changed after fork wrote it: now %s, expected %s", c.branch, c.gitRoot, currentOID, c.writtenOID)
	}
	currentConfig, err := readForkHostBranchConfig(ctx, g, c.branch)
	if err != nil {
		return err
	}
	entries := []struct {
		key      string
		current  []string
		previous []string
		written  []string
	}{
		{key: "merge", current: currentConfig.merge, previous: c.previous.merge, written: c.written.merge},
		{key: "pushRemote", current: currentConfig.pushRemote, previous: c.previous.pushRemote, written: c.written.pushRemote},
		{key: "remote", current: currentConfig.remote, previous: c.previous.remote, written: c.written.remote},
	}
	for _, entry := range entries {
		if !slices.Equal(entry.current, entry.previous) && !slices.Equal(entry.current, entry.written) {
			return fmt.Errorf("not rolling back host branch %q in %s because its %s configuration changed after fork wrote it", c.branch, c.gitRoot, entry.key)
		}
	}
	ref := "refs/heads/" + c.branch
	if c.previouslySet {
		if _, err := g.RunGit(ctx, "update-ref", ref, c.previousOID, c.writtenOID); err != nil {
			return fmt.Errorf("restoring host branch %q in %s: %w", c.branch, c.gitRoot, err)
		}
	} else if _, err := g.RunGit(ctx, "update-ref", "-d", ref, c.writtenOID); err != nil {
		return fmt.Errorf("deleting host branch %q in %s: %w", c.branch, c.gitRoot, err)
	}
	if err := writeForkHostBranchConfig(ctx, g, c.branch, c.previous); err != nil {
		return fmt.Errorf("restoring configuration for host branch %q in %s: %w", c.branch, c.gitRoot, err)
	}
	return nil
}

func readForkHostBranchConfig(ctx context.Context, g *git.Checkout, branch string) (forkHostBranchConfig, error) {
	values := func(key string) ([]string, error) {
		out, err := g.RunGit(ctx, "config", "--get-all", key)
		if err == nil {
			return strings.Split(out, "\n"), nil
		}
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() == 1 {
			return nil, nil
		}
		return nil, err
	}
	prefix := "branch." + branch + "."
	remote, err := values(prefix + "remote")
	if err != nil {
		return forkHostBranchConfig{}, fmt.Errorf("reading remote for fork branch %q: %w", branch, err)
	}
	merge, err := values(prefix + "merge")
	if err != nil {
		return forkHostBranchConfig{}, fmt.Errorf("reading merge ref for fork branch %q: %w", branch, err)
	}
	pushRemote, err := values(prefix + "pushRemote")
	if err != nil {
		return forkHostBranchConfig{}, fmt.Errorf("reading push remote for fork branch %q: %w", branch, err)
	}
	return forkHostBranchConfig{remote: remote, merge: merge, pushRemote: pushRemote}, nil
}

func writeForkHostBranchConfig(ctx context.Context, g *git.Checkout, branch string, config forkHostBranchConfig) error {
	entries := []struct {
		key    string
		values []string
	}{
		{key: "merge", values: config.merge},
		{key: "pushRemote", values: config.pushRemote},
		{key: "remote", values: config.remote},
	}
	for _, entry := range entries {
		fullKey := "branch." + branch + "." + entry.key
		_, err := g.RunGit(ctx, "config", "--get-all", fullKey)
		if err == nil {
			if _, err := g.RunGit(ctx, "config", "--unset-all", fullKey); err != nil {
				return fmt.Errorf("clearing %s for fork branch %q: %w", entry.key, branch, err)
			}
		} else if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 1 {
			return fmt.Errorf("checking %s for fork branch %q: %w", entry.key, branch, err)
		}
		for _, value := range entry.values {
			if _, err := g.RunGit(ctx, "config", "--add", fullKey, value); err != nil {
				return fmt.Errorf("setting %s for fork branch %q: %w", entry.key, branch, err)
			}
		}
	}
	return nil
}

// StartOpts configures container startup.
type StartOpts struct {
	// BaseImage is the full Docker image reference (e.g.
	// "ghcr.io/caic-xyz/md-user:v0.7.1" or "myregistry/custom:tag"). When empty,
	// [DefaultBaseImage] is used.
	BaseImage string
	// Platform is the Linux container platform, e.g. "linux/amd64" or
	// "linux/arm64". Empty means use the host's native platform.
	Platform string
	// GitObjectCopyMinBytes is the minimum object store size for copying Git
	// objects into a new container before the initial push. Zero uses the
	// default, -1 disables copying, and 1 includes every nonempty object store.
	GitObjectCopyMinBytes int64
	// Display enables X11/VNC virtual display (port 5901).
	Display bool
	// TailscaleAPIKey enables Tailscale networking inside the container when set. It is a Tailscale API
	// access token: Launch mints a one-time ephemeral pre-authorized auth key with it right before creating
	// the container, so the node leaves the tailnet on its own once the container is gone.
	//
	// https://tailscale.com/docs/reference/tailscale-api and
	// https://tailscale.com/docs/features/ephemeral-nodes
	TailscaleAPIKey string
	// TailscaleTags are the tags of the container's node; empty means
	// DefaultTailscaleTag. The API key's owner must own each tag in the tailnet
	// policy. Revive reuses them.
	TailscaleTags []string
	// USB enables USB device passthrough (Linux only).
	USB bool
	// Sudo enables password-based sudo for the user account. A random
	// password is generated per container and stored as a container label;
	// retrieve it with `md sudo-password`. Defaults to false.
	Sudo bool
	// Caches lists host directories to COPY into the image at build time.
	// Use well-known names from [WellKnownCaches] or construct [CacheMount]
	// values directly. Paths that do not exist on the host are silently skipped.
	Caches []CacheMount
	// Mounts lists host directories to bind-mount into the running container.
	// Missing host directories are rejected before the runtime is invoked.
	Mounts []Mount
	// Labels are additional Docker labels (key=value) applied to the container.
	Labels []string
	// Quiet suppresses informational output during startup.
	Quiet bool
	// ExtraEnv holds environment updates to inject into the container's ~/.env.
	// Entries use KEY=VALUE to set a value or KEY= to remove one. Values are
	// shell-quoted before writing, so they may contain spaces and newlines.
	ExtraEnv []string
	// MaxCPUs limits the number of CPU cores the container may use.
	// Passed as --cpus to docker/podman. Zero means no limit.
	// Use [DefaultMaxCPUs] to calculate a default from the runtime CPU count.
	MaxCPUs int
	// MaxMemory limits container memory in bytes. Zero means no limit.
	MaxMemory uint64
	// ExtraRunArgs are additional arguments passed verbatim to the
	// container runtime's "run" command. Not portable across runtimes.
	// Arguments that override MaxMemory are rejected when it is set.
	ExtraRunArgs []string

	// tailscaleAuthKey is the auth key prepareTailscaleAuthKey minted.
	tailscaleAuthKey string
}

// tailscale reports whether the container joins a tailnet.
func (opts *StartOpts) tailscale() bool {
	return opts.TailscaleAPIKey != ""
}

// tailscaleTags returns the node's tags, or nil without Tailscale.
func (opts *StartOpts) tailscaleTags() []string {
	if !opts.tailscale() {
		return nil
	}
	return tailscaleTagsOrDefault(opts.TailscaleTags)
}

// StartResult contains Tailscale information from Connect. Port information
// is available on Container directly (SSHPort, VNCPort) after Launch returns.
type StartResult struct {
	// TailscaleFQDN is the Tailscale FQDN assigned to the container, if any.
	TailscaleFQDN string
}

// ForkRepo describes one repository in a fork and the branches it carries.
type ForkRepo struct {
	// GitRoot is the absolute path of the host git repository. Fork matches it
	// against the source container's repos: a match is re-branched from the
	// snapshot, a non-match is initialized in the fork and pushed from the host.
	GitRoot string
	// SourceBranches are the branches to carry, primary first. For a repo present
	// in the source container it must equal the branches recorded on that repo
	// (Fork validates this). For a new repo it is the host branches to push; if
	// empty, it defaults to the repo's default upstream branch.
	SourceBranches []string
	// ContainerPath is the absolute container path to mount a new repo at. It is
	// used only for repos not already in the source container (existing repos
	// keep the snapshot's mount path). When empty, it defaults to
	// /home/user/src/<basename>.
	ContainerPath string
	// TagRegexp selects tags for a new repo. Existing source repos retain their
	// persisted tag selection.
	TagRegexp string
	// DestPrimary is the fork's primary branch, created from SourceBranches[0].
	// It must not be one of the repo's mapped branches, since Fork force-resets
	// the destination host branch. Fork does not check it against other
	// containers' branches or unrelated local refs, so the caller still owns
	// uniqueness there. Additional (non-primary) branches keep their source
	// names.
	DestPrimary string
}

// ReviveOpts configures [Container.Revive].
type ReviveOpts struct {
	// TailscaleAPIKey mints a new auth key when the tailnet removed a
	// Tailscale container's ephemeral node while the container was stopped.
	// Revive fails in that case when it is empty.
	TailscaleAPIKey string
}

// ForkOpts configures a container fork operation.
type ForkOpts struct {
	// Repos is the full set of repositories the fork should contain. It must
	// include an entry for every repo in the source container (identified by
	// GitRoot); additional entries are new repos initialized in the fork and
	// pushed from the host. Fork fails if a source-container repo is missing, if
	// GitRoots are duplicated, or if a DestPrimary is empty.
	Repos []ForkRepo
	// Display enables X11/VNC virtual display on the forked container.
	Display bool
	// TailscaleAPIKey enables Tailscale networking on the forked container when set. See
	// StartOpts.TailscaleAPIKey.
	TailscaleAPIKey string
	// TailscaleTags are the tags of the forked container's node. See
	// StartOpts.TailscaleTags.
	TailscaleTags []string
	// USB enables USB device passthrough on the forked container.
	USB bool
	// Sudo enables root access via sudo on the forked container.
	Sudo bool
	// Labels are additional Docker labels (key=value) applied to the forked container.
	Labels []string
	// Quiet suppresses informational output.
	Quiet bool
	// ExtraEnv holds environment updates to inject into the container's ~/.env.
	// Entries use KEY=VALUE to set a value or KEY= to remove one. Values are
	// shell-quoted before writing, so they may contain spaces and newlines.
	ExtraEnv []string
	// Mounts lists host directories to bind-mount into the running container.
	// Missing host directories are rejected before the runtime is invoked.
	Mounts []Mount
	// MaxCPUs limits the number of CPU cores the forked container may use.
	// Passed as --cpus to docker/podman. Zero means no limit.
	// Use [DefaultMaxCPUs] to calculate a default from the runtime CPU count.
	MaxCPUs int
	// MaxMemory overrides the source container memory limit in bytes.
	// Nil inherits the source limit; a pointer to zero means no limit.
	MaxMemory *uint64
	// ExtraRunArgs are additional arguments passed verbatim to the
	// container runtime's "run" command. Not portable across runtimes.
	// Arguments that override the effective memory limit are rejected when nonzero.
	ExtraRunArgs []string
}

// startOptions converts fork options into startup options for the forked container.
func (opts *ForkOpts) startOptions(sourceMemory uint64) *StartOpts {
	startOpts := &StartOpts{
		Quiet:           opts.Quiet,
		Labels:          opts.Labels,
		ExtraEnv:        opts.ExtraEnv,
		Mounts:          opts.Mounts,
		Display:         opts.Display,
		TailscaleAPIKey: opts.TailscaleAPIKey,
		TailscaleTags:   opts.TailscaleTags,
		USB:             opts.USB,
		Sudo:            opts.Sudo,
		MaxCPUs:         opts.MaxCPUs,
		MaxMemory:       sourceMemory,
		ExtraRunArgs:    append(opts.runtimeEnvOverrides(), opts.ExtraRunArgs...),
	}
	if opts.MaxMemory != nil {
		startOpts.MaxMemory = *opts.MaxMemory
	}
	return startOpts
}

// runtimeEnvOverrides returns run arguments that clear inherited startup env.
//
// Fork snapshots can contain ENV values from the source container image. Empty
// assignments force disabled fork capabilities to stay disabled at startup.
func (opts *ForkOpts) runtimeEnvOverrides() []string {
	var args []string
	if !opts.Display {
		args = append(args, "-e", "MD_DISPLAY=")
	}
	if opts.TailscaleAPIKey == "" {
		args = append(args,
			"-e", "MD_TAILSCALE=",
			"-e", "TAILSCALE_AUTHKEY=",
		)
	}
	if !opts.Sudo {
		args = append(args, "-e", "MD_SUDO_PASSWORD=")
	}
	return args
}

// FetchOpts configures [Container.Fetch] and [Container.FetchUnmapped]. Its
// zero value fetches only what the container already committed.
type FetchOpts struct {
	// Provider generates the commit message when Commit is set. A nil Provider
	// uses a fixed message.
	Provider genai.Provider
	// ContextTokens is the selected model's context window. Zero uses the
	// commit-message generator default.
	ContextTokens int
	// Commit stages and commits the container's pending changes before
	// fetching, so the host receives them as well. Leave it unset to observe
	// the container without changing its history or its working tree.
	Commit bool
	// NoVerify passes --no-verify to the container commit, skipping the
	// pre-commit and commit-msg hooks. It has no effect unless Commit is set.
	NoVerify bool
}

// PullOpts configures [Container.Pull].
type PullOpts struct {
	// Provider generates the commit message. A nil Provider uses a fixed message.
	Provider genai.Provider
	// ContextTokens is the selected model's context window. Zero uses the
	// commit-message generator default.
	ContextTokens int
	// NoVerify passes --no-verify to the container commit, skipping the
	// pre-commit and commit-msg hooks.
	NoVerify bool
}

// FetchedBranch identifies an exact container branch tip observed by
// [Container.Fetch] or [Container.FetchUnmapped].
type FetchedBranch struct {
	// BranchName is the short local branch name in the container, such as
	// "main" or "caic-1".
	BranchName string
	// CommitHash is the full Git object ID of the fetched branch tip.
	CommitHash string
}

// SubmoduleTree contains the initialized submodules immediately below a
// mapped repository or another submodule. An empty tree has no children.
type SubmoduleTree []*Submodule

func parseSubmoduleTree(r *Repo, hostDir, out string) (SubmoduleTree, error) {
	containerDir, records, ok := strings.Cut(out, "\x00")
	if !ok || containerDir == "" {
		return nil, errors.New("invalid submodule discovery header")
	}
	fields := strings.Split(records, "\x00")
	if len(fields)%7 != 1 || fields[len(fields)-1] != "" {
		return nil, errors.New("invalid submodule discovery response")
	}
	var tree SubmoduleTree
	nodes := make(map[string]*Submodule)
	for i := 0; i < len(fields)-1; i += 7 {
		parent, link, gd := fields[i], fields[i+1], fields[i+2]
		dirRel, valid := strings.CutPrefix(gd, containerDir+"/modules/")
		if !valid || !localModulePath(dirRel) || !localModulePath(link) {
			return nil, fmt.Errorf("invalid submodule link path %q or gitdir %q", link, gd)
		}
		p := path.Join(parent, link)
		if nodes[p] != nil {
			return nil, fmt.Errorf("duplicate submodule path %q", p)
		}
		s := &Submodule{
			GitlinkPath:   link,
			GitRoot:       filepath.Join(r.GitRoot, filepath.FromSlash(p)),
			GitDir:        filepath.Join(hostDir, "modules", filepath.FromSlash(dirRel)),
			ContainerPath: path.Join(r.ContainerPath, p),
			BranchName:    fields[i+3],
			CommitHash:    fields[i+4],
			name:          strings.TrimPrefix(fields[i+5], "submodule."),
			url:           fields[i+6],
		}
		if parent == "" {
			tree = append(tree, s)
		} else if node := nodes[parent]; node != nil {
			node.Children = append(node.Children, s)
		} else {
			return nil, fmt.Errorf("submodule %q appears before its parent %q", p, parent)
		}
		nodes[p] = s
	}
	return tree, nil
}

// ParentFirst visits each parent before its descendants. Paths are relative to
// the mapped repository and use forward slashes.
func (t SubmoduleTree) ParentFirst() iter.Seq2[string, *Submodule] {
	return func(yield func(string, *Submodule) bool) {
		walkSubmodules(t, "", false, yield)
	}
}

// ChildrenFirst visits each descendant before its parent. Paths are relative
// to the mapped repository and use forward slashes.
func (t SubmoduleTree) ChildrenFirst() iter.Seq2[string, *Submodule] {
	return func(yield func(string, *Submodule) bool) {
		walkSubmodules(t, "", true, yield)
	}
}

// Find returns the initialized submodule at the given mapped-repository path.
func (t SubmoduleTree) Find(modulePath string) (*Submodule, bool) {
	for p, s := range t.ParentFirst() {
		if p == modulePath {
			return s, true
		}
	}
	return nil, false
}

// Submodule is an initialized checkout recorded by discovery or recursive fetch.
// Topology follows the parent declarations rather than directory nesting.
type Submodule struct {
	// GitlinkPath uses forward slashes and is relative to the immediate parent.
	GitlinkPath string
	// GitRoot is the expected host worktree path, which may be absent.
	GitRoot string
	// GitDir is the host object store path, which discovery may find absent.
	GitDir string
	// ContainerPath is the absolute container worktree path.
	ContainerPath string
	// BranchName is the branch observed at discovery, or empty for detached HEAD.
	BranchName string
	// CommitHash is the observed HEAD in discovery and the retained HEAD in a
	// recursive fetch result.
	CommitHash string
	// Children are the submodule checkouts directly below this checkout.
	Children SubmoduleTree

	name string
	url  string
}

// FetchedRepository contains the exact mapped branch tips and initialized
// submodules collected by a recursive fetch.
type FetchedRepository struct {
	// Branches are the fetched branches of the mapped repository.
	Branches []FetchedBranch
	// Submodules are the initialized descendants and their fetched HEADs.
	Submodules SubmoduleTree
	// Gitlinks are the pins verified and retained for the fetched commits.
	// Each entry identifies the parent version to which the pin belongs.
	Gitlinks []FetchedGitlink
}

// FetchedGitlink is an edge verified in an immutable fetched parent commit.
type FetchedGitlink struct {
	// Path identifies the initialized submodule relative to the mapped repository.
	Path string
	// ParentCommit is the immediate parent's commit containing the Gitlink.
	ParentCommit string
	// CommitHash is the Gitlink's retained commit in the child's object store.
	CommitHash string
}

// DiffOpts configures [Container.Diff]. Its zero value compares the container
// checkout against the recorded integration point or the host superproject pin.
type DiffOpts struct {
	// Args are extra arguments forwarded to git diff, for example "--stat".
	Args []string
	// Full reports the whole branch, from the merge base with its upstream.
	Full bool
}

// Container holds state for a single container instance.
//
// Fields marked with a label are persisted as Docker container labels
// and restored by [unmarshalContainer] when listing containers.
type Container struct {
	// Client is the client that created this container.
	*Client

	// Logger receives logs for this container. It includes the cntr attribute.
	Logger *slog.Logger
	// Repos are the git repositories in this container. Repos[0] is the
	// primary; the rest are pushed alongside it. Each repo's ContainerPath
	// gives the absolute destination path.
	// Label: md.repos (base64-encoded JSON)
	Repos []Repo
	// Name is the Docker container name (e.g. "md-myrepo-main").
	Name string
	// State is the Docker container state (e.g. "running", "exited").
	State string
	// CreatedAt is when the container was created.
	CreatedAt time.Time
	// Labels contains all Docker/Podman labels observed on the container.
	Labels map[string]string
	// Display indicates the container was started with X11/VNC enabled.
	// Label: md.display
	Display bool
	// Tailscale indicates the container was started with Tailscale networking.
	// Label: md.tailscale
	Tailscale bool
	// TailscaleTags are the tags of the container's node. Empty for a
	// container created before md recorded them, whose node has
	// DefaultTailscaleTag.
	// Label: md.tailscale_tags
	TailscaleTags []string
	// USB indicates the container was started with USB passthrough.
	// Label: md.usb
	USB bool
	// Sudo indicates root access via sudo is enabled.
	// Label: md.sudo
	Sudo bool
	// SSHPort is the host port mapped to the container's SSH port.
	// Set by Launch; available immediately after Launch returns.
	SSHPort int32
	// VNCPort is the host port mapped to the container's VNC port, if display is enabled.
	// Set by Launch; available immediately after Launch returns. Zero if display is disabled.
	VNCPort int32

	// sshConfigPath is the SSH config file for this container (~/.ssh/config.d/<name>.conf).
	// Set by Launch and Revive. Used by SSHCommand to pass -F directly.
	sshConfigPath string
	// sudoPassword is the random password set by Launch, cached
	// so SudoPassword() doesn't need to docker inspect. Empty for
	// containers loaded from docker list (fall back to label).
	sudoPassword string
}

// unmarshalContainer parses docker/podman ps JSON output, converting the
// CreatedAt timestamp string into a time.Time and extracting md.* labels.
// The returned Container has a nil Client; callers must set it.
func unmarshalContainer(ctx context.Context, client *Client, data []byte) (Container, error) {
	var raw containerJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return Container{}, err
	}
	ct := Container{
		Logger: client.Logger.With(slog.String("cntr", string(raw.Names))),
		Name:   string(raw.Names),
		State:  raw.State,
		Labels: maps.Clone(map[string]string(raw.Labels)),
	}
	if raw.CreatedAt != "" {
		t, err := parseCreatedAt(raw.CreatedAt)
		if err != nil {
			return Container{}, err
		}
		ct.CreatedAt = t
	}
	for k, v := range raw.Labels {
		switch k {
		case "md.repos":
			if data, err := base64.StdEncoding.DecodeString(v); err == nil {
				if err := json.Unmarshal(data, &ct.Repos); err != nil {
					ct.Logger.Log(ctx, slog.LevelWarn, "failed to unmarshal repos label", "err", err)
				}
				ct.migrateRepoRemotes(ctx)
				for i := range ct.Repos {
					if err := ct.Repos[i].Validate(); err != nil {
						return Container{}, fmt.Errorf("unmarshal repos[%d]: %w", i, err)
					}
				}
			}
		case "md.display":
			ct.Display = v == "1"
		case "md.tailscale":
			ct.Tailscale = v == "1"
		case "md.tailscale_tags":
			ct.TailscaleTags = strings.Fields(v)
		case "md.usb":
			ct.USB = v == "1"
		case "md.sudo":
			ct.Sudo = v == "1"
		}
	}
	// Parse port mappings: "0.0.0.0:32768->22/tcp, 0.0.0.0:32769->5901/tcp"
	for mapping := range strings.SplitSeq(string(raw.Ports), ",") {
		mapping = strings.TrimSpace(mapping)
		if mapping == "" {
			continue
		}
		// Cut on "->" to get host:port and containerPort/proto.
		hostPart, containerPart, ok := strings.Cut(mapping, "->")
		if !ok {
			continue
		}
		containerPortStr, _, _ := strings.Cut(containerPart, "/")
		hostPortStr := hostPart
		if _, after, ok := strings.CutLast(hostPart, ":"); ok {
			hostPortStr = after
		}
		hostPort, err := strconv.ParseInt(hostPortStr, 10, 32)
		if err != nil {
			continue
		}
		containerPort, err := strconv.ParseInt(containerPortStr, 10, 32)
		if err != nil {
			continue
		}
		switch int32(containerPort) {
		case 22:
			ct.SSHPort = int32(hostPort)
		case 5901:
			ct.VNCPort = int32(hostPort)
		}
	}
	return ct, nil
}

// SSHCommand returns SSH command args for this container.
// opts are SSH flags (e.g. "-q", "-t"); cmd is the remote command.
// The container name is always included as the SSH host target.
// If cmd is empty, only the base SSH args and host are returned (for interactive sessions).
func (c *Container) SSHCommand(opts []string, cmd string) []string {
	args := []string{"ssh"}
	if c.sshConfigPath != "" {
		args = append(args, "-F", c.sshConfigPath)
	}
	args = append(args, opts...)
	args = append(args, c.SSHOptions...)
	args = append(args, c.Name)
	if cmd != "" {
		args = append(args, cmd)
	}
	return args
}

// resolveContainerPaths sets ContainerPath for any repo that doesn't have one,
// using filepath.Base(GitRoot) by default. When any two repos share the
// same basename, all auto-populated repos switch to paths relative to the
// common parent directory of their GitRoots.
func resolveContainerPaths(repos []Repo) error {
	// Track which repos were auto-populated (no explicit ContainerPath).
	auto := make([]bool, len(repos))
	for i := range repos {
		auto[i] = repos[i].ContainerPath == ""
		repos[i].populateContainerPath()
	}

	// Detect basename conflicts.
	seen := make(map[string]struct{}, len(repos))
	hasConflict := false
	for i := range repos {
		if _, dup := seen[repos[i].ContainerPath]; dup {
			hasConflict = true
			break
		}
		seen[repos[i].ContainerPath] = struct{}{}
	}
	if !hasConflict {
		return nil
	}

	// Conflict detected: switch all auto-populated repos to relative paths
	// from their common parent directory.
	var autoDirs []string
	for i := range repos {
		if auto[i] {
			autoDirs = append(autoDirs, repos[i].GitRoot)
		}
	}
	base := commonParent(autoDirs)
	for i := range repos {
		if !auto[i] {
			continue
		}
		rel, err := filepath.Rel(base, repos[i].GitRoot)
		if err != nil {
			return fmt.Errorf("repos[%d]: cannot compute relative path from %q: %w", i, base, err)
		}
		repos[i].ContainerPath = "/home/user/src/" + filepath.ToSlash(rel)
	}

	// Final validation: check for remaining duplicate mount paths.
	final := make(map[string]int, len(repos))
	for i := range repos {
		if j, dup := final[repos[i].ContainerPath]; dup {
			return fmt.Errorf("repos[%d] and repos[%d] both mount as %q; set ContainerPath to disambiguate", j, i, repos[i].ContainerPath)
		}
		final[repos[i].ContainerPath] = i
	}
	return nil
}

// commonParent returns the longest common path prefix across all dirs.
// Returns "/" if there is no common prefix beyond the root.
func commonParent(dirs []string) string {
	if len(dirs) == 0 {
		return "/"
	}
	common := dirs[0]
	for _, d := range dirs[1:] {
		common = commonPrefix(common, d)
		if common == "/" {
			break
		}
	}
	return common
}

// commonPrefix returns the longest common directory prefix of two paths.
func commonPrefix(a, b string) string {
	minLen := min(len(a), len(b))
	i := 0
	for i < minLen && a[i] == b[i] {
		i++
	}
	// Back up to the last complete path separator.
	for i > 0 && a[i-1] != '/' {
		i--
	}
	if i == 0 {
		return "/"
	}
	return a[:i]
}

// checkRepoOverlap reports an error if repos overlaps, on any GitRoot and
// branch, with the repos of a container in existing other than name.
func checkRepoOverlap(name string, repos []Repo, existing []*Container) error {
	for _, other := range existing {
		if other.Name == name {
			continue
		}
		for i := range repos {
			r := &repos[i]
			for j := range other.Repos {
				or := &other.Repos[j]
				if r.GitRoot != or.GitRoot {
					continue
				}
				for _, b := range r.Branches {
					if slices.Contains(or.Branches, b) {
						return fmt.Errorf("repo %s branch %s is already mapped into container %s; commands that locate a container by repo+branch would become ambiguous. Stop that container first, or pick a different branch", r.GitRoot, b, other.Name)
					}
				}
			}
		}
	}
	return nil
}

// Launch prepares the image and starts the Docker container. It does NOT
// wait for SSH to become ready — call Connect to complete startup once the
// container's repos have their branches set (e.g. after concurrent branch
// allocation).
func (c *Container) Launch(ctx context.Context, stdout, stderr io.Writer, opts *StartOpts) (retErr error) {
	if opts.GitObjectCopyMinBytes < -1 {
		return errors.New("GitObjectCopyMinBytes must be -1 or nonnegative")
	}
	// Resolve mount paths, disambiguating repos with the same basename
	// using relative paths. After this, all MountedPaths are unique.
	if err := resolveContainerPaths(c.Repos); err != nil {
		return err
	}
	for i := range c.Repos {
		if len(c.Repos[i].Remotes) == 0 {
			if err := c.Repos[i].resolveRemotes(ctx, c.Logger, ""); err != nil {
				return fmt.Errorf("resolve remotes for %s: %w", c.Repos[i].ContainerPath, err)
			}
		}
		if err := c.Repos[i].ResolveDefaults(ctx, c.Logger); err != nil {
			return fmt.Errorf("resolve defaults for %s: %w", c.Repos[i].ContainerPath, err)
		}
		if err := c.Repos[i].validateMappedBranchUpstreams(ctx, c.Logger); err != nil {
			return fmt.Errorf("validate mapped branches for %s: %w", c.Repos[i].GitRoot, err)
		}
	}
	if err := Platform(opts.Platform).Resolve().Validate(); err != nil {
		return err
	}
	if err := validateCacheMounts(opts.Caches); err != nil {
		return err
	}
	if err := c.ensureSSH(stdout); err != nil {
		return err
	}

	// Check if container already exists. Container names include both
	// repo and branch, so collisions are rare (same repo+branch launched
	// twice, or two repos with the same basename from different
	// directories on the same branch). Append a short random hex suffix
	// (4 bytes) as a safe fallback.
	//
	// 4 hex bytes = 65K namespaces, negligible collision probability.
	if _, err := c.Runtime.Run(ctx, "", "inspect", c.Name); err == nil {
		var suffix [4]byte
		_, _ = rand.Read(suffix[:])
		c.Name = c.Name + "-" + hex.EncodeToString(suffix[:])
		if _, err := c.Runtime.Run(ctx, "", "inspect", c.Name); err == nil {
			return fmt.Errorf("container %s already exists. SSH in with 'ssh %s' or clean it up via 'md purge' first",
				c.Name, c.Name)
		}
	}

	// A repo+branch can be the *primary* of one container and an *extra*
	// repo of another (they get different names, so the check above misses
	// it), leaving two containers mapping the same repo+branch. That is an
	// unresolvable ambiguity for anything that locates a container by
	// repo+branch (e.g. `md diff`): neither -branch nor any other flag can
	// disambiguate two containers that genuinely hold the same branch.
	existing, err := c.List(ctx)
	if err != nil {
		return err
	}
	if err := checkRepoOverlap(c.Name, c.Repos, existing); err != nil {
		return err
	}

	baseImage := opts.BaseImage
	if baseImage == "" {
		baseImage = DefaultBaseImage + ":latest"
	}
	c.Display = opts.Display
	c.USB = opts.USB
	c.Sudo = opts.Sudo
	// Keep the image protected until the runtime creates its container.
	err = func() error {
		if err := c.lockBuild(ctx, stdout, opts.Quiet); err != nil {
			return err
		}
		defer c.unlockBuild(ctx)
		id, err := c.ensureImageLocked(ctx, stdout, stderr, baseImage, opts.Platform, opts.Caches, opts.Quiet)
		if err != nil {
			return err
		}
		// The auth key expires in five minutes; generate it after building.
		if err := prepareTailscaleAuthKey(ctx, opts); err != nil {
			return err
		}
		return c.createContainer(ctx, stdout, stderr, opts, id)
	}()
	if err != nil {
		return err
	}
	return c.configureLaunchedContainer(ctx, stdout, stderr, opts)
}

// Connect waits for SSH, pushes repos into the container, and completes
// startup. Must be called after Launch. Container.Repos must have
// branches set before this call.
func (c *Container) Connect(ctx context.Context, stdout, stderr io.Writer, opts *StartOpts) (*StartResult, error) {
	result, err := c.provisionContainer(ctx, stdout, stderr, opts)
	if err != nil {
		return nil, err
	}
	if opts.tailscale() {
		c.Tailscale = true
		c.TailscaleTags = opts.tailscaleTags()
		c.State = "running"
		result.TailscaleFQDN = c.TailscaleNode(ctx).FQDN
	}
	return result, nil
}

// Revive restarts a stopped (exited) container. It restores missing local
// upstream branches from the preserved container, validates git remotes,
// runs `docker start`, re-queries the SSH port (which changes on restart),
// rewrites the SSH config, and waits for SSH to become ready. It does NOT
// reset working branches or send .env — the container's filesystem is preserved across
// stop/start. A Tailscale container resumes its saved login; see
// [Container.resumeTailscale].
func (c *Container) Revive(ctx context.Context, stdout, stderr io.Writer, opts *ReviveOpts) error {
	for i := range c.Repos {
		if err := c.Repos[i].validateMappedBranchUpstreams(ctx, c.Logger); err != nil {
			return fmt.Errorf("validate mapped branches for %s: %w", c.Repos[i].GitRoot, err)
		}
	}
	if err := c.ensureSSH(stdout); err != nil {
		return err
	}

	// Validate git remotes before starting. Each remote must either be
	// absent (will be added) or point to the expected URL. A remote
	// pointing elsewhere indicates a name collision — fail early.
	for i := range c.Repos {
		r := &c.Repos[i]
		rPath := r.ContainerPath
		wantURL := "user@" + c.Name + ":" + rPath
		got, err := c.runCmd(ctx, r.GitRoot, []string{"git", "remote", "get-url", c.Name})
		if err == nil {
			if got != wantURL {
				return fmt.Errorf("git remote %s in %s points to %q, expected %q", c.Name, r.GitRoot, got, wantURL)
			}
			// Remote exists and is correct — nothing to do.
			continue
		}
		// Remote doesn't exist, add it.
		if err := c.runCmdOut(ctx, r.GitRoot, []string{"git", "remote", "add", c.Name, wantURL}, stdout, stderr); err != nil {
			return fmt.Errorf("adding git remote for %s: %w", rPath, err)
		}
	}

	// Start the stopped container.
	if _, err := c.Runtime.Run(ctx, "", "start", c.Name); err != nil {
		return fmt.Errorf("docker start %s: %w", c.Name, err)
	}

	// Query the new port mappings in one inspect call. They change on restart.
	if err := c.refreshRuntimeFields(ctx); err != nil {
		return fmt.Errorf("inspecting container after revive: %w", err)
	}
	port := c.SSHPort
	if port == 0 {
		return c.containerNotListening(ctx, "has no SSH port mapping after revive")
	}

	// Rewrite SSH config with the new port. The known_hosts file also
	// needs rewriting because entries are keyed by [127.0.0.1]:port.
	sshConfigDir := filepath.Join(c.Home, ".ssh", "config.d")
	if err := removeSSHConfig(ctx, c.Client, sshConfigDir, c.Name); err != nil {
		return err
	}
	c.sshConfigPath = filepath.Join(sshConfigDir, c.Name+".conf")
	knownHostsPath := filepath.Join(sshConfigDir, c.Name+".known_hosts")
	hostPubKey, err := os.ReadFile(c.HostKeyPath + ".pub")
	if err != nil {
		return fmt.Errorf("reading host public key: %w", err)
	}
	if err := writeSSHConfig(sshConfigDir, c.Name, port, c.UserKeyPath, knownHostsPath, c.ControlMaster); err != nil {
		return fmt.Errorf("writing SSH config: %w", err)
	}
	if err := writeKnownHosts(knownHostsPath, port, strings.TrimSpace(string(hostPubKey))); err != nil {
		return fmt.Errorf("writing known_hosts: %w", err)
	}

	// Wait for TCP, then confirm SSH is fully ready.
	addr := fmt.Sprintf("localhost:%d", port)
	if err := waitForTCP(ctx, addr, time.Now().Add(containerSSHReadyTimeout)); err != nil {
		return fmt.Errorf("waiting for SSH port on %s: %w", c.Name, err)
	}
	if err := c.waitForSSH(ctx, time.Now().Add(containerSSHReadyTimeout)); err != nil {
		return fmt.Errorf("SSH handshake on %s: %w", c.Name, err)
	}
	if err := c.configureGlobalGitIdentity(ctx, stdout, stderr); err != nil {
		return err
	}
	if c.Tailscale {
		if err := c.resumeTailscale(ctx, stdout, stderr, opts.TailscaleAPIKey); err != nil {
			return err
		}
	}

	// Refresh cached remote refs and remote configuration without resetting the
	// preserved working branches.
	for i := range c.Repos {
		if err := c.restoreLocalUpstreams(ctx, i); err != nil {
			return fmt.Errorf("restoring local upstreams after revive: %w", err)
		}
		if err := c.SyncDefaultBranch(ctx, i); err != nil {
			return fmt.Errorf("syncing remote branches after revive: %w", err)
		}
		if err := c.configureContainerRemotes(ctx, stdout, stderr, &c.Repos[i], true); err != nil {
			return err
		}
	}

	c.State = "running"
	return nil
}

// Stop stops the container without removing it. The container can be
// restarted later with Revive. SSH config is preserved (Revive rewrites
// it with the new port), but the ControlMaster socket is removed to
// prevent stale connections from interfering with subsequent SSH commands.
func (c *Container) Stop(ctx context.Context) error {
	if _, err := c.Runtime.Run(ctx, "", "stop", c.Name); err != nil {
		return fmt.Errorf("docker stop %s: %w", c.Name, err)
	}
	// Clean up stale ControlMaster socket (if any). The SSH connection is
	// dead now that the container is stopped.
	if err := cleanupControlSocket(ctx, c.Client, c.Name); err != nil {
		return err
	}
	c.State = "exited"
	return nil
}

// Purge stops and removes the container, cleaning up SSH config and git remotes.
func (c *Container) Purge(ctx context.Context, stdout, stderr io.Writer) error {
	_, containerErr := c.Runtime.Run(ctx, "", "inspect", c.Name)
	containerExists := containerErr == nil
	var anyRemoteExists bool
	for i := range c.Repos {
		if _, err := c.runCmd(ctx, c.Repos[i].GitRoot, []string{"git", "remote", "get-url", c.Name}); err == nil {
			anyRemoteExists = true
			break
		}
	}
	sshConfigDir := filepath.Join(c.Home, ".ssh", "config.d")
	sshConf := filepath.Join(sshConfigDir, c.Name+".conf")
	sshKnown := filepath.Join(sshConfigDir, c.Name+".known_hosts")
	_, sshConfErr := os.Stat(sshConf)
	_, sshKnownErr := os.Stat(sshKnown)
	sshExists := sshConfErr == nil || sshKnownErr == nil

	if !containerExists && !anyRemoteExists && !sshExists {
		return fmt.Errorf("%s not found", c.Name)
	}

	var retErr error

	if err2 := os.Remove(sshConf); err2 != nil && !os.IsNotExist(err2) {
		retErr = err2
	}
	if err2 := os.Remove(sshKnown); err2 != nil && !os.IsNotExist(err2) {
		retErr = errors.Join(retErr, err2)
	}

	for i := range c.Repos {
		if err := c.repairSubmoduleStores(ctx, c.Repos[i].GitRoot); err != nil {
			retErr = errors.Join(retErr, err)
		}
		if err := c.removeSubmoduleRemotes(ctx, &c.Repos[i]); err != nil {
			retErr = errors.Join(retErr, err)
		}
		gitRoot := c.Repos[i].GitRoot
		if err := c.removeSubmoduleFetchRefs(ctx, gitRoot); err != nil {
			retErr = errors.Join(retErr, err)
		}
		if _, err := c.runCmd(ctx, gitRoot, []string{"git", "remote", "get-url", c.Name}); err == nil {
			if _, err := c.runCmd(ctx, gitRoot, []string{"git", "remote", "remove", c.Name}); err != nil {
				retErr = errors.Join(retErr, err)
			}
		}
	}
	if containerExists {
		if err := c.Runtime.RemoveContainer(ctx, c.Name); err != nil {
			retErr = err
		}
	}
	_, _ = fmt.Fprintf(stdout, "Removed %s\n", c.Name)
	return retErr
}

// UnmappedRepos lists the Git repositories directly in /home/user/src that
// are not a mapped repository's ContainerPath. It reports no nested
// repository or submodule. It needs a running container and makes one SSH
// round trip.
func (c *Container) UnmappedRepos(ctx context.Context) ([]UnmappedRepo, error) {
	args := make([]string, 0, 5+len(c.Repos))
	args = append(args, "bash", "-c", unmappedReposScript, "_", unmappedReposRoot)
	for i := range c.Repos {
		args = append(args, path.Clean(c.Repos[i].ContainerPath))
	}
	out, err := c.runCmd(ctx, "", c.SSHCommand(nil, shellQuoteArgs(args)))
	if err != nil {
		return nil, fmt.Errorf("scan unmapped repositories: %w", err)
	}
	return parseUnmappedRepos(out)
}

// FetchUnmapped fetches the local branches and HEAD of the unmapped
// repository at containerPath, as reported by [Container.UnmappedRepos], into
// the host Git repository at hostRoot. Any host repository works; it is
// typically a checkout of the same forge repository. The refs land under
// [UnmappedFetch.RefPrefix]:
//
//	refs/md/containers/<container>/unmapped/<directory>/HEAD
//	refs/md/containers/<container>/unmapped/<directory>/heads/<branch>
//
// The fetch goes by URL over the container's SSH alias, writes no FETCH_HEAD,
// and adds no remote or other configuration to hostRoot. It force-updates
// these refs, since the container may rewrite history, and prunes those of
// deleted branches. It returns [ErrUnmappedShallow] for a shallow clone
// whose base commit hostRoot lacks rather than making hostRoot shallow;
// fetching hostRoot's origin usually supplies that commit. md never deletes
// these refs; call
// [Container.RemoveUnmappedRefs] once they are no longer needed.
//
// containerPath must be a Git repository directly in /home/user/src, outside
// every mapped repository, and its base name must be a valid Git ref
// component. The container must be running. opts may be nil; FetchOpts.Commit
// commits the repository's pending changes first, like [Container.Fetch].
func (c *Container) FetchUnmapped(ctx context.Context, stdout, stderr io.Writer, containerPath, hostRoot string, opts *FetchOpts) (UnmappedFetch, error) {
	dir, prefix, err := c.unmappedRefPrefix(ctx, containerPath)
	if err != nil {
		return UnmappedFetch{}, err
	}
	if err := c.checkContainerState(ctx, containerMustBeRunning); err != nil {
		return UnmappedFetch{}, err
	}
	inspect := c.SSHCommand(nil, shellQuoteArgs([]string{"bash", "-c", unmappedHeadScript, "_", dir}))
	head, err := c.runCmd(ctx, "", inspect)
	if err != nil {
		return UnmappedFetch{}, fmt.Errorf("inspect unmapped repository %s: %w", dir, err)
	}
	if opts != nil && opts.Commit {
		if err := c.commitPending(ctx, stdout, stderr, dir, opts); err != nil {
			return UnmappedFetch{}, fmt.Errorf("commit in unmapped repository %s: %w", dir, err)
		}
		// The commit moved HEAD.
		if head, err = c.runCmd(ctx, "", inspect); err != nil {
			return UnmappedFetch{}, fmt.Errorf("inspect unmapped repository %s: %w", dir, err)
		}
	}
	headCommit, symref, _ := strings.Cut(head, "\n")
	// Without --update-shallow, Git rejects the refs whose history passes a
	// shallow root that hostRoot lacks, yet exits successfully. The missing
	// HEAD below detects that. The flag would make hostRoot shallow and cut the
	// history of its own branches.
	args := []string{
		"git", "fetch", "-q", "--atomic", "--prune", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head",
		"user@" + c.Name + ":" + dir, "+refs/heads/*:" + prefix + "heads/*", "+HEAD:" + prefix + "HEAD",
	}
	// git and ssh explain a failure only on stderr; keep its end for the error.
	diagnostic := &tailWriter{max: 4096}
	if err := c.runCmdOut(ctx, hostRoot, args, stdout, io.MultiWriter(stderr, diagnostic)); err != nil {
		return UnmappedFetch{}, commandErrorWithStderr("fetch unmapped repository "+dir, err, string(diagnostic.buf))
	}
	g := &git.Checkout{Root: hostRoot, Logger: c.Logger}
	refs, err := g.RunGit(ctx, "for-each-ref", "--format=%(objectname) %(refname)", prefix)
	if err != nil {
		return UnmappedFetch{}, err
	}
	branch, _ := strings.CutPrefix(symref, "refs/heads/")
	f := UnmappedFetch{RefPrefix: prefix, Branch: branch}
	for line := range strings.SplitSeq(refs, "\n") {
		commit, ref, _ := strings.Cut(line, " ")
		if ref == prefix+"HEAD" {
			f.HEAD = commit
		} else if b, ok := strings.CutPrefix(ref, prefix+"heads/"); ok {
			f.Branches = append(f.Branches, FetchedBranch{BranchName: b, CommitHash: commit})
		}
	}
	if f.HEAD == "" {
		return UnmappedFetch{}, fmt.Errorf("fetch unmapped repository %s: %w; fetch the host checkout's origin, or run git fetch --unshallow in the container repository", dir, ErrUnmappedShallow)
	}
	if f.HEAD != headCommit {
		return UnmappedFetch{}, fmt.Errorf("fetch unmapped repository %s: HEAD moved from %s during the fetch; retry", dir, headCommit)
	}
	return f, nil
}

// RemoveUnmappedRefs deletes the refs that [Container.FetchUnmapped] wrote
// for containerPath in the host Git repository at hostRoot. It leaves the
// refs of other directories and containers, and the submodule pins, in
// place. md cannot know which host repositories a caller fetched into, so
// [Container.Purge] does not call it. It needs no container.
func (c *Container) RemoveUnmappedRefs(ctx context.Context, containerPath, hostRoot string) error {
	_, prefix, err := c.unmappedRefPrefix(ctx, containerPath)
	if err != nil {
		return err
	}
	g := &git.Checkout{Root: hostRoot, Logger: c.Logger}
	gd, err := g.RunGit(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	return deleteStoreRefs(ctx, c.objectStore(gd), prefix)
}

// DiscoverSubmodules discovers the declared, initialized submodule tree below
// a mapped repository. Discovery can locate detached worktrees and modules
// whose host stores are absent. It leaves both checkouts intact.
func (c *Container) DiscoverSubmodules(ctx context.Context, repoIdx int) (SubmoduleTree, error) {
	if repoIdx < 0 || repoIdx >= len(c.Repos) {
		return nil, fmt.Errorf("repo index %d out of range", repoIdx)
	}
	return c.discoverSubmodules(ctx, &c.Repos[repoIdx])
}

// FetchRecursive collects the mapped branches and initialized descendant HEADs
// into host object stores. With Commit set, descendants commit before their
// parents so each parent records updated Gitlinks. Detached child HEADs stay
// detached. Host worktrees, local branches and integration points stay in place.
//
// The returned Gitlinks come from the immutable fetched parent commits. Their
// pins are verified and retained in the corresponding child stores, including
// pins from older revisions of initialized parents. Pins remain retained until
// Purge. Named branch and descendant HEAD refs track the latest fetch. An absent checkout or a
// declaration with a different name or URL is outside the discovered tree.
// Earlier successful commits and transfers remain available if a later step
// fails, and the caller can retry.
func (c *Container) FetchRecursive(ctx context.Context, stdout, stderr io.Writer, repoIdx int, opts *FetchOpts) (FetchedRepository, error) {
	if repoIdx < 0 || repoIdx >= len(c.Repos) {
		return FetchedRepository{}, fmt.Errorf("repo index %d out of range", repoIdx)
	}
	if err := c.checkContainerState(ctx, containerMustBeRunning); err != nil {
		return FetchedRepository{}, err
	}
	if err := c.repairSubmoduleStores(ctx, c.Repos[repoIdx].GitRoot); err != nil {
		return FetchedRepository{}, err
	}
	return c.fetchRecursive(ctx, stdout, stderr, &c.Repos[repoIdx], opts)
}

// RepoTarget selects a configured repository or one of its initialized
// submodules for Push, Pull, and Diff. The zero value selects the first
// configured repository. Each operation resolves its target independently
// and leaves [Container].Repos unchanged.
type RepoTarget struct {
	// RepoIndex identifies the configured repository in Container.Repos.
	RepoIndex int
	// Submodule is a forward-slash path relative to the configured repository.
	// Leave it empty to target the configured repository.
	Submodule string
	// Branch selects a local submodule branch with an upstream. Leave it empty
	// to use the host submodule's current branch for Push, Pull, and full diffs.
	// A default diff with no Branch compares against the host superproject pin.
	// Only submodule targets accept Branch.
	Branch string
}

// Push force-pushes local state for target into the container, saving a
// backup when container commits would be lost. It returns the backup
// branch name, or an empty string when every update preserves container history.
// A configured repository target syncs every mapped branch.
func (c *Container) Push(ctx context.Context, stdout, stderr io.Writer, target RepoTarget) (string, error) {
	r, err := c.resolveRepoTarget(ctx, target)
	if err != nil {
		return "", err
	}
	if err := c.prepareRepoTarget(ctx, r); err != nil {
		return "", err
	}
	if err := r.validateMappedBranchUpstreams(ctx, c.Logger); err != nil {
		return "", err
	}
	g := &git.Checkout{Root: r.GitRoot, Logger: c.Logger}
	mp := shellQuote(r.ContainerPath)
	identity, err := r.gitIdentity(ctx, c.Logger)
	if err != nil {
		return "", err
	}
	// Refuse if there are pending local changes on any mapped branch.
	currentBranch, err := g.RunGit(ctx, "branch", "--show-current")
	if err != nil {
		return "", fmt.Errorf("reading current branch: %w", err)
	}
	if slices.Contains(r.Branches, currentBranch) {
		status, err := g.RunGit(ctx, "status", "--porcelain", "--untracked-files=no")
		if err != nil {
			return "", fmt.Errorf("checking local changes: %w", err)
		}
		if status != "" {
			return "", fmt.Errorf("there are pending changes on branch %s locally. Please commit or stash them before pushing", currentBranch)
		}
	}
	transfer, err := c.pushMappedBranchRefs(ctx, stdout, stderr, r)
	if err != nil {
		return "", err
	}
	backupBranch := "backup-" + time.Now().Format("20060102-150405")
	// The incoming refs now hold the host commits without moving container
	// branches. Commit pending work before checking which histories a reset loses.
	backupCommands := make([]string, 0, 8+2*len(r.Branches))
	backupCommands = append(backupCommands, noOptionalLocks, "cd "+mp)
	backupCommands = append(backupCommands, gitIdentityCommands("--local", identity)...)
	backupCommands = append(backupCommands,
		"git add .",
		"diff_status=0",
		"{ git diff --quiet HEAD -- . || diff_status=$?; if [ \"$diff_status\" -gt 1 ]; then exit \"$diff_status\"; fi; if [ \"$diff_status\" -ne 0 ]; then git commit -q -m 'Backup before push' >&2; fi; }",
	)
	backupCommands = append(backupCommands, backupContainerBranchesCommands(transfer.bases, backupBranch, r.submodule)...)
	var backupOut bytes.Buffer
	if err := c.runCmdOut(ctx, "", c.SSHCommand(nil, strings.Join(backupCommands, " && ")), &backupOut, stderr); err != nil {
		return "", fmt.Errorf("backing up container state: %w", err)
	}
	backupBranch = strings.TrimSpace(backupOut.String())
	if err := c.syncSubmoduleRefs(ctx, r); err != nil {
		return "", err
	}
	// Configure remotes before moving the branches; the branch resets depend on the
	// refs and upstreams set by the preceding push.
	if err := c.configureContainerRemotes(ctx, stdout, stderr, r, true, transfer.setupCommands()...); err != nil {
		return "", err
	}
	if err := c.recordHostBranchSyncPoints(ctx, r); err != nil {
		return "", err
	}
	// Update host's remote-tracking refs for all branches.
	for _, b := range r.Branches {
		if err := c.runCmdOut(ctx, r.GitRoot, []string{"git", "update-ref", remoteTrackingRef(c.Name, b), "refs/heads/" + b}, stdout, stderr); err != nil {
			c.Logger.WarnContext(ctx, "failed to update host tracking ref", "branch", b, "err", err)
		}
	}
	return backupBranch, nil
}

// Fetch fetches the mapped branches of Repos[repoIdx] from the container and
// updates the host's remote-tracking refs without integrating them. It returns
// the exact branch tips fetched and does not change the base reported by
// [Container.Diff].
//
// The zero FetchOpts fetches only what the container already committed, which
// leaves its history and working tree untouched. Set FetchOpts.Commit to commit
// the container's pending changes first, so the host receives them too.
//
// opts may be nil, which selects the default of the zero FetchOpts.
func (c *Container) Fetch(ctx context.Context, stdout, stderr io.Writer, repoIdx int, opts *FetchOpts) ([]FetchedBranch, error) {
	if len(c.Repos) == 0 {
		return nil, errors.New("container has no repos")
	}
	if repoIdx < 0 || repoIdx >= len(c.Repos) {
		return nil, fmt.Errorf("repo index %d out of range [0, %d)", repoIdx, len(c.Repos))
	}
	if err := c.checkContainerState(ctx, containerMustBeRunning); err != nil {
		return nil, err
	}
	return c.fetchWithSubmoduleTree(ctx, stdout, stderr, &c.Repos[repoIdx], opts, nil)
}

// Pull fetches changes from the container and integrates the target branches
// into the local repository. Like [Container.FetchRecursive], it commits and
// fetches initialized descendants first and retains the commits that the
// fetched branches pin. When a mapped branch is checked out, it then checks out
// those submodules at the new pins, leaving host submodules with local work in
// place.
//
// opts controls AI commit message generation. Pass nil to use a default message.
func (c *Container) Pull(ctx context.Context, stdout, stderr io.Writer, target RepoTarget, opts *PullOpts) error {
	if opts == nil {
		opts = &PullOpts{}
	}
	r, err := c.resolveRepoTarget(ctx, target)
	if err != nil {
		return err
	}
	g := &git.Checkout{Root: r.GitRoot, Logger: c.Logger}
	rebaseActive, err := gitRebaseInProgress(ctx, g)
	if err != nil {
		return fmt.Errorf("checking for an existing rebase: %w", err)
	}
	if rebaseActive {
		return errors.New("a rebase is already in progress locally. Complete or abort it before pulling")
	}
	currentBranch, err := g.RunGit(ctx, "branch", "--show-current")
	if err != nil {
		return fmt.Errorf("reading current branch: %w", err)
	}
	status, err := g.RunGit(ctx, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return fmt.Errorf("checking local changes: %w", err)
	}
	if status != "" {
		if currentBranch != "" {
			return fmt.Errorf("there are pending changes on branch %s locally. Please commit or stash them before pulling", currentBranch)
		}
		return errors.New("there are pending changes locally. Please commit or stash them before pulling")
	}
	previousTips := make(map[string]string, len(r.Branches))
	for _, branch := range r.Branches {
		ref := remoteTrackingRef(c.Name, branch)
		exists, err := g.RefExists(ctx, ref)
		if err != nil {
			return fmt.Errorf("checking previous container ref %s: %w", ref, err)
		}
		if !exists {
			continue
		}
		tip, err := g.RunGit(ctx, "rev-parse", ref)
		if err != nil {
			return fmt.Errorf("reading previous container ref %s: %w", ref, err)
		}
		previousTips[branch] = tip
	}
	// Pull integrates the container's work into the host branch, so anything
	// still pending in the container has to become a commit first.
	if err := c.prepareRepoTarget(ctx, r); err != nil {
		return err
	}
	result, err := c.fetchRecursive(ctx, stdout, stderr, r, &FetchOpts{Provider: opts.Provider, ContextTokens: opts.ContextTokens, Commit: true, NoVerify: opts.NoVerify})
	if err != nil {
		return err
	}
	// Save the original commit when detached so it can be restored after integration.
	origCommit := ""
	if currentBranch == "" {
		origCommit, err = g.RevParse(ctx, "HEAD")
		if err != nil {
			return fmt.Errorf("reading detached HEAD: %w", err)
		}
	}
	// Integration moves the host worktree only when a mapped branch is checked
	// out, and the submodule checkouts follow it.
	checkoutSubmodules := slices.Contains(r.Branches, currentBranch)
	oldHead := ""
	if checkoutSubmodules {
		if oldHead, err = g.RevParse(ctx, "HEAD"); err != nil {
			return fmt.Errorf("reading HEAD: %w", err)
		}
	}
	integrationErr := c.pullBranches(ctx, stdout, stderr, g, r.Branches, previousTips)
	if integrationErr != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		recoveryErr := c.recoverPullCheckout(cleanupCtx, stdout, stderr, g, currentBranch, origCommit)
		return errors.Join(integrationErr, recoveryErr)
	}
	restoreErr := c.restorePullCheckout(context.WithoutCancel(ctx), stdout, stderr, g, currentBranch, origCommit)
	syncCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	syncErr := c.recordFetchedBranchSyncPoints(syncCtx, r, result.Branches)
	if restoreErr != nil || !checkoutSubmodules {
		return errors.Join(syncErr, restoreErr)
	}
	return errors.Join(syncErr, c.checkoutPulledSubmodules(ctx, stdout, stderr, r.GitRoot, oldHead, result.Submodules))
}

// Diff writes the container checkout's changes, including untracked files.
//
// A submodule target with no branch override uses the pin in its immediate
// host superproject's HEAD. Other targets verify that the mapped or selected
// branch upstreams match the host and compare against the recorded integration
// point. Set DiffOpts.Full to compare against the upstream merge base instead.
//
// opts may be nil, which selects the default of the zero DiffOpts.
//
// When stdout is a terminal, a TTY is allocated so git's pager and colors work.
func (c *Container) Diff(ctx context.Context, stdout, stderr io.Writer, target RepoTarget, opts *DiffOpts) error {
	if opts == nil {
		opts = &DiffOpts{}
	}
	req, err := c.prepareDiff(ctx, target, opts.Full)
	if err != nil {
		return err
	}
	req.extraArgs = opts.Args
	req.quiet = slices.Contains(opts.Args, "--quiet")
	req.exitOnDiff = req.quiet || slices.Contains(opts.Args, "--exit-code")
	sshOpts := []string{"-q"}
	isTTY := false
	if f, ok := stdout.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		sshOpts = append(sshOpts, "-t")
		isTTY = true
	}
	sshArgs := c.SSHCommand(sshOpts, gitDiffCommand(req))
	c.Logger.Log(ctx, slog.LevelDebug, "ssh", "cmd", sshArgs)
	cmd := exec.CommandContext(ctx, sshArgs[0]) //nolint:gosec // args are from trusted SSH config
	cmd.Env = c.commandEnv()
	if isTTY {
		cmd.Stdin = os.Stdin
	}
	sshPath, err := exec.LookPath(sshArgs[0])
	if err != nil {
		return fmt.Errorf("ssh not found: %w", err)
	}
	cmd.Path = sshPath
	cmd.Args = sshArgs
	cmd.Stdout = stdout
	var sshStderr bytes.Buffer
	cmd.Stderr = &sshStderr
	runErr := cmd.Run()
	differencesFound := false
	if runErr != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](runErr); ok && exitErr.ExitCode() == diffFoundSSHExitCode {
			differencesFound = true
		} else {
			return commandErrorWithStderr(fmt.Sprintf("running diff in container %q over SSH", c.Name), runErr, sshStderr.String())
		}
	}
	if stderr != nil {
		if _, err := stderr.Write(sshStderr.Bytes()); err != nil {
			return fmt.Errorf("writing SSH stderr: %w", err)
		}
	}
	if differencesFound {
		return ErrDiffFound
	}
	return nil
}

// diffRequest is the resolved input of one container diff.
type diffRequest struct {
	submodule     bool
	repo          string
	baseCommit    string
	primaryBranch string
	defaultRemote string
	defaultBranch string
	extraArgs     []string
	exitOnDiff    bool
	full          bool
	quiet         bool
}

func gitDiffCommand(req *diffRequest) string {
	diffArgs := ""
	if len(req.extraArgs) != 0 {
		quotedArgs := make([]string, len(req.extraArgs))
		for i, a := range req.extraArgs {
			quotedArgs[i] = shellQuote(a)
		}
		diffArgs = " " + strings.Join(quotedArgs, " ")
	}
	exitOnDiffFlag := "0"
	if req.exitOnDiff {
		exitOnDiffFlag = "1"
	}
	var baseRefCommand string
	switch {
	case req.baseCommit != "":
		baseRefCommand = "diff_base_ref=" + shellQuote(req.baseCommit)
	case req.full:
		baseRefCommand = gitDiffBaseRefCommand(req.primaryBranch, req.defaultRemote, req.defaultBranch, req.submodule)
	default:
		baseRefCommand = gitIntegrationBaseRefCommand(req.primaryBranch, req.defaultRemote, req.defaultBranch, req.quiet, req.submodule)
	}
	commands := []string{
		"cd " + shellQuote(req.repo) + " || exit 2",
		baseRefCommand,
		noOptionalLocks,
		`index_path=$(git rev-parse --git-path index) || exit 2`,
		`tmp_index=$(mktemp) || exit 2`,
		`diff_stdout=$(mktemp) || exit 2`,
		`diff_stderr=$(mktemp) || exit 2`,
		`add_stderr=$(mktemp) || exit 2`,
		`untracked_paths=$(mktemp) || exit 2`,
		`trap 'rm -f "$tmp_index" "$diff_stdout" "$diff_stderr" "$add_stderr" "$untracked_paths"' EXIT`,
		// Preserve the index timestamp so Git keeps its racy-clean checks valid.
		// Recreating it before a retry also drops intent-to-add entries for files
		// that vanished during the previous diff. A path that is already gone when
		// the index is built -- a build rewriting generated files -- has no contents
		// to diff and is skipped rather than failing the whole run.
		`prepare_diff_index() {
	cp -p "$index_path" "$tmp_index" &&
		git ls-files -z --others --exclude-standard -- . > "$untracked_paths" || return 1
	while IFS= read -r -d '' path; do
		# An untracked nested repository is reported as a directory and has no
		# file contents to diff.
		if [ -d "$path" ]; then continue; fi
		if ! GIT_INDEX_FILE="$tmp_index" git add -N -- "$path" 2> "$add_stderr"; then
			if [ ! -e "$path" ] && [ ! -L "$path" ]; then continue; fi
			cat "$add_stderr" >&2
			return 1
		fi
	done < "$untracked_paths"
}`,
		`prepare_diff_index || exit 2`,
		"diff_attempt=0",
		`while :; do
	: > "$diff_stdout"
	: > "$diff_stderr"
	diff_status=0
	if [ -t 1 ]; then
		exec 3>&1
	else
		exec 3> "$diff_stdout"
	fi
	GIT_INDEX_FILE="$tmp_index" git diff "$diff_base_ref"` + diffArgs + ` -- . >&3 2> "$diff_stderr" || diff_status=$?
	exec 3>&-
	if [ "$diff_status" -le 1 ]; then
		if [ ! -t 1 ]; then cat "$diff_stdout" || exit 2; fi
		cat "$diff_stderr" >&2 || exit 2
		break
	fi
	vanished_untracked=0
	while IFS= read -r -d '' path; do
		if [ ! -e "$path" ] && [ ! -L "$path" ]; then
			vanished_untracked=1
			break
		fi
	done < "$untracked_paths"
	if [ "$diff_attempt" -ge 2 ] || [ "$vanished_untracked" -eq 0 ] || ! grep -q "^fatal: stat .*: No such file or directory$" "$diff_stderr"; then
		cat "$diff_stderr" >&2
		exit 2
	fi
	diff_attempt=$((diff_attempt + 1))
	prepare_diff_index || exit 2
done`,
		"if [ " + exitOnDiffFlag + ` -eq 1 ] && [ "$diff_status" -eq 1 ]; then exit ` + strconv.Itoa(diffFoundSSHExitCode) + `; fi`,
	}
	return strings.Join(commands, "; ")
}

// forkRepoPlan is the validated result of matching a fork spec against the
// source container's repos: destination primaries for the source repos (in
// source order) and the resolved new repos to add (in caller order).
type forkRepoPlan struct {
	srcDest    []string
	extraRepos []Repo
	extraDest  []string
}

type forkPreflight struct {
	sourceUpstreams   []branchUpstreamSpec
	sourceSyncRefspec [][]string
	extraBases        [][]containerBranchBase
	extraRefspecs     [][]string
}

func preflightForkRepos(ctx context.Context, logger *slog.Logger, sourceRepos, extraRepos, forkRepos []Repo) (*forkPreflight, error) {
	preflight := &forkPreflight{
		sourceUpstreams:   make([]branchUpstreamSpec, len(sourceRepos)),
		sourceSyncRefspec: make([][]string, len(sourceRepos)),
		extraBases:        make([][]containerBranchBase, len(extraRepos)),
		extraRefspecs:     make([][]string, len(extraRepos)),
	}
	for i := range sourceRepos {
		r := &sourceRepos[i]
		upstreams, err := r.resolveForkUpstreams(ctx, logger)
		if err != nil {
			return nil, fmt.Errorf("preflight source repo %s: %w", r.GitRoot, err)
		}
		preflight.sourceUpstreams[i] = upstreams[r.Branches[0]]
		refspecs, err := r.containerSyncRefspecs(ctx, logger, upstreams)
		if err != nil {
			return nil, fmt.Errorf("preflight source repo %s refs: %w", r.GitRoot, err)
		}
		preflight.sourceSyncRefspec[i] = refspecs
	}
	for i := range extraRepos {
		src := &extraRepos[i]
		dst := &forkRepos[len(sourceRepos)+i]
		upstreams, err := src.resolveForkUpstreams(ctx, logger)
		if err != nil {
			return nil, fmt.Errorf("preflight extra repo %s: %w", src.GitRoot, err)
		}
		bases := make([]containerBranchBase, len(src.Branches))
		refspecs := make([]string, len(src.Branches))
		for j, branch := range src.Branches {
			incoming := containerIncomingRefPrefix + dst.Branches[j]
			spec := upstreams[branch]
			bases[j] = containerBranchBase{
				branch:         dst.Branches[j],
				ref:            incoming,
				destination:    incoming,
				upstreamRemote: spec.remote,
				upstreamBranch: spec.branch,
				pushRemote:     spec.pushRemote,
			}
			refspecs[j] = "refs/heads/" + branch + ":" + incoming
		}
		syncRefspecs, err := src.containerSyncRefspecs(ctx, logger, upstreams)
		if err != nil {
			return nil, fmt.Errorf("preflight extra repo %s refs: %w", src.GitRoot, err)
		}
		preflight.extraBases[i] = bases
		preflight.extraRefspecs[i] = appendUniqueRefspecs(refspecs, syncRefspecs...)
	}
	return preflight, nil
}

// planFork validates spec against sourceRepos and resolves the new repos. Every
// source repo must have a spec entry whose SourceBranches (when given) match the
// recorded branches; entries for repos not in sourceRepos become new repos, with
// their source branches defaulting to the repo's default upstream branch.
func planFork(ctx context.Context, logger *slog.Logger, excludedRemote string, sourceRepos []Repo, spec []ForkRepo) (*forkRepoPlan, error) {
	// Index the spec by GitRoot, rejecting duplicates and empty destinations.
	byRoot := make(map[string]ForkRepo, len(spec))
	for _, fr := range spec {
		if fr.DestPrimary == "" {
			return nil, fmt.Errorf("repo %s: empty DestPrimary in ForkOpts.Repos", fr.GitRoot)
		}
		if _, dup := byRoot[fr.GitRoot]; dup {
			return nil, fmt.Errorf("repo %s listed twice in ForkOpts.Repos", fr.GitRoot)
		}
		byRoot[fr.GitRoot] = fr
	}

	// Every source-container repo must have a spec, and its carried branches must
	// match what the snapshot recorded.
	sourceRoots := make(map[string]struct{}, len(sourceRepos))
	srcDest := make([]string, len(sourceRepos))
	for i := range sourceRepos {
		r := &sourceRepos[i]
		sourceRoots[r.GitRoot] = struct{}{}
		fr, ok := byRoot[r.GitRoot]
		if !ok {
			return nil, fmt.Errorf("source-container repo %s missing from ForkOpts.Repos", r.GitRoot)
		}
		if len(fr.SourceBranches) != 0 && !slices.Equal(fr.SourceBranches, r.Branches) {
			return nil, fmt.Errorf("repo %s: SourceBranches %v do not match the source container's %v", r.GitRoot, fr.SourceBranches, r.Branches)
		}
		// The fork gets its own branch, so the destination must be a new name.
		// Reusing any mapped branch would map one host branch into two
		// containers, and Fork force-resets the destination host branch before
		// renaming the container's primary onto it.
		if slices.Contains(r.Branches, fr.DestPrimary) {
			return nil, fmt.Errorf("repo %s: DestPrimary %q is already a mapped branch of the source container; choose a new branch name", r.GitRoot, fr.DestPrimary)
		}
		srcDest[i] = fr.DestPrimary
	}

	// Remaining specs are new repos, kept in caller order. Default the source
	// branches to the repo's default upstream branch (the branch to push from the
	// host), matching how Launch resolves defaults for its repos.
	plan := &forkRepoPlan{srcDest: srcDest}
	for _, fr := range spec {
		if _, isSource := sourceRoots[fr.GitRoot]; isSource {
			continue
		}
		r := Repo{
			GitRoot:       fr.GitRoot,
			Branches:      slices.Clone(fr.SourceBranches),
			ContainerPath: fr.ContainerPath,
			TagRegexp:     fr.TagRegexp,
		}
		r.populateContainerPath()
		r.ContainerPath = ResolveContainerPath(r.ContainerPath)
		if err := r.resolveRemotes(ctx, logger, excludedRemote); err != nil {
			return nil, fmt.Errorf("resolving remotes for extra repo %s: %w", r.GitRoot, err)
		}
		if err := r.ResolveDefaults(ctx, logger); err != nil {
			return nil, fmt.Errorf("resolving defaults for extra repo %s: %w", r.GitRoot, err)
		}
		if len(r.Branches) == 0 {
			r.Branches = []string{r.DefaultBranch}
		}
		if err := r.Validate(); err != nil {
			return nil, fmt.Errorf("extra repo %s: %w", r.GitRoot, err)
		}
		if slices.Contains(r.Branches, fr.DestPrimary) {
			return nil, fmt.Errorf("extra repo %s: DestPrimary %q is already one of its source branches; choose a new branch name", r.GitRoot, fr.DestPrimary)
		}
		plan.extraRepos = append(plan.extraRepos, r)
		plan.extraDest = append(plan.extraDest, fr.DestPrimary)
	}
	return plan, nil
}

// Fork snapshots a running or stopped container and creates a new one where each mapped
// repository is checked out on a new primary branch.
//
// The snapshot preserves the container's entire filesystem (installed
// packages, build artifacts, etc.) while giving each repo a fresh primary
// branch that diverges from the source container's working state. Extra mapped
// branches keep their original names.
//
// Branch naming: the caller supplies the full repo set via ForkOpts.Repos, each
// entry naming its DestPrimary. Fork uses those names verbatim and only rejects
// a name the repo already maps, which it would destroy. Allocating a free name
// and avoiding other containers' branches belongs to the caller, symmetric with
// Launch, where the caller owns branch names too.
//
// If setup fails, Fork removes the partial container and restores or deletes
// destination host branches that still point to the commits written by this
// attempt. Branches moved concurrently are preserved and reported.
func (c *Container) Fork(ctx context.Context, stdout, stderr io.Writer, opts *ForkOpts) (_ *Container, retErr error) {
	attempt := forkAttempt{source: c}
	defer func() {
		if retErr == nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		retErr = errors.Join(retErr, attempt.rollback(cleanupCtx))
	}()

	if err := c.checkContainerState(ctx, containerMayBeStopped); err != nil {
		return nil, err
	}

	plan, err := planFork(ctx, c.Logger, c.Name, c.Repos, opts.Repos)
	if err != nil {
		return nil, err
	}
	extraRepos := plan.extraRepos

	// Build the destination repo list: source repos (c.Repos order) then extras,
	// each with its primary renamed to the caller's DestPrimary. Non-primary
	// branches keep their source names.
	allSrc := append(slices.Clone(c.Repos), extraRepos...)
	dests := append(slices.Clone(plan.srcDest), plan.extraDest...)
	forkRepos := slices.Clone(allSrc)
	for i := range allSrc {
		branches := slices.Clone(allSrc[i].Branches)
		branches[0] = dests[i]
		forkRepos[i].Branches = branches
	}
	preflight, err := preflightForkRepos(ctx, c.Logger, c.Repos, extraRepos, forkRepos)
	if err != nil {
		return nil, err
	}
	if err := c.ensureSSH(stdout); err != nil {
		return nil, err
	}

	// Snapshot the source container, stripping all labels so
	// createContainer sets them fresh on the forked container.
	// docker commit bakes container labels into the image; any label
	// not explicitly re-set by createContainer would leak through.
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return nil, fmt.Errorf("generating fork snapshot suffix: %w", err)
	}
	snapshotImage := fmt.Sprintf("md-fork-%s-%s", c.Name, hex.EncodeToString(suffix[:]))
	attempt.snapshotImage = snapshotImage
	if !opts.Quiet {
		_, _ = fmt.Fprintf(stdout, "- Snapshotting container %s → %s ...\n", c.Name, snapshotImage)
	}
	// Inspect the source for snapshot labels and the memory limit to inherit.
	sourceInfo, err := c.Runtime.InspectInfo(ctx, c.Name)
	if err != nil {
		return nil, fmt.Errorf("inspecting source container: %w", err)
	}
	commitArgs := []string{"commit"}
	for _, change := range forkSnapshotConfigChanges(strings.Join(slices.Sorted(maps.Keys(sourceInfo.Labels)), " "), time.Now()) {
		commitArgs = append(commitArgs, "--change", change)
	}
	commitArgs = append(commitArgs, c.Name, snapshotImage)
	// Create the new container handle with destination branches.
	fork, err := c.Container(forkRepos...)
	if err != nil {
		return nil, fmt.Errorf("fork container: %w", err)
	}
	attempt.fork = fork

	// Start the new container from the snapshot image.
	if !opts.Quiet {
		_, _ = fmt.Fprintf(stdout, "- Starting forked container %s ...\n", fork.Name)
	}
	startOpts := opts.startOptions(sourceInfo.MemoryLimit)
	fork.Display = startOpts.Display
	fork.Tailscale = startOpts.tailscale()
	fork.TailscaleTags = startOpts.tailscaleTags()
	fork.USB = startOpts.USB
	fork.Sudo = startOpts.Sudo
	// Protect the snapshot from its creation until its container exists.
	err = func() error {
		if err := c.lockBuild(ctx, stdout, opts.Quiet); err != nil {
			return err
		}
		defer c.unlockBuild(ctx)
		if _, err := c.Runtime.Run(ctx, "", commitArgs...); err != nil {
			return fmt.Errorf("docker commit: %w", err)
		}
		attempt.snapshotCreated = true
		// Generate the short-lived key after lock contention and snapshotting.
		if err := prepareTailscaleAuthKey(ctx, startOpts); err != nil {
			return err
		}
		return fork.createContainer(ctx, stdout, stderr, startOpts, snapshotImage)
	}()
	if err != nil {
		return nil, err
	}
	if err := fork.configureLaunchedContainer(ctx, stdout, stderr, startOpts); err != nil {
		return nil, err
	}
	if !startOpts.Sudo {
		if err := fork.revokeSudo(ctx); err != nil {
			return nil, err
		}
	}
	if !opts.Quiet {
		_, _ = fmt.Fprintf(stdout, "- Removing temporary snapshot tag %s ...\n", snapshotImage)
	}
	if err := fork.untagImage(ctx, snapshotImage); err != nil {
		return nil, err
	}
	attempt.snapshotCreated = false

	// Wait for SSH and set up repos.
	addr := fmt.Sprintf("localhost:%d", fork.SSHPort)
	if err := waitForTCP(ctx, addr, time.Now().Add(containerSSHReadyTimeout)); err != nil {
		return nil, fmt.Errorf("waiting for SSH on forked container: %w", err)
	}
	if err := fork.waitForSSH(ctx, time.Now().Add(containerSSHReadyTimeout)); err != nil {
		return nil, fmt.Errorf("SSH handshake on forked container: %w", err)
	}
	if err := fork.configureGlobalGitIdentity(ctx, stdout, stderr); err != nil {
		return nil, err
	}

	// Restore ownership before running Git. Under rootless podman, `commit` does
	// not round-trip the keep-id uid mapping, so every file the source
	// container owned as `user` re-appears root-owned in the fork. For the
	// repos that breaks git with "detected dubious ownership" and leaves them
	// unwritable during git-receive-pack; elsewhere in the home it would break
	// a forked agent's writes. A fresh home has no legitimately root-owned
	// files, so restoring every root-owned file to `user` (as root, which
	// start.sh runs as) is both safe and complete. See docs/ROOTLESS.md.
	//
	// `find -xdev` stays on the container's own filesystem, so it never
	// descends into a bind-mounted host directory (which keep-id presents as
	// user-owned anyway) — host ownership is never rewritten, the reason `:U`
	// was rejected. `-uid 0` restores only the collapsed files. `chown -h`
	// restores symlinks themselves, including dangling links, without touching
	// targets outside this walk.
	user, err := c.userIdentity(ctx)
	if err != nil {
		return nil, err
	}
	if user.keepID {
		if _, err := c.Runtime.Run(ctx, "", "exec", "--user", "0:0", fork.Name, "find", containerHomeDir, "-xdev", "-uid", "0", "-exec", "chown", "-h", "user:user", "{}", "+"); err != nil {
			return nil, fmt.Errorf("restoring ownership on forked container: %w", err)
		}
	}

	// Refresh cached host refs directly into the new fork. This also supports a
	// stopped source container, which cannot be updated before snapshotting.
	for i := range c.Repos {
		if err := fork.pushContainerRefs(ctx, &c.Repos[i], preflight.sourceSyncRefspec[i]); err != nil {
			return nil, fmt.Errorf("syncing fork remote branches: %w", err)
		}
	}

	// The snapshot preserves source refs, so fetch them from the running fork
	// instead of restarting the stopped source container.
	if !opts.Quiet {
		_, _ = fmt.Fprintln(stdout, "- Creating local branches ...")
	}
	for i := range c.Repos {
		r := &c.Repos[i]
		if err := c.runCmdOut(ctx, r.GitRoot, append([]string{"git", "fetch", "-q", fork.Name}, r.Branches...), stdout, stderr); err != nil {
			return nil, fmt.Errorf("fetching %s from forked container: %w", r.ContainerPath, err)
		}
		fetchedRef := fork.Name + "/" + r.Branches[0]
		newBranch := fork.Repos[i].Branches[0]
		change, err := r.createForkHostBranch(ctx, c.Logger, newBranch, fetchedRef, preflight.sourceUpstreams[i])
		attempt.hostBranches = append(attempt.hostBranches, change)
		if err != nil {
			return nil, fmt.Errorf("creating host branch for %s: %w", r.ContainerPath, err)
		}
	}

	sshCommandDeadline := time.Now().Add(containerSSHCommandRetryTimeout)

	// Send .env into the forked container.
	roots := make([]string, len(forkRepos))
	for i := range forkRepos {
		roots[i] = forkRepos[i].GitRoot
	}
	envContent, err := envFileContent(roots, startOpts.ExtraEnv)
	if err != nil {
		return nil, err
	}
	sshEnvArgs := fork.SSHCommand(nil, "cat > /home/user/.env")
	fork.Logger.Log(ctx, slog.LevelDebug, "ssh", "cmd", sshEnvArgs)
	for {
		cmd := exec.CommandContext(ctx, sshEnvArgs[0], sshEnvArgs[1:]...) //nolint:gosec // args are from trusted SSH config
		cmd.Env = fork.commandEnv()
		cmd.Stdin = bytes.NewReader(envContent)
		out, err := cmd.CombinedOutput()
		if err == nil {
			break
		}
		exitErr, ok := errors.AsType[*exec.ExitError](err)
		if !ok || exitErr.ExitCode() != 255 || time.Now().After(sshCommandDeadline) {
			return nil, fmt.Errorf("copying .env to forked container: %w\n%s", err, out)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Inside the forked container: rename source repo branches and push extra
	// repos as new.
	if !opts.Quiet {
		_, _ = fmt.Fprintln(stdout, "- Setting up branches in forked container ...")
	}
	for i := range c.Repos {
		r := &c.Repos[i]
		oldPrimary := r.Branches[0]
		newPrimary := fork.Repos[i].Branches[0]
		// Apply the host's current remote and upstream configuration after
		// renaming the snapshotted source branch. Record every committed branch
		// tip as freshly synchronized because the host fetched them above.
		renameCommands := make([]string, 1, len(fork.Repos[i].Branches)+2)
		renameCommands[0] = forkPrimaryBranchSetupCommand(oldPrimary, newPrimary)
		renameCommands = append(renameCommands, forkSyncPointCommands(oldPrimary, fork.Repos[i].Branches)...)
		if err := fork.configureContainerRemotes(ctx, stdout, stderr, &fork.Repos[i], true, renameCommands...); err != nil {
			return nil, fmt.Errorf("renaming branch for %s: %w", r.ContainerPath, err)
		}
		if err := c.runCmdOut(ctx, fork.Repos[i].GitRoot, []string{"git", "fetch", "-q", fork.Name, newPrimary}, stdout, stderr); err != nil {
			return nil, fmt.Errorf("fetching %s from fork: %w", newPrimary, err)
		}
	}
	// Push extra repos into the container using source branches, set up
	// destination branches inside.
	nSrc := len(c.Repos)
	for i := range extraRepos {
		src := &extraRepos[i]
		dst := &forkRepos[nSrc+i]
		if err := fork.initContainerRepo(ctx, src.GitRoot, src.ContainerPath, stdout, stderr); err != nil {
			return nil, fmt.Errorf("init extra repo %s in container: %w", src.ContainerPath, err)
		}
		bases := preflight.extraBases[i]
		refspecs := appendUniqueRefspecs(preflight.extraRefspecs[i], branchSyncRefspecs(src.Branches, dst.Branches)...)
		if err := c.pushRefspecs(ctx, src.GitRoot, nil, fork.Name, refspecs, true, stdout, stderr); err != nil {
			return nil, fmt.Errorf("push extra repo %s: %w", src.ContainerPath, err)
		}
		primaryBase := bases[0]
		upstream := branchUpstreamSpec{
			remote:     primaryBase.upstreamRemote,
			branch:     primaryBase.upstreamBranch,
			pushRemote: primaryBase.pushRemote,
		}
		change, err := src.createForkHostBranch(ctx, c.Logger, dst.Branches[0], "refs/heads/"+src.Branches[0], upstream)
		attempt.hostBranches = append(attempt.hostBranches, change)
		if err != nil {
			return nil, fmt.Errorf("creating host branch for extra repo %s: %w", src.ContainerPath, err)
		}
		if err := fork.configureContainerRemotes(ctx, stdout, stderr, dst, false, containerBranchSetupCommands(bases)...); err != nil {
			return nil, fmt.Errorf("setting up extra repo %s: %w", src.ContainerPath, err)
		}
		if err := c.runCmdOut(ctx, dst.GitRoot, []string{"git", "fetch", "-q", fork.Name, dst.Branches[0]}, stdout, stderr); err != nil {
			return nil, fmt.Errorf("fetching %s from extra repo fork: %w", dst.Branches[0], err)
		}
	}

	fork.State = "running"
	return fork, nil
}

// forkPrimaryBranchSetupCommand returns a shell command that renames the forked
// primary branch, including when the source branch is mid-rebase.
func forkPrimaryBranchSetupCommand(oldBranch, newBranch string) string {
	oldRef := "refs/heads/" + oldBranch
	newRef := "refs/heads/" + newBranch
	oldConfig := "branch." + oldBranch
	newConfig := "branch." + newBranch
	return strings.Join([]string{
		"old_ref=" + shellQuote(oldRef),
		"new_ref=" + shellQuote(newRef),
		"old_config=" + shellQuote(oldConfig),
		"new_config=" + shellQuote(newConfig),
		"rebase_head=",
		`for candidate in "$(git rev-parse --git-path rebase-merge/head-name)" "$(git rev-parse --git-path rebase-apply/head-name)"; do if [ -s "$candidate" ] && [ "$(cat "$candidate")" = "$old_ref" ]; then rebase_head=$candidate; break; fi; done`,
		`if [ -n "$rebase_head" ]; then git update-ref "$new_ref" "$old_ref" "" && printf '%s\n' "$new_ref" > "$rebase_head" && if git config --get "$old_config.remote" >/dev/null || git config --get "$old_config.merge" >/dev/null; then git config --rename-section "$old_config" "$new_config"; fi && git branch -q -D ` + shellQuote(oldBranch) + `; else git branch -m ` + shellQuote(oldBranch) + ` ` + shellQuote(newBranch) + `; fi`,
	}, " && ")
}

// forkSnapshotConfigChanges returns docker commit --change entries for a fork snapshot.
//
// It clears labels and runtime ENV inherited from the source container image so
// createContainer can apply the fork's requested metadata and capabilities, then
// stamps md.image_type so the snapshot stays discoverable for pruning even
// after it is untagged, and the creation time that keeps pruning off a snapshot
// a concurrent fork is still using.
func forkSnapshotConfigChanges(labelCSV string, now time.Time) []string {
	labels := strings.Fields(labelCSV)
	changes := make([]string, 0, len(labels)+len(forkSnapshotEnvKeys)+2)
	for _, key := range labels {
		changes = append(changes, "LABEL "+key+"=")
	}
	for _, key := range forkSnapshotEnvKeys {
		changes = append(changes, "ENV "+key+"=")
	}
	// Applied after the clearing pass above so they win over labels inherited
	// from the source, which runs on a specialized image or an earlier snapshot.
	changes = append(changes,
		"LABEL md.image_type="+imageTypeForkSnapshot,
		"LABEL "+createdLabel+"="+strconv.FormatInt(now.Unix(), 10),
	)
	return changes
}

// DiskUsage returns the writable container layer size in bytes, or -1 when unavailable.
func (c *Container) DiskUsage(ctx context.Context) (int64, error) {
	sz, err := c.Runtime.DiskUsage(ctx, c.Name)
	if err != nil {
		return -1, fmt.Errorf("inspecting container %s: %w", c.Name, err)
	}
	return sz, nil
}

// Status returns the Docker container state (e.g. "running", "exited", "").
// Returns empty string when the container does not exist.
func (c *Container) Status(ctx context.Context) string {
	out, err := c.Runtime.Run(ctx, "", "inspect", "--format", "{{.State.Status}}", c.Name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// Inspect returns detailed observed runtime configuration for the container.
func (c *Container) Inspect(ctx context.Context) (*InspectInfo, error) {
	info, err := c.Runtime.InspectInfo(ctx, c.Name)
	if err != nil {
		return nil, fmt.Errorf("inspecting container %s: %w", c.Name, err)
	}
	return inspectInfoFromRuntime(info), nil
}

// SudoPassword retrieves the random sudo password set at container startup,
// or "" if no password was configured.
//
// For containers created by Launch, the password is cached in-memory.
// For containers loaded from List (e.g. md sudo-password), it falls back
// to reading the md.sudo-password Docker label.
func (c *Container) SudoPassword(ctx context.Context) (string, error) {
	if c.sudoPassword != "" {
		return c.sudoPassword, nil
	}
	out, err := c.Runtime.Run(ctx, "", "inspect", "--format", `{{index .Config.Labels "md.sudo-password"}}`, c.Name)
	if err != nil {
		return "", err
	}
	c.sudoPassword = strings.TrimSpace(out)
	return c.sudoPassword, nil
}

// TailscaleNode identifies a container's node in the tailnet.
type TailscaleNode struct {
	// ID is the node's stable ID, which the Tailscale API and admin console
	// accept as the device ID.
	ID string
	// FQDN is the node's MagicDNS name.
	FQDN string
}

// TailscaleNode reads the container's node from tailscaled. It returns the
// zero value when the container is not running with Tailscale or tailscaled
// does not answer.
func (c *Container) TailscaleNode(ctx context.Context) TailscaleNode {
	if !c.Tailscale || c.State != "running" {
		return TailscaleNode{}
	}
	statusJSON, err := c.Runtime.Run(ctx, "", "exec", c.Name, "tailscale", "status", "--json")
	if err != nil {
		c.Logger.Log(ctx, slog.LevelDebug, "tailscale status failed", "err", err)
		return TailscaleNode{}
	}
	var status tailscaleStatus
	if err := json.Unmarshal([]byte(statusJSON), &status); err != nil {
		c.Logger.Log(ctx, slog.LevelDebug, "tailscale status JSON parse failed", "err", err)
		return TailscaleNode{}
	}
	n := TailscaleNode{ID: status.Self.ID, FQDN: strings.TrimRight(status.Self.DNSName, ".")}
	if n.FQDN == "" {
		c.Logger.Log(ctx, slog.LevelDebug, "tailscale FQDN empty")
	}
	return n
}

// SyncDefaultBranch mirrors the host's cached remote branches for Repos[repoIdx]
// into the container. The historical name is retained for API compatibility.
func (c *Container) SyncDefaultBranch(ctx context.Context, repoIdx int) error {
	if len(c.Repos) == 0 {
		return errors.New("container has no repos")
	}
	if repoIdx < 0 || repoIdx >= len(c.Repos) {
		return fmt.Errorf("repo index %d out of range", repoIdx)
	}
	r := &c.Repos[repoIdx]
	if err := c.syncRepoRefs(ctx, r); err != nil {
		return err
	}
	return c.syncSubmoduleRefs(ctx, r)
}

func (c *Container) prepareDiff(ctx context.Context, target RepoTarget, full bool) (*diffRequest, error) {
	if !full && target.Submodule != "" && target.Branch == "" {
		repo, parent, err := c.resolveRepoCheckout(ctx, target)
		if err != nil {
			return nil, err
		}
		if err := c.checkContainerState(ctx, containerMustBeRunning); err != nil {
			return nil, err
		}
		pin, err := c.prepareSubmoduleDiffBase(ctx, repo, parent)
		if err != nil {
			return nil, err
		}
		return &diffRequest{repo: repo.ContainerPath, baseCommit: pin}, nil
	}
	repo, err := c.resolveRepoTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	if err := c.prepareRepoTarget(ctx, repo); err != nil {
		return nil, err
	}
	if repo.DefaultRemote == "" || repo.DefaultBranch == "" {
		repo.Remotes = slices.Clone(repo.Remotes)
		if err := repo.ResolveDefaults(ctx, c.Logger); err != nil {
			return nil, fmt.Errorf("resolving repository defaults for %q: %w", repo.GitRoot, err)
		}
	}
	if err := c.validateContainerBranchUpstreams(ctx, repo); err != nil {
		return nil, err
	}
	if err := c.syncRepoRefs(ctx, repo); err != nil {
		return nil, err
	}
	if err := c.syncSubmoduleRefs(ctx, repo); err != nil {
		return nil, err
	}
	return &diffRequest{
		repo:          repo.ContainerPath,
		submodule:     repo.submodule,
		primaryBranch: repo.Branches[0],
		defaultRemote: repo.DefaultRemote,
		defaultBranch: repo.DefaultBranch,
		full:          full,
	}, nil
}

func (c *Container) resolveRepoTarget(ctx context.Context, target RepoTarget) (*Repo, error) {
	r, _, err := c.resolveRepoCheckout(ctx, target)
	if err != nil || !r.submodule {
		return r, err
	}
	branch := target.Branch
	if branch == "" {
		g := &git.Checkout{Root: r.GitRoot, Logger: c.Logger}
		branch, err = g.CurrentBranch(ctx)
		if err != nil {
			return nil, fmt.Errorf("submodule %q: %w; use -branch to select a local branch with an upstream", r.GitRoot, err)
		}
	}
	r.Branches = []string{branch}
	if err := r.resolveRemotes(ctx, c.Logger, c.Name); err != nil {
		return nil, err
	}
	if err := r.ResolveDefaults(ctx, c.Logger); err != nil {
		return nil, err
	}
	return r, nil
}

// resolveRepoCheckout locates the target and, for a submodule, returns its
// immediate superproject. Branch resolution belongs to the sync operation.
func (c *Container) resolveRepoCheckout(ctx context.Context, target RepoTarget) (*Repo, string, error) {
	if len(c.Repos) == 0 {
		return nil, "", errors.New("container has no repos")
	}
	if target.RepoIndex < 0 || target.RepoIndex >= len(c.Repos) {
		return nil, "", fmt.Errorf("repo index %d out of range [0, %d)", target.RepoIndex, len(c.Repos))
	}
	mapping := &c.Repos[target.RepoIndex]
	// Every target operation runs host Git commands that recurse into
	// submodule worktrees.
	if err := c.repairSubmoduleStores(ctx, mapping.GitRoot); err != nil {
		return nil, "", err
	}
	if target.Submodule == "" {
		if target.Branch != "" {
			return nil, "", errors.New("a branch override requires a submodule target")
		}
		repo := *mapping
		return &repo, "", nil
	}
	if !localModulePath(target.Submodule) || filepath.ToSlash(target.Submodule) != target.Submodule {
		return nil, "", fmt.Errorf("invalid submodule path %q", target.Submodule)
	}
	root := filepath.Join(mapping.GitRoot, filepath.FromSlash(target.Submodule))
	g, err := git.RootDir(ctx, root, c.Logger)
	if err != nil {
		return nil, "", err
	}
	if g.Root != filepath.ToSlash(root) {
		return nil, "", fmt.Errorf("%q is not an initialized submodule worktree", root)
	}
	parents, err := g.Superprojects(ctx)
	if err != nil {
		return nil, "", err
	}
	if !slices.Contains(parents, filepath.ToSlash(filepath.Clean(mapping.GitRoot))) {
		return nil, "", fmt.Errorf("%q is not a submodule of %q", root, mapping.GitRoot)
	}
	return &Repo{
		GitRoot:       g.Root,
		ContainerPath: path.Join(mapping.ContainerPath, target.Submodule),
		TagRegexp:     mapping.TagRegexp,
		submodule:     true,
	}, parents[0], nil
}

func (c *Container) prepareSubmoduleDiffBase(ctx context.Context, r *Repo, parent string) (string, error) {
	rel, err := filepath.Rel(parent, r.GitRoot)
	if err != nil {
		return "", err
	}
	rel = filepath.ToSlash(rel)
	g := &git.Checkout{Root: parent, Logger: c.Logger}
	gitDir, err := g.RunGit(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	tree, err := c.objectStore(gitDir).ReadGitlinkTree(ctx, "HEAD", rel)
	if err != nil {
		return "", fmt.Errorf("reading submodule pin in superproject %q HEAD: %w", parent, err)
	}
	i := slices.IndexFunc(tree.Gitlinks, func(link git.Gitlink) bool { return link.Path == rel })
	if i < 0 {
		return "", fmt.Errorf("superproject %q HEAD does not pin submodule %q", parent, rel)
	}
	pin := tree.Gitlinks[i].Commit
	hasPin, err := c.containerSubmoduleHasCommit(ctx, r.ContainerPath, pin)
	if err != nil {
		return "", err
	}
	if !hasPin {
		remote := "user@" + c.Name + ":" + r.ContainerPath
		var stderr bytes.Buffer
		// Use a ref per pin so overlapping diffs can each use their own base.
		refs := []string{pin + ":" + containerSubmoduleDiffRefPrefix + pin}
		if err := c.pushRefspecs(ctx, r.GitRoot, nil, remote, refs, false, io.Discard, &stderr); err != nil {
			return "", commandErrorWithStderr(fmt.Sprintf("transferring superproject pin %s to %q", pin, r.ContainerPath), err, stderr.String())
		}
	}
	return pin, nil
}

func (c *Container) containerSubmoduleHasCommit(ctx context.Context, modulePath, ref string) (bool, error) {
	// A missing child must never fall back to the superproject's object store.
	dst := shellQuote(modulePath)
	cmd := "test -e " + shellQuote(modulePath+"/.git") +
		" && root=$(git -C " + dst + " rev-parse --show-toplevel) && printf '%s\\n' \"$root\"" +
		" && { if [ \"$root\" = " + dst + " ] && git -C " + dst + " cat-file -e " + shellQuote(ref+"^{commit}") +
		" 2>/dev/null; then echo present; else echo missing; fi; }"
	out, err := c.runCmd(ctx, "", c.SSHCommand(nil, cmd))
	if err != nil {
		return false, fmt.Errorf("submodule %q is not initialized in container: %w", modulePath, err)
	}
	root, status, _ := strings.CutLast(out, "\n")
	if root != modulePath {
		return false, fmt.Errorf("container submodule root is %q, expected %q", root, modulePath)
	}
	return status == "present", nil
}

func (c *Container) prepareRepoTarget(ctx context.Context, r *Repo) error {
	if err := c.checkContainerState(ctx, containerMustBeRunning); err != nil {
		return err
	}
	if !r.submodule {
		return nil
	}
	if err := r.validateMappedBranchUpstreams(ctx, c.Logger); err != nil {
		return err
	}
	hasBase, err := c.containerSubmoduleHasCommit(ctx, r.ContainerPath, containerSyncRefPrefix+"HEAD")
	if err != nil {
		return err
	}
	if !hasBase {
		return fmt.Errorf("submodule integration point is missing in %q; recreate the container with the current md version", r.ContainerPath)
	}
	g := &git.Checkout{Root: r.GitRoot, Logger: c.Logger}
	wantURL := "user@" + c.Name + ":" + r.ContainerPath
	remotes, err := g.Remotes(ctx)
	if err != nil {
		return err
	}
	if slices.Contains(remotes, c.Name) {
		got, err := g.RunGit(ctx, "remote", "get-url", c.Name)
		if err != nil {
			return err
		}
		if got != wantURL {
			return fmt.Errorf("git remote %s points to %q, expected %q", c.Name, got, wantURL)
		}
	} else if _, err := g.RunGit(ctx, "remote", "add", c.Name, wantURL); err != nil {
		return err
	}
	return c.prepareSubmoduleBranch(ctx, r)
}

func (c *Container) prepareSubmoduleBranch(ctx context.Context, r *Repo) error {
	// Initial setup transfers HEAD independently of branches. Keep the
	// original base even if detached container work has since rewritten it.
	branch := r.Branches[0]
	syncRef := shellQuote(containerSyncRefPrefix + branch)
	syncCommit := shellQuote(containerSyncRefPrefix + branch + "^{commit}")
	commands, err := c.containerGitConfigCommands(ctx, r, true)
	if err != nil {
		return err
	}
	cmd := "cd " + shellQuote(r.ContainerPath) +
		" && if ! git rev-parse --verify -q " + syncCommit + " >/dev/null || ! git config --get " + shellQuote("branch."+branch+".remote") + " >/dev/null; then " + strings.Join(commands, " && ") + "; fi" +
		" && if ! git rev-parse --verify -q " + syncCommit + " >/dev/null; then " +
		"if git show-ref --verify --quiet " + shellQuote("refs/heads/"+branch) + "; then echo 'submodule branch integration point is missing; recreate the container with the current md version' >&2; exit 1; fi; " +
		"git update-ref " + syncRef + " " + shellQuote(containerSyncRefPrefix+"HEAD") + "; fi"
	_, err = c.runCmd(ctx, "", c.SSHCommand(nil, cmd))
	return err
}

func (c *Container) discoverSubmodules(ctx context.Context, r *Repo) (SubmoduleTree, error) {
	g := &git.Checkout{Root: r.GitRoot, Logger: c.Logger}
	hostDir, err := g.RunGit(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	script := "cd " + shellQuote(r.ContainerPath) + " && bash -c " + shellQuote(`set -o pipefail
root_dir=$(git rev-parse --absolute-git-dir) || exit
printf '%s\000' "$root_dir"
walk_modules() (
	parent=$1
	if [ ! -f .gitmodules ]; then return 0; fi
	{ git config --no-includes --null --file .gitmodules --get-regexp '^submodule\..*\.path$' || [ "$?" -eq 1 ]; } |
	while IFS= read -r -d '' record; do
		key=${record%%$'\n'*}
		name=${key%.path}
		module=${record#*$'\n'}
		case "/$module/" in *//*|*/../*|*/./*) continue;; esac
		index=$(git --literal-pathspecs ls-files --format='%(objectmode) %(stage)' -- "$module") || exit
		[ "$index" = '160000 0' ] || continue
		[ -f "$module/.git" ] || continue
		info=$(git -C "$module" rev-parse --absolute-git-dir --verify HEAD 2>/dev/null) || continue
		gitdir=${info%$'\n'*}
		head=${info##*$'\n'}
		case "$gitdir" in "$root_dir"/modules/*) ;; *) continue;; esac
		branch=$(git -C "$module" symbolic-ref --quiet --short HEAD || :)
		url=
		IFS= read -r -d '' url < <(git config --no-includes --null --file .gitmodules --get "$name.url") || :
		printf '%s\000%s\000%s\000%s\000%s\000%s\000%s\000' "$parent" "$module" "$gitdir" "$branch" "$head" "$name" "$url"
		(cd -- "./$module" && walk_modules "${parent:+$parent/}$module") || exit
	done
)
walk_modules ''`)
	out, err := c.runCmd(ctx, "", c.SSHCommand(nil, script))
	if err != nil {
		return nil, fmt.Errorf("discover submodules: %w", err)
	}
	return parseSubmoduleTree(r, hostDir, out)
}

func (c *Container) syncSubmoduleRefs(ctx context.Context, r *Repo) error {
	g := &git.Checkout{Root: r.GitRoot, Logger: c.Logger}
	hostDir, err := g.RunGit(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	// FetchRecursive may have created stores for modules that exist only in
	// the container. The host worktree's declarations do not identify them.
	if _, err := os.Stat(filepath.Join(hostDir, "modules")); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	tree, err := c.discoverSubmodules(ctx, r)
	if err != nil {
		return err
	}
	return c.syncSubmoduleTreeRefs(ctx, r, tree)
}

func (c *Container) syncSubmoduleTreeRefs(ctx context.Context, r *Repo, tree SubmoduleTree) error {
	for p, s := range tree.ParentFirst() {
		if _, err := os.Stat(filepath.Join(s.GitDir, "HEAD")); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		store := c.objectStore(s.GitDir)
		_, refs, err := c.submoduleGitConfigCommands(ctx, r.GitRoot, store, s.ContainerPath)
		if err != nil {
			return err
		}
		if err := c.pushRefspecs(ctx, "", store, "user@"+c.Name+":"+s.ContainerPath, refs, true, io.Discard, io.Discard); err != nil {
			return fmt.Errorf("refresh submodule %s: %w", p, err)
		}
	}
	return nil
}

// initializeSubmoduleStore installs only fully configured stores. A failed
// attempt leaves the destination absent, so retry cannot mistake a partial
// git init for a usable publication repository. Existing host stores are owned
// by the host and their upstream snapshots must never be overwritten here.
func (c *Container) initializeSubmoduleStore(ctx context.Context, stdout, stderr io.Writer, s *Submodule) (retErr error) {
	if _, err := os.Stat(filepath.Join(s.GitDir, "HEAD")); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	format, err := c.runCmd(ctx, "", c.SSHCommand(nil, "git -C "+shellQuote(s.ContainerPath)+" rev-parse --show-object-format"))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.GitDir), 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(s.GitDir), ".md-module-")
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, os.RemoveAll(tmp)) }()
	initArgs := []string{"git", "init", "-q", "--bare"}
	if flag := gitInitObjectFormatArg(format); flag != "" {
		initArgs = append(initArgs, flag)
	}
	initArgs = append(initArgs, tmp)
	if err := c.runCmdOut(ctx, "", initArgs, stdout, stderr); err != nil {
		return err
	}
	// git submodule update sets core.worktree on an existing module gitdir and
	// refuses to check out when core.bare is also true. The object store
	// commands below force bare mode on their own.
	store := c.objectStore(tmp)
	if _, err := store.RunGit(ctx, "config", "--unset", "core.bare"); err != nil {
		return err
	}
	config, err := c.runCmd(ctx, "", c.SSHCommand(nil, "git -C "+shellQuote(s.ContainerPath)+" config --null --list"))
	if err != nil {
		return err
	}
	for entry := range strings.SplitSeq(config, "\x00") {
		key, value, ok := strings.Cut(entry, "\n")
		if !ok || !strings.HasPrefix(key, "remote.") {
			continue
		}
		_, field, _ := strings.CutLast(key, ".")
		if field != "url" && field != "pushurl" && field != "fetch" {
			continue
		}
		if _, err := store.RunGit(ctx, "config", "--add", key, value); err != nil {
			return err
		}
	}
	refs, err := c.runCmd(ctx, "", c.SSHCommand(nil, "git -C "+shellQuote(s.ContainerPath)+" for-each-ref --format="+shellQuote("%(refname) %(symref)")+" refs/remotes/"))
	if err != nil {
		return err
	}
	args := []string{"fetch", "-q", "--update-shallow", "--no-tags", "--no-recurse-submodules", "user@" + c.Name + ":" + s.ContainerPath}
	var symbolic []string
	for line := range strings.SplitSeq(refs, "\n") {
		ref, target, _ := strings.Cut(strings.TrimSpace(line), " ")
		if ref == "" {
			continue
		}
		if target != "" {
			symbolic = append(symbolic, ref, target)
			continue
		}
		args = append(args, "+"+ref+":"+ref)
	}
	if len(args) > 6 {
		if err := c.runCommandOut(ctx, store.Command(ctx, args...), stdout, stderr); err != nil {
			return err
		}
	}
	for i := 0; i < len(symbolic); i += 2 {
		if _, err := store.RunGit(ctx, "symbolic-ref", symbolic[i], symbolic[i+1]); err != nil {
			return err
		}
	}
	return os.Rename(tmp, s.GitDir)
}

func (c *Container) fetchRecursive(ctx context.Context, stdout, stderr io.Writer, r *Repo, opts *FetchOpts) (FetchedRepository, error) {
	tree, err := c.discoverSubmodules(ctx, r)
	if err != nil {
		return FetchedRepository{}, err
	}
	if err := c.fetchSubmoduleTree(ctx, stdout, stderr, tree, opts); err != nil {
		return FetchedRepository{}, err
	}
	branches, err := c.fetchWithSubmoduleTree(ctx, stdout, stderr, r, opts, &tree)
	if err != nil {
		return FetchedRepository{}, err
	}
	result := FetchedRepository{Branches: branches, Submodules: tree}
	if err := c.retainFetchedGitlinks(ctx, stdout, stderr, r, &result); err != nil {
		return FetchedRepository{}, err
	}
	return result, nil
}

func (c *Container) fetchWithSubmoduleTree(ctx context.Context, stdout, stderr io.Writer, r *Repo, opts *FetchOpts, tree *SubmoduleTree) ([]FetchedBranch, error) {
	if opts == nil {
		opts = &FetchOpts{}
	}
	if err := c.syncRepoRefs(ctx, r); err != nil {
		return nil, err
	}
	if tree == nil {
		if err := c.syncSubmoduleRefs(ctx, r); err != nil {
			return nil, err
		}
	} else if err := c.syncSubmoduleTreeRefs(ctx, r, *tree); err != nil {
		return nil, err
	}
	commitCommands, err := c.containerGitConfigCommands(ctx, r, true)
	if err != nil {
		return nil, err
	}
	if r.submodule && opts.Commit {
		ref := shellQuote("refs/heads/" + r.Branches[0])
		commitCommands = append(commitCommands, "if [ -z \"$(git symbolic-ref -q HEAD)\" ]; then "+
			"{ old=$(git rev-parse --verify "+ref+") || { echo "+shellQuote("container submodule branch "+r.Branches[0]+" is missing; run md push first to create it")+" >&2; exit 1; }; } && "+
			"{ git merge-base --is-ancestor \"$old\" HEAD || { echo "+shellQuote("cannot pull detached submodule work: the container branch "+r.Branches[0]+" is not an ancestor of HEAD; preserve HEAD on a branch, switch to "+r.Branches[0]+", and cherry-pick or merge the work before pulling")+" >&2; exit 1; }; } && "+
			"git update-ref "+ref+" HEAD \"$old\" && git symbolic-ref HEAD "+ref+"; fi")
	}
	commitPrefix := noOptionalLocks + " && " + strings.Join(commitCommands, " && ")
	commitMsg := "Pull from md"
	verifyFlag := ""
	if opts.NoVerify {
		verifyFlag = " --no-verify"
	}
	switch {
	case !opts.Commit:
		// The container's remote and upstream configuration still has to match
		// the host, since the fetched refs and their upstreams depend on it.
		if err := c.runCmdOut(ctx, "", c.SSHCommand(nil, commitPrefix), stdout, stderr); err != nil {
			return nil, fmt.Errorf("configuring remotes for %s: %w", r.ContainerPath, err)
		}
	case opts.Provider == nil:
		// With the fixed commit message, one remote script can stage, check, and
		// commit. A clean tree exits successfully; real git errors still propagate.
		commitCmd := commitPrefix + " && git add . && diff_status=0 && { git diff --quiet HEAD -- . || diff_status=$?; if [ \"$diff_status\" -eq 0 ]; then exit 0; fi; if [ \"$diff_status\" -gt 1 ]; then exit \"$diff_status\"; fi; echo " + shellQuote(commitMsg) + " | git commit -a -q" + verifyFlag + " -F -; }"
		if err := c.runCmdOut(ctx, "", c.SSHCommand(nil, commitCmd), stdout, stderr); err != nil {
			return nil, fmt.Errorf("committing in container: %w", err)
		}
	default:
		if _, err := c.runCmd(ctx, "", c.SSHCommand(nil, commitPrefix+" && git add . && git diff --quiet HEAD -- .")); err != nil {
			metadata := c.gatherGitMetadata(ctx, r.ContainerPath)
			diff := c.gatherGitDiff(ctx, r.ContainerPath)
			msgOpts := &git.CommitMsgOptions{ContextTokens: opts.ContextTokens, Progress: stderr}
			if msg, err := git.GenerateCommitMsg(ctx, opts.Provider, metadata, diff, msgOpts); err != nil {
				c.Logger.Log(ctx, slog.LevelWarn, "failed to generate commit message", "err", err)
			} else if msg != "" {
				commitMsg = msg
			}
			commitCmd := commitPrefix + " && echo " + shellQuote(commitMsg) + " | git commit -a -q" + verifyFlag + " -F -"
			if err := c.runCmdOut(ctx, "", c.SSHCommand(nil, commitCmd), stdout, stderr); err != nil {
				return nil, fmt.Errorf("committing in container: %w", err)
			}
		}
	}
	return c.fetchMappedBranches(ctx, stdout, stderr, r, tree != nil)
}

func (c *Container) fetchSubmodule(ctx context.Context, stdout, stderr io.Writer, modulePath string, s *Submodule, opts *FetchOpts) (retErr error) {
	if opts != nil && opts.Commit {
		if err := c.commitPending(ctx, stdout, stderr, s.ContainerPath, opts); err != nil {
			return fmt.Errorf("commit submodule %s: %w", modulePath, err)
		}
	}
	store := c.objectStore(s.GitDir)
	ref := c.submoduleFetchRef("head")
	tempRef := "refs/md/fetch/" + rand.Text()
	remoteURL := "user@" + c.Name + ":" + s.ContainerPath
	// Fetching HEAD directly needs no local branch or upstream. A unique ref
	// records the exact result independently of concurrent fetches.
	args := []string{"fetch", "-q", "--atomic", "--update-shallow", "--no-tags", "--no-recurse-submodules", remoteURL, "+HEAD:" + tempRef}
	cleanup := "delete " + tempRef + "\n"
	if err := c.runCommandOut(ctx, store.Command(ctx, args...), stdout, stderr); err != nil {
		return fmt.Errorf("fetch submodule %s: %w", modulePath, err)
	}
	defer func() { retErr = cleanFetchRefs(ctx, store, cleanup, retErr) }()
	commit, err := store.RevParse(ctx, tempRef)
	if err != nil {
		return err
	}
	updates := "update " + ref + " " + commit + "\n" + cleanup
	if err := updateStoreRefs(ctx, store, updates); err != nil {
		return err
	}
	s.CommitHash = commit
	return nil
}

// commitPending stages and commits the pending changes of the container
// checkout at dir, honoring opts.Provider and opts.NoVerify. A clean checkout
// stays unchanged.
func (c *Container) commitPending(ctx context.Context, stdout, stderr io.Writer, dir string, opts *FetchOpts) error {
	prefix := noOptionalLocks + " && cd " + shellQuote(dir) + " && git add ."
	msg := "Pull from md"
	if opts.Provider != nil {
		dirty, err := c.runCmd(ctx, "", c.SSHCommand(nil, prefix+` && status=0 && { git diff --cached --quiet || status=$?; } && if [ "$status" -gt 1 ]; then exit "$status"; fi && printf '%s' "$status"`))
		if err != nil {
			return err
		}
		if dirty == "1" {
			metadata, diff := c.gatherGitMetadata(ctx, dir), c.gatherGitDiff(ctx, dir)
			generated, err := git.GenerateCommitMsg(ctx, opts.Provider, metadata, diff, &git.CommitMsgOptions{ContextTokens: opts.ContextTokens, Progress: stderr})
			if err != nil {
				return err
			}
			if generated != "" {
				msg = generated
			}
		}
	}
	flag := ""
	if opts.NoVerify {
		flag = " --no-verify"
	}
	script := prefix + " && status=0 && { git diff --cached --quiet || status=$?; } && if [ \"$status\" -eq 1 ]; then git commit -q" + flag + " -m " + shellQuote(msg) + "; elif [ \"$status\" -ne 0 ]; then exit \"$status\"; fi"
	return c.runCmdOut(ctx, "", c.SSHCommand(nil, script), stdout, stderr)
}

// checkoutPulledSubmodules gives each transferred submodule the checkout
// that git submodule update --init would give after the checkout at root moved
// from oldHead to its current HEAD. It leaves a submodule whose worktree has
// local changes or whose HEAD is not the previous pin in place and reports it.
// Submodules not initialized in the container are never transferred, so this
// never clones from their remotes.
func (c *Container) checkoutPulledSubmodules(ctx context.Context, stdout, stderr io.Writer, root, oldHead string, tree SubmoduleTree) error {
	if len(tree) == 0 {
		return nil
	}
	g := &git.Checkout{Root: root, Logger: c.Logger}
	gitDir, err := g.RunGit(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	newHead, err := g.RevParse(ctx, "HEAD")
	if err != nil {
		return err
	}
	store := c.objectStore(gitDir)
	pins, err := readFetchedGitlinks(ctx, store, newHead, tree)
	if err != nil {
		return err
	}
	oldPins := map[string]string{}
	if oldHead != "" {
		if oldPins, err = readFetchedGitlinks(ctx, store, oldHead, tree); err != nil {
			return err
		}
	}
	for _, s := range tree {
		pin, ok := pins[s.GitlinkPath]
		if !ok {
			continue
		}
		head := ""
		if _, err := os.Stat(filepath.Join(s.GitRoot, ".git")); err == nil {
			sub := &git.Checkout{Root: s.GitRoot, Logger: c.Logger}
			if head, err = sub.RevParse(ctx, "HEAD"); err != nil {
				return fmt.Errorf("reading submodule %s HEAD: %w", s.GitRoot, err)
			}
			if head != pin {
				if head != oldPins[s.GitlinkPath] {
					_, _ = fmt.Fprintf(stderr, "Leaving submodule %s at %s: it is not at the previous pin; run git submodule update to check out %s\n", s.GitRoot, head, pin)
					continue
				}
				status, err := sub.RunGit(ctx, "status", "--porcelain", "--untracked-files=no")
				if err != nil {
					return fmt.Errorf("checking submodule %s changes: %w", s.GitRoot, err)
				}
				if status != "" {
					_, _ = fmt.Fprintf(stderr, "Leaving submodule %s at %s: it has local changes; run git submodule update to check out %s\n", s.GitRoot, head, pin)
					continue
				}
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if head != pin {
			if err := c.runCmdOut(ctx, root, []string{"git", "submodule", "update", "--init", "--no-fetch", "--", s.GitlinkPath}, stdout, stderr); err != nil {
				return fmt.Errorf("checking out submodule %s: %w", s.GitRoot, err)
			}
		}
		if err := c.checkoutPulledSubmodules(ctx, stdout, stderr, s.GitRoot, head, s.Children); err != nil {
			return err
		}
	}
	return nil
}

func (c *Container) fetchMappedBranches(ctx context.Context, stdout, stderr io.Writer, r *Repo, recursive bool) (fetched []FetchedBranch, retErr error) {
	if len(r.Branches) == 0 {
		return nil, nil
	}
	prefix := "refs/remotes/" + c.Name + "/"
	args := []string{"git", "fetch", "-q"}
	g := &git.Checkout{Root: r.GitRoot, Logger: c.Logger}
	var store *git.ObjectStore
	if recursive {
		// Capture the transfer in private refs before updating shared named
		// refs, which another fetch can replace before the caller sees them.
		prefix = "refs/md/fetch/" + rand.Text() + "/"
		args = append(args, "--atomic", "--refmap=", "--no-recurse-submodules")
		gitDir, err := g.RunGit(ctx, "rev-parse", "--absolute-git-dir")
		if err != nil {
			return nil, err
		}
		store = c.objectStore(gitDir)
	}
	args = append(args, c.Name)
	for _, b := range r.Branches {
		args = append(args, "+refs/heads/"+b+":"+prefix+b)
	}
	if err := c.runCmdOut(ctx, r.GitRoot, args, stdout, stderr); err != nil {
		return nil, fmt.Errorf("fetching mapped branches %s: %w", strings.Join(r.Branches, ", "), err)
	}
	if recursive {
		var cleanup strings.Builder
		for _, b := range r.Branches {
			fmt.Fprintf(&cleanup, "delete %s%s\n", prefix, b)
		}
		deleteRefs := cleanup.String()
		defer func() { retErr = cleanFetchRefs(ctx, store, deleteRefs, retErr) }()
	}
	fetched = make([]FetchedBranch, 0, len(r.Branches))
	for _, b := range r.Branches {
		commit, err := g.RevParse(ctx, prefix+b)
		if err != nil {
			return nil, fmt.Errorf("reading fetched branch %s: %w", b, err)
		}
		fetched = append(fetched, FetchedBranch{BranchName: b, CommitHash: commit})
	}
	if recursive {
		var updates strings.Builder
		for _, branch := range fetched {
			fmt.Fprintf(&updates, "update %s %s\ndelete %s%s\n", remoteTrackingRef(c.Name, branch.BranchName), branch.CommitHash, prefix, branch.BranchName)
		}
		if err := updateStoreRefs(ctx, store, updates.String()); err != nil {
			return nil, err
		}
	}
	return fetched, nil
}

func (c *Container) fetchSubmoduleTree(ctx context.Context, stdout, stderr io.Writer, tree SubmoduleTree, opts *FetchOpts) error {
	// Install parents before their children's store directories and then commit
	// children first so immediate parents can record their updated Gitlinks.
	for p, s := range tree.ParentFirst() {
		if err := c.initializeSubmoduleStore(ctx, stdout, stderr, s); err != nil {
			return fmt.Errorf("initialize submodule %s: %w", p, err)
		}
	}
	for p, s := range tree.ChildrenFirst() {
		if err := c.fetchSubmodule(ctx, stdout, stderr, p, s, opts); err != nil {
			return err
		}
	}
	return nil
}

func (c *Container) retainFetchedGitlinks(ctx context.Context, stdout, stderr io.Writer, r *Repo, result *FetchedRepository) error {
	if len(result.Submodules) == 0 {
		return nil
	}
	g := &git.Checkout{Root: r.GitRoot, Logger: c.Logger}
	gd, err := g.RunGit(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	seen := make(map[submoduleRevision]struct{})
	retained := make(map[submoduleRevision]struct{})
	var visit func(string, string, SubmoduleTree, submoduleRevision) error
	visit = func(prefix, gitDir string, children SubmoduleTree, v submoduleRevision) error {
		if _, ok := seen[v]; ok || len(children) == 0 {
			return nil
		}
		seen[v] = struct{}{}
		links, err := readFetchedGitlinks(ctx, c.objectStore(gitDir), v.commit, children)
		if err != nil {
			return fmt.Errorf("read Gitlinks in %s at %s: %w", path.Join(r.ContainerPath, prefix), v.commit, err)
		}
		for _, s := range children {
			pin, ok := links[s.GitlinkPath]
			if !ok {
				continue
			}
			p := path.Join(prefix, s.GitlinkPath)
			child := submoduleRevision{module: s, commit: pin}
			if _, ok := retained[child]; !ok {
				if err := c.retainSubmodulePin(ctx, stdout, stderr, s, pin); err != nil {
					return fmt.Errorf("retain Gitlink %s at %s: %w", p, pin, err)
				}
				retained[child] = struct{}{}
			}
			result.Gitlinks = append(result.Gitlinks, FetchedGitlink{Path: p, ParentCommit: v.commit, CommitHash: pin})
			if err := visit(p, s.GitDir, s.Children, child); err != nil {
				return err
			}
		}
		return nil
	}
	for _, b := range result.Branches {
		if err := visit("", gd, result.Submodules, submoduleRevision{commit: b.CommitHash}); err != nil {
			return err
		}
	}
	// A fetched child HEAD can differ from every fetched superproject pin.
	for p, s := range result.Submodules.ParentFirst() {
		if err := visit(p, s.GitDir, s.Children, submoduleRevision{module: s, commit: s.CommitHash}); err != nil {
			return err
		}
	}
	return nil
}

func walkSubmodules(t SubmoduleTree, prefix string, childFirst bool, yield func(string, *Submodule) bool) bool {
	for _, s := range t {
		p := path.Join(prefix, s.GitlinkPath)
		if !childFirst && !yield(p, s) {
			return false
		}
		if !walkSubmodules(s.Children, p, childFirst, yield) {
			return false
		}
		if childFirst && !yield(p, s) {
			return false
		}
	}
	return true
}

// walkSubmoduleStores visits every module store below gitDir, including nested
// stores and stores with no host worktree.
func walkSubmoduleStores(gitDir string, visit func(dir string) error) error {
	modulesDir := filepath.Join(gitDir, "modules")
	return filepath.WalkDir(modulesDir, func(dir string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if dir == modulesDir && errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if !entry.IsDir() {
			return nil
		}
		if _, err := os.Stat(filepath.Join(dir, "HEAD")); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		if err := visit(dir); err != nil {
			return err
		}
		if err := walkSubmoduleStores(dir, visit); err != nil {
			return err
		}
		return fs.SkipDir
	})
}

func localModulePath(p string) bool {
	return path.Clean(p) == p && p != "." && filepath.IsLocal(filepath.FromSlash(p))
}

type submoduleRevision struct {
	module *Submodule
	commit string
}

func readFetchedGitlinks(ctx context.Context, store *git.ObjectStore, commit string, children SubmoduleTree) (map[string]string, error) {
	paths := make([]string, len(children))
	for i, s := range children {
		paths[i] = s.GitlinkPath
	}
	tree, err := store.ReadGitlinkTree(ctx, commit, paths...)
	if err != nil {
		return nil, err
	}
	links := make(map[string]string, len(tree.Gitlinks))
	if len(tree.Gitlinks) == 0 || tree.GitmodulesMode != "100644" && tree.GitmodulesMode != "100755" {
		return links, nil
	}
	declarations, err := store.ReadSubmoduleDeclarations(ctx, tree.GitmodulesBlob)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]git.SubmoduleDeclaration, len(declarations))
	for _, declaration := range declarations {
		byName[declaration.Name] = declaration
	}
	for _, link := range tree.Gitlinks {
		links[link.Path] = link.Commit
	}
	for _, s := range children {
		declaration := byName[s.name]
		if declaration.Path != s.GitlinkPath || declaration.URL != s.url {
			delete(links, s.GitlinkPath)
		}
	}
	return links, nil
}

func (c *Container) retainSubmodulePin(ctx context.Context, stdout, stderr io.Writer, s *Submodule, pin string) (retErr error) {
	ref := c.submoduleFetchRef("pins/" + pin)
	store := c.objectStore(s.GitDir)
	typ, err := store.RunGit(ctx, "cat-file", "-t", pin)
	if err == nil {
		if typ != "commit" {
			return fmt.Errorf("gitlink object is %s, expected commit", typ)
		}
		_, err := store.RunGit(ctx, "update-ref", ref, pin)
		return err
	}
	temp := "refs/md/fetch/" + rand.Text()
	remote := "user@" + c.Name + ":" + s.ContainerPath
	args := []string{"fetch", "-q", "--update-shallow", "--no-tags", "--no-recurse-submodules", remote, "+" + pin + ":" + temp}
	if err := c.runCommandOut(ctx, store.Command(ctx, args...), stdout, stderr); err != nil {
		return err
	}
	cleanup := "delete " + temp + "\n"
	defer func() { retErr = cleanFetchRefs(ctx, store, cleanup, retErr) }()
	// Verify the exact object type before making the pin part of retention.
	typ, err = store.RunGit(ctx, "cat-file", "-t", pin)
	if err != nil {
		return err
	}
	if typ != "commit" {
		return fmt.Errorf("gitlink object is %s, expected commit", typ)
	}
	update := "update " + ref + " " + pin + "\n" + cleanup
	return updateStoreRefs(ctx, store, update)
}

func cleanFetchRefs(ctx context.Context, store *git.ObjectStore, cleanup string, fetchErr error) error {
	if fetchErr == nil {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(fetchErr, updateStoreRefs(cleanupCtx, store, cleanup))
}

func (c *Container) submoduleFetchRef(name string) string {
	return "refs/md/containers/" + c.Name + "/submodule/" + name
}

// removeSubmoduleFetchRefs includes stores with no corresponding host
// worktree or configured container remote, such as newly added modules.
func (c *Container) removeSubmoduleFetchRefs(ctx context.Context, root string) error {
	g := &git.Checkout{Root: root, Logger: c.Logger}
	gd, err := g.RunGit(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	return walkSubmoduleStores(gd, func(dir string) error {
		return deleteStoreRefs(ctx, c.objectStore(dir), c.submoduleFetchRef(""))
	})
}

// deleteStoreRefs deletes every ref under prefix, which ends with a slash.
func deleteStoreRefs(ctx context.Context, store *git.ObjectStore, prefix string) error {
	refs, err := store.RunGit(ctx, "for-each-ref", "--format=%(refname)", prefix)
	if err != nil || refs == "" {
		return err
	}
	var updates strings.Builder
	for ref := range strings.SplitSeq(refs, "\n") {
		fmt.Fprintf(&updates, "delete %s\n", ref)
	}
	return updateStoreRefs(ctx, store, updates.String())
}

// repairSubmoduleStores makes every host module store usable as a submodule
// gitdir. Earlier md versions created stores bare. git submodule update then
// adds core.worktree, after which every host command that recurses into
// submodules fails. A store without an index never had a checkout, so a
// worktree holding only a gitfile is the leftover of that failed update;
// removing it lets the next update check out the pinned commit.
//
// TODO: Serialize this repair per host module store. Tasks on different
// branches can share the same .git/modules store. If both read core.bare=true,
// the second unset can exit with status 5 after the first removes the key.
// A task can also observe core.bare already unset while the first task is
// still cleaning up the gitfile and core.worktree. A repair error propagates
// through FetchRecursive and can fail a turn snapshot.
func (c *Container) repairSubmoduleStores(ctx context.Context, root string) error {
	g := &git.Checkout{Root: root, Logger: c.Logger}
	gd, err := g.RunGit(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	return walkSubmoduleStores(gd, func(dir string) error {
		config := filepath.ToSlash(filepath.Join(dir, "config"))
		bare, err := g.RunGit(ctx, "config", "--file", config, "--type=bool", "--default=false", "--get", "core.bare")
		if err != nil || bare != "true" {
			return err
		}
		c.Logger.InfoContext(ctx, "repairing bare submodule store", "dir", dir)
		if _, err := g.RunGit(ctx, "config", "--file", config, "--unset", "core.bare"); err != nil {
			return err
		}
		worktree, err := g.RunGit(ctx, "config", "--file", config, "--default=", "--get", "core.worktree")
		if err != nil || worktree == "" {
			return err
		}
		if _, err := os.Stat(filepath.Join(dir, "index")); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if !filepath.IsAbs(worktree) {
			worktree = filepath.Join(dir, worktree)
		}
		entries, err := os.ReadDir(worktree)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		if len(entries) != 1 || entries[0].Name() != ".git" || !entries[0].Type().IsRegular() {
			return nil
		}
		if err := os.Remove(filepath.Join(worktree, ".git")); err != nil {
			return err
		}
		_, err = g.RunGit(ctx, "config", "--file", config, "--unset", "core.worktree")
		return err
	})
}

// removeSubmoduleRemotes removes only transports owned by this container,
// including transient mappings that were never persisted in container labels.
func (c *Container) removeSubmoduleRemotes(ctx context.Context, r *Repo) error {
	g := &git.Checkout{Root: r.GitRoot, Logger: c.Logger}
	subs, err := g.ListSubmodules(ctx)
	if err != nil {
		return err
	}
	for _, sub := range subs {
		child := Repo{GitRoot: filepath.Join(r.GitRoot, filepath.FromSlash(sub.Path)), ContainerPath: path.Join(r.ContainerPath, sub.Path)}
		if _, err := os.Stat(filepath.Join(child.GitRoot, ".git")); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		module := &git.Checkout{Root: child.GitRoot, Logger: c.Logger}
		values, err := gitConfigValues(ctx, module, "remote."+c.Name+".url")
		if err != nil {
			return err
		}
		if values[0] == "user@"+c.Name+":"+child.ContainerPath {
			if _, err := module.RunGit(ctx, "remote", "remove", c.Name); err != nil {
				return err
			}
		}
		if err := c.removeSubmoduleRemotes(ctx, &child); err != nil {
			return err
		}
	}
	return nil
}

// restoreLocalUpstreams recovers deleted local upstreams from the container's
// preserved refs. It never guesses a start point or moves an existing branch.
func (c *Container) restoreLocalUpstreams(ctx context.Context, repoIdx int) error {
	r := &c.Repos[repoIdx]
	g := &git.Checkout{Root: r.GitRoot, Logger: c.Logger}
	for _, branch := range r.Branches {
		remote, upstream, err := r.requiredMappedBranchUpstream(ctx, c.Logger, branch)
		if err != nil {
			return err
		}
		if remote != "." || slices.Contains(r.Branches, upstream) {
			continue
		}
		ref := "refs/heads/" + upstream
		exists, err := g.RefExists(ctx, ref)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		cached := remoteTrackingRef(c.Name, upstream)
		if _, err := c.runCmd(ctx, r.GitRoot, []string{"git", "fetch", "--no-tags", "--no-write-fetch-head", c.Name, "+" + ref + ":" + cached}); err != nil {
			return fmt.Errorf("recover local upstream %q from container %q: %w", upstream, c.Name, err)
		}
		commit, err := g.RevParse(ctx, cached)
		if err != nil {
			return err
		}
		// An empty old value requires the ref to remain absent. A concurrent
		// branch creation fails instead of overwriting the new host branch.
		if _, err := g.RunGit(ctx, "update-ref", ref, commit, ""); err != nil {
			return fmt.Errorf("recreate local upstream %q: %w", upstream, err)
		}
	}
	return nil
}

func (c *Container) syncRepoRefs(ctx context.Context, r *Repo) error {
	refspecs, err := r.containerSyncRefspecs(ctx, c.Logger, nil)
	if err != nil {
		return fmt.Errorf("selecting refs from repository %q for container %q: %w", r.GitRoot, c.Name, err)
	}
	if err := c.pushContainerRefs(ctx, r, refspecs); err != nil {
		return fmt.Errorf("syncing refs %q from repository %q to container %q: %w", refspecs, r.GitRoot, c.Name, err)
	}
	return nil
}

func (c *Container) containerBranchUpstream(ctx context.Context, r *Repo, branch string) (branchUpstreamSpec, error) {
	prefix := "branch." + branch
	command := "cd " + shellQuote(r.ContainerPath) + " || exit $?; " +
		"remote=$(git config --local --get " + shellQuote(prefix+".remote") + "); status=$?; " +
		`if [ "$status" -eq 1 ]; then printf missing; exit 0; fi; ` +
		`if [ "$status" -ne 0 ]; then exit "$status"; fi; ` +
		"merge=$(git config --local --get " + shellQuote(prefix+".merge") + "); status=$?; " +
		`if [ "$status" -eq 1 ]; then printf missing; exit 0; fi; ` +
		`if [ "$status" -ne 0 ]; then exit "$status"; fi; ` +
		`printf 'configured\0%s\0%s' "$remote" "$merge"`
	out, err := c.runCmd(ctx, "", c.SSHCommand(nil, command))
	if err != nil {
		return branchUpstreamSpec{}, fmt.Errorf("inspecting upstream for branch %q in repository %q via SSH to container %q: %w", branch, r.ContainerPath, c.Name, err)
	}
	if out == "missing" {
		return branchUpstreamSpec{}, fmt.Errorf("container branch %q has no configured upstream; run md pull or md push to synchronize it", branch)
	}
	fields := strings.Split(out, "\x00")
	if len(fields) != 3 || fields[0] != "configured" || fields[1] == "" {
		return branchUpstreamSpec{}, fmt.Errorf("invalid container upstream for mapped branch %q: %q; run md pull or md push to synchronize it", branch, out)
	}
	upstreamBranch, ok := strings.CutPrefix(fields[2], "refs/heads/")
	if !ok || upstreamBranch == "" {
		return branchUpstreamSpec{}, fmt.Errorf("invalid container upstream ref for mapped branch %q: %q; run md pull or md push to synchronize it", branch, fields[2])
	}
	return branchUpstreamSpec{remote: fields[1], branch: upstreamBranch}, nil
}

func (c *Container) validateContainerBranchUpstreams(ctx context.Context, r *Repo) error {
	for _, branch := range r.Branches {
		hostRemote, hostBranch, err := r.requiredMappedBranchUpstream(ctx, c.Logger, branch)
		if err != nil {
			return err
		}
		containerUpstream, err := c.containerBranchUpstream(ctx, r, branch)
		if err != nil {
			return err
		}
		if containerUpstream.remote != hostRemote || containerUpstream.branch != hostBranch {
			return fmt.Errorf("mapped branch %q upstream changed from %q in the container to %q on the host; run md pull or md push to synchronize it", branch, branchUpstreamDisplay(containerUpstream.remote, containerUpstream.branch), branchUpstreamDisplay(hostRemote, hostBranch))
		}
	}
	return nil
}

func branchUpstreamDisplay(remote, branch string) string {
	if remote == "." {
		return branch + " (local)"
	}
	return remote + "/" + branch
}

func (c *Container) restorePullCheckout(ctx context.Context, stdout, stderr io.Writer, g *git.Checkout, originalBranch, originalCommit string) error {
	finalBranch, err := g.RunGit(ctx, "branch", "--show-current")
	if err != nil {
		return fmt.Errorf("reading final branch: %w", err)
	}
	if originalBranch != "" {
		if finalBranch != originalBranch {
			if err := c.runCmdOut(ctx, g.Root, []string{"git", "switch", "-q", originalBranch}, stdout, stderr); err != nil {
				return fmt.Errorf("restoring original branch %s: %w", originalBranch, err)
			}
		}
		return nil
	}
	finalCommit, err := g.RevParse(ctx, "HEAD")
	if err != nil {
		return fmt.Errorf("reading final HEAD: %w", err)
	}
	if finalBranch != "" || finalCommit != originalCommit {
		if err := c.runCmdOut(ctx, g.Root, []string{"git", "switch", "-q", "--detach", originalCommit}, stdout, stderr); err != nil {
			return fmt.Errorf("restoring detached HEAD %s: %w", originalCommit, err)
		}
	}
	return nil
}

func (c *Container) recoverPullCheckout(ctx context.Context, stdout, stderr io.Writer, g *git.Checkout, originalBranch, originalCommit string) error {
	rebaseActive, err := gitRebaseInProgress(ctx, g)
	if err != nil {
		return errors.Join(fmt.Errorf("checking for an interrupted rebase: %w", err), c.restorePullCheckout(ctx, stdout, stderr, g, originalBranch, originalCommit))
	}
	if rebaseActive {
		return nil
	}
	return c.restorePullCheckout(ctx, stdout, stderr, g, originalBranch, originalCommit)
}

func (c *Container) untagImage(ctx context.Context, image string) error {
	if err := c.Runtime.UntagImage(ctx, image); err != nil {
		return fmt.Errorf("untagging image %s: %w", image, err)
	}
	return nil
}

// revokeSudo removes sudo access from a forked container.
//
// A fork created from a sudo-enabled snapshot can inherit /etc/group and the
// user's password hash. Revocation makes an explicit non-sudo fork match its
// requested capabilities before the SSH readiness probe runs.
func (c *Container) revokeSudo(ctx context.Context) error {
	out, err := c.Runtime.Run(ctx, "", "exec", "--user", "0:0", c.Name, "bash", "-lc", revokeSudoCommand)
	if err != nil {
		return fmt.Errorf("revoking sudo in %s: %w: %s", c.Name, err, out)
	}
	return nil
}

// fillFromInspect parses docker/podman inspect JSON output into c.
//
// Both Docker and Podman inspect return a JSON array, even for a single
// container.
func (c *Container) fillFromInspect(ctx context.Context, data []byte) error {
	raw, err := containers.ParseInspectContainer(data)
	if err != nil {
		return err
	}
	c.Name = raw.Name
	c.State = raw.State
	c.Labels = maps.Clone(raw.Labels)
	c.SSHPort = raw.SSHPort
	c.VNCPort = raw.VNCPort
	c.CreatedAt = raw.CreatedAt
	return c.loadMDLabels(ctx, raw.Labels)
}

func (c *Container) loadMDLabels(ctx context.Context, labels map[string]string) error {
	for k, v := range labels {
		switch k {
		case "md.repos":
			if data, err := base64.StdEncoding.DecodeString(v); err == nil {
				if err := json.Unmarshal(data, &c.Repos); err != nil {
					c.Logger.Log(ctx, slog.LevelWarn, "failed to unmarshal repos label", "err", err)
				}
				c.migrateRepoRemotes(ctx)
				for i := range c.Repos {
					if err := c.Repos[i].Validate(); err != nil {
						return fmt.Errorf("inspect repos[%d]: %w", i, err)
					}
				}
			}
		case "md.display":
			c.Display = v == "1"
		case "md.tailscale":
			c.Tailscale = v == "1"
		case "md.tailscale_tags":
			c.TailscaleTags = strings.Fields(v)
		case "md.usb":
			c.USB = v == "1"
		case "md.sudo":
			c.Sudo = v == "1"
		}
	}
	return nil
}

// migrateRepoRemotes reconstructs Remotes for container labels created before
// Repo.Remotes was persisted. It reads the host checkout's configured remotes,
// excluding synthetic transport remotes while retaining a recorded default that
// is no longer configured. Migration is in-memory only; discovery failures are
// logged so container inspection can still proceed.
func (c *Container) migrateRepoRemotes(ctx context.Context) {
	for i := range c.Repos {
		r := &c.Repos[i]
		r.populateContainerPath()
		r.ContainerPath = ResolveContainerPath(r.ContainerPath)
		if len(r.Remotes) == 0 {
			if err := r.resolveRemotes(ctx, c.Logger, c.Name); err != nil {
				c.Logger.WarnContext(ctx, "failed to migrate repo remotes", "repo", r.GitRoot, "err", err)
			}
			if r.DefaultRemote != "" && !slices.Contains(r.Remotes, r.DefaultRemote) {
				r.Remotes = append(r.Remotes, r.DefaultRemote)
			}
		}
	}
}

func (c *Container) configureContainerRemotes(ctx context.Context, stdout, stderr io.Writer, r *Repo, refreshUpstreams bool, postCommands ...string) error {
	// postCommands run after the remote config in the same remote shell. Push,
	// Pull, and provisioning use this to express the full ordered git transition
	// at one call site.
	commands, err := c.containerGitConfigCommands(ctx, r, refreshUpstreams, postCommands...)
	if err != nil {
		return err
	}
	if err := c.runCmdOut(ctx, "", c.SSHCommand(nil, strings.Join(commands, " && ")), stdout, stderr); err != nil {
		return fmt.Errorf("configuring remotes for %s: %w", r.ContainerPath, err)
	}
	return nil
}

func (c *Container) containerGitConfigCommands(ctx context.Context, r *Repo, refreshUpstreams bool, postCommands ...string) ([]string, error) {
	configs, err := r.containerRemoteConfigs(ctx, c.Logger)
	if err != nil {
		return nil, fmt.Errorf("reading host remotes for %s: %w", r.GitRoot, err)
	}
	identity, err := r.gitIdentity(ctx, c.Logger)
	if err != nil {
		return nil, err
	}
	hooksPath, err := r.containerHooksPath(ctx, c.Logger)
	if err != nil {
		return nil, err
	}
	var upstreamCommands []string
	if refreshUpstreams {
		upstreamCommands, err = r.containerBranchUpstreamCommands(ctx, c.Logger)
		if err != nil {
			return nil, err
		}
	}
	commands := containerRemoteConfigCommands(r, configs)
	commands = slices.Insert(commands, 1, gitIdentityCommands("--local", identity)...)
	if hooksPath != "" {
		commands = append(commands, "git config --local --replace-all core.hooksPath "+shellQuote(hooksPath))
	}
	commands = append(commands, postCommands...)
	return append(commands, upstreamCommands...), nil
}

func containerRemoteConfigCommands(r *Repo, configs []containerRemoteConfig) []string {
	commands := []string{"cd " + shellQuote(r.ContainerPath)}
	for _, config := range configs {
		remoteConfigPrefix := "remote." + config.name
		if config.url != "" {
			commands = append(commands, "git config --replace-all "+shellQuote(remoteConfigPrefix+".url")+" "+shellQuote(config.url))
		}
		commands = append(commands, "git config --replace-all "+shellQuote(remoteConfigPrefix+".fetch")+" "+shellQuote("+refs/heads/*:"+remoteTrackingRef(config.name, "*")))
		if config.configured {
			commands = append(commands, "(git config --unset-all "+shellQuote(remoteConfigPrefix+".pushurl")+" >/dev/null 2>&1 || true)")
			if config.pushURL != "" && config.pushURL != config.url {
				commands = append(commands, "git config --replace-all "+shellQuote(remoteConfigPrefix+".pushurl")+" "+shellQuote(config.pushURL))
			}
		}
	}
	return commands
}

func gitIdentityCommands(scope string, identity gitIdentity) []string {
	commands := make([]string, 0, 2)
	for _, setting := range []struct {
		key   string
		value string
	}{
		{key: "user.email", value: identity.email},
		{key: "user.name", value: identity.name},
	} {
		if setting.value == "" {
			commands = append(commands, "(git config "+scope+" --unset-all "+setting.key+" >/dev/null 2>&1 || true)")
		} else {
			commands = append(commands, "git config "+scope+" --replace-all "+setting.key+" "+shellQuote(setting.value))
		}
	}
	return commands
}

// configureGlobalGitIdentity sets the host user's global identity in the
// container before agents can commit in bind-mounted repositories.
func (c *Container) configureGlobalGitIdentity(ctx context.Context, stdout, stderr io.Writer) error {
	identity, err := c.globalGitIdentity(ctx)
	if err != nil {
		return err
	}
	commands := gitIdentityCommands("--global", identity)
	if err := c.runCmdOut(ctx, "", c.SSHCommand(nil, strings.Join(commands, " && ")), stdout, stderr); err != nil {
		return fmt.Errorf("configuring global Git identity: %w", err)
	}
	return nil
}

func (c *Container) pushContainerRefs(ctx context.Context, r *Repo, refspecs []string) error {
	if len(refspecs) == 0 {
		return nil
	}
	var stderr bytes.Buffer
	if err := c.pushRefspecs(ctx, r.GitRoot, nil, c.Name, refspecs, true, io.Discard, &stderr); err != nil {
		return commandErrorWithStderr("pushing refs", err, stderr.String())
	}
	return nil
}

// pushRefspecs pushes refspecs in command-line-size-bounded batches. It
// disables repository hooks and implicit follow-tags behavior, and optionally
// forces updates. The receiver accepts shallow roots from the host without
// fetching full history. A failure can leave earlier batches applied; an empty
// refspec list is a no-op.
//
// Store-backed sources can transfer refs even if their worktree is missing.
func (c *Container) pushRefspecs(ctx context.Context, gitRoot string, store *git.ObjectStore, remote string, refspecs []string, force bool, stdout, stderr io.Writer) error {
	if len(refspecs) == 0 {
		return nil
	}
	var shallow string
	var err error
	if store == nil {
		shallow, err = c.runCmd(ctx, gitRoot, []string{"git", "rev-parse", "--is-shallow-repository"})
	} else {
		shallow, err = store.RunGit(ctx, "rev-parse", "--is-shallow-repository")
	}
	if err != nil {
		return err
	}
	for start := 0; start < len(refspecs); {
		// Git's receive-pack shallow connectivity check can truncate its
		// command list after the first new shallow root. Send one ref at a
		// time so every update receives a status and is actually applied.
		end := start + 1
		if shallow != "true" {
			end = refspecBatchEnd(refspecs, start)
		}
		args := make([]string, 0, 9+end-start)
		// These pushes replicate refs into a task container. They must not run
		// user-configured pre-push hooks, which are intended for developer
		// publishes and can require unavailable host-specific dependencies.
		args = append(args, "push", "-q", "--no-verify", "--no-follow-tags",
			"--receive-pack=git -c receive.shallowUpdate=true receive-pack")
		if force {
			args = append(args, "-f")
		}
		args = append(args, remote)
		args = append(args, refspecs[start:end]...)
		if store == nil {
			err = c.runCmdOut(ctx, gitRoot, append([]string{"git"}, args...), stdout, stderr)
		} else {
			err = c.runCommandOut(ctx, store.Command(ctx, args...), stdout, stderr)
		}
		if err != nil {
			return err
		}
		start = end
	}
	return nil
}

// refspecBatchEnd returns the exclusive end of the batch beginning at start.
// It respects maxPushRefspecBytes while always including at least one refspec.
func refspecBatchEnd(refspecs []string, start int) int {
	end := start
	size := 0
	for end < len(refspecs) && (end == start || size+len(refspecs[end])+1 <= maxPushRefspecBytes) {
		size += len(refspecs[end]) + 1
		end++
	}
	return end
}

func appendUniqueRefspecs(refspecs []string, more ...string) []string {
	// Deduplicate by destination. Two sources can legitimately target the same
	// container ref when a mapped branch is also the default/tracked branch.
	seen := make(map[string]struct{}, len(refspecs)+len(more))
	for _, refspec := range refspecs {
		seen[refspecDestination(refspec)] = struct{}{}
	}
	for _, refspec := range more {
		destination := refspecDestination(refspec)
		if _, ok := seen[destination]; ok {
			continue
		}
		seen[destination] = struct{}{}
		refspecs = append(refspecs, refspec)
	}
	return refspecs
}

func refspecDestination(refspec string) string {
	_, destination, ok := strings.Cut(refspec, ":")
	if !ok {
		return refspec
	}
	return destination
}

// pushMappedBranchRefs transfers mapped tips, cached remote refs, tags, and
// local upstreams together. Local upstreams are staged so the transfer cannot
// move container HEAD before callers preserve its history.
func (c *Container) pushMappedBranchRefs(ctx context.Context, stdout, stderr io.Writer, r *Repo) (*containerBranchTransfer, error) {
	transfer := &containerBranchTransfer{bases: make([]containerBranchBase, len(r.Branches))}
	refspecs := make([]string, 0, len(r.Branches))
	for i, b := range r.Branches {
		base, err := r.resolveContainerBranchBase(ctx, c.Logger, b)
		if err != nil {
			return nil, fmt.Errorf("resolve branch base for %s: %w", b, err)
		}
		transfer.bases[i] = base
		refspecs = appendUniqueRefspecs(refspecs, base.source+":"+base.destination)
	}
	syncRefspecs, err := r.containerSyncRefspecs(ctx, c.Logger, nil)
	if err != nil {
		return nil, err
	}
	for _, refspec := range syncRefspecs {
		source, destination, _ := strings.Cut(refspec, ":")
		if branch, ok := strings.CutPrefix(destination, "refs/heads/"); ok {
			transfer.upstreams = append(transfer.upstreams, branch)
			refspec = source + ":" + containerIncomingUpstreamRefPrefix + branch
		}
		refspecs = appendUniqueRefspecs(refspecs, refspec)
	}
	if err := c.pushRefspecs(ctx, r.GitRoot, nil, c.Name, refspecs, true, stdout, stderr); err != nil {
		return nil, fmt.Errorf("push mapped branches: %w", err)
	}
	return transfer, nil
}

// containerBranchSetupCommands returns shell commands that create/reset mapped
// branches inside the container from their selected base refs and configure each
// branch to track the same upstream as its host branch.
func containerBranchSetupCommands(bases []containerBranchBase) []string {
	commands := make([]string, 0, 6*len(bases))
	for i, base := range bases {
		branch := shellQuote(base.branch)
		baseRef := shellQuote(base.ref)
		if i == 0 {
			commands = append(commands, "git switch -q -C "+branch+" "+baseRef)
		} else {
			commands = append(commands, "git branch -q -f "+branch+" "+baseRef)
		}
		commands = append(commands, branchTrackingCommands(base.branch, branchUpstreamSpec{
			remote:     base.upstreamRemote,
			branch:     base.upstreamBranch,
			pushRemote: base.pushRemote,
		})...)
		if base.ref == base.destination && strings.HasPrefix(base.destination, containerIncomingRefPrefix) {
			commands = append(commands, "git update-ref -d "+baseRef)
		}
	}
	return commands
}

// containerSyncRefspec returns the refspec that records source as the sync
// point of branch inside the container, which is the base "md diff" reports
// from. Source must resolve to a commit the host already has.
func containerSyncRefspec(source, branch string) string {
	return "+" + source + ":" + containerSyncRefPrefix + branch
}

// branchSyncRefspecs returns one refspec per branch pair, recording each source
// branch's host commit as the integration point of the destination branch
// created from it. The two slices pair by position; planFork builds them that
// way.
func branchSyncRefspecs(sourceBranches, destBranches []string) []string {
	refspecs := make([]string, 0, len(sourceBranches))
	for i, b := range sourceBranches {
		refspecs = append(refspecs, containerSyncRefspec("refs/heads/"+b, destBranches[i]))
	}
	return refspecs
}

// recordHostBranchSyncPoints records the mapped host branch tips as the bases
// reported by md diff. Call it only after the container branches have been
// reset successfully, so a failed reset leaves the previous bases in place.
func (c *Container) recordHostBranchSyncPoints(ctx context.Context, r *Repo) error {
	refspecs := branchSyncRefspecs(r.Branches, r.Branches)
	if r.submodule {
		refspecs = append(refspecs, containerSyncRefspec("refs/heads/"+r.Branches[0], "HEAD"))
	}
	if err := c.pushContainerRefs(ctx, r, refspecs); err != nil {
		return fmt.Errorf("recording integration points for %s: %w", r.ContainerPath, err)
	}
	return nil
}

// recordFetchedBranchSyncPoints acknowledges fetched container commits only
// after Pull has integrated every mapped branch into the host checkout.
func (c *Container) recordFetchedBranchSyncPoints(ctx context.Context, r *Repo, fetched []FetchedBranch) error {
	refspecs := make([]string, 0, len(fetched))
	for _, f := range fetched {
		refspecs = append(refspecs, containerSyncRefspec(f.CommitHash, f.BranchName))
		if r.submodule && f.BranchName == r.Branches[0] {
			refspecs = append(refspecs, containerSyncRefspec(f.CommitHash, "HEAD"))
		}
	}
	if err := c.pushContainerRefs(ctx, r, refspecs); err != nil {
		return fmt.Errorf("recording integration points for %s: %w", r.ContainerPath, err)
	}
	return nil
}

// prepareTailscaleAuthKey mints an ephemeral pre-authorized auth key when
// Tailscale is requested.
func prepareTailscaleAuthKey(ctx context.Context, opts *StartOpts) error {
	if !opts.tailscale() {
		return nil
	}
	key, err := generateTailscaleAuthKey(ctx, opts.TailscaleAPIKey, opts.tailscaleTags())
	if err != nil {
		return fmt.Errorf("tailscale auth key: %w", err)
	}
	opts.tailscaleAuthKey = key
	return nil
}

// pullBranches integrates mapped branches from the container's remote-tracking
// refs into the host's local branches. previousTips are the tracking refs from
// before the fetch; they identify amended container commits that replace,
// rather than extend, host history.
func (c *Container) pullBranches(ctx context.Context, stdout, stderr io.Writer, g *git.Checkout, branches []string, previousTips map[string]string) error {
	for _, branch := range branches {
		if err := c.pullBranch(ctx, stdout, stderr, g, branch, previousTips[branch]); err != nil {
			return fmt.Errorf("integrating branch %s: %w", branch, err)
		}
	}
	return nil
}

func (c *Container) pullBranch(ctx context.Context, stdout, stderr io.Writer, g *git.Checkout, branch, previousTip string) error {
	localRef := "refs/heads/" + branch
	remoteRef := remoteTrackingRef(c.Name, branch)
	run := func(operation string, args ...string) error {
		if err := c.runCmdOut(ctx, g.Root, append([]string{"git"}, args...), stdout, stderr); err != nil {
			return fmt.Errorf("%s: %w", operation, err)
		}
		return nil
	}

	exists, err := g.RefExists(ctx, localRef)
	if err != nil {
		return err
	}
	if !exists {
		return run("creating local branch "+branch, "update-ref", localRef, remoteRef)
	}
	currentBranch, err := g.RunGit(ctx, "branch", "--show-current")
	if err != nil {
		return fmt.Errorf("reading current branch: %w", err)
	}
	if previousTip != "" {
		extendsPreviousTip, err := gitIsAncestor(ctx, g, previousTip, remoteRef)
		if err != nil {
			return fmt.Errorf("comparing previous and fetched container tips: %w", err)
		}
		if !extendsPreviousTip {
			localTip, err := g.RevParse(ctx, localRef)
			if err != nil {
				return fmt.Errorf("reading local tip: %w", err)
			}
			if localTip == previousTip {
				if currentBranch == branch {
					return run("resetting branch "+branch+" to rewritten container history", "reset", "--hard", "-q", remoteRef)
				}
				return run("updating branch "+branch+" to rewritten container history", "update-ref", localRef, remoteRef, previousTip)
			}
			localExtendsPreviousTip, err := gitIsAncestor(ctx, g, previousTip, localRef)
			if err != nil {
				return fmt.Errorf("comparing previous container and local tips: %w", err)
			}
			if localExtendsPreviousTip {
				if err := run("switching to branch "+branch, "switch", "-q", branch); err != nil {
					return err
				}
				return run("rebasing branch "+branch+" onto rewritten container history", "rebase", "-q", "--onto", remoteRef, previousTip)
			}
		}
	}
	if currentBranch == branch {
		return run("rebasing branch "+branch+" onto "+remoteRef, "rebase", "-q", remoteRef)
	}
	fastForward, err := gitIsAncestor(ctx, g, localRef, remoteRef)
	if err != nil {
		return fmt.Errorf("checking for fast-forward: %w", err)
	}
	if fastForward {
		return run("fast-forwarding branch "+branch, "update-ref", localRef, remoteRef)
	}
	if err := run("switching to branch "+branch, "switch", "-q", branch); err != nil {
		return err
	}
	return run("rebasing branch "+branch+" onto "+remoteRef, "rebase", "-q", remoteRef)
}

func gitIsAncestor(ctx context.Context, g *git.Checkout, ancestor, descendant string) (bool, error) {
	if _, err := g.RunGit(ctx, "merge-base", "--is-ancestor", ancestor, descendant); err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() == 1 {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func gitRebaseInProgress(ctx context.Context, g *git.Checkout) (bool, error) {
	out, err := g.RunGit(ctx, "rev-parse", "--git-path", "rebase-apply", "--git-path", "rebase-merge")
	if err != nil {
		return false, err
	}
	for stateDir := range strings.SplitSeq(out, "\n") {
		if !filepath.IsAbs(stateDir) {
			stateDir = filepath.Join(g.Root, stateDir)
		}
		if _, err := os.Stat(stateDir); err == nil {
			return true, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

// waitForSSH confirms the SSH account can run commands and reports an
// inaccessible KVM device without failing startup.
func (c *Container) waitForSSH(ctx context.Context, deadline time.Time) error {
	var lastErr error
	// Rootless runtimes can expose the device without mapping the host kvm
	// group. Probe it after sshd has initialized the account's groups.
	const kvmDenied = "md: kvm open failed"
	sshArgs := c.SSHCommand(nil, "[ ! -c /dev/kvm ] || ( : <> /dev/kvm ) 2>/dev/null || printf '%s\\n' '"+kvmDenied+"'")
	c.Logger.Log(ctx, slog.LevelDebug, "ssh", "cmd", sshArgs)
	for {
		cmd := exec.CommandContext(ctx, sshArgs[0], sshArgs[1:]...) //nolint:gosec // args are from trusted SSH config
		cmd.Env = c.commandEnv()
		if out, err := cmd.CombinedOutput(); err == nil {
			if slices.Contains(strings.Split(string(out), "\n"), kvmDenied) {
				c.Logger.WarnContext(ctx, "KVM acceleration unavailable: the SSH user cannot open /dev/kvm",
					"runtime", c.Runtime.Name(),
					"hint", "On rootless Podman, see md start --help for /dev/kvm ACL setup or use a rootful runtime")
			}
			return nil
		} else {
			lastErr = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for SSH on %s: %w", c.Name, lastErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// gatherGitMetadata runs SSH commands to collect branch, stat, and log from
// the container checkout at dir. This data is always small.
func (c *Container) gatherGitMetadata(ctx context.Context, dir string) string {
	repo := shellQuote(dir)
	cmd := "cd " + repo + " && " + gitBaseRefCommand() + " && echo '=== Branch ===' && git rev-parse --abbrev-ref HEAD && echo && echo '=== Files Changed ===' && git -c core.quotePath=true -c color.ui=false diff --no-color --no-ext-diff --no-textconv --stat --stat-width=80 --stat-name-width=60 --stat-count=100 --cached HEAD -- . && echo && echo '=== Recent Commits ===' && git -c color.ui=false log -5 --no-color --format='%H %s' \"$base_ref\" -- ."
	out, _ := c.runCmd(ctx, "", c.SSHCommand(nil, cmd))
	return out
}

// gatherGitDiff runs SSH to get the full patience diff from the container
// checkout at dir. Explicit formatting flags keep repository and user Git
// configuration from changing the patch consumed by the commit-message
// generator.
func (c *Container) gatherGitDiff(ctx context.Context, dir string) string {
	repo := shellQuote(dir)
	cmd := "cd " + repo + " && git -c core.quotePath=true -c color.ui=false diff --no-color --no-ext-diff --no-textconv --patience --find-renames=50% --src-prefix=a/ --dst-prefix=b/ --output-indicator-new=+ --output-indicator-old=- --output-indicator-context=' ' --submodule=short --no-relative --unified=10 --cached HEAD -- ."
	out, _ := c.runCmd(ctx, "", c.SSHCommand(nil, cmd))
	return out
}

type containerStatePolicy uint8

const (
	containerMustBeRunning containerStatePolicy = iota
	containerMayBeStopped
)

func (c *Container) checkContainerState(ctx context.Context, policy containerStatePolicy) error {
	inspected, err := c.Runtime.InspectContainer(ctx, c.Name)
	if err != nil {
		return fmt.Errorf("inspecting container %q with %s: %w", c.Name, c.Runtime.Name(), err)
	}
	state := inspected.State
	if state != "" && state != "running" && (policy != containerMayBeStopped || state != "exited") {
		if policy == containerMayBeStopped {
			return fmt.Errorf("Container %s is %s. Fork requires a running or stopped container", c.Name, state)
		}
		return fmt.Errorf("Container %s is stopped. Restart it with: md start", c.Name)
	}
	var issues []string
	for i := range c.Repos {
		gitRoot := c.Repos[i].GitRoot
		if _, err := c.runCmd(ctx, gitRoot, []string{"git", "remote", "get-url", c.Name}); err != nil {
			issues = append(issues, fmt.Sprintf("Git remote is missing from %q", gitRoot))
		}
	}
	sshConfigDir := filepath.Join(c.Home, ".ssh", "config.d")
	_, sshErr := os.Stat(filepath.Join(sshConfigDir, c.Name+".conf"))
	sshExists := sshErr == nil

	if !sshExists {
		issues = append(issues, "SSH config is missing")
	}
	if len(issues) > 0 {
		return fmt.Errorf("inconsistent state detected for %s:\n  - %s\nConsider running 'md purge' to clean up, then 'md start' to restart",
			c.Name, strings.Join(issues, "\n  - "))
	}
	return nil
}

// containerNotListening explains why a started container is not reachable. A
// container that already exited reports its state and the tail of its log,
// which is where md's startup writes the reason it refused to run: Docker drops
// the port bindings of a stopped container, so a port-mapping message alone
// hides the cause.
func (c *Container) containerNotListening(ctx context.Context, reason string) error {
	if c.State == "running" {
		return fmt.Errorf("container %s %s", c.Name, reason)
	}
	err := fmt.Errorf("container %s %s (state %s)", c.Name, reason, c.State)
	// Both streams: startup logs to stdout and reports capability errors on stderr.
	var logs strings.Builder
	if logErr := c.Runtime.RunOut(ctx, "", &logs, &logs, "logs", "--tail", "50", c.Name); logErr == nil {
		if tail := strings.TrimSpace(logs.String()); tail != "" {
			err = fmt.Errorf("%w\nlast container log lines:\n%s", err, tail)
		}
	}
	return err
}

// refreshRuntimeFields re-reads the container state, port mappings, labels and
// creation time from the runtime.
func (c *Container) refreshRuntimeFields(ctx context.Context) error {
	raw, err := c.Runtime.InspectContainer(ctx, c.Name)
	if err != nil {
		return err
	}
	c.Name = raw.Name
	c.State = raw.State
	c.Labels = maps.Clone(raw.Labels)
	c.SSHPort = raw.SSHPort
	c.VNCPort = raw.VNCPort
	c.CreatedAt = raw.CreatedAt
	return c.loadMDLabels(ctx, raw.Labels)
}

// ensureImageLocked checks whether the user image needs rebuilding and, if so,
// builds it. Returns the immutable image ID so concurrent tag updates do not
// affect the container launch. The caller must hold Client.lockBuild until the
// runtime has created the container to prevent pruning between build and launch.
// The caller has validated platform and caches.
func (c *Container) ensureImageLocked(ctx context.Context, stdout, stderr io.Writer, baseImage, platform string, caches []CacheMount, quiet bool) (string, error) {
	platform = Platform(platform).Resolve().String()
	imageName := userImageName(baseImage, activeCacheKey(caches, c.Home), platform)
	id, err := c.currentImageID(ctx, imageName, baseImage, platform, caches)
	if err != nil {
		return "", err
	}
	if id != "" {
		if !quiet {
			_, _ = fmt.Fprintf(stdout, "- Docker image %s is up to date, skipping build.\n", imageName)
		}
		return id, nil
	}
	imageID, err := c.buildSpecializedImage(ctx, stdout, stderr, imageName, baseImage, platform, caches, agentContainerPaths(), quiet, false)
	if err != nil {
		return "", err
	}
	c.invalidateImageBuildCache()
	return imageID, nil
}

// tagRefspecs returns one source-to-destination refspec for each tag selected
// from the newline-delimited output of `git tag --list`. Matching uses Go
// regular-expression MatchString semantics; an empty expression selects none.
func tagRefspecs(tagRegexp, tagOutput string) ([]string, error) {
	if tagRegexp == "" || tagOutput == "" {
		return nil, nil
	}
	pattern, err := regexp.Compile(tagRegexp)
	if err != nil {
		return nil, fmt.Errorf("compile tag regexp %q: %w", tagRegexp, err)
	}
	tags := strings.Split(tagOutput, "\n")
	refspecs := make([]string, 0, len(tags))
	for _, tag := range tags {
		if pattern.MatchString(tag) {
			ref := "refs/tags/" + tag
			refspecs = append(refspecs, ref+":"+ref)
		}
	}
	return refspecs, nil
}

// runCmd executes a command, captures its output, and returns (stdout, error).
// If dir is non-empty, the command runs in that directory.
func (c *Container) runCmd(ctx context.Context, dir string, args []string) (string, error) {
	// Command arguments are redacted before logging.
	// codeql[go/clear-text-logging]
	c.Logger.Log(ctx, slog.LevelDebug, "exec", "cmd", containers.RedactCommandArgsForLog(args))
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // args are from trusted callers
	cmd.Dir = dir
	cmd.Env = c.commandEnv("LANG=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		err = commandErrorWithStderr("", err, stderr.String())
	}
	return strings.TrimSpace(string(out)), err
}

// tailscaleResumeTimeout bounds how long Revive waits for tailscaled to leave
// its startup states before deciding whether the node needs a new login.
const tailscaleResumeTimeout = 30 * time.Second

// tailscaleResumePoll is the interval between tailscaled state reads.
const tailscaleResumePoll = 250 * time.Millisecond

// resumeTailscale logs a revived container in again when its node is gone.
//
// The launch auth key in the container's environment is single-use and
// expires after five minutes, so start.sh resumes tailscaled's saved login on
// a restart instead of using it. The tailnet removes an ephemeral node 30 to
// 60 minutes after it goes offline; tailscaled then reports NeedsLogin, and
// resumeTailscale mints a new key and runs /root/tailscale-up.sh with it. The
// new node has a new ID. Any other state, including a tailscaled still
// starting at the deadline, keeps the saved login.
func (c *Container) resumeTailscale(ctx context.Context, stdout, stderr io.Writer, apiKey string) error {
	deadline := time.Now().Add(tailscaleResumeTimeout)
	for {
		state := ""
		if out, err := c.Runtime.Run(ctx, "", "exec", c.Name, "tailscale", "status", "--json"); err == nil {
			var status tailscaleStatus
			if err := json.Unmarshal([]byte(out), &status); err == nil {
				state = status.BackendState
			}
		}
		switch state {
		case "NeedsLogin":
			if apiKey == "" {
				return errors.New("the tailnet removed the stopped container's Tailscale node; logging in again needs a Tailscale API key")
			}
			key, err := generateTailscaleAuthKey(ctx, apiKey, tailscaleTagsOrDefault(c.TailscaleTags))
			if err != nil {
				return fmt.Errorf("tailscale auth key: %w", err)
			}
			if err := c.Runtime.RunOut(ctx, "", stdout, stderr, "exec", "--user", "0:0", "-e", "TAILSCALE_AUTHKEY="+key, c.Name, "/root/tailscale-up.sh"); err != nil {
				return fmt.Errorf("tailscale login: %w", err)
			}
			return nil
		case "", "NoState", "Starting":
			if !time.Now().Before(deadline) {
				c.Logger.Log(ctx, slog.LevelWarn, "tailscale still starting after revive", "state", state)
				return nil
			}
		default:
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(tailscaleResumePoll):
		}
	}
}

// runCmdOut executes a command, directing its stdout and stderr to the given writers.
// If dir is non-empty, the command runs in that directory.
func (c *Container) runCmdOut(ctx context.Context, dir string, args []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // args are from trusted callers
	cmd.Dir = dir
	cmd.Env = c.commandEnv("LANG=C")
	return c.runCommandOut(ctx, cmd, stdout, stderr)
}

func (c *Container) runCommandOut(ctx context.Context, cmd *exec.Cmd, stdout, stderr io.Writer) error {
	// Command arguments are redacted before logging.
	// codeql[go/clear-text-logging]
	c.Logger.Log(ctx, slog.LevelDebug, "exec", "cmd", containers.RedactCommandArgsForLog(cmd.Args))
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

func (c *Container) objectStore(gitDir string) *git.ObjectStore {
	return &git.ObjectStore{GitDir: gitDir, Env: c.commandEnv()}
}

func updateStoreRefs(ctx context.Context, store *git.ObjectStore, updates string) error {
	cmd := store.Command(ctx, "update-ref", "--stdin")
	cmd.Stdin = strings.NewReader(updates)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return commandErrorWithStderr("git update-ref", err, string(output))
	}
	return nil
}

// submoduleGitConfigCommands mirrors usable transport and branch configuration
// directly from a module gitdir, including deinitialized host modules whose
// configured worktree no longer exists. It never copies local checkout paths.
func (c *Container) submoduleGitConfigCommands(ctx context.Context, root string, store *git.ObjectStore, dst string) (commands, refs []string, err error) {
	run := func(args ...string) (string, error) { return store.RunGit(ctx, args...) }
	remotes, err := run("remote")
	if err != nil {
		return nil, nil, err
	}
	var configs []containerRemoteConfig
	var symbolicCommands []string
	var excluded []string
	for remote := range strings.SplitSeq(remotes, "\n") {
		if remote == "" {
			continue
		}
		remoteURL, err := run("remote", "get-url", remote)
		if err != nil {
			return nil, nil, err
		}
		if remote == c.Name || strings.HasPrefix(remoteURL, "user@"+remote+":") {
			excluded = append(excluded, remote)
			continue
		}
		pushURL, err := run("remote", "get-url", "--push", remote)
		if err != nil {
			return nil, nil, err
		}
		configs = append(configs, containerRemoteConfig{name: remote, url: convertGitURLToHTTPS(remoteURL), pushURL: convertGitURLToHTTPS(pushURL), configured: true})
		out, err := run("for-each-ref", "--format=%(refname) %(symref)", "refs/remotes/"+remote+"/")
		if err != nil {
			return nil, nil, err
		}
		for line := range strings.SplitSeq(out, "\n") {
			ref, symbolic, _ := strings.Cut(strings.TrimSpace(line), " ")
			if ref != "" && symbolic == "" {
				refs = append(refs, ref+":"+ref)
			}
			if symbolic != "" {
				symbolicCommands = append(symbolicCommands, "git symbolic-ref "+shellQuote(ref)+" "+shellQuote(symbolic))
			}
		}
	}
	commands = containerRemoteConfigCommands(&Repo{ContainerPath: dst}, configs)
	commands = append(commands, symbolicCommands...)
	config, err := run("config", "--local", "--null", "--list")
	if err != nil {
		return nil, nil, err
	}
	var hasName, hasEmail bool
	for entry := range strings.SplitSeq(config, "\x00") {
		key, value, ok := strings.Cut(entry, "\n")
		if !ok {
			continue
		}
		if key == "user.name" && value != "" {
			hasName = true
		}
		if key == "user.email" && value != "" {
			hasEmail = true
		}
		copyValue := key == "user.name" || key == "user.email" || key == "remote.pushdefault"
		if key == "core.hookspath" && filepath.IsLocal(value) && !strings.HasPrefix(value, "~") {
			copyValue = true
			value = filepath.ToSlash(value)
		}
		if strings.HasPrefix(key, "branch.") {
			_, field, _ := strings.CutLast(key, ".")
			copyValue = field == "remote" || field == "merge" || field == "pushremote"
		}
		if (strings.HasSuffix(key, ".remote") || strings.HasSuffix(key, ".pushremote") || key == "remote.pushdefault") && slices.Contains(excluded, value) {
			copyValue = false
		}
		if copyValue {
			commands = append(commands, "git config --replace-all "+shellQuote(key)+" "+shellQuote(value))
		}
	}
	// A host module may have no identity of its own even when the mapped
	// superproject has a repository-local identity. Give agents that identity.
	identity, err := (&Repo{GitRoot: root}).gitIdentity(ctx, c.Logger)
	if err != nil {
		return nil, nil, err
	}
	if !hasName && identity.name != "" {
		commands = append(commands, "git config user.name "+shellQuote(identity.name))
	}
	if !hasEmail && identity.email != "" {
		commands = append(commands, "git config user.email "+shellQuote(identity.email))
	}
	commands = append(commands, "git config gc.auto 0", "git config gc.pruneExpire never")
	return commands, refs, nil
}

// pushSubmodules transfers submodule bare repos from hostGitRoot into the
// container at containerRepoPath and initializes them at all nesting depths
// without requiring network access. Modules without a mirrored remote get
// an origin from the parent repository's initialized submodule URL, using
// the same HTTPS conversion as mirrored remotes. containerRepoPath is the
// absolute path inside the container (e.g. /home/user/src/myrepo).
//
// Returns nil when no submodules are declared or when submodules are declared
// but not yet cloned on the host (uninitialized).
func (c *Container) pushSubmodules(ctx context.Context, stdout, stderr io.Writer, containerRepoPath, hostGitRoot, tagRegexp string, quiet bool) error {
	g := &git.Checkout{Root: hostGitRoot, Logger: c.Logger}
	subs, err := g.ListSubmodules(ctx)
	if err != nil {
		return err
	}
	if len(subs) == 0 {
		return nil
	}
	moduleDirs, err := g.FindModuleDirs(ctx)
	if err != nil {
		return err
	}
	if len(moduleDirs) == 0 {
		// Submodules declared but not yet cloned on host — skip silently.
		return nil
	}
	if !quiet {
		_, _ = fmt.Fprintf(stdout, "- pushing %d submodule(s) ...\n", len(moduleDirs))
	}

	containerModulesBase := containerRepoPath + "/.git/modules"
	hostModulesBase := filepath.Join(hostGitRoot, ".git", "modules")

	for _, relPath := range moduleDirs {
		hostModuleDir := filepath.Join(hostModulesBase, relPath)
		// Use forward slashes: container is always Linux.
		containerModuleDir := containerModulesBase + "/" + filepath.ToSlash(relPath)

		// Use the same shallow-aware sender as ordinary repositories. Select
		// local branches explicitly so batching also applies to submodules.
		store := c.objectStore(hostModuleDir)
		format, err := store.RunGit(ctx, "rev-parse", "--show-object-format")
		if err != nil {
			return fmt.Errorf("read submodule object format %s: %w", relPath, err)
		}
		// Initialize as bare so git push can transfer objects, then unset
		// core.bare (git submodule update sets core.worktree on the module
		// gitdir, which conflicts with core.bare=true). Also set
		// receive.denyCurrentBranch=ignore so that git push works even though
		// the repo is no longer bare after the unset.
		initCmd := "git init -q --bare"
		if flag := gitInitObjectFormatArg(format); flag != "" {
			initCmd += " " + shellQuote(flag)
		}
		initCmd += " " + shellQuote(containerModuleDir) +
			" && git -C " + shellQuote(containerModuleDir) + " config --unset core.bare" +
			" && git -C " + shellQuote(containerModuleDir) + " config receive.denyCurrentBranch ignore"
		if err := c.runCmdOut(ctx, "", c.SSHCommand(nil, initCmd), stdout, stderr); err != nil {
			return fmt.Errorf("init submodule %s: %w", relPath, err)
		}
		branches, err := store.RunGit(ctx, "for-each-ref", "--format=%(refname)", "refs/heads/")
		if err != nil {
			return fmt.Errorf("list submodule branches %s: %w", relPath, err)
		}
		// A shallow module's detached HEAD may be the gitlink commit without
		// being reachable from a branch or selected tag. Keep it advertised so
		// the offline submodule checkout can resolve that commit. Only this
		// md-owned seed is force-updated; user branches remain protected.
		refspecs := []string{"+HEAD:" + containerSubmoduleHeadRef}
		for ref := range strings.SplitSeq(branches, "\n") {
			if ref != "" {
				refspecs = append(refspecs, ref+":"+ref, ref+":"+containerSyncRefPrefix+strings.TrimPrefix(ref, "refs/heads/"))
			}
		}
		if tagRegexp != "" {
			tags, err := store.RunGit(ctx, "tag", "--list")
			if err != nil {
				return fmt.Errorf("list submodule tags %s: %w", relPath, err)
			}
			tagRefs, err := tagRefspecs(tagRegexp, tags)
			if err != nil {
				return fmt.Errorf("select submodule tags %s: %w", relPath, err)
			}
			refspecs = append(refspecs, tagRefs...)
		}
		commands, remoteRefs, err := c.submoduleGitConfigCommands(ctx, hostGitRoot, store, containerModuleDir)
		if err != nil {
			return fmt.Errorf("read submodule config %s: %w", relPath, err)
		}
		refspecs = appendUniqueRefspecs(refspecs, remoteRefs...)
		containerURL := "user@" + c.Name + ":" + containerModuleDir
		if err := c.pushRefspecs(ctx, "", store, containerURL, refspecs, false, stdout, stderr); err != nil {
			return fmt.Errorf("push submodule refs %s: %w", relPath, err)
		}
		if err := c.runCmdOut(ctx, "", c.SSHCommand(nil, strings.Join(commands, " && ")), stdout, stderr); err != nil {
			return fmt.Errorf("configure submodule %s: %w", relPath, err)
		}
	}

	// All objects and configuration are already present in each module gitdir.
	// Let Git connect their worktrees and check out gitlinks without fetching.
	// Only declared modules whose object stores were transferred are initialized;
	// a missing object or a failed nested checkout must fail provisioning.
	script := "cd " + shellQuote(containerRepoPath) + ` && __md_sm_fix() {
  local gd line name val names remotes url
  local -a remote_config=()
  # A parent fallback is available during checkout before md installs it.
  if [ -n "${1:-}" ]; then
    remote_config=(-c "remote.origin.url=$1")
  fi
  gd=$(git rev-parse --git-dir)
  [ -d "$gd/modules" ] || return 0

  # Collect submodules declared in .gitmodules whose data exists locally.
  names=()
  while IFS= read -r line; do
    name="${line#submodule.}"
    name="${name%.path}"
    if [ ! -d "$gd/modules/$name" ]; then
      echo "md: submodule '$name': not initialized on host (no .git/modules/$name)" >&2
      continue
    fi
    names+=("$name")
  done < <(git config --file .gitmodules --name-only --get-regexp '^submodule\..*\.path$')
  [ "${#names[@]}" -gt 0 ] || return 0

  # Initialize the selected declarations, retaining their actual URLs.
  for name in "${names[@]}"; do
    val=$(git config --file .gitmodules "submodule.$name.path")
    git "${remote_config[@]}" submodule init -q -- "$val" || return $?
  done

  # Phase 2: remove stale directories left by previous failed checkouts,
  # then let git submodule update clone + checkout from local data.
  for name in "${names[@]}"; do
    val=$(git config --file .gitmodules "submodule.$name.path")
    [ -f "$val/.git" ] && continue
    [ -d "$val" ] && rm -rf "$val"
  done

  # Phase 3: clone from local module dirs and checkout (instant, no network).
  git -c advice.detachedHead=false submodule update --no-fetch >&2 || return $?

  # Report fallback URLs for md to configure, and pass them to child init
  # so Git can resolve nested relative URLs.
  for name in "${names[@]}"; do
    val=$(git config --file .gitmodules "submodule.$name.path")
    if [ -f "$val/.git" ]; then
      remotes=$(git -C "$val" remote) || return $?
      url=
      if [ -z "$remotes" ]; then
        url=$(git config --local --get "submodule.$name.url") || return $?
        printf '%s\0%s\0' "$PWD/$val" "$url" || return $?
      fi
      git -C "$val" update-ref ` + shellQuote(containerSyncRefPrefix+"HEAD") + ` HEAD || return $?
      (cd -- "./$val" && __md_sm_fix "$url") || return $?
    fi
    true
  done
}
export -f __md_sm_fix && __md_sm_fix`
	var fallbacks bytes.Buffer
	if err := c.runCmdOut(ctx, "", c.SSHCommand(nil, script), &fallbacks, stderr); err != nil {
		return fmt.Errorf("submodule update: %w", err)
	}
	var origins strings.Builder
	for records := fallbacks.String(); records != ""; {
		dir, rest, hasDir := strings.Cut(records, "\x00")
		rawURL, rest, hasURL := strings.Cut(rest, "\x00")
		if !hasDir || !hasURL {
			return errors.New("invalid submodule remote configuration response")
		}
		origin := convertGitURLToHTTPS(rawURL)
		if origin == "" {
			return fmt.Errorf("invalid origin URL for submodule %s", dir)
		}
		fmt.Fprintf(&origins, "%s\x00%s\x00", dir, origin)
		records = rest
	}
	if origins.Len() != 0 {
		args := c.SSHCommand(nil, `while IFS= read -r -d '' dir && IFS= read -r -d '' url; do
  git -C "$dir" remote add -- origin "$url" || exit
done`)
		cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // md-owned SSH command
		cmd.Env = c.commandEnv("LANG=C")
		cmd.Stdin = strings.NewReader(origins.String())
		if err := c.runCommandOut(ctx, cmd, stdout, stderr); err != nil {
			return fmt.Errorf("configure submodule origins: %w", err)
		}
	}
	return nil
}

// createContainer starts the runtime container and marks it running. The caller
// must protect the image from pruning until this returns.
func (c *Container) createContainer(ctx context.Context, stdout, stderr io.Writer, opts *StartOpts, imageName string) error {
	if len(c.Repos) > 1000 {
		return fmt.Errorf("too many repositories: %d (max 1000)", len(c.Repos))
	}
	info, err := c.Runtime.Info(ctx)
	if err != nil {
		return err
	}
	if opts.MaxMemory > 0 {
		for _, arg := range opts.ExtraRunArgs {
			name, _, _ := strings.Cut(arg, "=")
			if name == "--" || name == "--memory" || name == "--cgroup-conf" || name == "--cgroups" || strings.HasPrefix(name, "-m") {
				return fmt.Errorf("extra runtime flag %q conflicts with the enforced container memory limit", name)
			}
		}
		if !info.MemoryLimit {
			return errors.New("runtime cannot enforce container memory limits; enable the memory cgroup controller")
		}
		if opts.MaxMemory < 6*1024*1024 {
			return fmt.Errorf("memory limit must be at least 6 MiB: %d bytes", opts.MaxMemory)
		}
	}
	user := resolveUserIdentity(c.Runtime.Name(), runtime.GOOS, info, os.Getuid(), os.Getgid())
	if opts.Sudo && user.keepID {
		return errors.New("sudo is not supported with rootless podman; use docker instead")
	}
	p := Platform(opts.Platform).Resolve()
	if err := p.Validate(); err != nil {
		return err
	}
	platform := p.String()
	runArgs := []string{
		"run", "-d",
		"--platform", platform,
		"--name", c.Name,
		"--hostname", c.Name,
		"-p", "127.0.0.1::22",
		// Localtime: mount the host timezone file. Docker Desktop on Windows/macOS provides
		// a virtual /etc/localtime inside the VM, so the flag is universal. The image keeps
		// /etc/localtime a regular file; mounting over a symlink would follow it and clobber
		// /usr/share/zoneinfo/Etc/UTC, breaking TZ=UTC inside the container.
		"-v", "/etc/localtime:/etc/localtime:ro",
	}
	cpus := opts.MaxCPUs
	if cpus == DefaultMaxCPUs {
		n := info.CPUs
		cpus = min(n, max(2, n-2))
	}
	if cpus > 0 {
		runArgs = append(runArgs, "--cpus", strconv.Itoa(cpus))
	}

	if opts.Display {
		runArgs = append(runArgs, "-p", "127.0.0.1::5901", "-e", "MD_DISPLAY=1")
	}

	if kvmAvailable() {
		runArgs = append(runArgs, "--device=/dev/kvm")
	}
	// Sandbox capabilities.
	// - SYS_PTRACE: needed for strace/debuggers. Scoped to the container's
	//   PID namespace — cannot attach to host processes.
	// - seccomp=unconfined: disables the syscall allowlist so strace, bpf,
	//   and Chrome's sandbox work. Does NOT grant capabilities — the
	//   capability set still limits what the process can do.
	runArgs = append(runArgs,
		"--cap-add=SYS_PTRACE",
		"--security-opt", "seccomp=unconfined")
	// - apparmor=unconfined: disables AppArmor's mandatory-access-control
	//   profile so Chrome can create namespaces and sandboxed processes can
	//   access /proc. Docker-only; podman uses SELinux and passing this
	//   option can hang on kernel security filesystem access.
	if c.Runtime.Name() != "podman" {
		runArgs = append(runArgs, "--security-opt", "apparmor=unconfined")
	}

	runArgs = append(runArgs, user.runArgs()...)

	// NET_ADMIN and NET_RAW are always granted:
	// - tcpdump uses AF_PACKET sockets which require NET_RAW.
	// - Tailscale manipulates the network interface (route table changes)
	//   which requires NET_ADMIN.
	// Both are scoped to the container's network namespace.
	runArgs = append(runArgs,
		"--cap-add=NET_ADMIN", "--cap-add=NET_RAW")

	// Pass through the host TUN device when Tailscale or rootless Podman
	// (via -sudo) need to create network interfaces.
	if opts.tailscale() || opts.Sudo {
		runArgs = append(runArgs, "--device=/dev/net/tun:/dev/net/tun")
	}

	// Tailscale.
	//
	// Two approaches exist for providing /dev/net/tun to the container:
	//
	//   1. --device=/dev/net/tun:/dev/net/tun (chosen): passes the host's
	//      pre-existing TUN device into the container. This is the approach
	//      recommended by Tailscale's official Docker image and blog posts.
	//      Pros: no MKNOD capability needed (MKNOD allows creating arbitrary
	//      device nodes — a known container breakout vector per
	//      hacktricks/angelica.gitbook.io). Avoids cgroup v2 device allowlist
	//      issues with dynamically-created nodes (containerd/containerd#11078).
	//      Cons: requires the host kernel to have the tun module loaded and
	//      /dev/net/tun present before container start.
	//
	//   2. --cap-add=MKNOD + internal mknod (dropped): the container creates
	//      its own /dev/net/tun with mknod c 10 200. Pros: works even if the
	//      host lacks /dev/net/tun (uncommon on modern systems). Cons: MKNOD
	//      is a security liability; dynamically-created device nodes may be
	//      blocked by cgroup v2 DeviceAllow rules in newer containerd/runc
	//      versions. Tailscale themselves moved away from this pattern.
	//
	// Ref: https://tailscale.com/kb/1282/docker (official Docker image docs)
	// Ref: https://tailscale.com/blog/docker-tailscale-guide (blog post)
	// Ref: https://github.com/containerd/containerd/issues/11078 (cgroup v2
	//      breakage of internal mknod)
	if opts.tailscale() {
		runArgs = append(runArgs,
			"-e", "MD_TAILSCALE=1")
		if opts.tailscaleAuthKey != "" {
			runArgs = append(runArgs, "-e", "TAILSCALE_AUTHKEY="+opts.tailscaleAuthKey)
		}
	}

	// USB passthrough (Linux only; Docker Desktop on macOS/Windows runs in a
	// VM that cannot access host USB devices). Use a bind mount + cgroup rule
	// so raw USB devices plugged in after container start are visible. USB
	// serial adapters are separate character devices, so attach the adapters
	// present at container start as well.
	if opts.USB {
		if runtime.GOOS != "linux" {
			return fmt.Errorf("--usb requires Linux; Docker Desktop on %s cannot pass through host USB devices", runtime.GOOS)
		}
		serialDevices, err := hostUSBSerialDevices()
		if err != nil {
			return err
		}
		runArgs = append(runArgs, usbRunArgs(serialDevices)...)
	}

	home := c.Home
	for _, m := range opts.Mounts {
		arg, err := m.dockerArg(home)
		if err != nil {
			return err
		}
		runArgs = append(runArgs, "-v", arg)
	}

	// Set md metadata labels.
	if opts.Sudo {
		sudoPassword, err := generatePassword()
		if err != nil {
			return fmt.Errorf("generating sudo password: %w", err)
		}
		c.sudoPassword = sudoPassword
		// SYS_ADMIN: allows start.sh to remount /proc and unmask Docker's
		// /proc tmpfs mounts, both required for nested user namespaces.
		// /dev/fuse:  required by fuse-overlayfs, the default rootless
		// Podman storage driver.
		// See: https://www.redhat.com/sysadmin/podman-inside-container
		runArgs = append(runArgs,
			"--label", "md.sudo=1",
			"--label", "md.sudo-password="+sudoPassword,
			"-e", "MD_SUDO_PASSWORD="+sudoPassword,
			"--cap-add=SYS_ADMIN",
			"--device=/dev/fuse")
	}
	reposJSON, err := json.Marshal(c.Repos)
	if err != nil {
		return fmt.Errorf("encoding md.repos label: %w", err)
	}
	// Base64-encode so commas in JSON don't corrupt the comma-separated
	// label parsing in unmarshalContainer.
	runArgs = append(runArgs, "--label", "md.repos="+base64.StdEncoding.EncodeToString(reposJSON))
	if opts.Display {
		runArgs = append(runArgs, "--label", "md.display=1")
	}
	if opts.tailscale() {
		// Space-separated: list output joins labels with commas.
		runArgs = append(runArgs, "--label", "md.tailscale=1", "--label", "md.tailscale_tags="+strings.Join(opts.tailscaleTags(), " "))
	}
	if opts.USB {
		runArgs = append(runArgs, "--label", "md.usb=1")
	}
	for _, l := range opts.Labels {
		runArgs = append(runArgs, "--label", l)
	}
	runArgs = append(runArgs, opts.ExtraRunArgs...)
	// Keep the cap last: runtimes accept clustered shorthand such as -im0,
	// which cannot be identified by checking an argument's first flag alone.
	if opts.MaxMemory > 0 {
		runArgs = append(runArgs, "--memory", strconv.FormatUint(opts.MaxMemory, 10))
	}
	runArgs = append(runArgs, imageName)

	if opts.Quiet {
		if _, err := c.Runtime.Run(ctx, "", runArgs...); err != nil {
			return fmt.Errorf("starting container: %w", err)
		}
	} else {
		_, _ = fmt.Fprintf(stdout, "- Starting container %s ... ", c.Name)
		if err := c.Runtime.RunOut(ctx, "", stdout, stderr, runArgs...); err != nil {
			_, _ = fmt.Fprintln(stdout)
			return fmt.Errorf("starting container: %w", err)
		}
	}
	c.State = "running"
	return nil
}

// configureLaunchedContainer queries ports, writes SSH config, and sets up
// host-side git remotes after the runtime has created the container.
func (c *Container) configureLaunchedContainer(ctx context.Context, stdout, stderr io.Writer, opts *StartOpts) error {
	home := c.Home
	// Get creation time and port mappings in one inspect call.
	if err := c.refreshRuntimeFields(ctx); err != nil {
		return fmt.Errorf("inspecting started container: %w", err)
	}
	port := c.SSHPort
	if port == 0 {
		return c.containerNotListening(ctx, "has no SSH port mapping")
	}
	if !opts.Quiet {
		_, _ = fmt.Fprintf(stdout, "- Found ssh port %d\n", port)
	}
	if opts.Display && c.VNCPort != 0 && !opts.Quiet {
		_, _ = fmt.Fprintf(stdout, "- Found VNC port %d (display :1)\n", c.VNCPort)
	}

	// Write SSH config.
	sshConfigDir := filepath.Join(home, ".ssh", "config.d")
	if err := os.MkdirAll(sshConfigDir, 0o700); err != nil {
		return err
	}
	c.sshConfigPath = filepath.Join(sshConfigDir, c.Name+".conf")
	knownHostsPath := filepath.Join(sshConfigDir, c.Name+".known_hosts")
	hostPubKey, err := os.ReadFile(c.HostKeyPath + ".pub")
	if err != nil {
		return fmt.Errorf("reading host public key: %w", err)
	}
	if err := writeSSHConfig(sshConfigDir, c.Name, port, c.UserKeyPath, knownHostsPath, c.ControlMaster); err != nil {
		return err
	}
	if err := writeKnownHosts(knownHostsPath, port, strings.TrimSpace(string(hostPubKey))); err != nil {
		return err
	}

	// Set up git remotes for all repos before waiting for SSH, so they are
	// ready to push as soon as the connection is established.
	if len(c.Repos) > 0 {
		for i := range c.Repos {
			r := &c.Repos[i]
			rPath := r.ContainerPath
			_, _ = c.runCmd(ctx, r.GitRoot, []string{"git", "remote", "rm", c.Name})
			if err := c.runCmdOut(ctx, r.GitRoot, []string{"git", "remote", "add", c.Name, "user@" + c.Name + ":" + rPath}, stdout, stderr); err != nil {
				return fmt.Errorf("adding git remote for %s: %w", rPath, err)
			}
		}
	}
	return nil
}

// hostUSBSerialDevices returns the USB serial device nodes currently attached
// to the host. They must be added individually because they are separate from
// the raw USB bus device hierarchy.
func hostUSBSerialDevices() ([]string, error) {
	var paths []string
	for _, pattern := range []string{"/dev/ttyACM*", "/dev/ttyUSB*"} {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return nil, fmt.Errorf("finding USB serial devices with %q: %w", pattern, err)
		}
		for _, path := range matches {
			info, err := os.Stat(path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("checking USB serial device %q: %w", path, err)
			}
			if info.Mode()&os.ModeCharDevice != 0 {
				paths = append(paths, path)
			}
		}
	}
	return paths, nil
}

// usbRunArgs returns runtime arguments that expose raw USB and the specified
// USB serial device nodes to a container.
func usbRunArgs(serialDevices []string) []string {
	args := make([]string, 0, 3+len(serialDevices))
	args = append(args,
		"-v", "/dev/bus/usb:/dev/bus/usb",
		"--device-cgroup-rule=c 189:* rwm",
	)
	for _, path := range serialDevices {
		args = append(args, "--device="+path)
	}
	return args
}

// waitForTCP polls until a TCP connection to addr succeeds or the deadline is
// exceeded.
func waitForTCP(ctx context.Context, addr string, deadline time.Time) error {
	dialer := net.Dialer{Timeout: 500 * time.Millisecond}
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for TCP %s", addr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// provisionContainer waits for SSH, pushes repos and submodules, and sends .env.
// Must be called after configureLaunchedContainer.
//
// Mapped branches and default refs are pushed together to reduce latency.
func (c *Container) provisionContainer(ctx context.Context, stdout, stderr io.Writer, opts *StartOpts) (*StartResult, error) {
	result := &StartResult{}
	minBytes := opts.GitObjectCopyMinBytes
	if minBytes == 0 {
		minBytes = 512 << 20
	}

	// Phase 1: wait for SSH to accept connections.
	addr := fmt.Sprintf("localhost:%d", c.SSHPort)
	if err := waitForTCP(ctx, addr, time.Now().Add(containerSSHReadyTimeout)); err != nil {
		return nil, err
	}
	if err := c.waitForSSH(ctx, time.Now().Add(containerSSHReadyTimeout)); err != nil {
		return nil, err
	}
	if err := c.configureGlobalGitIdentity(ctx, stdout, stderr); err != nil {
		return nil, err
	}

	// Phase 2: push all repos into the container in parallel, including
	// submodules. Each repo pushes to a distinct path (~/src/<name>).
	//
	// Host-side branch tips that do not match a cached remote-tracking ref are
	// pushed into refs/md/incoming/<name> as checkout seeds. Each working branch
	// tracks the same upstream as its corresponding host branch.
	if len(c.Repos) > 0 {
		if !opts.Quiet {
			_, _ = fmt.Fprintln(stdout, "- git clone into container ...")
		}
		if err := provisionRepositories(ctx, len(c.Repos), func(egCtx context.Context, repoIdx int) error {
			r := &c.Repos[repoIdx]

			if err := c.initContainerRepo(egCtx, r.GitRoot, r.ContainerPath, stdout, stderr); err != nil {
				return fmt.Errorf("init repo %s in container: %w", r.ContainerPath, err)
			}
			seeded, err := seedContainerRepo(egCtx, c, r, minBytes, stdout, stderr)
			if err != nil {
				return err
			}
			if err := r.ResolveDefaults(egCtx, c.Logger); err != nil {
				return fmt.Errorf("resolve defaults for %s: %w", r.ContainerPath, err)
			}
			transfer, err := c.pushMappedBranchRefs(egCtx, stdout, stderr, r)
			if err != nil {
				return fmt.Errorf("push repo %s: %w", r.ContainerPath, err)
			}
			remoteURL, _ := c.runCmd(egCtx, r.GitRoot, []string{"git", "remote", "get-url", r.DefaultRemote})
			httpsURL := convertGitURLToHTTPS(remoteURL)
			if !opts.Quiet && httpsURL != "" {
				_, _ = fmt.Fprintf(stdout, "- Set %s %s to %s\n", r.ContainerPath, r.DefaultRemote, httpsURL)
			}
			if err := c.configureContainerRemotes(egCtx, stdout, stderr, r, true, transfer.setupCommands()...); err != nil {
				return err
			}
			if err := c.recordHostBranchSyncPoints(egCtx, r); err != nil {
				return err
			}
			if seeded {
				if err := clearSeedRefs(egCtx, c, r); err != nil {
					return fmt.Errorf("clear seed refs for %s: %w", r.ContainerPath, err)
				}
			}

			if err := c.pushSubmodules(egCtx, stdout, stderr, r.ContainerPath, r.GitRoot, r.TagRegexp, opts.Quiet); err != nil {
				return fmt.Errorf("push submodules for %s: %w", r.ContainerPath, err)
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}

	// Phase 3: send .env into the container, combining per-repo .env files
	// and extra environment updates from opts.
	if err := c.sendEnv(ctx, stdout, opts); err != nil {
		return nil, err
	}

	return result, nil
}

// initContainerRepo initializes containerPath inside the container with the
// same Git object format (such as sha1 or sha256) as hostGitRoot.
func (c *Container) initContainerRepo(ctx context.Context, hostGitRoot, containerPath string, stdout, stderr io.Writer) error {
	format, err := c.runCmd(ctx, hostGitRoot, []string{"git", "rev-parse", "--show-object-format"})
	if err != nil {
		return fmt.Errorf("read object format: %w", err)
	}
	initCmd := "git init -q"
	if flag := gitInitObjectFormatArg(format); flag != "" {
		initCmd += " " + shellQuote(flag)
	}
	initCmd += " " + shellQuote(containerPath)
	return c.runCmdOut(ctx, "", c.SSHCommand(nil, initCmd), stdout, stderr)
}

// gitInitObjectFormatArg returns the --object-format flag for git init when
// format is a non-default Git object hash algorithm (such as sha256). Omitting
// it for sha1 preserves compatibility with older Git builds in foreign images.
func gitInitObjectFormatArg(format string) string {
	format = strings.TrimSpace(format)
	if format == "" || format == "sha1" {
		return ""
	}
	return "--object-format=" + format
}

// seedRefPrefix namespaces temporary refs that advertise copied history to
// the first push, so it sends only missing objects. Setup removes these refs
// afterward; they are not container branches.
const seedRefPrefix = "refs/md/seed/"

type seedSnapshot struct {
	objectsDir string
	refs       string
}

// seedSource locates the common object store and snapshots refs that keep its
// objects advertised during the initial push. An empty snapshot skips copying.
func seedSource(ctx context.Context, gitRoot string) (seedSnapshot, error) {
	g := &git.Checkout{Root: gitRoot}
	shallow, err := g.RunGit(ctx, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return seedSnapshot{}, err
	}
	if shallow == "true" {
		// Copying objects and refs without shallow roots advertises incomplete
		// history. Let the ordinary push transfer the boundaries with the objects.
		return seedSnapshot{}, nil
	}
	objectPath, err := g.RunGit(ctx, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return seedSnapshot{}, err
	}
	objectsDir := filepath.FromSlash(objectPath)
	if _, err := os.Stat(filepath.Join(objectsDir, "info", "alternates")); err == nil {
		// The ordinary push resolves objects in alternates; a file copy cannot.
		return seedSnapshot{}, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return seedSnapshot{}, err
	}
	out, err := g.RunGit(ctx, "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return seedSnapshot{}, err
	}
	if out == "" {
		return seedSnapshot{}, nil
	}
	var refs strings.Builder
	refs.WriteString("# pack-refs with: sorted\n")
	for line := range strings.SplitSeq(out, "\n") {
		oid, ref, ok := strings.Cut(line, " ")
		if !ok || !strings.HasPrefix(ref, "refs/") {
			return seedSnapshot{}, fmt.Errorf("invalid Git ref %q", line)
		}
		fmt.Fprintf(&refs, "%s %s%s\n", oid, seedRefPrefix, strings.TrimPrefix(ref, "refs/"))
	}
	return seedSnapshot{objectsDir: objectsDir, refs: refs.String()}, nil
}

// writeSeedTar streams the object store and temporary refs as an uncompressed
// archive that can be extracted into a newly initialized Git repository.
func writeSeedTar(w io.Writer, objectsDir, refs string) error {
	tw := tar.NewWriter(w)
	if err := filepath.WalkDir(objectsDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			return fmt.Errorf("unsupported Git object entry %s", path)
		}
		rel, err := filepath.Rel(filepath.Dir(objectsDir), path)
		if err != nil {
			return err
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		f, err := os.Open(path) //nolint:gosec // walked below the trusted Git object directory
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, f)
		return errors.Join(copyErr, f.Close())
	}); err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: "packed-refs", Mode: 0o644, Size: int64(len(refs)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := io.WriteString(tw, refs); err != nil {
		return err
	}
	return tw.Close()
}

// seedContainerRepo copies large host object stores into the container before
// the ordinary push. It reports whether a copy occurred so refs can be cleared.
func seedContainerRepo(ctx context.Context, c *Container, r *Repo, minBytes int64, stdout, stderr io.Writer) (bool, error) {
	if minBytes == -1 {
		return false, nil
	}
	stats, err := (&git.Checkout{Root: r.GitRoot}).ObjectStats(ctx)
	if err != nil || stats.LooseBytes+stats.PackBytes < minBytes {
		return false, err
	}
	snapshot, err := seedSource(ctx, r.GitRoot)
	if err != nil || snapshot.objectsDir == "" {
		return false, err
	}
	available, err := c.runCmd(ctx, "", c.SSHCommand(nil, "if command -v tar >/dev/null; then printf yes; else printf no; fi"))
	if err != nil {
		return false, err
	}
	if available == "no" {
		c.Logger.WarnContext(ctx, "container has no tar; skipping direct repository object copy", "repo", r.GitRoot)
		return false, nil
	}
	if _, err := fmt.Fprintf(stdout, "- copy Git objects for %s ...\n", r.GitRoot); err != nil {
		return false, err
	}
	reader, writer := io.Pipe()
	produced := make(chan error, 1)
	go func() {
		err := writeSeedTar(writer, snapshot.objectsDir, snapshot.refs)
		_ = writer.CloseWithError(err)
		produced <- err
	}()
	args := c.SSHCommand(nil, "tar -xf - -C "+shellQuote(r.ContainerPath+"/.git"))
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // md-owned SSH command
	cmd.Env = c.commandEnv("LANG=C")
	cmd.Stdin = reader
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	runErr := cmd.Run()
	_ = reader.Close()
	writeErr := <-produced
	if err := errors.Join(runErr, writeErr); err != nil {
		return false, fmt.Errorf("copy Git objects for %s: %w", r.GitRoot, err)
	}
	return true, nil
}

// clearSeedRefs removes temporary refs after the initial push has reused the
// copied objects.
func clearSeedRefs(ctx context.Context, c *Container, r *Repo) error {
	// Seed refs must remain advertised until the first push finishes. Remove
	// them afterward so they do not become part of the container's Git model.
	command := "cd " + shellQuote(r.ContainerPath) +
		" && git for-each-ref --format='delete %(refname)' " + shellQuote(seedRefPrefix) +
		" | git update-ref --stdin"
	_, err := c.runCmd(ctx, "", c.SSHCommand(nil, command))
	return err
}

// provisionRepositories runs independent repository setup operations with a
// bounded fan-out so large workspaces cannot exhaust SSH server capacity.
func provisionRepositories(ctx context.Context, count int, provision func(context.Context, int) error) error {
	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(maxConcurrentRepoProvisioning)
	for repoIdx := range count {
		eg.Go(func() error {
			select {
			case repoProvisionSlots <- struct{}{}:
				defer func() { <-repoProvisionSlots }()
			case <-egCtx.Done():
				return egCtx.Err()
			}
			return provision(egCtx, repoIdx)
		})
	}
	return eg.Wait()
}

func renderExtraEnv(entries []string) ([]byte, error) {
	var result []byte
	for _, entry := range entries {
		line, err := renderExtraEnvEntry(entry)
		if err != nil {
			return nil, err
		}
		result = append(result, line...)
		result = append(result, '\n')
	}
	return result, nil
}

func renderExtraEnvEntry(entry string) (string, error) {
	name, value, ok := strings.Cut(entry, "=")
	if !ok || !validExtraEnvName(name) {
		return "", fmt.Errorf("invalid extra env %q: use NAME=value or NAME= to unset", entry)
	}
	if value == "" {
		return "unset " + name, nil
	}
	return name + "=" + shellSingleQuote(value), nil
}

func validExtraEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i, c := range name {
		if c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || i > 0 && c >= '0' && c <= '9' {
			continue
		}
		return false
	}
	return true
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// envFileContent assembles the content written to the container's ~/.env from
// each repository's .env file followed by the extra environment entries.
//
// Repository files are parsed as dotenv and re-emitted as shell-safe lines,
// because the container sources the result through BASH_ENV on every shell. A
// value a dotenv reader accepts as `KEY = "value"` is not valid shell, so
// copying the file verbatim makes every command in the container print a
// "command not found" diagnostic. Lines that cannot be represented are skipped.
func envFileContent(roots, extraEnv []string) (content []byte, err error) {
	var buf bytes.Buffer
	for _, root := range roots {
		source := filepath.Join(root, ".env")
		data, readErr := os.ReadFile(source) //nolint:gosec // source is a repository root the user asked md to mount.
		if readErr != nil {
			continue
		}
		for _, line := range parseDotenv(data) {
			buf.WriteString(line)
			buf.WriteByte('\n')
		}
	}
	if len(extraEnv) > 0 {
		rendered, renderErr := renderExtraEnv(extraEnv)
		if renderErr != nil {
			return nil, renderErr
		}
		buf.Write(rendered)
	}
	if buf.Len() == 0 {
		return nil, nil
	}
	return buf.Bytes(), nil
}

// parseDotenv parses one .env file into shell-safe assignment lines.
//
// It accepts blank lines, `#` comments, an optional `export` prefix, whitespace
// around `=`, and single- or double-quoted values. A line that does not parse is
// skipped, because writing it verbatim would make the container print a shell
// diagnostic on every command.
func parseDotenv(data []byte) []string {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	var lines []string
	for raw := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			lines = append(lines, line)
			continue
		}
		name, value, ok := cutEnvAssignment(line)
		if !ok {
			continue
		}
		text, quote, ok := parseEnvValue(value)
		if !ok {
			continue
		}
		if quote {
			text = shellSingleQuote(text)
		}
		lines = append(lines, name+"="+text)
	}
	return lines
}

// cutEnvAssignment splits a dotenv line into its variable name and raw value.
// It accepts an optional `export` prefix and whitespace around `=`.
func cutEnvAssignment(line string) (name, value string, ok bool) {
	rest, _ := strings.CutPrefix(line, "export")
	if rest != line && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
		line = strings.TrimLeft(rest, " \t")
	}
	idx := strings.IndexByte(line, '=')
	if idx < 0 {
		return "", "", false
	}
	name = strings.TrimSpace(line[:idx])
	if !validExtraEnvName(name) {
		return "", "", false
	}
	return name, strings.TrimLeft(line[idx+1:], " \t"), true
}

// parseEnvValue extracts the value of a dotenv assignment. It returns the text
// to write and whether that text must be shell-quoted as a literal.
//
// A single-quoted value is always literal. A double-quoted or unquoted value
// that references a variable or runs a command is passed through so the shell
// expands it, matching how the file was sourced before parsing; everything else
// is quoted so a value a dotenv reader accepts cannot reach the shell verbatim.
// The ok result reports whether the value is well formed.
func parseEnvValue(value string) (text string, quote, ok bool) {
	if value == "" {
		return "", true, true
	}
	switch value[0] {
	case '\'':
		end := strings.IndexByte(value[1:], '\'')
		if end < 0 || !envTrailingComment(value[end+2:]) {
			return "", false, false
		}
		return value[1 : end+1], true, true
	case '"':
		text, ok := parseDoubleQuotedEnv(value)
		if !ok {
			return "", false, false
		}
		if strings.ContainsAny(text, "$`") {
			return value, false, true
		}
		return text, true, true
	default:
		text := strings.TrimRight(stripEnvComment(value), " \t")
		if strings.ContainsAny(text, "$`") {
			return text, false, true
		}
		return text, true, true
	}
}

// parseDoubleQuotedEnv unescapes a double-quoted dotenv value.
func parseDoubleQuotedEnv(value string) (string, bool) {
	var b strings.Builder
	for i := 1; i < len(value); i++ {
		switch c := value[i]; c {
		case '\\':
			if i+1 >= len(value) {
				return "", false
			}
			i++
			switch value[i] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '"', '\\', '$':
				b.WriteByte(value[i])
			default:
				b.WriteByte('\\')
				b.WriteByte(value[i])
			}
		case '"':
			if !envTrailingComment(value[i+1:]) {
				return "", false
			}
			return b.String(), true
		default:
			b.WriteByte(c)
		}
	}
	return "", false
}

// envTrailingComment reports whether the text after a closing quote is only
// whitespace or a `#` comment.
func envTrailingComment(s string) bool {
	s = strings.TrimSpace(s)
	return s == "" || strings.HasPrefix(s, "#")
}

// stripEnvComment removes an unquoted inline comment. A `#` starts a comment
// only at the start of the value or after whitespace.
func stripEnvComment(s string) string {
	for i := range len(s) {
		if s[i] == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return s[:i]
		}
	}
	return s
}

// sendEnv assembles the per-repo .env files and the extra environment updates
// from opts, then copies them into the container at /home/user/.env.
// Repository files are parsed as dotenv and written as shell-safe lines.
func (c *Container) sendEnv(ctx context.Context, stdout io.Writer, opts *StartOpts) error {
	roots := make([]string, len(c.Repos))
	for i := range c.Repos {
		roots[i] = c.Repos[i].GitRoot
	}
	envContent, err := envFileContent(roots, opts.ExtraEnv)
	if err != nil {
		return err
	}
	if len(opts.ExtraEnv) > 0 && !opts.Quiet {
		_, _ = fmt.Fprintln(stdout, "- injecting extra env vars into container ...")
	}
	if len(envContent) == 0 {
		// No repo .env and no extra env means there is nothing to copy into the
		// container.
		return nil
	}
	if !opts.Quiet {
		_, _ = fmt.Fprintln(stdout, "- sending .env into container ...")
	}
	sshEnvArgs := c.SSHCommand(nil, "cat > /home/user/.env")
	c.Logger.Log(ctx, slog.LevelDebug, "ssh", "cmd", sshEnvArgs)
	cmd := exec.CommandContext(ctx, sshEnvArgs[0], sshEnvArgs[1:]...) //nolint:gosec // args are from trusted SSH config
	cmd.Env = c.commandEnv()
	cmd.Stdin = bytes.NewReader(envContent)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("copying .env: %w\n%s", err, out)
	}
	return nil
}

// unmappedRefPrefix validates the unmapped repository path containerPath and
// returns it cleaned with the host ref namespace that FetchUnmapped fills.
// git check-ref-format validates the namespace, so it has no glob character
// that for-each-ref would expand.
func (c *Container) unmappedRefPrefix(ctx context.Context, containerPath string) (dir, prefix string, err error) {
	dir = path.Clean(containerPath)
	for i := range c.Repos {
		m := path.Clean(c.Repos[i].ContainerPath)
		if dir == m || strings.HasPrefix(dir, strings.TrimSuffix(m, "/")+"/") {
			return "", "", fmt.Errorf("%s is inside the mapped repository %s", dir, m)
		}
	}
	if !path.IsAbs(dir) || path.Dir(dir) != unmappedReposRoot {
		return "", "", fmt.Errorf("unmapped repository %q is not directly in %s", containerPath, unmappedReposRoot)
	}
	name := path.Base(dir)
	prefix = "refs/md/containers/" + c.Name + "/unmapped/" + name + "/"
	if _, err := c.runCmd(ctx, "", []string{"git", "check-ref-format", prefix + "HEAD"}); err != nil {
		return "", "", fmt.Errorf("unmapped repository %s: %s is not a valid Git ref name", dir, prefix+"HEAD")
	}
	return dir, prefix, nil
}

// UnmappedRepo is a Git repository inside a container that no mapped
// repository contains, such as a clone that a coding agent made itself. md
// synchronizes only mapped repositories, so purging the container destroys
// this repository and its work.
type UnmappedRepo struct {
	// ContainerPath is the absolute repository path inside the container.
	ContainerPath string
	// Error is set when Git cannot inspect the repository. The other fields
	// are then zero.
	Error string
	// URL is the URL of the origin remote. Without origin, it is the URL of
	// the checked-out branch's remote, then of the first remote. Empty when
	// the repository has no remote.
	URL string
	// Branch is the checked-out branch. Empty when HEAD is detached.
	Branch string
	// Upstream is the checked-out branch's upstream, e.g. "origin/main".
	// Empty when the branch has none or the upstream ref does not exist.
	Upstream string
	// Changed is the number of tracked paths with staged or unstaged changes.
	Changed int
	// Untracked is the number of untracked, non-ignored paths. An untracked
	// directory counts once.
	Untracked int
	// Ahead is the number of HEAD commits not in Upstream.
	Ahead int
	// Unpushed is the number of commits reachable from HEAD or a local
	// branch and from no remote-tracking ref. It also counts commits of
	// repositories without a remote or upstream.
	Unpushed int
	// Stashes is the number of stash entries.
	Stashes int
}

// AtRisk reports whether purging the container loses work in the
// repository: uncommitted or untracked changes, commits on no remote-tracking
// ref, or stash entries. A repository Git cannot inspect is at risk.
//
// Ahead alone is not at risk: a remote-tracking ref other than the upstream
// can hold those commits.
func (u *UnmappedRepo) AtRisk() bool {
	return u.Error != "" || u.Changed > 0 || u.Untracked > 0 || u.Unpushed > 0 || u.Stashes > 0
}

// UnmappedFetch is what [Container.FetchUnmapped] fetched from an unmapped
// repository.
type UnmappedFetch struct {
	// RefPrefix is the host ref namespace holding the fetched refs, such as
	// "refs/md/containers/md-caic-main/unmapped/other/". It ends with a slash.
	RefPrefix string
	// Branches are the repository's local branches, sorted by name. Each is
	// at RefPrefix + "heads/" + BranchName.
	Branches []FetchedBranch
	// HEAD is the commit checked out in the container, at RefPrefix + "HEAD".
	HEAD string
	// Branch is the checked-out branch, read just before the transfer. Empty
	// when HEAD is detached.
	Branch string
}

// tailWriter keeps the last max bytes written to it.
type tailWriter struct {
	buf []byte
	max int
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	if extra := len(w.buf) - w.max; extra > 0 {
		w.buf = w.buf[extra:]
	}
	return len(p), nil
}

// unmappedReposRoot is the container directory that holds the repositories.
const unmappedReposRoot = "/home/user/src"

// unmappedReposFields is the number of fields of one unmappedReposScript record.
const unmappedReposFields = 10

// unmappedReposScript lists the Git repositories directly in the directory
// "$1" and skips the directories given as the remaining arguments without
// inspecting them. A directory with a .git entry, a directory or a worktree
// file, is a repository. Symbolic links are not followed. Git takes no optional lock, so the scan does not
// make a concurrent Git command fail on index.lock.
//
// Keep the script compatible with Bash 3.2 because the test uses the host Bash on macOS.
//
// Each repository produces unmappedReposFields NUL-terminated fields, in the
// order of the UnmappedRepo fields. A repository that Git cannot inspect has
// an error message and empty or zero fields.
//
//nolint:dupword // The script repeats shell keywords and empty fields; the autofix breaks it.
const unmappedReposScript = `set -o pipefail
shopt -s nullglob dotglob
export GIT_OPTIONAL_LOCKS=0
root=$1
shift
emit() { printf '%s\0' "$@"; }
# fail reports the repository "$dir" of the calling inspect as uninspectable.
fail() { emit "$dir" "$1" '' '' '' 0 0 0 0 0; }
count_status() {
	local rec changed=0 untracked=0
	while IFS= read -r -d '' rec; do
		case $rec in
		'??'*) untracked=$((untracked + 1)) ;;
		*) changed=$((changed + 1)) ;;
		esac
	done
	printf '%d %d' "$changed" "$untracked"
}
inspect() {
	local dir=$1 err branch remote url upstream counts changed untracked ahead=0 unpushed stashes=0 tips=(HEAD --branches)
	if ! err=$(git -C "$dir" rev-parse --git-dir 2>&1 >/dev/null); then
		fail "${err:-git rev-parse failed}"
		return
	fi
	branch=$(git -C "$dir" symbolic-ref --quiet --short HEAD) || branch=
	if ! url=$(git -C "$dir" remote get-url origin 2>/dev/null); then
		url=
		remote=
		if [ -n "$branch" ]; then
			remote=$(git -C "$dir" config --get "branch.$branch.remote") || remote=
		fi
		if [ -z "$remote" ] || [ "$remote" = . ]; then
			remote=$(git -C "$dir" remote | head -n 1) || remote=
		fi
		if [ -n "$remote" ]; then
			url=$(git -C "$dir" remote get-url "$remote" 2>/dev/null) || url=
		fi
	fi
	upstream=$(git -C "$dir" rev-parse --abbrev-ref --symbolic-full-name '@{upstream}' 2>/dev/null) || upstream=
	if ! counts=$(git -C "$dir" status --porcelain=v1 -z --no-renames --untracked-files=normal 2>/dev/null | count_status); then
		fail 'git status failed'
		return
	fi
	read -r changed untracked <<<"$counts"
	if [ -n "$upstream" ] && ! ahead=$(git -C "$dir" rev-list --count '@{upstream}..HEAD' 2>/dev/null); then
		fail 'git rev-list @{upstream}..HEAD failed'
		return
	fi
	if ! git -C "$dir" rev-parse --quiet --verify HEAD >/dev/null; then
		tips=(--branches)
	fi
	if ! unpushed=$(git -C "$dir" rev-list --count "${tips[@]}" --not --remotes 2>/dev/null); then
		fail 'git rev-list --branches --not --remotes failed'
		return
	fi
	if git -C "$dir" rev-parse --quiet --verify refs/stash >/dev/null &&
		! stashes=$(git -C "$dir" rev-list --walk-reflogs --count refs/stash 2>/dev/null); then
		fail 'git rev-list --walk-reflogs refs/stash failed'
		return
	fi
	emit "$dir" '' "$url" "$branch" "$upstream" "$changed" "$untracked" "$ahead" "$unpushed" "$stashes"
}
for sub in "$root"/*/; do
	sub=${sub%/}
	for mapped in "$@"; do
		if [ "$sub" = "$mapped" ]; then
			continue 2
		fi
	done
	if [ ! -L "$sub" ] && [ -e "$sub/.git" ]; then
		inspect "$sub"
	fi
done
`

// unmappedHeadScript checks that "$1" is the top level of a Git repository
// and not a symbolic link, like unmappedReposScript, then prints the HEAD
// commit and, on a second line, the full name of the branch HEAD refers to.
// The second line is absent when HEAD is detached.
const unmappedHeadScript = `dir=$1
if [ -L "$dir" ] || [ ! -e "$dir/.git" ]; then
	printf '%s is not a Git repository\n' "$dir" >&2
	exit 1
fi
git -C "$dir" rev-parse --verify HEAD || exit
git -C "$dir" symbolic-ref --quiet HEAD || [ "$?" -eq 1 ]
`

// parseUnmappedRepos parses unmappedReposScript output.
func parseUnmappedRepos(out string) ([]UnmappedRepo, error) {
	if out == "" {
		return nil, nil
	}
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if len(fields)%unmappedReposFields != 0 {
		return nil, fmt.Errorf("unmapped repository scan: %d fields is not a multiple of %d", len(fields), unmappedReposFields)
	}
	var repos []UnmappedRepo
	for rec := range slices.Chunk(fields, unmappedReposFields) {
		p := rec[0]
		u := UnmappedRepo{ContainerPath: p, Error: rec[1], URL: rec[2], Branch: rec[3], Upstream: rec[4]}
		for i, dst := range []*int{&u.Changed, &u.Untracked, &u.Ahead, &u.Unpushed, &u.Stashes} {
			n, err := strconv.Atoi(rec[5+i])
			if err != nil {
				return nil, fmt.Errorf("unmapped repository scan: %s: %w", p, err)
			}
			*dst = n
		}
		repos = append(repos, u)
	}
	return repos, nil
}

// forkSyncPointCommands records the fork's committed branch tips as fresh
// integration points. Fork fetched those tips to the host before running these
// commands, so inherited committed work is already present on both sides while
// inherited working-tree changes remain visible to md diff.
// planFork guarantees oldPrimary is absent from branches, so the final
// deletion cannot remove an integration point recorded above.
func forkSyncPointCommands(oldPrimary string, branches []string) []string {
	commands := make([]string, 0, len(branches)+1)
	for _, branch := range branches {
		commands = append(commands, "git update-ref "+shellQuote(containerSyncRefPrefix+branch)+" "+shellQuote("refs/heads/"+branch))
	}
	commands = append(commands, "git update-ref -d "+shellQuote(containerSyncRefPrefix+oldPrimary))
	return commands
}

func branchUpstreamCommands(branch, remote, upstreamBranch string) []string {
	prefix := "branch." + branch
	return []string{
		"git config --replace-all " + shellQuote(prefix+".remote") + " " + shellQuote(remote),
		"git config --replace-all " + shellQuote(prefix+".merge") + " " + shellQuote("refs/heads/"+upstreamBranch),
	}
}

func branchTrackingCommands(branch string, spec branchUpstreamSpec) []string {
	commands := branchUpstreamCommands(branch, spec.remote, spec.branch)
	commands = append(commands, "(git config --unset-all "+shellQuote("branch."+branch+".pushRemote")+" >/dev/null 2>&1 || true)")
	if spec.pushRemote != "" {
		commands = append(commands, "git config --replace-all "+shellQuote("branch."+branch+".pushRemote")+" "+shellQuote(spec.pushRemote))
	}
	return commands
}

// backupContainerBranchesCommands preserves HEAD and all mapped branches only
// when resetting them would discard history. Ancestry errors abort the push.
// The commands print the backup name when one is created. allowMissing skips
// mapped branches absent from the container, as in a detached submodule
// checkout whose branch the push creates.
func backupContainerBranchesCommands(bases []containerBranchBase, backupBranch string, allowMissing bool) []string {
	ifPresent := func(ref, command string) string {
		if !allowMissing {
			return command
		}
		return "if git rev-parse --verify -q " + shellQuote(ref) + " >/dev/null; then " + command + "; fi"
	}
	commands := []string{"needs_backup=0"}
	for i, base := range bases {
		branchRef := "refs/heads/" + base.branch
		refs := []string{branchRef}
		if i == 0 {
			refs = append(refs, "HEAD")
		}
		for _, ref := range refs {
			check := "{ ancestry_status=0; git merge-base --is-ancestor " + shellQuote(ref) + " " + shellQuote(base.destination) +
				" || ancestry_status=$?; if [ \"$ancestry_status\" -gt 1 ]; then exit \"$ancestry_status\"; fi; " +
				"if [ \"$ancestry_status\" -ne 0 ]; then needs_backup=1; fi; }"
			if ref == branchRef {
				check = ifPresent(ref, check)
			}
			commands = append(commands, check)
		}
	}
	backups := make([]string, 0, 2+len(bases))
	backups = append(backups, "git branch -q -f "+shellQuote(backupBranch)+" HEAD")
	for i, base := range bases {
		backup := backupBranch + "-" + strconv.Itoa(i) + "-" + sanitizeDockerName(base.branch)
		branchRef := "refs/heads/" + base.branch
		backups = append(backups, ifPresent(branchRef, "git branch -q -f "+shellQuote(backup)+" "+shellQuote(branchRef)))
	}
	backups = append(backups, "printf '%s\n' "+shellQuote(backupBranch))
	commands = append(commands, "if [ \"$needs_backup\" -ne 0 ]; then "+strings.Join(backups, " && ")+"; fi")
	return commands
}

type containerBranchTransfer struct {
	bases     []containerBranchBase
	upstreams []string
}

// setupCommands applies staged tips after backup handling. Switch to the
// primary before updating upstream branches, so the old checkout stays intact
// until git switch has replaced it.
func (t *containerBranchTransfer) setupCommands() []string {
	commands := containerBranchSetupCommands(t.bases)
	for _, branch := range t.upstreams {
		ref := shellQuote(containerIncomingUpstreamRefPrefix + branch)
		commands = append(commands,
			"git update-ref "+shellQuote("refs/heads/"+branch)+" "+ref,
			"git update-ref -d "+ref,
		)
	}
	return commands
}

type containerBranchBase struct {
	branch         string
	source         string
	ref            string
	upstreamRemote string
	upstreamBranch string
	destination    string
	pushRemote     string
}

type containerRemoteConfig struct {
	name       string
	url        string
	pushURL    string
	configured bool
}

type gitIdentity struct {
	name  string
	email string
}

func defaultBranchPushSource(ctx context.Context, r *Repo) (src string, ok bool, err error) {
	g := &git.Checkout{Root: r.GitRoot}
	remoteRef := remoteTrackingRef(r.DefaultRemote, r.DefaultBranch)
	ok, err = g.RefExists(ctx, remoteRef)
	if err != nil {
		return "", false, err
	}
	if ok {
		return remoteRef, true, nil
	}
	localRef := "refs/heads/" + r.DefaultBranch
	ok, err = g.RefExists(ctx, localRef)
	if err != nil {
		return "", false, err
	}
	if ok {
		return localRef, true, nil
	}
	return "", false, nil
}

func remoteTrackingRef(remote, branch string) string {
	return "refs/remotes/" + remote + "/" + branch
}

// forkAttempt records external state created by one Fork call. On failure it
// rolls host branches back only if they still contain the exact ref and
// configuration this call wrote, then removes the partial container and
// snapshot tag.
type forkAttempt struct {
	source          *Container
	fork            *Container
	snapshotImage   string
	hostBranches    []forkHostBranchChange
	snapshotCreated bool
}

func (a *forkAttempt) rollback(ctx context.Context) error {
	var retErr error
	for i := len(a.hostBranches) - 1; i >= 0; i-- {
		retErr = errors.Join(retErr, a.hostBranches[i].rollback(ctx, a.source.Logger))
	}
	if a.fork != nil && a.fork.State != "" {
		retErr = errors.Join(retErr, a.fork.Purge(ctx, io.Discard, io.Discard))
	}
	if a.snapshotCreated {
		retErr = errors.Join(retErr, a.source.untagImage(ctx, a.snapshotImage))
	}
	return retErr
}

// convertGitURLToHTTPS converts a git URL to HTTPS format.
//
// Supports git@host:path, ssh://git@host/path, git://host/path, and HTTPS.
// URL user information is removed so host credentials are not copied into the
// container. Other values, such as local paths, are returned unchanged: URL
// parsing would read a Windows drive letter as a scheme and escape spaces.
func convertGitURLToHTTPS(rawURL string) string {
	converted := strings.TrimSpace(rawURL)
	// Matches git@host:user/repo.git
	if m := reGitAt.FindStringSubmatch(converted); m != nil {
		converted = fmt.Sprintf("https://%s/%s", m[1], m[2])
	} else if m := reSSHGit.FindStringSubmatch(converted); m != nil {
		// Matches ssh://git@host/user/repo.git
		converted = fmt.Sprintf("https://%s/%s", m[1], m[2])
	} else if m := reGitProto.FindStringSubmatch(converted); m != nil {
		// Matches git://host/user/repo.git
		converted = fmt.Sprintf("https://%s/%s", m[1], m[2])
	}
	if !strings.Contains(converted, "://") {
		return converted
	}
	parsed, err := url.Parse(converted)
	if err != nil {
		return ""
	}
	parsed.User = nil
	return parsed.String()
}

// generatePassword creates a random 20-character alphanumeric password
// suitable for the container sudo account.
func generatePassword() (string, error) {
	const chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	const pwdLen = 20
	// ceil(pwdLen * log2(62) / 8) = 15 bytes of entropy.
	var raw [15]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generating sudo password: %w", err)
	}
	// Convert random bytes to base-62 — perfectly unbiased, no rejection.
	n := new(big.Int).SetBytes(raw[:])
	var pwd [pwdLen]byte
	var rem big.Int
	base := big.NewInt(62)
	for i := len(pwd) - 1; i >= 0; i-- {
		n.DivMod(n, base, &rem)
		pwd[i] = chars[rem.Int64()]
	}
	return string(pwd[:]), nil
}

// shellQuote returns a shell-escaped version of s, safe for embedding in a
// single-quoted shell string.  Equivalent to Python's shlex.quote.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	// If the string contains only safe characters, return it as-is.
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') &&
			c != '@' && c != '%' && c != '+' && c != '=' && c != ':' && c != ',' && c != '.' &&
			c != '/' && c != '-' && c != '_' {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

func shellQuoteArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = shellQuote(arg)
	}
	return strings.Join(quoted, " ")
}

// psName handles Docker's string format and Podman's array format for the
// Names field in `docker ps --format '{{json .}}'`.
type psName string

func (n *psName) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	if data[0] == '[' {
		var names []string
		if err := json.Unmarshal(data, &names); err != nil {
			return err
		}
		if len(names) > 0 {
			*n = psName(names[0])
		}
		return nil
	}
	return json.Unmarshal(data, (*string)(n))
}

type podmanPortMapping struct {
	HostIP        string `json:"host_ip"`
	HostPort      uint16 `json:"host_port"`
	ContainerPort uint16 `json:"container_port"`
	Proto         string `json:"protocol"`
}

// psPorts handles Docker's string format and Podman's array format for the
// Ports field in `docker ps --format '{{json .}}'`.
type psPorts string

func (p *psPorts) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	if data[0] == '[' {
		var mappings []podmanPortMapping
		if err := json.Unmarshal(data, &mappings); err != nil {
			return err
		}
		var parts []string
		for _, m := range mappings {
			host := m.HostIP
			if host == "" {
				host = "0.0.0.0"
			}
			parts = append(parts, fmt.Sprintf("%s:%d->%d/%s", host, m.HostPort, m.ContainerPort, m.Proto))
		}
		*p = psPorts(strings.Join(parts, ", "))
		return nil
	}
	return json.Unmarshal(data, (*string)(p))
}

// psLabels handles Docker's comma-separated string format and Podman's JSON
// object format for the Labels field in `docker ps --format '{{json .}}'`.
type psLabels map[string]string

func (l *psLabels) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	*l = make(map[string]string)
	if data[0] == '{' {
		return json.Unmarshal(data, (*map[string]string)(l))
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	for kv := range strings.SplitSeq(s, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		(*l)[k] = v
	}
	return nil
}

// containerJSON is the raw Docker ps JSON structure.
type containerJSON struct {
	Names     psName   `json:"Names"`
	State     string   `json:"State"`
	CreatedAt string   `json:"CreatedAt"`
	Labels    psLabels `json:"Labels"`
	Ports     psPorts  `json:"Ports"`
}

// InspectInfo describes observed Docker/Podman runtime configuration for a container.
type InspectInfo struct {
	Runtime      string
	ID           string
	Name         string
	State        string
	ImageRef     string
	ImageID      string
	Platform     string
	OS           string
	Architecture string
	CPULimit     float64 // Explicit quota in CPU units; zero means unrestricted.
	CPUSet       []int   // Sorted configured logical CPU IDs; empty means inherited.
	Mounts       []Mount
	Caches       []CacheMount
}

func inspectInfoFromRuntime(info *containers.InspectInfo) *InspectInfo {
	mounts := make([]Mount, len(info.Mounts))
	for i, m := range info.Mounts {
		mounts[i] = Mount{HostPath: m.HostPath, ContainerPath: m.ContainerPath, ReadOnly: m.ReadOnly}
	}
	return &InspectInfo{
		Runtime:      info.Runtime,
		ID:           info.ID,
		Name:         info.Name,
		State:        info.State,
		ImageRef:     info.ImageRef,
		ImageID:      info.ImageID,
		Platform:     info.Platform,
		OS:           info.OS,
		Architecture: info.Architecture,
		CPULimit:     info.CPULimit,
		CPUSet:       slices.Clone(info.CPUSet),
		Mounts:       mounts,
		Caches:       cacheSpecFromLabel(info.Labels["md.cache_spec"]),
	}
}

// parseCreatedAt parses a container creation timestamp. Docker uses
// "2006-01-02 15:04:05 -0700 MST"; Podman uses ISO 8601 (RFC 3339).
func parseCreatedAt(s string) (time.Time, error) {
	for _, layout := range []string{
		"2006-01-02 15:04:05 -0700 MST",           // Docker
		time.RFC3339Nano,                          // Podman
		time.RFC3339,                              // Podman (no fractional seconds)
		"2006-01-02 15:04:05.999999999 -0700 MST", // Docker with nanoseconds
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse CreatedAt %q", s)
}

func cacheSpecFromLabel(label string) []CacheMount {
	if label == "" || label == "<no value>" {
		return nil
	}
	data, err := base64.StdEncoding.DecodeString(label)
	if err != nil {
		return nil
	}
	var labelMounts []cacheSpecLabelMount
	if err := json.Unmarshal(data, &labelMounts); err != nil {
		return nil
	}
	caches := make([]CacheMount, len(labelMounts))
	for i, m := range labelMounts {
		caches[i] = CacheMount(m)
	}
	return caches
}

// tailscaleStatus is the subset of `tailscale status --json` we care about.
type tailscaleStatus struct {
	// BackendState is the ipn.State name, such as "Starting", "Running" or
	// "NeedsLogin".
	BackendState string `json:"BackendState"`
	Self         struct {
		ID      string `json:"ID"`
		DNSName string `json:"DNSName"`
	} `json:"Self"`
}
