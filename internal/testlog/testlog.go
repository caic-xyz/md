// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Package testlog gives each test a logger that writes to its own output.
package testlog

import (
	"log/slog"
	"testing"
	"time"
)

var start = time.Now()

// New returns a debug-level logger over t.Output(), so its lines show beside
// the test that wrote them and a goroutine that logs after the test ends fails
// it.
func New(t testing.TB) *slog.Logger {
	return slog.New(slog.NewTextHandler(t.Output(), Options()))
}

// Options returns debug-level handler options that replace timestamps with
// milliseconds since package init.
func Options() *slog.HandlerOptions {
	return &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Int64("ms", time.Since(start).Milliseconds())
			}
			return a
		},
	}
}
