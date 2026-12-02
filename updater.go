package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AppVersion can be bumped via -ldflags "-X main.AppVersion=1.0.1" at release time.
var AppVersion = "1.0.0"

const AppAuthor = "新一"

type UpdateInfo struct {
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	HasUpdate      bool   `json:"has_update"`
	Notes          string `json:"notes"`
	DownloadURL    string `json:"download_url"`
	SHA256         string `json:"sha256,omitempty"`
	PublishedAt    string `json:"published_at,omitempty"`
	CheckedAt      string `json:"checked_at"`
	Error          string `json:"error,omitempty"`
}

type UpdateProgress struct {
	Stage      string  `json:"stage"`      // idle, checking, downloading, verifying, installing, restarting, error
	Percent    int     `json:"percent"`    // 0-100
	Downloaded int64   `json:"downloaded"` // bytes
	Total      int64   `json:"total"`      // bytes (-1 if unknown)
	SpeedKBps  float64 `json:"speed_kbps"`
	Message    string  `json:"message"`
}

type Updater struct {
	mu             sync.Mutex
	bot            *Bot
	updating       bool
	managedRestart bool
	lastInfo       *UpdateInfo
	progress       UpdateProgress
}

func NewUpdater(bot *Bot) *Updater {
	return &Updater{
		bot: bot,
		progress: UpdateProgress{
			Stage:   "idle",
			Message: "",
		},
	}
}

// SetManagedRestart switches self-update restarts to exit cleanly after swapping the binary,
// letting systemd (Restart=always) cleanly relaunch the updated server daemon without port races.
func (u *Updater) SetManagedRestart(managed bool) {
	u.mu.Lock()
	u.managedRestart = managed
	u.mu.Unlock()
}

func (u *Updater) Snapshot() (*UpdateInfo, UpdateProgress) {
	u.mu.Lock()
	defer u.mu.Unlock()
	var infoCopy *UpdateInfo
	if u.lastInfo != nil {
		c := *u.lastInfo
		infoCopy = &c
	}
	return infoCopy, u.progress
}

func (u *Updater) emitProgress(p UpdateProgress) {
	u.mu.Lock()
	u.progress = p
	u.mu.Unlock()
	u.bot.broadcast("update_progress", p)
}

// CleanupOldBinary removes the .old backup left behind after a self-update restart.
func CleanupOldBinary() {
	exe, err := currentExecutablePath()
	if err != nil {
		return
	}
	oldPath := exe + ".old"
	newPath := exe + ".new"
	_ = os.Remove(newPath)
	if _, err := os.Stat(oldPath); err != nil {
		return
	}
	go func() {
		for i := 0; i < 30; i++ {
			if err := os.Remove(oldPath); err == nil || os.IsNotExist(err) {
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
	}()
}

func currentExecutablePath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return exe, nil
}

// CompareVersion returns >0 if a > b, 0 if equal, <0 if a < b.
func CompareVersion(a, b string) int {
	pa := parseSemver(a)
	pb := parseSemver(b)
	for i := 0; i < 3; i++ {
		if pa[i] > pb[i] {
			return 1
		}
		if pa[i] < pb[i] {
			return -1
		}
	}
	return 0
}

func parseSemver(v string) [3]int {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(strings.TrimPrefix(v, "v"), "V")
	if idx := strings.IndexAny(v, "-+"); idx != -1 {
		v = v[:idx]
	}
	parts := strings.Split(v, ".")
	var out [3]int
	for i := 0; i < 3 && i < len(parts); i++ {
		n, err := strconv.Atoi(strings.TrimSpace(parts[i]))
		if err == nil {
			out[i] = n
		}
	}
	return out
}

var (
	sha256LineRe    = regexp.MustCompile(`(?i)sha256[:\s=]+([0-9a-f]{64})`)
	ghReleaseAPIRe  = regexp.MustCompile(`^https://api\.github\.com/repos/([^/]+/[^/]+)/releases/latest/?$`)
)

func buildManifestCandidates(updateURL string) []string {
	if m := ghReleaseAPIRe.FindStringSubmatch(updateURL); len(m) == 2 {
		cdnURL := "https://github.com/" + m[1] + "/releases/latest/download/latest.json"
		return []string{
			cdnURL,
			"https://ghfast.top/" + cdnURL,
			updateURL,
		}
	}
	return []string{updateURL}
}

// CheckUpdate queries either a generic latest.json manifest or a GitHub Releases API endpoint,
// automatically preferring the zero-rate-limit GitHub Releases CDN latest.json with mirror fallback.
func (u *Updater) CheckUpdate(ctx context.Context, updateURL string) UpdateInfo {
	info := UpdateInfo{
		CurrentVersion: AppVersion,
		CheckedAt:      time.Now().Format("15:04:05"),
	}
	updateURL = strings.TrimSpace(updateURL)
	if updateURL == "" {
		info.Error = "未配置更新源地址"
		return info
	}

	client := &http.Client{Timeout: 12 * time.Second}
	candidates := buildManifestCandidates(updateURL)
	var body []byte
	var lastErr string

	for _, candidate := range candidates {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, candidate, nil)
		if err != nil {
			lastErr = fmt.Sprintf("更新地址格式错误: %v", err)
			continue
		}
		req.Header.Set("User-Agent", "AutoChat/"+AppVersion)
		req.Header.Set("Accept", "application/vnd.github+json, application/json")
		req.Header.Set("Cache-Control", "no-cache")

		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Sprintf("连接更新服务器失败: %v", err)
			continue
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
		resp.Body.Close()

		if resp.StatusCode == http.StatusNotFound {
			lastErr = "更新源暂未发布任何版本（404）"
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Sprintf("更新服务器返回异常状态码: HTTP %d", resp.StatusCode)
			continue
		}
		if rerr != nil {
			lastErr = fmt.Sprintf("读取更新信息失败: %v", rerr)
			continue
		}
		if len(data) > 0 && strings.HasPrefix(strings.TrimSpace(string(data)), "{") {
			body = data
			break
		}
		lastErr = "更新源返回了非 JSON 内容"
	}

	if len(body) == 0 {
		if lastErr == "" {
			lastErr = "无法获取更新信息"
		}
		info.Error = lastErr
		return info
	}

	// Parse unified JSON supporting both custom latest.json (Windows + Linux) and GitHub Releases API.
	var payload struct {
		// Custom manifest fields
		Version          string `json:"version"`
		Notes            string `json:"notes"`
		DownloadURL      string `json:"download_url"`
		SHA256           string `json:"sha256"`
		LinuxDownloadURL string `json:"linux_download_url"`
		LinuxSHA256      string `json:"linux_sha256"`
		PublishedAt      string `json:"published_at"`

		// GitHub Releases API fields
		TagName string `json:"tag_name"`
		Body    string `json:"body"`
		Assets  []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		info.Error = fmt.Sprintf("解析更新清单 JSON 失败: %v", err)
		return info
	}

	latestVer := strings.TrimSpace(payload.Version)
	notes := strings.TrimSpace(payload.Notes)
	dlURL := strings.TrimSpace(payload.DownloadURL)
	expectedSHA := strings.TrimSpace(payload.SHA256)

	if runtime.GOOS == "linux" {
		if lurl := strings.TrimSpace(payload.LinuxDownloadURL); lurl != "" {
			dlURL = lurl
			expectedSHA = strings.TrimSpace(payload.LinuxSHA256)
		} else if strings.HasSuffix(strings.ToLower(dlURL), ".exe") {
			// Never download a Windows .exe onto a Linux server
			dlURL = ""
			expectedSHA = ""
		}
	}

	if latestVer == "" && payload.TagName != "" {
		latestVer = strings.TrimSpace(payload.TagName)
	}
	if notes == "" && payload.Body != "" {
		notes = strings.TrimSpace(payload.Body)
	}
	if dlURL == "" && len(payload.Assets) > 0 {
		// Pick the platform-appropriate binary asset from GitHub Releases
		for _, a := range payload.Assets {
			lower := strings.ToLower(a.Name)
			if runtime.GOOS == "windows" {
				if strings.HasSuffix(lower, ".exe") {
					dlURL = a.BrowserDownloadURL
					break
				}
			} else if runtime.GOOS == "linux" {
				if strings.Contains(lower, "linux") && !strings.HasSuffix(lower, ".zip") {
					dlURL = a.BrowserDownloadURL
					break
				}
			}
		}
		if dlURL == "" && runtime.GOOS != "windows" {
			for _, a := range payload.Assets {
				lower := strings.ToLower(a.Name)
				if !strings.HasSuffix(lower, ".exe") && !strings.HasSuffix(lower, ".zip") && !strings.HasSuffix(lower, ".txt") && !strings.HasSuffix(lower, ".json") {
					dlURL = a.BrowserDownloadURL
					break
				}
			}
		}
	}
	if expectedSHA == "" && notes != "" {
		if m := sha256LineRe.FindStringSubmatch(notes); len(m) == 2 {
			expectedSHA = strings.ToLower(m[1])
		}
	}

	if latestVer == "" {
		info.Error = "更新清单中缺少版本号字段"
		return info
	}

	info.LatestVersion = strings.TrimPrefix(strings.TrimPrefix(latestVer, "v"), "V")
	info.Notes = notes
	info.DownloadURL = dlURL
	info.SHA256 = strings.ToLower(expectedSHA)
	info.PublishedAt = payload.PublishedAt
	info.HasUpdate = CompareVersion(info.LatestVersion, AppVersion) > 0

	u.mu.Lock()
	c := info
	u.lastInfo = &c
	u.mu.Unlock()

	if info.HasUpdate {
		u.bot.broadcast("update_available", info)
	}
	return info
}

// StartApplyUpdate downloads the new binary, verifies it, swaps it atomically,
// launches the updated executable, and triggers graceful exit of the current process.
func (u *Updater) StartApplyUpdate(info UpdateInfo, extraArgs []string, onBeforeRestart func(), triggerQuit func()) error {
	if strings.TrimSpace(info.DownloadURL) == "" {
		return errors.New("更新包下载地址为空")
	}

	u.mu.Lock()
	if u.updating {
		u.mu.Unlock()
		return errors.New("更新正在进行中，请稍候")
	}
	u.updating = true
	u.mu.Unlock()

	go func() {
		defer func() {
			u.mu.Lock()
			u.updating = false
			u.mu.Unlock()
		}()

		if err := u.applyUpdateSync(info, extraArgs, onBeforeRestart, triggerQuit); err != nil {
			u.bot.Log("error", "在线更新失败: %v", err)
			u.emitProgress(UpdateProgress{
				Stage:   "error",
				Message: err.Error(),
			})
		}
	}()
	return nil
}

func (u *Updater) applyUpdateSync(info UpdateInfo, extraArgs []string, onBeforeRestart func(), triggerQuit func()) error {
	exePath, err := currentExecutablePath()
	if err != nil {
		return fmt.Errorf("无法定位当前程序路径: %w", err)
	}
	newPath := exePath + ".new"
	oldPath := exePath + ".old"

	u.bot.Log("info", "开始在线下载新版本 v%s ...", info.LatestVersion)
	u.emitProgress(UpdateProgress{
		Stage:   "downloading",
		Percent: 0,
		Total:   -1,
		Message: fmt.Sprintf("正在连接下载新版本 v%s ...", info.LatestVersion),
	})

	// Build candidate download URLs (direct first; GitHub proxy fallbacks if GitHub URL)
	urls := []string{info.DownloadURL}
	if strings.HasPrefix(info.DownloadURL, "https://github.com/") {
		urls = append(urls,
			"https://ghfast.top/"+info.DownloadURL,
			"https://gh-proxy.com/"+info.DownloadURL,
		)
	}

	var dlErr error
	var gotSHA string
	for i, candidate := range urls {
		if i > 0 {
			u.bot.Log("warn", "直连下载受阻，正在自动切换加速镜像重试...")
			u.emitProgress(UpdateProgress{
				Stage:   "downloading",
				Percent: 0,
				Total:   -1,
				Message: "直连较慢，正在切换下载镜像重试...",
			})
		}
		gotSHA, dlErr = u.downloadWithProgress(candidate, newPath)
		if dlErr == nil {
			break
		}
	}
	if dlErr != nil {
		_ = os.Remove(newPath)
		return fmt.Errorf("下载更新包失败: %w", dlErr)
	}

	// Verify downloaded executable magic bytes & optional SHA-256
	u.emitProgress(UpdateProgress{
		Stage:   "verifying",
		Percent: 100,
		Message: "下载完成，正在校验安装包完整性...",
	})
	if err := verifyDownloadedBinary(newPath, info.SHA256, gotSHA); err != nil {
		_ = os.Remove(newPath)
		return err
	}

	// Atomically swap running executable: current -> .old, .new -> current
	u.emitProgress(UpdateProgress{
		Stage:   "installing",
		Percent: 100,
		Message: "校验通过，正在安装新版本...",
	})
	u.bot.Log("info", "校验通过，正在替换安装新版本...")

	_ = os.Remove(oldPath)
	if err := os.Rename(exePath, oldPath); err != nil {
		_ = os.Remove(newPath)
		return fmt.Errorf("替换旧程序失败（请检查目录写入权限）: %w", err)
	}
	if err := os.Rename(newPath, exePath); err != nil {
		// Rollback immediately so user never loses their working exe
		_ = os.Rename(oldPath, exePath)
		_ = os.Remove(newPath)
		return fmt.Errorf("写入新版本失败（已自动回滚）: %w", err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(exePath, 0755)
	}

	// Stop any running automation browser cleanly before launching the new process
	if onBeforeRestart != nil {
		onBeforeRestart()
	}

	u.bot.Log("ok", "新版本 v%s 安装完成，正在自动重启软件...", info.LatestVersion)
	u.emitProgress(UpdateProgress{
		Stage:   "restarting",
		Percent: 100,
		Message: fmt.Sprintf("更新至 v%s 安装完成，正在自动重启软件...", info.LatestVersion),
	})

	// Brief pause so the SSE "restarting" event flushes cleanly to the UI
	time.Sleep(450 * time.Millisecond)

	u.mu.Lock()
	managed := u.managedRestart
	u.mu.Unlock()

	if !managed {
		restartArgs := append([]string{"--just-updated"}, extraArgs...)
		cmd := exec.Command(exePath, restartArgs...)
		detachRestart(cmd)
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("新版本已安装完成，但自动拉起重启失败（请手动重新双击打开）: %w", err)
		}
	}

	if triggerQuit != nil {
		triggerQuit()
	}
	return nil
}

func (u *Updater) downloadWithProgress(downloadURL, destPath string) (string, error) {
	client := &http.Client{Timeout: 5 * time.Minute}
	req, err := http.NewRequest(http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "AutoChat/"+AppVersion)

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("服务器返回 HTTP %d", resp.StatusCode)
	}

	out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return "", err
	}
	defer out.Close()

	hasher := sha256.New()
	total := resp.ContentLength
	var downloaded int64
	buf := make([]byte, 32*1024)
	start := time.Now()
	lastEmit := time.Time{}

	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return "", werr
			}
			_, _ = hasher.Write(buf[:n])
			downloaded += int64(n)

			now := time.Now()
			if now.Sub(lastEmit) >= 120*time.Millisecond {
				lastEmit = now
				elapsed := now.Sub(start).Seconds()
				speed := 0.0
				if elapsed > 0.05 {
					speed = float64(downloaded) / 1024.0 / elapsed
				}
				pct := 0
				msg := fmt.Sprintf("正在下载... %.2f MB (%.0f KB/s)", float64(downloaded)/(1024*1024), speed)
				if total > 0 {
					pct = int(downloaded * 100 / total)
					if pct > 99 {
						pct = 99
					}
					msg = fmt.Sprintf("正在下载... %.2f / %.2f MB (%d%% · %.0f KB/s)",
						float64(downloaded)/(1024*1024), float64(total)/(1024*1024), pct, speed)
				}
				u.emitProgress(UpdateProgress{
					Stage:      "downloading",
					Percent:    pct,
					Downloaded: downloaded,
					Total:      total,
					SpeedKBps:  speed,
					Message:    msg,
				})
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}

	if err := out.Sync(); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func verifyDownloadedBinary(filePath, expectedSHA, gotSHA string) error {
	st, err := os.Stat(filePath)
	if err != nil {
		return fmt.Errorf("校验文件失败: %w", err)
	}
	if st.Size() < 1024 {
		return errors.New("下载的文件过小，可能不是有效的安装包")
	}
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	header := make([]byte, 4)
	_, rerr := io.ReadFull(f, header)
	_ = f.Close()
	if rerr != nil {
		return fmt.Errorf("读取安装包头部失败: %w", rerr)
	}

	if runtime.GOOS == "windows" {
		if header[0] != 'M' || header[1] != 'Z' {
			return errors.New("下载的文件不是有效的 Windows 可执行文件（可能下载地址返回了网页）")
		}
	} else if runtime.GOOS == "linux" {
		if header[0] != 0x7f || header[1] != 'E' || header[2] != 'L' || header[3] != 'F' {
			return errors.New("下载的文件不是有效的 Linux 可执行文件")
		}
	}

	if expectedSHA != "" && !strings.EqualFold(expectedSHA, gotSHA) {
		return fmt.Errorf("安装包 SHA-256 校验不匹配（期望 %s，实际 %s）", expectedSHA[:12], gotSHA[:12])
	}
	return nil
}
