// Copyright 2026 Marc-Antoine Ruel. All Rights Reserved. Use of this
// source code is governed by the Apache v2 license that can be found in the
// LICENSE file.

// Tests for container runtime creation and shared helpers.

package containers

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/caic-xyz/md/internal/logtest"
)

const fakeBaseRunEnv = "MD_TEST_FAKE_BASE_RUN"

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeBaseRunEnv); mode != "" {
		_, _ = fmt.Fprintln(os.Stdout, "  runtime output  ")
		if mode == "error" || mode == "echo-error" {
			_, _ = fmt.Fprintln(os.Stderr, "  runtime unavailable  ")
			if mode == "echo-error" {
				_, _ = fmt.Fprintln(os.Stderr, strings.Join(os.Args, " "))
			}
			os.Exit(23)
		}
		os.Exit(0)
	}
	if want := os.Getenv("MD_TEST_REMOVE_ARGS"); want != "" {
		if got := strings.Join(os.Args[1:], " "); got != want {
			_, _ = fmt.Fprintf(os.Stderr, "removal arguments = %q, want %q\n", got, want)
			os.Exit(2)
		}
		if os.Getenv("MD_TEST_REMOVE_ERROR") != "" {
			_, _ = fmt.Fprintln(os.Stderr, "removal failed")
			os.Exit(1)
		}
		os.Exit(0)
	}
	if os.Getenv("MD_TEST_BATCH") != "" {
		var output, failure string
		args := strings.Join(os.Args[1:], " ")
		switch {
		case args == "stats --no-stream --no-trunc --format {{json .}} task other":
			output, failure = os.Getenv("MD_TEST_BATCH_STATS"), os.Getenv("MD_TEST_BATCH_STATS_ERROR")
		case args == "context inspect --format {{.Name}}\t{{.Endpoints.docker.Host}}":
			output, failure = os.Getenv("MD_TEST_BATCH_ENDPOINT"), os.Getenv("MD_TEST_BATCH_ENDPOINT_ERROR")
			if output == "" {
				output = "default\tunix:///var/run/docker.sock"
			}
		case strings.HasPrefix(args, `container inspect --format {"Id":{{json .Id}},"Name":{{json .Name}},"GraphDriver":{{json .GraphDriver}}} -- `),
			strings.HasPrefix(args, `container inspect --format {"Id":{{json .ID}},"Name":{{json .Name}},"GraphDriver":{{json .GraphDriver}}} -- `):
			output, failure = os.Getenv("MD_TEST_BATCH_INSPECT"), os.Getenv("MD_TEST_BATCH_INSPECT_ERROR")
		case args == `--remote=false container inspect --format {"Id":{{json .ID}},"Name":{{json .Name}},"GraphDriver":{{json .GraphDriver}}} -- id-other`:
			output = os.Getenv("MD_TEST_BATCH_LAYER")
		case strings.HasPrefix(args, `container inspect --size --format {"Id":{{json .Id}},"Name":{{json .Name}},"SizeRw":{{json .SizeRw}}} -- `),
			strings.HasPrefix(args, `container inspect --size --format {"Id":{{json .ID}},"Name":{{json .Name}},"SizeRw":{{json .SizeRw}}} -- `):
			output, failure = os.Getenv("MD_TEST_BATCH_SIZE"), os.Getenv("MD_TEST_BATCH_SIZE_ERROR")
			names := strings.Join(os.Args[7:], " ")
			if want := os.Getenv("MD_TEST_BATCH_SIZE_NAMES"); want != "" && want != names {
				_, _ = fmt.Fprintf(os.Stderr, "size inspect names = %q, want %q\n", names, want)
				os.Exit(2)
			}
			if os.Getenv("MD_TEST_BATCH_SIZE_ABORT") != "" && names != "other" {
				output, failure = "", "1"
			}
		default:
			if len(os.Args) > 4 && slices.Equal(os.Args[1:4], []string{"--remote=false", "unshare", "find"}) {
				cmd := exec.CommandContext(context.Background(), "find", os.Args[4:]...) //nolint:gosec // Executes the test fixture arguments.
				cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
				if err := cmd.Run(); err != nil {
					os.Exit(1)
				}
				os.Exit(0)
			}
			_, _ = fmt.Fprintln(os.Stderr, "unexpected arguments:", os.Args[1:])
			os.Exit(2)
		}
		_, _ = fmt.Fprint(os.Stdout, output)
		if failure != "" {
			_, _ = fmt.Fprintln(os.Stderr, "runtime unavailable")
			os.Exit(1)
		}
		os.Exit(0)
	}
	if output := os.Getenv("MD_TEST_STATS_JSON"); output != "" {
		if strings.Join(os.Args[1:], " ") != "stats --no-trunc --format {{json .}} task other" {
			os.Exit(2)
		}
		_, _ = fmt.Fprintln(os.Stdout, output)
		os.Exit(0)
	}
	if output := os.Getenv("MD_TEST_INFO_JSON"); output != "" {
		if strings.Join(os.Args[1:], " ") != "info --format {{json .}}" {
			os.Exit(2)
		}
		if output == "error" {
			_, _ = fmt.Fprintln(os.Stderr, "runtime unavailable")
			os.Exit(1)
		}
		_, _ = fmt.Fprintln(os.Stdout, output)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestRuntime(t *testing.T) {
	t.Parallel()
	t.Run("RemoveContainer", func(t *testing.T) {
		t.Parallel()
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ name, args string }{
			{"docker", "rm -f -v task"},
			{"podman", "rm -f -v --time 0 task"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				makeRuntime := func(env []string) Runtime {
					if tc.name == "podman" {
						return newPodman(exe, logtest.New(t), env)
					}
					return newDocker(exe, logtest.New(t), env)
				}
				t.Run("valid", func(t *testing.T) {
					t.Parallel()
					r := makeRuntime([]string{"MD_TEST_REMOVE_ARGS=" + tc.args})
					if err := r.RemoveContainer(t.Context(), "task"); err != nil {
						t.Fatal(err)
					}
				})
				t.Run("error", func(t *testing.T) {
					t.Parallel()
					r := makeRuntime([]string{"MD_TEST_REMOVE_ARGS=" + tc.args, "MD_TEST_REMOVE_ERROR=1"})
					if err := r.RemoveContainer(t.Context(), "task"); err == nil {
						t.Fatal("removal failure was hidden")
					}
				})
			})
		}
	})
}

func TestBase(t *testing.T) {
	t.Parallel()
	t.Run("StatsBatch", func(t *testing.T) {
		t.Parallel()
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		for _, runtime := range []string{"docker", "podman"} {
			t.Run(runtime, func(t *testing.T) {
				t.Parallel()
				other := `{"Name":"other","CPU":2}`
				unavailable := `{"Name":"task","CPU":"--"}`
				if runtime == "docker" {
					other = `{"Name":"other","CPUPerc":"2%","MemUsage":"1MiB / 1GiB","MemPerc":"1%","PIDs":"1","NetIO":"0B / 0B","BlockIO":"0B / 0B"}`
					unavailable = `{"Name":"task","CPUPerc":"--"}`
				}
				path := filepath.Join(t.TempDir(), "diff")
				var wantDisk int64 = 58
				if goruntime.GOOS == "linux" {
					wantDisk = 42
					if err := os.Mkdir(path, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(path, "file"), make([]byte, 42), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Link(filepath.Join(path, "file"), filepath.Join(path, "linked")); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(filepath.Dir(path), "lower"), make([]byte, 99), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				layer := fmt.Sprintf(`{"Id":"id-other","Name":"/other","GraphDriver":{"Name":"overlay","Data":{"UpperDir":%q}}}`, path)
				const taskSize = `{"Id":"id-task","Name":"task","SizeRw":0}`
				const otherSize = `{"Id":"id-other","Name":"/other","SizeRw":58}`
				sizes, sizeNames := taskSize, "task"
				if goruntime.GOOS != "linux" {
					sizes, sizeNames = taskSize+"\n"+otherSize, "task other"
				}
				runtimeExe := namedTestExecutable(t, exe, runtime)
				newRuntime := func(env []string) Runtime {
					if runtime == "docker" {
						return newDocker(runtimeExe, logtest.New(t), env)
					}
					return newPodman(runtimeExe, logtest.New(t), env)
				}
				run := func(t *testing.T, stats, inspect string, extra ...string) (map[string]*Stats, error) {
					env := make([]string, 0, 6+len(extra))
					env = append(env, "MD_TEST_BATCH=1", "MD_TEST_BATCH_STATS="+stats, "MD_TEST_BATCH_INSPECT="+inspect,
						"MD_TEST_BATCH_LAYER="+layer, "MD_TEST_BATCH_SIZE="+sizes, "MD_TEST_BATCH_SIZE_NAMES="+sizeNames)
					return newRuntime(append(env, extra...)).StatsBatch(t.Context(), []string{"task", "other"})
				}
				t.Run("single_disk_usage", func(t *testing.T) {
					t.Parallel()
					env := []string{"MD_TEST_BATCH=1", "MD_TEST_BATCH_INSPECT=" + layer, "MD_TEST_BATCH_LAYER=" + layer}
					if goruntime.GOOS != "linux" {
						env = append(env, "MD_TEST_BATCH_SIZE="+otherSize)
					}
					r := newRuntime(env)
					if sz, err := r.DiskUsage(t.Context(), "id-ot"); sz != wantDisk || err != nil {
						t.Fatalf("size = %d, error = %v, want %d", sz, err, wantDisk)
					}
				})
				t.Run("remote_disk_usage", func(t *testing.T) {
					t.Parallel()
					r := newRuntime([]string{"MD_TEST_BATCH=1", "MD_TEST_BATCH_ENDPOINT=remote\tssh://remote", "MD_TEST_BATCH_INSPECT=" + layer,
						"MD_TEST_BATCH_SIZE=" + otherSize, "MD_TEST_BATCH_SIZE_NAMES=id-ot"})
					if sz, err := r.DiskUsage(t.Context(), "id-ot"); sz != 58 || err != nil {
						t.Fatalf("size = %d, error = %v, want runtime size 58", sz, err)
					}
				})
				t.Run("unsupported_layer", func(t *testing.T) {
					t.Parallel()
					layer := strings.Replace(layer, strconv.Quote(path), strconv.Quote(filepath.Join(filepath.Dir(path), "fs")), 1)
					r := newRuntime([]string{"MD_TEST_BATCH=1", "MD_TEST_BATCH_INSPECT=" + layer, "MD_TEST_BATCH_LAYER=" + layer, "MD_TEST_BATCH_SIZE=" + otherSize})
					if sz, err := r.DiskUsage(t.Context(), "id-ot"); sz != 58 || err != nil {
						t.Fatalf("size = %d, error = %v, want runtime size 58", sz, err)
					}
				})
				t.Run("unreadable_layer", func(t *testing.T) {
					t.Parallel()
					layer := strings.Replace(layer, strconv.Quote(path), strconv.Quote(filepath.Join(t.TempDir(), "diff")), 1)
					r := newRuntime([]string{"MD_TEST_BATCH=1", "MD_TEST_BATCH_INSPECT=" + layer, "MD_TEST_BATCH_LAYER=" + layer, "MD_TEST_BATCH_SIZE=" + otherSize})
					if sz, err := r.DiskUsage(t.Context(), "id-ot"); sz != 58 || err != nil {
						t.Fatalf("size = %d, error = %v, want runtime size 58", sz, err)
					}
				})
				if runtime == "docker" && goruntime.GOOS == "linux" {
					t.Run("desktop_disk_usage", func(t *testing.T) {
						t.Parallel()
						r := newRuntime([]string{"MD_TEST_BATCH=1", "MD_TEST_BATCH_ENDPOINT=desktop-linux\tunix:///docker.sock",
							"MD_TEST_BATCH_INSPECT=" + layer, "MD_TEST_BATCH_SIZE=" + otherSize})
						if sz, err := r.DiskUsage(t.Context(), "id-ot"); sz != 58 || err != nil {
							t.Fatalf("size = %d, error = %v, want runtime size 58", sz, err)
						}
					})
					t.Run("context_error", func(t *testing.T) {
						t.Parallel()
						r := newRuntime([]string{"MD_TEST_BATCH=1", "MD_TEST_BATCH_ENDPOINT_ERROR=1", "MD_TEST_BATCH_SIZE=" + otherSize})
						if sz, err := r.DiskUsage(t.Context(), "id-ot"); sz != 58 || err != nil {
							t.Fatalf("size = %d, error = %v, want runtime size 58", sz, err)
						}
					})
					if os.Geteuid() != 0 {
						t.Run("permission_denied", func(t *testing.T) {
							t.Parallel()
							dir := filepath.Join(t.TempDir(), "diff")
							if err := os.Mkdir(dir, 0o000); err != nil {
								t.Fatal(err)
							}
							layer := strings.Replace(layer, strconv.Quote(path), strconv.Quote(dir), 1)
							r := newRuntime([]string{"MD_TEST_BATCH=1", "MD_TEST_BATCH_INSPECT=" + layer, "MD_TEST_BATCH_SIZE=" + otherSize})
							if sz, err := r.DiskUsage(t.Context(), "id-ot"); sz != 58 || err != nil {
								t.Fatalf("size = %d, error = %v, want runtime size 58", sz, err)
							}
						})
					}
				}
				if runtime == "podman" {
					t.Run("batch_abort", func(t *testing.T) {
						t.Parallel()
						r := newRuntime([]string{"MD_TEST_BATCH=1", "MD_TEST_BATCH_SIZE_ABORT=1", "MD_TEST_BATCH_SIZE=" + otherSize})
						got, err := r.DiskUsageBatch(t.Context(), []string{"task", "other"})
						if err == nil || !strings.Contains(err.Error(), `writable layer size unavailable for "task"`) {
							t.Fatalf("error = %v, want task measurement failure", err)
						}
						if len(got) != 1 || got["other"] != 58 {
							t.Fatalf("sizes = %v, want other=58", got)
						}
					})
				}
				t.Run("invalid_sizes", func(t *testing.T) {
					t.Parallel()
					r := newRuntime([]string{"MD_TEST_BATCH=1", "MD_TEST_BATCH_SIZE=" + taskSize + "\n" +
						`{"Id":"id-other","Name":"other","SizeRw":-1}` + "\n" +
						`{"Id":"id-extra","Name":"extra","SizeRw":null}`, "MD_TEST_BATCH_SIZE_ERROR=1"})
					got, err := r.DiskUsageBatch(t.Context(), []string{"task", "other", "extra", "missing"})
					if err == nil {
						t.Fatal("missing sizes were hidden")
					}
					for _, name := range []string{"other", "extra", "missing"} {
						if !strings.Contains(err.Error(), strconv.Quote(name)) {
							t.Errorf("error = %v, want %q", err, name)
						}
					}
					if sz, ok := got["task"]; len(got) != 1 || !ok || sz != 0 {
						t.Fatalf("sizes = %v, want task=0", got)
					}
				})
				t.Run("valid", func(t *testing.T) {
					t.Parallel()
					for _, tc := range []struct {
						name, stats, inspect string
						count                int
						disk                 int64
					}{
						{name: "healthy", stats: other, inspect: layer, count: 1, disk: wantDisk},
						{name: "no_samples", inspect: layer},
					} {
						t.Run(tc.name, func(t *testing.T) {
							t.Parallel()
							got, err := run(t, tc.stats, tc.inspect)
							if err != nil {
								t.Fatal(err)
							}
							if len(got) != tc.count {
								t.Fatalf("samples = %+v, want %d", got, tc.count)
							}
							if tc.count > 0 && (got["other"] == nil || got["other"].CPUPerc != 2 || got["other"].DiskUsed != tc.disk) {
								t.Fatalf("other = %+v, want CPU 2 and disk %d", got["other"], tc.disk)
							}
						})
					}
				})
				t.Run("error", func(t *testing.T) {
					t.Parallel()
					for _, tc := range []struct {
						name, stats, inspect, errorText string
						disk                            int64
						env                             []string
					}{
						{name: "unavailable", stats: unavailable + "\n" + other, inspect: layer, errorText: runtime + " stats: container stats unavailable", disk: wantDisk},
						{name: "malformed_stats", stats: "{bad}\n" + other, inspect: layer, errorText: runtime + " stats:", disk: wantDisk},
						{name: "stats_command", stats: other, inspect: layer, errorText: runtime + " stats:", disk: wantDisk,
							env: []string{"MD_TEST_BATCH_STATS_ERROR=1"}},
						{name: "inspect_command", stats: other, errorText: runtime + " container inspect", disk: -1,
							env: []string{"MD_TEST_BATCH_SIZE_NAMES=task other", "MD_TEST_BATCH_SIZE=" + taskSize, "MD_TEST_BATCH_SIZE_ERROR=1"}},
						{name: "partial_disk", stats: other, inspect: layer, errorText: `writable layer size unavailable for "task"`, disk: wantDisk,
							env: []string{"MD_TEST_BATCH_SIZE=" + otherSize}},
					} {
						t.Run(tc.name, func(t *testing.T) {
							t.Parallel()
							got, err := run(t, tc.stats, tc.inspect, tc.env...)
							if err == nil || !strings.Contains(err.Error(), tc.errorText) {
								t.Fatalf("error = %v, want %s", err, tc.errorText)
							}
							if len(got) != 1 || got["other"] == nil || got["other"].CPUPerc != 2 || got["other"].DiskUsed != tc.disk {
								t.Fatalf("samples = %+v, other = %+v; want only healthy other with disk %d", got, got["other"], tc.disk)
							}
						})
					}
				})
			})
		}
	})
	t.Run("WatchStats", func(t *testing.T) {
		t.Parallel()
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		fixtures := []struct {
			name, runtime, unavailable, other, recovered, malformed, errorText string
		}{
			{
				name: "docker", runtime: "docker",
				unavailable: `{"Name":"task","CPUPerc":"--","MemUsage":"-- / --","MemPerc":"--","PIDs":"--","NetIO":"--","BlockIO":"--"}`,
				other:       `{"Name":"other","CPUPerc":"2.00%","MemUsage":"1MiB / 1GiB","MemPerc":"0.10%","PIDs":"1","NetIO":"0B / 0B","BlockIO":"0B / 0B"}`,
				recovered:   `{"Name":"task","CPUPerc":"3.00%","MemUsage":"2MiB / 1GiB","MemPerc":"0.20%","PIDs":"2","NetIO":"0B / 0B","BlockIO":"0B / 0B"}`,
				malformed:   `{"Name":"task","CPUPerc":"bad%"}`, errorText: "parsing CPU%",
			},
			{
				name: "podman_raw", runtime: "podman",
				unavailable: `{"Name":"task","CPU":"--"}`,
				other:       `{"Name":"other","CPU":2}`, recovered: `{"Name":"task","CPU":3}`,
				malformed: `{"Name":"task","CPU":"bad%"}`, errorText: "parsing Podman stats JSON",
			},
			{
				name: "podman_formatted", runtime: "podman",
				unavailable: `{"name":"task","cpu_percent":"--","mem_usage":"-- / --","mem_percent":"--","pids":"--"}`,
				other:       `{"Name":"other","CPU":2}`, recovered: `{"Name":"task","CPU":3}`,
				malformed: `{"name":"task","cpu_percent":"2.00%"}`, errorText: "parsing Podman stats JSON",
			},
		}
		collect := func(t *testing.T, runtime string, lines []string) ([]StatsSample, error) {
			var r Runtime
			env := []string{"MD_TEST_STATS_JSON=" + strings.Join(lines, "\n")}
			if runtime == "podman" {
				r = newPodman(exe, logtest.New(t), env)
			} else {
				r = newDocker(exe, logtest.New(t), env)
			}
			seq, err := r.WatchStats(t.Context(), []string{"task", "other"})
			if err != nil {
				t.Fatal(err)
			}
			var samples []StatsSample
			for sample, err := range seq {
				if err != nil {
					return samples, err
				}
				samples = append(samples, sample)
			}
			return samples, nil
		}
		checkSamples := func(t *testing.T, samples []StatsSample) {
			if len(samples) != 2 {
				t.Fatalf("samples = %+v; want two available samples", samples)
			}
			if samples[0].Name != "other" || samples[0].Stats.CPUPerc != 2 || samples[1].Name != "task" || samples[1].Stats.CPUPerc != 3 {
				t.Fatalf("unexpected samples: %+v", samples)
			}
		}
		t.Run("valid", func(t *testing.T) {
			t.Parallel()
			for _, tc := range fixtures {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					samples, err := collect(t, tc.runtime, []string{tc.unavailable, tc.other, tc.unavailable, tc.recovered})
					if err != nil {
						t.Fatal(err)
					}
					checkSamples(t, samples)
				})
			}
		})
		t.Run("error", func(t *testing.T) {
			t.Parallel()
			for _, tc := range fixtures {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					samples, err := collect(t, tc.runtime, []string{tc.unavailable, tc.other, tc.recovered, tc.malformed})
					if err == nil || !strings.Contains(err.Error(), tc.errorText) {
						t.Fatalf("error = %v, want %s", err, tc.errorText)
					}
					checkSamples(t, samples)
				})
			}
		})
	})
	t.Run("Run", func(t *testing.T) {
		t.Parallel()

		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		var log bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
		runtime := newDocker(executable, logger, []string{fakeBaseRunEnv + "=success"})
		out, err := runtime.Run(t.Context(), "", "--password", "runtime-secret")
		if err != nil {
			t.Fatal(err)
		}
		if out != "runtime output" {
			t.Fatalf("Run output = %q, want trimmed runtime output", out)
		}
		if strings.Contains(log.String(), "runtime-secret") || !strings.Contains(log.String(), "<redacted>") {
			t.Fatalf("Run log did not redact sensitive arguments: %s", log.String())
		}

		runtime = newDocker(executable, logtest.New(t), []string{fakeBaseRunEnv + "=error"})
		_, err = runtime.Run(t.Context(), "")
		if err == nil || !strings.Contains(err.Error(), "exit status 23") || !strings.Contains(err.Error(), "runtime unavailable") {
			t.Fatalf("Run error = %v, want exit status and trimmed stderr", err)
		}
		if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 23 {
			t.Fatalf("Run error = %v, want wrapped exit status 23", err)
		}

		runtime = newDocker(executable, logtest.New(t), []string{fakeBaseRunEnv + "=echo-error"})
		_, err = runtime.Run(t.Context(), "", "--password", "runtime-secret", "--env", "API_TOKEN=assignment-secret")
		if err == nil || strings.Contains(err.Error(), "runtime-secret") || strings.Contains(err.Error(), "assignment-secret") || !strings.Contains(err.Error(), "<redacted>") {
			t.Fatalf("Run error leaked sensitive arguments: %v", err)
		}
	})
}

func TestInfo(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, runtime, output string
		want                  Info
		err                   string
	}{
		{name: "docker_native", runtime: "docker", output: `{"NCPU":14,"MemTotal":17179869184,"MemoryLimit":true,"OperatingSystem":"Debian GNU/Linux"}`, want: Info{CPUs: 14, MemTotal: 17179869184, MemoryLimit: true}},
		{name: "docker_desktop", runtime: "docker", output: `{"NCPU":14,"OperatingSystem":"Docker Desktop","SecurityOptions":["name=seccomp,profile=builtin"]}`, want: Info{CPUs: 14, DockerDesktop: true}},
		{name: "docker_rootless", runtime: "docker", output: `{"NCPU":1,"SecurityOptions":["name=rootless","name=seccomp"]}`, want: Info{CPUs: 1, Rootless: true}},
		{name: "podman_rootless", runtime: "podman", output: `{"host":{"cpus":8,"security":{"rootless":true}}}`, want: Info{CPUs: 8, Rootless: true}},
		{name: "podman_rootful", runtime: "podman", output: `{"host":{"cpus":4,"memTotal":8589934592,"cgroupControllers":["memory","pids"],"cgroupVersion":"v2","security":{"rootless":false}}}`, want: Info{CPUs: 4, MemTotal: 8589934592, MemoryLimit: true}},
		{name: "podman_rootless_v1", runtime: "podman", output: `{"host":{"cpus":4,"cgroupControllers":["memory"],"cgroupVersion":"v1","security":{"rootless":true}}}`, want: Info{CPUs: 4, Rootless: true}},
		{name: "podman_rootless_v2", runtime: "podman", output: `{"host":{"cpus":4,"cgroupControllers":["memory"],"cgroupVersion":"v2","security":{"rootless":true}}}`, want: Info{CPUs: 4, Rootless: true, MemoryLimit: true}},
		{name: "missing_cpus", runtime: "docker", output: `{}`, err: "invalid runtime CPU count"},
		{name: "negative_cpus", runtime: "podman", output: `{"host":{"cpus":-1}}`, err: "invalid runtime CPU count"},
		{name: "invalid_json", runtime: "docker", output: `invalid`, err: "parsing runtime server info"},
		{name: "podman_invalid_json", runtime: "podman", output: `invalid`, err: "parsing runtime server info"},
		{name: "unavailable", runtime: "docker", output: `error`, err: "runtime unavailable"},
		{name: "podman_unavailable", runtime: "podman", output: `error`, err: "runtime unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := []string{"MD_TEST_INFO_JSON=" + tc.output}
			var r Runtime
			switch tc.runtime {
			case "docker":
				r = newDocker(exe, logtest.New(t), env)
			case "podman":
				r = newPodman(exe, logtest.New(t), env)
			}
			got, err := r.Info(t.Context())
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("Info error = %v, want %s", err, tc.err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("Info = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestRuntimeName(t *testing.T) {
	t.Parallel()
	t.Run("Set", func(t *testing.T) {
		t.Parallel()
		t.Run("valid", func(t *testing.T) {
			t.Parallel()
			for _, want := range []RuntimeName{RuntimeAuto, RuntimeDocker, RuntimePodman} {
				var got RuntimeName
				if err := got.Set(want.String()); err != nil {
					t.Fatalf("Set(%q): %v", want, err)
				}
				if got != want {
					t.Fatalf("Set(%q) = %q, want %q", want, got, want)
				}
			}
		})
		t.Run("error", func(t *testing.T) {
			t.Parallel()
			got := RuntimeDocker
			if err := got.Set("invalid"); err == nil || !strings.Contains(err.Error(), "invalid runtime") {
				t.Fatalf("Set(invalid) error = %v, want invalid runtime", err)
			}
			if got != RuntimeDocker {
				t.Fatalf("runtime changed to %q after invalid Set", got)
			}
		})
	})
	t.Run("Valid", func(t *testing.T) {
		t.Parallel()
		t.Run("valid", func(t *testing.T) {
			t.Parallel()
			for _, rt := range []RuntimeName{RuntimeAuto, RuntimeDocker, RuntimePodman} {
				if !rt.Valid() {
					t.Errorf("%q.Valid() = false, want true", rt)
				}
			}
		})
		t.Run("error", func(t *testing.T) {
			t.Parallel()
			invalid := RuntimeName("invalid")
			if invalid.Valid() {
				t.Error("invalid.Valid() = true, want false")
			}
		})
	})
}

// namedTestExecutable reuses the test binary under a runtime CLI name.
func namedTestExecutable(t *testing.T, exe, name string) string {
	if goruntime.GOOS == "windows" {
		name += ".exe"
	}
	dst := filepath.Join(t.TempDir(), name)
	if goruntime.GOOS != "windows" {
		if err := os.Link(exe, dst); err == nil {
			return dst
		}
	}
	data, err := os.ReadFile(exe) //nolint:gosec // exe is the running test binary.
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o700); err != nil { //nolint:gosec // The private fake CLI must be executable.
		t.Fatal(err)
	}
	return dst
}

func TestDiscover(t *testing.T) {
	t.Parallel()
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		logger := logtest.New(t)
		t.Run("nil_logger", func(t *testing.T) {
			t.Parallel()
			if got, err := Discover(t.Context(), nil, DiscoverOptions{}); err == nil || len(got) != 0 {
				t.Fatalf("Discover(nil logger) = %v, %v; want error", got, err)
			}
		})
		for _, tc := range []struct {
			opts DiscoverOptions
			want string
		}{
			{DiscoverOptions{Name: "nerdctl"}, "unsupported container runtime"},
			{DiscoverOptions{Executable: "docker"}, "requires an explicit runtime name"},
			{DiscoverOptions{Name: RuntimeDocker, Executable: exe}, "must match docker"},
			{DiscoverOptions{
				Name: RuntimeDocker, Executable: namedTestExecutable(t, exe, "docker"), Env: []string{"DOCKER_BUILDKIT=0"},
			}, "unset DOCKER_BUILDKIT"},
		} {
			got, err := Discover(t.Context(), logger, tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(got) != 0 {
				t.Errorf("Discover(%+v) = %v, %v; want %q and no runtimes", tc.opts, got, err, tc.want)
			}
		}
	})
}

func TestEnvWithOverrides(t *testing.T) {
	t.Parallel()
	got := EnvWithOverrides(
		[]string{"HOME=/real", "PATH=/bin", "KEEP=1"},
		[]string{"HOME=/tmp/md", "XDG_CONFIG_HOME=/tmp/md/.config"},
	)

	counts := map[string]int{}
	values := map[string]string{}
	for _, kv := range got {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		counts[k]++
		values[k] = v
	}
	if counts["HOME"] != 1 {
		t.Fatalf("HOME count = %d, want 1 in %v", counts["HOME"], got)
	}
	if values["HOME"] != "/tmp/md" {
		t.Fatalf("HOME = %q, want /tmp/md", values["HOME"])
	}
	if values["PATH"] != "/bin" {
		t.Fatalf("PATH = %q, want /bin", values["PATH"])
	}
	if values["XDG_CONFIG_HOME"] != "/tmp/md/.config" {
		t.Fatalf("XDG_CONFIG_HOME = %q, want /tmp/md/.config", values["XDG_CONFIG_HOME"])
	}
}

func TestParseEvent(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			in   string
			want Event
		}{
			{
				name: "docker",
				in:   `{"Actor":{"Attributes":{"name":"md-docker","image":"img"}}}`,
				want: Event{Name: "md-docker", Attributes: map[string]string{"image": "img"}},
			},
			{
				name: "podman",
				in:   `{"Name":"md-podman","Attributes":{"image":"img"}}`,
				want: Event{Name: "md-podman", Attributes: map[string]string{"image": "img"}},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				ev, ok := parseEvent([]byte(tt.in))
				if !ok {
					t.Fatal("parseEvent returned ok=false")
				}
				if ev.Name != tt.want.Name || ev.Attributes["image"] != tt.want.Attributes["image"] {
					t.Fatalf("event = %+v, want %+v", ev, tt.want)
				}
			})
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		if _, ok := parseEvent([]byte(`{"Attributes":{"image":"img"}}`)); ok {
			t.Fatal("parseEvent ok=true, want false")
		}
	})
}

func TestParseImageArchitecture(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			raw  string
			want string
		}{
			{`[{"ImageManifestDescriptor":{"platform":{"architecture":"amd64","os":"linux"}}}]`, "amd64"},
			{`[{"Architecture":"arm64","Os":"linux"}]`, "arm64"},
			{`[{}]`, ""},
			{`[{"ImageManifestDescriptor":{"platform":{"architecture":"amd64","os":"windows"}}}]`, ""},
			{`[{"Architecture":"amd64","Os":"windows"}]`, ""},
		}
		for _, tt := range tests {
			got, err := parseImageArchitecture([]byte(tt.raw))
			if err != nil {
				t.Errorf("parseImageArchitecture(%s): %v", tt.raw, err)
				continue
			}
			if got != tt.want {
				t.Errorf("parseImageArchitecture(%s) = %q, want %q", tt.raw, got, tt.want)
			}
		}
	})

	t.Run("error", func(t *testing.T) {
		t.Parallel()
		if _, err := parseImageArchitecture([]byte(`{bad}`)); err == nil {
			t.Fatal("expected JSON parse error")
		}
	})
}

func TestHasExplicitRegistry(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		for _, image := range []string{"docker.io/library/ubuntu:latest", "ghcr.io/caic-xyz/md-user:latest", "localhost/md-user:latest", "localhost:5000/md-user:latest"} {
			if !hasExplicitRegistry(image) {
				t.Errorf("hasExplicitRegistry(%q) = false, want true", image)
			}
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		for _, image := range []string{"ubuntu:latest", "md-user-local", "myteam/image:latest"} {
			if hasExplicitRegistry(image) {
				t.Errorf("hasExplicitRegistry(%q) = true, want false", image)
			}
		}
	})
}

func TestStatsUnavailable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		parse  statsParser
		line   string
		fields []string
	}{
		{
			name: "docker", parse: parseDockerStats,
			line:   `{"Name":"task","CPUPerc":"1%","MemUsage":"1MiB / 1GiB","MemPerc":"1%","PIDs":"1","NetIO":"1kB / 2kB","BlockIO":"3kB / 4kB"}`,
			fields: []string{"BlockIO", "CPUPerc", "MemPerc", "MemUsage", "NetIO", "PIDs"},
		},
		{
			name: "podman", parse: parsePodmanStats,
			line:   `{"Name":"task","CPU":1,"MemUsage":1024,"MemLimit":2048,"MemPerc":50,"PIDs":1,"Network":{"eth0":{"RxBytes":1,"TxBytes":2}},"BlockInput":3,"BlockOutput":4}`,
			fields: []string{"BlockInput", "BlockOutput", "CPU", "MemLimit", "MemPerc", "MemUsage", "PIDs", "cpu_percent"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, field := range tc.fields {
				t.Run(field, func(t *testing.T) {
					t.Parallel()
					var record map[string]any
					if err := json.Unmarshal([]byte(tc.line), &record); err != nil {
						t.Fatal(err)
					}
					record[field] = "--"
					line, err := json.Marshal(record)
					if err != nil {
						t.Fatal(err)
					}
					sample, _, err := tc.parse(string(line))
					if sample != nil || !errors.Is(err, errStatsUnavailable) {
						t.Fatalf("sample = %+v, error = %v; want unavailable", sample, err)
					}
				})
			}
			t.Run("name", func(t *testing.T) {
				t.Parallel()
				line := strings.Replace(tc.line, `"task"`, `"--"`, 1)
				if sample, name, err := tc.parse(line); sample == nil || name != "--" || err != nil {
					t.Fatalf("metadata marker: sample = %+v, name = %q, error = %v", sample, name, err)
				}
			})
		})
	}
	t.Run("pairs", func(t *testing.T) {
		t.Parallel()
		for _, line := range []string{
			`{"CPUPerc":"0%","MemPerc":"0%","MemUsage":"1MiB / --","PIDs":"0","NetIO":"0B / 0B","BlockIO":"0B / 0B"}`,
			`{"CPUPerc":"0%","MemPerc":"0%","MemUsage":"0B / 0B","PIDs":"0","NetIO":"-- / 1kB","BlockIO":"0B / 0B"}`,
			`{"CPUPerc":"0%","MemPerc":"0%","MemUsage":"0B / 0B","PIDs":"0","NetIO":"0B / 0B","BlockIO":"-- / --"}`,
		} {
			if _, _, err := parseDockerStats(line); !errors.Is(err, errStatsUnavailable) {
				t.Fatalf("parseDockerStats(%s) = %v, want unavailable", line, err)
			}
		}
	})
}

func TestParseDockerStats(t *testing.T) {
	t.Parallel()
	t.Run("normal", func(t *testing.T) {
		t.Parallel()
		line := `{"Name":"md-repo-main","CPUPerc":"1.23%","MemUsage":"150MiB / 7.5GiB","MemPerc":"1.95%","PIDs":"12","NetIO":"1.5kB / 500B","BlockIO":"10MB / 2MB"}`
		s, name, err := parseDockerStats(line)
		if err != nil {
			t.Fatal(err)
		}
		if name != "md-repo-main" {
			t.Errorf("name = %q, want %q", name, "md-repo-main")
		}
		if s.CPUPerc != 1.23 {
			t.Errorf("CPUPerc = %v, want 1.23", s.CPUPerc)
		}
		if s.MemUsed != 150<<20 {
			t.Errorf("MemUsed = %d, want %d", s.MemUsed, 150<<20)
		}
		if s.PIDs != 12 {
			t.Errorf("PIDs = %d, want 12", s.PIDs)
		}
	})
	t.Run("docker_ansi_frame", func(t *testing.T) {
		t.Parallel()
		line := "\x1b[H{\"Name\":\"md-repo-main\",\"CPUPerc\":\"1.23%\",\"MemUsage\":\"150MiB / 7.5GiB\",\"MemPerc\":\"1.95%\",\"PIDs\":\"12\",\"NetIO\":\"1.5kB / 500B\",\"BlockIO\":\"10MB / 2MB\"}\x1b[K"
		line, err := normalizeStatsLine(line)
		if err != nil {
			t.Fatal(err)
		}
		s, name, err := parseDockerStats(line)
		if err != nil {
			t.Fatal(err)
		}
		if name != "md-repo-main" {
			t.Errorf("name = %q, want %q", name, "md-repo-main")
		}
		if s.CPUPerc != 1.23 {
			t.Errorf("CPUPerc = %v, want 1.23", s.CPUPerc)
		}
	})
	t.Run("na_values", func(t *testing.T) {
		t.Parallel()
		line := `{"Name":"md-repo-main","CPUPerc":"N/A","MemUsage":"N/A / N/A","MemPerc":"N/A","PIDs":"N/A","NetIO":"N/A / N/A","BlockIO":"N/A / N/A"}`
		s, name, err := parseDockerStats(line)
		if err != nil {
			t.Fatalf("N/A values should not cause an error, got: %v", err)
		}
		if name != "md-repo-main" {
			t.Errorf("name = %q, want %q", name, "md-repo-main")
		}
		if s.CPUPerc != 0 || s.MemUsed != 0 || s.MemLimit != 0 || s.NetRx != 0 || s.NetTx != 0 {
			t.Errorf("expected all-zero stats for N/A, got %+v", s)
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			in   string
		}{
			{"empty", ""},
			{"bad_json", "{invalid json}"},
			{"bad_cpu", `{"Name":"x","CPUPerc":"bad%","MemUsage":"0B / 0B","MemPerc":"0%","PIDs":"0","NetIO":"0B / 0B","BlockIO":"0B / 0B"}`},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				_, _, err := parseDockerStats(tt.in)
				if err == nil {
					t.Errorf("parseDockerStats(%q) should return error", tt.in)
				}
			})
		}
	})
}

func TestParsePodmanStats(t *testing.T) {
	t.Parallel()
	t.Run("unavailable_network", func(t *testing.T) {
		t.Parallel()
		for _, line := range []string{
			`{"Name":"task","CPU":1,"Network":{"eth0":{"RxBytes":"--","TxBytes":2}}}`,
			`{"Name":"task","CPU":1,"Network":{"eth0":{"RxBytes":1,"TxBytes":"--"}}}`,
		} {
			if _, _, err := parsePodmanStats(line); !errors.Is(err, errStatsUnavailable) {
				t.Fatalf("error = %v, want unavailable network", err)
			}
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		for _, line := range []string{
			`{invalid json}`,
			`{"Name":"task","CPU":"bad%"}`,
			`{"Name":"task","CPU":0,"PIDs":"bad"}`,
			`{"Name":"task","CPU":1,"Network":{"eth0":{"RxBytes":"bad"}}}`,
			`{"name":"task","cpu_percent":"2.00%"}`,
		} {
			if _, _, err := parsePodmanStats(line); err == nil || errors.Is(err, errStatsUnavailable) {
				t.Errorf("parsePodmanStats(%s) = %v, want malformed-record error", line, err)
			}
		}
	})
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		t.Run("zero", func(t *testing.T) {
			t.Parallel()
			s, _, err := parsePodmanStats(`{"Name":"task","CPU":0}`)
			if err != nil || s == nil || s.CPUPerc != 0 {
				t.Fatalf("zero CPU = %+v, %v", s, err)
			}
		})
		t.Run("full_record", func(t *testing.T) {
			t.Parallel()
			line := `{"AvgCPU":4.902134241779032,"ContainerID":"ec4da855007520bd1702e702cbce0f3346ed1282ec88a273169329e22f2f9be1","Name":"md-caic-caic-28","PerCPU":null,"CPU":4.902134241779032,"CPUNano":6682560000,"CPUSystemNano":1298987,"SystemNano":1784235244400324567,"MemUsage":120074240,"MemLimit":33325363200,"MemPerc":0.3603088712923615,"Network":{"eth0":{"RxBytes":100000,"TxBytes":100000},"eth1":{"RxBytes":4882,"TxBytes":5535}},"BlockInput":0,"BlockOutput":0,"PIDs":27,"UpTime":6682560000,"Duration":6682560000}`
			s, name, err := parsePodmanStats(line)
			if err != nil {
				t.Fatal(err)
			}
			if name != "md-caic-caic-28" {
				t.Errorf("name = %q, want md-caic-caic-28", name)
			}
			if s.CPUPerc != 4.902134241779032 {
				t.Errorf("CPUPerc = %v, want 4.902134241779032", s.CPUPerc)
			}
			if s.MemUsed != 120074240 || s.MemLimit != 33325363200 {
				t.Errorf("memory = %d / %d, want 120074240 / 33325363200", s.MemUsed, s.MemLimit)
			}
			if s.MemPerc != 0.3603088712923615 {
				t.Errorf("MemPerc = %v, want 0.3603088712923615", s.MemPerc)
			}
			if s.PIDs != 27 {
				t.Errorf("PIDs = %d, want 27", s.PIDs)
			}
			if s.NetRx != 104882 || s.NetTx != 105535 {
				t.Errorf("network I/O = %d / %d, want 104882 / 105535", s.NetRx, s.NetTx)
			}
		})
	})
}

func TestNormalizeStatsLine(t *testing.T) {
	t.Parallel()
	line, err := normalizeStatsLine("\x1b[K")
	if err != nil {
		t.Fatal(err)
	}
	if line != "" {
		t.Errorf("normalizeStatsLine() = %q, want empty", line)
	}
}

func TestStripANSICSISequences(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		got, err := stripANSICSISequences("\x1b[H{\"Name\":\"container\"}\x1b[K\n\x1b[J")
		if err != nil {
			t.Fatal(err)
		}
		if want := "{\"Name\":\"container\"}\n"; got != want {
			t.Errorf("stripANSICSISequences() = %q, want %q", got, want)
		}
	})
	t.Run("error", func(t *testing.T) {
		t.Parallel()
		for _, in := range []string{"\x1b", "\x1b[", "\x1b[1"} {
			if _, err := stripANSICSISequences(in); err == nil {
				t.Errorf("stripANSICSISequences(%q) returned nil error", in)
			}
		}
	})
}

func TestParseByteSize(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			in   string
			want uint64
		}{
			{"zero_bytes", "0B", 0},
			{"bytes", "100B", 100},
			{"kib", "1KiB", 1 << 10},
			{"mib", "150MiB", 150 << 20},
			{"gib", "7.5GiB", uint64(7.5 * float64(1<<30))},
			{"tib", "1TiB", 1 << 40},
			{"kb", "1.5kB", 1500},
			{"mb", "10MB", 10_000_000},
			{"gb", "1GB", 1_000_000_000},
			{"tb", "2TB", 2_000_000_000_000},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				got, err := parseByteSize(tt.in)
				if err != nil {
					t.Fatal(err)
				}
				if got != tt.want {
					t.Errorf("parseByteSize(%q) = %d, want %d", tt.in, got, tt.want)
				}
			})
		}
	})

	t.Run("error", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			in   string
		}{
			{"unknown_unit", "100XB"},
			{"no_unit", "100"},
			{"empty", ""},
			{"bad_number", "abcMiB"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				_, err := parseByteSize(tt.in)
				if err == nil {
					t.Errorf("parseByteSize(%q) should return error", tt.in)
				}
			})
		}
	})
}

func TestParseMemUsage(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		used, limit, err := parseMemUsage("150MiB / 7.5GiB")
		if err != nil {
			t.Fatal(err)
		}
		if used != 150<<20 {
			t.Errorf("used = %d, want %d", used, 150<<20)
		}
		if limit != uint64(7.5*float64(1<<30)) {
			t.Errorf("limit = %d, want %d", limit, uint64(7.5*float64(1<<30)))
		}
	})

	t.Run("na", func(t *testing.T) {
		t.Parallel()
		used, limit, err := parseMemUsage("N/A / N/A")
		if err != nil {
			t.Fatal(err)
		}
		if used != 0 || limit != 0 {
			t.Errorf("expected (0, 0), got (%d, %d)", used, limit)
		}
	})

	t.Run("error", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			in   string
		}{
			{"no_slash", "150MiB"},
			{"bad_used", "abc / 1GiB"},
			{"bad_limit", "1MiB / xyz"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				_, _, err := parseMemUsage(tt.in)
				if err == nil {
					t.Errorf("parseMemUsage(%q) should return error", tt.in)
				}
			})
		}
	})
}

func TestParseIOPair(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		t.Parallel()
		a, b, err := parseIOPair("1.5kB / 500B")
		if err != nil {
			t.Fatal(err)
		}
		if a != 1500 {
			t.Errorf("a = %d, want 1500", a)
		}
		if b != 500 {
			t.Errorf("b = %d, want 500", b)
		}
	})

	t.Run("na", func(t *testing.T) {
		t.Parallel()
		a, b, err := parseIOPair("N/A / N/A")
		if err != nil {
			t.Fatal(err)
		}
		if a != 0 || b != 0 {
			t.Errorf("expected (0, 0), got (%d, %d)", a, b)
		}
	})

	t.Run("error", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			in   string
		}{
			{"no_slash", "100kB"},
			{"bad_first", "abc / 1kB"},
			{"bad_second", "1kB / xyz"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				_, _, err := parseIOPair(tt.in)
				if err == nil {
					t.Errorf("parseIOPair(%q) should return error", tt.in)
				}
			})
		}
	})
}
