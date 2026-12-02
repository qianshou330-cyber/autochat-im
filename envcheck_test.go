package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func buildFakeChromeZip(t *testing.T, plat string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	binName := "chrome"
	if runtime.GOOS == "windows" {
		binName = "chrome.exe"
	}
	entryPath := "chrome-" + plat + "/" + binName
	hdr := &zip.FileHeader{
		Name:   entryPath,
		Method: zip.Store,
	}
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatalf("create zip entry: %v", err)
	}
	payload := bytes.Repeat([]byte("CHROME_BINARY_PAYLOAD_"), 120)
	if _, err := w.Write(payload); err != nil {
		t.Fatalf("write zip entry: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func TestFindPortableChromeInAppDir(t *testing.T) {
	appDir := t.TempDir()
	cacheDir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("LOCALAPPDATA", cacheDir)

	if got := FindPortableChrome(appDir); got != "" {
		t.Fatalf("expected empty portable chrome initially, got %q", got)
	}

	plat := chromePlatformKey()
	binName := "chrome"
	if runtime.GOOS == "windows" {
		binName = "chrome.exe"
	}
	fakePath := filepath.Join(appDir, "chromium", "chrome-"+plat, binName)
	if err := os.MkdirAll(filepath.Dir(fakePath), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(fakePath, []byte("fake"), 0755); err != nil {
		t.Fatalf("write fake chrome: %v", err)
	}

	if got := FindPortableChrome(appDir); got != fakePath {
		t.Fatalf("FindPortableChrome = %q, want %q", got, fakePath)
	}
	env := InspectBrowserEnv(appDir, "")
	if !env.Ready || !env.HasPortableChrome || !env.HasGoogleChrome {
		t.Fatalf("unexpected env status: %+v", env)
	}
}

func TestEnvInstallerDownloadAndExtractWithFallback(t *testing.T) {
	cacheDir := t.TempDir()
	appDir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("LOCALAPPDATA", cacheDir)

	plat := chromePlatformKey()
	zipBytes := buildFakeChromeZip(t, plat)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"channels": map[string]any{
					"Stable": map[string]any{
						"version": "158.0.8127.88",
						"downloads": map[string]any{
							"chrome": []map[string]string{
								{"platform": plat, "url": "http://" + r.Host + "/good.zip"},
							},
						},
					},
				},
			})
		case "/broken.zip":
			w.WriteHeader(http.StatusBadGateway)
		case "/good.zip":
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(zipBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origManifest := cftGoogleManifestURL
	origNpm := cftNpmMirrorListURL
	origBuilder := cftMirrorURLBuilder
	t.Cleanup(func() {
		cftGoogleManifestURL = origManifest
		cftNpmMirrorListURL = origNpm
		cftMirrorURLBuilder = origBuilder
	})

	cftGoogleManifestURL = srv.URL + "/manifest.json"
	cftNpmMirrorListURL = ""
	cftMirrorURLBuilder = func(version, p string) []chromeMirrorCandidate {
		return []chromeMirrorCandidate{
			{name: "模拟失效主镜像", url: srv.URL + "/broken.zip"},
			{name: "模拟可用镜像", url: srv.URL + "/good.zip"},
		}
	}

	bot := NewBot(appDir, true)
	inst := NewEnvInstaller(bot, appDir)
	gotPath, err := inst.installSync(context.Background())
	if err != nil {
		t.Fatalf("installSync failed: %v", err)
	}
	if gotPath == "" || !strings.Contains(gotPath, "chrome-"+plat) {
		t.Fatalf("unexpected installed path: %q", gotPath)
	}
	if _, err := os.Stat(gotPath); err != nil {
		t.Fatalf("installed binary missing: %v", err)
	}
	if FindPortableChrome(appDir) != gotPath {
		t.Fatalf("FindPortableChrome did not locate newly installed binary: got %q, want %q", FindPortableChrome(appDir), gotPath)
	}
	if _, err := os.Stat(filepath.Join(PortableChromeDir(appDir), "chrome-download.zip.tmp")); !os.IsNotExist(err) {
		t.Fatalf("temporary zip file should be cleaned up")
	}
}

func TestExtractZipSafeBlocksZipSlip(t *testing.T) {
	tmp := t.TempDir()
	zipPath := filepath.Join(tmp, "evil.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("../escape.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("nope"))
	_ = zw.Close()
	_ = f.Close()

	err = extractZipSafe(zipPath, filepath.Join(tmp, "out"), nil)
	if err == nil || !strings.Contains(err.Error(), "不安全") {
		t.Fatalf("expected zip-slip rejection error, got: %v", err)
	}
}

func TestEnvInstallerRunSeqMarkBrowserReadyAndPortablePriority(t *testing.T) {
	cacheDir := t.TempDir()
	appDir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("LOCALAPPDATA", cacheDir)

	plat := chromePlatformKey()
	zipBytes := buildFakeChromeZip(t, plat)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"channels": map[string]any{
					"Stable": map[string]any{
						"version": "158.0.8127.88",
						"downloads": map[string]any{
							"chrome": []map[string]string{
								{"platform": plat, "url": "http://" + r.Host + "/good.zip"},
							},
						},
					},
				},
			})
		case "/good.zip":
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(zipBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origManifest := cftGoogleManifestURL
	origNpm := cftNpmMirrorListURL
	origBuilder := cftMirrorURLBuilder
	t.Cleanup(func() {
		cftGoogleManifestURL = origManifest
		cftNpmMirrorListURL = origNpm
		cftMirrorURLBuilder = origBuilder
	})
	cftGoogleManifestURL = srv.URL + "/manifest.json"
	cftNpmMirrorListURL = ""
	cftMirrorURLBuilder = func(version, p string) []chromeMirrorCandidate {
		return []chromeMirrorCandidate{{name: "模拟镜像", url: srv.URL + "/good.zip"}}
	}

	bot := NewBot(appDir, true)
	inst := NewEnvInstaller(bot, appDir)

	runInstall := func(wantSeq int64) string {
		doneCh := make(chan string, 1)
		errCh := make(chan error, 1)
		if err := inst.StartInstall(
			func(p string) { doneCh <- p },
			func(err error) { errCh <- err },
		); err != nil {
			t.Fatalf("StartInstall(%d) failed: %v", wantSeq, err)
		}
		var installedPath string
		select {
		case installedPath = <-doneCh:
		case err := <-errCh:
			t.Fatalf("StartInstall(%d) async error: %v", wantSeq, err)
		case <-time.After(10 * time.Second):
			t.Fatalf("StartInstall(%d) timed out", wantSeq)
		}
		// Wait briefly for StartInstall's defer to clear installing=false
		deadline := time.Now().Add(2 * time.Second)
		for inst.IsInstalling() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		snap := inst.Snapshot()
		if snap.Stage != "done" || snap.RunSeq != wantSeq {
			t.Fatalf("expected stage=done run_seq=%d, got %+v", wantSeq, snap)
		}
		inst.MarkBrowserReady()
		snapAfter := inst.Snapshot()
		if snapAfter.Stage != "idle" || snapAfter.RunSeq != wantSeq {
			t.Fatalf("expected stage=idle run_seq=%d after MarkBrowserReady, got %+v", wantSeq, snapAfter)
		}
		return installedPath
	}

	// Run 1: initial install + verify InspectBrowserEnv prioritizes downloaded portable Chrome over system Chrome
	got1 := runInstall(1)
	env := InspectBrowserEnv(appDir, "")
	if !env.Ready || !env.HasPortableChrome || env.ActivePath != got1 || env.ActiveEngine != "内置便携版 Chrome 内核" {
		t.Fatalf("expected downloaded portable Chrome to take priority, got %+v (want path %q)", env, got1)
	}

	// Run 2: clean reinstall over existing directory increments RunSeq to 2
	got2 := runInstall(2)
	if got2 != got1 {
		t.Fatalf("expected same portable chrome path after reinstall, got %q vs %q", got2, got1)
	}
}

func TestUIBrowserPrefersStandardAndSuppressesCfTInfobar(t *testing.T) {
	appDir := t.TempDir()
	portable := filepath.Join(PortableChromeDir(appDir), "chrome-win64", "chrome.exe")
	sysChrome := `C:\Program Files\Google\Chrome\Application\chrome.exe`
	sysEdge := `C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`

	if !isPortableChromePath(appDir, portable) {
		t.Fatalf("expected portable path %q to be detected as portable Chrome for Testing", portable)
	}
	if isPortableChromePath(appDir, sysChrome) || isPortableChromePath(appDir, sysEdge) {
		t.Fatalf("standard Chrome/Edge must not be flagged as portable Chrome for Testing")
	}

	// 1) System Chrome + Portable -> UI window chooses System Chrome (isPortable=false)
	gotPath, isCfT := selectUIBrowser(appDir, "", sysChrome, sysEdge, "", portable)
	if gotPath != sysChrome || isCfT {
		t.Fatalf("expected System Chrome for UI shell, got (%q, %v)", gotPath, isCfT)
	}

	// 2) System Edge + Portable (most common Windows case after downloading portable Chrome) -> UI chooses Edge!
	gotPath, isCfT = selectUIBrowser(appDir, "", "", sysEdge, "", portable)
	if gotPath != sysEdge || isCfT {
		t.Fatalf("expected System Edge for UI shell when Chrome absent, got (%q, %v)", gotPath, isCfT)
	}

	// 3) Bare PC (only Portable Chrome available) -> UI falls back to Portable Chrome with isPortable=true
	gotPath, isCfT = selectUIBrowser(appDir, "", "", "", "", portable)
	if gotPath != portable || !isCfT {
		t.Fatalf("expected bare-PC portable fallback (%q, true), got (%q, %v)", portable, gotPath, isCfT)
	}

	// 4) Verify launch args: always --no-proxy-server; CfT-only --disable-infobars & --test-type=gpu
	stdArgs := strings.Join(buildControlPanelArgs("http://127.0.0.1:18080", "/tmp/p", false), " ")
	if !strings.Contains(stdArgs, "--no-proxy-server") || !strings.Contains(stdArgs, "--app=http://127.0.0.1:18080") {
		t.Fatalf("standard UI args missing --no-proxy-server or --app: %s", stdArgs)
	}
	if strings.Contains(stdArgs, "--test-type=gpu") || strings.Contains(stdArgs, "--disable-infobars") {
		t.Fatalf("standard Chrome/Edge UI args should not include CfT infobar flags: %s", stdArgs)
	}

	cftArgs := strings.Join(buildControlPanelArgs("http://127.0.0.1:18080", "/tmp/p", true), " ")
	if !strings.Contains(cftArgs, "--no-proxy-server") || !strings.Contains(cftArgs, "--disable-infobars") || !strings.Contains(cftArgs, "--test-type=gpu") {
		t.Fatalf("portable CfT fallback args must include --no-proxy-server, --disable-infobars, and --test-type=gpu: %s", cftArgs)
	}
}

func TestIndexHTMLHasNoRenderBlockingExternalStylesheet(t *testing.T) {
	html := string(indexHTML)
	headEnd := strings.Index(strings.ToLower(html), "</head>")
	if headEnd <= 0 {
		t.Fatalf("missing </head> in embedded indexHTML")
	}
	head := html[:headEnd]
	if strings.Contains(head, `<link rel="stylesheet"`) && strings.Contains(head, "https://") {
		t.Fatalf("embedded indexHTML <head> must NOT contain synchronous render-blocking external stylesheets (causes white screen on slow/offline networks)")
	}
}


