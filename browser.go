package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// FindBrowser locates an installed Chromium-based browser (Chrome / Edge / Brave).
func FindBrowser(customPath string) (string, error) {
	customPath = strings.TrimSpace(customPath)
	if customPath != "" {
		if st, err := os.Stat(customPath); err == nil && !st.IsDir() {
			return customPath, nil
		}
		return "", fmt.Errorf("自定义浏览器路径不存在: %s", customPath)
	}

	var candidates []string
	if runtime.GOOS == "windows" {
		pf := os.Getenv("ProgramFiles")
		pf86 := os.Getenv("ProgramFiles(x86)")
		localApp := os.Getenv("LocalAppData")

		add := func(base string, parts ...string) {
			if base != "" {
				p := filepath.Join(append([]string{base}, parts...)...)
				candidates = append(candidates, p)
			}
		}

		// Prefer Microsoft Edge (pre-installed on Win10/11) and Google Chrome
		add(pf, "Google", "Chrome", "Application", "chrome.exe")
		add(pf86, "Google", "Chrome", "Application", "chrome.exe")
		add(localApp, "Google", "Chrome", "Application", "chrome.exe")

		add(pf86, "Microsoft", "Edge", "Application", "msedge.exe")
		add(pf, "Microsoft", "Edge", "Application", "msedge.exe")
		add(localApp, "Microsoft", "Edge", "Application", "msedge.exe")

		add(pf, "BraveSoftware", "Brave-Browser", "Application", "brave.exe")
		add(localApp, "BraveSoftware", "Brave-Browser", "Application", "brave.exe")

		for _, bin := range []string{"chrome.exe", "msedge.exe"} {
			if p, err := exec.LookPath(bin); err == nil {
				candidates = append(candidates, p)
			}
		}
	} else if runtime.GOOS == "darwin" {
		candidates = []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		}
	} else {
		for _, bin := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "microsoft-edge"} {
			if p, err := exec.LookPath(bin); err == nil {
				candidates = append(candidates, p)
			}
		}
	}

	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("未找到 Chrome 或 Edge 浏览器，请确认系统已安装 Chrome/Edge 或在配置中手动指定浏览器路径")
}

// GetProfileBaseDir returns a writable cache folder (e.g., %LOCALAPPDATA%\AutoChat on Windows)
// so browser profile folders do not clutter the user's Desktop next to AutoChat.exe.
func GetProfileBaseDir(fallbackDir string) string {
	if base, err := os.UserCacheDir(); err == nil && base != "" {
		dir := filepath.Join(base, "AutoChat")
		if err := os.MkdirAll(dir, 0755); err == nil {
			return dir
		}
	}
	return fallbackDir
}

// LaunchControlPanel opens the local web UI in a clean standalone app window (no address bar).
// Returns the launched command, temporary profile dir to clean up on exit, and error if fallback failed.
func LaunchControlPanel(browserPath, url, appDir string) (*exec.Cmd, string, error) {
	if browserPath != "" {
		uiProfile, err := os.MkdirTemp("", "autochat-ui-*")
		if err != nil {
			uiProfile = filepath.Join(GetProfileBaseDir(appDir), "ui_profile")
			_ = os.MkdirAll(uiProfile, 0755)
		}
		args := []string{
			"--app=" + url,
			"--user-data-dir=" + uiProfile,
			"--window-size=1400,880",
			"--no-first-run",
			"--no-default-browser-check",
			"--disable-background-mode",
			"--disable-background-networking",
			"--disable-features=Translate",
		}
		cmd := exec.Command(browserPath, args...)
		hideConsole(cmd)
		if err := cmd.Start(); err == nil {
			return cmd, uiProfile, nil
		}
		_ = os.RemoveAll(uiProfile)
	}
	return nil, "", openURLFallback(url)
}
