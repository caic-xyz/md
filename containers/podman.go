// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Podman CLI runtime implementation.

package containers

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"sync"
)

// newPodman returns a Podman runtime wrapper.
func newPodman(executable string, logger *slog.Logger, env []string) *podman {
	return &podman{base: newBase(executable, logger, env, parsePodmanStats)}
}

// podman wraps the podman CLI.
type podman struct {
	base
}

// Info queries the Podman server's resource capacity and isolation environment.
func (p *podman) Info(ctx context.Context) (Info, error) {
	out, err := p.Run(ctx, "", "info", "--format", "{{json .}}")
	if err != nil {
		return Info{}, fmt.Errorf("querying runtime server info: %w", err)
	}
	var raw podmanInfoJSON
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return Info{}, fmt.Errorf("parsing runtime server info: %w", err)
	}
	if raw.Host.CPUs < 1 {
		return Info{}, fmt.Errorf("invalid runtime CPU count: %d", raw.Host.CPUs)
	}
	return Info{
		CPUs: raw.Host.CPUs, MemTotal: raw.Host.MemTotal, Rootless: raw.Host.Security.Rootless,
		MemoryLimit: slices.Contains(raw.Host.CgroupControllers, "memory") && (!raw.Host.Security.Rootless || raw.Host.CgroupVersion == "v2"),
	}, nil
}

// RemoveContainer immediately kills and removes a container and its anonymous volumes.
func (p *podman) RemoveContainer(ctx context.Context, name string) error {
	_, err := p.Run(ctx, "", "rm", "-f", "-v", "--time", "0", name)
	return err
}

// UntagImage removes an image tag without deleting containers that use it.
func (p *podman) UntagImage(ctx context.Context, image string) error {
	_, err := p.Run(ctx, "", "image", "untag", image)
	return err
}

// Stats returns a resource sample and the writable-layer size when available.
func (p *podman) Stats(ctx context.Context, name string) (*Stats, error) {
	s, err := p.resourceStats(ctx, name)
	if err != nil {
		return nil, err
	}
	s.DiskUsed, _ = p.DiskUsage(ctx, name)
	return s, nil
}

// StatsBatch returns resource samples with writable-layer sizes when available.
func (p *podman) StatsBatch(ctx context.Context, names []string) (map[string]*Stats, error) {
	if len(names) == 0 {
		return map[string]*Stats{}, nil
	}
	var sizes map[string]int64
	var diskErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		sizes, diskErr = p.DiskUsageBatch(ctx, names)
	})
	stats, statsErr := p.resourceStatsBatch(ctx, names)
	wg.Wait()
	mergeStats(stats, sizes)
	return stats, errors.Join(statsErr, diskErr)
}

// DiskUsage returns the writable-layer size in bytes, or -1 when unavailable.
func (p *podman) DiskUsage(ctx context.Context, name string) (int64, error) {
	return diskUsage(ctx, p, name)
}

// DiskUsageBatch returns writable-layer sizes alongside any measurement errors.
func (p *podman) DiskUsageBatch(ctx context.Context, names []string) (map[string]int64, error) {
	var layers writableLayers
	if runtime.GOOS == "linux" && len(names) != 0 {
		layers = p.localLayers(ctx, names)
	}
	find := localFind
	if os.Geteuid() != 0 {
		find = func(ctx context.Context, args ...string) *exec.Cmd {
			return p.command(ctx, append([]string{"--remote=false", "unshare", "find"}, args...)...)
		}
	}
	sizes := layers.measureHost(ctx, names, find)
	return sizes, p.fillDiskUsage(ctx, names, sizes, p.inspectLayerSizes)
}

func (p *podman) localLayers(ctx context.Context, names []string) writableLayers {
	layers, _ := p.inspectLayers(ctx, layerInspectArgs("ID", names, false))
	// The selected API can be remote, including through a Unix socket.
	// Measure only IDs found in the local store used by unshare.
	ids := make([]string, 0, len(layers))
	for _, layer := range layers {
		if layer.upperDir() != "" {
			ids = append(ids, layer.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	local, _ := p.inspectLayers(ctx, append([]string{"--remote=false"}, layerInspectArgs("ID", ids, false)...))
	drivers := make(map[string]layerDriverJSON, len(local))
	for _, layer := range local {
		drivers[layer.ID] = layer.Driver
	}
	for i := range layers {
		layers[i].Driver = drivers[layers[i].ID]
	}
	return layers
}

func (p *podman) inspectLayerSizes(ctx context.Context, names []string) (writableLayers, error) {
	layers, err := p.inspectLayers(ctx, layerInspectArgs("ID", names, true))
	if len(layers) != 0 || err == nil || len(names) == 1 {
		return layers, err
	}
	// Podman can discard every report on a per-container error. Retry
	// separately to recover healthy sizes within the same polling context.
	for _, name := range names {
		one, oneErr := p.inspectLayers(ctx, layerInspectArgs("ID", []string{name}, true))
		layers = append(layers, one...)
		err = errors.Join(err, oneErr)
	}
	return layers, err
}

type podmanInfoJSON struct {
	Host podmanHostInfoJSON `json:"host"`
}

type podmanHostInfoJSON struct {
	CPUs              int                    `json:"cpus"`
	CgroupControllers []string               `json:"cgroupControllers"`
	CgroupVersion     string                 `json:"cgroupVersion"`
	MemTotal          uint64                 `json:"memTotal"`
	Security          podmanSecurityInfoJSON `json:"security"`
}

type podmanSecurityInfoJSON struct {
	Rootless bool `json:"rootless"`
}

type podmanStats struct {
	Name        string                        `json:"Name"`
	CPU         statsValue[float64]           `json:"CPU"`
	CPUPercent  statsValue[float64]           `json:"cpu_percent"`
	MemUsage    statsValue[uint64]            `json:"MemUsage"`
	MemLimit    statsValue[uint64]            `json:"MemLimit"`
	MemPerc     statsValue[float64]           `json:"MemPerc"`
	PIDs        statsValue[uint64]            `json:"PIDs"`
	Network     map[string]podmanNetworkStats `json:"Network"`
	BlockInput  statsValue[uint64]            `json:"BlockInput"`
	BlockOutput statsValue[uint64]            `json:"BlockOutput"`
}

type podmanNetworkStats struct {
	RxBytes statsValue[uint64] `json:"RxBytes"`
	TxBytes statsValue[uint64] `json:"TxBytes"`
}

// parsePodmanStats parses raw Podman stats and identifies unavailable samples.
func parsePodmanStats(line string) (*Stats, string, error) {
	var raw podmanStats
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		if errors.Is(err, errStatsUnavailable) {
			// encoding/json/v2 wraps the method's error with the member path.
			return nil, "", errStatsUnavailable
		}
		return nil, "", fmt.Errorf("parsing Podman stats JSON: %w", err)
	}
	pids, err := strconv.Atoi(strconv.FormatUint(raw.PIDs.value, 10))
	if err != nil {
		return nil, "", fmt.Errorf("parsing PIDs: %w", err)
	}
	var netRx, netTx uint64
	for _, network := range raw.Network {
		netRx += network.RxBytes.value
		netTx += network.TxBytes.value
	}
	return &Stats{CPUPerc: raw.CPU.value, MemUsed: raw.MemUsage.value, MemLimit: raw.MemLimit.value, MemPerc: raw.MemPerc.value, PIDs: pids, NetRx: netRx, NetTx: netTx, BlockRead: raw.BlockInput.value, BlockWrite: raw.BlockOutput.value, DiskUsed: -1}, raw.Name, nil
}
