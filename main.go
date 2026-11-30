package main

import (
	"context"
	_ "embed"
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

func main() {
	showVersion := flag.Bool("version", false, "Print version and exit")
	cliMode := flag.Bool("cli", false, "Run directly in CLI mode without opening the control panel UI")
	autoRun := flag.Bool("auto", false, "Automatically start batch run on launch")
	justUpdated := flag.Bool("just-updated", false, "Internal flag set after an automatic online update restart")
	noOpen := flag.Bool("no-open", false, "Do not auto-launch browser control panel window (for testing)")
	noBootBrowser := flag.Bool("no-boot-browser", false, "Do not auto-boot embedded Chrome on startup (for update tests)")
	listenAddr := flag.String("listen", "127.0.0.1:0", "HTTP listen address for local control panel")
	cfgFile := flag.String("config", "", "Optional path to config.json")
	overrideMsg := flag.String("msg", "", "Optional single test message (CLI mode)")
	overrideGroup := flag.String("group", "", "Optional target group ID (CLI mode)")
	overrideAccounts := flag.String("accounts", "", "Optional accounts text (CLI mode)")
	flag.Parse()

	if *showVersion {
		fmt.Println(AppVersion)
		return
	}

	CleanupOldBinary()

	appDir := GetAppDir()
	_ = EnsureAvatarsDir(appDir)
	_ = EnsureDiningPhotosDir(appDir)
	cfgPath := ConfigPath(*cfgFile)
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

	bot := NewBot(appDir, !*cliMode)
	updater := NewUpdater(bot)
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
		})
	})

	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		isAuto := r.URL.Query().Get("auto") == "1"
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
		cfg = newCfg
		cfgMu.Unlock()
		if !isRunning {
			bot.SetStartAccountIndexDisplay(newCfg.StartAccountIndex)
		}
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
				}()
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

	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		lifecycle.MarkHTTPActivity(time.Now().UnixMilli())
		w.WriteHeader(http.StatusNoContent)
	})

	// Fired via navigator.sendBeacon on window beforeunload / pagehide when user clicks X.
	// A quick F5 refresh will immediately clear closingAtMs on GET /, while closing X exits cleanly in ~1s.
	mux.HandleFunc("/api/closing", func(w http.ResponseWriter, r *http.Request) {
		lifecycle.MarkClosing(time.Now().UnixMilli())
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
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
	if *justUpdated {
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
		fmt.Fprintf(os.Stderr, "启动本地界面服务失败: %v\n", err)
		os.Exit(1)
	}
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(ln) }()

	uiURL := fmt.Sprintf("http://%s", ln.Addr().String())
	bot.Log("info", "软件已启动 (v%s · 作者：%s): %s", AppVersion, AppAuthor, uiURL)

	var uiMu sync.Mutex
	var uiProfile string
	launchUIWindow := func(browserPath string) {
		cmd, prof, _ := LaunchControlPanel(browserPath, uiURL, appDir)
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
	// If NO Chromium browser exists on the machine, automatically download & extract a portable
	// Google Chrome kernel (zero admin rights) and auto-open the desktop window once ready.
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
			launchUIWindow(startupEnv.ActivePath)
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
			launchUIWindow("")
		}
		if !*noBootBrowser {
			_ = envInstaller.StartInstall(func(chromePath string) {
				cfgMu.RLock()
				c := cfg
				cfgMu.RUnlock()
				bot.broadcast("env_status", InspectBrowserEnv(appDir, c.BrowserPath))
				go bot.BootEmbeddedBrowser(c)
				if !*noOpen && !lifecycle.everStreamed.Load() {
					launchUIWindow(chromePath)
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

	// Automatic silent startup update check
	if cfg.AutoCheckUpdate {
		go func() {
			time.Sleep(1800 * time.Millisecond)
			cfgMu.RLock()
			uURL := cfg.UpdateURL
			cfgMu.RUnlock()
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			info := updater.CheckUpdate(ctx, uURL)
			if info.HasUpdate {
				bot.Log("ok", "发现新版本 v%s（当前 v%s），可点击顶部更新并自动重启！", info.LatestVersion, AppVersion)
			}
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
