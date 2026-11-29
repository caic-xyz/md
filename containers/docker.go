// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Docker CLI runtime implementation.

package containers

import (
	"context"
	"encoding/json"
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
	if executable == "" {
		executable = "docker"
	}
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

// DiskUsageBatch measures writable overlay layers accessible from the Linux host.
func (d *docker) DiskUsageBatch(ctx context.Context, names []string) (map[string]int64, error) {
	if runtime.GOOS != "linux" || len(names) == 0 {
		return map[string]int64{}, nil
	}
	endpoint, err := d.Run(ctx, "", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	if err != nil {
		return nil, fmt.Errorf("docker context: %w", err)
	}
	if !strings.HasPrefix(endpoint, "unix:///") {
		return map[string]int64{}, nil
	}
	layers, err := d.inspectLayers(ctx, layerInspectArgs("Id", names))
	return collectLayers(ctx, layers, names, localFind, err)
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
			return nil, "", err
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
