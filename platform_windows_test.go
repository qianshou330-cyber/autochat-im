//go:build windows

package main

import (
	"os/exec"
	"syscall"
	"testing"
)

func TestHideConsolePreservesAdditionalInheritedHandles(t *testing.T) {
	cmd := exec.Command("chrome.exe")
	wantHandles := []syscall.Handle{101, 202}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		AdditionalInheritedHandles: append([]syscall.Handle(nil), wantHandles...),
	}

	hideConsole(cmd)

	if !cmd.SysProcAttr.HideWindow {
		t.Fatal("expected HideWindow=true")
	}
	if len(cmd.SysProcAttr.AdditionalInheritedHandles) != 2 ||
		cmd.SysProcAttr.AdditionalInheritedHandles[0] != 101 ||
		cmd.SysProcAttr.AdditionalInheritedHandles[1] != 202 {
		t.Fatalf("hideConsole wiped AdditionalInheritedHandles: %+v", cmd.SysProcAttr.AdditionalInheritedHandles)
	}
}
