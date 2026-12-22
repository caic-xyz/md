// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// test helpers: fake containers.Runtime, cross-process Store, fake runtime executable

// Package containerstest provides a stateful fake of [containers.Runtime].
//
// [FakeRuntime] serves tests in process. A fake runtime executable serves the
// same [Store] across processes with [RunFile].
package containerstest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
	"sync"

	"github.com/caic-xyz/md/containers"
)

// FakeRuntime is a [containers.Runtime] backed by a [Store].
//
// Methods have benign defaults. Tests embed it and override only the methods
// whose behavior matters; an override that succeeds calls the embedded
// method or [FakeRuntime.Add] so state advances. Read Store directly only
// while no runtime call is in flight.
type FakeRuntime struct {
	// Kind is the runtime the fake reports and whose command syntax
	// [FakeRuntime.UntagImage] uses. Empty means Docker.
	Kind containers.RuntimeName
	// Store holds the images and containers.
	Store Store

	// mu serializes the runtime calls that read or change Store.
	mu sync.Mutex
}

// Add stores img under the runtime lock; see [Store.Add].
func (f *FakeRuntime) Add(img *Image) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Store.Add(img)
}

// Name returns Kind, defaulting to "docker".
func (f *FakeRuntime) Name() string {
	if f.Kind == "" {
		return string(containers.RuntimeDocker)
	}
	return string(f.Kind)
}

// Executable returns [FakeRuntime.Name].
func (f *FakeRuntime) Executable() string {
	return f.Name()
}

// Run executes args with [Store.Run].
func (f *FakeRuntime) Run(_ context.Context, _ string, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Store.Run(args...)
}

// RunOut executes args with [Store.Run] and writes its output to stdout.
func (f *FakeRuntime) RunOut(ctx context.Context, dir string, stdout, _ io.Writer, args ...string) error {
	out, err := f.Run(ctx, dir, args...)
	if out != "" {
		_, _ = fmt.Fprintln(stdout, out)
	}
	return err
}

// Info reports a 14 CPU, 16 GiB server that enforces memory limits.
func (f *FakeRuntime) Info(context.Context) (containers.Info, error) {
	return containers.Info{CPUs: 14, MemTotal: 16 << 30, MemoryLimit: true}, nil
}

// RemoveContainer removes the named container if it exists.
func (f *FakeRuntime) RemoveContainer(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Store.Containers = slices.DeleteFunc(f.Store.Containers, func(c Container) bool { return c.Name == name || c.ID == name })
	return nil
}

// List returns the stored containers.
func (f *FakeRuntime) List(context.Context) ([]containers.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]containers.Container, 0, len(f.Store.Containers))
	for _, c := range f.Store.Containers {
		out = append(out, containers.Container{Name: c.Name, State: c.State})
	}
	return out, nil
}

// InspectContainer returns the named stored container.
func (f *FakeRuntime) InspectContainer(_ context.Context, name string) (*containers.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.Store.Container(name)
	if c == nil {
		return nil, fmt.Errorf("no such container: %s", name)
	}
	return &containers.Container{Name: c.Name, State: c.State}, nil
}

// InspectInfo returns the identity and image of the named stored container.
func (f *FakeRuntime) InspectInfo(_ context.Context, name string) (*containers.InspectInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.Store.Container(name)
	if c == nil {
		return nil, fmt.Errorf("no such container: %s", name)
	}
	return &containers.InspectInfo{Runtime: f.Name(), ID: c.ID, Name: c.Name, State: c.State, ImageRef: c.imageRef(), ImageID: c.ImageID}, nil
}

// HostPort reports that no port is published.
func (f *FakeRuntime) HostPort(_ context.Context, name, port string) (int32, error) {
	return 0, fmt.Errorf("container %s publishes no port %s", name, port)
}

// ImageArchitecture returns the stored image's architecture.
func (f *FakeRuntime) ImageArchitecture(_ context.Context, image string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	img := f.Store.Image(image)
	if img == nil {
		return "", fmt.Errorf("no such image: %s", image)
	}
	return img.Architecture, nil
}

// RemoteManifestDigest reports that the fake has no registry.
func (f *FakeRuntime) RemoteManifestDigest(_ context.Context, image, _ string) (string, error) {
	return "", fmt.Errorf("no registry manifest for %s", image)
}

// BaseImageIsLocal reports whether the Store holds image.
func (f *FakeRuntime) BaseImageIsLocal(_ context.Context, image string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Store.Image(image) != nil
}

// UntagImage runs the command the real runtime of Kind runs.
func (f *FakeRuntime) UntagImage(ctx context.Context, image string) error {
	args := []string{"rmi", "-f", "--no-prune", image}
	if f.Kind == containers.RuntimePodman {
		args = []string{"image", "untag", image}
	}
	_, err := f.Run(ctx, "", args...)
	return err
}

// Stats reports that the fake collects no statistics.
func (f *FakeRuntime) Stats(_ context.Context, name string) (*containers.Stats, error) {
	return nil, fmt.Errorf("no statistics for %s", name)
}

// DiskUsage reports that the fake measures no disk usage.
func (f *FakeRuntime) DiskUsage(_ context.Context, name string) (int64, error) {
	return -1, fmt.Errorf("no disk usage for %s", name)
}

// DiskUsageBatch returns no measurements.
func (f *FakeRuntime) DiskUsageBatch(context.Context, []string) (map[string]int64, error) {
	return map[string]int64{}, nil
}

// StatsBatch returns no samples.
func (f *FakeRuntime) StatsBatch(context.Context, []string) (map[string]*containers.Stats, error) {
	return map[string]*containers.Stats{}, nil
}

// WatchStats reports that the fake streams no statistics.
func (f *FakeRuntime) WatchStats(context.Context, []string) (iter.Seq2[containers.StatsSample, error], error) {
	return nil, errors.New("fake runtime streams no statistics")
}

// WatchDieEvents reports that the fake streams no events.
func (f *FakeRuntime) WatchDieEvents(context.Context, string) (iter.Seq2[containers.Event, error], error) {
	return nil, errors.New("fake runtime streams no events")
}

var _ containers.Runtime = (*FakeRuntime)(nil)
