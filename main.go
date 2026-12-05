package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed ui/index.html
var indexHTML []byte

//go:embed ui/avatar.png
var avatarPNG []byte

//go:embed ui/fonts/nunito-latin.woff2
var nunitoLatinWOFF2 []byte

func main() {
	showVersion := flag.Bool("version", false, "Print version and exit")
	cliMode := flag.Bool("cli", false, "Run directly in CLI mode without opening the control panel UI")
	autoRun := flag.Bool("auto", false, "Automatically start batch run on launch")
	justUpdated := flag.Bool("just-updated", false, "Internal flag set after an automatic online update restart")
	serverMode := flag.Bool("server", false, "Run in 24x7 headless server daemon mode (disables auto-quit and local window launch)")
	dataDirFlag := flag.String("data-dir", "", "Optional persistent data directory for config.json, avatars/, and dining_photos/")
	authPassFlag := flag.String("auth-pass", "", "Optional web console access password (also reads AUTOCHAT_AUTH_PASS env var)")
	noOpen := flag.Bool("no-open", false, "Do not auto-launch browser control panel window (for testing)")
	noBootBrowser := flag.Bool("no-boot-browser", false, "Do not auto-boot embedded Chrome on startup (for update tests)")
	listenAddr := flag.String("listen", "127.0.0.1:0", "HTTP listen address for control panel")
	cfgFile := flag.String("config", "", "Optional path to config.json")
	overrideMsg := flag.String("msg", "", "Optional single test message (CLI mode)")
	overrideGroup := flag.String("group", "", "Optional target group ID (CLI mode)")
	overrideAccounts := flag.String("accounts", "", "Optional accounts text (CLI mode)")
	flag.Parse()

	if *showVersion {
		fmt.Println(AppVersion)
		return
	}

	if *serverMode {
		*noOpen = true
	}

	CleanupOldBinary()

	appDir := GetAppDir()
	if strings.TrimSpace(*dataDirFlag) != "" {
		appDir = strings.TrimSpace(*dataDirFlag)
		_ = os.MkdirAll(appDir, 0755)
	}
	_ = EnsureAvatarsDir(appDir)
	_ = EnsureDiningPhotosDir(appDir)
	cfgPath := ConfigPathInDir(appDir, *cfgFile)
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "加载配置失败: %v\n", err)
		cfg = DefaultConfig()
	}

	if *overrideAccounts != "" {
		cfg.AccountsText = *overrideAccounts
	}
	if *overrideGroup != "" {
		cfg.TargetMode = "group_id"
		cfg.GroupID = *overrideGroup
	}
	if *overrideMsg != "" {
		cfg.MessageText = *overrideMsg
		cfg.SplitByLine = false
		cfg.Messages = []string{*overrideMsg}
		cfg.SendMode = "once"
	}

	authPassword := strings.TrimSpace(*authPassFlag)
	if authPassword == "" {
		authPassword = strings.TrimSpace(os.Getenv("AUTOCHAT_AUTH_PASS"))
	}
	serverAuth := NewServerAuth(authPassword)

	bot := NewBot(appDir, !*cliMode)
	updater := NewUpdater(bot)
	if *serverMode {
		updater.SetManagedRestart(true)
	}
	envInstaller := NewEnvInstaller(bot, appDir)

	if *justUpdated {
		bot.Log("ok", "软件已成功在线更新并自动重启至 v%s！", AppVersion)
	}

	if *cliMode {
		runCLI(bot, cfg)
		return
	}

	var cfgMu sync.RWMutex
	var activeSSE atomic.Int32
	var avatarCollecting atomic.Bool
	var diningCollecting atomic.Bool
	lifecycle := newWindowLifecycle(time.Now().UnixMilli())

	broadcastConfigSync := func(c Config, sourceClientID string) {
		bot.broadcast("config_update", map[string]any{
			"config":           c,
			"source_client_id": sourceClientID,
		})
	}

	bot.SetStatePersistCallback(func(avatarCursor, nickCursor, newbieNickCursor int, usedAvatarHashes []string) {
		cfgMu.Lock()
		cfg.AvatarCursor = avatarCursor
		cfg.NickCursor = nickCursor
		cfg.NewbieNickCursor = newbieNickCursor
		cfg.UsedAvatarHashes = append([]string(nil), usedAvatarHashes...)
		_ = SaveConfig(cfgPath, cfg)
		cfgMu.Unlock()
	})
	bot.SetDiningPersistCallback(func(diningCursor int, usedDiningHashes []string) {
		cfgMu.Lock()
		cfg.DiningCursor = diningCursor
		cfg.UsedDiningHashes = append([]string(nil), usedDiningHashes...)
		_ = SaveConfig(cfgPath, cfg)
		cfgMu.Unlock()
	})
	bot.SetConfigProvider(func() Config {
		cfgMu.RLock()
		c := cfg
		c.UsedAvatarHashes = append([]string(nil), cfg.UsedAvatarHashes...)
		c.UsedDiningHashes = append([]string(nil), cfg.UsedDiningHashes...)
		c.AmountTiers = append([]AmountTier(nil), cfg.AmountTiers...)
		cfgMu.RUnlock()
		return c
	})
	bot.SetStartIndexCallback(func(nextIdx int) {
		if nextIdx < 1 {
			nextIdx = 1
		}
		cfgMu.Lock()
		cfg.StartAccountIndex = nextIdx
		_ = SaveConfig(cfgPath, cfg)
		cfgMu.Unlock()
		bot.broadcast("progress_update", map[string]any{"start_account_index": nextIdx})
	})
	bot.SyncPersistedState(cfg.AvatarCursor, cfg.NickCursor, cfg.NewbieNickCursor, cfg.UsedAvatarHashes)
	bot.SyncDiningState(cfg.DiningCursor, cfg.UsedDiningHashes)
	bot.SetStartAccountIndexDisplay(cfg.StartAccountIndex)

	quitCh := make(chan struct{})
	var quitOnce sync.Once
	triggerQuit := func() {
		quitOnce.Do(func() { close(quitCh) })
	}

	buildRestartArgs := func() []string {
		var args []string
		if *serverMode {
			args = append(args, "--server")
		}
		if strings.TrimSpace(*dataDirFlag) != "" {
			args = append(args, "--data-dir", strings.TrimSpace(*dataDirFlag))
		}
		if *cfgFile != "" {
			args = append(args, "--config", *cfgFile)
		}
		if *noOpen {
			args = append(args, "--no-open")
		}
		if *noBootBrowser {
			args = append(args, "--no-boot-browser")
		}
		if *listenAddr != "" && *listenAddr != "127.0.0.1:0" {
			args = append(args, "--listen", *listenAddr)
		}
		return args
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		lifecycle.MarkHTTPActivity(time.Now().UnixMilli())
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(indexHTML)
	})

	mux.HandleFunc("/avatar.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write(avatarPNG)
	})

	mux.HandleFunc("/fonts/nunito-latin.woff2", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "font/woff2")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		_, _ = w.Write(nunitoLatinWOFF2)
	})

	mux.HandleFunc("/ws/browser", func(w http.ResponseWriter, r *http.Request) {
		upgraded := bot.Viewport.ServeWS(w, r, func() {
			lifecycle.MarkStreamConnected(time.Now().UnixMilli())
		})
		if upgraded {
			lifecycle.MarkStreamDisconnected(time.Now().UnixMilli())
		}
	})

	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		lifecycle.MarkHTTPActivity(time.Now().UnixMilli())
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		st, logs := bot.Snapshot()
		updInfo, updProg := updater.Snapshot()
		avatarPool, _ := ListAvatarsWithUsed(appDir, c.UsedAvatarHashes)
		diningPool, _ := ListDiningPhotosWithUsed(appDir, c.UsedDiningHashes)
		envSt := InspectBrowserEnv(appDir, c.BrowserPath)
		writeJSON(w, map[string]any{
			"version":         AppVersion,
			"author":          AppAuthor,
			"just_updated":    *justUpdated,
			"server_mode":     *serverMode,
			"auth_enabled":    serverAuth.Enabled(),
			"data_dir":        appDir,
			"config":          c,
			"status":          st,
			"logs":            logs,
			"avatars":         avatarPool.Items,
			"avatar_pool":     avatarPool,
			"avatars_dir":     avatarPool.Dir,
			"dining_photos":   diningPool.Items,
			"dining_pool":     diningPool,
			"dining_dir":      diningPool.Dir,
			"env_status":      envSt,
			"env_progress":    envInstaller.Snapshot(),
			"update_info":     updInfo,
			"update_progress": updProg,
			"ai_reply":        bot.AutoReply.Snapshot(),
		})
	})

	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		isAuto := r.URL.Query().Get("auto") == "1"
		clientID := strings.TrimSpace(r.Header.Get("X-Client-ID"))
		newCfg := DefaultConfig()
		if err := json.NewDecoder(r.Body).Decode(&newCfg); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		stNow, _ := bot.Snapshot()
		isRunning := stNow.State == "running" || stNow.State == "paused" || stNow.State == "waiting_verify"

		cfgMu.Lock()
		newCfg.AvatarCursor = cfg.AvatarCursor
		newCfg.NickCursor = cfg.NickCursor
		newCfg.NewbieNickCursor = cfg.NewbieNickCursor
		newCfg.AvatarCollectPage = cfg.AvatarCollectPage
		newCfg.UsedAvatarHashes = append([]string(nil), cfg.UsedAvatarHashes...)
		newCfg.DiningCursor = cfg.DiningCursor
		newCfg.DiningCollectPage = cfg.DiningCollectPage
		newCfg.UsedDiningHashes = append([]string(nil), cfg.UsedDiningHashes...)
		if isAuto && isRunning {
			// Preserve live breakpoint checkpoint during mid-run auto-saves.
			newCfg.StartAccountIndex = cfg.StartAccountIndex
		}
		newCfg.Normalize()
		if err := SaveConfig(cfgPath, newCfg); err != nil {
			cfgMu.Unlock()
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		prevSyncURL := cfg.SyncServerURL
		prevSyncTok := cfg.SyncToken
		prevVaultRepo := cfg.AIReplyVaultRepo
		cfg = newCfg
		cfgMu.Unlock()
		if bot.AutoReply != nil && bot.AutoReply.Vault != nil {
			if strings.TrimSpace(newCfg.SyncServerURL) != strings.TrimSpace(prevSyncURL) ||
				strings.TrimSpace(newCfg.SyncToken) != strings.TrimSpace(prevSyncTok) ||
				strings.TrimSpace(newCfg.AIReplyVaultRepo) != strings.TrimSpace(prevVaultRepo) {
				bot.AutoReply.Vault.NotifyTransportChanged()
			}
			bot.broadcast("ai_vault", bot.AutoReply.Vault.Snapshot(newCfg))
		}
		if !isRunning {
			bot.SetStartAccountIndexDisplay(newCfg.StartAccountIndex)
		}
		broadcastConfigSync(newCfg, clientID)
		if !isAuto {
			if isRunning {
				bot.Log("info", "配置已保存并热更新（将自动对下一个账号生效）")
			} else {
				bot.Log("info", "配置已保存到本地 config.json")
			}
		}
		writeJSON(w, map[string]any{"ok": true, "config": newCfg, "hot_reloaded": isRunning})
	})

	mux.HandleFunc("/api/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		clientID := strings.TrimSpace(r.Header.Get("X-Client-ID"))
		newCfg := DefaultConfig()
		if err := json.NewDecoder(r.Body).Decode(&newCfg); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.Lock()
		newCfg.AvatarCursor = cfg.AvatarCursor
		newCfg.NickCursor = cfg.NickCursor
		newCfg.NewbieNickCursor = cfg.NewbieNickCursor
		newCfg.AvatarCollectPage = cfg.AvatarCollectPage
		newCfg.UsedAvatarHashes = append([]string(nil), cfg.UsedAvatarHashes...)
		newCfg.DiningCursor = cfg.DiningCursor
		newCfg.DiningCollectPage = cfg.DiningCollectPage
		newCfg.UsedDiningHashes = append([]string(nil), cfg.UsedDiningHashes...)
		newCfg.Normalize()
		_ = SaveConfig(cfgPath, newCfg)
		cfg = newCfg
		cfgMu.Unlock()
		broadcastConfigSync(newCfg, clientID)

		if err := bot.Start(newCfg); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/stop", func(w http.ResponseWriter, r *http.Request) {
		bot.Stop()
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/pause", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		ok := bot.Pause()
		writeJSON(w, map[string]any{"ok": ok})
	})

	mux.HandleFunc("/api/resume", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		ok := bot.Resume()
		writeJSON(w, map[string]any{"ok": ok})
	})

	mux.HandleFunc("/api/skip-wait", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		ok := bot.SkipSwitchWait()
		writeJSON(w, map[string]any{"ok": ok})
	})

	mux.HandleFunc("/api/accounts/reset-progress", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			StartIndex int `json:"start_index"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.StartIndex < 1 {
			req.StartIndex = 1
		}
		cfgMu.Lock()
		cfg.StartAccountIndex = req.StartIndex
		_ = SaveConfig(cfgPath, cfg)
		cfgMu.Unlock()
		bot.SetStartAccountIndexDisplay(req.StartIndex)
		bot.broadcast("progress_update", map[string]any{"start_account_index": req.StartIndex})
		bot.Log("info", "断点起始序号已设为第 %d 个账号", req.StartIndex)
		writeJSON(w, map[string]any{"ok": true, "start_account_index": req.StartIndex})
	})

	mux.HandleFunc("/api/browser/restart", func(w http.ResponseWriter, r *http.Request) {
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		go func() {
			if err := bot.RestartEmbeddedBrowser(c); err != nil {
				bot.Log("error", "重启内置浏览器失败: %v", err)
			}
		}()
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/avatars", func(w http.ResponseWriter, r *http.Request) {
		cfgMu.RLock()
		used := append([]string(nil), cfg.UsedAvatarHashes...)
		cfgMu.RUnlock()
		pool, err := ListAvatarsWithUsed(appDir, used)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{
			"ok":    true,
			"dir":   pool.Dir,
			"count": pool.Total,
			"pool":  pool,
			"items": pool.Items,
		})
	})

	mux.HandleFunc("/api/avatars/open-dir", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_ = EnsureAvatarsDir(appDir)
		dir := AvatarsDir(appDir)
		if err := openFolderInExplorer(dir); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "dir": dir})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "dir": dir})
	})

	mux.HandleFunc("/api/avatars/file", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		if name == "" || filepath.Base(name) != name || !isAvatarExt(name) {
			http.NotFound(w, r)
			return
		}
		full := filepath.Join(AvatarsDir(appDir), name)
		data, err := os.ReadFile(full)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", avatarContentType(name))
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/api/avatars/collect", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !avatarCollecting.CompareAndSwap(false, true) {
			writeJSON(w, map[string]any{"ok": false, "error": "正在采集中，请稍候..."})
			return
		}
		defer avatarCollecting.Store(false)

		var req struct {
			Keyword string `json:"keyword"`
			Count   int    `json:"count"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		cfgMu.Lock()
		if strings.TrimSpace(req.Keyword) != "" {
			newKw := strings.TrimSpace(req.Keyword)
			if newKw != cfg.AvatarKeyword {
				cfg.AvatarCollectPage = 0
			}
			cfg.AvatarKeyword = newKw
		}
		if req.Count >= 1 && req.Count <= 100 {
			cfg.AvatarFetchCount = req.Count
		}
		kw := cfg.AvatarKeyword
		cnt := cfg.AvatarFetchCount
		startPage := cfg.AvatarCollectPage
		used := append([]string(nil), cfg.UsedAvatarHashes...)
		_ = SaveConfig(cfgPath, cfg)
		cfgMu.Unlock()

		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		added, nextPage, total, err := CollectAvatarsWithOptions(ctx, appDir, kw, cnt, startPage, used, bot.Log)

		cfgMu.Lock()
		cfg.AvatarCollectPage = nextPage
		_ = SaveConfig(cfgPath, cfg)
		usedNow := append([]string(nil), cfg.UsedAvatarHashes...)
		cfgMu.Unlock()

		pool, _ := ListAvatarsWithUsed(appDir, usedNow)
		bot.broadcast("avatars_update", pool)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "added": added, "total": total, "pool": pool, "items": pool.Items})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "added": added, "total": total, "dir": pool.Dir, "pool": pool, "items": pool.Items})
	})

	mux.HandleFunc("/api/avatars/upload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_ = EnsureAvatarsDir(appDir)
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "读取上传图片失败: " + err.Error()})
			return
		}
		if r.MultipartForm != nil {
			defer func() { _ = r.MultipartForm.RemoveAll() }()
		}
		cfgMu.RLock()
		used := append([]string(nil), cfg.UsedAvatarHashes...)
		cfgMu.RUnlock()
		usedSet := makeUsedSet(used)

		added, skippedDup, skippedUsed, skippedInvalid := 0, 0, 0, 0
		const maxUploadFileBytes = 15 * 1024 * 1024
		if r.MultipartForm != nil {
			for _, fhs := range r.MultipartForm.File {
				for _, fh := range fhs {
					f, err := fh.Open()
					if err != nil {
						skippedInvalid++
						continue
					}
					raw, rerr := io.ReadAll(io.LimitReader(f, maxUploadFileBytes+1))
					_ = f.Close()
					if rerr != nil || len(raw) == 0 || len(raw) > maxUploadFileBytes {
						skippedInvalid++
						continue
					}
					_, status, serr := SaveNormalizedAvatarWithStatus(appDir, raw, usedSet)
					if serr != nil {
						skippedInvalid++
						continue
					}
					switch status {
					case AvatarSavedNew:
						added++
					case AvatarSkippedUsed:
						skippedUsed++
					default:
						skippedDup++
					}
				}
			}
		}

		pool, _ := ListAvatarsWithUsed(appDir, used)
		bot.broadcast("avatars_update", pool)

		source := strings.TrimSpace(r.FormValue("source"))
		folderName := strings.TrimSpace(r.FormValue("folder_name"))
		batchIdx := strings.TrimSpace(r.FormValue("batch_index"))
		batchTotal := strings.TrimSpace(r.FormValue("batch_total"))
		label := "本地图片"
		if source == "folder" {
			if folderName != "" {
				label = "文件夹「" + folderName + "」"
			} else {
				label = "头像文件夹"
			}
		}
		if batchIdx != "" && batchTotal != "" && batchTotal != "1" {
			bot.Log("info", "📁 %s 导入进度 (%s/%s)：本批新增 %d 张（重复 %d / 已用 %d / 无效 %d），当前可用 %d / 共 %d 张",
				label, batchIdx, batchTotal, added, skippedDup, skippedUsed, skippedInvalid, pool.Unused, pool.Total)
		} else {
			bot.Log("ok", "已从%s导入 %d 张新头像（跳过重复 %d / 已用 %d / 无效 %d），当前可用 %d / 共 %d 张",
				label, added, skippedDup, skippedUsed, skippedInvalid, pool.Unused, pool.Total)
		}
		writeJSON(w, map[string]any{
			"ok":              true,
			"added":           added,
			"skipped_dup":     skippedDup,
			"skipped_used":    skippedUsed,
			"skipped_invalid": skippedInvalid,
			"total":           pool.Total,
			"pool":            pool,
			"items":           pool.Items,
		})
	})

	mux.HandleFunc("/api/avatars/import-folder", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Dir string `json:"dir"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "请求参数解析失败: " + err.Error()})
			return
		}
		cfgMu.RLock()
		used := append([]string(nil), cfg.UsedAvatarHashes...)
		cfgMu.RUnlock()

		res, err := ImportAvatarsFromDir(appDir, req.Dir, used)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		bot.broadcast("avatars_update", res.Pool)
		bot.Log("ok", "📁 已从文件夹「%s」导入 %d 张新头像（共扫描 %d 张，跳过重复 %d / 已用 %d / 无效 %d），当前可用 %d / 共 %d 张",
			filepath.Base(strings.TrimSpace(req.Dir)), res.Added, res.TotalFiles, res.SkippedDup, res.SkippedUsed, res.SkippedInvalid, res.Pool.Unused, res.Pool.Total)
		writeJSON(w, map[string]any{
			"ok":              true,
			"added":           res.Added,
			"skipped_dup":     res.SkippedDup,
			"skipped_used":    res.SkippedUsed,
			"skipped_invalid": res.SkippedInvalid,
			"total_files":     res.TotalFiles,
			"total":           res.Pool.Total,
			"pool":            res.Pool,
			"items":           res.Pool.Items,
		})
	})

	mux.HandleFunc("/api/avatars/prune-used", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		cfgMu.RLock()
		used := append([]string(nil), cfg.UsedAvatarHashes...)
		cfgMu.RUnlock()
		removed, err := ClearUsedAvatarFiles(appDir, used)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		pool, _ := ListAvatarsWithUsed(appDir, used)
		bot.broadcast("avatars_update", pool)
		bot.Log("info", "已清理 %d 张已使用过的头像图片文件（仍保留防重复记录），剩余可用 %d 张", removed, pool.Unused)
		writeJSON(w, map[string]any{"ok": true, "removed": removed, "pool": pool, "items": pool.Items})
	})

	mux.HandleFunc("/api/avatars/clear", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if err := ClearAvatars(appDir); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.Lock()
		cfg.AvatarCursor = 0
		cfg.AvatarCollectPage = 0
		cfg.UsedAvatarHashes = []string{}
		_ = SaveConfig(cfgPath, cfg)
		cfgMu.Unlock()
		bot.ResetAvatarState(0, nil)
		pool, _ := ListAvatarsWithUsed(appDir, nil)
		bot.broadcast("avatars_update", pool)
		bot.Log("info", "已清空本地 avatars 头像库并重置使用记录")
		writeJSON(w, map[string]any{"ok": true, "pool": pool, "items": []AvatarInfo{}})
	})

	mux.HandleFunc("/api/avatars/delete", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "参数解析失败: " + err.Error()})
			return
		}
		if err := DeleteAvatarFile(appDir, req.Name); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.RLock()
		used := append([]string(nil), cfg.UsedAvatarHashes...)
		cfgMu.RUnlock()
		pool, _ := ListAvatarsWithUsed(appDir, used)
		bot.broadcast("avatars_update", pool)
		bot.Log("info", "已删除单张本地头像: %s（当前可用 %d / 共 %d 张）", req.Name, pool.Unused, pool.Total)
		writeJSON(w, map[string]any{"ok": true, "pool": pool, "items": pool.Items})
	})

	mux.HandleFunc("/api/dining", func(w http.ResponseWriter, r *http.Request) {
		cfgMu.RLock()
		used := append([]string(nil), cfg.UsedDiningHashes...)
		cfgMu.RUnlock()
		pool, err := ListDiningPhotosWithUsed(appDir, used)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{
			"ok":    true,
			"dir":   pool.Dir,
			"count": pool.Total,
			"pool":  pool,
			"items": pool.Items,
		})
	})

	mux.HandleFunc("/api/dining/open-dir", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_ = EnsureDiningPhotosDir(appDir)
		dir := DiningPhotosDir(appDir)
		if err := openFolderInExplorer(dir); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "dir": dir})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "dir": dir})
	})

	mux.HandleFunc("/api/dining/file", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		if name == "" || filepath.Base(name) != name || !isAvatarExt(name) {
			http.NotFound(w, r)
			return
		}
		full := filepath.Join(DiningPhotosDir(appDir), name)
		data, err := os.ReadFile(full)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", avatarContentType(name))
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/api/dining/collect", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !diningCollecting.CompareAndSwap(false, true) {
			writeJSON(w, map[string]any{"ok": false, "error": "正在采集高清聚餐图中，请稍候..."})
			return
		}
		defer diningCollecting.Store(false)

		var req struct {
			Keyword    string `json:"keyword"`
			Count      int    `json:"count"`
			TrimBottom *bool  `json:"trim_bottom"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		cfgMu.Lock()
		if strings.TrimSpace(req.Keyword) != "" {
			newKw := strings.TrimSpace(req.Keyword)
			if newKw != cfg.DiningKeyword {
				cfg.DiningCollectPage = 0
			}
			cfg.DiningKeyword = newKw
		}
		if req.Count >= 1 && req.Count <= 100 {
			cfg.DiningFetchCount = req.Count
		}
		if req.TrimBottom != nil {
			cfg.DiningTrimBottom = *req.TrimBottom
		}
		kw := cfg.DiningKeyword
		cnt := cfg.DiningFetchCount
		trimBottom := cfg.DiningTrimBottom
		startPage := cfg.DiningCollectPage
		used := append([]string(nil), cfg.UsedDiningHashes...)
		_ = SaveConfig(cfgPath, cfg)
		cfgMu.Unlock()

		ctx, cancel := context.WithTimeout(r.Context(), 100*time.Second)
		defer cancel()
		colRes, err := CollectDiningPhotosWithOptions(ctx, appDir, kw, cnt, startPage, trimBottom, used, bot.Log)

		cfgMu.Lock()
		cfg.DiningCollectPage = colRes.NextPage
		_ = SaveConfig(cfgPath, cfg)
		usedNow := append([]string(nil), cfg.UsedDiningHashes...)
		cfgMu.Unlock()

		pool, _ := ListDiningPhotosWithUsed(appDir, usedNow)
		bot.broadcast("dining_update", pool)
		if err != nil {
			writeJSON(w, map[string]any{
				"ok":                false,
				"error":             err.Error(),
				"added":             colRes.Added,
				"skipped_watermark": colRes.SkippedWatermark,
				"skipped_low_res":   colRes.SkippedLowRes,
				"skipped_dup":       colRes.SkippedDup,
				"total":             pool.Total,
				"pool":              pool,
				"items":             pool.Items,
			})
			return
		}
		writeJSON(w, map[string]any{
			"ok":                true,
			"added":             colRes.Added,
			"skipped_watermark": colRes.SkippedWatermark,
			"skipped_low_res":   colRes.SkippedLowRes,
			"skipped_dup":       colRes.SkippedDup,
			"total":             pool.Total,
			"dir":               pool.Dir,
			"pool":              pool,
			"items":             pool.Items,
		})
	})

	mux.HandleFunc("/api/dining/upload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_ = EnsureDiningPhotosDir(appDir)
		if err := r.ParseMultipartForm(96 << 20); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "读取上传聚餐图片失败: " + err.Error()})
			return
		}
		if r.MultipartForm != nil {
			defer func() { _ = r.MultipartForm.RemoveAll() }()
		}
		cfgMu.RLock()
		used := append([]string(nil), cfg.UsedDiningHashes...)
		cfgMu.RUnlock()
		usedSet := makeUsedSet(used)

		added, skippedDup, skippedUsed, skippedInvalid := 0, 0, 0, 0
		if r.MultipartForm != nil {
			for _, fhs := range r.MultipartForm.File {
				for _, fh := range fhs {
					f, err := fh.Open()
					if err != nil {
						skippedInvalid++
						continue
					}
					raw, rerr := io.ReadAll(io.LimitReader(f, diningMaxUploadBytes+1))
					_ = f.Close()
					if rerr != nil || len(raw) == 0 || len(raw) > diningMaxUploadBytes {
						skippedInvalid++
						continue
					}
					// Manual import: isManual=true, trimBottomPercent=0 (NEVER crops user photos).
					_, status, serr := SaveDiningPhotoWithStatus(appDir, raw, usedSet, true, 0)
					if serr != nil {
						skippedInvalid++
						continue
					}
					switch status {
					case DiningSavedNew:
						added++
					case DiningSkippedUsed:
						skippedUsed++
					default:
						skippedDup++
					}
				}
			}
		}

		pool, _ := ListDiningPhotosWithUsed(appDir, used)
		bot.broadcast("dining_update", pool)

		source := strings.TrimSpace(r.FormValue("source"))
		folderName := strings.TrimSpace(r.FormValue("folder_name"))
		batchIdx := strings.TrimSpace(r.FormValue("batch_index"))
		batchTotal := strings.TrimSpace(r.FormValue("batch_total"))
		label := "本地聚餐图片"
		if source == "folder" {
			if folderName != "" {
				label = "文件夹「" + folderName + "」"
			} else {
				label = "聚餐图片文件夹"
			}
		}
		if batchIdx != "" && batchTotal != "" && batchTotal != "1" {
			bot.Log("info", "聚餐图 %s 导入进度 (%s/%s)：本批新增 %d 张（重复 %d / 已发 %d / 无效 %d），当前未发 %d / 共 %d 张",
				label, batchIdx, batchTotal, added, skippedDup, skippedUsed, skippedInvalid, pool.Unused, pool.Total)
		} else {
			bot.Log("ok", "已从%s导入 %d 张高清聚餐图（原图不裁剪；跳过重复 %d / 已发 %d / 无效 %d），当前未发 %d / 共 %d 张",
				label, added, skippedDup, skippedUsed, skippedInvalid, pool.Unused, pool.Total)
		}
		writeJSON(w, map[string]any{
			"ok":              true,
			"added":           added,
			"skipped_dup":     skippedDup,
			"skipped_used":    skippedUsed,
			"skipped_invalid": skippedInvalid,
			"total":           pool.Total,
			"pool":            pool,
			"items":           pool.Items,
		})
	})

	mux.HandleFunc("/api/dining/import-folder", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Dir string `json:"dir"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "请求参数解析失败: " + err.Error()})
			return
		}
		cfgMu.RLock()
		used := append([]string(nil), cfg.UsedDiningHashes...)
		cfgMu.RUnlock()

		res, err := ImportDiningPhotosFromDir(appDir, req.Dir, used)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		bot.broadcast("dining_update", res.Pool)
		bot.Log("ok", "已从文件夹「%s」导入 %d 张高清聚餐图（共扫描 %d 张，跳过重复 %d / 已发 %d / 无效 %d），当前未发 %d / 共 %d 张",
			filepath.Base(strings.TrimSpace(req.Dir)), res.Added, res.TotalFiles, res.SkippedDup, res.SkippedUsed, res.SkippedInvalid, res.Pool.Unused, res.Pool.Total)
		writeJSON(w, map[string]any{
			"ok":              true,
			"added":           res.Added,
			"skipped_dup":     res.SkippedDup,
			"skipped_used":    res.SkippedUsed,
			"skipped_invalid": res.SkippedInvalid,
			"total_files":     res.TotalFiles,
			"total":           res.Pool.Total,
			"pool":            res.Pool,
			"items":           res.Pool.Items,
		})
	})

	mux.HandleFunc("/api/dining/prune-used", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		cfgMu.RLock()
		used := append([]string(nil), cfg.UsedDiningHashes...)
		cfgMu.RUnlock()
		removed, err := ClearUsedDiningPhotoFiles(appDir, used)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		pool, _ := ListDiningPhotosWithUsed(appDir, used)
		bot.broadcast("dining_update", pool)
		bot.Log("info", "已清理 %d 张已发送的聚餐图片文件（仍保留防重复记录），剩余未发 %d 张", removed, pool.Unused)
		writeJSON(w, map[string]any{"ok": true, "removed": removed, "pool": pool, "items": pool.Items})
	})

	mux.HandleFunc("/api/dining/clear", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if err := ClearDiningPhotos(appDir); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.Lock()
		cfg.DiningCursor = 0
		cfg.DiningCollectPage = 0
		cfg.UsedDiningHashes = []string{}
		_ = SaveConfig(cfgPath, cfg)
		cfgMu.Unlock()
		bot.ResetDiningState(0, nil)
		pool, _ := ListDiningPhotosWithUsed(appDir, nil)
		bot.broadcast("dining_update", pool)
		bot.Log("info", "已清空本地 dining_photos 聚餐图库并重置已发记录")
		writeJSON(w, map[string]any{"ok": true, "pool": pool, "items": []DiningPhotoInfo{}})
	})

	mux.HandleFunc("/api/dining/delete", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "参数解析失败: " + err.Error()})
			return
		}
		if err := DeleteDiningPhotoFile(appDir, req.Name); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.RLock()
		used := append([]string(nil), cfg.UsedDiningHashes...)
		cfgMu.RUnlock()
		pool, _ := ListDiningPhotosWithUsed(appDir, used)
		bot.broadcast("dining_update", pool)
		bot.Log("info", "已删除单张聚餐图片: %s（当前未发 %d / 共 %d 张）", req.Name, pool.Unused, pool.Total)
		writeJSON(w, map[string]any{"ok": true, "pool": pool, "items": pool.Items})
	})

	mux.HandleFunc("/api/dining/send", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			TargetGroupID string   `json:"target_group_id"`
			FileNames     []string `json:"file_names"`
			Count         int      `json:"count"`
			Caption       string   `json:"caption"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		cfgMu.Lock()
		cfg.DiningTargetGroupID = strings.TrimSpace(req.TargetGroupID)
		if req.Count >= 1 && req.Count <= 9 {
			cfg.DiningSendCount = req.Count
		}
		cfg.DiningCaption = strings.TrimSpace(req.Caption)
		_ = SaveConfig(cfgPath, cfg)
		c := cfg
		c.UsedDiningHashes = append([]string(nil), cfg.UsedDiningHashes...)
		cfgMu.Unlock()

		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		sendRes, err := bot.SendDiningPhotosToGroup(ctx, c, req.TargetGroupID, req.FileNames, req.Count, req.Caption)
		if err != nil {
			cfgMu.RLock()
			usedNow := append([]string(nil), cfg.UsedDiningHashes...)
			cfgMu.RUnlock()
			pool, _ := ListDiningPhotosWithUsed(appDir, usedNow)
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "pool": pool, "items": pool.Items})
			return
		}
		writeJSON(w, map[string]any{
			"ok":              true,
			"target_group_id": sendRes.TargetGroupID,
			"active_chat":     sendRes.ActiveChat,
			"sent_files":      sendRes.SentFiles,
			"sent_count":      sendRes.SentCount,
			"caption":         sendRes.Caption,
			"pool":            sendRes.Pool,
			"items":           sendRes.Pool.Items,
		})
	})

	mux.HandleFunc("/api/nicks/reset", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Target string `json:"target"` // "referrer", "newbie", or ""
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		cfgMu.Lock()
		label := "推荐人与新人昵称库"
		switch req.Target {
		case "referrer":
			cfg.NickCursor = 0
			label = "推荐人昵称库"
		case "newbie":
			cfg.NewbieNickCursor = 0
			label = "新人昵称库"
		default:
			cfg.NickCursor = 0
			cfg.NewbieNickCursor = 0
		}
		_ = SaveConfig(cfgPath, cfg)
		ac, nc, nnc := cfg.AvatarCursor, cfg.NickCursor, cfg.NewbieNickCursor
		usedCopy := append([]string(nil), cfg.UsedAvatarHashes...)
		cfgMu.Unlock()

		bot.SyncPersistedState(ac, nc, nnc, usedCopy)
		bot.broadcast("cursors_update", map[string]any{
			"avatar_cursor":      ac,
			"nick_cursor":        nc,
			"newbie_nick_cursor": nnc,
		})
		bot.Log("info", "已将「%s」循环进度重置为第 1 个", label)
		writeJSON(w, map[string]any{"ok": true, "nick_cursor": nc, "newbie_nick_cursor": nnc})
	})

	mux.HandleFunc("/api/nicks/collect", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Target             string  `json:"target"`                // "referrer", "newbie", or "both"
			Count              int     `json:"count"`                 // default 300
			Style              string  `json:"style"`                 // "mixed", "realname", "nickname"
			Replace            bool    `json:"replace"`               // true = replace target pool; false = append new unique names
			NickPoolText       *string `json:"nick_pool_text"`        // live UI text to preserve & exclude
			NewbieNickPoolText *string `json:"newbie_nick_pool_text"` // live UI text to preserve & exclude
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		cnt := req.Count
		if cnt <= 0 {
			cnt = DefaultNickCollectCount
		}
		if cnt > MaxNickCollectCount {
			cnt = MaxNickCollectCount
		}
		target := strings.ToLower(strings.TrimSpace(req.Target))
		if target != "referrer" && target != "newbie" && target != "both" {
			target = "both"
		}

		cfgMu.Lock()
		refRaw := cfg.NickPoolText
		newbieRaw := cfg.NewbieNickPoolText
		if req.NickPoolText != nil {
			refRaw = *req.NickPoolText
		}
		if req.NewbieNickPoolText != nil {
			newbieRaw = *req.NewbieNickPoolText
		}
		refList, newbieList, _ := DedupeNickPools(ParseNickPool(refRaw), ParseNickPool(newbieRaw))

		buildExclude := func(a, b []string) map[string]struct{} {
			ex := make(map[string]struct{}, len(a)+len(b))
			for _, x := range a {
				ex[x] = struct{}{}
			}
			for _, x := range b {
				ex[x] = struct{}{}
			}
			return ex
		}

		var addedRef, addedNewbie int
		switch target {
		case "referrer":
			if req.Replace {
				refList = nil
				cfg.NickCursor = 0
			}
			wasEmpty := len(refList) == 0
			fresh := GenerateChineseNicks(cnt, req.Style, buildExclude(refList, newbieList))
			addedRef = len(fresh)
			refList = append(refList, fresh...)
			if wasEmpty {
				cfg.NickCursor = 0
			}
		case "newbie":
			if req.Replace {
				newbieList = nil
				cfg.NewbieNickCursor = 0
			}
			wasEmpty := len(newbieList) == 0
			fresh := GenerateChineseNicks(cnt, req.Style, buildExclude(refList, newbieList))
			addedNewbie = len(fresh)
			newbieList = append(newbieList, fresh...)
			if wasEmpty {
				cfg.NewbieNickCursor = 0
			}
		default: // "both"
			if req.Replace {
				refList = nil
				newbieList = nil
				cfg.NickCursor = 0
				cfg.NewbieNickCursor = 0
			}
			wasRefEmpty := len(refList) == 0
			wasNewbieEmpty := len(newbieList) == 0
			freshRef := GenerateChineseNicks(cnt, req.Style, buildExclude(refList, newbieList))
			addedRef = len(freshRef)
			refList = append(refList, freshRef...)
			freshNewbie := GenerateChineseNicks(cnt, req.Style, buildExclude(refList, newbieList))
			addedNewbie = len(freshNewbie)
			newbieList = append(newbieList, freshNewbie...)
			if wasRefEmpty {
				cfg.NickCursor = 0
			}
			if wasNewbieEmpty {
				cfg.NewbieNickCursor = 0
			}
		}

		// Final mathematical guarantee: zero duplicates within or across pools
		refList, newbieList, _ = DedupeNickPools(refList, newbieList)
		cfg.NickPoolText = FormatNickPool(refList)
		cfg.NewbieNickPoolText = FormatNickPool(newbieList)
		_ = SaveConfig(cfgPath, cfg)

		ac, nc, nnc := cfg.AvatarCursor, cfg.NickCursor, cfg.NewbieNickCursor
		usedCopy := append([]string(nil), cfg.UsedAvatarHashes...)
		refTextOut := cfg.NickPoolText
		newbieTextOut := cfg.NewbieNickPoolText
		cfgMu.Unlock()

		bot.SyncPersistedState(ac, nc, nnc, usedCopy)
		bot.broadcast("cursors_update", map[string]any{
			"avatar_cursor":      ac,
			"nick_cursor":        nc,
			"newbie_nick_cursor": nnc,
		})

		switch target {
		case "referrer":
			bot.Log("ok", "推荐人昵称库自动采集完成：新增 %d 个中文名字/昵称（已避开新人昵称库无重复），当前共 %d 个", addedRef, len(refList))
		case "newbie":
			bot.Log("ok", "新人昵称库自动采集完成：新增 %d 个中文名字/昵称（已避开推荐人昵称库无重复），当前共 %d 个", addedNewbie, len(newbieList))
		default:
			bot.Log("ok", "双库自动采集完成：推荐人新增 %d 个（共 %d 个）、新人新增 %d 个（共 %d 个），两库零重复", addedRef, len(refList), addedNewbie, len(newbieList))
		}

		writeJSON(w, map[string]any{
			"ok":                    true,
			"target":                target,
			"added_referrer":        addedRef,
			"added_newbie":          addedNewbie,
			"referrer_count":        len(refList),
			"newbie_count":          len(newbieList),
			"nick_pool_text":        refTextOut,
			"newbie_nick_pool_text": newbieTextOut,
			"nick_cursor":           nc,
			"newbie_nick_cursor":    nnc,
		})
	})

	mux.HandleFunc("/api/env/check", func(w http.ResponseWriter, r *http.Request) {
		cfgMu.RLock()
		bp := cfg.BrowserPath
		cfgMu.RUnlock()
		writeJSON(w, map[string]any{
			"ok":       true,
			"env":      InspectBrowserEnv(appDir, bp),
			"progress": envInstaller.Snapshot(),
		})
	})

	mux.HandleFunc("/api/env/install-chrome", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		err := envInstaller.StartInstall(func(chromePath string) {
			cfgMu.RLock()
			c := cfg
			cfgMu.RUnlock()
			envNow := InspectBrowserEnv(appDir, c.BrowserPath)
			bot.broadcast("env_status", envNow)
			if !*noBootBrowser {
				go func() {
					if rerr := bot.RestartEmbeddedBrowser(c); rerr != nil {
						bot.Log("error", "启用便携版 Chrome 内核失败: %v", rerr)
					}
					envInstaller.MarkBrowserReady()
					bot.broadcast("env_status", InspectBrowserEnv(appDir, c.BrowserPath))
				}()
			} else {
				envInstaller.MarkBrowserReady()
			}
		}, nil)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/clear-logs", func(w http.ResponseWriter, r *http.Request) {
		bot.ClearLogs()
		writeJSON(w, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/update/check", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			UpdateURL string `json:"update_url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		cfgMu.Lock()
		if strings.TrimSpace(body.UpdateURL) != "" {
			cfg.UpdateURL = strings.TrimSpace(body.UpdateURL)
			_ = SaveConfig(cfgPath, cfg)
		}
		targetURL := cfg.UpdateURL
		cfgMu.Unlock()

		ctx, cancel := context.WithTimeout(r.Context(), 18*time.Second)
		defer cancel()
		info := updater.CheckUpdate(ctx, targetURL)
		writeJSON(w, info)
	})

	mux.HandleFunc("/api/update/apply", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			UpdateURL   string `json:"update_url"`
			DownloadURL string `json:"download_url"`
			Version     string `json:"version"`
			SHA256      string `json:"sha256"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		var info UpdateInfo
		if strings.TrimSpace(req.DownloadURL) != "" {
			info = UpdateInfo{
				CurrentVersion: AppVersion,
				LatestVersion:  req.Version,
				HasUpdate:      true,
				DownloadURL:    strings.TrimSpace(req.DownloadURL),
				SHA256:         strings.TrimSpace(req.SHA256),
			}
		} else {
			last, _ := updater.Snapshot()
			if last != nil && last.HasUpdate && last.DownloadURL != "" {
				info = *last
			} else {
				cfgMu.RLock()
				uURL := cfg.UpdateURL
				cfgMu.RUnlock()
				if strings.TrimSpace(req.UpdateURL) != "" {
					uURL = strings.TrimSpace(req.UpdateURL)
				}
				ctx, cancel := context.WithTimeout(r.Context(), 18*time.Second)
				checked := updater.CheckUpdate(ctx, uURL)
				cancel()
				if checked.Error != "" {
					writeJSON(w, map[string]any{"ok": false, "error": checked.Error})
					return
				}
				if !checked.HasUpdate {
					writeJSON(w, map[string]any{"ok": false, "error": "当前已是最新版本"})
					return
				}
				info = checked
			}
		}

		err := updater.StartApplyUpdate(
			info,
			buildRestartArgs(),
			func() { bot.CloseBrowser() },
			triggerQuit,
		)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})

	// ---- Full Backup / Migration & PC <-> Server Delta Sync API ----
	mux.HandleFunc("/api/sync/export", func(w http.ResponseWriter, r *http.Request) {
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		ts := time.Now().Format("20060102-150405")
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="autochat-backup-%s.zip"`, ts))
		w.Header().Set("Cache-Control", "no-store")
		if err := ExportSyncZip(w, appDir, c); err != nil {
			bot.Log("error", "导出全量备份包失败: %v", err)
		}
	})

	mux.HandleFunc("/api/sync/manifest", func(w http.ResponseWriter, r *http.Request) {
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		manifest := BuildSyncManifest(appDir, c)
		writeJSON(w, map[string]any{"ok": true, "manifest": manifest})
	})

	mux.HandleFunc("/api/sync/upload-asset", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		kind := strings.TrimSpace(r.URL.Query().Get("kind"))
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		raw, err := io.ReadAll(io.LimitReader(r.Body, syncMaxSingleFile+1))
		if err != nil || len(raw) == 0 || len(raw) > syncMaxSingleFile {
			writeJSON(w, map[string]any{"ok": false, "error": "读取同步图片失败或体积超限"})
			return
		}
		if err := SaveRawSyncAsset(appDir, kind, name, raw); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.RLock()
		usedAv := append([]string(nil), cfg.UsedAvatarHashes...)
		usedDn := append([]string(nil), cfg.UsedDiningHashes...)
		cfgMu.RUnlock()
		if kind == "avatars" {
			if pool, perr := ListAvatarsWithUsed(appDir, usedAv); perr == nil {
				bot.broadcast("avatars_update", pool)
			}
		} else if kind == "dining_photos" {
			if pool, perr := ListDiningPhotosWithUsed(appDir, usedDn); perr == nil {
				bot.broadcast("dining_update", pool)
			}
		}
		writeJSON(w, map[string]any{"ok": true, "kind": kind, "name": name})
	})

	mux.HandleFunc("/api/sync/import", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var raw []byte
		ct := strings.ToLower(r.Header.Get("Content-Type"))
		if strings.HasPrefix(ct, "multipart/form-data") {
			if err := r.ParseMultipartForm(128 << 20); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": "解析上传数据包失败: " + err.Error()})
				return
			}
			if r.MultipartForm != nil {
				defer func() { _ = r.MultipartForm.RemoveAll() }()
			}
			f, _, err := r.FormFile("file")
			if err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": "未找到上传文件字段 (file)"})
				return
			}
			raw, err = io.ReadAll(io.LimitReader(f, syncMaxArchiveBytes+1))
			_ = f.Close()
			if err != nil || len(raw) == 0 || int64(len(raw)) > syncMaxArchiveBytes {
				writeJSON(w, map[string]any{"ok": false, "error": "读取上传文件失败或超过大小限制"})
				return
			}
		} else {
			var err error
			raw, err = io.ReadAll(io.LimitReader(r.Body, syncMaxArchiveBytes+1))
			if err != nil || len(raw) == 0 || int64(len(raw)) > syncMaxArchiveBytes {
				writeJSON(w, map[string]any{"ok": false, "error": "读取请求体数据失败或超过大小限制"})
				return
			}
		}

		cfgMu.Lock()
		mergedCfg, stats, err := ImportSyncData(appDir, raw, cfg)
		if err != nil {
			cfgMu.Unlock()
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := SaveConfig(cfgPath, mergedCfg); err != nil {
			cfgMu.Unlock()
			writeJSON(w, map[string]any{"ok": false, "error": "保存同步配置失败: " + err.Error()})
			return
		}
		cfg = mergedCfg
		ac, nc, nnc := cfg.AvatarCursor, cfg.NickCursor, cfg.NewbieNickCursor
		dc := cfg.DiningCursor
		usedAv := append([]string(nil), cfg.UsedAvatarHashes...)
		usedDn := append([]string(nil), cfg.UsedDiningHashes...)
		startIdx := cfg.StartAccountIndex
		cfgMu.Unlock()

		bot.SyncPersistedState(ac, nc, nnc, usedAv)
		bot.SyncDiningState(dc, usedDn)
		bot.SetStartAccountIndexDisplay(startIdx)

		avPool, _ := ListAvatarsWithUsed(appDir, usedAv)
		dnPool, _ := ListDiningPhotosWithUsed(appDir, usedDn)
		broadcastConfigSync(mergedCfg, "")
		bot.broadcast("avatars_update", avPool)
		bot.broadcast("dining_update", dnPool)
		bot.Log("ok", "数据包导入同步完成：配置恢复=%v，新增头像 %d 张，新增聚餐图 %d 张", stats.ConfigRestored, stats.AvatarsAdded, stats.DiningAdded)

		writeJSON(w, map[string]any{
			"ok":          true,
			"stats":       stats,
			"config":      mergedCfg,
			"avatar_pool": avPool,
			"dining_pool": dnPool,
		})
	})

	mux.HandleFunc("/api/sync/remote-push", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ServerURL string `json:"server_url"`
			Token     string `json:"token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		cfgMu.Lock()
		if strings.TrimSpace(req.ServerURL) != "" {
			cfg.SyncServerURL = strings.TrimSpace(req.ServerURL)
		}
		if strings.TrimSpace(req.Token) != "" {
			cfg.SyncToken = strings.TrimSpace(req.Token)
		}
		_ = SaveConfig(cfgPath, cfg)
		c := cfg
		sURL := cfg.SyncServerURL
		tok := cfg.SyncToken
		cfgMu.Unlock()

		ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
		defer cancel()
		stats, err := PushDataToRemoteServer(ctx, appDir, sURL, tok, c, bot.Log)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		var vSnap VaultStatus
		if bot.AutoReply != nil && bot.AutoReply.Vault != nil {
			bot.AutoReply.Vault.NotifyTransportChanged()
			vSnap = bot.AutoReply.Vault.Snapshot(c)
			bot.broadcast("ai_vault", vSnap)
		}
		writeJSON(w, map[string]any{"ok": true, "stats": stats, "vault": vSnap})
	})

	mux.HandleFunc("/api/sync/remote-pull", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ServerURL string `json:"server_url"`
			Token     string `json:"token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		cfgMu.Lock()
		if strings.TrimSpace(req.ServerURL) != "" {
			cfg.SyncServerURL = strings.TrimSpace(req.ServerURL)
		}
		if strings.TrimSpace(req.Token) != "" {
			cfg.SyncToken = strings.TrimSpace(req.Token)
		}
		cur := cfg
		sURL := cfg.SyncServerURL
		tok := cfg.SyncToken
		cfgMu.Unlock()

		ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
		defer cancel()
		mergedCfg, stats, err := PullDataFromRemoteServer(ctx, appDir, sURL, tok, cur, bot.Log)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.Lock()
		if err := SaveConfig(cfgPath, mergedCfg); err != nil {
			cfgMu.Unlock()
			writeJSON(w, map[string]any{"ok": false, "error": "保存拉取配置失败: " + err.Error()})
			return
		}
		cfg = mergedCfg
		ac, nc, nnc := cfg.AvatarCursor, cfg.NickCursor, cfg.NewbieNickCursor
		dc := cfg.DiningCursor
		usedAv := append([]string(nil), cfg.UsedAvatarHashes...)
		usedDn := append([]string(nil), cfg.UsedDiningHashes...)
		startIdx := cfg.StartAccountIndex
		cfgMu.Unlock()

		bot.SyncPersistedState(ac, nc, nnc, usedAv)
		bot.SyncDiningState(dc, usedDn)
		bot.SetStartAccountIndexDisplay(startIdx)
		avPool, _ := ListAvatarsWithUsed(appDir, usedAv)
		dnPool, _ := ListDiningPhotosWithUsed(appDir, usedDn)
		broadcastConfigSync(mergedCfg, "")
		bot.broadcast("avatars_update", avPool)
		bot.broadcast("dining_update", dnPool)
		if stats.MemorySynced || stats.LearnedSynced {
			_, memMeta := LoadMemoryArchive(appDir)
			bot.broadcast("ai_memory_update", memMeta)
		}
		if stats.PlaybookScenesSynced > 0 && bot.AutoReply != nil && bot.AutoReply.Playbook != nil {
			bot.AutoReply.Playbook.loadPersisted()
			bot.broadcast("ai_playbook", bot.AutoReply.Playbook.Snapshot(mergedCfg))
		}
		var vSnap VaultStatus
		if bot.AutoReply != nil && bot.AutoReply.Vault != nil {
			bot.AutoReply.Vault.NotifyTransportChanged()
			vSnap = bot.AutoReply.Vault.Snapshot(mergedCfg)
			bot.broadcast("ai_vault", vSnap)
		}

		writeJSON(w, map[string]any{
			"ok":          true,
			"stats":       stats,
			"config":      mergedCfg,
			"avatar_pool": avPool,
			"dining_pool": dnPool,
			"vault":       vSnap,
		})
	})

	// ---- Standalone Manual-Start AI Red-Dot Customer Service Auto-Reply APIs (v1.5.0 / v2.0.0) ----
	mux.HandleFunc("/api/ai/state", func(w http.ResponseWriter, r *http.Request) {
		lifecycle.MarkHTTPActivity(time.Now().UnixMilli())
		writeJSON(w, map[string]any{"ok": true, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/silent-learn/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		clientID := strings.TrimSpace(r.Header.Get("X-Client-ID"))
		cfgMu.Lock()
		c := cfg
		if r.Body != nil {
			bodyBytes, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if len(strings.TrimSpace(string(bodyBytes))) > 0 {
				var next Config
				next = c
				if err := json.Unmarshal(bodyBytes, &next); err == nil {
					next.Normalize()
					_ = SaveConfig(cfgPath, next)
					cfg = next
					c = next
					broadcastConfigSync(next, clientID)
				}
			}
		}
		cfgMu.Unlock()
		if err := bot.AutoReply.StartSilentLearning(c); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "ai_reply": bot.AutoReply.Snapshot()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/silent-learn/stop", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		bot.AutoReply.Stop()
		writeJSON(w, map[string]any{"ok": true, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		clientID := strings.TrimSpace(r.Header.Get("X-Client-ID"))
		cfgMu.Lock()
		c := cfg
		cfgMu.Unlock()
		// Allow optional inline config body so any unsaved AI tab edits take effect immediately
		bodyBytes, _ := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
		if len(strings.TrimSpace(string(bodyBytes))) > 2 {
			updated := c
			if err := json.Unmarshal(bodyBytes, &updated); err == nil {
				updated.AvatarCursor = c.AvatarCursor
				updated.NickCursor = c.NickCursor
				updated.NewbieNickCursor = c.NewbieNickCursor
				updated.UsedAvatarHashes = c.UsedAvatarHashes
				updated.DiningCursor = c.DiningCursor
				updated.UsedDiningHashes = c.UsedDiningHashes
				updated.Normalize()
				cfgMu.Lock()
				cfg = updated
				cfgMu.Unlock()
				_ = SaveConfig(cfgPath, updated)
				broadcastConfigSync(updated, clientID)
				c = updated
			}
		}
		if err := bot.AutoReply.Start(c); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/stop", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		bot.AutoReply.Stop()
		writeJSON(w, map[string]any{"ok": true, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/login", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		clientID := strings.TrimSpace(r.Header.Get("X-Client-ID"))
		cfgMu.Lock()
		c := cfg
		cfgMu.Unlock()
		bodyBytes, _ := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
		if len(strings.TrimSpace(string(bodyBytes))) > 2 {
			updated := c
			if err := json.Unmarshal(bodyBytes, &updated); err == nil {
				updated.AvatarCursor = c.AvatarCursor
				updated.NickCursor = c.NickCursor
				updated.NewbieNickCursor = c.NewbieNickCursor
				updated.UsedAvatarHashes = c.UsedAvatarHashes
				updated.DiningCursor = c.DiningCursor
				updated.UsedDiningHashes = c.UsedDiningHashes
				updated.Normalize()
				cfgMu.Lock()
				cfg = updated
				cfgMu.Unlock()
				_ = SaveConfig(cfgPath, updated)
				broadcastConfigSync(updated, clientID)
				c = updated
			}
		}
		snap, err := bot.AutoReply.LoginDesignatedAccount(r.Context(), c)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "ai_reply": snap})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "ai_reply": snap})
	})

	mux.HandleFunc("/api/ai/scan-now", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		snap, err := bot.AutoReply.ScanNow(r.Context(), c)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "ai_reply": snap})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "ai_reply": snap})
	})

	mux.HandleFunc("/api/ai/test-active", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		item, err := bot.AutoReply.TestActiveChatDraft(r.Context(), c)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "draft": item, "ai_reply": bot.AutoReply.Snapshot()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "draft": item, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/test-llm", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Channel     string  `json:"channel"` // "primary" or "fallback"
			Proto       string  `json:"proto"`
			BaseURL     string  `json:"base_url"`
			Model       string  `json:"model"`
			APIKey      string  `json:"api_key"`
			Temperature float64 `json:"temperature"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		ch := LLMChannelConfig{
			Name:        req.Channel,
			Proto:       req.Proto,
			BaseURL:     req.BaseURL,
			Model:       req.Model,
			APIKey:      req.APIKey,
			Temperature: req.Temperature,
		}
		usedModel, reply, latencyMs, err := TestLLMChannel(r.Context(), ch)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "latency_ms": latencyMs})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "used_model": usedModel, "reply": reply, "latency_ms": latencyMs})
	})

	mux.HandleFunc("/api/ai/memory", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			content, meta := LoadMemoryArchive(appDir)
			writeJSON(w, map[string]any{"ok": true, "content": content, "meta": meta})
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Content string `json:"content"`
			Source  string `json:"source"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, maxMemorySyncBytes+4096)).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		src := strings.TrimSpace(req.Source)
		if src == "" {
			src = "local_edit"
		}
		meta, _, err := SaveMemoryArchive(appDir, req.Content, src, "")
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		bot.Log("ok", "📘 已保存记忆档案到本地私有目录（共 %d 字）", meta.CharCount)
		bot.broadcast("ai_memory_update", meta)
		writeJSON(w, map[string]any{"ok": true, "meta": meta})
	})

	mux.HandleFunc("/api/ai/memory/sync-url", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			URL string `json:"url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		syncURL := strings.TrimSpace(req.URL)
		if syncURL == "" {
			cfgMu.RLock()
			syncURL = cfg.AIReplyMemorySyncURL
			cfgMu.RUnlock()
		}
		meta, changed, err := SyncMemoryFromURL(r.Context(), appDir, syncURL)
		if err != nil {
			bot.broadcast("ai_memory_update", meta)
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "meta": meta})
			return
		}
		bot.Log("ok", "📘 已从云端同步最新记忆档案（共 %d 字，变更=%v）", meta.CharCount, changed)
		bot.broadcast("ai_memory_update", meta)
		writeJSON(w, map[string]any{"ok": true, "changed": changed, "meta": meta})
	})

	mux.HandleFunc("/api/ai/memory/test-retrieve", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Query       string `json:"query"`
			ContactName string `json:"contact_name"`
			MaxChunks   int    `json:"max_chunks"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 128*1024)).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		q := strings.TrimSpace(req.Query)
		contact := strings.TrimSpace(req.ContactName)
		if q == "" && contact == "" {
			writeJSON(w, map[string]any{"ok": false, "error": "请输入一句模拟客户提问或备注名再测试"})
			return
		}
		t0 := time.Now()
		cfgMu.RLock()
		quickQAs := append([]QuickQAItem(nil), cfg.AIReplyQuickQAs...)
		briefings := append([]DailyBriefingItem(nil), cfg.AIReplyDailyBriefings...)
		cfgMu.RUnlock()
		memText, _ := LoadCombinedMemoryArchiveAll(appDir, quickQAs, briefings)
		if strings.TrimSpace(memText) == "" {
			writeJSON(w, map[string]any{"ok": false, "error": "当前尚未导入记忆档案、每日讲话或快捷标准 Q&A"})
			return
		}
		allChunks := SplitMemoryArchiveChunks(memText)
		_, rawChars, focusedChars, skippedProfiles, skippedLogs := BuildFocusedMemoryPromptDetailed(memText, contact, 10000)
		var msgs []ChatMessageContext
		if q != "" {
			msgs = []ChatMessageContext{{Role: "customer", Text: q}}
		}
		maxC := req.MaxChunks
		if maxC <= 0 || maxC > 10 {
			maxC = 8
		}
		hits := RetrieveRelevantMemoryChunks(memText, contact, msgs, maxC)
		items := make([]map[string]any, 0, len(hits))
		for _, h := range hits {
			items = append(items, map[string]any{
				"section_path": h.Chunk.SectionPath,
				"title":        h.Chunk.Title,
				"kind":         h.Chunk.Kind,
				"kind_label":   chunkKindDisplayName(h.Chunk.Kind),
				"score":        h.Score,
				"preview":      truncateRunes(h.Chunk.Content, 160),
				"content":      h.Chunk.Content,
			})
		}
		writeJSON(w, map[string]any{
			"ok":               true,
			"total_chunks":     len(allChunks),
			"raw_chars":        rawChars,
			"focused_chars":    focusedChars,
			"skipped_profiles": skippedProfiles,
			"skipped_logs":     skippedLogs,
			"briefings_count":  len(briefings),
			"elapsed_us":       time.Since(t0).Microseconds(),
			"labels":           RetrievedChunkLabels(hits),
			"chunks":           items,
		})
	})

	mux.HandleFunc("/api/ai/briefings", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			cfgMu.RLock()
			list := append([]DailyBriefingItem(nil), cfg.AIReplyDailyBriefings...)
			cfgMu.RUnlock()
			writeJSON(w, map[string]any{"ok": true, "items": list})
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Action string              `json:"action"` // "upsert" | "delete" | "replace"
			Item   DailyBriefingItem   `json:"item"`
			ID     string              `json:"id"`
			Items  []DailyBriefingItem `json:"items"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 2*1024*1024)).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "解析请求失败: " + err.Error()})
			return
		}
		nowStr := memoryNowFunc().Format("2006-01-02 15:04:05")
		cfgMu.Lock()
		switch strings.ToLower(strings.TrimSpace(req.Action)) {
		case "delete":
			delID := strings.TrimSpace(req.ID)
			if delID == "" {
				delID = strings.TrimSpace(req.Item.ID)
			}
			kept := make([]DailyBriefingItem, 0, len(cfg.AIReplyDailyBriefings))
			for _, it := range cfg.AIReplyDailyBriefings {
				if it.ID != delID {
					kept = append(kept, it)
				}
			}
			cfg.AIReplyDailyBriefings = kept
		case "replace":
			cfg.AIReplyDailyBriefings = req.Items
		default:
			it := req.Item
			it.Date = normalizeBriefingDateString(it.Date, memoryNowFunc())
			if it.Date == "" {
				it.Date = memoryNowFunc().Format("2006-01-02")
			}
			it.UpdatedAt = nowStr
			replaced := false
			if strings.TrimSpace(it.ID) != "" {
				for i := range cfg.AIReplyDailyBriefings {
					if cfg.AIReplyDailyBriefings[i].ID == it.ID {
						cfg.AIReplyDailyBriefings[i] = it
						replaced = true
						break
					}
				}
			}
			if !replaced {
				cfg.AIReplyDailyBriefings = append([]DailyBriefingItem{it}, cfg.AIReplyDailyBriefings...)
			}
		}
		cfg.Normalize()
		if err := SaveConfig(cfgPath, cfg); err != nil {
			cfgMu.Unlock()
			writeJSON(w, map[string]any{"ok": false, "error": "保存配置失败: " + err.Error()})
			return
		}
		savedList := append([]DailyBriefingItem(nil), cfg.AIReplyDailyBriefings...)
		cfgMu.Unlock()

		bot.Log("ok", "📢 已更新每日讲话永久记忆库（当前共 %d 场）", len(savedList))
		writeJSON(w, map[string]any{"ok": true, "items": savedList})
	})

	mux.HandleFunc("/api/ai/briefings/ingest", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			RawText string `json:"raw_text"`
			Date    string `json:"date"`
			Title   string `json:"title"`
			Speaker string `json:"speaker"`
			UseAI   *bool  `json:"use_ai"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 2*1024*1024)).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "解析请求失败: " + err.Error()})
			return
		}
		useAI := true
		if req.UseAI != nil {
			useAI = *req.UseAI
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()

		item, modeNote, err := IngestDailyBriefingTranscript(r.Context(), c, req.RawText, req.Date, req.Title, req.Speaker, useAI)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}

		cfgMu.Lock()
		// Upsert if same ID already exists; otherwise prepend newest briefing
		replaced := false
		for i := range cfg.AIReplyDailyBriefings {
			if cfg.AIReplyDailyBriefings[i].ID == item.ID {
				cfg.AIReplyDailyBriefings[i] = item
				replaced = true
				break
			}
		}
		if !replaced {
			cfg.AIReplyDailyBriefings = append([]DailyBriefingItem{item}, cfg.AIReplyDailyBriefings...)
		}
		cfg.Normalize()
		if err := SaveConfig(cfgPath, cfg); err != nil {
			cfgMu.Unlock()
			writeJSON(w, map[string]any{"ok": false, "error": "保存每日讲话失败: " + err.Error()})
			return
		}
		savedList := append([]DailyBriefingItem(nil), cfg.AIReplyDailyBriefings...)
		cfgMu.Unlock()

		bot.Log("ok", "📢 已永久记住每日讲话「%s」（日期 %s · 拆出 %d 条原子知识点 · 模式 %s）", item.Title, item.Date, len(item.KeyPoints), modeNote)
		writeJSON(w, map[string]any{
			"ok":        true,
			"item":      item,
			"mode":      modeNote,
			"items":     savedList,
			"count":     len(savedList),
			"kp_count":  len(item.KeyPoints),
		})
	})

	mux.HandleFunc("/api/ai/vision/test", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		type imgPayload struct {
			ImageBase64 string `json:"image_base64"`
			MimeType    string `json:"mime_type"`
		}
		var req struct {
			ImageBase64 string       `json:"image_base64"`
			MimeType    string       `json:"mime_type"`
			Images      []imgPayload `json:"images"`
			Query       string       `json:"query"`
			ContactName string       `json:"contact_name"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 24*1024*1024)).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "解析请求失败: " + err.Error()})
			return
		}
		rawItems := req.Images
		if len(rawItems) == 0 && strings.TrimSpace(req.ImageBase64) != "" {
			rawItems = []imgPayload{{ImageBase64: req.ImageBase64, MimeType: req.MimeType}}
		}
		if len(rawItems) == 0 {
			writeJSON(w, map[string]any{"ok": false, "error": "请先选择 1~4 张测试截图"})
			return
		}
		if len(rawItems) > 4 {
			rawItems = rawItems[:4]
		}
		atts := make([]AIImageAttachment, 0, len(rawItems))
		for idx, item := range rawItems {
			rawB64 := strings.TrimSpace(item.ImageBase64)
			mimeHint := strings.TrimSpace(item.MimeType)
			if strings.HasPrefix(strings.ToLower(rawB64), "data:") {
				if comma := strings.Index(rawB64, ","); comma > 0 {
					meta := rawB64[5:comma]
					if m := strings.SplitN(meta, ";", 2)[0]; m != "" {
						mimeHint = m
					}
					rawB64 = strings.TrimSpace(rawB64[comma+1:])
				}
			}
			if rawB64 == "" {
				continue
			}
			rawBytes, err := base64.StdEncoding.DecodeString(rawB64)
			if err != nil || len(rawBytes) < 128 {
				writeJSON(w, map[string]any{"ok": false, "error": fmt.Sprintf("第 %d 张图片 Base64 数据无效", idx+1)})
				return
			}
			detectedMime := http.DetectContentType(rawBytes)
			switch detectedMime {
			case "image/jpeg", "image/png", "image/webp", "image/gif":
				mimeHint = detectedMime
			default:
				if !strings.HasPrefix(strings.ToLower(mimeHint), "image/") {
					writeJSON(w, map[string]any{"ok": false, "error": "不支持的文件格式，请上传 PNG / JPG / WebP / GIF 截图或表情包"})
					return
				}
			}
			normMime, normBytes, imgW, imgH, isAnimGIF, gifFrames := normalizeImageBytesForVisionDetailed(rawBytes, mimeHint)
			capMethod := "local-upload"
			if isAnimGIF {
				capMethod = "local-upload+gif-storyboard"
			} else if gifFrames > 0 {
				capMethod = "local-upload+gif-jpeg"
			}
			atts = append(atts, AIImageAttachment{
				MimeType:      normMime,
				DataBase64:    base64.StdEncoding.EncodeToString(normBytes),
				SourceURL:     fmt.Sprintf("local-vision-test-%d", idx+1),
				Width:         imgW,
				Height:        imgH,
				ByteSize:      len(normBytes),
				CaptureMethod: capMethod,
				IsAnimatedGIF: isAnimGIF,
				FrameCount:    gifFrames,
			})
		}
		if len(atts) == 0 {
			writeJSON(w, map[string]any{"ok": false, "error": "请先选择至少一张有效测试截图或 GIF 表情包"})
			return
		}

		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		c.Normalize()
		if strings.TrimSpace(c.AIReplyPrimaryKey) == "" && (!c.AIReplyFallbackEnabled || strings.TrimSpace(c.AIReplyFallbackKey) == "") {
			writeJSON(w, map[string]any{"ok": false, "error": "请先在「④ AI 大模型通道」填写 API Key 并保存"})
			return
		}

		memText, _ := LoadCombinedMemoryArchiveAll(appDir, c.AIReplyQuickQAs, c.AIReplyDailyBriefings)
		qText := strings.TrimSpace(req.Query)
		hasGIF := false
		for _, a := range atts {
			if a.IsAnimatedGIF || a.FrameCount > 0 {
				hasGIF = true
				break
			}
		}
		msgCT := 6
		msgText := "[图片消息]"
		if hasGIF {
			msgCT = 15
			msgText = "[GIF表情包]"
		}
		if qText != "" {
			msgCT = 8
			msgText = "[图文消息] " + qText
		}
		contact := strings.TrimSpace(req.ContactName)
		if contact == "" {
			contact = "测试客户"
		}
		aiRes, aiErr := GenerateAIReply(r.Context(), c, AIReplyRequest{
			ContactName:    contact,
			Messages:       []ChatMessageContext{{Role: "customer", ContentType: msgCT, Text: msgText}},
			Images:         atts,
			MemoryArchive:  memText,
			QuickQAs:       c.AIReplyQuickQAs,
			DailyBriefings: c.AIReplyDailyBriefings,
			HardRedlines:   c.AIReplyHardRedlines,
			ExtraPrompt:    c.AIReplyExtraPrompt,
			SplitSegments:  c.AIReplySplitSegments,
		})
		if aiErr != nil {
			writeJSON(w, map[string]any{"ok": false, "error": aiErr.Error()})
			return
		}
		writeJSON(w, map[string]any{
			"ok":                true,
			"vision_used":       aiRes.VisionUsed,
			"vision_downgraded": aiRes.VisionDowngraded,
			"image_category":    aiRes.ImageCategory,
			"vision_summary":    aiRes.VisionSummary,
			"image_count":       len(atts),
			"used_channel":      aiRes.UsedChannel,
			"used_model":        aiRes.UsedModel,
			"latency_ms":        aiRes.LatencyMs,
			"fallback_note":     aiRes.FallbackNote,
			"should_reply":      aiRes.ShouldReply,
			"needs_human":       aiRes.NeedsHuman,
			"matched_sections":  aiRes.MatchedSections,
			"intent_summary":    aiRes.IntentSummary,
			"segments":          aiRes.Segments,
			"reason":            aiRes.Reason,
			"image_info":        formatCapturedImagesDiag(atts),
		})
	})

	mux.HandleFunc("/api/ai/followup/scan", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		fuSnap, err := bot.AutoReply.ScanFollowUpCandidates(r.Context(), c)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "followup": fuSnap, "ai_reply": bot.AutoReply.Snapshot()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "followup": fuSnap, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/followup/generate", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ChatIDs []string `json:"chat_ids"`
			Hook    string   `json:"hook"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 128*1024)).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		drafts, snap, err := bot.AutoReply.GenerateFollowUpDrafts(r.Context(), c, req.ChatIDs, req.Hook)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "drafts": drafts, "ai_reply": snap})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "count": len(drafts), "drafts": drafts, "ai_reply": snap})
	})

	mux.HandleFunc("/api/ai/followup/dnd", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ChatID      string `json:"chat_id"`
			ContactName string `json:"contact_name"`
			DND         bool   `json:"dnd"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if strings.TrimSpace(req.ChatID) == "" {
			writeJSON(w, map[string]any{"ok": false, "error": "缺少 chat_id"})
			return
		}
		fuSnap := bot.AutoReply.SetFollowUpDND(req.ChatID, req.ContactName, req.DND)
		writeJSON(w, map[string]any{"ok": true, "followup": fuSnap, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/followup/reset", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ChatID string `json:"chat_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if strings.TrimSpace(req.ChatID) == "" {
			writeJSON(w, map[string]any{"ok": false, "error": "缺少 chat_id"})
			return
		}
		fuSnap := bot.AutoReply.ResetFollowUpContact(req.ChatID)
		writeJSON(w, map[string]any{"ok": true, "followup": fuSnap, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/notes/export", func(w http.ResponseWriter, r *http.Request) {
		md, count := ExportAllContactNotesMarkdown(appDir)
		writeJSON(w, map[string]any{"ok": true, "markdown": md, "count": count})
	})

	mux.HandleFunc("/api/ai/draft/fetch", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			DraftID string `json:"draft_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		item, err := bot.AutoReply.FetchUnreadDraft(r.Context(), c, req.DraftID)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "ai_reply": bot.AutoReply.Snapshot()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "draft": item, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/draft/focus", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			DraftID string `json:"draft_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		name, err := bot.AutoReply.FocusDraftChat(r.Context(), c, req.DraftID)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "contact_name": name})
	})

	mux.HandleFunc("/api/ai/draft/send", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			DraftID    string `json:"draft_id"`
			EditedText string `json:"edited_text"`
			OptionID   string `json:"option_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		item, err := bot.AutoReply.ConfirmSendDraftWithOption(r.Context(), c, req.DraftID, req.EditedText, req.OptionID)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "draft": item, "ai_reply": bot.AutoReply.Snapshot()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "draft": item, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/draft/regenerate", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			DraftID string `json:"draft_id"`
			Hint    string `json:"hint"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		item, err := bot.AutoReply.RegenerateDraft(r.Context(), c, req.DraftID, req.Hint)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "ai_reply": bot.AutoReply.Snapshot()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "draft": item, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/draft/dismiss", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			DraftID string `json:"draft_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := bot.AutoReply.DismissDraft(req.DraftID); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/draft/clear-done", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		bot.AutoReply.ClearCompletedDrafts()
		writeJSON(w, map[string]any{"ok": true, "ai_reply": bot.AutoReply.Snapshot()})
	})

	// ---- Hourly Manual-Reply Learning, Independent Memory Sync Daemon & Private Vault Auto-Uploader (v1.5.0 / v1.8.0 / v2.0.0) ----
	memSyncCtx, memSyncCancel := context.WithCancel(context.Background())
	go func() {
		<-quitCh
		memSyncCancel()
	}()
	getCfgSnapshot := func() Config {
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		return c
	}
	bot.AutoReply.Learning.SetKnowledgeApplier(func(qas []QuickQAItem, briefings []DailyBriefingItem) Config {
		cfgMu.Lock()
		if len(qas) > 0 {
			cfg.AIReplyQuickQAs = MergeQuickQAs(cfg.AIReplyQuickQAs, qas, 50)
		}
		if len(briefings) > 0 {
			cfg.AIReplyDailyBriefings = MergeDailyBriefings(cfg.AIReplyDailyBriefings, briefings, 30)
		}
		cfg.Normalize()
		_ = SaveConfig(cfgPath, cfg)
		c := cfg
		cfgMu.Unlock()
		bot.broadcast("config_updated", c)
		return c
	})
	bot.AutoReply.Learning.SetConfigSyncApplier(func(mergedCfg Config) {
		cfgMu.Lock()
		cfg.AIReplyQuickQAs = MergeQuickQAs(mergedCfg.AIReplyQuickQAs, cfg.AIReplyQuickQAs, 50)
		cfg.AIReplyDailyBriefings = MergeDailyBriefings(mergedCfg.AIReplyDailyBriefings, cfg.AIReplyDailyBriefings, 30)
		if strings.TrimSpace(mergedCfg.AIReplyHardRedlines) != "" {
			cfg.AIReplyHardRedlines = MergeHardRedlinesText(mergedCfg.AIReplyHardRedlines, cfg.AIReplyHardRedlines)
		}
		cfg.Normalize()
		_ = SaveConfig(cfgPath, cfg)
		c := cfg
		cfgMu.Unlock()
		bot.broadcast("config_updated", c)
	})
	bot.AutoReply.Learning.StartScheduler(quitCh, getCfgSnapshot)
	bot.AutoReply.StartMemorySyncDaemon(memSyncCtx, getCfgSnapshot)
	if bot.AutoReply.Vault != nil {
		bot.AutoReply.Vault.StartAutoUploader(quitCh, getCfgSnapshot, bot.AutoReply.Playbook)
	}

	mux.HandleFunc("/api/ai/learning/digest-now", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		prop, err := bot.AutoReply.Learning.DigestPendingSamplesNow(r.Context(), c)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "ai_reply": bot.AutoReply.Snapshot()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "proposal": prop, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/learning/approve", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ProposalID     string `json:"proposal_id"`
			EditedMarkdown string `json:"edited_markdown"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, maxMemorySyncBytes)).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		prop, meta, err := bot.AutoReply.Learning.ApproveProposal(r.Context(), c, req.ProposalID, req.EditedMarkdown)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "proposal": prop, "meta": meta, "ai_reply": bot.AutoReply.Snapshot()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "proposal": prop, "meta": meta, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/learning/approve-all", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		approved, skipped, err := bot.AutoReply.Learning.ApproveAllPending(r.Context(), c)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "approved": approved, "skipped_conflicted": skipped, "ai_reply": bot.AutoReply.Snapshot()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "approved": approved, "skipped_conflicted": skipped, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/learning/revert", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ProposalID string `json:"proposal_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		prop, meta, err := bot.AutoReply.Learning.RevertProposal(r.Context(), c, req.ProposalID)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "ai_reply": bot.AutoReply.Snapshot()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "proposal": prop, "meta": meta, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/learning/compact-preview", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		prev, err := bot.AutoReply.Learning.PreviewCompaction(r.Context(), c)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "preview": prev})
	})

	mux.HandleFunc("/api/ai/learning/compact-apply", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Markdown string `json:"markdown"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, maxMemorySyncBytes)).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		meta, err := bot.AutoReply.Learning.ApplyCompaction(r.Context(), c, req.Markdown)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "meta": meta, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/learning/scan-silent", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Days int `json:"days"`
		}
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&req)
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		cands, err := bot.AutoReply.ScanSilentReadCandidates(r.Context(), c, req.Days)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "candidates": cands})
	})

	mux.HandleFunc("/api/ai/learning/harvest-silent", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ChatIDs       []string `json:"chat_ids"`
			TriggerDigest bool     `json:"trigger_digest"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		cnt, snap, err := bot.AutoReply.HarvestSilentReadChats(r.Context(), c, req.ChatIDs, req.TriggerDigest)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "ai_reply": snap})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "harvested": cnt, "ai_reply": snap})
	})

	mux.HandleFunc("/api/ai/learning/retry-upload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ProposalID string `json:"proposal_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		prop, err := bot.AutoReply.Learning.RetryUploadProposal(r.Context(), c, req.ProposalID)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "proposal": prop, "ai_reply": bot.AutoReply.Snapshot()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "proposal": prop, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/learning/reject", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ProposalID string `json:"proposal_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := bot.AutoReply.Learning.RejectProposal(req.ProposalID); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/learning/clear", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		bot.AutoReply.Learning.ClearFinishedProposals()
		writeJSON(w, map[string]any{"ok": true, "ai_reply": bot.AutoReply.Snapshot()})
	})

	// ---- v2.0.0 Learned Memory Bidirectional Sync, Full Export & Apps Script Test ----
	mux.HandleFunc("/api/ai/memory/learned", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			content := LoadLearnedMemory(appDir)
			writeJSON(w, map[string]any{"ok": true, "content": content, "chars": len([]rune(content))})
		case http.MethodPost:
			var req struct {
				Content string `json:"content"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, maxMemorySyncBytes+64*1024)).Decode(&req); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			meta, err := SaveLearnedMemoryRaw(appDir, req.Content)
			if err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			bot.broadcast("ai_memory_update", meta)
			writeJSON(w, map[string]any{"ok": true, "meta": meta, "chars": len([]rune(strings.TrimSpace(req.Content)))})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	// ---- v2.2.0 Unified Server-First Knowledge Sync & Master Knowledge Document ----
	mux.HandleFunc("/api/ai/knowledge/sync", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req KnowledgeSyncPayload
		if err := json.NewDecoder(io.LimitReader(r.Body, 8*1024*1024)).Decode(&req); err != nil {
			writeJSON(w, KnowledgeSyncResponse{OK: false, Error: "解析知识同步请求失败: " + err.Error()})
			return
		}

		// 1. Losslessly merge structured config knowledge (server authoritative first!)
		cfgMu.Lock()
		changedCfg := false
		if len(req.QuickQAs) > 0 {
			before := len(cfg.AIReplyQuickQAs)
			cfg.AIReplyQuickQAs = MergeQuickQAs(cfg.AIReplyQuickQAs, req.QuickQAs, 50)
			if len(cfg.AIReplyQuickQAs) != before {
				changedCfg = true
			}
		}
		if len(req.DailyBriefings) > 0 {
			before := len(cfg.AIReplyDailyBriefings)
			cfg.AIReplyDailyBriefings = MergeDailyBriefings(cfg.AIReplyDailyBriefings, req.DailyBriefings, 30)
			if len(cfg.AIReplyDailyBriefings) != before {
				changedCfg = true
			}
		}
		if strings.TrimSpace(req.HardRedlines) != "" {
			mergedRL := MergeHardRedlinesText(cfg.AIReplyHardRedlines, req.HardRedlines)
			if mergedRL != strings.TrimSpace(cfg.AIReplyHardRedlines) {
				cfg.AIReplyHardRedlines = mergedRL
				changedCfg = true
			}
		}
		cfg.Normalize()
		if changedCfg {
			_ = SaveConfig(cfgPath, cfg)
		}
		c := cfg
		cfgMu.Unlock()
		if changedCfg {
			bot.broadcast("config_updated", c)
		}

		// 2. Losslessly merge learned_memory.md
		existingLearned := strings.TrimSpace(LoadLearnedMemory(appDir))
		mergedLearned := MergeLearnedMemoryMarkdown(existingLearned, req.LearnedMemory)
		if mergedLearned != "" && mergedLearned != existingLearned {
			if meta, serr := SaveLearnedMemoryRaw(appDir, mergedLearned); serr == nil {
				bot.broadcast("ai_memory_update", meta)
			}
		}

		// 3. Merge PlaybookBank respecting purged_at & tombstones
		var pbOut *PlaybookBank
		var pbSnap *PlaybookBankSnapshot
		if bot.AutoReply.Playbook != nil {
			if req.PlaybookBank != nil {
				if rawIn, merr := json.Marshal(req.PlaybookBank); merr == nil && len(rawIn) > 0 {
					if bot.AutoReply.Playbook.MergeFromRemoteJSON(rawIn) {
						bot.broadcast("ai_playbook", bot.AutoReply.Playbook.Snapshot(c))
					}
				}
			}
			s := bot.AutoReply.Playbook.Snapshot(c)
			pbSnap = &s
			if rawCur, merr := bot.AutoReply.Playbook.MarshalJSON(); merr == nil && len(rawCur) > 0 {
				var bank PlaybookBank
				if json.Unmarshal(rawCur, &bank) == nil {
					pbOut = &bank
				}
			}
		}

		// 4. Regenerate categorized knowledge docs + ALL_KNOWLEDGE_DOC.md and trigger cloud Vault SSH mirror push
		masterDoc := BuildMasterKnowledgeDoc(appDir, c, pbSnap)
		if bot.AutoReply.Vault != nil {
			if mergedLearned != "" {
				_ = bot.AutoReply.Vault.WriteLocalAndQueue("knowledge/learned_memory.md", []byte(mergedLearned+"\n"), "sync: merge learned_memory.md")
			}
			if len(c.AIReplyQuickQAs) > 0 {
				_ = bot.AutoReply.Vault.WriteLocalAndQueue("knowledge/knowledge_qa.md", []byte(renderKnowledgeQAMarkdown(c.AIReplyQuickQAs)), "sync: update knowledge_qa.md")
			}
			if pbSnap != nil && len(pbSnap.Scenes) > 0 {
				_ = bot.AutoReply.Vault.WriteLocalAndQueue("knowledge/scene_playbooks.md", []byte(renderScenePlaybooksMarkdown(*pbSnap)), "sync: update scene_playbooks.md")
			}
			if strings.TrimSpace(masterDoc) != "" {
				_ = bot.AutoReply.Vault.WriteLocalAndQueue("knowledge/ALL_KNOWLEDGE_DOC.md", []byte(masterDoc), "sync: update ALL_KNOWLEDGE_DOC.md")
			}
			if bot.AutoReply.Playbook != nil {
				if rawCur, merr := bot.AutoReply.Playbook.MarshalJSON(); merr == nil && len(rawCur) > 0 {
					_ = bot.AutoReply.Vault.WriteLocalAndQueue(playbookScenesRelPath, rawCur, "sync: merge playbook_bank/scenes.json")
				}
			}
			mode := bot.AutoReply.Vault.ResolveTransportMode(c)
			if c.AIReplyVaultAutoUpload && (mode == "git_ssh" || mode == "github_pat") {
				select {
				case bot.AutoReply.Vault.flushNotify <- struct{}{}:
				default:
				}
			}
			bot.broadcast("ai_vault", bot.AutoReply.Vault.Snapshot(c))
		}

		_, memMeta := LoadMemoryArchive(appDir)
		writeJSON(w, KnowledgeSyncResponse{
			OK:             true,
			MemoryChars:    memMeta.CharCount,
			LearnedMemory:  mergedLearned,
			QuickQAs:       c.AIReplyQuickQAs,
			DailyBriefings: c.AIReplyDailyBriefings,
			HardRedlines:   c.AIReplyHardRedlines,
			PlaybookBank:   pbOut,
			MasterDoc:      masterDoc,
		})
	})

	mux.HandleFunc("/api/ai/knowledge/master-doc", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		var pbSnap *PlaybookBankSnapshot
		if bot.AutoReply.Playbook != nil {
			s := bot.AutoReply.Playbook.Snapshot(c)
			pbSnap = &s
		}
		doc := BuildMasterKnowledgeDoc(appDir, c, pbSnap)
		if r.URL.Query().Get("download") == "1" {
			fname := fmt.Sprintf("autochat_all_knowledge_%s.md", time.Now().Format("20060102"))
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fname))
			_, _ = io.WriteString(w, doc)
			return
		}
		writeJSON(w, map[string]any{
			"ok":      true,
			"content": doc,
			"chars":   len([]rune(doc)),
		})
	})

	mux.HandleFunc("/api/ai/memory/export-merged", func(w http.ResponseWriter, r *http.Request) {
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		md := ExportFullMergedMemoryMarkdown(appDir, c)
		fname := fmt.Sprintf("autochat_memory_merged_%s.md", time.Now().Format("20060102"))
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fname))
		_, _ = io.WriteString(w, md)
	})

	mux.HandleFunc("/api/ai/memory/test-upload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			UploadURL string `json:"upload_url"`
		}
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&req)
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		u := strings.TrimSpace(req.UploadURL)
		if u == "" {
			u = EffectiveMemoryUploadURL(c)
		}
		if u == "" {
			writeJSON(w, map[string]any{"ok": false, "error": "请先填写 Google Apps Script 双向回写地址"})
			return
		}
		if err := UploadApprovedMemoryToRemote(r.Context(), u, "连通性测试（可忽略）", "- AutoChat v2.0.0 双向回写连通测试成功 ("+time.Now().Format("2006-01-02 15:04:05")+")"); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "message": "Google 文档双向回写连通测试成功！"})
	})

	// ---- v2.0.0 / v2.0.1 Private Knowledge Vault (Zero-Token Cloud Relay + SSH Deploy Key + Optional PAT) ----
	mux.HandleFunc("/api/ai/vault/status", func(w http.ResponseWriter, r *http.Request) {
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		writeJSON(w, map[string]any{
			"ok":       true,
			"vault":    bot.AutoReply.Vault.Snapshot(c),
			"playbook": bot.AutoReply.Playbook.Snapshot(c),
		})
	})

	mux.HandleFunc("/api/ai/vault/manifest", func(w http.ResponseWriter, r *http.Request) {
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		files := bot.AutoReply.Vault.BuildLocalVaultManifest()
		writeJSON(w, VaultManifestResponse{
			Ok:    true,
			Files: files,
			Vault: bot.AutoReply.Vault.Snapshot(c),
		})
	})

	mux.HandleFunc("/api/ai/vault/relay-push", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Files []VaultRelayFile `json:"files"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, vaultMaxRelayBatch+2*1024*1024)).Decode(&req); err != nil {
			writeJSON(w, VaultRelayPushResponse{Ok: false, Error: err.Error()})
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		accepted, vSnap, pbSnap, err := bot.AutoReply.Vault.ReceiveRelayPush(r.Context(), c, bot.AutoReply.Playbook, req.Files)
		if err != nil {
			writeJSON(w, VaultRelayPushResponse{Ok: false, Accepted: accepted, Vault: vSnap, Playbook: pbSnap, Error: err.Error()})
			return
		}
		writeJSON(w, VaultRelayPushResponse{Ok: true, Accepted: accepted, Vault: vSnap, Playbook: pbSnap})
	})

	mux.HandleFunc("/api/ai/vault/relay-pull", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Hashes map[string]string `json:"hashes"`
		}
		if r.Body != nil {
			_ = json.NewDecoder(io.LimitReader(r.Body, 2*1024*1024)).Decode(&req)
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		files := bot.AutoReply.Vault.BuildRelayPullFiles(req.Hashes)
		writeJSON(w, VaultRelayPullResponse{
			Ok:    true,
			Files: files,
			Vault: bot.AutoReply.Vault.Snapshot(c),
		})
	})

	mux.HandleFunc("/api/ai/vault/test", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Repo          string `json:"repo"`
			Branch        string `json:"branch"`
			Token         string `json:"token"`
			SyncServerURL string `json:"sync_server_url"`
			SyncToken     string `json:"sync_token"`
		}
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&req)
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		if strings.TrimSpace(req.Repo) != "" {
			c.AIReplyVaultRepo = req.Repo
		}
		if strings.TrimSpace(req.Branch) != "" {
			c.AIReplyVaultBranch = req.Branch
		}
		if strings.TrimSpace(req.Token) != "" {
			c.AIReplyVaultToken = req.Token
		}
		if strings.TrimSpace(req.SyncServerURL) != "" {
			c.SyncServerURL = req.SyncServerURL
		}
		if strings.TrimSpace(req.SyncToken) != "" {
			c.SyncToken = req.SyncToken
		}
		c.Normalize()

		mode := bot.AutoReply.Vault.ResolveTransportMode(c)
		switch mode {
		case "git_ssh":
			okPriv, fullName, err := bot.AutoReply.Vault.VerifyNotPublicRepoAnonymous(r.Context(), c, true)
			if err != nil {
				writeJSON(w, map[string]any{"ok": false, "mode": mode, "private": okPriv, "error": err.Error(), "vault": bot.AutoReply.Vault.Snapshot(c)})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "mode": mode, "private": true, "repo": fullName, "message": "已绑定单库免密 SSH 密钥（永不过期），私有库安全校验通过！", "vault": bot.AutoReply.Vault.Snapshot(c)})
		case "cloud_relay":
			mResp, err := bot.AutoReply.Vault.fetchCloudRelayManifest(r.Context(), c)
			if err != nil {
				writeJSON(w, map[string]any{"ok": false, "mode": mode, "error": err.Error(), "vault": bot.AutoReply.Vault.Snapshot(c)})
				return
			}
			msg := fmt.Sprintf("云端免口令私有仓库连通正常（云端已存档 %d 私聊 / %d 消息）！", mResp.Vault.ArchivedPrivateChats, mResp.Vault.ArchivedMessages)
			if mResp.Vault.VerifiedPrivate || mResp.Vault.RemoteGitHubMirror {
				msg += " 云端已打通 GitHub 私有库自动镜像同步！"
			}
			writeJSON(w, map[string]any{"ok": true, "mode": mode, "private": true, "repo": firstNonEmpty(mResp.Vault.Repo, mResp.Vault.RemoteGitHubRepo), "message": msg, "vault": bot.AutoReply.Vault.Snapshot(c)})
		case "github_pat":
			okPriv, fullName, err := bot.AutoReply.Vault.VerifyPrivateRepo(r.Context(), c, true)
			if err != nil {
				writeJSON(w, map[string]any{"ok": false, "mode": mode, "private": okPriv, "error": err.Error(), "vault": bot.AutoReply.Vault.Snapshot(c)})
				return
			}
			writeJSON(w, map[string]any{"ok": true, "mode": mode, "private": okPriv, "repo": fullName, "message": "私有 GitHub 仓库（private: true）直连校验通过！", "vault": bot.AutoReply.Vault.Snapshot(c)})
		default:
			writeJSON(w, map[string]any{"ok": false, "mode": mode, "error": "尚未连接云端服务器（请在「日志设置 → 数据同步」填入你的云端地址即可免口令全自动上传；无云服务器也可展开高级设置填写 GitHub Token）", "vault": bot.AutoReply.Vault.Snapshot(c)})
		}
	})

	mux.HandleFunc("/api/ai/vault/sync", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		pushed, pulled, err := bot.AutoReply.Vault.SyncAllWithGitHub(r.Context(), c, bot.AutoReply.Playbook)
		snap := bot.AutoReply.Snapshot()
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error(), "pushed": pushed, "pulled": pulled, "ai_reply": snap})
			return
		}
		writeJSON(w, map[string]any{"ok": true, "pushed": pushed, "pulled": pulled, "ai_reply": snap})
	})

	mux.HandleFunc("/api/ai/vault/search", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Query string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		q := strings.TrimSpace(req.Query)
		sc, score, kws := bot.AutoReply.Playbook.MatchScene(q)
		rawHits := bot.AutoReply.Vault.SearchRawChatQA(q, 4)
		memText, _ := LoadCombinedMemoryArchiveAll(appDir, c.AIReplyQuickQAs, c.AIReplyDailyBriefings)
		docChunks := RetrieveRelevantMemoryChunks(memText, "", []ChatMessageContext{{Role: "customer", Text: q}}, 4)
		docLabels := RetrievedChunkLabels(docChunks)

		tier := "no_answer_human"
		canAuto := false
		audit := "仓库与文档库均未命中，将进入第3阶标黄留空请人工回复"
		if sc != nil {
			minS := effectiveSceneMinSamples(*sc, c)
			if sc.TotalSelections >= minS && score >= c.AIReplyProbAutoMinScore && sc.AutoEnabled && hasEligibleGraduatedOption(*sc, c) {
				tier = "vault_graduated"
				canAuto = true
				audit = fmt.Sprintf("第1阶命中已毕业场景「%s」（%d/%d 次 · 匹配 %.0f%%），将按人工概率自动发送", sc.Title, sc.TotalSelections, minS, score*100)
			} else {
				tier = "vault_review"
				audit = fmt.Sprintf("第1阶命中未毕业场景「%s」（%d/%d 次 · 匹配 %.0f%%），将出多选项给人工点选", sc.Title, sc.TotalSelections, minS, score*100)
			}
		} else if len(rawHits) > 0 {
			tier = "vault_review"
			audit = fmt.Sprintf("第1阶命中 %d 条历史实聊记录，将出选项给人工审核", len(rawHits))
		} else if len(docLabels) > 0 {
			tier = "doc_grounded"
			audit = fmt.Sprintf("第1阶仓库未命中 → 第2阶命中文档库（%s），将出参考草稿给人工核对（绝不自动发）", strings.Join(docLabels, " / "))
		}
		writeJSON(w, map[string]any{
			"ok":               true,
			"tier":             tier,
			"can_auto":         canAuto,
			"audit":            audit,
			"scene":            sc,
			"scene_score":      score,
			"matched_keywords": kws,
			"raw_hits":         rawHits,
			"doc_labels":       docLabels,
		})
	})

	mux.HandleFunc("/api/ai/playbook/scenes", func(w http.ResponseWriter, r *http.Request) {
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		writeJSON(w, map[string]any{"ok": true, "playbook": bot.AutoReply.Playbook.Snapshot(c)})
	})

	mux.HandleFunc("/api/ai/playbook/scenes/toggle-auto", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			SceneID     string `json:"scene_id"`
			AutoEnabled bool   `json:"auto_enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		sc, err := bot.AutoReply.Playbook.ToggleSceneAuto(req.SceneID, req.AutoEnabled)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		bot.AutoReply.broadcastUpdate()
		writeJSON(w, map[string]any{"ok": true, "scene": sc, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/playbook/scenes/toggle-option", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			SceneID  string `json:"scene_id"`
			OptionID string `json:"option_id"`
			Disabled bool   `json:"disabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		sc, err := bot.AutoReply.Playbook.ToggleOptionDisabled(req.SceneID, req.OptionID, req.Disabled)
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		bot.AutoReply.broadcastUpdate()
		writeJSON(w, map[string]any{"ok": true, "scene": sc, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/playbook/scenes/delete", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			SceneID string `json:"scene_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := bot.AutoReply.Playbook.DeleteScene(req.SceneID); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		bot.AutoReply.broadcastUpdate()
		writeJSON(w, map[string]any{"ok": true, "ai_reply": bot.AutoReply.Snapshot()})
	})

	mux.HandleFunc("/api/ai/playbook/scenes/sync", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024))
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			bot.AutoReply.Playbook.MergeFromRemoteJSON(raw)
		}
		mergedRaw, _ := bot.AutoReply.Playbook.MarshalJSON()
		var bank PlaybookBank
		_ = json.Unmarshal(mergedRaw, &bank)
		bot.AutoReply.broadcastUpdate()
		writeJSON(w, map[string]any{"ok": true, "bank": bank})
	})

	mux.HandleFunc("/api/ai/playbook/cleanup", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		res := bot.AutoReply.Playbook.PurgeNoisyScenes()
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		bot.Log("ok", "🧹 话术库一键净化完成：清理 %d 个脏场景、%d 条脏选项，迁移 %d 次旧静默计数，保留 %d 个高质场景（已排队同步私有库）",
			res.RemovedScenes, res.RemovedOptions, res.MigratedSilentPicks, res.RemainingScenes)
		bot.broadcast("ai_playbook", bot.AutoReply.Playbook.Snapshot(c))
		bot.broadcast("ai_vault", bot.AutoReply.Vault.Snapshot(c))
		bot.AutoReply.broadcastUpdate()
		writeJSON(w, map[string]any{
			"ok":       true,
			"cleanup":  res,
			"playbook": bot.AutoReply.Playbook.Snapshot(c),
			"ai_reply": bot.AutoReply.Snapshot(),
		})
	})

	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		lifecycle.MarkHTTPActivity(time.Now().UnixMilli())
		w.WriteHeader(http.StatusNoContent)
	})

	// Fired via navigator.sendBeacon on window beforeunload / pagehide when user clicks X.
	// Disabled in --server daemon mode so closing a browser tab never stops 24x7 server tasks.
	mux.HandleFunc("/api/closing", func(w http.ResponseWriter, r *http.Request) {
		if !*serverMode {
			lifecycle.MarkClosing(time.Now().UnixMilli())
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
		if *serverMode {
			writeJSON(w, map[string]any{"ok": false, "error": "云端 24×7 守护模式不停止后台进程，请使用退出登录"})
			return
		}
		writeJSON(w, map[string]any{"ok": true})
		go func() {
			time.Sleep(100 * time.Millisecond)
			triggerQuit()
		}()
	})

	mux.HandleFunc("/api/events", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		activeSSE.Add(1)
		lifecycle.MarkStreamConnected(time.Now().UnixMilli())
		defer func() {
			activeSSE.Add(-1)
			lifecycle.MarkStreamDisconnected(time.Now().UnixMilli())
		}()

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		ch := bot.Subscribe()
		defer bot.Unsubscribe(ch)

		// Flush response headers immediately so browser EventSource transitions to OPEN right away.
		_, _ = fmt.Fprint(w, ": connected\n\n")
		flusher.Flush()

		keepalive := time.NewTicker(15 * time.Second)
		defer keepalive.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-quitCh:
				return
			case msg, open := <-ch:
				if !open {
					return
				}
				_, _ = fmt.Fprintf(w, "data: %s\n\n", msg)
				flusher.Flush()
			case <-keepalive.C:
				_, _ = fmt.Fprint(w, ": ping\n\n")
				flusher.Flush()
			}
		}
	})

	var ln net.Listener
	listenAttempts := 1
	if *justUpdated || *serverMode {
		listenAttempts = 30
	}
	for i := 0; i < listenAttempts; i++ {
		ln, err = net.Listen("tcp", *listenAddr)
		if err == nil {
			break
		}
		time.Sleep(120 * time.Millisecond)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "启动界面服务失败: %v\n", err)
		os.Exit(1)
	}
	server := &http.Server{Handler: serverAuth.Wrap(mux)}
	go func() { _ = server.Serve(ln) }()

	uiURL := fmt.Sprintf("http://%s", ln.Addr().String())
	if *serverMode {
		bot.Log("info", "云端 24×7 服务已启动 (v%s · 作者：%s · 数据目录：%s · 鉴权：%v): %s", AppVersion, AppAuthor, appDir, serverAuth.Enabled(), uiURL)
	} else {
		bot.Log("info", "软件已启动 (v%s · 作者：%s): %s", AppVersion, AppAuthor, uiURL)
	}

	var uiMu sync.Mutex
	var uiProfile string
	waitLocalServerReady := func(targetURL string, maxWait time.Duration) {
		deadline := time.Now().Add(maxWait)
		probeClient := &http.Client{
			Timeout:   150 * time.Millisecond,
			Transport: &http.Transport{Proxy: nil},
		}
		pingURL := strings.TrimRight(targetURL, "/") + "/api/ping"
		for time.Now().Before(deadline) {
			resp, rerr := probeClient.Get(pingURL)
			if rerr == nil {
				_ = resp.Body.Close()
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	launchUIWindow := func(browserPath string, isPortableCfT bool) {
		waitLocalServerReady(uiURL, 500*time.Millisecond)
		cmd, prof, _ := LaunchControlPanelWithMode(browserPath, uiURL, appDir, isPortableCfT)
		if prof != "" {
			uiMu.Lock()
			uiProfile = prof
			uiMu.Unlock()
		}
		if cmd != nil {
			go func(c *exec.Cmd) {
				_ = c.Wait()
				lifecycle.MarkUIProcessExited(time.Now().UnixMilli())
			}(cmd)
		}
	}

	// Startup environment check: detect Google Chrome / Portable Chrome / Microsoft Edge.
	// Headless automation (chromedp) uses startupEnv.ActivePath (preferring downloaded portable Chrome),
	// while the visible desktop UI window uses FindUIBrowser (preferring standard system Chrome / Edge
	// so users never see Chrome for Testing's warning bar).
	startupEnv := InspectBrowserEnv(appDir, cfg.BrowserPath)
	if startupEnv.Ready {
		bot.Log("ok", "运行环境检测通过：%s（%s）", startupEnv.ActiveEngine, startupEnv.ActivePath)
		if !*noBootBrowser {
			cfgMu.RLock()
			bootCfg := cfg
			cfgMu.RUnlock()
			go bot.BootEmbeddedBrowser(bootCfg)
		}
		if !*noOpen {
			uiBrowser, isPortableUI := FindUIBrowser(appDir, cfg.BrowserPath)
			if uiBrowser == "" {
				uiBrowser = startupEnv.ActivePath
				isPortableUI = isPortableChromePath(appDir, uiBrowser)
			}
			launchUIWindow(uiBrowser, isPortableUI)
		}
	} else {
		bot.Log("warn", "运行环境检测：未检测到本机安装 Chrome 或 Edge 浏览器，正在自动下载便携版谷歌 Chrome 内核...")
		bot.Viewport.BroadcastError("未检测到本机安装谷歌 Chrome / Edge 浏览器，正在自动下载内置便携版 Chrome 内核，完成后将自动启动...")
		if !*noOpen {
			showInfoNotice(
				"算力IM 自动登录发言助手 · 首次环境自动配置",
				"检测到当前电脑未安装谷歌 Chrome 或 Edge 浏览器。\n\n软件正在后台自动从高速镜像下载【内置便携版谷歌 Chrome 内核】（免安装、无需管理员权限），完成后会自动弹出主界面，请稍候...",
			)
			// Try opening fallback system browser if any exists so the user can watch the live progress bar.
			launchUIWindow("", false)
		}
		if !*noBootBrowser {
			_ = envInstaller.StartInstall(func(chromePath string) {
				cfgMu.RLock()
				c := cfg
				cfgMu.RUnlock()
				bot.broadcast("env_status", InspectBrowserEnv(appDir, c.BrowserPath))
				go func() {
					bot.BootEmbeddedBrowser(c)
					envInstaller.MarkBrowserReady()
					bot.broadcast("env_status", InspectBrowserEnv(appDir, c.BrowserPath))
				}()
				if !*noOpen && !lifecycle.everStreamed.Load() {
					launchUIWindow(chromePath, true)
				}
			}, func(installErr error) {
				if !*noOpen && !lifecycle.everStreamed.Load() {
					showErrorNoticeSync(
						"算力IM 自动登录发言助手 · 运行环境配置失败",
						fmt.Sprintf("自动下载内置便携版谷歌 Chrome 内核失败：%v\n\n请检查网络连接后重新双击本软件重试，或先手动安装 Google Chrome / Microsoft Edge 浏览器。", installErr),
					)
					triggerQuit()
				}
			})
		}
	}

	// Automatic silent startup + 20-minute periodic background update check (zero-rate-limit CDN latest.json)
	go func() {
		var lastLoggedVer string
		runCheck := func() {
			cfgMu.RLock()
			enabled := cfg.AutoCheckUpdate
			uURL := cfg.UpdateURL
			cfgMu.RUnlock()
			if !enabled || strings.TrimSpace(uURL) == "" {
				return
			}
			_, prog := updater.Snapshot()
			if prog.Stage == "downloading" || prog.Stage == "verifying" || prog.Stage == "installing" || prog.Stage == "restarting" {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			info := updater.CheckUpdate(ctx, uURL)
			if info.HasUpdate && info.LatestVersion != "" && info.LatestVersion != lastLoggedVer {
				lastLoggedVer = info.LatestVersion
				bot.Log("ok", "发现新版本 v%s（当前 v%s），可点击顶部更新并自动重启！", info.LatestVersion, AppVersion)
			}
		}
		time.Sleep(1800 * time.Millisecond)
		runCheck()
		ticker := time.NewTicker(20 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			runCheck()
		}
	}()

	// v2.2.0 Server-First Startup Pull: on desktop (never --server), automatically pull the latest
	// master memory, merged learned memory, QuickQAs, DailyBriefings, HardRedlines, and PlaybookBank
	// from the user's cloud server within 3s without overwriting local machine-specific fields.
	if !*serverMode && !*noBootBrowser {
		go func() {
			time.Sleep(3 * time.Second)
			cfgMu.RLock()
			c := cfg
			cfgMu.RUnlock()
			c.Normalize()
			if !c.SyncAutoPullOnStart || strings.TrimSpace(c.SyncServerURL) == "" {
				return
			}
			pullCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			mergedCfg, stats, err := SyncKnowledgeServerFirst(pullCtx, appDir, c, bot.AutoReply.Playbook, true)
			if err != nil {
				bot.Log("info", "ℹ️ 启动优先从服务器拉取暂未连上：%v（离线模式照常运行，网络恢复后自动同步）", err)
				return
			}
			cfgMu.Lock()
			cfg.AIReplyQuickQAs = MergeQuickQAs(mergedCfg.AIReplyQuickQAs, cfg.AIReplyQuickQAs, 50)
			cfg.AIReplyDailyBriefings = MergeDailyBriefings(mergedCfg.AIReplyDailyBriefings, cfg.AIReplyDailyBriefings, 30)
			if strings.TrimSpace(mergedCfg.AIReplyHardRedlines) != "" {
				cfg.AIReplyHardRedlines = MergeHardRedlinesText(mergedCfg.AIReplyHardRedlines, cfg.AIReplyHardRedlines)
			}
			cfg.Normalize()
			_ = SaveConfig(cfgPath, cfg)
			finalCfg := cfg
			cfgMu.Unlock()
			bot.broadcast("config_updated", finalCfg)
			_, memMeta := LoadMemoryArchive(appDir)
			bot.broadcast("ai_memory_update", memMeta)
			if bot.AutoReply.Playbook != nil {
				bot.broadcast("ai_playbook", bot.AutoReply.Playbook.Snapshot(finalCfg))
			}
			bot.Log("ok", "☁️ 启动优先从服务器拉取最新知识完成：主档案 %d 字 · 进化记忆 %d 字 · Q&A %d 条 · 讲话 %d 场 · 红线 %d 条 · 话术场景 %d 个",
				stats.MemoryChars, stats.LearnedChars, stats.QuickQAsTotal, stats.BriefingsTotal, stats.RedlinesTotal, stats.PlaybookScenes)
		}()
	}

	if *autoRun || cfg.AutoStart {
		go func() {
			time.Sleep(1500 * time.Millisecond)
			cfgMu.RLock()
			c := cfg
			cfgMu.RUnlock()
			_ = bot.Start(c)
		}()
	} else if !*serverMode && !*noBootBrowser {
		// Safe Desktop Auto-Monitor (v2.1.0): ONLY on desktop (never --server cloud to prevent login kickout!),
		// ONLY when keywords are configured AND mode is strictly zero-auto-send "draft"!
		go func() {
			time.Sleep(5 * time.Second)
			cfgMu.RLock()
			c := cfg
			cfgMu.RUnlock()
			c.Normalize()
			if !c.AIReplyAutoStartMonitor || c.AIReplyMode != "draft" {
				return
			}
			if len(ParseKeywordList(c.AIReplyKeywords)) == 0 {
				return
			}
			hasLLMKey := strings.TrimSpace(c.AIReplyPrimaryKey) != "" || (c.AIReplyFallbackEnabled && strings.TrimSpace(c.AIReplyFallbackKey) != "")
			if !hasLLMKey {
				return
			}
			if st, _ := bot.Snapshot(); st.State != "idle" || bot.AutoReply.IsRunning() {
				return
			}
			if err := bot.AutoReply.Start(c); err != nil {
				bot.Log("info", "ℹ️ 桌面默认红点监控暂未自动拉起：%v（可稍后手动点击启动）", err)
			} else {
				bot.Log("ok", "🛡️ 已默认自动开启「人工选发学习」红点监控（仅监控指定关键词红点并出选项，0 擅自回复）")
			}
		}()
	}

	// Multi-layer window-close detector: exits cleanly within ~1s of clicking X
	// so no automation continues running in background and the .exe is immediately unlocked,
	// while NEVER quitting during cold-start/update-restart, portable Chrome download, or while any UI stream is connected.
	if !*noOpen {
		go func() {
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-quitCh:
					return
				case <-ticker.C:
					if envInstaller.IsInstalling() {
						continue
					}
					activeStreams := int(activeSSE.Load()) + bot.Viewport.ActiveClients()
					if lifecycle.ShouldQuit(time.Now().UnixMilli(), activeStreams) {
						triggerQuit()
						return
					}
				}
			}
		}()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case <-sigCh:
	case <-quitCh:
	}

	// Hard failsafe: guarantee AutoChat.exe terminates cleanly within 2.5s even if OS I/O stalls
	time.AfterFunc(2500*time.Millisecond, func() {
		os.Exit(0)
	})

	// Close HTTP server first so any fixed listen port is released immediately,
	// then stop all running tasks and kill ONLY our isolated headless Chrome process tree.
	// Deliberately do NOT kill uiCmd's process tree to avoid harming shared Chrome/Edge or a newly restarted window.
	_ = server.Close()
	bot.CloseBrowser()
	uiMu.Lock()
	profToRemove := uiProfile
	uiMu.Unlock()
	if profToRemove != "" {
		_ = os.RemoveAll(profToRemove)
	}
	os.Exit(0)
}

type windowLifecycle struct {
	everStreamed        atomic.Bool
	lastActiveMs        atomic.Int64
	closingAtMs         atomic.Int64
	uiExitedAfterStream atomic.Bool
	uiExitedAtMs        atomic.Int64
}

func newWindowLifecycle(nowMs int64) *windowLifecycle {
	w := &windowLifecycle{}
	w.lastActiveMs.Store(nowMs)
	return w
}

// MarkHTTPActivity records page/API requests and clears any pending closing beacon (e.g., F5 refresh).
// It deliberately does NOT set everStreamed so slow cold-starts before SSE/WS cannot trigger auto-quit.
func (w *windowLifecycle) MarkHTTPActivity(nowMs int64) {
	w.closingAtMs.Store(0)
	w.lastActiveMs.Store(nowMs)
}

// MarkStreamConnected records that a persistent SSE (/api/events) or WebSocket (/ws/browser) stream opened.
func (w *windowLifecycle) MarkStreamConnected(nowMs int64) {
	w.everStreamed.Store(true)
	w.closingAtMs.Store(0)
	w.lastActiveMs.Store(nowMs)
}

// MarkStreamDisconnected records the timestamp when a persistent stream closed.
func (w *windowLifecycle) MarkStreamDisconnected(nowMs int64) {
	w.lastActiveMs.Store(nowMs)
}

// MarkClosing records the /api/closing beacon sent on beforeunload/pagehide.
func (w *windowLifecycle) MarkClosing(nowMs int64) {
	w.closingAtMs.CompareAndSwap(0, nowMs)
}

// MarkUIProcessExited records uiCmd.Wait() returning, ignoring early launcher stub handoffs
// that exit before any UI stream has connected.
func (w *windowLifecycle) MarkUIProcessExited(nowMs int64) {
	if w.everStreamed.Load() {
		w.uiExitedAfterStream.Store(true)
		w.uiExitedAtMs.Store(nowMs)
	}
}

// ShouldQuit evaluates the 3-layer window-close detector.
// Invariant: NEVER quit while any SSE or WebSocket client is connected (activeStreams > 0).
func (w *windowLifecycle) ShouldQuit(nowMs int64, activeStreams int) bool {
	if activeStreams > 0 {
		w.lastActiveMs.Store(nowMs)
		return false
	}

	lastAct := w.lastActiveMs.Load()

	// Layer 1: beforeunload/pagehide beacon received and no quick F5 refresh reconnected
	if cAt := w.closingAtMs.Load(); cAt > 0 && nowMs-cAt >= 1000 && nowMs-lastAct >= 800 {
		return true
	}

	// Layer 2: Dedicated --app window process exited after a stream had connected, and all streams are gone
	if w.uiExitedAfterStream.Load() {
		eAt := w.uiExitedAtMs.Load()
		if nowMs-eAt >= 600 && nowMs-lastAct >= 800 {
			return true
		}
	}

	// Layer 3: All SSE & WebSocket connections dropped for >= 2.5s (e.g., window force-killed)
	if w.everStreamed.Load() && nowMs-lastAct >= 2500 {
		return true
	}

	return false
}

func runCLI(bot *Bot, cfg Config) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	if err := bot.Start(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
		os.Exit(1)
	}

	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-sigCh:
			bot.CloseBrowser()
			os.Exit(130)
		case <-ticker.C:
			st, _ := bot.Snapshot()
			switch st.State {
			case "done":
				bot.CloseBrowser()
				os.Exit(0)
			case "error":
				bot.CloseBrowser()
				os.Exit(1)
			case "idle":
				bot.CloseBrowser()
				os.Exit(0)
			}
		}
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}
