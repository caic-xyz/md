// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Package containers wraps Docker and Podman command-line runtimes.
package containers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// EnvWithOverrides applies NAME=value overrides to base.
func EnvWithOverrides(base, overrides []string) []string {
	env := slices.Clone(base)
	index := make(map[string]int, len(env))
	for i, kv := range env {
		name, _, ok := strings.Cut(kv, "=")
		if ok {
			index[name] = i
		}
	}
	for _, kv := range overrides {
		name, _, ok := strings.Cut(kv, "=")
		if !ok {
			env = append(env, kv)
			continue
		}
		if i, ok := index[name]; ok {
			env[i] = kv
			continue
		}
		index[name] = len(env)
		env = append(env, kv)
	}
	return env
}

// RedactCommandArgsForLog returns args with sensitive values redacted.
func RedactCommandArgsForLog(args []string) []string {
	redacted := make([]string, len(args))
	redactNext := false
	redactAssignmentNext := false
	for i, arg := range args {
		if redactNext {
			redacted[i] = redactedLogValue
			redactNext = false
			continue
		}
		if redactAssignmentNext {
			redacted[i] = redactAssignmentForLog(arg)
			redactAssignmentNext = false
			continue
		}
		if optionTakesAssignment(arg) {
			redacted[i] = arg
			redactAssignmentNext = true
			continue
		}
		if flag, value, ok := strings.Cut(arg, "="); ok {
			switch {
			case optionTakesAssignment(flag):
				redacted[i] = flag + "=" + redactAssignmentForLog(value)
			case sensitiveOptionName(flag):
				redacted[i] = flag + "=" + redactedLogValue
			default:
				redacted[i] = redactAssignmentForLog(arg)
			}
			continue
		}
		if sensitiveOptionName(arg) {
			redacted[i] = arg
			redactNext = true
			continue
		}
		redacted[i] = redactAssignmentForLog(arg)
	}
	return redacted
}

func redactCommandOutput(args []string, output string) string {
	for i, redacted := range RedactCommandArgsForLog(args) {
		original := args[i]
		if original == redacted {
			continue
		}
		if prefix, suffix, ok := strings.Cut(redacted, redactedLogValue); ok {
			if strings.HasPrefix(original, prefix) && strings.HasSuffix(original, suffix) {
				secret := original[len(prefix) : len(original)-len(suffix)]
				if secret != "" {
					output = strings.ReplaceAll(output, secret, redactedLogValue)
				}
			}
		}
		output = strings.ReplaceAll(output, original, redacted)
	}
	return output
}

// RuntimeName selects a runtime for Discover.
type RuntimeName string

// String implements flag.Value.
func (r *RuntimeName) String() string {
	return string(*r)
}

// Set implements flag.Value, rejecting unknown runtime names.
func (r *RuntimeName) Set(value string) error {
	candidate := RuntimeName(value)
	if !candidate.Valid() {
		return fmt.Errorf("invalid runtime %q; want docker or podman", value)
	}
	*r = candidate
	return nil
}

// Valid reports whether r is an execution backend or the automatic default.
func (r *RuntimeName) Valid() bool {
	switch *r {
	case RuntimeAuto, RuntimeDocker, RuntimePodman:
		return true
	default:
		return false
	}
}

// RuntimeName values identify supported workspace execution backends.
const (
	RuntimeAuto   RuntimeName = ""
	RuntimeDocker RuntimeName = "docker"
	RuntimePodman RuntimeName = "podman"
)

// DiscoverOptions configures the runtime selection and CLI environment.
type DiscoverOptions struct {
	Name       RuntimeName // RuntimeAuto selects both Docker and Podman.
	Executable string      // Optional CLI path for an explicitly selected runtime. Defaults to a PATH lookup.
	Env        []string    // Environment overrides for the probe and subsequent CLI calls.
}

// Discover returns installed runtimes in preference order. Docker requires
// Buildx and enabled BuildKit. RuntimeAuto skips Docker with a warning when
// Podman is available and returns the Docker error otherwise. An explicit
// selection returns an error if its executable or prerequisites are missing.
// A nil logger uses slog.Default.
func Discover(ctx context.Context, logger *slog.Logger, opts DiscoverOptions) ([]Runtime, error) {
	name := opts.Name
	names := []RuntimeName{RuntimeDocker, RuntimePodman}
	if name != RuntimeAuto {
		if !name.Valid() {
			return nil, fmt.Errorf("unsupported container runtime %q", name)
		}
		names = []RuntimeName{name}
	}
	if opts.Executable != "" && name == RuntimeAuto {
		return nil, errors.New("a runtime executable requires an explicit runtime name")
	}
	if logger == nil {
		logger = slog.Default()
	}

	var runtimes []Runtime
	var buildxErr error
	for _, candidate := range names {
		exe := opts.Executable
		if exe == "" {
			exe = string(candidate)
		}
		path, err := exec.LookPath(exe)
		if err != nil {
			if name != RuntimeAuto {
				return nil, fmt.Errorf("finding %s: %w", name, err)
			}
			continue
		}
		if RuntimeName(runtimeName(path)) != candidate {
			return nil, fmt.Errorf("runtime executable %q must match %s", path, candidate)
		}
		if candidate == RuntimeDocker {
			d := newDocker(path, logger, opts.Env)
			if buildxErr = d.checkBuildx(ctx); buildxErr != nil {
				continue
			}
			runtimes = append(runtimes, d)
		} else {
			runtimes = append(runtimes, newPodman(path, logger, opts.Env))
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(runtimes) == 0 {
		if buildxErr != nil {
			return nil, buildxErr
		}
		return nil, errors.New("no supported container runtime found (install Docker with Buildx or Podman)")
	}
	if buildxErr != nil {
		logger.WarnContext(ctx, "skipping Docker runtime", "err", buildxErr)
	}
	return runtimes, nil
}

func newBase(executable string, logger *slog.Logger, env []string, statsParser statsParser) base {
	return base{executable: executable, logger: logger, env: slices.Clone(env), statsParser: statsParser}
}

func runtimeName(executable string) string {
	return strings.TrimSuffix(filepath.Base(executable), ".exe")
}

// parseEvent parses Docker and Podman event JSON.
func parseEvent(data []byte) (Event, bool) {
	var ev eventJSON
	if json.Unmarshal(data, &ev) != nil {
		return Event{}, false
	}
	attributes := ev.Actor.Attributes
	if len(attributes) == 0 {
		attributes = ev.Attributes
	}
	name := attributes["name"]
	if name == "" {
		name = ev.Name
	}
	if name == "" {
		return Event{}, false
	}
	return Event{Name: name, Attributes: attributes}, true
}

// parseImageArchitecture parses runtime image inspect output.
func parseImageArchitecture(out []byte) (string, error) {
	var images []imageInspectJSON
	if err := json.Unmarshal(out, &images); err != nil {
		return "", fmt.Errorf("parsing image inspect output: %w", err)
	}
	if len(images) == 0 {
		return "", nil
	}
	if images[0].OS != "" {
		if images[0].OS != "linux" {
			return "", nil
		}
		return images[0].Architecture, nil
	}
	if images[0].ImageManifestDescriptor.Platform.OS != "" && images[0].ImageManifestDescriptor.Platform.OS != "linux" {
		return "", nil
	}
	return images[0].ImageManifestDescriptor.Platform.Architecture, nil
}

// hasExplicitRegistry reports whether image has an explicit registry component.
func hasExplicitRegistry(image string) bool {
	first, _, ok := strings.Cut(image, "/")
	if !ok {
		return false
	}
	return first == "localhost" || strings.ContainsAny(first, ".:")
}

var errStatsUnavailable = errors.New("container stats unavailable")

// statsValue decodes a runtime metric, reporting unavailable samples when a
// scalar or either side of a formatted pair contains the "--" marker.
// Unavailable metrics are missing measurements, not zero resource usage.
// Metadata fields use ordinary JSON types so container names are not markers.
type statsValue[T string | float64 | uint64] struct {
	value T
}

// UnmarshalJSON decodes a metric or reports that the sample is unavailable.
func (v *statsValue[T]) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		for part := range strings.SplitSeq(s, "/") {
			if strings.TrimSpace(part) == "--" {
				return errStatsUnavailable
			}
		}
		if dst, ok := any(&v.value).(*string); ok {
			*dst = s
			return nil
		}
	}
	return json.Unmarshal(data, &v.value)
}

type statsParser func(string) (*Stats, string, error)

// normalizeStatsLine removes terminal control sequences and whitespace from a
// stats output line.
func normalizeStatsLine(line string) (string, error) {
	line, err := stripANSICSISequences(line)
	if err != nil {
		return "", fmt.Errorf("parsing ANSI control sequence: %w", err)
	}
	return strings.TrimSpace(line), nil
}

// stripANSICSISequences removes complete ANSI Control Sequence Introducer
// sequences. Docker stats uses these terminal-only sequences while streaming
// output, even when its output is formatted as JSON.
func stripANSICSISequences(s string) (string, error) {
	if !strings.ContainsRune(s, '\x1b') {
		return s, nil
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != '\x1b' {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+1 == len(s) || s[i+1] != '[' {
			return "", fmt.Errorf("unexpected escape sequence at byte %d", i)
		}
		i += 2
		for i < len(s) && s[i] >= 0x30 && s[i] <= 0x3f {
			i++
		}
		for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
			i++
		}
		if i == len(s) || s[i] < 0x40 || s[i] > 0x7e {
			return "", errors.New("incomplete ANSI CSI sequence")
		}
		i++
	}
	return b.String(), nil
}

// parsePercent parses a percentage string like "1.23%" into 1.23.
func parsePercent(s string) (float64, error) {
	s = strings.TrimSpace(s)
	if s == "N/A" {
		return 0, nil
	}
	s = strings.TrimSuffix(s, "%")
	return strconv.ParseFloat(s, 64)
}

// parseMemUsage parses "150MiB / 7.5GiB" into bytes.
func parseMemUsage(s string) (used, limit uint64, err error) {
	if strings.TrimSpace(s) == "N/A / N/A" {
		return 0, 0, nil
	}
	parts := strings.SplitN(s, "/", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("expected 'used / limit', got %q", s)
	}
	used, err = parseByteSize(strings.TrimSpace(parts[0]))
	if err != nil {
		return 0, 0, err
	}
	limit, err = parseByteSize(strings.TrimSpace(parts[1]))
	if err != nil {
		return 0, 0, err
	}
	return used, limit, nil
}

// parseIOPair parses "1.23kB / 456B" into byte counts.
func parseIOPair(s string) (a, b uint64, err error) {
	if strings.TrimSpace(s) == "N/A / N/A" {
		return 0, 0, nil
	}
	parts := strings.SplitN(s, "/", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("expected 'a / b', got %q", s)
	}
	a, err = parseByteSize(strings.TrimSpace(parts[0]))
	if err != nil {
		return 0, 0, err
	}
	b, err = parseByteSize(strings.TrimSpace(parts[1]))
	if err != nil {
		return 0, 0, err
	}
	return a, b, nil
}

// parseByteSize parses Docker/Podman byte sizes such as "1.5MiB".
func parseByteSize(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	for _, u := range byteUnits {
		if !strings.HasSuffix(s, u.suffix) {
			continue
		}
		num := strings.TrimSpace(strings.TrimSuffix(s, u.suffix))
		f, err := strconv.ParseFloat(num, 64)
		if err != nil {
			return 0, err
		}
		if f < 0 {
			return 0, fmt.Errorf("negative byte size %q", s)
		}
		return uint64(f * float64(u.mult)), nil
	}
	return 0, fmt.Errorf("unknown byte size suffix in %q", s)
}

// Runtime is a Docker-compatible container runtime.
type Runtime interface {
	// Name returns the normalized runtime name, such as "docker" or "podman".
	Name() string
	// Executable returns the runtime command used for execution.
	Executable() string
	// Run executes a runtime command and returns trimmed stdout.
	Run(ctx context.Context, dir string, args ...string) (string, error)
	// RunOut executes a runtime command with stdout and stderr connected to writers.
	RunOut(ctx context.Context, dir string, stdout, stderr io.Writer, args ...string) error
	// Info queries the runtime server resource capacity and isolation environment.
	Info(ctx context.Context) (Info, error)

	// RemoveContainer immediately kills and removes a container and its anonymous volumes.
	RemoveContainer(ctx context.Context, name string) error

	// List returns all containers known to the runtime.
	List(ctx context.Context) ([]Container, error)
	// InspectContainer returns normalized inspect metadata for one container.
	InspectContainer(ctx context.Context, name string) (*Container, error)
	// InspectInfo returns detailed normalized inspect metadata for one container.
	InspectInfo(ctx context.Context, name string) (*InspectInfo, error)
	// HostPort returns the host port mapped to containerPort.
	HostPort(ctx context.Context, containerName, containerPort string) (int32, error)

	// ImageArchitecture returns the linux architecture for image when available.
	ImageArchitecture(ctx context.Context, image string) (string, error)
	// RemoteManifestDigest queries the registry for the per-architecture manifest digest without downloading layers.
	RemoteManifestDigest(ctx context.Context, image, arch string) (string, error)
	// BaseImageIsLocal reports whether image resolves as a local image tag.
	BaseImageIsLocal(ctx context.Context, image string) bool
	// UntagImage removes an image tag.
	UntagImage(ctx context.Context, image string) error

	// Stats returns current resource usage for name.
	Stats(ctx context.Context, name string) (*Stats, error)
	// DiskUsage returns the writable container layer size in bytes, or -1 and an error when unavailable.
	DiskUsage(ctx context.Context, name string) (int64, error)
	// DiskUsageBatch returns available writable-layer sizes alongside errors for unmeasured containers.
	DiskUsageBatch(ctx context.Context, names []string) (map[string]int64, error)
	// StatsBatch returns available resource samples with disk usage, alongside
	// collection errors. Containers without resource samples are omitted.
	StatsBatch(ctx context.Context, names []string) (map[string]*Stats, error)
	// WatchStats streams resource usage for the named running containers.
	WatchStats(ctx context.Context, names []string) (iter.Seq2[StatsSample, error], error)
	// WatchDieEvents streams container die events for containers carrying labelKey.
	WatchDieEvents(ctx context.Context, labelKey string) (iter.Seq2[Event, error], error)
}

// Info describes the runtime server independently of the client machine.
type Info struct {
	CPUs          int
	MemTotal      uint64 // Physical RAM in bytes on the runtime server.
	MemoryLimit   bool   // The runtime can enforce a container memory limit.
	DockerDesktop bool
	Rootless      bool
}

// Event describes a Docker/Podman lifecycle event.
type Event struct {
	Name       string
	Attributes map[string]string
}

// Stats holds runtime resource usage for a container.
type Stats struct {
	CPUPerc    float64 `json:"cpu_perc"`
	MemUsed    uint64  `json:"mem_used"`
	MemLimit   uint64  `json:"mem_limit"`
	MemPerc    float64 `json:"mem_perc"`
	PIDs       int     `json:"pids"`
	NetRx      uint64  `json:"net_rx"`
	NetTx      uint64  `json:"net_tx"`
	BlockRead  uint64  `json:"block_read"`
	BlockWrite uint64  `json:"block_write"`
	DiskUsed   int64   `json:"disk_used"`
}

// StatsSample describes one streamed runtime stats sample.
type StatsSample struct {
	Name  string
	Stats *Stats
}

type eventJSON struct {
	Name       string            `json:"Name"`
	Attributes map[string]string `json:"Attributes"`
	Actor      struct {
		Attributes map[string]string `json:"Attributes"`
	} `json:"Actor"`
}

type manifestPlatform struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
}

type manifestEntry struct {
	Digest   string           `json:"digest"`
	Platform manifestPlatform `json:"platform"`
}

type manifestIndex struct {
	Manifests []manifestEntry `json:"manifests"`
}

type imageManifestDescriptor struct {
	Platform manifestPlatform `json:"platform"`
}

type imageInspectJSON struct {
	Architecture string `json:"Architecture"`
	OS           string `json:"Os"`

	ImageManifestDescriptor imageManifestDescriptor `json:"ImageManifestDescriptor"`
}

const redactedLogValue = "<redacted>"

var byteUnits = []struct {
	suffix string
	mult   uint64
}{
	{"KiB", 1 << 10},
	{"MiB", 1 << 20},
	{"GiB", 1 << 30},
	{"TiB", 1 << 40},
	{"kB", 1000},
	{"MB", 1000 * 1000},
	{"GB", 1000 * 1000 * 1000},
	{"TB", 1000 * 1000 * 1000 * 1000},
	{"B", 1},
}

var (
	sensitiveLogAssignmentPattern = regexp.MustCompile(`(?i)^(.*api_key[^=]*=).+$`)
	sensitiveLogNameMarkers       = [...]string{"password", "passwd", "secret", "token", "authkey", "apikey"}
	sensitiveLogNameReplacer      = strings.NewReplacer("_", "", "-", "", ".", "")
)

func optionTakesAssignment(arg string) bool {
	switch arg {
	case "-e", "--env", "--label", "--build-arg":
		return true
	default:
		return false
	}
}

func redactAssignmentForLog(arg string) string {
	name, _, ok := strings.Cut(arg, "=")
	if !ok {
		return arg
	}
	if sensitiveName(name) {
		return name + "=" + redactedLogValue
	}
	if match := sensitiveLogAssignmentPattern.FindStringSubmatch(arg); match != nil {
		return match[1] + redactedLogValue
	}
	return arg
}

func sensitiveOptionName(arg string) bool {
	if !strings.HasPrefix(arg, "-") {
		return false
	}
	return sensitiveName(strings.TrimLeft(arg, "-"))
}

func sensitiveName(name string) bool {
	compact := sensitiveLogNameReplacer.Replace(strings.ToLower(name))
	for _, marker := range sensitiveLogNameMarkers {
		if strings.Contains(compact, marker) {
			return true
		}
	}
	return false
}
