//go:build windows

package workspace

import "os/exec"

func setProcessGroup(cmd *exec.Cmd) {}
