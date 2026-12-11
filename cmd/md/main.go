// Copyright 2025 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Package main implements the md CLI for isolated development containers and resource limits.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maruel/genai"
	"github.com/maruel/genai/providers"
	"github.com/maruel/roundtrippers"
	"golang.org/x/sync/errgroup"

	"github.com/caic-xyz/md"
	"github.com/caic-xyz/md/containers"
	"github.com/caic-xyz/md/git"
)

const defaultOOMScoreAdj = "200"

func main() {
	if err := mainImpl(); err != nil {
		ec, ok := errors.AsType[*exitCodeError](err)
		if ok {
			if ec.err != nil {
				fmt.Fprintf(os.Stderr, "md: %v\n", err)
			}
			os.Exit(ec.code)
		}
		fmt.Fprintf(os.Stderr, "md: %v\n", err)
		os.Exit(1)
	}
}

// addVerboseFlag registers -v/-verbose on fs and returns the bool pointer.
func addVerboseFlag(fs *flag.FlagSet) *bool {
	v := fs.Bool("verbose", false, "Enable debug logging")
	fs.BoolVar(v, "v", false, "Enable debug logging")
	return v
}

func mainImpl() (retErr error) {
	a := newApp(os.Stderr)
	slog.SetDefault(a.logger)
	defer func() {
		retErr = errors.Join(retErr, a.Close())
	}()
	// Pre-parse to support flags before the subcommand (e.g. "md -v start").
	pre := flag.NewFlagSet("md", flag.ContinueOnError)
	preVerbose := addVerboseFlag(pre)
	pre.Var(&a.runtimeOverride, "runtime", "Container runtime: docker or podman (default: auto-detect)")
	preControlMaster := pre.Bool("control-master", false, "Enable SSH ControlMaster connection multiplexing")
	// Ignore unknown subcommand flags, but preserve invalid global flag values.
	if err := pre.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			usage()
			return nil
		}
		return err
	}
	a.enableVerbose(*preVerbose)
	a.controlMasterEnabled = *preControlMaster && runtime.GOOS != "windows"
	remaining := pre.Args()

	if len(remaining) == 0 {
		usage()
		return errors.New("no command specified")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	cmd := remaining[0]
	args := remaining[1:]
	switch cmd {
	case "build-image":
		return a.cmdBuildImage(ctx, args)
	case "diff":
		return a.cmdDiff(ctx, args)
	case "fork":
		return a.cmdFork(ctx, args)
	case "list":
		return a.cmdList(ctx, args)
	case "prune":
		return a.cmdPrune(ctx, args)
	case "pull":
		return a.cmdPull(ctx, args)
	case "purge", "kill":
		return a.cmdPurge(ctx, args)
	case "push":
		return a.cmdPush(ctx, args)
	case "run":
		return a.cmdRun(ctx, args)
	case "ssh":
		return cmdSSH(args)
	case "start":
		return a.cmdStart(ctx, args)
	case "stop":
		return a.cmdStop(ctx, args)
	case "sudo-password":
		return a.cmdSudoPassword(ctx, args)
	case "version":
		return cmdVersion(args)
	case "vnc":
		return a.cmdVNC(ctx, args)
	case "help", "-h", "-help", "--help":
		usage()
		return nil
	default:
		usage()
		return fmt.Errorf("unknown command: %s", cmd)
	}
}

func usage() {
	_, _ = fmt.Fprint(os.Stderr, "md (my devenv): local development environment with git clone\n"+
		"\n"+
		"Global flags:\n"+
		"  -v, -verbose       Enable debug logging\n"+
		"  --runtime <name>   Container runtime: docker or podman (default: auto-detect)\n"+
		"\n"+
		"Commands:\n"+
		"  build-image   Build the base Docker image locally\n"+
		"  diff          Show container changes since the last push or pull (-full for the branch)\n"+
		"  fork          Snapshot container and create a new one on forked branches\n"+
		"  list          List running md containers\n"+
		"  prune         Remove unused md images and build cache from all available runtimes\n"+
		"  pull          Pull changes from container back to local branch, or an unmapped repository's branches\n"+
		"  purge         Stop and remove the container permanently\n"+
		"  push          Force-push current repo state into the running container\n"+
		"  run <cmd>     Start a temporary container, run a command, then clean up\n"+
		"  ssh           (see 'ssh md-<repo>-<branch>')\n"+
		"  start         Pull base image, rebuild if needed, start container, open shell\n"+
		"  stop          Stop the container (preserves filesystem for later revival)\n"+
		"  sudo-password Print the container's random sudo password\n"+
		"  version       Print version information\n"+
		"  vnc           Open VNC connection to the container\n")
}

// addContainerFlags registers -b/-branch and -repo on the given FlagSet.
// When image is true, image and platform flags are also registered.
func addContainerFlags(fs *flag.FlagSet, image bool) *containerFlags {
	cf := &containerFlags{}
	if image {
		cf.image = fs.String("image", "", "Full base Docker image; md build-image generates md-user-local (default: "+md.DefaultBaseImage+":latest)")
		cf.tag = fs.String("tag", "", "Tag for the default base image ("+md.DefaultBaseImage+":<tag>)")
		cf.platform = fs.String("platform", "", "Container platform: linux/amd64 or linux/arm64 (default: "+md.DefaultPlatform().String()+")")
		fs.Int64Var(&cf.gitObjectCopyMinBytes, "git-copy-min-bytes", 0, "Minimum Git object size in bytes for direct copy before push (0=default; -1=off; 1=always)")
	}
	cf.branch = fs.String("branch", "", "Branch to use (default: current branch)")
	fs.StringVar(cf.branch, "b", "", "Branch to use (default: current branch)")
	cf.repo = fs.String("repo", "", "Path to git repository (default: current directory)")
	fs.StringVar(cf.repo, "r", "", "Path to git repository (default: current directory)")
	return cf
}

type containerFlags struct {
	image                 *string
	tag                   *string
	platform              *string
	gitObjectCopyMinBytes int64
	tags                  *string
	branch                *string
	repo                  *string
}

func (cf *containerFlags) containerPlatform() (string, error) {
	if cf.platform == nil {
		return "", nil
	}
	platform := md.Platform(*cf.platform).Resolve()
	if err := platform.Validate(); err != nil {
		return "", err
	}
	return platform.String(), nil
}

// baseImage returns the resolved base image from --image and --tag flags.
// --image takes precedence; --tag expands to DefaultBaseImage+":<tag>".
// Returns empty string when neither is set (caller should use DefaultBaseImage).
func (cf *containerFlags) baseImage() (string, error) {
	hasImage := cf.image != nil && *cf.image != ""
	hasTag := cf.tag != nil && *cf.tag != ""
	if hasImage && hasTag {
		return "", errors.New("--image and --tag are mutually exclusive")
	}
	if hasImage {
		return *cf.image, nil
	}
	if hasTag {
		return md.DefaultBaseImage + ":" + *cf.tag, nil
	}
	return "", nil
}

type app struct {
	logger               *slog.Logger
	logLevel             *slog.LevelVar
	runtimeOverride      containers.RuntimeName
	controlMasterEnabled bool
	clients              []*md.Client
}

func newApp(stderr io.Writer) *app {
	level := new(slog.LevelVar)
	level.Set(slog.LevelWarn)
	return &app{
		logger:   slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level})),
		logLevel: level,
	}
}

func (a *app) Close() error {
	errs := make([]error, 0, len(a.clients))
	for _, c := range a.clients {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}

func (a *app) enableVerbose(verbose bool) {
	if verbose {
		a.logLevel.Set(slog.LevelDebug)
	}
}

func (a *app) newClient(ctx context.Context) (*md.Client, error) {
	runtimes, err := containers.Discover(ctx, a.logger, containers.DiscoverOptions{Name: a.runtimeOverride})
	if err != nil {
		return nil, err
	}
	return a.clientForRuntime(ctx, runtimes[0])
}

func (a *app) clientForRuntime(ctx context.Context, rt containers.Runtime) (*md.Client, error) {
	for _, c := range a.clients {
		if c.Runtime.Name() == rt.Name() {
			return c, nil
		}
	}
	c, err := md.New(ctx, a.logger, rt)
	if err != nil {
		return nil, err
	}
	c.ControlMaster = a.controlMasterEnabled
	c.GithubToken = os.Getenv("GITHUB_TOKEN")
	a.clients = append(a.clients, c)
	return c, nil
}

// findContainerAndRepo finds the container and repository index for the
// requested checkout and branch, defaulting to the current ones. Automatic
// mode searches all available runtimes. command identifies the subcommand
// for submodule handling and recovery guidance.
func (a *app) findContainerAndRepo(ctx context.Context, cf *containerFlags, command string) (*md.Container, int, error) {
	var err error
	var searchPath string
	if cf.repo != nil && *cf.repo != "" {
		searchPath = *cf.repo
	} else {
		searchPath, err = os.Getwd()
		if err != nil {
			return nil, 0, err
		}
	}
	g, err := git.RootDir(ctx, searchPath, a.logger)
	if err != nil {
		return nil, 0, fmt.Errorf("not in a git repository: %w", err)
	}
	branch := ""
	if cf.branch != nil {
		branch = *cf.branch
	}
	// If no branch was specified, use the current local branch as the default
	// disambiguator so that two containers on different branches of the same
	// repo are resolved automatically.
	if branch == "" {
		branch, _ = g.RunGit(ctx, "branch", "--show-current")
	}
	var superprojects []string
	if command == "diff" || command == "pull" || command == "push" {
		superprojects, err = g.Superprojects(ctx)
		if err != nil {
			return nil, 0, err
		}
	}
	runtimes, err := containers.Discover(ctx, a.logger, containers.DiscoverOptions{Name: a.runtimeOverride})
	if err != nil {
		return nil, 0, err
	}
	// Client setup can write the shared SSH keys and configuration.
	clients := make([]*md.Client, 0, len(runtimes))
	for _, rt := range runtimes {
		c, err := a.clientForRuntime(ctx, rt)
		if err != nil {
			return nil, 0, err
		}
		clients = append(clients, c)
	}
	lists := make([][]*md.Container, len(clients))
	listErrs := make([]error, len(clients))
	var wg sync.WaitGroup
	for i, c := range clients {
		wg.Go(func() {
			found, err := c.List(ctx)
			if err != nil {
				listErrs[i] = fmt.Errorf("listing %s containers: %w", c.Runtime.Name(), err)
				return
			}
			lists[i] = found
		})
	}
	wg.Wait()
	var cts []*md.Container
	for _, list := range lists {
		cts = append(cts, list...)
	}
	roots := append([]string{g.Root}, superprojects...)
	branches := map[string]string{g.Root: branch}
	for _, root := range superprojects {
		parent := &git.Checkout{Root: root, Logger: a.logger}
		branches[root], err = parent.RunGit(ctx, "branch", "--show-current")
		if err != nil {
			return nil, 0, err
		}
	}
	var matched []*md.Container
	var matchedIdx []int
	for _, ct := range cts {
		found := false
		for _, root := range roots {
			matchBranch := branches[root]
			for i := range ct.Repos {
				repo := &ct.Repos[i]
				if repo.GitRoot == root && len(repo.Branches) != 0 && (matchBranch == "" || slices.Contains(repo.Branches, matchBranch)) {
					matched = append(matched, ct)
					matchedIdx = append(matchedIdx, i)
					found = true
					break
				}
			}
			if found {
				break
			}
		}
	}
	switch len(matched) {
	case 0:
		if err := errors.Join(listErrs...); err != nil {
			return nil, 0, err
		}
		branchExists := false
		if branch != "" {
			branchExists, err = g.RefExists(ctx, "refs/heads/"+branch)
			if err != nil {
				return nil, 0, fmt.Errorf("checking local branch %q: %w", branch, err)
			}
		}
		return nil, 0, noMatchingContainerError{describeNoMatchingContainer(g.Root, branch, branchExists, command, cts)}
	case 1:
		ct := matched[0]
		// SSH configuration and Git remotes share a name across runtimes.
		for _, other := range cts {
			if other.Name == ct.Name && other.Runtime.Name() != ct.Runtime.Name() {
				return nil, 0, fmt.Errorf("container name %q is shared by %s and %s and has a shared SSH alias",
					ct.Name, ct.Runtime.Name(), other.Runtime.Name())
			}
		}
		return ct, matchedIdx[0], nil
	default:
		names := make([]string, len(matched))
		for i, ct := range matched {
			names[i] = ct.Runtime.Name() + ":" + ct.Name
		}
		if len(superprojects) != 0 {
			return nil, 0, fmt.Errorf("multiple containers match submodule %s: %s; "+
				"use --runtime or check out the desired mapped branch in its superproject", g.Root, strings.Join(names, ", "))
		}
		return nil, 0, fmt.Errorf("multiple containers match %s: %s; use --runtime or -branch to disambiguate", g.Root, strings.Join(names, ", "))
	}
}

// selectRepoTarget derives a submodule path within the selected mapping.
func selectRepoTarget(ctx context.Context, ct *md.Container, repoIdx int, cf *containerFlags) (md.RepoTarget, error) {
	root := ""
	if cf.repo != nil {
		root = *cf.repo
	}
	if root == "" {
		var err error
		root, err = os.Getwd()
		if err != nil {
			return md.RepoTarget{}, err
		}
	}
	g, err := git.RootDir(ctx, root, ct.Logger)
	if err != nil {
		return md.RepoTarget{}, err
	}
	target := md.RepoTarget{RepoIndex: repoIdx}
	mappedRoot := ct.Repos[repoIdx].GitRoot
	if g.Root == mappedRoot {
		return target, nil
	}
	rel, err := filepath.Rel(mappedRoot, g.Root)
	if err != nil {
		return md.RepoTarget{}, err
	}
	target.Submodule = filepath.ToSlash(rel)
	if cf.branch != nil {
		target.Branch = *cf.branch
	}
	return target, nil
}

func describeNoMatchingContainer(gitRoot, branch string, branchExists bool, command string, cts []*md.Container) error {
	mappedSet := map[string]struct{}{}
	for _, ct := range cts {
		for i := range ct.Repos {
			repo := &ct.Repos[i]
			if repo.GitRoot != gitRoot {
				continue
			}
			for _, mappedBranch := range repo.Branches {
				mappedSet[mappedBranch] = struct{}{}
			}
		}
	}
	prefix := fmt.Sprintf("no container found for repository %q", gitRoot)
	if branch != "" {
		prefix += fmt.Sprintf(" and branch %q", branch)
	}
	if len(mappedSet) == 0 {
		if branch == "" {
			return fmt.Errorf("%s; HEAD is detached, so switch to or specify an existing local branch before starting a container", prefix)
		}
		if !branchExists {
			return fmt.Errorf("%s; local branch %q does not exist; create it or choose an existing branch before starting a container", prefix, branch)
		}
		args := []string{"md", "start", "-repo=" + gitRoot, "-branch=" + branch}
		return fmt.Errorf("%s; start one with: %s", prefix, shellQuoteArgs(args))
	}
	mapped := slices.Sorted(maps.Keys(mappedSet))
	commands := make([]string, len(mapped))
	for i, mappedBranch := range mapped {
		commands[i] = shellQuoteArgs([]string{"md", command, "-repo=" + gitRoot, "-branch=" + mappedBranch})
	}
	return fmt.Errorf("%s; containers exist for other mapped branches; choose one with:\n  %s", prefix, strings.Join(commands, "\n  "))
}

// newContainer resolves a Container from flags. extraRepoSpecs holds
// additional "path[:branch1[,branch2,...]]" strings (e.g. from -extra-repo in cmdStart).
func (a *app) newContainer(ctx context.Context, cf *containerFlags, extraRepoSpecs, extraBranches []string) (*md.Container, error) {
	c, err := a.newClient(ctx)
	if err != nil {
		return nil, err
	}
	// Resolve primary repo.
	var repos []md.Repo
	var primaryPath string
	if cf.repo != nil && *cf.repo != "" {
		primaryPath = *cf.repo
	} else {
		primaryPath, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	g, gitErr := git.RootDir(ctx, primaryPath, c.Logger)
	if gitErr == nil {
		// Chdir so that relative paths in subsequent flag resolution (e.g.
		// -extra-repo) resolve from the git root. Safe because the CLI is serial.
		if err := os.Chdir(g.Root); err != nil {
			return nil, err
		}
		var primary string
		if cf.branch != nil && *cf.branch != "" {
			primary = *cf.branch
		} else {
			primary, err = g.CurrentBranch(ctx)
			if err != nil {
				return nil, fmt.Errorf("detached HEAD in %s: check out a named branch or use -b to specify one", g.Root)
			}
		}
		branches := append([]string{primary}, extraBranches...)
		repos = append(repos, md.Repo{GitRoot: g.Root, Branches: branches})
	} else if cf.repo != nil && *cf.repo != "" {
		// Explicit -repo that isn't a git root is an error.
		return nil, fmt.Errorf("repo %s: %w", primaryPath, gitErr)
	}
	// Not in a git repo and no explicit -repo: create a no-repo container.
	// Resolve extra repos.
	extra, err := resolveRepoSpecs(ctx, c.Logger, extraRepoSpecs)
	if err != nil {
		return nil, err
	}
	repos = append(repos, extra...)
	if cf.tags != nil && *cf.tags != "" {
		for i := range repos {
			repos[i].TagRegexp = *cf.tags
		}
	}
	return c.Container(repos...)
}

// resolveRepoSpecs resolves "path[:branch1[,branch2,...]]" specs into Repos.
// The first branch is the primary; extras are also available in the container.
func resolveRepoSpecs(ctx context.Context, logger *slog.Logger, specs []string) ([]md.Repo, error) {
	repos := make([]md.Repo, 0, len(specs))
	for _, spec := range specs {
		path, branches, _ := strings.Cut(spec, ":")
		g, err := git.RootDir(ctx, path, logger)
		if err != nil {
			return nil, fmt.Errorf("extra repo %s: %w", path, err)
		}
		branchList, err := splitBranches(branches)
		if err != nil {
			return nil, fmt.Errorf("extra repo %s: %w", path, err)
		}
		if len(branchList) == 0 {
			b, err := g.CurrentBranch(ctx)
			if err != nil {
				return nil, fmt.Errorf("extra repo %s: %w", path, err)
			}
			branchList = []string{b}
		}
		repos = append(repos, md.Repo{GitRoot: g.Root, Branches: branchList})
	}
	return repos, nil
}

// splitBranches splits a comma-separated list of branch names.
// It returns nil when s is empty.
func splitBranches(s string) ([]string, error) {
	if s == "" {
		return nil, nil
	}
	parts := strings.Split(s, ",")
	branches := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			return nil, errors.New("branch list contains an empty branch")
		}
		if part != strings.TrimSpace(part) {
			return nil, fmt.Errorf("branch %q has surrounding whitespace", part)
		}
		branches = append(branches, part)
	}
	return branches, nil
}

// ensureStartBranches creates missing mapped branches and configures untracked
// branches using each repository's cached default upstream. Existing branch tips
// and configured upstreams are preserved.
func ensureStartBranches(ctx context.Context, logger *slog.Logger, repos []md.Repo) error {
	for i := range repos {
		r := &repos[i]
		g := &git.Checkout{Root: r.GitRoot, Logger: logger}
		for _, branch := range r.Branches {
			exists, err := g.RefExists(ctx, "refs/heads/"+branch)
			if err != nil {
				return fmt.Errorf("repo %s: check branch %q: %w", r.GitRoot, branch, err)
			}
			if exists {
				configured := false
				for _, key := range []string{"remote", "merge"} {
					_, err := g.RunGit(ctx, "config", "--get", "branch."+branch+"."+key)
					if err == nil {
						configured = true
						break
					}
					if e, ok := errors.AsType[*exec.ExitError](err); !ok || e.ExitCode() != 1 {
						return fmt.Errorf("repo %s: read upstream for branch %q: %w", r.GitRoot, branch, err)
					}
				}
				if configured {
					continue
				}
			}
			if err := r.ResolveDefaults(ctx, logger); err != nil {
				return fmt.Errorf("repo %s: resolve upstream for branch %q: %w", r.GitRoot, branch, err)
			}
			upstream := "refs/remotes/" + r.DefaultRemote + "/" + r.DefaultBranch
			if exists {
				if _, err := g.RunGit(ctx, "branch", "--set-upstream-to="+upstream, branch); err != nil {
					return fmt.Errorf("repo %s: configure upstream for branch %q: %w", r.GitRoot, branch, err)
				}
				continue
			}
			if err := g.CreateBranch(ctx, branch, upstream, true); err != nil {
				return fmt.Errorf("repo %s: recreate branch %q: %w", r.GitRoot, branch, err)
			}
		}
	}
	return nil
}

// ensureGithubToken populates c.GithubToken from `gh auth token` if
// GITHUB_TOKEN was not set. Returns true if a token is available.
func ensureGithubToken(ctx context.Context, c *md.Client) bool {
	if c.GithubToken == "" {
		if _, err := exec.LookPath("gh"); err == nil {
			if out, err := exec.CommandContext(ctx, "gh", "auth", "token").Output(); err == nil {
				c.GithubToken = strings.TrimSpace(string(out))
			}
		}
	}
	return c.GithubToken != ""
}

// resolveGithubToken returns the GitHub token to inject into the container
// when github is true. Returns "" when false.
func resolveGithubToken(ctx context.Context, c *md.Client, github bool) (string, error) {
	if !github {
		return "", nil
	}
	if !ensureGithubToken(ctx, c) {
		return "", errors.New("--github requires a GitHub token; set GITHUB_TOKEN or authenticate with `gh auth login`")
	}
	return c.GithubToken, nil
}

func (a *app) cmdStart(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("start", flag.ExitOnError)
	verbose := addVerboseFlag(fs)
	display := fs.Bool("display", false, "Enable X11/VNC display")
	fs.BoolVar(display, "d", false, "Enable X11/VNC display")
	tailscale := fs.Bool("tailscale", false, "Enable Tailscale networking")
	tailscaleTags := &stringSlice{}
	fs.Var(tailscaleTags, "tailscale-tag", "Tailscale tag of the container's node (default: "+md.DefaultTailscaleTag+"); may be repeated")
	usb := fs.Bool("usb", false, "Pass through USB devices and attached serial adapters")
	sudoFlag := fs.Bool("sudo", false, "Enable root access via sudo (random per-container password)")
	cf := addContainerFlags(fs, true)
	cf.tags = fs.String("tags", ".*", "Regular expression selecting Git tags to map; use an empty expression to map none")
	extraRepos := &stringSlice{}
	fs.Var(extraRepos, "extra-repo", "Additional git repository path[:branch1[,branch2...]] to map; may be repeated")
	fs.Var(extraRepos, "e", "Additional git repository path[:branch1[,branch2...]] to map; may be repeated")
	extraBranches := &stringSlice{}
	fs.Var(extraBranches, "extra-branch", "Additional git branch to map in the container; may be repeated")
	noSSH := fs.Bool("no-ssh", false, "Don't SSH into the container after starting")
	quiet := fs.Bool("q", false, "Suppress informational messages")
	labels := &stringSlice{}
	fs.Var(labels, "label", "Set Docker container label (key=value); can be repeated")
	fs.Var(labels, "l", "Set Docker container label (key=value); can be repeated")
	cacheSpecs := &stringSlice{}
	fs.Var(cacheSpecs, "cache", "Add a cache: well-known name or host:container[:ro]; may be repeated")
	mountSpecs := &stringSlice{}
	fs.Var(mountSpecs, "mount", "Bind-mount host:container[:ro]; may be repeated")
	noCacheSpecs := &stringSlice{}
	fs.Var(noCacheSpecs, "no-cache", "Exclude a default well-known cache by name; may be repeated")
	noCaches := fs.Bool("no-caches", false, "Disable all default caches")
	github := fs.Bool("github", false, "Inject GitHub token into container")
	cpus := fs.Int("cpus", md.DefaultMaxCPUs, "Max CPU cores for the container (-1=runtime CPUs minus 2, 0=no limit)")
	var memory memoryLimit
	fs.Var(&memory, "memory", "Memory limit: bytes, size (4GiB), or integer runtime RAM percentage (0-100%); 0=no limit")
	dockerFlags := &shellSplitSlice{}
	fs.Var(dockerFlags, "docker-flag", "Extra flag passed verbatim to docker/podman run; may be repeated")
	fs.Usage = func() { printSubcommandUsage(ctx, fs) }
	if err := fs.Parse(args); err != nil {
		return err
	}
	a.enableVerbose(*verbose)
	if err := checkArgs(fs, 0); err != nil {
		return err
	}

	ct, err := a.newContainer(ctx, cf, extraRepos.values, extraBranches.values)
	if err != nil {
		return err
	}
	baseImage, err := cf.baseImage()
	if err != nil {
		return err
	}
	platform, err := cf.containerPlatform()
	if err != nil {
		return err
	}
	caches, err := a.resolveCaches(ctx, cacheSpecs.values, noCacheSpecs.values, *noCaches)
	if err != nil {
		return err
	}
	mounts, err := resolveMounts(mountSpecs.values)
	if err != nil {
		return err
	}
	harnessMounts, err := ct.AgentMounts(slices.Collect(maps.Values(md.HarnessMounts))...)
	if err != nil {
		return err
	}
	mounts = append(harnessMounts, mounts...)
	githubToken, err := resolveGithubToken(ctx, ct.Client, *github)
	if err != nil {
		return err
	}
	var extraEnv []string
	if githubToken != "" {
		extraEnv = append(extraEnv, "GITHUB_TOKEN="+githubToken)
	}
	tailscaleAPIKey, err := requireTailscaleAPIKey(*tailscale, tailscaleTags.values)
	if err != nil {
		return err
	}
	opts := md.StartOpts{
		BaseImage:             baseImage,
		Platform:              platform,
		GitObjectCopyMinBytes: cf.gitObjectCopyMinBytes,
		Display:               *display,
		USB:                   *usb,
		Sudo:                  *sudoFlag,
		TailscaleAPIKey:       tailscaleAPIKey,
		TailscaleTags:         tailscaleTags.values,
		Caches:                caches,
		Mounts:                mounts,
		Labels:                labels.values,
		Quiet:                 *quiet,
		ExtraEnv:              extraEnv,
		MaxCPUs:               *cpus,
		ExtraRunArgs:          dockerFlags.withDefaultOOMScoreAdj(),
	}
	switch ct.Status(ctx) {
	case "exited", "stopped":
		// Reload persisted repository metadata. Start flags configure new
		// containers; a revived container retains its original ref mappings.
		stored, err := ct.Get(ctx, ct.Name)
		if err != nil {
			return fmt.Errorf("loading stopped container %s: %w", ct.Name, err)
		}
		ct = stored
		if !*quiet {
			_, _ = fmt.Fprintf(os.Stdout, "- Reviving stopped container %s ...\n", ct.Name)
		}
		if err := ensureStartBranches(ctx, ct.Logger, ct.Repos); err != nil {
			return err
		}
		var reviveOpts md.ReviveOpts
		if ct.Tailscale {
			reviveOpts.TailscaleAPIKey = os.Getenv("TAILSCALE_API_KEY")
		}
		if err := ct.Revive(ctx, os.Stdout, os.Stderr, &reviveOpts); err != nil {
			return fmt.Errorf("reviving %s: %w", ct.Name, err)
		}
		if !*quiet {
			if err := printContainerSummary(ctx, ct, nil, "- Revived "+ct.Name); err != nil {
				return err
			}
		}
	case "running":
		return fmt.Errorf("container %s is already running. SSH in with: ssh %s", ct.Name, ct.Name)
	default:
		// Container does not exist, proceed with normal launch.
		opts.MaxMemory, err = memory.resolve(ctx, ct.Runtime)
		if err != nil {
			return err
		}
		if err := ensureStartBranches(ctx, ct.Logger, ct.Repos); err != nil {
			return err
		}
		if err := ct.Launch(ctx, os.Stdout, os.Stderr, &opts); err != nil {
			return err
		}
		result, err := ct.Connect(ctx, os.Stdout, os.Stderr, &opts)
		if err != nil {
			return err
		}
		if !*quiet {
			if err := printContainerSummary(ctx, ct, result, "- Created "+ct.Name); err != nil {
				return err
			}
		}
	}
	if !*noSSH {
		sshArgs := ct.SSHCommand(nil, "")
		ct.Logger.DebugContext(ctx, "ssh", "cmd", sshArgs)
		cmd := exec.CommandContext(ctx, sshArgs[0], sshArgs[1:]...) //nolint:gosec // args are from trusted SSH config
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}
	return nil
}

func printContainerSummary(ctx context.Context, ct *md.Container, r *md.StartResult, header string) error {
	fmt.Println(header)
	// Tailscale info only available after Connect (start, not fork).
	if r != nil {
		if r.TailscaleFQDN != "" {
			fmt.Printf("  >  Tailscale FQDN: %s\n", r.TailscaleFQDN)
		}
	}
	if len(ct.Repos) > 0 {
		for i := range ct.Repos {
			r := &ct.Repos[i]
			if len(r.Branches) > 1 {
				fmt.Printf("  > Repo %s on branch '%s' (+%s)\n", filepath.Base(r.ContainerPath), r.Branches[0], strings.Join(r.Branches[1:], ", "))
			} else {
				fmt.Printf("  > Repo %s on branch '%s'\n", filepath.Base(r.ContainerPath), r.Branches[0])
			}
		}
		fmt.Println("  > Host state is mapped to the branch upstream")
		fmt.Println("  > See changes (in container): git diff @{upstream}")
		fmt.Println("  > See changes (on host)     : md diff (not integrated), md diff -full (branch)")
	}
	fmt.Println("  > Stop container            : md stop")
	fmt.Println("  > Purge container           : md purge")
	fmt.Printf("  > SSH                       : ssh %s\n", ct.Name)
	if ct.VNCPort != 0 {
		fmt.Printf("  > VNC to localhost:%-5d or : md vnc\n", ct.VNCPort)
	}
	if ct.Sudo {
		if pw, err := ct.SudoPassword(ctx); err != nil {
			return err
		} else {
			// CodeQL [go/clear-text-logging] sudo password is printed to the terminal on user request by design
			// CodeQL [go/log-sensitive-data-in-log] sudo password is printed to the terminal on user request by design
			fmt.Printf("  > Sudo password             : %s\n", pw)
		}
	}
	return nil
}

func (a *app) cmdRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	verbose := addVerboseFlag(fs)
	cf := addContainerFlags(fs, true)
	cf.tags = fs.String("tags", "", "Regular expression selecting Git tags to map; use .* to include all tags")
	cacheSpecs := &stringSlice{}
	fs.Var(cacheSpecs, "cache", "Add a cache: well-known name or host:container[:ro]; may be repeated")
	mountSpecs := &stringSlice{}
	fs.Var(mountSpecs, "mount", "Bind-mount host:container[:ro]; may be repeated")
	noCacheSpecs := &stringSlice{}
	fs.Var(noCacheSpecs, "no-cache", "Exclude a default well-known cache by name; may be repeated")
	noCaches := fs.Bool("no-caches", false, "Disable all default caches")
	extraRepos := &stringSlice{}
	fs.Var(extraRepos, "extra-repo", "Additional git repository path[:branch1[,branch2...]] to map; may be repeated")
	fs.Var(extraRepos, "e", "Additional git repository path[:branch1[,branch2...]] to map; may be repeated")
	github := fs.Bool("github", false, "Inject GitHub token into container")
	envSpecs := &stringSlice{}
	fs.Var(envSpecs, "env", "Set environment in container: NAME copies host, NAME=value sets, NAME= unsets; may be repeated")
	applyPatch := fs.Bool("apply-patch", false, "Pull changes from the temporary container back to the host after the command")
	cpus := fs.Int("cpus", md.DefaultMaxCPUs, "Max CPU cores for the container (-1=runtime CPUs minus 2, 0=no limit)")
	var memory memoryLimit
	fs.Var(&memory, "memory", "Memory limit: bytes, size (4GiB), or integer runtime RAM percentage (0-100%); 0=no limit")
	dockerFlags := &shellSplitSlice{}
	fs.Var(dockerFlags, "docker-flag", "Extra flag passed verbatim to docker/podman run; may be repeated")
	fs.Usage = func() { printSubcommandUsage(ctx, fs) }
	if err := fs.Parse(args); err != nil {
		return err
	}
	a.enableVerbose(*verbose)
	extra := fs.Args()
	if len(extra) == 0 {
		return errors.New("no command specified")
	}
	ct, err := a.newContainer(ctx, cf, extraRepos.values, nil)
	if err != nil {
		return err
	}
	maxMemory, err := memory.resolve(ctx, ct.Runtime)
	if err != nil {
		return err
	}
	baseImage, err := cf.baseImage()
	if err != nil {
		return err
	}
	platform, err := cf.containerPlatform()
	if err != nil {
		return err
	}
	caches, err := a.resolveCaches(ctx, cacheSpecs.values, noCacheSpecs.values, *noCaches)
	if err != nil {
		return err
	}
	mounts, err := resolveMounts(mountSpecs.values)
	if err != nil {
		return err
	}
	harnessMounts, err := ct.AgentMounts(slices.Collect(maps.Values(md.HarnessMounts))...)
	if err != nil {
		return err
	}
	mounts = append(harnessMounts, mounts...)
	githubToken, err := resolveGithubToken(ctx, ct.Client, *github)
	if err != nil {
		return err
	}
	extraEnv, err := resolveEnvSpecs(envSpecs.values, os.LookupEnv)
	if err != nil {
		return err
	}
	if githubToken != "" {
		extraEnv = append(extraEnv, "GITHUB_TOKEN="+githubToken)
	}
	opts := md.StartOpts{
		BaseImage:             baseImage,
		Platform:              platform,
		GitObjectCopyMinBytes: cf.gitObjectCopyMinBytes,
		Caches:                caches,
		Mounts:                mounts,
		Quiet:                 true,
		ExtraEnv:              extraEnv,
		MaxCPUs:               *cpus,
		MaxMemory:             maxMemory,
		ExtraRunArgs:          dockerFlags.withDefaultOOMScoreAdj(),
	}
	exitCode, err := runTemporaryContainer(ctx, ct, os.Stdout, os.Stderr, extra, &opts, *applyPatch)
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return &exitCodeError{code: exitCode}
	}
	return nil
}

func runTemporaryContainer(ctx context.Context, c *md.Container, stdout, stderr io.Writer, command []string, opts *md.StartOpts, applyPatch bool) (int, error) {
	if len(command) == 0 {
		return 1, errors.New("no command specified")
	}
	if applyPatch && len(c.Repos) == 0 {
		return 1, errors.New("--apply-patch requires a git repository")
	}
	tmp, err := newRunContainer(c)
	if err != nil {
		return 1, err
	}
	if err := tmp.Launch(ctx, stdout, stderr, opts); err != nil {
		return 1, errors.Join(err, purgeTemporaryContainer(ctx, tmp))
	}
	if _, err := tmp.Connect(ctx, stdout, stderr, opts); err != nil {
		return 1, errors.Join(err, purgeTemporaryContainer(ctx, tmp))
	}

	exitCode, err := runTemporaryCommand(ctx, tmp, stdout, stderr, command)
	if applyPatch {
		for i := range tmp.Repos {
			if pullErr := tmp.Pull(ctx, stdout, stderr, md.RepoTarget{RepoIndex: i}, nil); pullErr != nil {
				err = errors.Join(err, fmt.Errorf("applying patch for %s: %w", tmp.Repos[i].ContainerPath, pullErr))
				if exitCode == 0 {
					exitCode = 1
				}
			}
		}
	}
	if cleanupErr := purgeTemporaryContainer(ctx, tmp); cleanupErr != nil {
		if exitCode != 0 {
			_, _ = fmt.Fprintf(stderr, "md: %v\n", cleanupErr)
			return exitCode, err
		}
		return 1, errors.Join(err, cleanupErr)
	}
	return exitCode, err
}

func newRunContainer(c *md.Container) (*md.Container, error) {
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return nil, fmt.Errorf("generate temporary container suffix: %w", err)
	}
	repos := slices.Clone(c.Repos)
	name := "md-run-" + hex.EncodeToString(suffix[:])
	if len(c.Repos) > 0 {
		repoName := runContainerNameComponent(filepath.Base(c.Repos[0].ContainerPath))
		name = "md-" + repoName + "-run-" + hex.EncodeToString(suffix[:])
	}
	return &md.Container{
		Client: c.Client,
		Logger: c.Logger.With(slog.String("cntr", name)),
		Repos:  repos,
		Name:   name,
	}, nil
}

func runTemporaryCommand(ctx context.Context, c *md.Container, stdout, stderr io.Writer, command []string) (int, error) {
	sshCommand := shellQuoteArgs(command)
	if len(c.Repos) > 0 {
		sshCommand = "cd " + shellQuote(c.Repos[0].ContainerPath) + " && " + sshCommand
	}
	sshArgs := c.SSHCommand(nil, sshCommand)
	c.Logger.DebugContext(ctx, "ssh", "cmd", sshArgs)
	cmd := exec.CommandContext(ctx, sshArgs[0], sshArgs[1:]...) //nolint:gosec // SSH target is an md container name and command is shell-quoted.
	cmd.Env = append(os.Environ(), "LANG=C")
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		exitErr, ok := errors.AsType[*exec.ExitError](err)
		if ok {
			return exitErr.ExitCode(), nil
		}
		return 1, fmt.Errorf("run command in temporary container %s: %w", c.Name, err)
	}
	return 0, nil
}

// requireTailscaleAPIKey returns TAILSCALE_API_KEY when Tailscale is
// requested, and checks the -tailscale-tag values.
func requireTailscaleAPIKey(requested bool, tags []string) (string, error) {
	if !requested {
		if len(tags) != 0 {
			return "", errors.New("-tailscale-tag requires Tailscale")
		}
		return "", nil
	}
	if err := md.ValidateTailscaleTags(tags); err != nil {
		return "", err
	}
	key := os.Getenv("TAILSCALE_API_KEY")
	if key == "" {
		return "", errors.New("-tailscale requires TAILSCALE_API_KEY, create an API access token at https://console.tailscale.com/admin/settings/keys")
	}
	return key, nil
}

func purgeTemporaryContainer(ctx context.Context, c *md.Container) error {
	if err := c.Purge(ctx, io.Discard, io.Discard); err != nil && err.Error() != c.Name+" not found" {
		return fmt.Errorf("cleanup temporary container %s: %w", c.Name, err)
	}
	return nil
}

func runContainerNameComponent(s string) string {
	var b strings.Builder
	lastSeparator := false
	for _, r := range s {
		if isASCIIAlnum(r) {
			b.WriteRune(r)
			lastSeparator = false
			continue
		}
		if r == '-' || r == '_' || r == '.' || r == '/' || r == '@' || r == '#' || r == ':' || r == '~' {
			if b.Len() != 0 && !lastSeparator {
				b.WriteByte('-')
				lastSeparator = true
			}
		}
	}
	name := strings.Trim(b.String(), "-_.")
	if name == "" {
		return "unnamed"
	}
	return name
}

func isASCIIAlnum(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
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

// tailscaleFeature renders a Tailscale node in the md list features column.
func tailscaleFeature(n md.TailscaleNode) string {
	if n.ID == "" {
		return "tailscale:" + n.FQDN
	}
	return "tailscale:" + n.FQDN + " (" + n.ID + ")"
}

// containerListEntry is the JSON representation of a container in `md list --json`.
type containerListEntry struct {
	Name        string            `json:"name"`
	State       string            `json:"state"`
	Uptime      string            `json:"uptime"`
	SSHPort     int32             `json:"ssh_port"`
	VNCPort     int32             `json:"vncPort,omitzero"`
	Display     bool              `json:"display,omitzero"`
	Tailscale   bool              `json:"tailscale,omitzero"`
	FQDN        string            `json:"fqdn,omitempty"`
	TailscaleID string            `json:"tailscale_id,omitempty"`
	Sudo        bool              `json:"sudo,omitzero"`
	USB         bool              `json:"usb,omitzero"`
	Repos       []md.Repo         `json:"repos,omitempty"`
	Stats       *containers.Stats `json:"stats,omitempty"`
}

func (a *app) cmdList(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	verbose := addVerboseFlag(fs)
	jsonOut := fs.Bool("json", false, "Output in JSON format")
	showStats := fs.Bool("stats", false, "Include resource usage stats (CPU, mem, net, disk) for running containers")
	if err := fs.Parse(args); err != nil {
		return err
	}
	a.enableVerbose(*verbose)
	if err := checkArgs(fs, 0); err != nil {
		return err
	}
	c, err := a.newClient(ctx)
	if err != nil {
		return err
	}
	cts, err := c.List(ctx)
	if err != nil {
		return err
	}

	// Batch-fetch stats for all containers in 2 docker calls.
	var allStats map[string]*containers.Stats
	if *showStats && len(cts) > 0 {
		names := make([]string, len(cts))
		for i, ct := range cts {
			names[i] = ct.Name
		}
		var statsErr error
		allStats, statsErr = c.Runtime.StatsBatch(ctx, names)
		if statsErr != nil {
			a.logger.WarnContext(ctx, "fetching container stats", "err", statsErr)
		}
	}

	if *jsonOut {
		entries := make([]containerListEntry, len(cts))
		for i, ct := range cts {
			entries[i] = containerListEntry{
				Name:      ct.Name,
				State:     ct.State,
				Uptime:    time.Since(ct.CreatedAt).Truncate(time.Second).String(),
				SSHPort:   ct.SSHPort,
				VNCPort:   ct.VNCPort,
				Display:   ct.Display,
				Tailscale: ct.Tailscale,
				Sudo:      ct.Sudo,
				USB:       ct.USB,
				Repos:     ct.Repos,
				Stats:     allStats[ct.Name],
			}
			if ct.Tailscale {
				n := ct.TailscaleNode(ctx)
				entries[i].FQDN = n.FQDN
				entries[i].TailscaleID = n.ID
			}
		}
		return json.MarshalEncode(jsontext.NewEncoder(os.Stdout, jsontext.WithIndent("  ")), entries)
	}
	if len(cts) == 0 {
		fmt.Println("No running md containers")
		return nil
	}
	// Phase 1: compute name, repo widths, and build non-tailscale features.
	type row struct {
		name     string
		repos    string
		features string
	}
	rows := make([]row, len(cts))
	tsNodes := make([]md.TailscaleNode, len(cts)) // populated in parallel for tailscale containers
	nameWidth := len("Container")
	repoWidth := len("Repos")
	for i, ct := range cts {
		rows[i].name = ct.Name
		nameWidth = max(nameWidth, len(rows[i].name))
		var parts []string
		for i := range ct.Repos {
			r := &ct.Repos[i]
			parts = append(parts, filepath.Base(r.ContainerPath)+":"+strings.Join(r.Branches, ","))
		}
		rows[i].repos = strings.Join(parts, ", ")
		repoWidth = max(repoWidth, len(rows[i].repos))
		var feats []string
		if ct.Display {
			feats = append(feats, "display")
		}
		if ct.Tailscale {
			feats = append(feats, "tailscale")
		}
		if ct.USB {
			feats = append(feats, "usb")
		}
		rows[i].features = strings.Join(feats, ",")
	}

	// Phase 2: query Tailscale nodes in parallel.
	var wg sync.WaitGroup
	for i, ct := range cts {
		if ct.Tailscale && ct.State == "running" {
			wg.Go(func() {
				tsNodes[i] = ct.TailscaleNode(ctx)
			})
		}
	}
	wg.Wait()

	// Phase 3: rebuild feature strings with Tailscale nodes and compute feature width.
	featWidth := len("Features")
	for i := range cts {
		if n := tsNodes[i]; n.FQDN != "" {
			rows[i].features = tailscaleFeature(n)
		}
		featWidth = max(featWidth, len(rows[i].features))
	}
	nameWidth += 3
	repoWidth += 3
	sepWidth := nameWidth + 1 + 10 + 1 + repoWidth + 1 + 12 + 2 + featWidth
	fmt.Printf("%-*s %-10s %-*s %12s  %-*s\n", nameWidth, "Container", "Status", repoWidth, "Repos", "Uptime", featWidth, "Features")
	fmt.Println(strings.Repeat("-", sepWidth))
	for i, ct := range cts {
		fmt.Printf("%-*s %-10s %-*s %12s  %-*s\n", nameWidth, rows[i].name, ct.State, repoWidth, rows[i].repos, time.Since(ct.CreatedAt).Truncate(time.Second), featWidth, rows[i].features)
		if s := allStats[ct.Name]; s != nil {
			if ct.State == "running" {
				fmt.Printf("  CPU: %.1f%%  Mem: %s/%s (%.1f%%)  PIDs: %d\n",
					s.CPUPerc,
					md.FormatBytes(int64(s.MemUsed)), md.FormatBytes(int64(s.MemLimit)), //nolint:gosec // MemLimit fits in int64 in practice
					s.MemPerc, s.PIDs)
				diskStr := "n/a"
				if s.DiskUsed >= 0 {
					diskStr = md.FormatBytes(s.DiskUsed)
				}
				fmt.Printf("  Net: rx=%s tx=%s  Block: r=%s w=%s  Disk: %s\n",
					md.FormatBytes(int64(s.NetRx)), md.FormatBytes(int64(s.NetTx)), //nolint:gosec // network counters fit in int64 in practice
					md.FormatBytes(int64(s.BlockRead)), md.FormatBytes(int64(s.BlockWrite)), //nolint:gosec // block counters fit in int64 in practice
					diskStr)
			} else if s.DiskUsed >= 0 {
				fmt.Printf("  Disk: %s\n", md.FormatBytes(s.DiskUsed))
			}
		}
	}
	return nil
}

func cmdSSH(args []string) error {
	if err := noArgs("ssh", args); err != nil {
		return err
	}
	return errors.New("use 'ssh md-<repo>-<branch>' directly")
}

func (a *app) cmdStop(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("stop", flag.ExitOnError)
	verbose := addVerboseFlag(fs)
	cf := addContainerFlags(fs, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	a.enableVerbose(*verbose)
	if err := checkArgs(fs, 1); err != nil {
		return err
	}
	if name := fs.Arg(0); name != "" {
		c, err := a.newClient(ctx)
		if err != nil {
			return err
		}
		ct, err := c.Get(ctx, name)
		if err != nil {
			return fmt.Errorf("no container named %s", name)
		}
		return ct.Stop(ctx)
	}
	ct, _, err := a.findContainerAndRepo(ctx, cf, "stop")
	if err != nil {
		return err
	}
	return ct.Stop(ctx)
}

func (a *app) cmdPurge(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("purge", flag.ExitOnError)
	verbose := addVerboseFlag(fs)
	cf := addContainerFlags(fs, false)
	var force bool
	fs.BoolVar(&force, "f", false, "Purge even when the container holds unmapped repositories")
	fs.BoolVar(&force, "force", false, "Alias for -f")
	if err := fs.Parse(args); err != nil {
		return err
	}
	a.enableVerbose(*verbose)
	if err := checkArgs(fs, 1); err != nil {
		return err
	}
	// A bare container name may be passed as a positional argument for
	// repo-less containers, which have no git root to search by.
	if name := fs.Arg(0); name != "" {
		c, err := a.newClient(ctx)
		if err != nil {
			return err
		}
		ct, err := c.Get(ctx, name)
		if err != nil {
			return fmt.Errorf("no container named %s", name)
		}
		return purge(ctx, ct, force)
	}
	ct, _, err := a.findContainerAndRepo(ctx, cf, "purge")
	if err != nil {
		return err
	}
	return purge(ctx, ct, force)
}

// purge purges ct unless it holds a repository cloned outside the mapped
// repositories and force is false. A stopped container, or one that cannot be
// scanned, is purged without the check.
func purge(ctx context.Context, ct *md.Container, force bool) error {
	if ct.State == "running" {
		repos, err := ct.UnmappedRepos(ctx)
		if err != nil {
			slog.WarnContext(ctx, "md", "msg", "cannot check for unmapped repositories, purging anyway", "err", err)
		} else if err := checkUnmappedRepos(os.Stderr, ct.Name, repos, force); err != nil {
			return err
		}
	}
	return ct.Purge(ctx, os.Stdout, os.Stderr)
}

// checkUnmappedRepos lists on w the unmapped repositories that purging the
// container named name deletes, each that Git can inspect with the md pull
// command that saves its work. It returns an error when there is one and
// force is false.
func checkUnmappedRepos(w io.Writer, name string, repos []md.UnmappedRepo, force bool) error {
	if len(repos) == 0 {
		return nil
	}
	_, _ = fmt.Fprintf(w, "Unmapped repositories in %s:\n", name)
	fetchable := false
	for i := range repos {
		u := &repos[i]
		_, _ = fmt.Fprintf(w, "- %s: %s\n", u.ContainerPath, describeUnmappedRepo(u))
		if u.Error == "" {
			fetchable = true
			_, _ = fmt.Fprintf(w, "  %s\n", shellQuoteArgs([]string{"md", "pull", "-unmapped", filepath.Base(u.ContainerPath), name}))
		}
	}
	if fetchable {
		_, _ = fmt.Fprintln(w, "To keep a repository's work, run its md pull in a host checkout of the same repository.")
	}
	if !force {
		return fmt.Errorf("refusing to purge %s: it holds unmapped repositories; pass -f to purge anyway", name)
	}
	return nil
}

// describeUnmappedRepo summarizes the checkout and the work at risk of u.
func describeUnmappedRepo(u *md.UnmappedRepo) string {
	if u.Error != "" {
		return "cannot inspect: " + u.Error
	}
	var parts []string
	if u.URL != "" {
		parts = append(parts, u.URL)
	}
	switch {
	case u.Branch == "":
		parts = append(parts, "detached HEAD")
	case u.Upstream == "":
		parts = append(parts, "branch "+u.Branch+", no upstream")
	default:
		parts = append(parts, "branch "+u.Branch+" tracking "+u.Upstream)
	}
	add := func(n int, what string) {
		if n != 0 {
			parts = append(parts, strconv.Itoa(n)+" "+what)
		}
	}
	add(u.Changed, "changed")
	add(u.Untracked, "untracked")
	add(u.Unpushed, "unpushed commits")
	add(u.Stashes, "stashes")
	return strings.Join(parts, ", ")
}

func (a *app) cmdPush(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("push", flag.ExitOnError)
	verbose := addVerboseFlag(fs)
	cf := addContainerFlags(fs, false)
	all := fs.Bool("all", false, "Operate on all repos, not just the current one")
	if err := fs.Parse(args); err != nil {
		return err
	}
	a.enableVerbose(*verbose)
	if err := checkArgs(fs, 0); err != nil {
		return err
	}
	ct, repoIdx, err := a.findContainerAndRepo(ctx, cf, "push")
	if err != nil {
		return err
	}
	var mu sync.Mutex
	printBackup := func(target md.RepoTarget, backup string) {
		if backup == "" {
			return
		}
		repoPath := ct.Repos[target.RepoIndex].ContainerPath
		if target.Submodule != "" {
			repoPath = target.Submodule
		}
		repoName := filepath.Base(repoPath)
		mu.Lock()
		fmt.Printf("- %s: previous state saved as git branch: %s\n", repoName, backup)
		mu.Unlock()
	}
	if !*all {
		target, err := selectRepoTarget(ctx, ct, repoIdx, cf)
		if err != nil {
			return err
		}
		backup, err := ct.Push(ctx, os.Stdout, os.Stderr, target)
		if err != nil {
			return err
		}
		printBackup(target, backup)
		return nil
	}
	eg, ctx2 := errgroup.WithContext(ctx)
	for i := range ct.Repos {
		eg.Go(func() error {
			target := md.RepoTarget{RepoIndex: i}
			backup, err := ct.Push(ctx2, os.Stdout, os.Stderr, target)
			if err != nil {
				return err
			}
			printBackup(target, backup)
			return nil
		})
	}
	return eg.Wait()
}

func (a *app) cmdPull(ctx context.Context, args []string) (retErr error) {
	contextTokens, err := commitMessageTokensFromEnv()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("pull", flag.ExitOnError)
	fs.Usage = func() {
		_, _ = fmt.Fprint(fs.Output(), "usage: md pull [flags] [container]\n\n"+
			"Without a container mapping the current repository, md pull looks for a\n"+
			"repository an agent cloned as ~/src/<name> in a running container,\n"+
			"where <name> is -unmapped or the current repository's directory name. It\n"+
			"commits its pending changes and fetches each branch as <container>/<branch>.\n\n")
		fs.PrintDefaults()
	}
	verbose := addVerboseFlag(fs)
	cf := addContainerFlags(fs, false)
	all := fs.Bool("all", false, "Operate on all repos, not just the current one")
	unmapped := fs.String("unmapped", "", "Pull the unmapped repository ~/src/<name> (default: the current repository's directory name)")
	noDescribe := fs.Bool("no-describe", false, "Skip AI-generated commit description; use a fixed commit message")
	fs.BoolVar(noDescribe, "n", false, "Alias for -no-describe")
	noVerify := fs.Bool("no-verify", false, "Skip pre-commit and commit-msg hooks when committing container changes")
	tokens := fs.Int("tokens", contextTokens, "Model context window in tokens (default: $GIT_DESC_TOKENS or 64000)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	a.enableVerbose(*verbose)
	if err := checkArgs(fs, 1); err != nil {
		return err
	}
	if *tokens < git.MinCommitMessageTokens {
		return fmt.Errorf("--tokens must be at least %d", git.MinCommitMessageTokens)
	}
	// An explicit container or -unmapped selects an unmapped repository;
	// otherwise one is looked up only when no container maps the checkout.
	var ct *md.Container
	repoIdx := 0
	var unmappedPath string
	if fs.Arg(0) == "" && *unmapped == "" {
		var mappedErr error
		if ct, repoIdx, mappedErr = a.findContainerAndRepo(ctx, cf, "pull"); mappedErr != nil {
			if !errors.As(mappedErr, new(noMatchingContainerError)) {
				return mappedErr
			}
			if ct, unmappedPath, err = a.findUnmappedRepo(ctx, cf, "", ""); err != nil {
				return errors.Join(mappedErr, err)
			}
			if ct == nil {
				return mappedErr
			}
		}
	} else {
		if *all {
			return errors.New("-all cannot be combined with a container name or -unmapped")
		}
		if ct, unmappedPath, err = a.findUnmappedRepo(ctx, cf, fs.Arg(0), *unmapped); err != nil {
			return err
		}
		if ct == nil {
			return fmt.Errorf("no running container holds an unmapped repository %s", unmappedPath)
		}
	}
	var p genai.Provider
	if !*noDescribe {
		apiKeyName := os.Getenv("ASK_API_KEY_NAME")
		apiKey := ""
		if apiKeyName != "" {
			apiKey = os.Getenv(apiKeyName)
			if apiKey == "" {
				err = fmt.Errorf("environment variable %s named by ASK_API_KEY_NAME is empty", apiKeyName)
			}
		}
		if err == nil {
			p, err = newProvider(ctx, a.logger, os.Getenv("ASK_PROVIDER"), os.Getenv("ASK_MODEL"), os.Getenv("ASK_REMOTE"), apiKey)
		}
		if err != nil {
			a.logger.WarnContext(ctx, "failed to initialize provider", "err", err)
		}
	}
	if p != nil {
		defer func() {
			if err := p.Close(); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("closing provider: %w", err))
			}
		}()
	}
	if unmappedPath != "" {
		return pullUnmapped(ctx, ct, unmappedPath, cf, &md.FetchOpts{Provider: p, ContextTokens: *tokens, Commit: true, NoVerify: *noVerify})
	}
	if !*all {
		target, err := selectRepoTarget(ctx, ct, repoIdx, cf)
		if err != nil {
			return err
		}
		return ct.Pull(ctx, os.Stdout, os.Stderr, target, &md.PullOpts{Provider: p, ContextTokens: *tokens, NoVerify: *noVerify})
	}
	eg, ctx2 := errgroup.WithContext(ctx)
	for i := range ct.Repos {
		eg.Go(func() error {
			return ct.Pull(ctx2, os.Stdout, os.Stderr, md.RepoTarget{RepoIndex: i}, &md.PullOpts{Provider: p, ContextTokens: *tokens, NoVerify: *noVerify})
		})
	}
	return eg.Wait()
}

// findUnmappedRepo returns the running container holding the unmapped
// repository whose directory is named dir, with its container path. dir
// defaults to the base name of the host checkout. name restricts the search
// to that container; otherwise every running container is scanned. It
// returns a nil container when none holds the repository.
func (a *app) findUnmappedRepo(ctx context.Context, cf *containerFlags, name, dir string) (*md.Container, string, error) {
	if dir == "" {
		root, err := hostCheckoutRoot(ctx, cf, a.logger)
		if err != nil {
			return nil, "", err
		}
		dir = filepath.Base(root)
	}
	var candidates []*md.Container
	if name != "" {
		c, err := a.newClient(ctx)
		if err != nil {
			return nil, "", err
		}
		ct, err := c.Get(ctx, name)
		if err != nil {
			return nil, "", fmt.Errorf("no container named %s", name)
		}
		if ct.State != "running" {
			return nil, "", fmt.Errorf("container %s is %s; start it first", name, ct.State)
		}
		candidates = append(candidates, ct)
	} else {
		runtimes, err := containers.Discover(ctx, a.logger, containers.DiscoverOptions{Name: a.runtimeOverride})
		if err != nil {
			return nil, "", err
		}
		for _, rt := range runtimes {
			c, err := a.clientForRuntime(ctx, rt)
			if err != nil {
				return nil, "", err
			}
			cts, err := c.List(ctx)
			if err != nil {
				return nil, "", fmt.Errorf("listing %s containers: %w", rt.Name(), err)
			}
			for _, ct := range cts {
				if ct.State == "running" {
					candidates = append(candidates, ct)
				}
			}
		}
	}
	paths := make([]string, len(candidates))
	var wg sync.WaitGroup
	for i, ct := range candidates {
		wg.Go(func() {
			repos, err := ct.UnmappedRepos(ctx)
			if err != nil {
				a.logger.WarnContext(ctx, "cannot scan for unmapped repositories", "container", ct.Name, "err", err)
				return
			}
			for j := range repos {
				if filepath.Base(repos[j].ContainerPath) == dir {
					paths[i] = repos[j].ContainerPath
				}
			}
		})
	}
	wg.Wait()
	var matched []*md.Container
	var containerPath string
	for i, ct := range candidates {
		if paths[i] != "" {
			matched = append(matched, ct)
			containerPath = paths[i]
		}
	}
	switch len(matched) {
	case 0:
		return nil, dir, nil
	case 1:
		return matched[0], containerPath, nil
	default:
		names := make([]string, len(matched))
		for i, ct := range matched {
			names[i] = ct.Name
		}
		return nil, "", fmt.Errorf("multiple containers hold an unmapped repository %s: %s; pass the container name", dir, strings.Join(names, ", "))
	}
}

// hostCheckoutRoot returns the root of the host checkout that -repo or the
// current directory names.
func hostCheckoutRoot(ctx context.Context, cf *containerFlags, logger *slog.Logger) (string, error) {
	dir := *cf.repo
	if dir == "" {
		var err error
		if dir, err = os.Getwd(); err != nil {
			return "", err
		}
	}
	g, err := git.RootDir(ctx, dir, logger)
	if err != nil {
		return "", fmt.Errorf("not in a git repository: %w", err)
	}
	return g.Root, nil
}

// pullUnmapped commits the pending changes of the unmapped repository at
// containerPath in ct, then fetches its branches into the host checkout as
// <container>/<branch>, and a detached HEAD as <container>/detached. It
// creates or fast-forwards these branches and never rewrites one. The refs
// that md.Container.FetchUnmapped wrote are removed afterwards.
func pullUnmapped(ctx context.Context, ct *md.Container, containerPath string, cf *containerFlags, opts *md.FetchOpts) (retErr error) {
	root, err := hostCheckoutRoot(ctx, cf, ct.Logger)
	if err != nil {
		return err
	}
	f, err := ct.FetchUnmapped(ctx, os.Stdout, os.Stderr, containerPath, root, opts)
	if errors.Is(err, md.ErrUnmappedShallow) {
		// The checkout's origin usually has the shallow clone's base commit.
		g := &git.Checkout{Root: root, Logger: ct.Logger}
		if _, fetchErr := g.RunGit(ctx, "fetch", "-q"); fetchErr == nil {
			f, err = ct.FetchUnmapped(ctx, os.Stdout, os.Stderr, containerPath, root, opts)
		}
	}
	if err != nil {
		// A rejected shallow fetch can leave branch refs behind.
		_ = ct.RemoveUnmappedRefs(ctx, containerPath, root)
		return err
	}
	defer func() {
		retErr = errors.Join(retErr, ct.RemoveUnmappedRefs(ctx, containerPath, root))
	}()
	return updateUnmappedBranches(ctx, os.Stdout, &git.Checkout{Root: root, Logger: ct.Logger}, ct.Name, &f)
}

// updateUnmappedBranches creates or fast-forwards the local branches
// <name>/<branch> in g from the refs of f, and <name>/detached when the
// container's HEAD is detached. Git refuses to rewrite a branch or to move a
// checked-out one. It lists the updated branches on w.
func updateUnmappedBranches(ctx context.Context, w io.Writer, g *git.Checkout, name string, f *md.UnmappedFetch) error {
	args := []string{"fetch", "--no-write-fetch-head", "--no-tags", "."}
	for _, b := range f.Branches {
		args = append(args, f.RefPrefix+"heads/"+b.BranchName+":refs/heads/"+name+"/"+b.BranchName)
	}
	if f.Branch == "" {
		args = append(args, f.RefPrefix+"HEAD:refs/heads/"+name+"/detached")
	}
	if _, err := g.RunGit(ctx, args...); err != nil {
		return fmt.Errorf("update local branches %s/*: %w", name, err)
	}
	for _, b := range f.Branches {
		_, _ = fmt.Fprintf(w, "%s/%s at %s\n", name, b.BranchName, b.CommitHash)
	}
	if f.Branch == "" {
		_, _ = fmt.Fprintf(w, "%s/detached at %s\n", name, f.HEAD)
	}
	return nil
}

func commitMessageTokensFromEnv() (int, error) {
	value := os.Getenv("GIT_DESC_TOKENS")
	if value == "" {
		return git.DefaultCommitMessageTokens, nil
	}
	tokens, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("GIT_DESC_TOKENS must be an integer: %w", err)
	}
	return tokens, nil
}

func (a *app) cmdDiff(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("diff", flag.ExitOnError)
	verbose := addVerboseFlag(fs)
	cf := addContainerFlags(fs, false)
	all := fs.Bool("all", false, "Operate on all repos, not just the current one")
	full := fs.Bool("full", false, "Diff the whole branch from its upstream merge base")
	// Separate md-own flags from git passthrough args.
	// Flags defined on fs go to mdArgs; everything else (e.g. --stat,
	// --name-only) is forwarded to git diff. "--" explicitly ends md flag
	// parsing; everything after goes to git.
	var mdArgs, gitArgs []string
	for i := 0; i < len(args); i++ {
		if a := args[i]; a != "--" && strings.HasPrefix(a, "-") {
			name := strings.TrimLeft(a, "-")
			// Handle -flag=value form.
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				name = name[:eq]
			}
			if f := fs.Lookup(name); f != nil {
				mdArgs = append(mdArgs, a)
				// Consume the next arg as value for non-bool flags without inline =.
				type isBool interface{ IsBoolFlag() bool }
				if _, isBoolFlag := f.Value.(isBool); !isBoolFlag && !strings.Contains(a, "=") {
					i++
					if i < len(args) {
						mdArgs = append(mdArgs, args[i])
					}
				}
				continue
			}
		}
		gitArgs = append(gitArgs, args[i:]...)
		break
	}
	if err := fs.Parse(mdArgs); err != nil {
		return err
	}
	a.enableVerbose(*verbose)
	exitOnDiff := slices.Contains(gitArgs, "--exit-code") || slices.Contains(gitArgs, "--quiet")
	ct, repoIdx, err := a.findContainerAndRepo(ctx, cf, "diff")
	if err != nil {
		return diffCommandError(err, exitOnDiff)
	}
	target := md.RepoTarget{RepoIndex: repoIdx}
	if !*all {
		target, err = selectRepoTarget(ctx, ct, repoIdx, cf)
		if err != nil {
			return diffCommandError(err, exitOnDiff)
		}
	}
	return diffContainerRepos(ctx, os.Stdout, os.Stderr, ct, target, *all, &md.DiffOpts{Args: gitArgs, Full: *full}, exitOnDiff)
}

func diffContainerRepos(ctx context.Context, stdout, stderr io.Writer, ct *md.Container, target md.RepoTarget, all bool, opts *md.DiffOpts, exitOnDiff bool) error {
	targets := []md.RepoTarget{target}
	if all {
		targets = make([]md.RepoTarget, len(ct.Repos))
		for i := range ct.Repos {
			targets[i].RepoIndex = i
		}
	}
	quiet := slices.Contains(opts.Args, "--quiet")
	differencesFound := false
	for _, target := range targets {
		if all && len(ct.Repos) > 1 && !quiet {
			_, _ = fmt.Fprintf(stdout, "=== %s ===\n", filepath.Base(ct.Repos[target.RepoIndex].GitRoot))
		}
		if err := ct.Diff(ctx, stdout, stderr, target, opts); errors.Is(err, md.ErrDiffFound) {
			differencesFound = true
		} else if err != nil {
			return diffCommandError(err, exitOnDiff)
		}
	}
	if differencesFound {
		return diffCommandError(md.ErrDiffFound, exitOnDiff)
	}
	return nil
}

func diffCommandError(err error, exitOnDiff bool) error {
	if errors.Is(err, md.ErrDiffFound) {
		return &exitCodeError{code: 1}
	}
	if exitOnDiff {
		return &exitCodeError{code: 2, err: err}
	}
	return err
}

// allocateForkBranch returns an unused "<primary>-<n>" branch name for the repo
// at gitRoot. It skips names already used by an existing container mapping the
// same repo and names that already exist as a local ref. This branch-naming
// policy lives in the CLI: md.Fork takes destination names verbatim and does not
// allocate them, symmetric with how the caller owns branch names for md launch.
func allocateForkBranch(ctx context.Context, gitRoot, primary string, existing []*md.Container) (string, error) {
	used := map[string]struct{}{}
	for _, ct := range existing {
		for i := range ct.Repos {
			r := &ct.Repos[i]
			if r.GitRoot != gitRoot {
				continue
			}
			for _, b := range r.Branches {
				used[b] = struct{}{}
			}
		}
	}
	g := &git.Checkout{Root: gitRoot}
	for n := 0; ; n++ {
		candidate := fmt.Sprintf("%s-%d", primary, n)
		if _, ok := used[candidate]; ok {
			continue
		}
		exists, err := g.RefExists(ctx, "refs/heads/"+candidate)
		if err != nil {
			return "", fmt.Errorf("checking fork branch %q: %w", candidate, err)
		}
		if !exists {
			return candidate, nil
		}
	}
}

func (a *app) cmdFork(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("fork", flag.ExitOnError)
	verbose := addVerboseFlag(fs)
	cf := addContainerFlags(fs, false)
	source := fs.String("source", "", "Name of the source container (default: auto-detect from repo)")
	fs.StringVar(source, "s", "", "Name of the source container (default: auto-detect from repo)")
	var display tristateBool
	fs.Var(&display, "display", "Set X11/VNC display on fork (default: inherit; use -display=false to disable)")
	var tailscale tristateBool
	fs.Var(&tailscale, "tailscale", "Set Tailscale networking on fork (default: inherit; use -tailscale=false to disable)")
	tailscaleTags := &stringSlice{}
	fs.Var(tailscaleTags, "tailscale-tag", "Tailscale tag of the fork's node (default: inherit); may be repeated")
	var usb tristateBool
	fs.Var(&usb, "usb", "Set USB passthrough on fork (default: inherit; use -usb=false to disable)")
	var sudoFlag tristateBool
	fs.Var(&sudoFlag, "sudo", "Set sudo access on fork (default: inherit; use -sudo=false to disable)")
	quiet := fs.Bool("q", false, "Suppress informational messages")
	noSSH := fs.Bool("no-ssh", false, "Don't SSH into the forked container after starting")
	github := fs.Bool("github", false, "Inject GitHub token into container")
	cpus := fs.Int("cpus", md.DefaultMaxCPUs, "Max CPU cores for the container (-1=runtime CPUs minus 2, 0=no limit)")
	var memory memoryLimit
	fs.Var(&memory, "memory", "Memory limit: bytes, size (4GiB), or integer runtime RAM percentage (0-100%); default: inherit source limit; 0=no limit")
	dockerFlags := &shellSplitSlice{}
	fs.Var(dockerFlags, "docker-flag", "Extra flag passed verbatim to docker/podman run; may be repeated")
	extraRepos := &stringSlice{}
	fs.Var(extraRepos, "extra-repo", "Additional git repository path[:branch1[,branch2...]] to map; may be repeated")
	fs.Var(extraRepos, "e", "Additional git repository path[:branch1[,branch2...]] to map; may be repeated")
	tags := fs.String("tags", "", "Regular expression selecting Git tags to map for extra repositories; source repositories inherit their selection; use .* to include all tags")
	labels := &stringSlice{}
	fs.Var(labels, "label", "Set Docker container label (key=value); can be repeated")
	fs.Var(labels, "l", "Set Docker container label (key=value); can be repeated")
	fs.Usage = func() { printSubcommandUsage(ctx, fs) }
	if err := fs.Parse(args); err != nil {
		return err
	}
	a.enableVerbose(*verbose)
	if err := checkArgs(fs, 0); err != nil {
		return err
	}

	// Find the source container: by name if -source is given, otherwise
	// auto-detect from the repo like push does.
	var sourceCt *md.Container
	if *source != "" {
		c, err := a.newClient(ctx)
		if err != nil {
			return err
		}
		sourceCt, err = c.Get(ctx, *source)
		if err != nil {
			return fmt.Errorf("container %q not found", *source)
		}
	} else {
		var err error
		sourceCt, _, err = a.findContainerAndRepo(ctx, cf, "fork")
		if err != nil {
			return err
		}
	}
	var maxMemory *uint64
	if memory.raw != "" {
		limit, err := memory.resolve(ctx, sourceCt.Runtime)
		if err != nil {
			return err
		}
		maxMemory = &limit
	}
	githubToken, err := resolveGithubToken(ctx, sourceCt.Client, *github)
	if err != nil {
		return err
	}
	var extraEnv []string
	if githubToken != "" {
		extraEnv = append(extraEnv, "GITHUB_TOKEN="+githubToken)
	}
	mounts, err := sourceCt.AgentMounts(slices.Collect(maps.Values(md.HarnessMounts))...)
	if err != nil {
		return err
	}
	resolved, err := resolveRepoSpecs(ctx, sourceCt.Logger, extraRepos.values)
	if err != nil {
		return err
	}
	if *tags != "" {
		for i := range resolved {
			resolved[i].TagRegexp = *tags
		}
	}
	// Build the full fork repo set (source repos plus extra repos), allocating a
	// unique destination primary branch for each. md.Fork consumes these verbatim.
	existing, err := sourceCt.List(ctx)
	if err != nil {
		return fmt.Errorf("listing containers for fork branch allocation: %w", err)
	}
	repos := append(slices.Clone(sourceCt.Repos), resolved...)
	forkRepos := make([]md.ForkRepo, 0, len(repos))
	for i := range repos {
		r := &repos[i]
		dest, err := allocateForkBranch(ctx, r.GitRoot, r.Branches[0], existing)
		if err != nil {
			return err
		}
		forkRepos = append(forkRepos, md.ForkRepo{
			GitRoot:        r.GitRoot,
			SourceBranches: r.Branches,
			ContainerPath:  r.ContainerPath,
			TagRegexp:      r.TagRegexp,
			DestPrimary:    dest,
		})
	}
	tailscaleAPIKey, err := requireTailscaleAPIKey(tailscale.resolveForkCapability(sourceCt.Tailscale), tailscaleTags.values)
	if err != nil {
		return err
	}
	if len(tailscaleTags.values) == 0 {
		tailscaleTags.values = sourceCt.TailscaleTags
	}
	opts := md.ForkOpts{
		Repos:           forkRepos,
		Display:         display.resolveForkCapability(sourceCt.Display),
		TailscaleAPIKey: tailscaleAPIKey,
		TailscaleTags:   tailscaleTags.values,
		USB:             usb.resolveForkCapability(sourceCt.USB),
		Sudo:            sudoFlag.resolveForkCapability(sourceCt.Sudo),
		Labels:          labels.values,
		Quiet:           *quiet,
		ExtraEnv:        extraEnv,
		Mounts:          mounts,
		MaxCPUs:         *cpus,
		MaxMemory:       maxMemory,
		ExtraRunArgs:    dockerFlags.withDefaultOOMScoreAdj(),
	}
	fork, err := sourceCt.Fork(ctx, os.Stdout, os.Stderr, &opts)
	if err != nil {
		return err
	}
	if !*quiet {
		if err := printContainerSummary(ctx, fork, nil, fmt.Sprintf("- Forked %s → %s", sourceCt.Name, fork.Name)); err != nil {
			return err
		}
	}
	if !*noSSH {
		sshArgs := fork.SSHCommand(nil, "")
		fork.Logger.DebugContext(ctx, "ssh", "cmd", sshArgs)
		cmd := exec.CommandContext(ctx, sshArgs[0], sshArgs[1:]...) //nolint:gosec // args are from trusted SSH config
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}
	return nil
}

func (a *app) cmdVNC(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("vnc", flag.ExitOnError)
	verbose := addVerboseFlag(fs)
	cf := addContainerFlags(fs, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	a.enableVerbose(*verbose)
	if err := checkArgs(fs, 1); err != nil {
		return err
	}
	var ct *md.Container
	if name := fs.Arg(0); name != "" {
		c, err := a.newClient(ctx)
		if err != nil {
			return err
		}
		ct, err = c.Get(ctx, name)
		if err != nil {
			return err
		}
	} else {
		var err error
		ct, _, err = a.findContainerAndRepo(ctx, cf, "vnc")
		if err != nil {
			return err
		}
	}
	vncPort, err := ct.Runtime.HostPort(ctx, ct.Name, "5901/tcp")
	if err != nil {
		return err
	}
	if vncPort == 0 {
		return fmt.Errorf("VNC port not found for %s. Did you start it with --display?\nTo enable display, run:\n  md purge\n  md start --display", ct.Name)
	}
	vncURL := fmt.Sprintf("vnc://127.0.0.1:%d", vncPort)
	fmt.Printf("VNC connection: %s\n", vncURL)

	switch runtime.GOOS {
	case "darwin":
		return exec.CommandContext(ctx, "open", vncURL).Run() //nolint:gosec // vncURL is constructed from trusted port
	case "linux":
		if err := exec.CommandContext(ctx, "xdg-open", vncURL).Run(); err == nil { //nolint:gosec // vncURL is constructed from trusted port
			return nil
		}
		if err := exec.CommandContext(ctx, "vncviewer", fmt.Sprintf("127.0.0.1:%d", vncPort)).Run(); err == nil { //nolint:gosec // vncPort is from trusted container
			return nil
		}
		fmt.Println("\nNo VNC client found. Connect manually:")
		fmt.Println("  Address: 127.0.0.1")
		fmt.Printf("  Port: %d\n", vncPort)
		fmt.Println("\nInstall a VNC client:")
		fmt.Println("  Ubuntu/Debian: sudo apt install tigervnc-viewer")
		fmt.Println("  Fedora/RHEL: sudo dnf install tigervnc")
		fmt.Println("  Or use any remote desktop client (Remmina, RealVNC, TigerVNC, etc.)")
		return nil
	case "windows":
		if err := exec.CommandContext(ctx, "cmd", "/c", "start", "", vncURL).Run(); err == nil { //nolint:gosec // vncURL is constructed from trusted port
			return nil
		}
		fmt.Println("\nCannot launch VNC client automatically. Connect manually:")
		fmt.Println("  Address: 127.0.0.1")
		fmt.Printf("  Port: %d\n", vncPort)
		fmt.Println("\nYou can use:")
		fmt.Println("  - TigerVNC: https://tigervnc.org/")
		fmt.Println("  - RealVNC: https://www.realvnc.com/")
		return nil
	default:
		return fmt.Errorf("unsupported platform: %s", runtime.GOOS)
	}
}

func (a *app) cmdSudoPassword(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("sudo-password", flag.ExitOnError)
	verbose := addVerboseFlag(fs)
	cf := addContainerFlags(fs, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	a.enableVerbose(*verbose)
	if err := checkArgs(fs, 1); err != nil {
		return err
	}
	// Accept a container name as positional arg, otherwise auto-detect.
	var ct *md.Container
	if name := fs.Arg(0); name != "" {
		c, err := a.newClient(ctx)
		if err != nil {
			return err
		}
		ct, err = c.Get(ctx, name)
		if err != nil {
			return err
		}
	} else {
		var err error
		ct, _, err = a.findContainerAndRepo(ctx, cf, "sudo-password")
		if err != nil {
			return err
		}
	}
	password, err := ct.SudoPassword(ctx)
	if err != nil {
		return fmt.Errorf("retrieving sudo password from %s: %w", ct.Name, err)
	}
	if password == "" {
		return fmt.Errorf("no sudo password found for %s", ct.Name)
	}
	// CodeQL [go/clear-text-logging] sudo password is printed to the terminal on user request by design
	// CodeQL [go/log-sensitive-data-in-log] sudo password is printed to the terminal on user request by design
	fmt.Println(password)
	return nil
}

func (a *app) cmdBuildImage(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("build-image", flag.ExitOnError)
	verbose := addVerboseFlag(fs)
	platformFlag := fs.String("platform", "", "Image platform: linux/amd64 or linux/arm64 (default: "+md.DefaultPlatform().String()+")")
	if err := fs.Parse(args); err != nil {
		return err
	}
	a.enableVerbose(*verbose)
	if err := checkArgs(fs, 0); err != nil {
		return err
	}
	c, err := a.newClient(ctx)
	if err != nil {
		return err
	}
	ensureGithubToken(ctx, c)
	return c.BuildImage(ctx, os.Stdout, os.Stderr, md.Platform(*platformFlag))
}

func (a *app) cmdPrune(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("prune", flag.ExitOnError)
	verbose := addVerboseFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	a.enableVerbose(*verbose)
	if err := checkArgs(fs, 0); err != nil {
		return err
	}
	runtimes, err := containers.Discover(ctx, a.logger, containers.DiscoverOptions{Name: a.runtimeOverride})
	if err != nil {
		return err
	}
	var errs []error
	for _, rt := range runtimes {
		client, err := a.clientForRuntime(ctx, rt)
		if err != nil {
			errs = append(errs, fmt.Errorf("pruning %s: %w", rt.Name(), err))
			continue
		}
		names, err := client.PruneImages(ctx, os.Stdout, os.Stderr)
		if err != nil {
			errs = append(errs, fmt.Errorf("pruning %s: %w", rt.Name(), err))
			continue
		}
		for _, name := range names {
			fmt.Printf("Removed %s image %s\n", rt.Name(), name)
		}
	}
	return errors.Join(errs...)
}

// wellKnownCacheList returns a sorted comma-separated list of well-known cache
// names for use in error messages.
func (a *app) wellKnownCacheList(ctx context.Context) string {
	wellKnown, _ := md.WellKnownCaches(ctx)
	names := slices.Sorted(maps.Keys(wellKnown))
	return strings.Join(names, ", ")
}

// resolveCaches builds the list of CacheMounts to bake into the image.
//
// By default all well-known caches are included (sorted by name).
// excluded names remove specific well-known caches from that default set.
// noAll disables all defaults; only caches from customSpecs are included.
// customSpecs accepts well-known names (to re-add an excluded cache when used
// with noAll) or "host:container[:ro]" custom paths.
func (a *app) resolveCaches(ctx context.Context, customSpecs, excluded []string, noAll bool) ([]md.CacheMount, error) {
	result := make([]md.CacheMount, 0)
	wellKnown, err := md.WellKnownCaches(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		// A host probe problem does not abort the launch; the degraded
		// entry keeps its default path.
		a.logger.Warn("cache detection degraded", "err", err)
	}

	if !noAll {
		// Validate excluded names before building the result.
		for _, n := range excluded {
			if _, ok := wellKnown[n]; !ok {
				return nil, fmt.Errorf("unknown --no-cache name %q; valid names: %s", n, a.wellKnownCacheList(ctx))
			}
		}
		excl := make(map[string]struct{}, len(excluded))
		for _, n := range excluded {
			excl[n] = struct{}{}
		}
		names := make([]string, 0, len(wellKnown))
		for k := range wellKnown {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			if _, excluded := excl[name]; !excluded {
				result = append(result, wellKnown[name]...)
			}
		}
	}

	// Track mount names already present to avoid duplicates from --cache.
	seen := make(map[string]struct{}, len(result))
	for _, m := range result {
		seen[m.Name] = struct{}{}
	}

	// Process --cache specs: well-known names or custom host:container[:ro].
	for _, spec := range customSpecs {
		if mounts, ok := wellKnown[spec]; ok {
			for _, m := range mounts {
				if _, ok := seen[m.Name]; !ok {
					result = append(result, m)
					seen[m.Name] = struct{}{}
				}
			}
			continue
		}
		// Custom spec: host:container or host:container:ro.
		parts := strings.SplitN(spec, ":", 3)
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			return nil, fmt.Errorf("invalid --cache %q: use a well-known name (%s) or host:container[:ro]",
				spec, a.wellKnownCacheList(ctx))
		}
		containerPath, err := md.ResolveMountTarget(parts[0], parts[1])
		if err != nil {
			return nil, fmt.Errorf("invalid --cache %q: %w", spec, err)
		}
		cm := md.CacheMount{
			Name:          customCacheName(parts[0]),
			HostPath:      parts[0],
			ContainerPath: md.ResolveContainerPath(containerPath),
		}
		if len(parts) == 3 {
			if parts[2] != "ro" {
				return nil, fmt.Errorf("invalid --cache %q: only ':ro' modifier is supported", spec)
			}
			cm.ReadOnly = true
		}
		result = append(result, cm)
	}
	return result, nil
}

func cmdVersion(args []string) error {
	fs := flag.NewFlagSet("version", flag.ExitOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("version: unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		_, err := fmt.Println("md (unknown version; no build info)")
		return err
	}
	settings := make(map[string]string, len(info.Settings))
	for _, s := range info.Settings {
		settings[s.Key] = s.Value
	}
	version := info.Main.Version
	if version == "" || version == "(devel)" {
		// No module version stamped; build from VCS info.
		rev := settings["vcs.revision"]
		if rev == "" {
			_, err := fmt.Println("md (unknown version; no VCS info)")
			return err
		}
		if len(rev) > 12 {
			rev = rev[:12]
		}
		version = rev
		if settings["vcs.modified"] == "true" {
			version += "-dirty"
		}
		if t := settings["vcs.time"]; t != "" {
			version += " " + t
		}
	}
	_, err := fmt.Printf("md %s\n", version)
	return err
}

// noMatchingContainerError reports that no container maps the checkout.
type noMatchingContainerError struct{ error }

func (e noMatchingContainerError) Unwrap() error { return e.error }

func noArgs(cmd string, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("%s: unexpected arguments: %s", cmd, strings.Join(args, " "))
	}
	return nil
}

func checkArgs(fs *flag.FlagSet, maxArgs int) error {
	if fs.NArg() > maxArgs {
		return fmt.Errorf("%s: unexpected arguments: %s", fs.Name(), strings.Join(fs.Args()[maxArgs:], " "))
	}
	return nil
}

// exitCodeError is returned when a subcommand needs to exit with a specific
// non-zero code. When err is nil, main exits without printing a diagnostic.
type exitCodeError struct {
	code int
	err  error
}

func (e *exitCodeError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("exit code %d", e.code)
}

func (e *exitCodeError) Unwrap() error {
	return e.err
}

// printSubcommandUsage prints flag defaults, harness and cache reference tables,
// and KVM setup help for commands that launch containers.
func printSubcommandUsage(ctx context.Context, fs *flag.FlagSet) {
	w := fs.Output()
	_, _ = fmt.Fprintf(w, "Usage of %s:\n", fs.Name())
	fs.PrintDefaults()
	_, _ = fmt.Fprintln(w, "")
	_, _ = fmt.Fprintln(w, "Harnesses:")
	harnesses := slices.Sorted(maps.Keys(md.HarnessMounts))
	for _, h := range harnesses {
		ap := md.HarnessMounts[h]
		_, _ = fmt.Fprintf(w, "  %-12s %s\n", h, ap.Description)
	}
	_, _ = fmt.Fprintln(w, "")
	_, _ = fmt.Fprintln(w, "Well-known caches (for --cache / --no-cache):")
	// Probe failures only cost the detected paths, which usage does not print.
	wellKnown, _ := md.WellKnownCaches(ctx)
	names := slices.Sorted(maps.Keys(wellKnown))
	for _, name := range names {
		desc := wellKnown[name][0].Description
		_, _ = fmt.Fprintf(w, "  %-12s %s\n", name, desc)
	}
	_, _ = fmt.Fprintln(w, `
KVM with rootless Podman
  If setfacl is missing on Debian or Ubuntu, run sudo apt install acl first.
  Run the ACL command from the host account that runs md.
    sudo setfacl -m "u:$(id -u):rw" /dev/kvm
  Device recreation and systemd's uaccess policy can remove this ACL.`)
}

// resolveMounts builds the list of runtime bind mounts.
//
// specs accepts "host:container[:ro]" paths.
func resolveMounts(specs []string) ([]md.Mount, error) {
	result := make([]md.Mount, 0, len(specs))
	for _, spec := range specs {
		parts := strings.SplitN(spec, ":", 3)
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			return nil, fmt.Errorf("invalid --mount %q: use host:container[:ro]", spec)
		}
		containerPath, err := md.ResolveMountTarget(parts[0], parts[1])
		if err != nil {
			return nil, fmt.Errorf("invalid --mount %q: %w", spec, err)
		}
		m := md.Mount{
			HostPath:      parts[0],
			ContainerPath: md.ResolveContainerPath(containerPath),
		}
		if len(parts) == 3 {
			if parts[2] != "ro" {
				return nil, fmt.Errorf("invalid --mount %q: only ':ro' modifier is supported", spec)
			}
			m.ReadOnly = true
		}
		result = append(result, m)
	}
	return result, nil
}

func resolveEnvSpecs(specs []string, lookup func(string) (string, bool)) ([]string, error) {
	result := make([]string, 0, len(specs))
	for _, spec := range specs {
		name, value, hasValue := strings.Cut(spec, "=")
		if !validEnvName(name) {
			return nil, fmt.Errorf("invalid --env %q: environment variable names must match [A-Za-z_][A-Za-z0-9_]*", spec)
		}
		if hasValue {
			result = append(result, name+"="+value)
			continue
		}
		value, ok := lookup(name)
		if !ok {
			return nil, fmt.Errorf("--env %s: host environment variable is not set", name)
		}
		result = append(result, name+"="+value)
	}
	return result, nil
}

func validEnvName(name string) bool {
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

func customCacheName(hostPath string) string {
	if hostPath == "~" || hostPath == "~/" || hostPath == `~\` {
		return "home"
	}
	base := strings.ToLower(filepath.Base(hostPath))
	var b strings.Builder
	lastHyphen := false
	for _, r := range base {
		valid := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if valid {
			b.WriteRune(r)
			lastHyphen = false
			continue
		}
		if !lastHyphen {
			b.WriteByte('-')
			lastHyphen = true
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		return "cache"
	}
	return name
}

// tristateBool implements an optional bool flag.
//
// The zero value is unset. `-flag` sets true, `-flag=false` sets false.
type tristateBool struct {
	set   bool
	value bool
}

func (b *tristateBool) String() string {
	if b == nil || !b.set {
		return "unset"
	}
	return strconv.FormatBool(b.value)
}

func (b *tristateBool) Set(v string) error {
	value, err := strconv.ParseBool(v)
	if err != nil {
		return err
	}
	b.set = true
	b.value = value
	return nil
}

func (*tristateBool) IsBoolFlag() bool { return true }

func (b *tristateBool) resolveForkCapability(source bool) bool {
	if b != nil && b.set {
		return b.value
	}
	return source
}

// stringSlice implements flag.Value for repeatable string flags.
type stringSlice struct {
	values []string
}

func (s *stringSlice) String() string {
	return strings.Join(s.values, ", ")
}

func (s *stringSlice) Set(v string) error {
	s.values = append(s.values, v)
	return nil
}

// shellSplitSlice implements flag.Value for repeatable flags whose values are
// shell-split into individual arguments. e.g. --docker-flag="--memory 4g"
// produces ["--memory", "4g"].
type shellSplitSlice struct {
	values []string
}

func (s *shellSplitSlice) String() string {
	return strings.Join(s.values, ", ")
}

func (s *shellSplitSlice) Set(v string) error {
	args, err := shellSplit(v)
	if err != nil {
		return err
	}
	s.values = append(s.values, args...)
	return nil
}

func (s *shellSplitSlice) withDefaultOOMScoreAdj() []string {
	for _, arg := range s.values {
		if arg == "--oom-score-adj" || strings.HasPrefix(arg, "--oom-score-adj=") {
			return s.values
		}
	}
	return append([]string{"--oom-score-adj", defaultOOMScoreAdj}, s.values...)
}

// shellSplit splits a string into words following shell quoting rules
// (single quotes, double quotes, backslash escapes).
func shellSplit(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inWord := false
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s):
			cur.WriteByte(s[i+1])
			inWord = true
			i += 2
		case c == '\'':
			i++
			for i < len(s) && s[i] != '\'' {
				cur.WriteByte(s[i])
				i++
			}
			if i >= len(s) {
				return nil, fmt.Errorf("unterminated single quote in %q", s)
			}
			inWord = true
			i++
		case c == '"':
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) {
					cur.WriteByte(s[i+1])
					i += 2
				} else {
					cur.WriteByte(s[i])
					i++
				}
			}
			if i >= len(s) {
				return nil, fmt.Errorf("unterminated double quote in %q", s)
			}
			inWord = true
			i++
		case c == ' ' || c == '\t':
			if inWord {
				args = append(args, cur.String())
				cur.Reset()
				inWord = false
			}
			i++
		default:
			cur.WriteByte(c)
			inWord = true
			i++
		}
	}
	if inWord {
		args = append(args, cur.String())
	}
	return args, nil
}

// newClosedOnError calls cfg.Factory. A factory can return a client along with
// an error; newClosedOnError closes that client and returns nil.
func newClosedOnError(ctx context.Context, cfg providers.Config, opts ...genai.ProviderOption) (genai.Provider, error) {
	p, err := cfg.Factory(ctx, opts...)
	if err != nil {
		if p != nil {
			err = errors.Join(err, p.Close())
		}
		return nil, err
	}
	return p, nil
}

func newProvider(ctx context.Context, logger *slog.Logger, provider, model, remote, apiKey string) (genai.Provider, error) {
	m := genai.ProviderOptionModel(model)
	if m == "" {
		m = genai.ModelCheap
	}
	if provider != "" {
		cfg, ok := providers.All[provider]
		if !ok {
			return nil, fmt.Errorf("unknown provider %q", provider)
		}
		opts := []genai.ProviderOption{m}
		if provider == "openaicompatible" {
			if remote != "" {
				opts = append(opts, genai.ProviderOptionRemote(remote))
			}
			if apiKey != "" {
				opts = append(opts, genai.ProviderOptionTransportWrapper(func(h http.RoundTripper) http.RoundTripper {
					return &roundtrippers.Header{
						Header:    http.Header{"Authorization": {"Bearer " + apiKey}},
						Transport: h,
					}
				}))
			}
		}
		return newClosedOnError(ctx, cfg, opts...)
	}
	// Auto-discover: prefer CLI-based providers, then alphabetically.
	provs := providers.Available(ctx)
	if len(provs) == 0 {
		return nil, errors.New("no providers available")
	}
	order := append([]string{"pi", "codex", "opencode", "claudecode"}, slices.Sorted(maps.Keys(provs))...)
	for _, name := range order {
		cfg, ok := provs[name]
		if !ok {
			continue
		}
		c, err := newClosedOnError(ctx, cfg, m)
		if err != nil {
			logger.DebugContext(ctx, "provider skipped", "provider", name, "err", err)
			continue
		}
		return c, nil
	}
	return nil, errors.New("no providers could be loaded")
}
