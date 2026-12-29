package main

import "os/exec"

// attach does nothing: Windows cannot start a process with extra files. The
// lock is free as soon as this process ends.
func (l *envLock) attach(*exec.Cmd) {}
