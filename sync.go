package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	syncMaxArchiveBytes = 512 * 1024 * 1024 // 512 MB cap on total extracted archive size
	syncMaxArchiveFiles = 5000
	syncMaxSingleFile   = 25 * 1024 * 1024
)

// SyncAssetItem describes a single image asset for delta hash synchronization.
type SyncAssetItem struct {
	Name string `json:"name"`
	Hash string `json:"hash"`
	Size int64  `json:"size"`
}

// SyncManifest describes the full synchronizable state (config + avatars + dining photos).
type SyncManifest struct {
	Version      string          `json:"version"`
	Config       Config          `json:"config"`
	Avatars      []SyncAssetItem `json:"avatars"`
	DiningPhotos []SyncAssetItem `json:"dining_photos"`
}

// SyncImportStats summarizes an import / pull / push sync operation.
type SyncImportStats struct {
	ConfigRestored bool `json:"config_restored"`
	AvatarsAdded   int  `json:"avatars_added"`
	AvatarsSkipped int  `json:"avatars_skipped"`
	DiningAdded    int  `json:"dining_added"`
	DiningSkipped  int  `json:"dining_skipped"`
	MemorySynced   bool `json:"memory_synced,omitempty"`
	MemoryChars    int  `json:"memory_chars,omitempty"`
}

// sanitizeImportedBrowserPath clears a cross-OS browser path (e.g. Windows "C:\..." imported onto Linux
// or Linux "/usr/bin/..." imported onto Windows) if that path does not exist on the local machine.
func sanitizeImportedBrowserPath(importedPath, fallbackPath string) string {
	p := strings.TrimSpace(importedPath)
	if p == "" {
		return strings.TrimSpace(fallbackPath)
	}
	if st, err := os.Stat(p); err == nil && !st.IsDir() {
		return p
	}
	if fb := strings.TrimSpace(fallbackPath); fb != "" {
		if st, err := os.Stat(fb); err == nil && !st.IsDir() {
			return fb
		}
	}
	return ""
}

// ExportSyncZip writes a portable backup zip containing config.json, avatars/*, and dining_photos/*.
func ExportSyncZip(w io.Writer, appDir string, cfg Config) error {
	zw := zip.NewWriter(w)
	defer zw.Close()

	// Strip sync_token, AI API keys, and AI customer-service password from portable zip backups so secrets aren't inadvertently archived.
	exportCfg := cfg
	exportCfg.SyncToken = ""
	exportCfg.AIReplyPrimaryKey = ""
	exportCfg.AIReplyFallbackKey = ""
	exportCfg.AIReplyPassword = ""
	exportCfg.Normalize()

	cfgBytes, err := json.MarshalIndent(exportCfg, "", "  ")
	if err != nil {
		return err
	}
	f, err := zw.Create("config.json")
	if err != nil {
		return err
	}
	if _, err := f.Write(cfgBytes); err != nil {
		return err
	}

	// Include local memory archive, approved learned memory, proposals, rolling contact notes, and follow-up ledger if present
	for _, extraName := range []string{memoryArchiveFileName, memoryLearnedFileName, contactNotesFileName, learningProposalsFileName, followUpStateFileName} {
		raw, rerr := os.ReadFile(filepath.Join(appDir, extraName))
		if rerr != nil || len(raw) == 0 {
			continue
		}
		if ef, cerr := zw.Create(extraName); cerr == nil {
			_, _ = ef.Write(raw)
		}
	}

	writeDirImages := func(srcDir, zipPrefix string) error {
		entries, err := os.ReadDir(srcDir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		for _, e := range entries {
			if e.IsDir() || !isAvatarExt(e.Name()) {
				continue
			}
			raw, rerr := os.ReadFile(filepath.Join(srcDir, e.Name()))
			if rerr != nil || len(raw) == 0 {
				continue
			}
			zf, cerr := zw.Create(zipPrefix + "/" + e.Name())
			if cerr != nil {
				return cerr
			}
			if _, werr := zf.Write(raw); werr != nil {
				return werr
			}
		}
		return nil
	}

	if err := writeDirImages(AvatarsDir(appDir), "avatars"); err != nil {
		return err
	}
	if err := writeDirImages(DiningPhotosDir(appDir), "dining_photos"); err != nil {
		return err
	}
	return zw.Close()
}

// ImportSyncData restores either a raw JSON config.json or a full backup .zip (config + avatars + dining_photos + memory_archive).
// It strictly blocks ZipSlip path traversal and preserves local machine-specific SyncServerURL/SyncToken/AI keys/BrowserPath when needed.
func ImportSyncData(appDir string, raw []byte, currentCfg Config) (Config, SyncImportStats, error) {
	var stats SyncImportStats
	if len(raw) == 0 {
		return currentCfg, stats, errors.New("上传的数据包内容为空")
	}

	_ = EnsureAvatarsDir(appDir)
	_ = EnsureDiningPhotosDir(appDir)

	preserveLocalSecrets := func(target *Config) {
		target.BrowserPath = sanitizeImportedBrowserPath(target.BrowserPath, currentCfg.BrowserPath)
		if currentCfg.SyncServerURL != "" {
			target.SyncServerURL = currentCfg.SyncServerURL
		}
		if currentCfg.SyncToken != "" {
			target.SyncToken = currentCfg.SyncToken
		}
		if strings.TrimSpace(target.AIReplyPrimaryKey) == "" && currentCfg.AIReplyPrimaryKey != "" {
			target.AIReplyPrimaryKey = currentCfg.AIReplyPrimaryKey
		}
		if strings.TrimSpace(target.AIReplyFallbackKey) == "" && currentCfg.AIReplyFallbackKey != "" {
			target.AIReplyFallbackKey = currentCfg.AIReplyFallbackKey
		}
		if strings.TrimSpace(target.AIReplyPassword) == "" && currentCfg.AIReplyPassword != "" {
			target.AIReplyPassword = currentCfg.AIReplyPassword
		}
	}

	trimmed := bytes.TrimSpace(raw)
	// Case 1: Plain config.json upload
	if len(trimmed) > 0 && trimmed[0] == '{' {
		merged := DefaultConfig()
		if err := json.Unmarshal(trimmed, &merged); err != nil {
			return currentCfg, stats, fmt.Errorf("解析 config.json 失败: %w", err)
		}
		preserveLocalSecrets(&merged)
		merged.Normalize()
		stats.ConfigRestored = true
		return merged, stats, nil
	}

	// Case 2: Full backup .zip archive
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return currentCfg, stats, fmt.Errorf("无法识别的数据包格式（请上传 config.json 或导出的 .zip 备份包）: %w", err)
	}
	if len(zr.File) > syncMaxArchiveFiles {
		return currentCfg, stats, fmt.Errorf("数据包内文件数量超过上限 (%d)", syncMaxArchiveFiles)
	}

	outCfg := currentCfg
	var totalBytes int64
	restoredExtra := false

	// Build existing hash sets so identical images aren't rewritten unnecessarily
	existingAvHashes := make(map[string]struct{})
	if avPool, aerr := ListAvatarsWithUsed(appDir, nil); aerr == nil {
		for _, it := range avPool.Items {
			existingAvHashes[it.Hash] = struct{}{}
		}
	}
	existingDnHashes := make(map[string]struct{})
	if dnPool, derr := ListDiningPhotosWithUsed(appDir, nil); derr == nil {
		for _, it := range dnPool.Items {
			existingDnHashes[it.Hash] = struct{}{}
		}
	}

	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() {
			continue
		}
		clean := filepath.ToSlash(filepath.Clean(strings.ReplaceAll(zf.Name, `\`, "/")))
		if clean == "." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
			return currentCfg, stats, fmt.Errorf("检测到不安全的压缩包路径（已拦截）: %s", zf.Name)
		}
		// Strip optional single top-level wrapper folder if user zipped a directory manually
		parts := strings.Split(clean, "/")
		if len(parts) >= 2 && parts[0] != "avatars" && parts[0] != "dining_photos" && (parts[1] == "config.json" || parts[1] == memoryArchiveFileName || parts[1] == memoryLearnedFileName || parts[1] == contactNotesFileName || parts[1] == learningProposalsFileName || parts[1] == followUpStateFileName || parts[1] == "avatars" || parts[1] == "dining_photos") {
			clean = strings.Join(parts[1:], "/")
		}

		rc, oerr := zf.Open()
		if oerr != nil {
			continue
		}
		data, rerr := io.ReadAll(io.LimitReader(rc, syncMaxSingleFile+1))
		_ = rc.Close()
		if rerr != nil || len(data) == 0 || len(data) > syncMaxSingleFile {
			continue
		}
		totalBytes += int64(len(data))
		if totalBytes > syncMaxArchiveBytes {
			return currentCfg, stats, errors.New("数据包解压总大小超过 512MB 限制")
		}

		if clean == "config.json" {
			imported := DefaultConfig()
			if err := json.Unmarshal(data, &imported); err != nil {
				return currentCfg, stats, fmt.Errorf("压缩包内 config.json 解析失败: %w", err)
			}
			preserveLocalSecrets(&imported)
			imported.Normalize()
			outCfg = imported
			stats.ConfigRestored = true
			continue
		}

		if clean == memoryArchiveFileName {
			if _, _, serr := SaveMemoryArchive(appDir, string(data), "backup_import", ""); serr == nil {
				restoredExtra = true
			}
			continue
		}

		if clean == memoryLearnedFileName {
			if err := atomicWritePrivateFile(LearnedMemoryPath(appDir), data); err == nil {
				restoredExtra = true
			}
			continue
		}

		if clean == contactNotesFileName {
			if err := atomicWritePrivateFile(ContactNotesPath(appDir), data); err == nil {
				restoredExtra = true
			}
			continue
		}

		if clean == learningProposalsFileName {
			if err := atomicWritePrivateFile(filepath.Join(appDir, learningProposalsFileName), data); err == nil {
				restoredExtra = true
			}
			continue
		}

		if clean == followUpStateFileName {
			if err := atomicWritePrivateFile(FollowUpStatePath(appDir), data); err == nil {
				restoredExtra = true
			}
			continue
		}

		if strings.HasPrefix(clean, "avatars/") {
			base := filepath.Base(clean)
			if base == "" || !isAvatarExt(base) || strings.ContainsAny(base, `/\`) {
				continue
			}
			h := hashBytesShort(data)
			if _, exists := existingAvHashes[h]; exists {
				stats.AvatarsSkipped++
				continue
			}
			dst := filepath.Join(AvatarsDir(appDir), base)
			if err := os.WriteFile(dst, data, 0644); err == nil {
				existingAvHashes[h] = struct{}{}
				stats.AvatarsAdded++
			}
			continue
		}

		if strings.HasPrefix(clean, "dining_photos/") {
			base := filepath.Base(clean)
			if base == "" || !isAvatarExt(base) || strings.ContainsAny(base, `/\`) {
				continue
			}
			h := hashBytesShort(data)
			if _, exists := existingDnHashes[h]; exists {
				stats.DiningSkipped++
				continue
			}
			dst := filepath.Join(DiningPhotosDir(appDir), base)
			if err := os.WriteFile(dst, data, 0644); err == nil {
				existingDnHashes[h] = struct{}{}
				stats.DiningAdded++
			}
		}
	}

	if !stats.ConfigRestored && !restoredExtra && stats.AvatarsAdded == 0 && stats.DiningAdded == 0 && stats.AvatarsSkipped == 0 && stats.DiningSkipped == 0 {
		return currentCfg, stats, errors.New("压缩包内未找到 config.json、memory_archive.md、avatars/ 或 dining_photos/ 数据")
	}
	return outCfg, stats, nil
}

// BuildSyncManifest constructs the full hash inventory of config, avatars, and dining photos.
func BuildSyncManifest(appDir string, cfg Config) SyncManifest {
	safeCfg := cfg
	safeCfg.SyncToken = ""
	safeCfg.AIReplyPrimaryKey = ""
	safeCfg.AIReplyFallbackKey = ""
	safeCfg.Normalize()

	m := SyncManifest{
		Version:      AppVersion,
		Config:       safeCfg,
		Avatars:      []SyncAssetItem{},
		DiningPhotos: []SyncAssetItem{},
	}
	if av, err := ListAvatarsWithUsed(appDir, cfg.UsedAvatarHashes); err == nil {
		for _, it := range av.Items {
			m.Avatars = append(m.Avatars, SyncAssetItem{Name: it.Name, Hash: it.Hash, Size: it.Size})
		}
	}
	if dn, err := ListDiningPhotosWithUsed(appDir, cfg.UsedDiningHashes); err == nil {
		for _, it := range dn.Items {
			m.DiningPhotos = append(m.DiningPhotos, SyncAssetItem{Name: it.Name, Hash: it.Hash, Size: it.Size})
		}
	}
	return m
}

// SaveRawSyncAsset writes an already-normalized image asset cleanly into avatars/ or dining_photos/.
func SaveRawSyncAsset(appDir, kind, name string, data []byte) error {
	name = strings.TrimSpace(name)
	if name == "" || filepath.Base(name) != name || strings.ContainsAny(name, `/\`) || !isAvatarExt(name) {
		return errors.New("无效的资源文件名")
	}
	if len(data) == 0 || len(data) > syncMaxSingleFile {
		return errors.New("无效的图片体积")
	}
	var dir string
	switch kind {
	case "avatars":
		_ = EnsureAvatarsDir(appDir)
		dir = AvatarsDir(appDir)
	case "dining_photos":
		_ = EnsureDiningPhotosDir(appDir)
		dir = DiningPhotosDir(appDir)
	default:
		return errors.New("不支持的资源类型")
	}
	return os.WriteFile(filepath.Join(dir, name), data, 0644)
}

func normalizeRemoteServerURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("请先填写远程服务器地址（例如 http://1.2.3.4:18080）")
	}
	if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", errors.New("服务器地址格式无效")
	}
	return strings.TrimRight(u.Scheme+"://"+u.Host+u.Path, "/"), nil
}

func fetchRemoteManifest(ctx context.Context, client *http.Client, baseURL, token string) (SyncManifest, error) {
	var m SyncManifest
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/sync/manifest", nil)
	if err != nil {
		return m, err
	}
	if token != "" {
		req.Header.Set(authTokenHeader, token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return m, fmt.Errorf("连接远程服务器失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return m, errors.New("远程服务器鉴权失败（访问密码错误）")
	}
	if resp.StatusCode != http.StatusOK {
		return m, fmt.Errorf("远程服务器返回 HTTP %d", resp.StatusCode)
	}
	var env struct {
		OK       bool         `json:"ok"`
		Error    string       `json:"error"`
		Manifest SyncManifest `json:"manifest"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return m, fmt.Errorf("解析远程数据清单失败: %w", err)
	}
	if !env.OK {
		if env.Error == "" {
			env.Error = "获取远程清单失败"
		}
		return m, errors.New(env.Error)
	}
	return env.Manifest, nil
}

// PushDataToRemoteServer incrementally uploads missing avatars & dining photos and pushes local config to the server.
func PushDataToRemoteServer(ctx context.Context, appDir, serverURL, token string, localCfg Config, logFn func(level, format string, args ...any)) (SyncImportStats, error) {
	var stats SyncImportStats
	baseURL, err := normalizeRemoteServerURL(serverURL)
	if err != nil {
		return stats, err
	}
	client := &http.Client{Timeout: 30 * time.Second}
	remoteManifest, err := fetchRemoteManifest(ctx, client, baseURL, token)
	if err != nil {
		return stats, err
	}

	remoteAv := make(map[string]struct{}, len(remoteManifest.Avatars))
	for _, it := range remoteManifest.Avatars {
		remoteAv[it.Hash] = struct{}{}
	}
	remoteDn := make(map[string]struct{}, len(remoteManifest.DiningPhotos))
	for _, it := range remoteManifest.DiningPhotos {
		remoteDn[it.Hash] = struct{}{}
	}

	uploadOne := func(kind, name, fullPath string) error {
		raw, rerr := os.ReadFile(fullPath)
		if rerr != nil {
			return rerr
		}
		u := fmt.Sprintf("%s/api/sync/upload-asset?kind=%s&name=%s", baseURL, url.QueryEscape(kind), url.QueryEscape(name))
		req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(raw))
		if rerr != nil {
			return rerr
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		if token != "" {
			req.Header.Set(authTokenHeader, token)
		}
		resp, derr := client.Do(req)
		if derr != nil {
			return derr
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("上传 %s 失败: HTTP %d", name, resp.StatusCode)
		}
		return nil
	}

	if avPool, aerr := ListAvatarsWithUsed(appDir, localCfg.UsedAvatarHashes); aerr == nil {
		for _, it := range avPool.Items {
			if _, ok := remoteAv[it.Hash]; ok {
				stats.AvatarsSkipped++
				continue
			}
			if uerr := uploadOne("avatars", it.Name, filepath.Join(AvatarsDir(appDir), it.Name)); uerr == nil {
				stats.AvatarsAdded++
			}
		}
	}
	if dnPool, derr := ListDiningPhotosWithUsed(appDir, localCfg.UsedDiningHashes); derr == nil {
		for _, it := range dnPool.Items {
			if _, ok := remoteDn[it.Hash]; ok {
				stats.DiningSkipped++
				continue
			}
			if uerr := uploadOne("dining_photos", it.Name, filepath.Join(DiningPhotosDir(appDir), it.Name)); uerr == nil {
				stats.DiningAdded++
			}
		}
	}

	// Push config.json (without local sync_token)
	pushCfg := localCfg
	pushCfg.SyncToken = ""
	pushCfg.SyncServerURL = ""
	pushCfg.Normalize()
	cfgRaw, err := json.Marshal(pushCfg)
	if err != nil {
		return stats, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/sync/import", bytes.NewReader(cfgRaw))
	if err != nil {
		return stats, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(authTokenHeader, token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return stats, fmt.Errorf("推送配置到服务器失败: %w", err)
	}
	defer resp.Body.Close()
	var resEnv struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&resEnv)
	if resp.StatusCode != http.StatusOK || !resEnv.OK {
		if resEnv.Error == "" {
			resEnv.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return stats, fmt.Errorf("服务器拒绝同步配置: %s", resEnv.Error)
	}
	stats.ConfigRestored = true
	if logFn != nil {
		logFn("ok", "已增量推送本地数据到服务器（配置已同步，新增头像 %d 张 / 新增聚餐图 %d 张）", stats.AvatarsAdded, stats.DiningAdded)
	}
	return stats, nil
}

// PullDataFromRemoteServer incrementally downloads missing avatars & dining photos and merges remote config locally.
func PullDataFromRemoteServer(ctx context.Context, appDir, serverURL, token string, currentCfg Config, logFn func(level, format string, args ...any)) (Config, SyncImportStats, error) {
	var stats SyncImportStats
	baseURL, err := normalizeRemoteServerURL(serverURL)
	if err != nil {
		return currentCfg, stats, err
	}
	client := &http.Client{Timeout: 30 * time.Second}
	remoteManifest, err := fetchRemoteManifest(ctx, client, baseURL, token)
	if err != nil {
		return currentCfg, stats, err
	}

	localAv := make(map[string]struct{})
	if avPool, aerr := ListAvatarsWithUsed(appDir, nil); aerr == nil {
		for _, it := range avPool.Items {
			localAv[it.Hash] = struct{}{}
		}
	}
	localDn := make(map[string]struct{})
	if dnPool, derr := ListDiningPhotosWithUsed(appDir, nil); derr == nil {
		for _, it := range dnPool.Items {
			localDn[it.Hash] = struct{}{}
		}
	}

	downloadOne := func(endpointPath, kind, name string) error {
		u := baseURL + endpointPath + "?name=" + url.QueryEscape(name)
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if rerr != nil {
			return rerr
		}
		if token != "" {
			req.Header.Set(authTokenHeader, token)
		}
		resp, derr := client.Do(req)
		if derr != nil {
			return derr
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		data, ierr := io.ReadAll(io.LimitReader(resp.Body, syncMaxSingleFile+1))
		if ierr != nil || len(data) == 0 || len(data) > syncMaxSingleFile {
			return errors.New("读取图片失败")
		}
		return SaveRawSyncAsset(appDir, kind, name, data)
	}

	for _, it := range remoteManifest.Avatars {
		if _, ok := localAv[it.Hash]; ok {
			stats.AvatarsSkipped++
			continue
		}
		if derr := downloadOne("/api/avatars/file", "avatars", it.Name); derr == nil {
			stats.AvatarsAdded++
		}
	}
	for _, it := range remoteManifest.DiningPhotos {
		if _, ok := localDn[it.Hash]; ok {
			stats.DiningSkipped++
			continue
		}
		if derr := downloadOne("/api/dining/file", "dining_photos", it.Name); derr == nil {
			stats.DiningAdded++
		}
	}

	// Also pull the full remote AI memory archive (/api/ai/memory) so desktop mirrors cloud memory 100%.
	memReq, mrErr := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/ai/memory", nil)
	if mrErr == nil {
		if token != "" {
			memReq.Header.Set(authTokenHeader, token)
		}
		if memResp, mdErr := client.Do(memReq); mdErr == nil {
			func() {
				defer memResp.Body.Close()
				if memResp.StatusCode != http.StatusOK {
					return
				}
				var env struct {
					OK      bool   `json:"ok"`
					Content string `json:"content"`
				}
				if json.NewDecoder(io.LimitReader(memResp.Body, maxMemorySyncBytes+64*1024)).Decode(&env) == nil && env.OK && strings.TrimSpace(env.Content) != "" {
					if meta, _, serr := SaveMemoryArchive(appDir, env.Content, "remote_pull", baseURL+"/api/ai/memory"); serr == nil {
						stats.MemorySynced = true
						stats.MemoryChars = meta.CharCount
					}
				}
			}()
		}
	}

	merged := remoteManifest.Config
	merged.BrowserPath = sanitizeImportedBrowserPath(merged.BrowserPath, currentCfg.BrowserPath)
	merged.SyncServerURL = strings.TrimSpace(serverURL)
	merged.SyncToken = strings.TrimSpace(token)
	merged.Normalize()
	stats.ConfigRestored = true
	if logFn != nil {
		if stats.MemorySynced {
			logFn("ok", "已从服务器增量拉取最新数据（配置与主记忆档案 %d 字已同步，新增头像 %d 张 / 新增聚餐图 %d 张）", stats.MemoryChars, stats.AvatarsAdded, stats.DiningAdded)
		} else {
			logFn("ok", "已从服务器增量拉取最新数据（配置已同步，新增头像 %d 张 / 新增聚餐图 %d 张）", stats.AvatarsAdded, stats.DiningAdded)
		}
	}
	return merged, stats, nil
}
