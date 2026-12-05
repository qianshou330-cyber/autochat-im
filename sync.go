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
	ConfigRestored       bool `json:"config_restored"`
	AvatarsAdded         int  `json:"avatars_added"`
	AvatarsSkipped       int  `json:"avatars_skipped"`
	DiningAdded          int  `json:"dining_added"`
	DiningSkipped        int  `json:"dining_skipped"`
	MemorySynced         bool `json:"memory_synced,omitempty"`
	MemoryChars          int  `json:"memory_chars,omitempty"`
	LearnedSynced        bool `json:"learned_synced,omitempty"`
	LearnedChars         int  `json:"learned_chars,omitempty"`
	PlaybookScenesSynced int  `json:"playbook_scenes_synced,omitempty"`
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

	// Strip sync_token, AI API keys, GitHub Vault PAT, and AI customer-service password from portable zip backups so secrets aren't inadvertently archived.
	exportCfg := cfg
	exportCfg.SyncToken = ""
	exportCfg.AIReplyPrimaryKey = ""
	exportCfg.AIReplyFallbackKey = ""
	exportCfg.AIReplyPassword = ""
	exportCfg.AIReplyVaultToken = ""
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

	// Include local memory archive, approved learned memory, proposals, rolling contact notes, follow-up ledger, silent watermarks, and playbook bank if present
	for _, extraName := range []string{memoryArchiveFileName, memoryLearnedFileName, contactNotesFileName, learningProposalsFileName, followUpStateFileName, autoReplySilentWatermarksFileName} {
		raw, rerr := os.ReadFile(filepath.Join(appDir, extraName))
		if rerr != nil || len(raw) == 0 {
			continue
		}
		if ef, cerr := zw.Create(extraName); cerr == nil {
			_, _ = ef.Write(raw)
		}
	}
	pbPath := filepath.Join(appDir, vaultCacheDirName, filepath.FromSlash(playbookScenesRelPath))
	if raw, rerr := os.ReadFile(pbPath); rerr == nil && len(raw) > 0 {
		if ef, cerr := zw.Create("vault_cache/" + playbookScenesRelPath); cerr == nil {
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
		if strings.TrimSpace(target.AIReplyVaultToken) == "" && currentCfg.AIReplyVaultToken != "" {
			target.AIReplyVaultToken = currentCfg.AIReplyVaultToken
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
		if len(parts) >= 2 && parts[0] != "avatars" && parts[0] != "dining_photos" && parts[0] != "vault_cache" && (parts[1] == "config.json" || parts[1] == memoryArchiveFileName || parts[1] == memoryLearnedFileName || parts[1] == contactNotesFileName || parts[1] == learningProposalsFileName || parts[1] == followUpStateFileName || parts[1] == autoReplySilentWatermarksFileName || parts[1] == "vault_cache" || parts[1] == "avatars" || parts[1] == "dining_photos") {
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

		if clean == autoReplySilentWatermarksFileName {
			if err := atomicWritePrivateFile(filepath.Join(appDir, autoReplySilentWatermarksFileName), data); err == nil {
				restoredExtra = true
			}
			continue
		}

		if clean == "vault_cache/"+playbookScenesRelPath {
			dst := filepath.Join(appDir, vaultCacheDirName, filepath.FromSlash(playbookScenesRelPath))
			if err := os.MkdirAll(filepath.Dir(dst), 0700); err == nil {
				if err := atomicWritePrivateFile(dst, data); err == nil {
					restoredExtra = true
				}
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

	// Push local learned memory (/api/ai/memory/learned) if present
	if learned := LoadLearnedMemory(appDir); learned != "" {
		if lerr := pushLearnedMemoryWithClient(ctx, client, baseURL, token, learned); lerr == nil {
			stats.LearnedSynced = true
			stats.LearnedChars = len([]rune(learned))
		}
	}
	// Push & merge local playbook_bank/scenes.json (/api/ai/playbook/scenes/sync) if present
	pbPath := filepath.Join(appDir, vaultCacheDirName, filepath.FromSlash(playbookScenesRelPath))
	if rawPB, rerr := os.ReadFile(pbPath); rerr == nil && len(bytes.TrimSpace(rawPB)) > 0 {
		if cnt, perr := syncPlaybookJSONWithServer(ctx, client, baseURL, token, rawPB, pbPath); perr == nil {
			stats.PlaybookScenesSynced = cnt
		}
	}

	if logFn != nil {
		logFn("ok", "已增量推送本地数据到服务器（配置已同步，进化记忆 %d 字，概率场景 %d 个，新增头像 %d 张 / 新增聚餐图 %d 张）",
			stats.LearnedChars, stats.PlaybookScenesSynced, stats.AvatarsAdded, stats.DiningAdded)
	}
	return stats, nil
}

// PushLearnedMemoryToRemoteServer pushes the latest memory_learned.md directly to the configured cloud server.
func PushLearnedMemoryToRemoteServer(ctx context.Context, serverURL, token, content string) error {
	baseURL, err := normalizeRemoteServerURL(serverURL)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 20 * time.Second}
	return pushLearnedMemoryWithClient(ctx, client, baseURL, token, content)
}

func pushLearnedMemoryWithClient(ctx context.Context, client *http.Client, baseURL, token, content string) error {
	payload, _ := json.Marshal(map[string]string{"content": content})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/ai/memory/learned", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(authTokenHeader, token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("远端 /api/ai/memory/learned 返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

func syncPlaybookJSONWithServer(ctx context.Context, client *http.Client, baseURL, token string, localRaw []byte, localPath string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/ai/playbook/scenes/sync", bytes.NewReader(localRaw))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(authTokenHeader, token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var env struct {
		OK   bool         `json:"ok"`
		Bank PlaybookBank `json:"bank"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&env) != nil || !env.OK {
		return 0, errors.New("invalid response")
	}
	if mergedBytes, merr := json.MarshalIndent(env.Bank, "", "  "); merr == nil && localPath != "" {
		_ = os.MkdirAll(filepath.Dir(localPath), 0700)
		_ = atomicWritePrivateFile(localPath, mergedBytes)
	}
	return len(env.Bank.Scenes), nil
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

	// Pull remote approved learned memory (/api/ai/memory/learned)
	lrReq, lrErr := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/ai/memory/learned", nil)
	if lrErr == nil {
		if token != "" {
			lrReq.Header.Set(authTokenHeader, token)
		}
		if lrResp, ldErr := client.Do(lrReq); ldErr == nil {
			func() {
				defer lrResp.Body.Close()
				if lrResp.StatusCode != http.StatusOK {
					return
				}
				var env struct {
					OK      bool   `json:"ok"`
					Content string `json:"content"`
				}
				if json.NewDecoder(io.LimitReader(lrResp.Body, maxMemorySyncBytes+64*1024)).Decode(&env) == nil && env.OK && strings.TrimSpace(env.Content) != "" {
					mergedLearned := MergeLearnedMemoryMarkdown(env.Content, LoadLearnedMemory(appDir))
					if _, serr := SaveLearnedMemoryRaw(appDir, mergedLearned); serr == nil {
						stats.LearnedSynced = true
						stats.LearnedChars = len([]rune(strings.TrimSpace(mergedLearned)))
					}
				}
			}()
		}
	}

	// Pull & merge remote playbook probability bank (/api/ai/playbook/scenes/sync)
	pbPath := filepath.Join(appDir, vaultCacheDirName, filepath.FromSlash(playbookScenesRelPath))
	localPB, _ := os.ReadFile(pbPath)
	if len(bytes.TrimSpace(localPB)) == 0 {
		localPB = []byte(`{"version":1,"scenes":[]}`)
	}
	if cnt, perr := syncPlaybookJSONWithServer(ctx, client, baseURL, token, localPB, pbPath); perr == nil {
		stats.PlaybookScenesSynced = cnt
	}

	merged := remoteManifest.Config
	merged.BrowserPath = sanitizeImportedBrowserPath(merged.BrowserPath, currentCfg.BrowserPath)
	merged.SyncServerURL = strings.TrimSpace(serverURL)
	merged.SyncToken = strings.TrimSpace(token)
	if strings.TrimSpace(merged.AIReplyVaultToken) == "" && currentCfg.AIReplyVaultToken != "" {
		merged.AIReplyVaultToken = currentCfg.AIReplyVaultToken
	}
	merged.Normalize()
	stats.ConfigRestored = true
	if logFn != nil {
		logFn("ok", "已从服务器增量拉取最新数据（配置、主记忆 %d 字、进化记忆 %d 字、概率场景 %d 个已同步，新增头像 %d 张 / 新增聚餐图 %d 张）",
			stats.MemoryChars, stats.LearnedChars, stats.PlaybookScenesSynced, stats.AvatarsAdded, stats.DiningAdded)
	}
	return merged, stats, nil
}

// KnowledgeSyncPayload exchanges structured knowledge (learned memory, Q&As, briefings, redlines, playbook)
// between desktop clients and the authoritative AutoChat cloud server via POST /api/ai/knowledge/sync.
type KnowledgeSyncPayload struct {
	LearnedMemory  string              `json:"learned_memory,omitempty"`
	QuickQAs       []QuickQAItem       `json:"quick_qas,omitempty"`
	DailyBriefings []DailyBriefingItem `json:"daily_briefings,omitempty"`
	HardRedlines   string              `json:"hard_redlines,omitempty"`
	PlaybookBank   *PlaybookBank       `json:"playbook_bank,omitempty"`
	MasterDoc      string              `json:"master_doc,omitempty"`
}

// KnowledgeSyncResponse carries the server's merged authoritative knowledge bundle back to the client.
type KnowledgeSyncResponse struct {
	OK             bool                `json:"ok"`
	Error          string              `json:"error,omitempty"`
	MemoryChars    int                 `json:"memory_chars"`
	LearnedMemory  string              `json:"learned_memory,omitempty"`
	QuickQAs       []QuickQAItem       `json:"quick_qas,omitempty"`
	DailyBriefings []DailyBriefingItem `json:"daily_briefings,omitempty"`
	HardRedlines   string              `json:"hard_redlines,omitempty"`
	PlaybookBank   *PlaybookBank       `json:"playbook_bank,omitempty"`
	MasterDoc      string              `json:"master_doc,omitempty"`
}

// KnowledgeSyncStats summarizes the outcome of a Server-First knowledge sync.
type KnowledgeSyncStats struct {
	MemoryPulled   bool `json:"memory_pulled"`
	MemoryChars    int  `json:"memory_chars"`
	LearnedChars   int  `json:"learned_chars"`
	QuickQAsTotal  int  `json:"quick_qas_total"`
	BriefingsTotal int  `json:"briefings_total"`
	RedlinesTotal  int  `json:"redlines_total"`
	PlaybookScenes int  `json:"playbook_scenes"`
}

// MergeHardRedlinesText losslessly merges two multi-line redline strings preserving primary order and deduplicating lines.
func MergeHardRedlinesText(primary, secondary string) string {
	seen := make(map[string]struct{})
	var out []string
	addLines := func(block string) {
		block = strings.ReplaceAll(block, "\r\n", "\n")
		for _, ln := range strings.Split(block, "\n") {
			t := strings.TrimSpace(ln)
			if t == "" {
				continue
			}
			key := normalizeSyncRedlineKey(t)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, t)
		}
	}
	addLines(primary)
	addLines(secondary)
	return strings.Join(out, "\n")
}

func countNonEmptyLines(s string) int {
	n := 0
	for _, ln := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(ln) != "" {
			n++
		}
	}
	return n
}

func normalizeSyncRedlineKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "　", "")
	return s
}

// SyncKnowledgeServerFirst performs a Server-First Pull + Server-First Backup knowledge sync with the
// configured AutoChat cloud server WITHOUT ever overwriting local machine-specific fields
// (BrowserPath, StartAccountIndex, AIReplyAccount/Password, API keys, etc.).
func SyncKnowledgeServerFirst(ctx context.Context, appDir string, currentCfg Config, pb *PlaybookBanditStore, pullMemoryArchive bool) (Config, KnowledgeSyncStats, error) {
	var stats KnowledgeSyncStats
	baseURL, err := normalizeRemoteServerURL(currentCfg.SyncServerURL)
	if err != nil {
		return currentCfg, stats, err
	}
	token := strings.TrimSpace(currentCfg.SyncToken)
	client := &http.Client{Timeout: 25 * time.Second}

	// Step 1: Optionally pull the latest master memory_archive.md from server FIRST
	if pullMemoryArchive {
		if memReq, mrErr := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/ai/memory", nil); mrErr == nil {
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
							stats.MemoryPulled = true
							stats.MemoryChars = meta.CharCount
						}
					}
				}()
			}
		}
	}

	// Step 2: Prepare local knowledge bundle and exchange with server via POST /api/ai/knowledge/sync
	payload := KnowledgeSyncPayload{
		LearnedMemory:  strings.TrimSpace(LoadLearnedMemory(appDir)),
		QuickQAs:       currentCfg.AIReplyQuickQAs,
		DailyBriefings: currentCfg.AIReplyDailyBriefings,
		HardRedlines:   strings.TrimSpace(currentCfg.AIReplyHardRedlines),
	}
	pbPath := filepath.Join(appDir, vaultCacheDirName, filepath.FromSlash(playbookScenesRelPath))
	var localPBRaw []byte
	if pb != nil {
		localPBRaw, _ = pb.MarshalJSON()
	} else {
		localPBRaw, _ = os.ReadFile(pbPath)
	}
	if len(bytes.TrimSpace(localPBRaw)) > 0 {
		var bank PlaybookBank
		if json.Unmarshal(localPBRaw, &bank) == nil {
			payload.PlaybookBank = &bank
		}
	}

	reqBody, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/ai/knowledge/sync", bytes.NewReader(reqBody))
	if err != nil {
		return currentCfg, stats, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(authTokenHeader, token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return currentCfg, stats, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return currentCfg, stats, errors.New("云端鉴权失败（请核对数据同步密码）")
	}
	if resp.StatusCode == http.StatusNotFound {
		// Graceful fallback for older servers (< v2.2.0) that don't expose /api/ai/knowledge/sync yet
		if payload.LearnedMemory != "" {
			_ = pushLearnedMemoryWithClient(ctx, client, baseURL, token, payload.LearnedMemory)
		}
		if len(bytes.TrimSpace(localPBRaw)) > 0 {
			if cnt, perr := syncPlaybookJSONWithServer(ctx, client, baseURL, token, localPBRaw, pbPath); perr == nil {
				stats.PlaybookScenes = cnt
			}
		}
		stats.LearnedChars = len([]rune(payload.LearnedMemory))
		stats.QuickQAsTotal = len(currentCfg.AIReplyQuickQAs)
		stats.BriefingsTotal = len(currentCfg.AIReplyDailyBriefings)
		stats.RedlinesTotal = countNonEmptyLines(currentCfg.AIReplyHardRedlines)
		return currentCfg, stats, nil
	}
	if resp.StatusCode != http.StatusOK {
		return currentCfg, stats, fmt.Errorf("远端 /api/ai/knowledge/sync 返回 HTTP %d", resp.StatusCode)
	}

	var out KnowledgeSyncResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8*1024*1024)).Decode(&out); err != nil {
		return currentCfg, stats, fmt.Errorf("解析服务器知识同步回执失败: %w", err)
	}
	if !out.OK {
		return currentCfg, stats, errors.New(firstNonEmpty(out.Error, "服务器知识同步失败"))
	}

	// Step 3: Apply authoritative merged server bundle locally (Server-First, lossless!)
	mergedCfg := currentCfg
	if len(out.QuickQAs) > 0 || len(currentCfg.AIReplyQuickQAs) > 0 {
		mergedCfg.AIReplyQuickQAs = MergeQuickQAs(out.QuickQAs, currentCfg.AIReplyQuickQAs, 50)
	}
	if len(out.DailyBriefings) > 0 || len(currentCfg.AIReplyDailyBriefings) > 0 {
		mergedCfg.AIReplyDailyBriefings = MergeDailyBriefings(out.DailyBriefings, currentCfg.AIReplyDailyBriefings, 30)
	}
	if strings.TrimSpace(out.HardRedlines) != "" {
		mergedCfg.AIReplyHardRedlines = MergeHardRedlinesText(out.HardRedlines, currentCfg.AIReplyHardRedlines)
	}
	mergedCfg.Normalize()

	if strings.TrimSpace(out.LearnedMemory) != "" {
		mergedLearned := MergeLearnedMemoryMarkdown(out.LearnedMemory, LoadLearnedMemory(appDir))
		if mergedLearned != "" {
			_, _ = SaveLearnedMemoryRaw(appDir, mergedLearned)
			lp := filepath.Join(appDir, vaultCacheDirName, "knowledge", "learned_memory.md")
			_ = os.MkdirAll(filepath.Dir(lp), 0700)
			_ = os.WriteFile(lp, []byte(mergedLearned+"\n"), 0600)
			stats.LearnedChars = len([]rune(mergedLearned))
		}
	} else {
		stats.LearnedChars = len([]rune(strings.TrimSpace(LoadLearnedMemory(appDir))))
	}

	if out.PlaybookBank != nil {
		if rawPB, merr := json.MarshalIndent(out.PlaybookBank, "", "  "); merr == nil && len(rawPB) > 0 {
			if pb != nil {
				_ = pb.MergeFromRemoteJSON(rawPB)
				if mergedPB, mmerr := pb.MarshalJSON(); mmerr == nil && len(mergedPB) > 0 {
					_ = os.MkdirAll(filepath.Dir(pbPath), 0700)
					_ = atomicWritePrivateFile(pbPath, mergedPB)
				}
				stats.PlaybookScenes = len(pb.Snapshot(mergedCfg).Scenes)
			} else {
				_ = os.MkdirAll(filepath.Dir(pbPath), 0700)
				_ = atomicWritePrivateFile(pbPath, rawPB)
				stats.PlaybookScenes = len(out.PlaybookBank.Scenes)
			}
		}
	}

	if strings.TrimSpace(out.MasterDoc) != "" {
		docPath := filepath.Join(appDir, vaultCacheDirName, "knowledge", "ALL_KNOWLEDGE_DOC.md")
		_ = os.MkdirAll(filepath.Dir(docPath), 0700)
		_ = os.WriteFile(docPath, []byte(strings.TrimSpace(out.MasterDoc)+"\n"), 0600)
	}

	if stats.MemoryChars == 0 && out.MemoryChars > 0 {
		stats.MemoryChars = out.MemoryChars
	}
	stats.QuickQAsTotal = len(mergedCfg.AIReplyQuickQAs)
	stats.BriefingsTotal = len(mergedCfg.AIReplyDailyBriefings)
	stats.RedlinesTotal = countNonEmptyLines(mergedCfg.AIReplyHardRedlines)
	return mergedCfg, stats, nil
}
