package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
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

	if *justUpdated {
		bot.Log("ok", "软件已成功在线更新并自动重启至 v%s！", AppVersion)
	}

	if *cliMode {
		runCLI(bot, cfg)
		return
	}

	var cfgMu sync.RWMutex
	var activeSSE atomic.Int32
	var sawClient atomic.Bool
	var lastActiveMs atomic.Int64
	var closingAtMs atomic.Int64
	var uiExited atomic.Bool
	var uiExitedAtMs atomic.Int64
	lastActiveMs.Store(time.Now().UnixMilli())

	markAlive := func() {
		sawClient.Store(true)
		closingAtMs.Store(0)
		lastActiveMs.Store(time.Now().UnixMilli())
	}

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
		markAlive()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(indexHTML)
	})

	mux.HandleFunc("/avatar.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write(avatarPNG)
	})

	mux.HandleFunc("/ws/browser", func(w http.ResponseWriter, r *http.Request) {
		markAlive()
		bot.Viewport.ServeWS(w, r)
		lastActiveMs.Store(time.Now().UnixMilli())
	})

	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		markAlive()
		cfgMu.RLock()
		c := cfg
		cfgMu.RUnlock()
		st, logs := bot.Snapshot()
		updInfo, updProg := updater.Snapshot()
		writeJSON(w, map[string]any{
			"version":         AppVersion,
			"author":          AppAuthor,
			"just_updated":    *justUpdated,
			"config":          c,
			"status":          st,
			"logs":            logs,
			"update_info":     updInfo,
			"update_progress": updProg,
		})
	})

	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var newCfg Config
		if err := json.NewDecoder(r.Body).Decode(&newCfg); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		newCfg.Normalize()
		if err := SaveConfig(cfgPath, newCfg); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		cfgMu.Lock()
		cfg = newCfg
		cfgMu.Unlock()
		bot.Log("info", "配置已保存到本地 config.json")
		writeJSON(w, map[string]any{"ok": true, "config": newCfg})
	})

	mux.HandleFunc("/api/start", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var newCfg Config
		if err := json.NewDecoder(r.Body).Decode(&newCfg); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		newCfg.Normalize()
		_ = SaveConfig(cfgPath, newCfg)
		cfgMu.Lock()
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
		markAlive()
		w.WriteHeader(http.StatusNoContent)
	})

	// Fired via navigator.sendBeacon on window beforeunload / pagehide when user clicks X.
	// A quick F5 refresh will immediately clear closingAtMs on GET /, while closing X exits cleanly in ~1s.
	mux.HandleFunc("/api/closing", func(w http.ResponseWriter, r *http.Request) {
		closingAtMs.CompareAndSwap(0, time.Now().UnixMilli())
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
		markAlive()
		activeSSE.Add(1)
		defer func() {
			activeSSE.Add(-1)
			lastActiveMs.Store(time.Now().UnixMilli())
		}()

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		ch := bot.Subscribe()
		defer bot.Unsubscribe(ch)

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

	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "启动本地界面服务失败: %v\n", err)
		os.Exit(1)
	}
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(ln) }()

	uiURL := fmt.Sprintf("http://%s", ln.Addr().String())
	bot.Log("info", "软件已启动 (v%s · 作者：%s): %s", AppVersion, AppAuthor, uiURL)

	// Immediately boot the left-side visual Chrome browser on startup!
	if !*noBootBrowser {
		cfgMu.RLock()
		bootCfg := cfg
		cfgMu.RUnlock()
		go bot.BootEmbeddedBrowser(bootCfg)
	}

	var uiCmd *exec.Cmd
	var uiProfile string
	uiLaunchedAt := time.Now()
	if !*noOpen {
		browserPath, _ := FindBrowser(cfg.BrowserPath)
		uiCmd, uiProfile, _ = LaunchControlPanel(browserPath, uiURL, appDir)
		if uiCmd != nil {
			go func(c *exec.Cmd) {
				_ = c.Wait()
				uiExited.Store(true)
				uiExitedAtMs.Store(time.Now().UnixMilli())
			}(uiCmd)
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
	// so no automation continues running in background and the .exe is immediately unlocked.
	if !*noOpen {
		go func() {
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-quitCh:
					return
				case <-ticker.C:
					nowMs := time.Now().UnixMilli()
					noClients := activeSSE.Load() <= 0 && bot.Viewport.ActiveClients() <= 0

					// Layer 1: beforeunload/pagehide beacon received and no quick F5 refresh reconnected
					if cAt := closingAtMs.Load(); cAt > 0 && nowMs-cAt >= 900 && noClients {
						triggerQuit()
						return
					}

					// Layer 2: Dedicated --app window process exited after the UI had been running
					if uiExited.Load() && sawClient.Load() && time.Since(uiLaunchedAt) >= 2*time.Second {
						eAt := uiExitedAtMs.Load()
						if (noClients && nowMs-eAt >= 500) || nowMs-eAt >= 1500 {
							triggerQuit()
							return
						}
					}

					// Layer 3: All SSE & WebSocket connections dropped for >= 2s (e.g., UI window force-closed)
					if sawClient.Load() && noClients && nowMs-lastActiveMs.Load() >= 2000 {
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

	// Stop all running tasks, kill embedded headless Chrome process tree, close server immediately
	bot.CloseBrowser()
	_ = server.Close()
	if uiCmd != nil && uiCmd.Process != nil && !uiExited.Load() {
		killProcessTree(uiCmd.Process.Pid)
	}
	if uiProfile != "" {
		_ = os.RemoveAll(uiProfile)
	}
	os.Exit(0)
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
