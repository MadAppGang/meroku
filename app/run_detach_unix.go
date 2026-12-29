//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// applySurvivesWorker: a Terraform child holds the environment's lock itself,
// so an apply whose worker died still keeps others out.
const applySurvivesWorker = true

// detach makes cmd the leader of its own session, so that no signal to the
// process group or the terminal of this process reaches it.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
