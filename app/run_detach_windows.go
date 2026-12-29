package main

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// applySurvivesWorker is false: Terraform cannot hold the environment's lock,
// so nothing would guard an apply whose worker died.
const applySurvivesWorker = false

// detach gives cmd no console and its own process group, so that closing the
// console of this process or Ctrl+C in it does not reach it.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP,
	}
}
