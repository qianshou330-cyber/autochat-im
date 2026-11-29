//go:build windows

package main

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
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

// findBrowserFromRegistry queries Windows App Paths registry keys so Chrome/Edge installed on
// custom drives (e.g. D:\...) are automatically detected.
func findBrowserFromRegistry(exeName string) string {
	keys := []string{
		`HKCU\SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\` + exeName,
		`HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\` + exeName,
		`HKLM\SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\App Paths\` + exeName,
	}
	for _, k := range keys {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		cmd := exec.CommandContext(ctx, "reg", "query", k, "/ve")
		hideConsole(cmd)
		out, err := cmd.Output()
		cancel()
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(out), "\n") {
			if idx := strings.Index(line, "REG_SZ"); idx >= 0 {
				p := strings.TrimSpace(line[idx+len("REG_SZ"):])
				p = strings.Trim(p, `"`)
				if p != "" {
					if st, serr := os.Stat(p); serr == nil && !st.IsDir() {
						return p
					}
				}
			}
		}
	}
	return ""
}

// showInfoNotice displays a non-blocking Win32 info message box when auto-bootstrapping on a bare PC.
func showInfoNotice(title, text string) {
	go func() {
		user32 := syscall.NewLazyDLL("user32.dll")
		proc := user32.NewProc("MessageBoxW")
		tPtr, _ := syscall.UTF16PtrFromString(title)
		mPtr, _ := syscall.UTF16PtrFromString(text)
		const mbOK = 0x00000000
		const mbIconInfo = 0x00000040
		const mbTopmost = 0x00040000
		_, _, _ = proc.Call(0, uintptr(unsafe.Pointer(mPtr)), uintptr(unsafe.Pointer(tPtr)), mbOK|mbIconInfo|mbTopmost)
	}()
}

// showErrorNoticeSync displays a blocking Win32 error dialog before exiting if bare-PC bootstrap fails without any UI window.
func showErrorNoticeSync(title, text string) {
	user32 := syscall.NewLazyDLL("user32.dll")
	proc := user32.NewProc("MessageBoxW")
	tPtr, _ := syscall.UTF16PtrFromString(title)
	mPtr, _ := syscall.UTF16PtrFromString(text)
	const mbOK = 0x00000000
	const mbIconError = 0x00000010
	const mbTopmost = 0x00040000
	_, _, _ = proc.Call(0, uintptr(unsafe.Pointer(mPtr)), uintptr(unsafe.Pointer(tPtr)), mbOK|mbIconError|mbTopmost)
}

func openFolderInExplorer(dir string) error {
	cmd := exec.Command("explorer.exe", dir)
	return cmd.Start()
}
