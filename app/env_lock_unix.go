//go:build !windows

package main

import (
	"os/exec"
	"slices"
)

// attach makes cmd hold the lock too, until it exits. It is called before cmd
// starts. A nil lock attaches nothing.
func (l *envLock) attach(cmd *exec.Cmd) {
	if l != nil && !slices.Contains(cmd.ExtraFiles, l.lock.File()) {
		cmd.ExtraFiles = append(cmd.ExtraFiles, l.lock.File())
	}
}
