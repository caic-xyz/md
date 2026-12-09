// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Docker CLI runtime implementation.

package containers

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// newDocker returns a Docker runtime wrapper.
func newDocker(executable string, logger *slog.Logger, env []string) *docker {
	return &docker{base: newBase(executable, logger, env, parseDockerStats)}
}

// docker wraps the docker CLI.
type docker struct {
	base
}

// Info queries the Docker server's resource capacity and isolation environment.
func (d *docker) Info(ctx context.Context) (Info, error) {
	out, err := d.Run(ctx, "", "info", "--format", "{{json .}}")
	if err != nil {
		return Info{}, fmt.Errorf("querying runtime server info: %w", err)
	}
	var raw dockerInfoJSON
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return Info{}, fmt.Errorf("parsing runtime server info: %w", err)
	}
	if raw.NCPU < 1 {
		return Info{}, fmt.Errorf("invalid runtime CPU count: %d", raw.NCPU)
	}
	return Info{
		CPUs: raw.NCPU, MemTotal: raw.MemTotal, MemoryLimit: raw.MemoryLimit, DockerDesktop: raw.OperatingSystem == "Docker Desktop",
		Rootless: slices.Contains(raw.SecurityOptions, "name=rootless"),
	}, nil
}

// RemoveContainer immediately kills and removes a container and its anonymous volumes.
func (d *docker) RemoveContainer(ctx context.Context, name string) error {
	_, err := d.Run(ctx, "", "rm", "-f", "-v", name)
	return err
}

// UntagImage removes an image tag without deleting containers that use it.
func (d *docker) UntagImage(ctx context.Context, image string) error {
	_, err := d.Run(ctx, "", "rmi", "-f", "--no-prune", image)
	return err
}

// Stats returns a resource sample and the writable-layer size when available.
func (d *docker) Stats(ctx context.Context, name string) (*Stats, error) {
	s, err := d.resourceStats(ctx, name)
	if err != nil {
		return nil, err
	}
	s.DiskUsed, _ = d.DiskUsage(ctx, name)
	return s, nil
}

// StatsBatch returns resource samples with writable-layer sizes when available.
func (d *docker) StatsBatch(ctx context.Context, names []string) (map[string]*Stats, error) {
	if len(names) == 0 {
		return map[string]*Stats{}, nil
	}
	var sizes map[string]int64
	var diskErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		sizes, diskErr = d.DiskUsageBatch(ctx, names)
	})
	stats, statsErr := d.resourceStatsBatch(ctx, names)
	wg.Wait()
	mergeStats(stats, sizes)
	return stats, errors.Join(statsErr, diskErr)
}

// DiskUsage returns the writable-layer size in bytes, or -1 when unavailable.
func (d *docker) DiskUsage(ctx context.Context, name string) (int64, error) {
	return diskUsage(ctx, d, name)
}

// DiskUsageBatch returns writable-layer sizes alongside any measurement errors.
func (d *docker) DiskUsageBatch(ctx context.Context, names []string) (map[string]int64, error) {
	var layers writableLayers
	if runtime.GOOS == "linux" && len(names) != 0 {
		out, err := d.Run(ctx, "", "context", "inspect", "--format", "{{.Name}}\t{{.Endpoints.docker.Host}}")
		name, endpoint, _ := strings.Cut(out, "\t")
		// Docker Desktop uses a Unix socket, but its overlay paths are inside
		// the desktop-linux VM and cannot identify the client's local layers.
		if err == nil && name != "desktop-linux" && strings.HasPrefix(endpoint, "unix:///") {
			layers, _ = d.inspectLayers(ctx, layerInspectArgs("Id", names, false))
		}
	}
	sizes := layers.measureHost(ctx, names, localFind)
	return sizes, d.fillDiskUsage(ctx, names, sizes, func(ctx context.Context, names []string) (writableLayers, error) {
		return d.inspectLayers(ctx, layerInspectArgs("Id", names, true))
	})
}

func (d *docker) checkBuildx(ctx context.Context) error {
	for _, kv := range slices.Backward(d.commandEnv()) {
		key, setting, _ := strings.Cut(kv, "=")
		if key != "DOCKER_BUILDKIT" && (runtime.GOOS != "windows" || !strings.EqualFold(key, "DOCKER_BUILDKIT")) {
			continue
		}
		if enabled, err := strconv.ParseBool(setting); setting != "" && (err != nil || !enabled) {
			return errors.New("unset DOCKER_BUILDKIT or set it to 1 to enable Docker")
		}
		break
	}
	// No timeout: on a loaded host the probe can take longer than any fixed
	// bound, and a timeout would silently drop Docker from the runtimes.
	if _, err := d.Run(ctx, "", "buildx", "version"); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("checking Docker Buildx: %w", ctx.Err())
		}
		return fmt.Errorf("cannot run docker buildx version. Install the Docker Buildx plugin and verify that it runs: %w", err)
	}
	return nil
}

type dockerInfoJSON struct {
	NCPU            int      `json:"NCPU"`
	MemTotal        uint64   `json:"MemTotal"`
	MemoryLimit     bool     `json:"MemoryLimit"`
	OperatingSystem string   `json:"OperatingSystem"`
	SecurityOptions []string `json:"SecurityOptions"`
}

type dockerStats struct {
	Name     string             `json:"Name"`
	CPUPerc  statsValue[string] `json:"CPUPerc"`
	MemUsage statsValue[string] `json:"MemUsage"`
	MemPerc  statsValue[string] `json:"MemPerc"`
	PIDs     statsValue[string] `json:"PIDs"`
	NetIO    statsValue[string] `json:"NetIO"`
	BlockIO  statsValue[string] `json:"BlockIO"`
}

// parseDockerStats parses one JSON line from Docker stats output, returning
// errStatsUnavailable when Docker marks the sample invalid.
func parseDockerStats(line string) (*Stats, string, error) {
	var raw dockerStats
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		if errors.Is(err, errStatsUnavailable) {
			// encoding/json/v2 wraps the method's error with the member path.
			return nil, "", errStatsUnavailable
		}
		return nil, "", fmt.Errorf("parsing Docker stats JSON: %w", err)
	}
	cpuPerc, err := parsePercent(raw.CPUPerc.value)
	if err != nil {
		return nil, "", fmt.Errorf("parsing CPU%%: %w", err)
	}
	memPerc, err := parsePercent(raw.MemPerc.value)
	if err != nil {
		return nil, "", fmt.Errorf("parsing mem%%: %w", err)
	}
	memUsed, memLimit, err := parseMemUsage(raw.MemUsage.value)
	if err != nil {
		return nil, "", fmt.Errorf("parsing mem usage: %w", err)
	}
	var pids int
	if raw.PIDs.value != "N/A" {
		pids, err = strconv.Atoi(raw.PIDs.value)
		if err != nil {
			return nil, "", fmt.Errorf("parsing PIDs: %w", err)
		}
	}
	netRx, netTx, err := parseIOPair(raw.NetIO.value)
	if err != nil {
		return nil, "", fmt.Errorf("parsing net I/O: %w", err)
	}
	blockRead, blockWrite, err := parseIOPair(raw.BlockIO.value)
	if err != nil {
		return nil, "", fmt.Errorf("parsing block I/O: %w", err)
	}
	return &Stats{CPUPerc: cpuPerc, MemUsed: memUsed, MemLimit: memLimit, MemPerc: memPerc, PIDs: pids, NetRx: netRx, NetTx: netTx, BlockRead: blockRead, BlockWrite: blockWrite, DiskUsed: -1}, raw.Name, nil
}
