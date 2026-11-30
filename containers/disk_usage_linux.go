// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Measures Linux overlay upper directories, using the caller’s filesystem namespace.

package containers

import (
	"bufio"
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func measureLayer(ctx context.Context, path string, find func(context.Context, ...string) *exec.Cmd) (int64, bool) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) != "diff" {
		return 0, false
	}
	// Count apparent file bytes, including symlinks and sparse files. Find
	// avoids following symlinks, and churn during the scan can remove entries.
	args := []string{path, "-xdev", "-ignore_readdir_race", "-mindepth", "1", "!", "-type", "d", "-printf", "%D:%i %n %s\n"}
	cmd := find(ctx, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, false
	}
	if err := cmd.Start(); err != nil {
		return 0, false
	}
	sz, ok := countLayerFiles(bufio.NewScanner(stdout))
	if !ok {
		_ = cmd.Cancel()
	}
	err = cmd.Wait()
	return sz, ok && err == nil
}

func countLayerFiles(sc *bufio.Scanner) (int64, bool) {
	var size int64
	var seen map[string]struct{}
	for sc.Scan() {
		id, rest, _ := strings.Cut(sc.Text(), " ")
		links, value, ok := strings.Cut(rest, " ")
		n, err := strconv.ParseInt(value, 10, 64)
		if !ok || err != nil || n < 0 {
			return 0, false
		}
		if links != "1" {
			if _, exists := seen[id]; exists {
				continue
			}
			if seen == nil {
				seen = make(map[string]struct{})
			}
			seen[id] = struct{}{}
		}
		if n > math.MaxInt64-size {
			return 0, false
		}
		size += n
	}
	return size, sc.Err() == nil
}
