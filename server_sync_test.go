package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func makeTestJPEGBytes(t *testing.T, r, g, b uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 120, 90))
	c := color.RGBA{R: r, G: g, B: b, A: 255}
	for y := 0; y < 90; y++ {
		for x := 0; x < 120; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestServerAuthLoginCookieRateLimitAndLogout(t *testing.T) {
	auth := NewServerAuth("StrongPass99!")
	if !auth.Enabled() {
		t.Fatal("expected auth to be enabled")
	}

	inner := http.NewServeMux()
	inner.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("OK_HOME"))
	})
	inner.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "server_mode": true})
	})
	handler := auth.Wrap(inner)

	// 1. Unauthenticated browser request redirects to /login
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login" {
		t.Fatalf("expected 302 -> /login, got %d (%q)", rec.Code, rec.Header().Get("Location"))
	}

	// 2. Unauthenticated API request returns 401 JSON
	req = httptest.NewRequest(http.MethodGet, "/api/state", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /api/state, got %d", rec.Code)
	}

	// 3. /login page renders cleanly without auth
	req = httptest.NewRequest(http.MethodGet, "/login", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "云端控制台") {
		t.Fatalf("expected login HTML page, got %d", rec.Code)
	}

	// 4. Rate limit kicks in after 5 failed password attempts from the same IP
	for i := 0; i < authMaxFails; i++ {
		req = httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"password":"wrong"}`))
		req.RemoteAddr = "198.51.100.10:12345"
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i+1, rec.Code)
		}
	}
	// Even with the right password, locked IP gets 429
	req = httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"password":"StrongPass99!"}`))
	req.RemoteAddr = "198.51.100.10:12346"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 rate-limit lockout, got %d", rec.Code)
	}

	// 5. Valid login from another IP issues HttpOnly session cookie
	req = httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"password":"StrongPass99!"}`))
	req.RemoteAddr = "203.0.113.5:50000"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid login, got %d: %s", rec.Code, rec.Body.String())
	}
	var sessionCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == authCookieName {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly || sessionCookie.Value == "" {
		t.Fatalf("expected HttpOnly %s cookie, got %+v", authCookieName, sessionCookie)
	}

	// 6. Session cookie grants access to both / and /api/state
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(sessionCookie)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "OK_HOME" {
		t.Fatalf("expected OK_HOME with session cookie, got %d %q", rec.Code, rec.Body.String())
	}

	// 7. X-AutoChat-Token header grants API access without cookie
	req = httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req.Header.Set(authTokenHeader, "StrongPass99!")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid X-AutoChat-Token, got %d", rec.Code)
	}

	// 8. Logout clears cookie
	req = httptest.NewRequest(http.MethodPost, "/api/logout", nil)
	req.AddCookie(sessionCookie)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on logout, got %d", rec.Code)
	}
	cleared := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == authCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("expected logout to expire session cookie")
	}

	// 9. Disabled auth (desktop default) passes through cleanly
	noAuth := NewServerAuth("")
	if noAuth.Enabled() {
		t.Fatal("empty password should disable auth")
	}
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	noAuth.Wrap(inner).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "OK_HOME" {
		t.Fatalf("expected pass-through when auth disabled, got %d", rec.Code)
	}
}

func TestSyncExportImportZipAndIncrementalPushPull(t *testing.T) {
	srcDir := t.TempDir()
	avBytes := makeTestJPEGBytes(t, 210, 80, 60)
	dnBytes := makeTestJPEGBytes(t, 40, 170, 90)

	if err := SaveRawSyncAsset(srcDir, "avatars", "av_01.jpg", avBytes); err != nil {
		t.Fatalf("save avatar: %v", err)
	}
	if err := SaveRawSyncAsset(srcDir, "dining_photos", "dn_01.jpg", dnBytes); err != nil {
		t.Fatalf("save dining: %v", err)
	}

	srcCfg := DefaultConfig()
	srcCfg.GroupID = "889977"
	srcCfg.MessageText = "测试同步话术"
	srcCfg.BrowserPath = `C:\Program Files\Google\Chrome\Application\chrome.exe`
	srcCfg.SyncServerURL = "http://example.invalid:18080"
	srcCfg.SyncToken = "SuperSecretToken!"
	srcCfg.StartAccountIndex = 12
	srcCfg.Normalize()

	// 1. Export portable zip backup and confirm sync_token is stripped
	var zipBuf bytes.Buffer
	if err := ExportSyncZip(&zipBuf, srcDir, srcCfg); err != nil {
		t.Fatalf("ExportSyncZip failed: %v", err)
	}
	if bytes.Contains(zipBuf.Bytes(), []byte("SuperSecretToken!")) {
		t.Fatal("exported zip must not contain sync_token")
	}

	// 2. Import into fresh destination dir & verify cross-OS browser_path sanitization + sync credential preservation
	dstDir := t.TempDir()
	dstCurrent := DefaultConfig()
	dstCurrent.SyncServerURL = "http://keep.local:18080"
	dstCurrent.SyncToken = "KeepMyLocalToken"
	dstCurrent.Normalize()

	merged, stats, err := ImportSyncData(dstDir, zipBuf.Bytes(), dstCurrent)
	if err != nil {
		t.Fatalf("ImportSyncData failed: %v", err)
	}
	if !stats.ConfigRestored || stats.AvatarsAdded != 1 || stats.DiningAdded != 1 {
		t.Fatalf("unexpected import stats: %+v", stats)
	}
	if merged.GroupID != "889977" || merged.MessageText != "测试同步话术" || merged.StartAccountIndex != 12 {
		t.Fatalf("config fields not restored cleanly: %+v", merged)
	}
	if runtime.GOOS != "windows" && merged.BrowserPath != "" {
		t.Fatalf("expected non-existent Windows browser_path to be cleared on %s, got %q", runtime.GOOS, merged.BrowserPath)
	}
	if merged.SyncServerURL != "http://keep.local:18080" || merged.SyncToken != "KeepMyLocalToken" {
		t.Fatalf("expected local sync credentials to be preserved, got url=%q tok=%q", merged.SyncServerURL, merged.SyncToken)
	}

	// 3. ZipSlip defense: crafted archive with ../evil.txt must never escape destination
	var badZip bytes.Buffer
	zw := zip.NewWriter(&badZip)
	f1, _ := zw.Create("config.json")
	_, _ = f1.Write([]byte(`{"group_id":"123"}`))
	f2, _ := zw.Create("../evil.txt")
	_, _ = f2.Write([]byte("pwned"))
	f3, _ := zw.Create("avatars/../../evil2.jpg")
	_, _ = f3.Write(avBytes)
	_ = zw.Close()

	slipDir := t.TempDir()
	_, _, err = ImportSyncData(slipDir, badZip.Bytes(), DefaultConfig())
	if err != nil {
		// Rejecting traversal or safely ignoring unsafe entries are both valid; ensure no file escaped.
	}
	if _, statErr := os.Stat(filepath.Join(filepath.Dir(slipDir), "evil.txt")); statErr == nil {
		t.Fatal("ZipSlip vulnerability: evil.txt written outside target directory")
	}
	if _, statErr := os.Stat(filepath.Join(filepath.Dir(slipDir), "evil2.jpg")); statErr == nil {
		t.Fatal("ZipSlip vulnerability: evil2.jpg written outside target directory")
	}

	// 4. End-to-end incremental Push + Pull over HTTP with ServerAuth
	serverDir := t.TempDir()
	serverCfg := DefaultConfig()
	serverAuth := NewServerAuth("SyncSecret2026")

	srvMux := http.NewServeMux()
	srvMux.HandleFunc("/api/sync/manifest", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "manifest": BuildSyncManifest(serverDir, serverCfg)})
	})
	srvMux.HandleFunc("/api/sync/upload-asset", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if err := SaveRawSyncAsset(serverDir, r.URL.Query().Get("kind"), r.URL.Query().Get("name"), raw); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	srvMux.HandleFunc("/api/sync/import", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		m, st, ierr := ImportSyncData(serverDir, raw, serverCfg)
		if ierr != nil {
			writeJSON(w, map[string]any{"ok": false, "error": ierr.Error()})
			return
		}
		serverCfg = m
		writeJSON(w, map[string]any{"ok": true, "stats": st})
	})
	srvMux.HandleFunc("/api/avatars/file", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join(AvatarsDir(serverDir), filepath.Base(r.URL.Query().Get("name"))))
	})
	srvMux.HandleFunc("/api/dining/file", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join(DiningPhotosDir(serverDir), filepath.Base(r.URL.Query().Get("name"))))
	})

	ts := httptest.NewServer(serverAuth.Wrap(srvMux))
	defer ts.Close()

	// Wrong token must fail fast
	if _, err := PushDataToRemoteServer(context.Background(), srcDir, ts.URL, "WrongPass", srcCfg, nil); err == nil {
		t.Fatal("expected push with wrong token to fail")
	}

	// First push transfers 1 avatar + 1 dining photo + config
	push1, err := PushDataToRemoteServer(context.Background(), srcDir, ts.URL, "SyncSecret2026", srcCfg, nil)
	if err != nil {
		t.Fatalf("first PushDataToRemoteServer failed: %v", err)
	}
	if !push1.ConfigRestored || push1.AvatarsAdded != 1 || push1.DiningAdded != 1 {
		t.Fatalf("unexpected first push stats: %+v", push1)
	}
	if serverCfg.GroupID != "889977" {
		t.Fatalf("expected server config group_id=889977, got %q", serverCfg.GroupID)
	}

	// Second push skips already-present images via SHA-256 delta check
	push2, err := PushDataToRemoteServer(context.Background(), srcDir, ts.URL, "SyncSecret2026", srcCfg, nil)
	if err != nil {
		t.Fatalf("second PushDataToRemoteServer failed: %v", err)
	}
	if push2.AvatarsAdded != 0 || push2.AvatarsSkipped != 1 || push2.DiningAdded != 0 || push2.DiningSkipped != 1 {
		t.Fatalf("expected incremental skip on second push, got %+v", push2)
	}

	// Pull onto a brand-new client directory downloads both images and config
	clientDir := t.TempDir()
	pulledCfg, pull1, err := PullDataFromRemoteServer(context.Background(), clientDir, ts.URL, "SyncSecret2026", DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("first PullDataFromRemoteServer failed: %v", err)
	}
	if !pull1.ConfigRestored || pull1.AvatarsAdded != 1 || pull1.DiningAdded != 1 {
		t.Fatalf("unexpected first pull stats: %+v", pull1)
	}
	if pulledCfg.GroupID != "889977" || pulledCfg.SyncToken != "SyncSecret2026" {
		t.Fatalf("unexpected pulled config: %+v", pulledCfg)
	}

	// Second pull skips existing images
	_, pull2, err := PullDataFromRemoteServer(context.Background(), clientDir, ts.URL, "SyncSecret2026", pulledCfg, nil)
	if err != nil {
		t.Fatalf("second PullDataFromRemoteServer failed: %v", err)
	}
	if pull2.AvatarsAdded != 0 || pull2.AvatarsSkipped != 1 || pull2.DiningAdded != 0 || pull2.DiningSkipped != 1 {
		t.Fatalf("expected incremental skip on second pull, got %+v", pull2)
	}
}

func TestUpdaterLinuxManifestAndVerify(t *testing.T) {
	bot := NewBot(t.TempDir(), false)
	upd := NewUpdater(bot)
	upd.SetManagedRestart(true)

	// 1. Unified latest.json with both Windows and Linux download URLs
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/both":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version":            "9.9.9",
				"notes":              "Cross-platform test release",
				"download_url":       "https://example.invalid/AutoChat.exe",
				"sha256":             "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				"linux_download_url": "https://example.invalid/autochat-linux-amd64",
				"linux_sha256":       "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			})
		case "/win-only":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version":      "9.9.9",
				"notes":        "Windows only release",
				"download_url": "https://example.invalid/AutoChat.exe",
				"sha256":       "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			})
		}
	}))
	defer ts.Close()

	infoBoth := upd.CheckUpdate(context.Background(), ts.URL+"/both")
	if infoBoth.Error != "" || !infoBoth.HasUpdate {
		t.Fatalf("expected update found, got %+v", infoBoth)
	}
	if runtime.GOOS == "linux" {
		if infoBoth.DownloadURL != "https://example.invalid/autochat-linux-amd64" || infoBoth.SHA256 != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
			t.Fatalf("linux should select linux_download_url & linux_sha256, got %+v", infoBoth)
		}
		infoWinOnly := upd.CheckUpdate(context.Background(), ts.URL+"/win-only")
		if infoWinOnly.DownloadURL != "" {
			t.Fatalf("linux must not select a .exe download URL, got %q", infoWinOnly.DownloadURL)
		}
	}

	// 2. Verify downloaded binary header + SHA-256 validation
	tmpBin := filepath.Join(t.TempDir(), "testbin")
	payload := make([]byte, 2048)
	if runtime.GOOS == "windows" {
		payload[0], payload[1] = 'M', 'Z'
	} else {
		payload[0], payload[1], payload[2], payload[3] = 0x7f, 'E', 'L', 'F'
	}
	if err := os.WriteFile(tmpBin, payload, 0755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	if err := verifyDownloadedBinary(tmpBin, hexSum, hexSum); err != nil {
		t.Fatalf("expected valid binary to pass verification, got %v", err)
	}
	if err := verifyDownloadedBinary(tmpBin, strings.Repeat("0", 64), hexSum); err == nil {
		t.Fatal("expected mismatched SHA-256 to fail verification")
	}
}

func TestEmbeddedNunitoFontAndAuthBypass(t *testing.T) {
	if len(nunitoLatinWOFF2) < 10000 {
		t.Fatalf("expected embedded nunito-latin.woff2 >= 10KB, got %d bytes", len(nunitoLatinWOFF2))
	}
	if string(nunitoLatinWOFF2[:4]) != "wOF2" {
		t.Fatalf("expected valid wOF2 magic header, got %q", string(nunitoLatinWOFF2[:4]))
	}

	auth := NewServerAuth("FontGatePass99!")
	inner := http.NewServeMux()
	inner.HandleFunc("/fonts/nunito-latin.woff2", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "font/woff2")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		_, _ = w.Write(nunitoLatinWOFF2)
	})
	handler := auth.Wrap(inner)

	// Font must be served publicly without auth so /login can render rounded digits offline
	req := httptest.NewRequest(http.MethodGet, "/fonts/nunito-latin.woff2", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /fonts/nunito-latin.woff2 without auth, got %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "font/woff2" {
		t.Fatalf("expected Content-Type font/woff2, got %q", got)
	}
	if !bytes.Equal(rec.Body.Bytes(), nunitoLatinWOFF2) {
		t.Fatalf("font response body mismatch (got %d bytes, want %d)", rec.Body.Len(), len(nunitoLatinWOFF2))
	}

	// /login page should declare both local Nunito Variable and ZeoSeven LXGW 975 Yuan SC
	req = httptest.NewRequest(http.MethodGet, "/login", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /login, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "/fonts/nunito-latin.woff2") || !strings.Contains(body, `referrerpolicy="no-referrer" href="https://fontsapi.zeoseven.com/184/main/result.css"`) || !strings.Contains(body, `media="print"`) {
		t.Fatalf("expected /login page to include embedded Nunito and non-blocking no-referrer LXGW 975 Yuan SC font declarations")
	}
	htmlStr := string(indexHTML)
	if !strings.Contains(htmlStr, "https://fontsapi.zeoseven.com/184/main/result.css") || !strings.Contains(htmlStr, "no-referrer") {
		t.Fatalf("expected ui/index.html to include async no-referrer LXGW 975 Yuan SC font loader")
	}
}

