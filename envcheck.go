package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ChromeInstallProgress tracks real-time download & extraction progress for the portable Chrome kernel.
type ChromeInstallProgress struct {
	RunSeq     int64   `json:"run_seq,omitempty"`
	Stage      string  `json:"stage"`      // idle, resolving, downloading, extracting, done, error
	Percent    int     `json:"percent"`    // 0-100
	Downloaded int64   `json:"downloaded"` // bytes
	Total      int64   `json:"total"`      // bytes
	SpeedKBps  float64 `json:"speed_kbps"`
	Version    string  `json:"version"`
	Source     string  `json:"source"`
	Message    string  `json:"message"`
}

// FallbackChromeForTestingVersion is a verified Stable Chrome for Testing build hosted on both npmmirror and Google CDN.
const FallbackChromeForTestingVersion = "158.0.8127.88"

// Package-level endpoint variables so unit tests can mock the version manifest & zip mirrors cleanly.
var (
	cftGoogleManifestURL = "https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions-with-downloads.json"
	cftNpmMirrorListURL  = "https://registry.npmmirror.com/-/binary/chrome-for-testing/"
	cftMirrorURLBuilder  = func(version, plat string) []chromeMirrorCandidate {
		return []chromeMirrorCandidate{
			{
				name: "国内高速镜像 (npmmirror)",
				url:  fmt.Sprintf("https://cdn.npmmirror.com/binaries/chrome-for-testing/%s/%s/chrome-%s.zip", version, plat, plat),
			},
			{
				name: "Google 官方镜像",
				url:  fmt.Sprintf("https://storage.googleapis.com/chrome-for-testing-public/%s/%s/chrome-%s.zip", version, plat, plat),
			},
		}
	}
)

type chromeMirrorCandidate struct {
	name string
	url  string
}

type EnvInstaller struct {
	mu         sync.Mutex
	bot        *Bot
	appDir     string
	installing bool
	runSeq     int64
	progress   ChromeInstallProgress
}

func NewEnvInstaller(bot *Bot, appDir string) *EnvInstaller {
	return &EnvInstaller{
		bot:    bot,
		appDir: appDir,
		progress: ChromeInstallProgress{
			Stage: "idle",
		},
	}
}

func (e *EnvInstaller) Snapshot() ChromeInstallProgress {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.progress
}

func (e *EnvInstaller) IsInstalling() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.installing
}

// MarkBrowserReady resets a finished "done" state back to "idle" once the embedded browser has finished
// restarting on the newly installed kernel, preventing page reloads or modal re-checks from re-triggering
// stale completion overlays.
func (e *EnvInstaller) MarkBrowserReady() {
	e.mu.Lock()
	if !e.installing && e.progress.Stage == "done" {
		e.progress = ChromeInstallProgress{
			RunSeq: e.runSeq,
			Stage:  "idle",
		}
	}
	e.mu.Unlock()
}

func (e *EnvInstaller) emitProgress(p ChromeInstallProgress) {
	e.mu.Lock()
	if p.RunSeq == 0 {
		p.RunSeq = e.runSeq
	}
	e.progress = p
	e.mu.Unlock()
	if e.bot != nil {
		e.bot.broadcast("env_progress", p)
	}
}

// StartInstall kicks off asynchronous portable Chrome download & extraction into PortableChromeDir(appDir).
func (e *EnvInstaller) StartInstall(onComplete func(chromePath string), onError func(err error)) error {
	e.mu.Lock()
	if e.installing {
		e.mu.Unlock()
		return errors.New("正在下载安装便携版 Chrome 内核，请稍候...")
	}
	e.installing = true
	e.runSeq++
	seq := e.runSeq
	e.mu.Unlock()

	go func() {
		defer func() {
			e.mu.Lock()
			e.installing = false
			e.mu.Unlock()
		}()
		path, err := e.installSync(context.Background())
		if err != nil {
			if e.bot != nil {
				e.bot.Log("error", "自动下载安装便携版 Chrome 内核失败: %v", err)
			}
			e.emitProgress(ChromeInstallProgress{
				RunSeq:  seq,
				Stage:   "error",
				Percent: 0,
				Message: err.Error(),
			})
			if onError != nil {
				onError(err)
			}
			return
		}
		if e.bot != nil {
			e.bot.Log("ok", "便携版谷歌 Chrome 内核安装完成: %s", path)
		}
		e.emitProgress(ChromeInstallProgress{
			RunSeq:  seq,
			Stage:   "done",
			Percent: 100,
			Message: "便携版谷歌 Chrome 内核安装完成，正在启动浏览器...",
		})
		if onComplete != nil {
			onComplete(path)
		}
	}()
	return nil
}

// installSync resolves the latest Stable Chrome for Testing build, downloads it with multi-mirror fallback,
// extracts it atomically into PortableChromeDir, and returns the installed executable path.
func (e *EnvInstaller) installSync(ctx context.Context) (string, error) {
	plat := chromePlatformKey()
	destRoot := PortableChromeDir(e.appDir)
	if err := os.MkdirAll(destRoot, 0755); err != nil {
		return "", fmt.Errorf("创建便携版 Chrome 目录失败: %w", err)
	}

	e.emitProgress(ChromeInstallProgress{
		Stage:   "resolving",
		Percent: 2,
		Message: "正在获取最新稳定版谷歌 Chrome 便携内核下载地址...",
	})
	if e.bot != nil {
		e.bot.Log("info", "正在解析便携版谷歌 Chrome 内核（%s）下载地址...", plat)
	}

	version, directGoogleURL := resolveChromeForTestingVersion(ctx, plat)
	mirrors := cftMirrorURLBuilder(version, plat)
	if directGoogleURL != "" {
		exists := false
		for _, m := range mirrors {
			if m.url == directGoogleURL {
				exists = true
				break
			}
		}
		if !exists {
			mirrors = append(mirrors, chromeMirrorCandidate{name: "Google 官方源", url: directGoogleURL})
		}
	}

	zipTmp := filepath.Join(destRoot, "chrome-download.zip.tmp")
	_ = os.Remove(zipTmp)
	defer os.Remove(zipTmp)

	var dlErr error
	for i, m := range mirrors {
		if e.bot != nil {
			e.bot.Log("info", "尝试从 %s 下载便携版 Chrome v%s...", m.name, version)
		}
		dlErr = e.downloadArchive(ctx, m.url, m.name, version, zipTmp)
		if dlErr == nil {
			break
		}
		if e.bot != nil && i+1 < len(mirrors) {
			e.bot.Log("warn", "%s 下载失败（%v），自动切换备用高速镜像...", m.name, dlErr)
		}
	}
	if dlErr != nil {
		return "", fmt.Errorf("所有镜像均下载失败: %w", dlErr)
	}

	e.emitProgress(ChromeInstallProgress{
		Stage:   "extracting",
		Percent: 86,
		Version: version,
		Message: "下载完成，正在解压便携版 Chrome 内核到本机缓存目录...",
	})
	if e.bot != nil {
		e.bot.Log("info", "便携版 Chrome 压缩包下载完成，正在解压安装...")
	}

	stageDir := filepath.Join(destRoot, ".extracting")
	_ = os.RemoveAll(stageDir)
	if err := extractZipSafe(zipTmp, stageDir, func(pct int) {
		e.emitProgress(ChromeInstallProgress{
			Stage:   "extracting",
			Percent: 86 + pct*12/100,
			Version: version,
			Message: fmt.Sprintf("正在解压便携版 Chrome 内核... (%d%%)", pct),
		})
	}); err != nil {
		_ = os.RemoveAll(stageDir)
		return "", fmt.Errorf("解压便携版 Chrome 失败: %w", err)
	}

	// Move extracted top-level directory (e.g. chrome-win64) atomically into destRoot
	targetSub := "chrome-" + plat
	extractedSub := filepath.Join(stageDir, targetSub)
	finalSub := filepath.Join(destRoot, targetSub)
	// If replacing an existing portable Chrome install, close the embedded browser first so Windows releases chrome.exe file locks.
	if _, statErr := os.Stat(finalSub); statErr == nil && e.bot != nil {
		e.bot.CloseBrowser()
		time.Sleep(350 * time.Millisecond)
	}
	if st, err := os.Stat(extractedSub); err == nil && st.IsDir() {
		_ = os.RemoveAll(finalSub)
		if err := os.Rename(extractedSub, finalSub); err != nil {
			_ = os.RemoveAll(stageDir)
			return "", fmt.Errorf("安装便携版 Chrome 目录失败: %w", err)
		}
		_ = os.RemoveAll(stageDir)
	} else {
		// Fallback if archive had flat structure
		_ = os.RemoveAll(finalSub)
		if err := os.Rename(stageDir, finalSub); err != nil {
			_ = os.RemoveAll(stageDir)
			return "", fmt.Errorf("安装便携版 Chrome 目录失败: %w", err)
		}
	}

	chromePath := FindPortableChrome(e.appDir)
	if chromePath == "" {
		return "", errors.New("解压完成但未找到 chrome 可执行文件，请重试")
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(chromePath, 0755)
	}
	return chromePath, nil
}

func resolveChromeForTestingVersion(ctx context.Context, plat string) (string, string) {
	client := &http.Client{Timeout: 8 * time.Second}

	// 1) Try official Chrome for Testing Stable JSON (fast globally)
	if cftGoogleManifestURL != "" {
		if req, err := http.NewRequestWithContext(ctx, http.MethodGet, cftGoogleManifestURL, nil); err == nil {
			req.Header.Set("User-Agent", "AutoChat/"+AppVersion)
			if resp, err := client.Do(req); err == nil {
				body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
				resp.Body.Close()
				if rerr == nil && resp.StatusCode == http.StatusOK {
					var manifest struct {
						Channels struct {
							Stable struct {
								Version   string `json:"version"`
								Downloads struct {
									Chrome []struct {
										Platform string `json:"platform"`
										URL      string `json:"url"`
									} `json:"chrome"`
								} `json:"downloads"`
							} `json:"Stable"`
						} `json:"channels"`
					}
					if json.Unmarshal(body, &manifest) == nil && manifest.Channels.Stable.Version != "" {
						ver := manifest.Channels.Stable.Version
						for _, d := range manifest.Channels.Stable.Downloads.Chrome {
							if d.Platform == plat && d.URL != "" {
								return ver, d.URL
							}
						}
						return ver, ""
					}
				}
			}
		}
	}

	// 2) Fallback: Mainland China npmmirror directory listing
	if cftNpmMirrorListURL != "" {
		if req, err := http.NewRequestWithContext(ctx, http.MethodGet, cftNpmMirrorListURL, nil); err == nil {
			req.Header.Set("User-Agent", "AutoChat/"+AppVersion)
			if resp, err := client.Do(req); err == nil {
				body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
				resp.Body.Close()
				if rerr == nil && resp.StatusCode == http.StatusOK {
					var entries []struct {
						Name string `json:"name"`
						Type string `json:"type"`
					}
					if json.Unmarshal(body, &entries) == nil && len(entries) > 0 {
						for i := len(entries) - 1; i >= 0; i-- {
							name := strings.TrimSuffix(entries[i].Name, "/")
							if entries[i].Type == "dir" && len(name) > 0 && name[0] >= '0' && name[0] <= '9' {
								return name, ""
							}
						}
					}
				}
			}
		}
	}

	// 3) Guaranteed verified Stable fallback
	return FallbackChromeForTestingVersion, ""
}

func (e *EnvInstaller) downloadArchive(ctx context.Context, dlURL, sourceName, version, destPath string) error {
	client := &http.Client{Timeout: 15 * time.Minute}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "AutoChat/"+AppVersion)

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	defer out.Close()

	total := resp.ContentLength
	var downloaded int64
	buf := make([]byte, 64*1024)
	start := time.Now()
	lastEmit := time.Time{}

	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return werr
			}
			downloaded += int64(n)
			now := time.Now()
			if now.Sub(lastEmit) >= 180*time.Millisecond {
				lastEmit = now
				elapsed := now.Sub(start).Seconds()
				speed := 0.0
				if elapsed > 0.05 {
					speed = float64(downloaded) / 1024.0 / elapsed
				}
				pct := 5
				msg := fmt.Sprintf("正在从%s下载 Chrome v%s... %.1f MB (%.0f KB/s)",
					sourceName, version, float64(downloaded)/(1024*1024), speed)
				if total > 0 {
					pct = 5 + int(downloaded*80/total)
					if pct > 85 {
						pct = 85
					}
					msg = fmt.Sprintf("正在从%s下载 Chrome v%s... %.1f / %.1f MB (%d%% · %.0f KB/s)",
						sourceName, version, float64(downloaded)/(1024*1024), float64(total)/(1024*1024),
						int(downloaded*100/total), speed)
				}
				e.emitProgress(ChromeInstallProgress{
					Stage:      "downloading",
					Percent:    pct,
					Downloaded: downloaded,
					Total:      total,
					SpeedKBps:  speed,
					Version:    version,
					Source:     sourceName,
					Message:    msg,
				})
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	if downloaded < 1024 {
		return errors.New("下载的内核压缩包过小或损坏")
	}
	return out.Sync()
}

// extractZipSafe extracts a zip archive into dstDir while preventing Zip-Slip directory traversal.
func extractZipSafe(zipPath, dstDir string, onPercent func(pct int)) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()

	absDst, err := filepath.Abs(dstDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absDst, 0755); err != nil {
		return err
	}

	totalFiles := len(r.File)
	lastPct := -1
	for i, f := range r.File {
		targetPath := filepath.Join(absDst, filepath.FromSlash(f.Name))
		absTarget, err := filepath.Abs(targetPath)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(absTarget, absDst+string(os.PathSeparator)) && absTarget != absDst {
			return fmt.Errorf("检测到不安全的压缩包路径: %s", f.Name)
		}

		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(absTarget, 0755); err != nil {
				return err
			}
		} else {
			if err := os.MkdirAll(filepath.Dir(absTarget), 0755); err != nil {
				return err
			}
			mode := f.Mode()
			if mode == 0 {
				mode = 0644
			}
			src, err := f.Open()
			if err != nil {
				return err
			}
			dst, err := os.OpenFile(absTarget, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				_ = src.Close()
				return err
			}
			_, cerr := io.Copy(dst, src)
			_ = src.Close()
			if err := dst.Close(); err != nil && cerr == nil {
				cerr = err
			}
			if cerr != nil {
				return cerr
			}
		}

		if onPercent != nil && totalFiles > 0 {
			pct := (i + 1) * 100 / totalFiles
			if pct != lastPct && (pct%5 == 0 || i+1 == totalFiles) {
				lastPct = pct
				onPercent(pct)
			}
		}
	}
	return nil
}
