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

func killProcessTree(pid int) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

func openURLFallback(url string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", url).Start()
	}
	return exec.Command("xdg-open", url).Start()
}

func findBrowserFromRegistry(exeName string) string {
	return ""
}

func showInfoNotice(title, text string) {}

func showErrorNoticeSync(title, text string) {}

func openFolderInExplorer(dir string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", dir).Start()
	}
	return exec.Command("xdg-open", dir).Start()
}
