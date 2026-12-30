//go:build !linux && !darwin

package main

import "os/exec"

// Command-only tests retain CommandContext's native child cancellation.
func configureCITestCommand(_ *exec.Cmd) {}
