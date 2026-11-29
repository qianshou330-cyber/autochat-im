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
