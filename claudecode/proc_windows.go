//go:build windows

package claudecode

import "os/exec"

func setProcessGroup(*exec.Cmd) {}

func killProcessGroup(cmd *exec.Cmd) { _ = cmd.Process.Kill() }

func terminateProcessGroup(cmd *exec.Cmd) { _ = cmd.Process.Kill() }
