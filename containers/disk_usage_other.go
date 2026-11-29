// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

//go:build !linux

// Makes Linux overlay disk usage unavailable on other client hosts.

package containers

import (
	"context"
	"os/exec"
)

func measureLayer(context.Context, string, func(context.Context, ...string) *exec.Cmd) (int64, bool) {
	return 0, false
}
