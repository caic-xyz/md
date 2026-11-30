// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Tests the size bound for Linux writable-layer scans.

package containers

import (
	"bufio"
	"math"
	"strings"
	"testing"
)

func TestCountLayerFiles(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		sc := bufio.NewScanner(strings.NewReader("1:1 1 9223372036854775806\n1:2 1 1\n"))
		if size, ok := countLayerFiles(sc); !ok || size != math.MaxInt64 {
			t.Fatalf("size = %d, ok = %v, want %d", size, ok, int64(math.MaxInt64))
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		sc := bufio.NewScanner(strings.NewReader("1:1 1 9223372036854775807\n1:2 1 1\n"))
		if size, ok := countLayerFiles(sc); ok {
			t.Fatalf("size = %d, want overflow failure", size)
		}
	})
}
