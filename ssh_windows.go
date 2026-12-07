// Copyright 2025 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Windows stubs for SSH ControlMaster socket directory helpers.

package md

import "os"

func controlSocketDir() string {
	return os.TempDir()
}

func ensureControlSocketDir(string) error {
	return nil
}

func validateControlSocketDir(string, os.FileInfo) error {
	return nil
}
