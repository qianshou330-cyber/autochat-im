package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// EnvStatus summarizes the host's Chromium/Google Chrome runtime readiness.
type EnvStatus struct {
	Ready             bool   `json:"ready"`
	HasGoogleChrome   bool   `json:"has_google_chrome"`
	HasPortableChrome bool   `json:"has_portable_chrome"`
	HasEdge           bool   `json:"has_edge"`
	ActiveEngine      string `json:"active_engine"`
	ActivePath        string `json:"active_path"`
	PortableDir       string `json:"portable_dir"`
	NeedsInstall      bool   `json:"needs_install"`
	RecommendChrome   bool   `json:"recommend_chrome"`
	Summary           string `json:"summary"`
}

// PortableChromeDir returns the writable folder where AutoChat stores its auto-downloaded portable Chrome kernel.
func PortableChromeDir(appDir string) string {
	return filepath.Join(GetProfileBaseDir(appDir), "chromium")
}

func chromePlatformKey() string {
	switch runtime.GOOS {
	case "windows":
		return "win64"
	case "darwin":
		if runtime.GOARCH == "arm64" {
			return "mac-arm64"
		}
		return "mac-x64"
	default:
		return "linux64"
	}
}

func portableChromeRelPaths() []string {
	switch runtime.GOOS {
	case "windows":
		return []string{
			filepath.Join("chrome-win64", "chrome.exe"),
			filepath.Join("chrome-win", "chrome.exe"),
			"chrome.exe",
		}
	case "darwin":
		return []string{
			filepath.Join("chrome-mac-arm64", "Google Chrome for Testing.app", "Contents", "MacOS", "Google Chrome for Testing"),
			filepath.Join("chrome-mac-x64", "Google Chrome for Testing.app", "Contents", "MacOS", "Google Chrome for Testing"),
		}
	default:
		return []string{
			filepath.Join("chrome-linux64", "chrome"),
			filepath.Join("chrome-linux", "chrome"),
			"chrome",
		}
	}
}

// FindPortableChrome locates an AutoChat-managed portable Chrome kernel either in %LOCALAPPDATA%\AutoChat\chromium
// or in a bundled ./chromium folder next to AutoChat.exe.
func FindPortableChrome(appDir string) string {
	bases := []string{PortableChromeDir(appDir)}
	if appDir != "" {
		bases = append(bases, filepath.Join(appDir, "chromium"))
	}
	rels := portableChromeRelPaths()
	for _, base := range bases {
		for _, rel := range rels {
			p := filepath.Join(base, rel)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	return ""
}

// FindSystemGoogleChrome locates a system-installed Google Chrome binary.
func FindSystemGoogleChrome() string {
	var candidates []string
	if runtime.GOOS == "windows" {
		if reg := findBrowserFromRegistry("chrome.exe"); reg != "" {
			candidates = append(candidates, reg)
		}
		for _, base := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LocalAppData")} {
			if base != "" {
				candidates = append(candidates, filepath.Join(base, "Google", "Chrome", "Application", "chrome.exe"))
			}
		}
		if p, err := exec.LookPath("chrome.exe"); err == nil {
			candidates = append(candidates, p)
		}
	} else if runtime.GOOS == "darwin" {
		candidates = []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"}
	} else {
		for _, bin := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"} {
			if p, err := exec.LookPath(bin); err == nil {
				candidates = append(candidates, p)
			}
		}
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

// FindSystemEdge locates Microsoft Edge (Chromium kernel).
func FindSystemEdge() string {
	var candidates []string
	if runtime.GOOS == "windows" {
		if reg := findBrowserFromRegistry("msedge.exe"); reg != "" {
			candidates = append(candidates, reg)
		}
		for _, base := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles"), os.Getenv("LocalAppData")} {
			if base != "" {
				candidates = append(candidates, filepath.Join(base, "Microsoft", "Edge", "Application", "msedge.exe"))
			}
		}
		if p, err := exec.LookPath("msedge.exe"); err == nil {
			candidates = append(candidates, p)
		}
	} else if runtime.GOOS == "darwin" {
		candidates = []string{"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge"}
	} else {
		if p, err := exec.LookPath("microsoft-edge"); err == nil {
			candidates = append(candidates, p)
		}
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

func findSystemOtherChromium() string {
	if runtime.GOOS == "windows" {
		for _, base := range []string{os.Getenv("ProgramFiles"), os.Getenv("LocalAppData")} {
			if base != "" {
				p := filepath.Join(base, "BraveSoftware", "Brave-Browser", "Application", "brave.exe")
				if st, err := os.Stat(p); err == nil && !st.IsDir() {
					return p
				}
			}
		}
	}
	return ""
}

// InspectBrowserEnv detects installed Google Chrome, portable built-in Chrome kernel, and Microsoft Edge.
func InspectBrowserEnv(appDir, customPath string) EnvStatus {
	portableDir := PortableChromeDir(appDir)
	status := EnvStatus{
		PortableDir: portableDir,
	}

	customPath = strings.TrimSpace(customPath)
	sysChrome := FindSystemGoogleChrome()
	portableChrome := FindPortableChrome(appDir)
	sysEdge := FindSystemEdge()
	otherChrom := findSystemOtherChromium()

	status.HasPortableChrome = portableChrome != ""
	status.HasGoogleChrome = sysChrome != "" || portableChrome != ""
	status.HasEdge = sysEdge != ""

	if customPath != "" {
		if st, err := os.Stat(customPath); err == nil && !st.IsDir() {
			status.Ready = true
			status.ActiveEngine = "自定义浏览器"
			status.ActivePath = customPath
			status.Summary = "运行环境就绪：正在使用自定义浏览器内核"
			return status
		}
	}

	// Priority: Portable Chrome (if user specifically downloaded it) -> System Google Chrome -> Edge -> Other
	if portableChrome != "" {
		status.Ready = true
		status.ActiveEngine = "内置便携版 Chrome 内核"
		status.ActivePath = portableChrome
		status.Summary = "运行环境就绪：已安装内置便携版谷歌 Chrome 内核（免系统安装）"
		return status
	}
	if sysChrome != "" {
		status.Ready = true
		status.ActiveEngine = "Google Chrome"
		status.ActivePath = sysChrome
		status.Summary = "运行环境就绪：已检测到本机安装的 Google Chrome 浏览器"
		return status
	}
	if sysEdge != "" {
		status.Ready = true
		status.ActiveEngine = "Microsoft Edge"
		status.ActivePath = sysEdge
		status.RecommendChrome = true
		status.Summary = "当前未检测到谷歌 Chrome，已自动兼容启用本机 Microsoft Edge 内核（也可一键下载内置便携版 Chrome 内核）"
		return status
	}
	if otherChrom != "" {
		status.Ready = true
		status.ActiveEngine = "Chromium 内核"
		status.ActivePath = otherChrom
		status.RecommendChrome = true
		status.Summary = "已检测到本机 Chromium 浏览器内核，可正常运行"
		return status
	}

	status.Ready = false
	status.NeedsInstall = true
	status.RecommendChrome = true
	status.ActiveEngine = "未检测到浏览器内核"
	status.Summary = "未检测到本机安装 Chrome 或 Edge 浏览器，正在准备自动下载内置便携版谷歌 Chrome 内核..."
	return status
}

// FindBrowser locates an installed Chromium-based browser (Custom -> System Chrome -> Portable Chrome -> Edge -> Brave).
func FindBrowser(customPath string) (string, error) {
	return FindBrowserWithAppDir(GetAppDir(), customPath)
}

// FindBrowserWithAppDir locates a Chromium browser checking customPath, system Chrome, portable Chrome, and Edge.
func FindBrowserWithAppDir(appDir, customPath string) (string, error) {
	customPath = strings.TrimSpace(customPath)
	if customPath != "" {
		if st, err := os.Stat(customPath); err == nil && !st.IsDir() {
			return customPath, nil
		}
		return "", fmt.Errorf("自定义浏览器路径不存在: %s", customPath)
	}

	env := InspectBrowserEnv(appDir, "")
	if env.Ready && env.ActivePath != "" {
		return env.ActivePath, nil
	}
	return "", fmt.Errorf("未检测到本机安装 Chrome 或 Edge 浏览器，请点击「自动下载便携版 Chrome 内核」自动配置运行环境")
}

// isPortableChromePath reports whether browserPath points to an AutoChat-managed
// portable Chrome for Testing binary rather than a standard installed Chrome/Edge.
func isPortableChromePath(appDir, browserPath string) bool {
	p := strings.TrimSpace(browserPath)
	if p == "" {
		return false
	}
	norm := strings.ToLower(filepath.ToSlash(filepath.Clean(p)))
	if strings.Contains(norm, "chrome-for-testing") ||
		strings.Contains(norm, "/chrome-win64/") ||
		strings.Contains(norm, "/chrome-win/") ||
		strings.Contains(norm, "/chrome-linux64/") ||
		strings.Contains(norm, "/chrome-mac-") {
		return true
	}
	checkDir := func(dir string) bool {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return false
		}
		dn := strings.ToLower(filepath.ToSlash(filepath.Clean(dir)))
		if !strings.HasSuffix(dn, "/") {
			dn += "/"
		}
		return strings.HasPrefix(norm, dn)
	}
	if checkDir(PortableChromeDir(appDir)) {
		return true
	}
	if appDir != "" && checkDir(filepath.Join(appDir, "chromium")) {
		return true
	}
	return false
}

func selectUIBrowser(appDir, customPath, sysChrome, sysEdge, otherChrom, portableChrome string) (string, bool) {
	// For the visible desktop control-panel window, ALWAYS prefer standard installed
	// system browsers (Chrome -> Windows Edge -> Brave) so the user never sees
	// Chrome for Testing's "only for automated testing" warning bar.
	// Headless automation (chromedp) continues using InspectBrowserEnv (portable Chrome first).
	if sysChrome != "" {
		return sysChrome, false
	}
	if sysEdge != "" {
		return sysEdge, false
	}
	customPath = strings.TrimSpace(customPath)
	if customPath != "" && !isPortableChromePath(appDir, customPath) {
		return customPath, false
	}
	if otherChrom != "" {
		return otherChrom, false
	}
	if customPath != "" {
		return customPath, isPortableChromePath(appDir, customPath)
	}
	if portableChrome != "" {
		return portableChrome, true
	}
	return "", false
}

// FindUIBrowser picks the best browser executable for opening the visible desktop
// control-panel window (preferring standard system Chrome/Edge over Chrome for Testing).
// Returns (browserPath, isPortableCfT).
func FindUIBrowser(appDir, customPath string) (string, bool) {
	validCustom := ""
	customPath = strings.TrimSpace(customPath)
	if customPath != "" {
		if st, err := os.Stat(customPath); err == nil && !st.IsDir() {
			validCustom = customPath
		}
	}
	return selectUIBrowser(
		appDir,
		validCustom,
		FindSystemGoogleChrome(),
		FindSystemEdge(),
		findSystemOtherChromium(),
		FindPortableChrome(appDir),
	)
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

func buildControlPanelArgs(url, uiProfile string, isPortableCfT bool) []string {
	args := []string{
		"--app=" + url,
		"--user-data-dir=" + uiProfile,
		"--window-size=1400,880",
		"--no-first-run",
		"--no-default-browser-check",
		// Control panel serves exclusively from local 127.0.0.1; bypass system proxy / WPAD
		// so fresh temp profiles never stall on white screen when Clash/v2rayN/PAC is active.
		"--no-proxy-server",
		"--disable-background-mode",
		"--disable-background-networking",
		"--disable-features=Translate",
	}
	if isPortableCfT {
		// Bare-PC fallback using Chrome for Testing: suppress the "only for automated testing" infobar.
		args = append(args, "--disable-infobars", "--test-type=gpu")
	}
	return args
}

// LaunchControlPanel opens the local web UI in a clean standalone app window (no address bar).
// Returns the launched command, temporary profile dir to clean up on exit, and error if fallback failed.
func LaunchControlPanel(browserPath, url, appDir string) (*exec.Cmd, string, error) {
	return LaunchControlPanelWithMode(browserPath, url, appDir, isPortableChromePath(appDir, browserPath))
}

// LaunchControlPanelWithMode opens the standalone app window with explicit Chrome-for-Testing awareness.
func LaunchControlPanelWithMode(browserPath, url, appDir string, isPortableCfT bool) (*exec.Cmd, string, error) {
	if browserPath != "" {
		uiProfile, err := os.MkdirTemp("", "autochat-ui-*")
		if err != nil {
			uiProfile = filepath.Join(GetProfileBaseDir(appDir), "ui_profile")
			_ = os.MkdirAll(uiProfile, 0755)
		}
		args := buildControlPanelArgs(url, uiProfile, isPortableCfT)
		cmd := exec.Command(browserPath, args...)
		// Do NOT call hideConsole(cmd) on a visible GUI browser window: chrome.exe/msedge.exe
		// are Windows GUI executables (no console flash) and SW_HIDE can interfere with first paint.
		if err := cmd.Start(); err == nil {
			return cmd, uiProfile, nil
		}
		_ = os.RemoveAll(uiProfile)
	}
	return nil, "", openURLFallback(url)
}
