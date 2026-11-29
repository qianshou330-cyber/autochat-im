//go:build !windows

package main

import (
	"os/exec"
	"runtime"
	"syscall"
)

func hideConsole(cmd *exec.Cmd) {}

func detachRestart(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
}

func openURLFallback(url string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", url).Start()
	}
	return exec.Command("xdg-open", url).Start()
}
