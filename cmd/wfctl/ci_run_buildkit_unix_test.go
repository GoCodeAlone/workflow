//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoCodeAlone/workflow/config"
)

// Exercise the real commands with an isolated environment. Check the child
// process and its complete trace before evaluating the BuildKit policy.
func TestCIBuildKit(t *testing.T) {
	if args := flag.Args(); len(args) == 3 && args[0] == "--wfctl-record-build" {
		checkBuildInvocation(t, args[1], args[2])
		return
	}
	binary, err := os.Executable()
	require.NoError(t, err)
	for _, entry := range []string{"go", "yaml", "image"} {
		cases := []string{"default", "custom", "missing"}
		if entry == "image" {
			cases = append(cases, "plain")
		}
		for _, name := range cases {
			t.Run(entry+"/"+name, func(t *testing.T) {
				dir := t.TempDir()
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, binary, "-test.run=^TestCIBuildKit$", "--", "--wfctl-record-build", entry, name)
				cmd.Dir = dir
				cmd.Env = []string{"HOME=" + dir, "TMPDIR=" + dir, "PATH=" + dir, "DOCKER_CONFIG=" + dir,
					"GORACE=" + os.Getenv("GORACE") + " atexit_sleep_ms=0",
					"FIXTURE_REGISTRY=registry.invalid/team", "FIXTURE_TAG=v7"}
				if name != "default" || entry == "image" {
					cmd.Env = append(cmd.Env, "DOCKER_BUILDKIT=0")
				}
				if name == "custom" {
					cmd.Env = append(cmd.Env, "BUILDX_BUILDER=fixture-builder")
				}
				if name == "missing" {
					cmd.Env = append(cmd.Env, "FIXTURE_MISSING=1")
				}
				output, err := cmd.CombinedOutput()
				require.NoError(t, ctx.Err())
				require.NoError(t, err, "%s", output)
				got, _, found := strings.Cut(string(output), "\n")
				require.True(t, found)
				require.True(t, strings.HasPrefix(got, "verified DOCKER_BUILDKIT="), "%s", output)
				// Only builds get the override. Inspection and the following
				// asset inherit the caller's original value, including absence.
				want := "1"
				switch {
				case entry == "image" && name == "missing":
					want = "0"
				case entry == "image" && name != "plain":
					want = "0,1"
				case entry != "image" && name == "default":
					want = "1,unset"
				case entry != "image" && name == "custom":
					want = "1,0"
				}
				require.Equal(t, "verified DOCKER_BUILDKIT="+want, got, "invocation order")
			})
		}
	}
}

// Neither recorder executes its arguments. Record argv with NUL separators
// and the three relevant environment values before returning any result.
func checkBuildInvocation(t *testing.T, entry, name string) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("PATH", dir)
	const stub = `#!/bin/sh
set -eu
tool=${0##*/}
printf '%s\000' "$tool" "${BUILDX_BUILDER-unset}" "$DOCKER_CONFIG" "$@" >>calls || exit 91
printf '%s\n' "${DOCKER_BUILDKIT-unset}" >>buildkit || exit 92
printf '%s-out\n' "$tool"
printf '%s-err\n' "$tool" >&2
if [ "$tool" = docker ] && [ "${FIXTURE_MISSING-}" = 1 ]; then exit 47; fi
`
	for _, tool := range []string{"docker", "sh"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, tool), []byte(stub), 0700))
	}
	builder := "unset"
	if name == "custom" {
		builder = "fixture-builder"
	}
	home := os.Getenv("HOME")
	call := func(tool string, args ...string) string {
		fields := append([]string{tool, builder, home}, args...)
		return strings.Join(fields, "\x00") + "\x00"
	}
	parent, hadParent := os.LookupEnv("DOCKER_BUILDKIT")
	var wantCalls, wantOut, wantErr string
	var run func() error
	if entry == "image" {
		hardened := name != "plain"
		run = func() error {
			return buildWithDockerfile(config.CIContainerTarget{Name: "fixture"}, "latest", false, hardened, false, nil, os.Stdout)
		}
		if !hardened {
			wantCalls = call("docker", "build", "--file", "Dockerfile", "--tag", "fixture:latest", ".")
			wantOut = "docker-out\ndocker-err\n"
		} else {
			wantCalls = call("docker", "buildx", "inspect", "--bootstrap")
			if name != "missing" {
				wantCalls += call("docker", "buildx", "build", "--file", "Dockerfile", "--tag", "fixture:latest", "--provenance=mode=max", "--sbom=true", "--load", ".")
				wantOut = "docker-out\ndocker-err\n"
			}
		}
	} else {
		target := config.CIContainerTarget{Name: "fixture"}
		image, dockerfile, contextDir := "fixture:latest", "Dockerfile", "."
		verbose := name == "custom"
		if verbose {
			target.Dockerfile, target.Context = "build files/Containerfile", "source tree"
			target.Registry, target.Tag = "$FIXTURE_REGISTRY", "$FIXTURE_TAG"
			image, dockerfile, contextDir = "registry.invalid/team/fixture:v7", "build files/Containerfile", "source tree"
		} else if name == "missing" {
			target.Registry = "local"
		}
		run = buildInvocationRunner(t, entry, target, verbose)
		wantCalls = call("docker", "build", "-f", dockerfile, "-t", image, contextDir)
		wantOut = "Building container fixture...\n"
		if verbose {
			wantOut += "docker-out\n"
			wantErr = "docker-err\n"
		}
		if name != "missing" {
			wantCalls += call("sh", "-c", "marker")
			wantOut += "  built " + image + "\nBuilding asset next...\n"
			if verbose {
				wantOut += "sh-out\n"
				wantErr += "sh-err\n"
			}
			wantOut += "  built next -> result\n"
		}
	}
	stdout, stderr, err := captureBuildInvocation(t, run)
	if name == "missing" {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, 47, exit.ExitCode())
		if entry == "image" {
			require.ErrorContains(t, err, "hardened build requires docker buildx")
		} else {
			prefix := "build container fixture: "
			if entry == "yaml" {
				prefix = "build phase failed: " + prefix
			}
			require.EqualError(t, err, prefix+exit.Error())
		}
	} else {
		require.NoError(t, err)
	}
	require.Equal(t, wantOut, stdout)
	require.Equal(t, wantErr, stderr)
	calls, err := os.ReadFile("calls")
	require.NoError(t, err)
	require.Equal(t, wantCalls, string(calls))
	after, present := os.LookupEnv("DOCKER_BUILDKIT")
	require.Equal(t, hadParent, present)
	require.Equal(t, parent, after)
	values, err := os.ReadFile("buildkit")
	require.NoError(t, err)
	fmt.Printf("verified DOCKER_BUILDKIT=%s\n", strings.ReplaceAll(strings.TrimSuffix(string(values), "\n"), "\n", ","))
}

func buildInvocationRunner(t *testing.T, entry string, target config.CIContainerTarget, verbose bool) func() error {
	t.Helper()
	build := &config.CIBuildConfig{
		Containers: []config.CIContainerTarget{target},
		Assets:     []config.CIAssetTarget{{Name: "next", Build: "marker", Path: "result"}},
	}
	if entry == "go" {
		return func() error { return runBuildPhase(build, verbose) }
	}
	require.Equal(t, "yaml", entry)
	container, err := json.Marshal(target)
	require.NoError(t, err)
	imported := "ci:\n  build:\n    containers:\n      - " + string(container) + "\n"
	main := "version: 1\nimports: [ci.yaml]\nci:\n  build:\n    assets:\n      - {name: next, build: marker, path: result}\n"
	require.NoError(t, os.WriteFile("ci.yaml", []byte(imported), 0600))
	require.NoError(t, os.WriteFile("app.yaml", []byte(main), 0600))
	cfg, err := config.LoadFromFile("app.yaml")
	require.NoError(t, err)
	require.Empty(t, cfg.Services)
	merged := ciBuild(cfg)
	require.NotNil(t, merged)
	require.Empty(t, merged.Targets)
	require.Equal(t, build.Containers, merged.Containers)
	require.Equal(t, build.Assets, merged.Assets)
	args := []string{"run", "--phase", "build", "--config", "app.yaml"}
	if verbose {
		args = append(args, "--verbose")
	}
	return func() error { return runCI(args) }
}

// Stream redirection is confined to the dedicated child.
func captureBuildInvocation(t *testing.T, run func() error) (string, string, error) {
	t.Helper()
	out, err := os.Create("stdout")
	require.NoError(t, err)
	stderr, err := os.Create("stderr")
	require.NoError(t, err)
	beforeOut, beforeErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = out, stderr
	defer func() { os.Stdout, os.Stderr = beforeOut, beforeErr }()
	runErr := run()
	require.NoError(t, out.Close())
	require.NoError(t, stderr.Close())
	read := func(path string) string {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		return string(data)
	}
	return read("stdout"), read("stderr"), runErr
}
