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

