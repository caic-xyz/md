// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Tests the image commands Store answers.

package containerstest

import (
	"bytes"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func newTestStore() *Store {
	s := &Store{}
	s.Add(&Image{ID: "sha256:a", Tags: []string{"md-a"}, Labels: map[string]string{"md.image_type": "specialized"}})
	s.Add(&Image{ID: "sha256:b", Labels: map[string]string{"md.image_type": "fork-snapshot"}})
	s.Add(&Image{ID: "sha256:c", Tags: []string{"base:v1", "base:latest"}})
	s.Containers = []Container{{ID: "ctr", Name: "md-c", Image: "base:v1", ImageID: "sha256:c", State: "running"}}
	return s
}

func TestStore(t *testing.T) {
	t.Parallel()
	t.Run("Run", func(t *testing.T) {
		t.Parallel()
		t.Run("valid", func(t *testing.T) {
			t.Parallel()
			for _, tc := range []struct {
				args []string
				want string
			}{
				{[]string{"images", "--format", "{{.Repository}}", "--filter", "label=md.image_type", "--filter", "dangling=false"}, "md-a"},
				{[]string{"images", "--format", "{{.ID}}", "--filter", "label=md.image_type=fork-snapshot", "--filter", "dangling=true"}, "sha256:b"},
				{[]string{"image", "inspect", "--format", `{{.Id}} {{index .Config.Labels "md.image_type"}}`, "md-a", "sha256:b", "base"}, "sha256:a specialized\nsha256:b fork-snapshot\nsha256:c"},
				{[]string{"image", "inspect", "md-a", "--format", "{{.Id}}"}, "sha256:a"},
				{[]string{"ps", "-a", "--no-trunc", "--format", "{{.Image}}"}, "base:v1"},
				{[]string{"ps", "-a", "--quiet", "--no-trunc"}, "ctr"},
				{[]string{"inspect", "--format", "{{.Image}}", "ctr"}, "sha256:c"},
				{[]string{"builder", "prune", "-f", "--build-cache"}, ""},
			} {
				if got, err := newTestStore().Run(tc.args...); err != nil || got != tc.want {
					t.Errorf("Run(%q) = %q, %v; want %q", tc.args, got, err, tc.want)
				}
			}
		})
		t.Run("rmi", func(t *testing.T) {
			t.Parallel()
			s := newTestStore()
			if _, err := s.Run("rmi", "base:v1"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Run("rmi", "base"); err == nil {
				t.Fatal("rmi of the last tag of an image in use succeeded")
			}
			if _, err := s.Run("rmi", "-f", "--no-prune", "base"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Run("rmi", "md-a", "sha256:b"); err != nil {
				t.Fatal(err)
			}
			if len(s.Images) != 1 || s.Images[0].ID != "sha256:c" || len(s.Images[0].Tags) != 0 {
				t.Fatalf("images = %+v, want only the untagged image in use", s.Images)
			}
		})
		t.Run("image_untag", func(t *testing.T) {
			t.Parallel()
			s := newTestStore()
			if _, err := s.Run("image", "untag", "md-a"); err != nil {
				t.Fatal(err)
			}
			if img := s.Image("sha256:a"); img == nil || len(img.Tags) != 0 {
				t.Fatalf("image = %+v, want kept without tags", img)
			}
		})
		t.Run("error", func(t *testing.T) {
			t.Parallel()
			s := newTestStore()
			got, err := s.Run("image", "inspect", "--format", "{{.Id}}", "md-a", "missing")
			if got != "sha256:a" || err == nil || !strings.Contains(err.Error(), "No such image: missing") {
				t.Errorf("inspect with a missing ref = %q, %v; want found image and error", got, err)
			}
			for _, args := range [][]string{{"pull", "debian"}, {"images", "--all"}, {"images", "--filter", "reference=md-*"}} {
				if _, err := s.Run(args...); err == nil || !strings.Contains(err.Error(), "unexpected") {
					t.Errorf("Run(%q) = %v, want unexpected command", args, err)
				}
			}
		})
	})
}

func TestRunFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "store.json")
	if err := newTestStore().SaveFile(path); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := RunFile(path, []string{"rmi", "md-a"}, &stdout, &stderr); code != 0 {
		t.Fatalf("RunFile = %d: %s", code, stderr.String())
	}
	if code := RunFile(path, []string{"rmi", "md-a"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "No such image") {
		t.Fatalf("second RunFile = %d: %s, want missing image", code, stderr.String())
	}
	s, err := LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(s.Images))
	for _, img := range s.Images {
		ids = append(ids, img.ID)
	}
	if want := []string{"sha256:b", "sha256:c"}; !slices.Equal(ids, want) {
		t.Fatalf("images = %v, want %v", ids, want)
	}
}
