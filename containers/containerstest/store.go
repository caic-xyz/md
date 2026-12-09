// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Store answers the image and container commands md issues against fake state.

package containerstest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"
)

// Image is one image in a [Store].
type Image struct {
	// ID is the immutable image ID, such as "sha256:abc".
	ID string `json:"id"`
	// Tags are the references naming the image. An image without tags is
	// dangling.
	Tags []string `json:"tags,omitempty"`
	// RepoDigests are "repository@digest" references of a pulled image.
	RepoDigests []string `json:"repo_digests,omitempty"`
	// Labels are the image configuration labels.
	Labels map[string]string `json:"labels,omitempty"`
	// Architecture is the Linux CPU architecture, such as "amd64".
	Architecture string `json:"architecture,omitempty"`
}

// matches reports whether img passes every label= and dangling= filter.
func (img *Image) matches(filters []string) (bool, error) {
	for _, f := range filters {
		key, value, ok := strings.Cut(f, "=")
		if !ok {
			return false, fmt.Errorf("unexpected filter %q", f)
		}
		switch key {
		case "label":
			k, v, hasValue := strings.Cut(value, "=")
			got, ok := img.Labels[k]
			if !ok || hasValue && got != v {
				return false, nil
			}
		case "dangling":
			if (len(img.Tags) == 0) != (value == "true") {
				return false, nil
			}
		default:
			return false, fmt.Errorf("unexpected filter %q", f)
		}
	}
	return true, nil
}

// Container is one container in a [Store].
type Container struct {
	// ID is the full container ID.
	ID string `json:"id"`
	// Name is the container name, without Docker's leading slash.
	Name string `json:"name"`
	// Image is the reference the container was created from. Empty means
	// ImageID.
	Image string `json:"image,omitempty"`
	// ImageID is the ID of the image the container uses.
	ImageID string `json:"image_id"`
	// State is the container status, such as "running" or "exited".
	State string `json:"state,omitempty"`
}

func (c *Container) imageRef() string {
	if c.Image != "" {
		return c.Image
	}
	return c.ImageID
}

// Store is the image and container state of a fake runtime.
//
// [Store.Run] answers the Docker and Podman image commands md issues; image
// and container IDs are printed as stored, never truncated. The zero value is
// an empty runtime.
type Store struct {
	Images     []Image     `json:"images,omitempty"`
	Containers []Container `json:"containers,omitempty"`
}

// LoadFile reads a Store that [Store.SaveFile] wrote. A missing file is an
// empty Store.
func LoadFile(path string) (*Store, error) {
	s := &Store{}
	data, err := os.ReadFile(path) //nolint:gosec // test state path chosen by the test.
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("parsing fake runtime state %s: %w", path, err)
	}
	return s, nil
}

// SaveFile atomically writes s to path.
func (s *Store) SaveFile(path string) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		return errors.Join(err, os.Remove(f.Name()))
	}
	return nil
}

// Add stores img, replacing the image with the same ID. Its tags move from
// any other image, as a build or docker tag moves them.
func (s *Store) Add(img *Image) {
	for i := range s.Images {
		s.Images[i].Tags = slices.DeleteFunc(s.Images[i].Tags, func(t string) bool {
			return slices.ContainsFunc(img.Tags, func(n string) bool { return sameTag(t, n) })
		})
	}
	if i := slices.IndexFunc(s.Images, func(o Image) bool { return o.ID == img.ID }); i >= 0 {
		s.Images[i] = *img
		return
	}
	s.Images = append(s.Images, *img)
}

// Image returns the image that ref names by ID, tag, or repository digest, or
// nil.
func (s *Store) Image(ref string) *Image {
	for i := range s.Images {
		img := &s.Images[i]
		if img.ID == ref || slices.ContainsFunc(img.Tags, func(t string) bool { return sameTag(t, ref) }) || slices.Contains(img.RepoDigests, ref) {
			return img
		}
	}
	return nil
}

// Container returns the container that ref names by name or ID, or nil.
func (s *Store) Container(ref string) *Container {
	for i := range s.Containers {
		if c := &s.Containers[i]; c.Name == ref || c.ID == ref {
			return c
		}
	}
	return nil
}

// Run executes one runtime command against s and returns its trimmed stdout.
//
// It answers images, image inspect, image untag, rmi, ps, inspect --format,
// and builder prune in the forms both Docker and Podman accept. Any other
// command returns an "unexpected command" error.
func (s *Store) Run(args ...string) (string, error) {
	if len(args) == 0 {
		return "", errors.New("unexpected command: empty")
	}
	switch args[0] {
	case "images":
		return s.images(args)
	case "image":
		if len(args) > 1 {
			switch args[1] {
			case "inspect":
				return s.inspectImages(args)
			case "untag":
				return s.untag(args)
			}
		}
	case "rmi":
		return s.rmi(args)
	case "ps":
		return s.ps(args)
	case "inspect":
		if len(args) > 1 && (args[1] == "--format" || strings.HasPrefix(args[1], "--format=")) {
			return s.inspectContainers(args)
		}
	case "builder":
		if len(args) > 1 && args[1] == "prune" && allFlags(args[2:], "-f", "--force", "--build-cache") {
			return "", nil
		}
	}
	return "", unexpected(args)
}

func (s *Store) images(args []string) (string, error) {
	format := "{{.Repository}}"
	var filters []string
	for i := 1; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--format" && i+1 < len(args):
			i++
			format = args[i]
		case a == "--filter" && i+1 < len(args):
			i++
			filters = append(filters, args[i])
		case a == "-q" || a == "--quiet":
			format = "{{.ID}}"
		case a == "--no-trunc":
		default:
			return "", unexpected(args)
		}
	}
	var rows []any
	for i := range s.Images {
		img := &s.Images[i]
		ok, err := img.matches(filters)
		if err != nil {
			return "", fmt.Errorf("%w: %s", err, strings.Join(args, " "))
		}
		if !ok {
			continue
		}
		if len(img.Tags) == 0 {
			rows = append(rows, imageRow{ID: img.ID, Repository: "<none>", Tag: "<none>"})
		}
		for _, t := range img.Tags {
			repo, tag := splitTag(t)
			rows = append(rows, imageRow{ID: img.ID, Repository: repo, Tag: tag})
		}
	}
	return render(format, rows)
}

// inspectImages prints one line per ref, or a JSON array without --format.
// Like Docker, it reports the images it found even when a ref is missing.
func (s *Store) inspectImages(args []string) (string, error) {
	format, refs, err := formatAndRefs(args, 2)
	if err != nil || len(refs) == 0 {
		return "", unexpected(args)
	}
	var docs []any
	var errs []error
	for _, ref := range refs {
		img := s.Image(ref)
		if img == nil {
			errs = append(errs, fmt.Errorf("Error: No such image: %s", ref)) //nolint:staticcheck // Docker's message.
			continue
		}
		docs = append(docs, imageInspect{
			Id:           img.ID,
			RepoTags:     img.Tags,
			RepoDigests:  img.RepoDigests,
			Os:           "linux",
			Architecture: img.Architecture,
			Config:       imageConfig{Labels: img.Labels},
		})
	}
	out, err := renderDocs(format, docs)
	return out, errors.Join(append(errs, err)...)
}

func (s *Store) inspectContainers(args []string) (string, error) {
	format, refs, err := formatAndRefs(args, 1)
	if err != nil || len(refs) == 0 {
		return "", unexpected(args)
	}
	var docs []any
	var errs []error
	for _, ref := range refs {
		c := s.Container(ref)
		if c == nil {
			errs = append(errs, fmt.Errorf("Error: No such container: %s", ref)) //nolint:staticcheck // Docker's message.
			continue
		}
		docs = append(docs, containerInspect{
			Id:     c.ID,
			Name:   "/" + c.Name,
			Image:  c.ImageID,
			Config: containerConfig{Image: c.imageRef()},
			State:  containerState{Status: c.State},
		})
	}
	out, err := renderDocs(format, docs)
	return out, errors.Join(append(errs, err)...)
}

// rmi removes each ref the way Docker does: a tag shared with other tags only
// untags; an image a container uses is kept, and with -f loses the tag.
func (s *Store) rmi(args []string) (string, error) {
	force := false
	var refs []string
	for _, a := range args[1:] {
		switch a {
		case "-f", "--force":
			force = true
		case "--no-prune":
		default:
			if strings.HasPrefix(a, "-") {
				return "", unexpected(args)
			}
			refs = append(refs, a)
		}
	}
	if len(refs) == 0 {
		return "", unexpected(args)
	}
	var out []string
	var errs []error
	for _, ref := range refs {
		lines, err := s.remove(ref, force)
		out = append(out, lines...)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return strings.Join(out, "\n"), errors.Join(errs...)
}

func (s *Store) remove(ref string, force bool) ([]string, error) {
	img := s.Image(ref)
	if img == nil {
		return nil, fmt.Errorf("Error: No such image: %s", ref) //nolint:staticcheck // Docker's message.
	}
	isTag := slices.ContainsFunc(img.Tags, func(t string) bool { return sameTag(t, ref) })
	inUse := slices.ContainsFunc(s.Containers, func(c Container) bool { return c.ImageID == img.ID })
	switch {
	case isTag && (len(img.Tags) > 1 || inUse && force):
		img.Tags = slices.DeleteFunc(img.Tags, func(t string) bool { return sameTag(t, ref) })
		return []string{"Untagged: " + ref}, nil
	case inUse:
		return nil, fmt.Errorf("Error response from daemon: conflict: unable to remove %s: image is being used by a container", ref) //nolint:staticcheck // Docker's message.
	case !isTag && len(img.Tags) > 1 && !force:
		return nil, fmt.Errorf("Error response from daemon: conflict: unable to delete %s: image is referenced in multiple repositories", ref) //nolint:staticcheck // Docker's message.
	}
	lines := make([]string, 0, len(img.Tags)+1)
	for _, t := range img.Tags {
		lines = append(lines, "Untagged: "+t)
	}
	lines = append(lines, "Deleted: "+img.ID)
	id := img.ID
	s.Images = slices.DeleteFunc(s.Images, func(o Image) bool { return o.ID == id })
	return lines, nil
}

// untag removes tags as podman image untag does; the image stays.
func (s *Store) untag(args []string) (string, error) {
	if len(args) < 3 {
		return "", unexpected(args)
	}
	img := s.Image(args[2])
	if img == nil {
		return "", fmt.Errorf("Error: %s: image not known", args[2]) //nolint:staticcheck // Podman's message.
	}
	if len(args) == 3 && img.ID == args[2] {
		img.Tags = nil
		return "", nil
	}
	for _, ref := range args[2:] {
		if !slices.ContainsFunc(img.Tags, func(t string) bool { return sameTag(t, ref) }) {
			return "", fmt.Errorf("Error: %s: tag not known", ref) //nolint:staticcheck // Podman's message.
		}
		img.Tags = slices.DeleteFunc(img.Tags, func(t string) bool { return sameTag(t, ref) })
	}
	return "", nil
}

func (s *Store) ps(args []string) (string, error) {
	format := "{{.ID}}\t{{.Image}}\t{{.Names}}"
	for i := 1; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--format" && i+1 < len(args):
			i++
			format = args[i]
		case a == "-q" || a == "--quiet":
			format = "{{.ID}}"
		case a == "-a" || a == "--all" || a == "--no-trunc":
		default:
			return "", unexpected(args)
		}
	}
	rows := make([]any, 0, len(s.Containers))
	for i := range s.Containers {
		c := &s.Containers[i]
		rows = append(rows, containerRow{ID: c.ID, Names: c.Name, Image: c.imageRef(), State: c.State})
	}
	return render(format, rows)
}

// RunFile runs one runtime command against the Store saved at path, the way a
// fake runtime executable does: it writes the command output to stdout and
// errors to stderr, saves the resulting state, and returns the process exit
// code.
func RunFile(path string, args []string, stdout, stderr io.Writer) int {
	s, err := LoadFile(path)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	out, runErr := s.Run(args...)
	if out != "" {
		_, _ = fmt.Fprintln(stdout, out)
	}
	if err := s.SaveFile(path); err != nil {
		runErr = errors.Join(runErr, err)
	}
	if runErr != nil {
		_, _ = fmt.Fprintln(stderr, runErr)
		return 1
	}
	return 0
}

// imageRow is one line of an images listing.
type imageRow struct {
	ID         string
	Repository string
	Tag        string
}

// imageInspect is the image inspect document templates and JSON output see.
type imageInspect struct {
	Id           string
	RepoTags     []string
	RepoDigests  []string
	Os           string
	Architecture string
	Config       imageConfig
}

type imageConfig struct {
	Labels map[string]string
}

// containerInspect is the container inspect document templates and JSON
// output see.
type containerInspect struct {
	Id     string
	Name   string
	Image  string
	Config containerConfig
	State  containerState
}

type containerConfig struct {
	Image string
}

type containerState struct {
	Status string
}

// containerRow is one line of a ps listing.
type containerRow struct {
	ID    string
	Names string
	Image string
	State string
}

// formatAndRefs splits the arguments after the first skip ones into the
// --format value and the positional references, accepting --format before
// or after them.
func formatAndRefs(args []string, skip int) (format string, refs []string, err error) {
	for i := skip; i < len(args); i++ {
		switch a := args[i]; {
		case (a == "--format" || a == "-f") && i+1 < len(args):
			i++
			format = args[i]
		case strings.HasPrefix(a, "--format="):
			format = strings.TrimPrefix(a, "--format=")
		case strings.HasPrefix(a, "-"):
			return "", nil, unexpected(args)
		default:
			refs = append(refs, a)
		}
	}
	return format, refs, nil
}

// renderDocs prints docs as a JSON array without a format, as inspect does.
func renderDocs(format string, docs []any) (string, error) {
	if format != "" {
		return render(format, docs)
	}
	if docs == nil {
		docs = []any{}
	}
	data, err := json.Marshal(docs)
	return string(data), err
}

// render executes the Go template format once per value, one line each.
func render(format string, values []any) (string, error) {
	tmpl, err := template.New("format").Funcs(template.FuncMap{"json": func(v any) (string, error) {
		data, err := json.Marshal(v)
		return string(data), err
	}}).Parse(format)
	if err != nil {
		return "", fmt.Errorf("parsing format %q: %w", format, err)
	}
	lines := make([]string, 0, len(values))
	for _, v := range values {
		var b bytes.Buffer
		if err := tmpl.Execute(&b, v); err != nil {
			return strings.Join(lines, "\n"), fmt.Errorf("executing format %q: %w", format, err)
		}
		lines = append(lines, b.String())
	}
	return strings.TrimSpace(strings.Join(lines, "\n")), nil
}

// splitTag returns the repository and tag of reference t, defaulting the tag
// to latest.
func splitTag(t string) (repo, tag string) {
	if i := strings.LastIndex(t, ":"); i > strings.LastIndex(t, "/") {
		return t[:i], t[i+1:]
	}
	return t, "latest"
}

// sameTag reports whether references a and b name the same tag.
func sameTag(a, b string) bool {
	if strings.Contains(a, "@") || strings.Contains(b, "@") {
		return a == b
	}
	ra, ta := splitTag(a)
	rb, tb := splitTag(b)
	return ra == rb && ta == tb
}

func allFlags(args []string, allowed ...string) bool {
	for _, a := range args {
		if !slices.Contains(allowed, a) {
			return false
		}
	}
	return true
}

func unexpected(args []string) error {
	return fmt.Errorf("unexpected command: %s", strings.Join(args, " "))
}
