// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Resolves writable overlay layers without requesting engine filesystem size scans.

package containers

import (
	"context"
	"errors"
	"os/exec"
	"strings"
)

func diskUsage(ctx context.Context, r Runtime, name string) (int64, error) {
	sizes, err := r.DiskUsageBatch(ctx, []string{name})
	if sz, ok := sizes[name]; ok {
		return sz, err
	}
	return -1, err
}

func layerInspectArgs(idField string, names []string) []string {
	args := make([]string, 0, 5+len(names))
	args = append(args, "container", "inspect", "--format", "{{json ."+idField+"}}\t{{json .Name}}\t{{json .GraphDriver}}", "--")
	return append(args, names...)
}

func collectLayers(ctx context.Context, layers []writableLayer, names []string, find func(context.Context, ...string) *exec.Cmd, inspectErr error) (map[string]int64, error) {
	measured := make(map[string]int64, len(layers))
	for _, layer := range layers {
		if ctx.Err() != nil {
			break
		}
		if sz, ok := measureLayer(ctx, layer.UpperDir, find); ok {
			measured[layer.ID] = sz
		}
	}
	result := make(map[string]int64, len(names))
	for _, name := range names {
		if sz, ok := measured[findLayerID(layers, name)]; ok {
			result[name] = sz
		}
	}
	return result, errors.Join(inspectErr, ctx.Err())
}

func localFind(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "find", args...) //nolint:gosec // The absolute path is a validated operand.
}

type writableLayer struct {
	ID       string
	Name     string
	UpperDir string
}

type layerDriverJSON struct {
	Name string            `json:"Name"`
	Data map[string]string `json:"Data"`
}

// findLayerID resolves a name or ID without confusing a matching ID prefix
// with an exact container name.
func findLayerID(layers []writableLayer, name string) string {
	for _, layer := range layers {
		if layer.ID == name || strings.TrimPrefix(layer.Name, "/") == strings.TrimPrefix(name, "/") {
			return layer.ID
		}
	}
	var id string
	for _, layer := range layers {
		if name != "" && strings.HasPrefix(layer.ID, name) {
			if id != "" && id != layer.ID {
				return ""
			}
			id = layer.ID
		}
	}
	return id
}
