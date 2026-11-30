// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Resolves writable-layer sizes from host overlay directories or the container runtime.

package containers

import (
	"context"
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

func layerInspectArgs(idField string, names []string, size bool) []string {
	args := make([]string, 0, 6+len(names))
	args = append(args, "container", "inspect")
	field := `"GraphDriver":{{json .GraphDriver}}`
	if size {
		args = append(args, "--size")
		field = `"SizeRw":{{json .SizeRw}}`
	}
	format := `{"Id":{{json .` + idField + `}},"Name":{{json .Name}},` + field + "}"
	args = append(args, "--format", format, "--")
	return append(args, names...)
}

func localFind(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "find", args...) //nolint:gosec // The absolute path is a validated operand.
}

type writableLayer struct {
	ID     string          `json:"Id"`
	Name   string          `json:"Name"`
	Driver layerDriverJSON `json:"GraphDriver"`
	Size   *int64          `json:"SizeRw"`
}

func (l *writableLayer) upperDir() string {
	if l.Driver.Name == "overlay" || l.Driver.Name == "overlay2" {
		return l.Driver.Data["UpperDir"]
	}
	return ""
}

type layerDriverJSON struct {
	Name string            `json:"Name"`
	Data map[string]string `json:"Data"`
}

type writableLayers []writableLayer

func (l writableLayers) measureHost(ctx context.Context, names []string, find func(context.Context, ...string) *exec.Cmd) map[string]int64 {
	sizes := make(map[string]int64, len(names))
	l.addSizes(names, sizes, func(layer *writableLayer) (int64, bool) {
		return measureLayer(ctx, layer.upperDir(), find)
	})
	return sizes
}

func (l writableLayers) addSizes(names []string, sizes map[string]int64, measure func(*writableLayer) (int64, bool)) {
	measured := make(map[string]int64, len(l))
	for i := range l {
		if size, ok := measure(&l[i]); ok {
			measured[l[i].ID] = size
		}
	}
	for _, name := range names {
		if size, ok := measured[l.findID(name)]; ok {
			sizes[name] = size
		}
	}
}

// findID resolves a name or ID without confusing a matching ID prefix
// with an exact container name.
func (l writableLayers) findID(name string) string {
	for _, layer := range l {
		if layer.ID == name || strings.TrimPrefix(layer.Name, "/") == strings.TrimPrefix(name, "/") {
			return layer.ID
		}
	}
	var id string
	for _, layer := range l {
		if name != "" && strings.HasPrefix(layer.ID, name) {
			if id != "" && id != layer.ID {
				return ""
			}
			id = layer.ID
		}
	}
	return id
}
