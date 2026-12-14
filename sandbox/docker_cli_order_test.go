package sandbox

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Public-scratch candidate for Workflow 20b1e80e30dd54de3fec91d7705c0c547d2d3a30.
// sandbox/docker.go must match blob 9984028e6324ecf66231dcf4411628a49489cd76.
// No real Docker executable or endpoint is used. Do not run in parallel: PATH
// is replaced only inside this test process and restored by testing.T.
func TestDockerCLIFake_OrderAndCopyInFailure(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("fixture requires POSIX /bin/sh")
	}
	for _, test := range []struct {
		name     string
		failCopy bool
	}{
		{"success", false},
		{"copy_in_failure", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if strings.ContainsAny(root, "\r\n") {
				t.Fatal("unsupported fixture path")
			}
			input := filepath.Join(root, "input.txt")
			if err := os.WriteFile(input, []byte("synthetic input\n"), 0600); err != nil {
				t.Fatal("could not write owned input")
			}
			logPath := filepath.Join(root, "calls")
			fakePath := filepath.Join(root, "docker")
			mode := "success"
			if test.failCopy {
				mode = "fail-copy"
			}
			script := "#!/bin/sh\nset -eu\nlog=" + bmwOrderShellQuote(logPath) +
				"\nmode=" + bmwOrderShellQuote(mode) + "\n" + bmwOrderFakeDockerBody
			if err := os.WriteFile(fakePath, []byte(script), 0700); err != nil {
				t.Fatal("could not write owned fake CLI")
			}
			t.Setenv("PATH", root)
			resolved, err := exec.LookPath("docker")
			if err != nil || resolved != fakePath {
				t.Fatal("owned fake CLI was not selected")
			}

			cfg := SandboxConfig{
				Image:           "fixture.invalid/product:test",
				WorkDir:         "/workspace",
				User:            "nobody",
				Env:             map[string]string{"FIXTURE_LABEL": "two words"},
				Mounts:          []Mount{{Source: root, Target: "/fixture", ReadOnly: true}},
				MemoryLimit:     64 * 1024 * 1024,
				CPULimit:        0.5,
				PidsLimit:       64,
				NetworkMode:     "none",
				NoNewPrivileges: true,
				CapDrop:         []string{"ALL"},
				ReadOnlyRootfs:  true,
				Tmpfs:           map[string]string{"/tmp": "size=1m,noexec"},
				Timeout:         10 * time.Second,
			}
			sb, err := NewDockerSandbox(cfg)
			if err != nil {
				t.Fatal("constructor rejected the owned fake CLI")
			}
			defer sb.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			result, outputs, runErr := sb.ExecInContainer(
				ctx, []string{"fixture-program", "two words"},
				map[string]string{input: "/workspace/input.txt"}, nil,
			)
			for _, reader := range outputs {
				if reader != nil {
					_ = reader.Close()
				}
			}

			create := []string{
				"create", "-w", "/workspace", "-u", "nobody",
				"-e", "FIXTURE_LABEL=two words",
				"--mount", "type=bind,src=" + root + ",dst=/fixture,readonly",
				"--memory", "67108864", "--cpus", "0.5",
				"--pids-limit", "64", "--network", "none",
				"--security-opt", "no-new-privileges:true",
				"--cap-drop", "ALL", "--read-only",
				"--tmpfs", "/tmp:size=1m,noexec",
				cfg.Image, "fixture-program", "two words",
			}
			want := [][]string{
				{"image", "inspect", cfg.Image},
				create,
				{"cp", input, "fixture-container:/workspace/input.txt"},
			}
			if test.failCopy {
				if runErr == nil || result != nil || outputs != nil {
					t.Fatal("copy-in refusal did not stop execution")
				}
				if !strings.Contains(runErr.Error(), "failed to copy") {
					t.Fatal("unexpected copy-in failure class")
				}
			} else {
				if runErr != nil || result == nil {
					t.Fatal("synthetic execution did not succeed")
				}
				if result.ExitCode != 0 || result.Stdout != "fixture stdout" ||
					result.Stderr != "fixture stderr" || len(outputs) != 0 {
					t.Fatal("unexpected synthetic result")
				}
				want = append(want, []string{"start", "-a", "fixture-container"})
			}
			want = append(want, []string{"rm", "-f", "fixture-container"})
			if !reflect.DeepEqual(bmwOrderReadCalls(t, logPath), want) {
				t.Fatal("CLI argument vectors or request order differ")
			}
		})
	}
}

func bmwOrderShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func bmwOrderReadCalls(t *testing.T, path string) [][]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 || data[len(data)-1] != '\n' {
		t.Fatal("missing or incomplete fake CLI record")
	}
	records := bytes.Split(data[:len(data)-1], []byte{'\n'})
	calls := make([][]string, 0, len(records))
	for _, record := range records {
		parts := bytes.Split(record, []byte{0})
		if len(parts) < 2 || len(parts[len(parts)-1]) != 0 {
			t.Fatal("malformed fake CLI record")
		}
		args := make([]string, len(parts)-1)
		for i := range args {
			args[i] = string(parts[i])
		}
		calls = append(calls, args)
	}
	return calls
}

// Only shell builtins are used. Received arguments are recorded, never executed.
// All processes finish synchronously; this fixture has no sleeps or background
// jobs. Unexpected commands fail instead of falling back to another executable.
const bmwOrderFakeDockerBody = `printf '%s\000' "$@" >> "$log"
printf '\n' >> "$log"
case "$1" in
	image)
		[ "$#" -eq 3 ] && [ "$2" = inspect ] || exit 91
		exit 0
		;;
	create)
		printf 'fixture-container\n'
		exit 0
		;;
	cp)
		[ "$#" -eq 3 ] || exit 92
		if [ "$mode" = fail-copy ]; then
			printf 'FIXTURE_COPY_REFUSED\n' >&2
			exit 23
		fi
		exit 0
		;;
	start)
		[ "$#" -eq 3 ] && [ "$2" = -a ] &&
			[ "$3" = fixture-container ] || exit 93
		printf 'fixture stdout\n'
		printf 'fixture stderr\n' >&2
		exit 0
		;;
	rm)
		[ "$#" -eq 3 ] && [ "$2" = -f ] &&
			[ "$3" = fixture-container ] || exit 94
		exit 0
		;;
	*)
		exit 95
		;;
esac
`
