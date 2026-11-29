//go:build windows

package main

import (
	"context"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

func hideConsole(cmd *exec.Cmd) {
	// IMPORTANT: Never replace cmd.SysProcAttr — chromedp's Windows pipe allocator stores
	// pipe handles in cmd.SysProcAttr.AdditionalInheritedHandles before ModifyCmdFunc runs.
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
}

func detachRestart(cmd *exec.Cmd) {
	// CREATE_NEW_PROCESS_GROUP ensures the restarted GUI exe lives independently after old exe exits.
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
}

// killProcessTree forcefully terminates a browser process and all its Windows child processes
// (renderer, GPU, crashpad) so no hidden background browser or file lock can linger after closing.
func killProcessTree(pid int) {
	if pid <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "taskkill", "/F", "/T", "/PID", strconv.Itoa(pid))
	hideConsole(cmd)
	_ = cmd.Run()
}

func openURLFallback(url string) error {
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	hideConsole(cmd)
	return cmd.Start()
}
