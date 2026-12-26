package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

type LogEntry struct {
	Time    string `json:"time"`
	Level   string `json:"level"` // info, ok, warn, error
	Message string `json:"message"`
}

type AccountStatus struct {
	Index   int    `json:"index"`
	Account string `json:"account"`
	Nick    string `json:"nick,omitempty"`
	State   string `json:"state"` // pending, running, done, error
	Detail  string `json:"detail"`
}

// BotStatusMeta holds lightweight scalar status fields broadcast every second during countdowns
// WITHOUT the potentially 1,000+ entry AccountStatuses slice (cuts SSE bandwidth by >99%).
type BotStatusMeta struct {
	State             string `json:"state"`      // idle, running, paused, waiting_verify, stopping, done, error
	StateText         string `json:"state_text"` // human readable Chinese state
	Round             int    `json:"round"`      // current batch loop round (1-indexed)
	CurrentAccount    string `json:"current_account"`
	CurrentNick       string `json:"current_nick"`
	AccountIndex      int    `json:"account_index"`
	AccountTotal      int    `json:"account_total"`
	SuccessCount      int    `json:"success_count"`
	FailCount         int    `json:"fail_count"`
	SentCount         int    `json:"sent_count"`
	ActiveChat        string `json:"active_chat"`
	BrowserOpen       bool   `json:"browser_open"`
	LastError         string `json:"last_error"`
	Paused            bool   `json:"paused"`
	WaitingSwitch     bool   `json:"waiting_switch"`
	WaitRemainSec     int    `json:"wait_remain_sec"`
	WaitTotalSec      int    `json:"wait_total_sec"`
	WaitNextAccount   string `json:"wait_next_account,omitempty"`
	StartAccountIndex int    `json:"start_account_index"`
}

type BotStatus struct {
	State             string          `json:"state"`      // idle, running, paused, waiting_verify, stopping, done, error
	StateText         string          `json:"state_text"` // human readable Chinese state
	Round             int             `json:"round"`      // current batch loop round (1-indexed)
	CurrentAccount    string          `json:"current_account"`
	CurrentNick       string          `json:"current_nick"`
	AccountIndex      int             `json:"account_index"`
	AccountTotal      int             `json:"account_total"`
	SuccessCount      int             `json:"success_count"`
	FailCount         int             `json:"fail_count"`
	SentCount         int             `json:"sent_count"`
	ActiveChat        string          `json:"active_chat"`
	BrowserOpen       bool            `json:"browser_open"`
	LastError         string          `json:"last_error"`
	Paused            bool            `json:"paused"`
	WaitingSwitch     bool            `json:"waiting_switch"`
	WaitRemainSec     int             `json:"wait_remain_sec"`
	WaitTotalSec      int             `json:"wait_total_sec"`
	WaitNextAccount   string          `json:"wait_next_account,omitempty"`
	StartAccountIndex int             `json:"start_account_index"`
	AccountStatuses   []AccountStatus `json:"account_statuses"`
}

func (s BotStatus) Meta() BotStatusMeta {
	return BotStatusMeta{
		State:             s.State,
		StateText:         s.StateText,
		Round:             s.Round,
		CurrentAccount:    s.CurrentAccount,
		CurrentNick:       s.CurrentNick,
		AccountIndex:      s.AccountIndex,
		AccountTotal:      s.AccountTotal,
		SuccessCount:      s.SuccessCount,
		FailCount:         s.FailCount,
		SentCount:         s.SentCount,
		ActiveChat:        s.ActiveChat,
		BrowserOpen:       s.BrowserOpen,
		LastError:         s.LastError,
		Paused:            s.Paused,
		WaitingSwitch:     s.WaitingSwitch,
		WaitRemainSec:     s.WaitRemainSec,
		WaitTotalSec:      s.WaitTotalSec,
		WaitNextAccount:   s.WaitNextAccount,
		StartAccountIndex: s.StartAccountIndex,
	}
}

var errAccountWatchdogTimeout = errors.New("单账号执行超过 3 分钟硬超时看门狗，疑似浏览器卡死")

type Bot struct {
	mu             sync.Mutex
	browserStartMu sync.Mutex
	diningSendMu   sync.Mutex

	appDir            string
	embeddedView      bool // true in GUI split-screen mode (runs headless Chrome streamed into left pane)
	loggedInAccount   string
	avatarCursor      int
	nickCursor        int
	newbieNickCursor  int
	usedAvatarHashes  []string
	diningCursor      int
	usedDiningHashes  []string
	onCursorsUpdate   func(avatarCursor, nickCursor int)
	onStatePersist    func(avatarCursor, nickCursor, newbieNickCursor int, usedAvatarHashes []string)
	onDiningPersist   func(diningCursor int, usedDiningHashes []string)
	onConfigReload    func() Config
	onStartIndexSave  func(nextIdx int)
	randPercent       func() int
	accountRunner     func(runCtx, browserCtx context.Context, cfg Config, acc AccountCred, idx, total int) (int, error)
	browserRecycler   func(cfg Config, reason string) (context.Context, error) // optional test hook
	singleAcctTimeout time.Duration                                            // defaults to 3 * time.Minute

	Viewport  *ViewportBridge
	AutoReply *AutoReplyService

	status BotStatus
	logs   []LogEntry

	allocCtx      context.Context
	allocCancel   context.CancelFunc
	browserCtx    context.Context
	browserDone   context.CancelFunc
	chromeCmd     *exec.Cmd
	botProfileDir string

	runCancel   context.CancelFunc
	runDone     chan struct{}
	paused      bool
	pauseNotify chan struct{}
	skipWaitCh  chan struct{}

	subsMu sync.Mutex
	subs   map[chan string]struct{}
}

func NewBot(appDir string, embeddedView bool) *Bot {
	b := &Bot{
		appDir:       appDir,
		embeddedView: embeddedView,
		status: BotStatus{
			State:             "idle",
			StateText:         "就绪，等待启动",
			StartAccountIndex: 1,
		},
		logs:        make([]LogEntry, 0, 250),
		subs:        make(map[chan string]struct{}),
		pauseNotify: make(chan struct{}),
		skipWaitCh:  make(chan struct{}, 1),
	}
	b.Viewport = NewViewportBridge(b)
	b.AutoReply = NewAutoReplyService(b, appDir)
	return b
}

func (b *Bot) SetCursorsCallback(fn func(avatarCursor, nickCursor int)) {
	b.mu.Lock()
	b.onCursorsUpdate = fn
	b.mu.Unlock()
}

func (b *Bot) SetStatePersistCallback(fn func(avatarCursor, nickCursor, newbieNickCursor int, usedAvatarHashes []string)) {
	b.mu.Lock()
	b.onStatePersist = fn
	b.mu.Unlock()
}

func (b *Bot) SetDiningPersistCallback(fn func(diningCursor int, usedDiningHashes []string)) {
	b.mu.Lock()
	b.onDiningPersist = fn
	b.mu.Unlock()
}

// SetConfigProvider registers a hot-reload callback returning the latest saved Config before each account/wait.
func (b *Bot) SetConfigProvider(fn func() Config) {
	b.mu.Lock()
	b.onConfigReload = fn
	b.mu.Unlock()
}

// SetStartIndexCallback registers a callback persisted whenever the resume checkpoint advances.
func (b *Bot) SetStartIndexCallback(fn func(nextIdx int)) {
	b.mu.Lock()
	b.onStartIndexSave = fn
	b.mu.Unlock()
}

func (b *Bot) ResetAvatarState(cursor int, usedHashes []string) {
	b.mu.Lock()
	b.avatarCursor = cursor
	b.usedAvatarHashes = append([]string(nil), usedHashes...)
	b.mu.Unlock()
}

func (b *Bot) SyncPersistedState(avatarCursor, nickCursor, newbieNickCursor int, usedHashes []string) {
	b.mu.Lock()
	b.avatarCursor = avatarCursor
	b.nickCursor = nickCursor
	b.newbieNickCursor = newbieNickCursor
	b.usedAvatarHashes = append([]string(nil), usedHashes...)
	b.mu.Unlock()
}

func (b *Bot) SyncDiningState(cursor int, usedHashes []string) {
	b.mu.Lock()
	b.diningCursor = cursor
	b.usedDiningHashes = append([]string(nil), usedHashes...)
	b.mu.Unlock()
}

func (b *Bot) ResetDiningState(cursor int, usedHashes []string) {
	b.SyncDiningState(cursor, usedHashes)
}

func (b *Bot) SetStartAccountIndexDisplay(nextIdx int) {
	if nextIdx < 1 {
		nextIdx = 1
	}
	b.setStatus(func(s *BotStatus) {
		s.StartAccountIndex = nextIdx
	})
}

func (b *Bot) shouldChangeAvatar(prob int) (bool, int) {
	if prob <= 0 {
		return false, 100
	}
	if prob >= 100 {
		return true, 0
	}
	b.mu.Lock()
	fn := b.randPercent
	b.mu.Unlock()
	var roll int
	if fn != nil {
		roll = fn()
	} else {
		roll = rand.Intn(100)
	}
	return roll < prob, roll
}

func (b *Bot) Subscribe() chan string {
	ch := make(chan string, 128)
	b.subsMu.Lock()
	b.subs[ch] = struct{}{}
	b.subsMu.Unlock()
	return ch
}

func (b *Bot) Unsubscribe(ch chan string) {
	b.subsMu.Lock()
	delete(b.subs, ch)
	b.subsMu.Unlock()
	close(ch)
}

func (b *Bot) broadcast(eventType string, payload any) {
	raw, err := json.Marshal(map[string]any{
		"type": eventType,
		"data": payload,
	})
	if err != nil {
		return
	}
	msg := string(raw)
	b.subsMu.Lock()
	for ch := range b.subs {
		select {
		case ch <- msg:
		default:
		}
	}
	b.subsMu.Unlock()
}

func (b *Bot) Log(level, format string, args ...any) {
	entry := LogEntry{
		Time:    time.Now().Format("15:04:05"),
		Level:   level,
		Message: fmt.Sprintf(format, args...),
	}
	b.mu.Lock()
	b.logs = append(b.logs, entry)
	if len(b.logs) > 400 {
		b.logs = b.logs[len(b.logs)-400:]
	}
	b.mu.Unlock()

	fmt.Printf("[%s] [%s] %s\n", entry.Time, strings.ToUpper(entry.Level), entry.Message)
	b.broadcast("log", entry)
}

// setStatus mutates scalar status fields and broadcasts ONLY lightweight status_meta (~260B)
// so large 1,000+ account pools never spam the SSE stream or trigger full DOM rebuilds every second.
func (b *Bot) setStatus(fn func(*BotStatus)) {
	b.mu.Lock()
	fn(&b.status)
	meta := b.status.Meta()
	b.mu.Unlock()
	b.broadcast("status_meta", meta)
}

func (b *Bot) broadcastFullStatus() {
	b.mu.Lock()
	snap := b.cloneStatusLocked()
	b.mu.Unlock()
	b.broadcast("status", snap)
}

func (b *Bot) cloneStatusLocked() BotStatus {
	cp := b.status
	if len(b.status.AccountStatuses) > 0 {
		cp.AccountStatuses = make([]AccountStatus, len(b.status.AccountStatuses))
		copy(cp.AccountStatuses, b.status.AccountStatuses)
	}
	return cp
}

func (b *Bot) Snapshot() (BotStatus, []LogEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	logsCopy := make([]LogEntry, len(b.logs))
	copy(logsCopy, b.logs)
	return b.cloneStatusLocked(), logsCopy
}

func (b *Bot) ClearLogs() {
	b.mu.Lock()
	b.logs = b.logs[:0]
	b.mu.Unlock()
	b.broadcast("clear_logs", nil)
}

// BootEmbeddedBrowser starts the visual Chrome engine on startup so the left pane
// immediately displays https://web.wlxlts0.com/home as soon as the user opens the software.
func (b *Bot) BootEmbeddedBrowser(cfg Config) {
	cfg.Normalize()
	b.Viewport.ClearError()
	b.Viewport.SetIdleMode(false)
	browserCtx, _, err := b.ensureBrowser(cfg, false)
	if err != nil {
		b.Log("error", "内置浏览器启动失败: %v", err)
		b.Viewport.BroadcastError(fmt.Sprintf("内置浏览器启动失败：%v", err))
		return
	}
	b.Log("info", "内置可视化 Chrome 已就绪，正在打开 %s ...", cfg.URL)
	ctx, cancel := context.WithTimeout(browserCtx, 30*time.Second)
	err = chromedp.Do(ctx, chromedp.Navigate(cfg.URL))
	cancel()
	if err != nil {
		b.Log("warn", "初始页面加载提示: %v", err)
	} else {
		b.Viewport.SetCurrentURL(cfg.URL)
	}
	b.Viewport.PushSnapshotFrame(browserCtx)
	b.broadcast("browser_ready", map[string]any{"url": cfg.URL})
}

func (b *Bot) RestartEmbeddedBrowser(cfg Config) error {
	b.stopAndWait(4 * time.Second)
	cfg.Normalize()
	b.Viewport.ClearError()
	b.Viewport.SetIdleMode(false)
	browserCtx, _, err := b.ensureBrowser(cfg, true)
	if err != nil {
		b.Viewport.BroadcastError(fmt.Sprintf("重启内置浏览器失败：%v", err))
		return err
	}
	ctx, cancel := context.WithTimeout(browserCtx, 30*time.Second)
	err = chromedp.Do(ctx, chromedp.Navigate(cfg.URL))
	cancel()
	if err != nil {
		b.Viewport.BroadcastError(fmt.Sprintf("内置浏览器已启动，但加载页面失败：%v（可点击重试）", err))
		return err
	}
	b.Viewport.SetCurrentURL(cfg.URL)
	b.Viewport.PushSnapshotFrame(browserCtx)
	b.broadcast("browser_ready", map[string]any{"url": cfg.URL})
	return nil
}

func (b *Bot) Start(cfg Config) error {
	cfg.Normalize()
	if b.AutoReply != nil && b.AutoReply.IsRunning() {
		return errors.New("请先停止「AI 客服」红点监听，再启动批量自动切号任务（避免争抢同一个浏览器）")
	}
	accounts := ParseAccounts(cfg.AccountsText)
	if len(accounts) == 0 {
		return errors.New("请先在「账号与切号」页签粘贴至少一个账号密码（每行格式：账号 密码 或 账号----密码）")
	}
	if cfg.TargetMode == "group_id" && cfg.GroupID == "" {
		return errors.New("请输入要发送的目标群号（例如 1231231），或切换到“收藏夹/会话名”模式")
	}
	if len(cfg.Messages) == 0 {
		return errors.New("请先在「话术与目标」页签填写自定义内置文本")
	}

	b.mu.Lock()
	if b.status.State == "running" || b.status.State == "waiting_verify" || b.status.State == "paused" {
		b.mu.Unlock()
		return errors.New("任务正在运行中")
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	b.runCancel = runCancel
	b.runDone = runDone
	b.paused = false
	close(b.pauseNotify)
	b.pauseNotify = make(chan struct{})
	// Drain any stale skip-wait token before starting a new run
	select {
	case <-b.skipWaitCh:
	default:
	}

	startIdx := cfg.StartAccountIndex - 1
	if startIdx < 0 || startIdx >= len(accounts) {
		startIdx = 0
	}

	acctStatuses := make([]AccountStatus, len(accounts))
	for i, a := range accounts {
		st := "pending"
		detail := "等待中"
		if i < startIdx {
			st = "done"
			detail = "断点前已跳过"
		}
		acctStatuses[i] = AccountStatus{
			Index:   i + 1,
			Account: a.Account,
			State:   st,
			Detail:  detail,
		}
	}

	startMsg := fmt.Sprintf("准备执行（共 %d 个账号）...", len(accounts))
	if startIdx > 0 {
		startMsg = fmt.Sprintf("断点续跑：从第 %d/%d 个账号开始...", startIdx+1, len(accounts))
	}
	b.status = BotStatus{
		State:             "running",
		StateText:         startMsg,
		Round:             1,
		CurrentAccount:    "",
		AccountIndex:      startIdx,
		AccountTotal:      len(accounts),
		SuccessCount:      0,
		FailCount:         0,
		SentCount:         0,
		ActiveChat:        "",
		BrowserOpen:       b.browserCtx != nil,
		LastError:         "",
		Paused:            false,
		WaitingSwitch:     false,
		WaitRemainSec:     0,
		WaitTotalSec:      0,
		WaitNextAccount:   "",
		StartAccountIndex: startIdx + 1,
		AccountStatuses:   acctStatuses,
	}
	snap := b.cloneStatusLocked()
	b.mu.Unlock()
	b.broadcast("status", snap)

	go b.runBatchLoopFrom(runCtx, runDone, cfg, accounts, startIdx)
	return nil
}

func (b *Bot) Pause() bool {
	b.mu.Lock()
	if b.runCancel == nil || b.paused || (b.status.State != "running" && b.status.State != "waiting_verify") {
		b.mu.Unlock()
		return false
	}
	b.paused = true
	b.status.Paused = true
	b.status.State = "paused"
	b.status.StateText = "已暂停（点击「继续」恢复运行）"
	meta := b.status.Meta()
	b.mu.Unlock()
	b.broadcast("status_meta", meta)
	b.Log("warn", "⏸ 任务已暂停，可在左屏手动操作，点击「继续」后无缝续跑")
	return true
}

func (b *Bot) Resume() bool {
	b.mu.Lock()
	if !b.paused {
		b.mu.Unlock()
		return false
	}
	b.paused = false
	b.status.Paused = false
	if b.status.State == "paused" {
		b.status.State = "running"
		b.status.StateText = "正在恢复运行..."
	}
	close(b.pauseNotify)
	b.pauseNotify = make(chan struct{})
	meta := b.status.Meta()
	b.mu.Unlock()
	b.broadcast("status_meta", meta)
	b.Log("info", "▶ 任务已恢复继续运行")
	return true
}

// SkipSwitchWait immediately wakes up an active account-switch countdown so the next account starts right away.
func (b *Bot) SkipSwitchWait() bool {
	b.mu.Lock()
	if b.runCancel == nil || !b.status.WaitingSwitch {
		b.mu.Unlock()
		return false
	}
	if b.paused {
		b.paused = false
		b.status.Paused = false
		if b.status.State == "paused" {
			b.status.State = "running"
		}
		close(b.pauseNotify)
		b.pauseNotify = make(chan struct{})
	}
	b.mu.Unlock()

	select {
	case b.skipWaitCh <- struct{}{}:
	default:
	}
	return true
}

func (b *Bot) Stop() {
	b.mu.Lock()
	cancel := b.runCancel
	wasPaused := b.paused
	b.paused = false
	b.status.Paused = false
	b.status.WaitingSwitch = false
	b.status.WaitRemainSec = 0
	b.status.WaitTotalSec = 0
	b.status.WaitNextAccount = ""
	if wasPaused {
		close(b.pauseNotify)
		b.pauseNotify = make(chan struct{})
	}
	if b.status.State == "running" || b.status.State == "waiting_verify" || b.status.State == "paused" {
		b.status.State = "stopping"
		b.status.StateText = "正在停止..."
	}
	meta := b.status.Meta()
	b.mu.Unlock()
	b.broadcast("status_meta", meta)

	if cancel != nil {
		cancel()
	}
}

func (b *Bot) stopAndWait(timeout time.Duration) {
	b.Stop()
	b.mu.Lock()
	done := b.runDone
	b.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (b *Bot) CloseBrowser() {
	if b.AutoReply != nil {
		b.AutoReply.Stop()
	}
	b.stopAndWait(2 * time.Second)
	b.mu.Lock()
	b.closeBrowserLocked()
	b.status.BrowserOpen = false
	if b.status.State != "error" {
		b.status.State = "idle"
		b.status.StateText = "浏览器已关闭"
	}
	meta := b.status.Meta()
	b.mu.Unlock()
	b.broadcast("status_meta", meta)
	b.Log("info", "已关闭内置浏览器")
}

func (b *Bot) closeBrowserLocked() {
	b.Viewport.DetachBrowser()
	b.loggedInAccount = ""
	var chromePID int
	if b.chromeCmd != nil && b.chromeCmd.Process != nil {
		chromePID = b.chromeCmd.Process.Pid
	}
	b.chromeCmd = nil

	if b.browserDone != nil {
		b.browserDone()
		b.browserDone = nil
	}
	if b.allocCancel != nil {
		b.allocCancel()
		b.allocCancel = nil
	}
	if chromePID > 0 {
		killProcessTree(chromePID)
	}
	if b.botProfileDir != "" {
		dir := b.botProfileDir
		b.botProfileDir = ""
		// Remove temporary profile asynchronously with short retries so Windows file-lock
		// release latency never stalls b.mu or browser restarts.
		go func(p string) {
			for attempt := 0; attempt < 4; attempt++ {
				if err := os.RemoveAll(p); err == nil {
					return
				}
				time.Sleep(300 * time.Millisecond)
			}
		}(dir)
	}
	b.browserCtx = nil
	b.allocCtx = nil
}

func (b *Bot) ensureBrowser(cfg Config, forceNew bool) (context.Context, bool, error) {
	b.browserStartMu.Lock()
	defer b.browserStartMu.Unlock()

	b.mu.Lock()
	existing := b.browserCtx
	b.mu.Unlock()

	if existing != nil && !forceNew {
		checkCtx, cancel := context.WithTimeout(existing, 3*time.Second)
		_, err := chromedp.Run(checkCtx, chromedp.Evaluate[string](`location.href`))
		cancel()
		if err == nil {
			return existing, true, nil
		}
	}

	b.mu.Lock()
	b.closeBrowserLocked()
	b.mu.Unlock()

	browserPath, err := FindBrowserWithAppDir(b.appDir, cfg.BrowserPath)
	if err != nil {
		return nil, false, err
	}
	b.Log("info", "内置 Chrome 引擎路径: %s", browserPath)

	type launchMode struct {
		name         string
		headlessVal  any
		useWebSocket bool
	}
	modes := []launchMode{
		{name: "websocket", headlessVal: "new", useWebSocket: true},
		{name: "pipe", headlessVal: "new", useWebSocket: false},
		{name: "websocket-compat", headlessVal: true, useWebSocket: true},
	}

	var lastErr error
	for i, mode := range modes {
		profileDir, perr := os.MkdirTemp(GetProfileBaseDir(b.appDir), "chrome-*")
		if perr != nil {
			profileDir, perr = os.MkdirTemp("", "autochat-chrome-*")
			if perr != nil {
				return nil, false, fmt.Errorf("创建浏览器临时配置目录失败: %w", perr)
			}
		}

		var cmdMu sync.Mutex
		var capturedCmd *exec.Cmd
		opts := append(chromedp.DefaultExecAllocatorOptions[:],
			chromedp.ExecPath(browserPath),
			chromedp.UserDataDir(profileDir),
			chromedp.Flag("headless", mode.headlessVal),
			chromedp.Flag("disable-gpu", true),
			chromedp.Flag("no-sandbox", true),
			chromedp.Flag("no-first-run", true),
			chromedp.Flag("no-default-browser-check", true),
			chromedp.Flag("disable-background-mode", true),
			chromedp.Flag("disable-dev-shm-usage", true),
			chromedp.Flag("disable-extensions", true),
			chromedp.Flag("disable-renderer-backgrounding", true),
			chromedp.Flag("disk-cache-size", "33554432"),
			chromedp.Flag("media-cache-size", "16777216"),
			chromedp.Flag("disable-blink-features", "AutomationControlled"),
			chromedp.WindowSize(1024, 780),
			chromedp.ModifyCmdFunc(func(cmd *exec.Cmd) {
				hideConsole(cmd)
				cmdMu.Lock()
				capturedCmd = cmd
				cmdMu.Unlock()
			}),
		)
		if mode.useWebSocket {
			opts = append(opts, remote.WebSocket)
		}

		allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), opts...)
		browserCtx, browserDone := chromedp.NewContext(allocCtx, chromedp.WithListener(b.Viewport.HandleCDPEvent))

		// Guard startup with a 15s timeout: kill the process tree FIRST so zombie Windows Chrome
		// never blocks allocCancel/chromedp.Do indefinitely.
		startTimer := time.AfterFunc(15*time.Second, func() {
			cmdMu.Lock()
			c := capturedCmd
			cmdMu.Unlock()
			if c != nil && c.Process != nil {
				killProcessTree(c.Process.Pid)
			}
			browserDone()
			allocCancel()
		})
		startErr := chromedp.Do(browserCtx)
		startTimer.Stop()

		cmdMu.Lock()
		finalCmd := capturedCmd
		cmdMu.Unlock()

		if startErr != nil {
			browserDone()
			allocCancel()
			if finalCmd != nil && finalCmd.Process != nil {
				killProcessTree(finalCmd.Process.Pid)
			}
			go func(p string) { _ = os.RemoveAll(p) }(profileDir)
			lastErr = startErr
			if i+1 < len(modes) {
				b.Log("warn", "内置浏览器 %s 模式启动失败，自动切换下一兼容模式重试...", mode.name)
				continue
			}
			return nil, false, fmt.Errorf("启动内置浏览器失败: %w", lastErr)
		}

		b.mu.Lock()
		b.allocCtx = allocCtx
		b.allocCancel = allocCancel
		b.browserCtx = browserCtx
		b.browserDone = browserDone
		b.chromeCmd = finalCmd
		b.botProfileDir = profileDir
		b.status.BrowserOpen = true
		meta := b.status.Meta()
		b.mu.Unlock()
		b.broadcast("status_meta", meta)

		b.Viewport.AttachBrowser(browserCtx)
		return browserCtx, false, nil
	}
	return nil, false, fmt.Errorf("启动内置浏览器失败: %w", lastErr)
}

func clearCookiesAction() chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := cdp.Call(ctx, t, network.ClearBrowserCookies, cdp.Empty{})
		return err
	})
}

func (b *Bot) updateAccountState(idx int, state, detail string) {
	b.mu.Lock()
	var updated *AccountStatus
	if idx >= 0 && idx < len(b.status.AccountStatuses) {
		b.status.AccountStatuses[idx].State = state
		b.status.AccountStatuses[idx].Detail = detail
		cp := b.status.AccountStatuses[idx]
		updated = &cp
	}
	b.mu.Unlock()
	if updated != nil {
		b.broadcast("account_update", updated)
	}
}

func (b *Bot) updateAccountNick(idx int, nick string) {
	b.mu.Lock()
	b.status.CurrentNick = nick
	var updated *AccountStatus
	if idx >= 0 && idx < len(b.status.AccountStatuses) {
		b.status.AccountStatuses[idx].Nick = nick
		cp := b.status.AccountStatuses[idx]
		updated = &cp
	}
	meta := b.status.Meta()
	b.mu.Unlock()
	b.broadcast("status_meta", meta)
	if updated != nil {
		b.broadcast("account_update", updated)
	}
}

func (b *Bot) runBatchLoop(runCtx context.Context, cfg Config, accounts []AccountCred) {
	b.runBatchLoopFrom(runCtx, nil, cfg, accounts, 0)
}

func (b *Bot) reloadHotConfig(current Config) Config {
	b.mu.Lock()
	fn := b.onConfigReload
	b.mu.Unlock()
	if fn == nil {
		return current
	}
	fresh := fn()
	fresh.Normalize()
	return fresh
}

func (b *Bot) persistStartIndex(nextIdx int) {
	if nextIdx < 1 {
		nextIdx = 1
	}
	b.setStatus(func(s *BotStatus) {
		s.StartAccountIndex = nextIdx
	})
	b.mu.Lock()
	cb := b.onStartIndexSave
	b.mu.Unlock()
	if cb != nil {
		cb(nextIdx)
	}
}

func (b *Bot) waitIfPaused(runCtx context.Context) bool {
	for {
		if runCtx.Err() != nil {
			return false
		}
		b.mu.Lock()
		isPaused := b.paused
		ch := b.pauseNotify
		b.mu.Unlock()
		if !isPaused {
			return true
		}
		select {
		case <-runCtx.Done():
			return false
		case <-ch:
		}
	}
}

func isBrowserFatalError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, errAccountWatchdogTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := strings.ToLower(err.Error())
	fatalTokens := []string{
		"target closed",
		"websocket",
		"connection reset",
		"connection refused",
		"broken pipe",
		"invalid context",
		"context deadline exceeded",
		"eof",
		"打开页面失败",
		"browser",
		"inspector detached",
		"session closed",
		"crashed",
	}
	for _, tok := range fatalTokens {
		if strings.Contains(msg, tok) {
			return true
		}
	}
	return false
}

func (b *Bot) recycleBrowserForLoop(cfg Config, reason string) (context.Context, error) {
	b.mu.Lock()
	hook := b.browserRecycler
	b.mu.Unlock()
	if hook != nil {
		return hook(cfg, reason)
	}
	b.Viewport.ClearError()
	b.Viewport.SetIdleMode(false)
	newCtx, _, err := b.ensureBrowser(cfg, true)
	if err != nil {
		b.Viewport.BroadcastError(fmt.Sprintf("自动重建内置浏览器失败：%v", err))
		return nil, err
	}
	navCtx, cancel := context.WithTimeout(newCtx, 25*time.Second)
	navErr := chromedp.Do(navCtx, chromedp.Navigate(cfg.URL))
	cancel()
	if navErr == nil {
		b.Viewport.SetCurrentURL(cfg.URL)
	}
	b.Viewport.PushSnapshotFrame(newCtx)
	return newCtx, nil
}

func (b *Bot) runAccountWithWatchdog(
	runCtx, browserCtx context.Context,
	runner func(runCtx, browserCtx context.Context, cfg Config, acc AccountCred, idx, total int) (int, error),
	cfg Config, acc AccountCred, idx, total int,
) (int, error) {
	b.mu.Lock()
	limit := b.singleAcctTimeout
	b.mu.Unlock()
	if limit <= 0 {
		limit = 3 * time.Minute
	}
	acctCtx, acctCancel := context.WithTimeout(runCtx, limit)
	defer acctCancel()

	sent, err := runner(acctCtx, browserCtx, cfg, acc, idx, total)
	if err != nil && runCtx.Err() == nil && errors.Is(acctCtx.Err(), context.DeadlineExceeded) {
		return sent, errAccountWatchdogTimeout
	}
	return sent, err
}

func (b *Bot) runBatchLoopFrom(runCtx context.Context, runDone chan struct{}, cfg Config, accounts []AccountCred, startIdx int) {
	defer func() {
		b.Viewport.SetIdleMode(false)
		b.mu.Lock()
		b.runCancel = nil
		if b.runDone == runDone {
			b.runDone = nil
		}
		b.paused = false
		b.status.Paused = false
		b.status.WaitingSwitch = false
		b.status.WaitRemainSec = 0
		b.status.WaitTotalSec = 0
		b.status.WaitNextAccount = ""
		b.mu.Unlock()
		if runDone != nil {
			close(runDone)
		}
	}()

	abortCanceled := func() {
		b.Log("warn", "任务已手动停止")
		b.setStatus(func(s *BotStatus) {
			s.State = "idle"
			s.StateText = "已停止"
			s.Paused = false
			s.WaitingSwitch = false
			s.WaitRemainSec = 0
			s.WaitTotalSec = 0
			s.WaitNextAccount = ""
		})
	}

	b.mu.Lock()
	b.avatarCursor = cfg.AvatarCursor
	b.nickCursor = cfg.NickCursor
	b.newbieNickCursor = cfg.NewbieNickCursor
	b.usedAvatarHashes = append([]string(nil), cfg.UsedAvatarHashes...)
	runner := b.accountRunner
	b.mu.Unlock()

	useRealBrowser := runner == nil
	var browserCtx context.Context
	if useRealBrowser {
		var err error
		browserCtx, _, err = b.ensureBrowser(cfg, false)
		if err != nil {
			b.Log("error", "启动内置浏览器失败: %v", err)
			b.setStatus(func(s *BotStatus) {
				s.State = "error"
				s.StateText = "浏览器启动失败"
				s.LastError = err.Error()
			})
			return
		}
		runner = b.runSingleAccount
	}

	if startIdx < 0 || startIdx >= len(accounts) {
		startIdx = 0
	}

	loopHint := "单轮执行"
	if cfg.LoopAccounts {
		loopHint = "用完自动循环（手动停止才停）"
	}
	recycleHint := "关闭"
	if cfg.BrowserRecycleEvery > 0 {
		recycleHint = fmt.Sprintf("每 %d 号自动无感回收", cfg.BrowserRecycleEvery)
	}
	b.Log("info", "开始批量自动执行：共 %d 个账号（起始第 %d 个），模式：%s，浏览器防卡死：%s，目标：%s",
		len(accounts), startIdx+1, loopHint, recycleHint, map[string]string{
			"group_id":  "指定群号 " + cfg.GroupID,
			"chat_name": "会话「" + cfg.TargetChat + "」",
		}[cfg.TargetMode])

	accountsSinceRecycle := 0
	failedAccounts := make(map[string]struct{})

	for round := 1; ; round++ {
		if !b.waitIfPaused(runCtx) {
			abortCanceled()
			return
		}

		cfg = b.reloadHotConfig(cfg)

		roundStart := 0
		if round == 1 {
			roundStart = startIdx
		} else {
			b.mu.Lock()
			b.status.Round = round
			b.status.AccountIndex = 0
			for j := range b.status.AccountStatuses {
				if cfg.SkipFailedInNextRounds {
					if _, bad := failedAccounts[b.status.AccountStatuses[j].Account]; bad {
						b.status.AccountStatuses[j].State = "error"
						b.status.AccountStatuses[j].Detail = "历史失败（已移出本轮）"
						continue
					}
				}
				b.status.AccountStatuses[j].State = "pending"
				b.status.AccountStatuses[j].Detail = fmt.Sprintf("第 %d 轮等待中", round)
			}
			b.mu.Unlock()
			b.broadcastFullStatus()
			b.Log("info", "🔄 账号库已自动循环，开始第 %d 轮（共 %d 个账号，手动点击停止才会终止）", round, len(accounts))
		}

		roundSuccess := 0
		roundAttempted := 0
		for i := roundStart; i < len(accounts); i++ {
			acc := accounts[i]
			if !b.waitIfPaused(runCtx) {
				abortCanceled()
				return
			}

			// Hot-reload latest saved configuration before every single account.
			cfg = b.reloadHotConfig(cfg)

			if round > 1 && cfg.SkipFailedInNextRounds {
				if _, bad := failedAccounts[acc.Account]; bad {
					b.updateAccountState(i, "error", "历史失败（已移出循环）")
					continue
				}
			}

			roundAttempted++

			// Periodic clean Chrome recycling to keep memory/cache flat across 1,000+ accounts.
			if cfg.BrowserRecycleEvery > 0 && accountsSinceRecycle >= cfg.BrowserRecycleEvery {
				b.Log("info", "♻️ 已连续处理 %d 个账号，正在自动无感重启内置 Chrome 释放内存与缓存...", accountsSinceRecycle)
				b.setStatus(func(s *BotStatus) {
					s.State = "running"
					s.StateText = fmt.Sprintf("♻️ 正在无感重启内置 Chrome 释放内存（已完成 %d 号）...", accountsSinceRecycle)
				})
				if newCtx, rerr := b.recycleBrowserForLoop(cfg, "periodic"); rerr != nil {
					b.Log("warn", "周期性重启内置 Chrome 提示: %v（将继续尝试当前内核）", rerr)
				} else {
					browserCtx = newCtx
					accountsSinceRecycle = 0
					b.Log("ok", "♻️ 内置 Chrome 已无感重启完成，内存与临时缓存已彻底清空")
				}
			} else if useRealBrowser {
				// Quick pre-account health probe: automatically rebuild if Chrome crashed silently.
				if hCtx, reused, herr := b.ensureBrowser(cfg, false); herr != nil {
					b.Log("error", "内置浏览器自检重建失败: %v", herr)
					b.setStatus(func(s *BotStatus) {
						s.State = "error"
						s.StateText = "浏览器启动失败"
						s.LastError = herr.Error()
					})
					return
				} else {
					browserCtx = hCtx
					if !reused {
						accountsSinceRecycle = 0
					}
				}
			}

			b.Viewport.SetIdleMode(false)
			b.Log("info", "========== [第 %d 轮] 开始处理第 %d/%d 个账号：%s ==========", round, i+1, len(accounts), acc.Account)
			b.setStatus(func(s *BotStatus) {
				s.State = "running"
				s.Round = round
				s.CurrentAccount = acc.Account
				s.AccountIndex = i + 1
				s.WaitingSwitch = false
				s.WaitRemainSec = 0
				s.WaitTotalSec = 0
				s.WaitNextAccount = ""
				s.StateText = fmt.Sprintf("第 %d 轮 · 账号 %d/%d (%s)：准备登录...", round, i+1, len(accounts), acc.Account)
			})
			b.updateAccountState(i, "running", fmt.Sprintf("第 %d 轮登录中...", round))

			sentForAccount, accErr := b.runAccountWithWatchdog(runCtx, browserCtx, runner, cfg, acc, i, len(accounts))

			// Automatic crash / CDP disconnect / 3-min watchdog recovery + single clean retry!
			if accErr != nil && !errors.Is(accErr, context.Canceled) && runCtx.Err() == nil && isBrowserFatalError(accErr) {
				b.Log("warn", "⚠️ 账号 %s 遇到内置浏览器异常或超时（%v），正在自动强杀重建干净 Chrome 并重试本号 1 次...", acc.Account, accErr)
				b.updateAccountState(i, "running", "浏览器异常，重建重试中...")
				b.setStatus(func(s *BotStatus) {
					s.State = "running"
					s.StateText = fmt.Sprintf("⚠️ 浏览器自愈重建中，即将重试 %s ...", acc.Account)
				})
				if newCtx, rerr := b.recycleBrowserForLoop(cfg, "crash-recovery"); rerr == nil {
					browserCtx = newCtx
					accountsSinceRecycle = 0
					b.Log("ok", "♻️ 浏览器自愈重建完成，立即重试账号 %s", acc.Account)
					sentRetry, retryErr := b.runAccountWithWatchdog(runCtx, browserCtx, runner, cfg, acc, i, len(accounts))
					sentForAccount += sentRetry
					accErr = retryErr
				} else {
					b.Log("error", "浏览器自愈重建失败: %v", rerr)
				}
			}

			if errors.Is(accErr, context.Canceled) || runCtx.Err() != nil {
				b.updateAccountState(i, "pending", "已中止")
				abortCanceled()
				return
			}

			accountsSinceRecycle++

			// Advance resume breakpoint checkpoint right after handling this account.
			nextCheckpoint := i + 2
			if nextCheckpoint > len(accounts) {
				nextCheckpoint = 1
			}
			b.persistStartIndex(nextCheckpoint)

			// Reload latest config again before deciding skip/wait behavior.
			cfg = b.reloadHotConfig(cfg)

			hasNext := i+1 < len(accounts) || cfg.LoopAccounts
			if accErr != nil {
				failedAccounts[acc.Account] = struct{}{}
				b.Log("error", "[第 %d 轮 · 账号 %d/%d %s] 执行失败: %v", round, i+1, len(accounts), acc.Account, accErr)
				b.updateAccountState(i, "error", accErr.Error())
				b.setStatus(func(s *BotStatus) {
					s.FailCount++
					s.LastError = accErr.Error()
				})
				if !cfg.SkipOnError {
					b.setStatus(func(s *BotStatus) {
						s.State = "error"
						s.StateText = fmt.Sprintf("账号 %s 出错已停止", acc.Account)
					})
					return
				}
				if hasNext && i+1 < len(accounts) {
					nextAcc := accounts[i+1].Account
					waitSec := resolveSwitchDelay(cfg)
					b.Log("warn", "已开启失败跳过，按随机间隔 [%g~%g秒] 本次等待 %s 后自动切换下一个账号 (%s)...",
						cfg.AccountSwitchDelayMin, cfg.AccountSwitchDelayMax, formatDurationCN(waitSec), nextAcc)
					if !b.waitSwitchCountdownNext(runCtx, waitSec, nextAcc, func(remain int) string {
						return fmt.Sprintf("第 %d 轮 · 失败跳过等待切号：剩余 %s → %s", round, formatDurationCN(float64(remain)), nextAcc)
					}) {
						abortCanceled()
						return
					}
				}
				continue
			}

			delete(failedAccounts, acc.Account)
			roundSuccess++
			b.updateAccountState(i, "done", fmt.Sprintf("第 %d 轮完成（发 %d 条）", round, sentForAccount))
			b.setStatus(func(s *BotStatus) {
				s.SuccessCount++
			})
			b.Log("ok", "[第 %d 轮 · 账号 %d/%d %s] 发送完成（共 %d 条）！", round, i+1, len(accounts), acc.Account, sentForAccount)

			if i+1 < len(accounts) {
				nextAcc := accounts[i+1].Account
				waitSec := resolveSwitchDelay(cfg)
				b.Log("info", "正在准备切换下一个账号 (%s)，按随机间隔 [%g~%g秒] 本次等待 %s...",
					nextAcc, cfg.AccountSwitchDelayMin, cfg.AccountSwitchDelayMax, formatDurationCN(waitSec))
				if !b.waitSwitchCountdownNext(runCtx, waitSec, nextAcc, func(remain int) string {
					return fmt.Sprintf("第 %d 轮 · 随机等待切号：剩余 %s → %s", round, formatDurationCN(float64(remain)), nextAcc)
				}) {
					abortCanceled()
					return
				}
			}
		}

		cfg = b.reloadHotConfig(cfg)
		if !cfg.LoopAccounts {
			break
		}
		if roundAttempted == 0 {
			b.Log("warn", "所有账号均已被标记失败并移出后续循环，自动停止运行（请检查或清理失败账号）")
			break
		}

		waitSec := resolveSwitchDelay(cfg)
		if roundSuccess == 0 && waitSec < 2 {
			// Guard against tight busy-looping if every account failed in a round
			waitSec = 2
		}
		firstAcc := accounts[0].Account
		b.Log("ok", "🔄 第 %d 轮全部 %d 个账号已执行完，按随机间隔 [%g~%g秒] 本次等待 %s 后自动循环开始第 %d 轮（手动停止才停）...",
			round, len(accounts), cfg.AccountSwitchDelayMin, cfg.AccountSwitchDelayMax, formatDurationCN(waitSec), round+1)
		if !b.waitSwitchCountdownNext(runCtx, waitSec, firstAcc, func(remain int) string {
			return fmt.Sprintf("第 %d 轮完成 · 随机等待循环第 %d 轮：剩余 %s → %s", round, round+1, formatDurationCN(float64(remain)), firstAcc)
		}) {
			abortCanceled()
			return
		}
	}

	b.setStatus(func(s *BotStatus) {
		s.State = "done"
		s.StateText = fmt.Sprintf("全部完成（成功 %d / 失败 %d · 共发 %d 条）", s.SuccessCount, s.FailCount, s.SentCount)
	})
	b.Log("ok", "🎉 全部 %d 个账号已执行完毕！", len(accounts))
}

func resolveSwitchDelay(cfg Config) float64 {
	minSec := cfg.AccountSwitchDelayMin
	maxSec := cfg.AccountSwitchDelayMax
	if minSec <= 0 && maxSec <= 0 && cfg.AccountSwitchDelay > 0 {
		return cfg.AccountSwitchDelay
	}
	return PickAccountSwitchDelay(minSec, maxSec)
}

func formatDurationCN(sec float64) string {
	total := int(sec + 0.5)
	if total < 1 {
		return fmt.Sprintf("%.1f秒", sec)
	}
	if total < 60 {
		return fmt.Sprintf("%d秒", total)
	}
	m := total / 60
	s := total % 60
	if s == 0 {
		return fmt.Sprintf("%d分 (%d秒)", m, total)
	}
	return fmt.Sprintf("%d分%d秒 (%d秒)", m, s, total)
}

func (b *Bot) waitSwitchCountdown(runCtx context.Context, waitSec float64, labelFn func(remainSec int) string) bool {
	return b.waitSwitchCountdownNext(runCtx, waitSec, "", labelFn)
}

func (b *Bot) waitSwitchCountdownNext(runCtx context.Context, waitSec float64, nextAcc string, labelFn func(remainSec int) string) bool {
	if waitSec <= 0 {
		return runCtx.Err() == nil
	}
	// Drain any stale skip token from before this countdown started.
	select {
	case <-b.skipWaitCh:
	default:
	}

	totalSec := int(waitSec + 0.5)
	if totalSec < 1 {
		totalSec = 1
	}

	if waitSec > 3 {
		b.Viewport.SetIdleMode(true)
	}
	defer func() {
		b.Viewport.SetIdleMode(false)
		b.setStatus(func(s *BotStatus) {
			s.WaitingSwitch = false
			s.WaitRemainSec = 0
			s.WaitTotalSec = 0
			s.WaitNextAccount = ""
		})
	}()

	if waitSec <= 1.5 {
		b.setStatus(func(s *BotStatus) {
			s.WaitingSwitch = true
			s.WaitTotalSec = totalSec
			s.WaitRemainSec = totalSec
			s.WaitNextAccount = nextAcc
			if labelFn != nil {
				s.StateText = labelFn(totalSec)
			}
		})
		timer := time.NewTimer(time.Duration(waitSec * float64(time.Second)))
		defer timer.Stop()
		select {
		case <-runCtx.Done():
			return false
		case <-b.skipWaitCh:
			b.Log("info", "⏭ 已手动跳过本次切号等待，立即切换下一个账号")
			return true
		case <-timer.C:
			return runCtx.Err() == nil
		}
	}

	remaining := time.Duration(waitSec * float64(time.Second))
	for remaining > 0 {
		if runCtx.Err() != nil {
			return false
		}
		// If paused, freeze remaining countdown cleanly until resumed, skipped, or stopped.
		b.mu.Lock()
		isPaused := b.paused
		pCh := b.pauseNotify
		b.mu.Unlock()
		if isPaused {
			select {
			case <-runCtx.Done():
				return false
			case <-b.skipWaitCh:
				b.Log("info", "⏭ 已手动跳过本次切号等待，立即切换下一个账号")
				return true
			case <-pCh:
				continue
			}
		}

		remSec := int(remaining.Seconds() + 0.99)
		if remSec < 1 {
			remSec = 1
		}
		b.setStatus(func(s *BotStatus) {
			s.WaitingSwitch = true
			s.WaitTotalSec = totalSec
			s.WaitRemainSec = remSec
			s.WaitNextAccount = nextAcc
			if labelFn != nil {
				s.StateText = labelFn(remSec)
			}
		})

		step := time.Second
		if remaining < step {
			step = remaining
		}
		stepStart := time.Now()
		timer := time.NewTimer(step)
		select {
		case <-runCtx.Done():
			timer.Stop()
			return false
		case <-b.skipWaitCh:
			timer.Stop()
			b.Log("info", "⏭ 已手动跳过本次切号等待，立即切换下一个账号")
			return true
		case <-pCh:
			timer.Stop()
			elapsed := time.Since(stepStart)
			if elapsed > 0 && elapsed < remaining {
				remaining -= elapsed
			}
		case <-timer.C:
			remaining -= step
		}
	}
	return runCtx.Err() == nil
}

func (b *Bot) runSingleAccount(runCtx, browserCtx context.Context, cfg Config, acc AccountCred, idx, total int) (int, error) {
	stepCtx := func(timeout time.Duration) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithTimeout(browserCtx, timeout)
		stopWatch := make(chan struct{})
		go func() {
			select {
			case <-runCtx.Done():
				cancel()
			case <-stopWatch:
			}
		}()
		return ctx, func() {
			close(stopWatch)
			cancel()
		}
	}

	b.mu.Lock()
	sameAccount := b.loggedInAccount == acc.Account
	b.mu.Unlock()

	needLogin := true
	if sameAccount && !cfg.ForceRelogin && total == 1 {
		ctx, cancel := stepCtx(4 * time.Second)
		alreadyHome, _ := chromedp.Run(ctx, chromedp.Evaluate[bool](`!!(document.querySelector('#tioim-chat-list') || document.querySelector('.navbar'))`))
		cancel()
		if alreadyHome {
			needLogin = false
			b.Log("ok", "账号 %s 已在登录主页，直接复用当前会话", acc.Account)
		}
	}

	if needLogin {
		b.Log("info", "正在清空旧账号会话，切换到登录页...")
		{
			ctx, cancel := stepCtx(15 * time.Second)
			_ = chromedp.Do(ctx, clearCookiesAction())
			_ = chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](`try { localStorage.clear(); sessionStorage.clear(); } catch(e){}`))
			cancel()
		}
		b.mu.Lock()
		b.loggedInAccount = ""
		b.mu.Unlock()

		{
			ctx, cancel := stepCtx(30 * time.Second)
			err := chromedp.Do(ctx, chromedp.Navigate(cfg.URL))
			cancel()
			if err != nil {
				return 0, fmt.Errorf("打开页面失败: %w", err)
			}
			b.Viewport.SetCurrentURL(cfg.URL)
		}

		// Ensure token removed on target origin after navigation as well
		{
			ctx, cancel := stepCtx(15 * time.Second)
			_ = chromedp.Do(ctx,
				chromedp.Evaluate[chromedp.Void](`try { localStorage.removeItem('tio_token'); sessionStorage.clear(); } catch(e){}`),
				chromedp.Navigate(cfg.URL),
			)
			cancel()
		}

		pageState, err := b.waitPageState(runCtx, browserCtx, 25*time.Second)
		if err != nil {
			return 0, err
		}

		if pageState == "login" {
			b.updateAccountState(idx, "running", "输入账号密码登录...")
			if err := b.performLogin(runCtx, browserCtx, acc, cfg.RememberLogin); err != nil {
				return 0, err
			}
		}

		b.mu.Lock()
		b.loggedInAccount = acc.Account
		b.mu.Unlock()

		if !sleepCtx(runCtx, 2000*time.Millisecond) {
			return 0, context.Canceled
		}
	}

	// Step A: Probabilistic (default 30%) sequential non-repeating avatar change before entering group / speaking
	if cfg.AutoChangeAvatar {
		hit, roll := b.shouldChangeAvatar(cfg.AutoAvatarProb)
		if !hit {
			b.Log("info", "账号 %s 自动换头像概率 %d%%（本次随机 %d），跳过换头像并保持原头像", acc.Account, cfg.AutoAvatarProb, roll)
		} else {
			b.Log("info", "账号 %s 命中自动换头像概率（%d%%），准备顺序选取未使用的本地头像...", acc.Account, cfg.AutoAvatarProb)
			b.updateAccountState(idx, "running", "自动更换头像...")
			b.setStatus(func(s *BotStatus) {
				s.StateText = fmt.Sprintf("账号 %d/%d (%s)：正在更换本地头像...", idx+1, total, acc.Account)
			})
			if err := b.autoApplyAvatarBeforeChat(runCtx, browserCtx, cfg); err != nil {
				if errors.Is(err, context.Canceled) {
					return 0, context.Canceled
				}
				b.Log("warn", "自动更换头像提示: %v（继续后续流程）", err)
			}
		}
	}

	// Step B: Auto-change nickname from built-in referrer nickname pool before entering group / speaking
	var renamedNick string
	if cfg.AutoChangeNick {
		nicks := ParseNickPool(cfg.NickPoolText)
		if len(nicks) > 0 {
			b.updateAccountState(idx, "running", "自动修改昵称...")
			b.setStatus(func(s *BotStatus) {
				s.StateText = fmt.Sprintf("账号 %d/%d (%s)：正在从昵称库修改昵称...", idx+1, total, acc.Account)
			})
			if newNick, err := b.autoApplyNickBeforeChat(runCtx, browserCtx, nicks); err != nil {
				if errors.Is(err, context.Canceled) {
					return 0, context.Canceled
				}
				b.Log("warn", "自动修改昵称提示: %v（将继续采集当前昵称）", err)
			} else {
				renamedNick = newNick
			}
		}
	}

	// Step C: Collect the currently logged-in account's real nickname for referrer/{nick} replacement
	accountNick := b.fetchCurrentUserNick(runCtx, browserCtx)
	if accountNick == "" && renamedNick != "" {
		accountNick = renamedNick
	}
	if accountNick != "" {
		b.Log("ok", "已自动采集当前账号昵称: %s", accountNick)
	} else {
		accountNick = acc.Account
		b.Log("warn", "未能采集到账号昵称，将暂用账号名 %s 替代", acc.Account)
	}
	b.updateAccountNick(idx, accountNick)

	// Step D: Open target chat (Group ID via + -> 加好友/群 -> 查找 -> 查看/自动加群, OR Favorites/Chat Name)
	var activeChat string
	var err error
	if cfg.TargetMode == "group_id" {
		b.updateAccountState(idx, "running", fmt.Sprintf("查找群号 %s...", cfg.GroupID))
		b.setStatus(func(s *BotStatus) {
			s.StateText = fmt.Sprintf("账号 %d/%d (%s)：查找群号 %s...", idx+1, total, accountNick, cfg.GroupID)
		})
		activeChat, err = b.openGroupByID(runCtx, browserCtx, cfg.GroupID)
	} else {
		b.updateAccountState(idx, "running", fmt.Sprintf("打开会话「%s」...", cfg.TargetChat))
		b.setStatus(func(s *BotStatus) {
			s.StateText = fmt.Sprintf("账号 %d/%d (%s)：进入「%s」...", idx+1, total, accountNick, cfg.TargetChat)
		})
		activeChat, err = b.openTargetChat(runCtx, browserCtx, cfg.TargetChat)
	}
	if err != nil {
		return 0, err
	}

	b.setStatus(func(s *BotStatus) { s.ActiveChat = activeChat })
	b.Log("ok", "已进入聊天窗口: %s", activeChat)

	if !sleepCtx(runCtx, 500*time.Millisecond) {
		return 0, context.Canceled
	}

	b.updateAccountState(idx, "running", "替换昵称并粘贴发送...")
	b.setStatus(func(s *BotStatus) {
		s.StateText = fmt.Sprintf("账号 %d/%d (%s)：正在粘贴并发送文本...", idx+1, total, accountNick)
	})

	sentForAccount, err := b.sendMessagesLoop(runCtx, browserCtx, cfg, acc.Account, accountNick)
	if err != nil {
		return sentForAccount, err
	}
	return sentForAccount, nil
}

func (b *Bot) notifyCursors() {
	b.mu.Lock()
	ac, nc, nnc := b.avatarCursor, b.nickCursor, b.newbieNickCursor
	usedCopy := append([]string(nil), b.usedAvatarHashes...)
	cb := b.onCursorsUpdate
	persistCb := b.onStatePersist
	b.mu.Unlock()
	if cb != nil {
		cb(ac, nc)
	}
	if persistCb != nil {
		persistCb(ac, nc, nnc, usedCopy)
	}
	b.broadcast("cursors_update", map[string]any{
		"avatar_cursor":      ac,
		"nick_cursor":        nc,
		"newbie_nick_cursor": nnc,
	})
}

func (b *Bot) markAvatarHashesUsed(hashes ...string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	seen := makeUsedSet(b.usedAvatarHashes)
	for _, h := range hashes {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if _, ok := seen[h]; !ok {
			seen[h] = struct{}{}
			b.usedAvatarHashes = append(b.usedAvatarHashes, h)
		}
	}
	return append([]string(nil), b.usedAvatarHashes...)
}

func (b *Bot) autoApplyAvatarBeforeChat(runCtx, browserCtx context.Context, cfg Config) error {
	b.mu.Lock()
	cur := b.avatarCursor
	used := append([]string(nil), b.usedAvatarHashes...)
	b.mu.Unlock()

	av, nextCursor, summary, err := PickNextUnusedAvatar(b.appDir, cur, used)
	if err != nil {
		b.broadcast("avatars_update", summary)
		if errors.Is(err, ErrAvatarsEmpty) {
			return errors.New("本地 avatars 文件夹暂无可用头像图片，已跳过换头像，请手动放入图片或点击「采集头像」")
		}
		if errors.Is(err, ErrAvatarsExhausted) {
			return fmt.Errorf("本地头像库共 %d 张已全部使用完毕，已自动避开已用头像并跳过换头像；请人工手动点击「采集头像」或向 avatars 文件夹放入新图片", summary.Total)
		}
		return err
	}

	raw, err := LoadAvatarUploadBytes(b.appDir, av.Name)
	if err != nil {
		return fmt.Errorf("读取本地头像 %s 失败: %w", av.Name, err)
	}
	uploadHash := hashBytesShort(raw)

	var uploadErr error
	for attempt := 0; attempt < 2; attempt++ {
		if runCtx.Err() != nil {
			return context.Canceled
		}
		if uploadErr = b.updateUserAvatar(runCtx, browserCtx, raw, av.Name); uploadErr == nil {
			break
		}
		if attempt == 0 && !sleepCtx(runCtx, 800*time.Millisecond) {
			return context.Canceled
		}
	}
	if uploadErr != nil {
		return uploadErr
	}

	updatedUsed := b.markAvatarHashesUsed(av.Hash, uploadHash)
	b.mu.Lock()
	b.avatarCursor = nextCursor
	b.mu.Unlock()
	b.notifyCursors()

	freshSummary, _ := ListAvatarsWithUsed(b.appDir, updatedUsed)
	b.broadcast("avatars_update", freshSummary)
	b.Log("ok", "已自动更换头像为本地图片: %s（本地头像库剩余可用 %d/%d 张）", av.Name, freshSummary.Unused, freshSummary.Total)
	if freshSummary.Exhausted {
		b.Log("warn", "提示：本地头像库共 %d 张已全部用完一遍！后续将自动避开已用头像，请人工手动点击「采集头像」或向 avatars 文件夹放入新头像。", freshSummary.Total)
	}
	if !sleepCtx(runCtx, 400*time.Millisecond) {
		return context.Canceled
	}
	return nil
}

func (b *Bot) autoApplyNickBeforeChat(runCtx, browserCtx context.Context, nicks []string) (string, error) {
	if len(nicks) == 0 {
		return "", nil
	}
	b.mu.Lock()
	cur := b.nickCursor
	b.mu.Unlock()

	targetNick, usedIdx, nextCursor, wrapped := PickCyclingNick(nicks, cur)
	if targetNick == "" {
		return "", nil
	}

	var updateErr error
	for attempt := 0; attempt < 2; attempt++ {
		if runCtx.Err() != nil {
			return "", context.Canceled
		}
		if updateErr = b.updateUserNick(runCtx, browserCtx, targetNick); updateErr == nil {
			break
		}
		if attempt == 0 && !sleepCtx(runCtx, 800*time.Millisecond) {
			return "", context.Canceled
		}
	}
	if updateErr != nil {
		return "", updateErr
	}

	b.mu.Lock()
	b.nickCursor = nextCursor
	b.mu.Unlock()
	b.notifyCursors()
	if wrapped {
		b.Log("ok", "已从推荐人昵称库自动修改昵称为: %s（第 %d/%d 个，本轮已用完，下次自动从第 1 个循环）", targetNick, usedIdx+1, len(nicks))
	} else {
		b.Log("ok", "已从推荐人昵称库自动修改昵称为: %s（第 %d/%d 个，自动循环）", targetNick, usedIdx+1, len(nicks))
	}
	if !sleepCtx(runCtx, 350*time.Millisecond) {
		return targetNick, context.Canceled
	}
	return targetNick, nil
}

// updateUserAvatar uploads a JPEG avatar via TioIM's /mytio/user/updateAvatar.tio_x
// and refreshes the Vuex currUser store so the visual browser sidebar updates immediately.
func (b *Bot) updateUserAvatar(runCtx, browserCtx context.Context, jpegBytes []byte, fileName string) error {
	if runCtx.Err() != nil {
		return context.Canceled
	}
	if fileName == "" {
		fileName = "avatar.jpg"
	}
	b64 := base64.StdEncoding.EncodeToString(jpegBytes)

	type apiRes struct {
		OK  bool   `json:"ok"`
		Msg string `json:"msg"`
	}
	js := fmt.Sprintf(`(async (b64, fname) => {
		try {
			const bin = atob(b64);
			const bytes = new Uint8Array(bin.length);
			for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
			const blob = new Blob([bytes], { type: 'image/jpeg' });
			const fd = new FormData();
			fd.append('uploadFile', blob, fname);
			const headers = {};
			try {
				const raw = localStorage.getItem('tio_token');
				if (raw) {
					let tok = raw;
					try { tok = JSON.parse(raw); } catch (e) {}
					if (tok) headers.token = tok;
				}
			} catch (e) {}
			const resp = await fetch('/mytio/user/updateAvatar.tio_x', {
				method: 'POST',
				headers,
				body: fd,
				credentials: 'include'
			});
			const data = await resp.json();
			if (data && data.ok) {
				try {
					const app = document.querySelector('#app');
					if (app && app.__vue__ && app.__vue__.$store) {
						await app.__vue__.$store.dispatch('getCurrUser');
					}
				} catch (e) {}
				return { ok: true, msg: '' };
			}
			return { ok: false, msg: (data && data.msg) ? String(data.msg) : ('HTTP ' + resp.status) };
		} catch (e) {
			return { ok: false, msg: String(e && e.message || e) };
		}
	})(%q, %q)`, b64, fileName)

	ctx, cancel := context.WithTimeout(browserCtx, 20*time.Second)
	stop := context.AfterFunc(runCtx, cancel)
	defer func() {
		stop()
		cancel()
	}()

	res, err := chromedp.Run(ctx, chromedp.Evaluate[apiRes](js, chromedp.EvalAwaitPromise))
	if err != nil {
		return fmt.Errorf("上传头像请求失败: %w", err)
	}
	if !res.OK {
		return fmt.Errorf("服务端拒绝更换头像: %s", res.Msg)
	}
	return nil
}

// updateUserNick updates the logged-in account's nickname via TioIM's /mytio/user/updatUser.tio_x
// while preserving existing profile fields (sign, sex, fdvalidtype, searchflag) and refreshing Vuex.
func (b *Bot) updateUserNick(runCtx, browserCtx context.Context, newNick string) error {
	if runCtx.Err() != nil {
		return context.Canceled
	}
	newNick = strings.TrimSpace(newNick)
	if newNick == "" {
		return errors.New("昵称不能为空")
	}

	type apiRes struct {
		OK  bool   `json:"ok"`
		Msg string `json:"msg"`
	}
	js := fmt.Sprintf(`(async (newNick) => {
		try {
			const headers = { 'Content-Type': 'application/x-www-form-urlencoded; charset=UTF-8' };
			const rawToken = localStorage.getItem('tio_token');
			if (rawToken) {
				let tok = rawToken;
				try { tok = JSON.parse(rawToken); } catch (e) {}
				if (tok) headers.token = tok;
			}
			let curr = {};
			try {
				const app = document.querySelector('#app');
				if (app && app.__vue__ && app.__vue__.$store && app.__vue__.$store.state.User && app.__vue__.$store.state.User.currUser) {
					curr = Object.assign({}, app.__vue__.$store.state.User.currUser);
				}
			} catch (e) {}
			if (!curr || !curr.id) {
				try {
					const r0 = await fetch('/mytio/user/curr.tio_x?appid=1', { headers: headers.token ? { token: headers.token } : {}, credentials: 'include' });
					const d0 = await r0.json();
					if (d0 && d0.ok && d0.data) curr = d0.data;
				} catch (e) {}
			}
			const params = new URLSearchParams();
			params.set('nick', newNick);
			params.set('sign', curr.sign || '');
			params.set('sex', String(curr.sex || 3));
			params.set('fdvalidtype', String(curr.fdvalidtype == 1 ? 1 : 2));
			params.set('searchflag', String(curr.searchflag == 1 ? 1 : 2));

			const resp = await fetch('/mytio/user/updatUser.tio_x', {
				method: 'POST',
				headers,
				body: params.toString(),
				credentials: 'include'
			});
			const data = await resp.json();
			if (data && data.ok) {
				try {
					const app = document.querySelector('#app');
					if (app && app.__vue__ && app.__vue__.$store) {
						const st = app.__vue__.$store;
						if (st.state.User && st.state.User.currUser) {
							st.commit('setCurrUser', Object.assign({}, st.state.User.currUser, { nick: newNick }));
						}
						await st.dispatch('getCurrUser');
					}
				} catch (e) {}
				return { ok: true, msg: '' };
			}
			return { ok: false, msg: (data && data.msg) ? String(data.msg) : ('HTTP ' + resp.status) };
		} catch (e) {
			return { ok: false, msg: String(e && e.message || e) };
		}
	})(%q)`, newNick)

	ctx, cancel := context.WithTimeout(browserCtx, 15*time.Second)
	stop := context.AfterFunc(runCtx, cancel)
	defer func() {
		stop()
		cancel()
	}()

	res, err := chromedp.Run(ctx, chromedp.Evaluate[apiRes](js, chromedp.EvalAwaitPromise))
	if err != nil {
		return fmt.Errorf("修改昵称请求失败: %w", err)
	}
	if !res.OK {
		return fmt.Errorf("服务端拒绝修改昵称: %s", res.Msg)
	}
	return nil
}

// fetchCurrentUserNick collects the currently logged-in account's nickname using:
// 1) Vue/Vuex store ($store.state.User.currUser.nick)
// 2) Same-origin /mytio/user/curr.tio_x API call
// 3) Navbar avatar user-card DOM fallback
func (b *Bot) fetchCurrentUserNick(runCtx, browserCtx context.Context) string {
	// Layer 1 + Layer 2: Vuex store or direct same-origin /mytio/user/curr.tio_x
	for attempt := 0; attempt < 4; attempt++ {
		if runCtx.Err() != nil {
			return ""
		}
		ctx, cancel := context.WithTimeout(browserCtx, 5*time.Second)
		stopWatch := context.AfterFunc(runCtx, cancel)
		nick, err := chromedp.Run(ctx, chromedp.Evaluate[string](`(async () => {
			try {
				const app = document.querySelector('#app');
				const rootVue = app && app.__vue__;
				const storeUser = rootVue && rootVue.$store && rootVue.$store.state && rootVue.$store.state.User && rootVue.$store.state.User.currUser;
				if (storeUser && storeUser.nick && String(storeUser.nick).trim()) {
					return String(storeUser.nick).trim();
				}
			} catch (e) {}
			try {
				const nav = document.querySelector('.navbar');
				const navVue = nav && nav.__vue__;
				const u = navVue && (navVue.currUser || (navVue.$store && navVue.$store.state && navVue.$store.state.User && navVue.$store.state.User.currUser));
				if (u && u.nick && String(u.nick).trim()) {
					return String(u.nick).trim();
				}
			} catch (e) {}
			try {
				const ctrl = new AbortController();
				const tid = setTimeout(() => ctrl.abort(), 3500);
				try {
					const resp = await fetch('/mytio/user/curr.tio_x?appid=1', {
						method: 'GET',
						credentials: 'include',
						signal: ctrl.signal
					});
					if (resp.ok) {
						const data = await resp.json();
						if (data && data.ok && data.data && data.data.nick) {
							return String(data.data.nick).trim();
						}
					}
				} finally {
					clearTimeout(tid);
				}
			} catch (e) {}
			return '';
		})()`, chromedp.EvalAwaitPromise))
		stopWatch()
		cancel()
		if err == nil && strings.TrimSpace(nick) != "" {
			return strings.TrimSpace(nick)
		}
		if !sleepCtx(runCtx, 350*time.Millisecond) {
			return ""
		}
	}

	// Layer 3: Navbar avatar user-card DOM fallback
	ctx, cancel := context.WithTimeout(browserCtx, 6*time.Second)
	clicked, _ := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
		const av = document.querySelector('.navbar .nav-top .user-avatar') || document.querySelector('.navbar .nav-top .el-image');
		if (!av) return false;
		av.click();
		return true;
	})()`))
	cancel()

	if clicked {
		if !sleepCtx(runCtx, 450*time.Millisecond) {
			return ""
		}
		ctx2, cancel2 := context.WithTimeout(browserCtx, 4*time.Second)
		nick, _ := chromedp.Run(ctx2, chromedp.Evaluate[string](`(() => {
			let n = '';
			const loginEl = document.querySelector('.user-loginname');
			if (loginEl && loginEl.previousElementSibling) {
				n = (loginEl.previousElementSibling.innerText || '').trim();
			}
			if (!n) {
				const el = document.querySelector('.user-nick');
				if (el) n = (el.innerText || '').trim();
			}
			document.documentElement.click();
			return n;
		})()`))
		cancel2()
		return strings.TrimSpace(nick)
	}
	return ""
}

// CurrentUserIdentity describes the currently logged-in Tio-IM account discovered from Vuex or /mytio/user/curr.tio_x.
type CurrentUserIdentity struct {
	UID       string `json:"uid"`
	LoginName string `json:"loginname"`
	Phone     string `json:"phone"`
	Nick      string `json:"nick"`
}

func (u CurrentUserIdentity) MatchesAccount(target string) bool {
	t := strings.ToLower(strings.TrimSpace(target))
	if t == "" {
		return false
	}
	if ln := strings.ToLower(strings.TrimSpace(u.LoginName)); ln != "" && ln == t {
		return true
	}
	if ph := strings.ToLower(strings.TrimSpace(u.Phone)); ph != "" && ph == t {
		return true
	}
	if id := strings.ToLower(strings.TrimSpace(u.UID)); id != "" && id == t {
		return true
	}
	return false
}

func (u CurrentUserIdentity) DisplayAccount(fallback string) string {
	if s := strings.TrimSpace(u.LoginName); s != "" {
		return s
	}
	if s := strings.TrimSpace(u.Phone); s != "" {
		return s
	}
	if s := strings.TrimSpace(fallback); s != "" {
		return s
	}
	return strings.TrimSpace(u.UID)
}

func (b *Bot) fetchCurrentUserIdentity(runCtx, browserCtx context.Context) CurrentUserIdentity {
	if runCtx.Err() != nil {
		return CurrentUserIdentity{}
	}
	ctx, cancel := context.WithTimeout(browserCtx, 5*time.Second)
	stopWatch := context.AfterFunc(runCtx, cancel)
	defer func() {
		stopWatch()
		cancel()
	}()
	ident, err := chromedp.Run(ctx, chromedp.Evaluate[CurrentUserIdentity](`(async () => {
		const out = { uid: '', loginname: '', phone: '', nick: '' };
		const merge = (u) => {
			if (!u || typeof u !== 'object') return;
			if (!out.uid && (u.id != null || u.uid != null)) out.uid = String(u.id != null ? u.id : u.uid).trim();
			if (!out.loginname && (u.loginname || u.loginName || u.account)) out.loginname = String(u.loginname || u.loginName || u.account).trim();
			if (!out.phone && u.phone) out.phone = String(u.phone).trim();
			if (!out.nick && u.nick) out.nick = String(u.nick).trim();
		};
		try {
			const app = document.querySelector('#app');
			const rootVue = app && app.__vue__;
			const stUser = rootVue && rootVue.$store && rootVue.$store.state && rootVue.$store.state.User;
			if (stUser) {
				if (stUser.currUid != null && !out.uid) out.uid = String(stUser.currUid).trim();
				merge(stUser.currUser);
			}
		} catch (e) {}
		try {
			const nav = document.querySelector('.navbar');
			const navVue = nav && nav.__vue__;
			if (navVue) {
				merge(navVue.currUser);
				if (navVue.$store && navVue.$store.state && navVue.$store.state.User) {
					merge(navVue.$store.state.User.currUser);
				}
			}
		} catch (e) {}
		if (!out.loginname || !out.nick) {
			try {
				const ctrl = new AbortController();
				const tid = setTimeout(() => ctrl.abort(), 3200);
				try {
					const headers = {};
					try {
						const tk = localStorage.getItem('tio_token');
						if (tk) headers.token = tk;
					} catch (e) {}
					const resp = await fetch('/mytio/user/curr.tio_x?appid=1', {
						method: 'GET',
						headers,
						credentials: 'include',
						signal: ctrl.signal
					});
					if (resp.ok) {
						const data = await resp.json();
						if (data && data.ok && data.data) merge(data.data);
					}
				} finally {
					clearTimeout(tid);
				}
			} catch (e) {}
		}
		return out;
	})()`, chromedp.EvalAwaitPromise))
	if err != nil {
		return CurrentUserIdentity{}
	}
	ident.UID = strings.TrimSpace(ident.UID)
	ident.LoginName = strings.TrimSpace(ident.LoginName)
	ident.Phone = strings.TrimSpace(ident.Phone)
	ident.Nick = strings.TrimSpace(ident.Nick)
	return ident
}

func (b *Bot) isBrowserOnHome(browserCtx context.Context) bool {
	ctx, cancel := context.WithTimeout(browserCtx, 4*time.Second)
	defer cancel()
	home, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`!!(document.querySelector('#tioim-chat-list') || document.querySelector('.navbar'))`))
	return err == nil && home
}

func (b *Bot) clearTargetSessionAndNavigate(runCtx, browserCtx context.Context, targetURL string) error {
	stepCtx := func(timeout time.Duration) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithTimeout(browserCtx, timeout)
		stopWatch := context.AfterFunc(runCtx, cancel)
		return ctx, func() {
			stopWatch()
			cancel()
		}
	}
	{
		ctx, cancel := stepCtx(12 * time.Second)
		_ = chromedp.Do(ctx, clearCookiesAction())
		_ = chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](`try { localStorage.clear(); sessionStorage.clear(); } catch(e){}`))
		cancel()
	}
	b.mu.Lock()
	b.loggedInAccount = ""
	b.mu.Unlock()

	{
		ctx, cancel := stepCtx(25 * time.Second)
		err := chromedp.Do(ctx, chromedp.Navigate(targetURL))
		cancel()
		if err != nil {
			return fmt.Errorf("打开登录页失败: %w", err)
		}
		b.Viewport.SetCurrentURL(targetURL)
	}
	{
		ctx, cancel := stepCtx(12 * time.Second)
		_ = chromedp.Do(ctx,
			chromedp.Evaluate[chromedp.Void](`try { localStorage.removeItem('tio_token'); localStorage.clear(); sessionStorage.clear(); } catch(e){}`),
			chromedp.Navigate(targetURL),
		)
		cancel()
	}
	return nil
}

// EnsureAccountLoggedIn ensures the embedded Chrome browser is logged into acc (if non-empty) or any account (if acc.Account is blank).
// - When acc.Account is non-empty and the browser is already logged into that exact account, it reuses the session without kicking/relogging (switched=false).
// - When already logged into a DIFFERENT account and allowSwitch==false, it preserves that session undisturbed (used by read-only ScanNow).
// - When not logged in, or logged into a different account with allowSwitch==true, it automatically logs into acc and returns switched=true.
func (b *Bot) EnsureAccountLoggedIn(
	runCtx context.Context,
	cfg Config,
	acc AccountCred,
	allowSwitch bool,
	onProgress func(string),
	onVerifyOpen func(),
) (context.Context, CurrentUserIdentity, bool, error) {
	notify := func(msg string) {
		if onProgress != nil && msg != "" {
			onProgress(msg)
		}
	}
	browserCtx, _, err := b.ensureBrowser(cfg, false)
	if err != nil {
		return nil, CurrentUserIdentity{}, false, err
	}

	targetAcc := strings.TrimSpace(acc.Account)
	alreadyHome := b.isBrowserOnHome(browserCtx)
	if alreadyHome {
		ident := b.fetchCurrentUserIdentity(runCtx, browserCtx)
		if targetAcc == "" {
			return browserCtx, ident, false, nil
		}
		b.mu.Lock()
		cachedAcc := strings.TrimSpace(b.loggedInAccount)
		b.mu.Unlock()
		sameAccount := ident.MatchesAccount(targetAcc) ||
			(ident.LoginName == "" && ident.Phone == "" && cachedAcc != "" && strings.EqualFold(cachedAcc, targetAcc))
		if sameAccount {
			b.mu.Lock()
			b.loggedInAccount = targetAcc
			b.mu.Unlock()
			if ident.LoginName == "" {
				ident.LoginName = targetAcc
			}
			return browserCtx, ident, false, nil
		}
		if !allowSwitch {
			return browserCtx, ident, false, nil
		}
		if acc.Password == "" {
			return nil, CurrentUserIdentity{}, false, errors.New("已填写指定客服账号，请同时填写登录密码后再切换登录")
		}
		b.Log("info", "🤖 左屏当前登录的并非指定客服号（当前：%s），正在清空旧会话并切换至 %s...", ident.DisplayAccount(cachedAcc), targetAcc)
		notify("正在清空旧账号会话，切换到指定客服号 " + targetAcc + "...")
		if err := b.clearTargetSessionAndNavigate(runCtx, browserCtx, cfg.URL); err != nil {
			return nil, CurrentUserIdentity{}, false, err
		}
	} else {
		if targetAcc == "" {
			return nil, CurrentUserIdentity{}, false, errors.New("左侧浏览器尚未登录目标 IM 账号，请先在左屏手动登录，或在「① 红点监听与模式」填写指定客服账号和密码自动登录")
		}
		if acc.Password == "" {
			return nil, CurrentUserIdentity{}, false, errors.New("已填写指定客服账号，请同时填写登录密码后再自动登录")
		}
		notify("正在打开登录页并自动登录客服号 " + targetAcc + "...")
		// Check whether we are already sitting on the target login form; navigate otherwise.
		checkCtx, cancel := context.WithTimeout(browserCtx, 4*time.Second)
		onLoginForm, _ := chromedp.Run(checkCtx, chromedp.Evaluate[bool](`!!(document.querySelector('.user-form input[placeholder="请输入手机号或账号"]') || document.querySelector('.user-form input[type="password"]'))`))
		cancel()
		if !onLoginForm {
			navCtx, navCancel := context.WithTimeout(browserCtx, 25*time.Second)
			stopNav := context.AfterFunc(runCtx, navCancel)
			navErr := chromedp.Do(navCtx, chromedp.Navigate(cfg.URL))
			stopNav()
			navCancel()
			if navErr != nil {
				return nil, CurrentUserIdentity{}, false, fmt.Errorf("打开目标网址失败: %w", navErr)
			}
			b.Viewport.SetCurrentURL(cfg.URL)
		}
	}

	pageState, err := b.waitPageState(runCtx, browserCtx, 25*time.Second)
	if err != nil {
		return nil, CurrentUserIdentity{}, false, err
	}
	if pageState == "home" {
		ident := b.fetchCurrentUserIdentity(runCtx, browserCtx)
		b.mu.Lock()
		cachedAcc := strings.TrimSpace(b.loggedInAccount)
		b.mu.Unlock()
		if ident.MatchesAccount(targetAcc) || (ident.LoginName == "" && ident.Phone == "" && strings.EqualFold(cachedAcc, targetAcc)) {
			b.mu.Lock()
			b.loggedInAccount = targetAcc
			b.mu.Unlock()
			if ident.LoginName == "" {
				ident.LoginName = targetAcc
			}
			return browserCtx, ident, false, nil
		}
		// Site auto-restored a different account from cookie/storage; force clean logout & login.
		notify("检测到旧会话残留，正在强制清理并登录客服号 " + targetAcc + "...")
		if err := b.clearTargetSessionAndNavigate(runCtx, browserCtx, cfg.URL); err != nil {
			return nil, CurrentUserIdentity{}, false, err
		}
		pageState, err = b.waitPageState(runCtx, browserCtx, 25*time.Second)
		if err != nil {
			return nil, CurrentUserIdentity{}, false, err
		}
	}

	if pageState == "login" {
		notify("正在自动输入客服账号 " + targetAcc + " 与密码登录...")
		if err := b.performLoginWithVerifyHook(runCtx, browserCtx, AccountCred{Account: targetAcc, Password: acc.Password}, cfg.RememberLogin, 180*time.Second, onVerifyOpen); err != nil {
			return nil, CurrentUserIdentity{}, false, err
		}
	}

	b.mu.Lock()
	b.loggedInAccount = targetAcc
	b.mu.Unlock()

	if !sleepCtx(runCtx, 1200*time.Millisecond) {
		return nil, CurrentUserIdentity{}, false, context.Canceled
	}
	b.Viewport.PushSnapshotFrame(browserCtx)
	ident := b.fetchCurrentUserIdentity(runCtx, browserCtx)
	if ident.LoginName == "" {
		ident.LoginName = targetAcc
	}
	return browserCtx, ident, true, nil
}

func (b *Bot) waitPageState(runCtx, browserCtx context.Context, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if runCtx.Err() != nil {
			return "", context.Canceled
		}
		ctx, cancel := context.WithTimeout(browserCtx, 4*time.Second)
		state, err := chromedp.Run(ctx, chromedp.Evaluate[string](`(() => {
			if (document.querySelector('#tioim-chat-list') || document.querySelector('.navbar')) return 'home';
			if (document.querySelector('.user-form input[placeholder="请输入手机号或账号"]') || document.querySelector('.user-form input[type="password"]')) return 'login';
			return 'loading';
		})()`))
		cancel()
		if err == nil && (state == "home" || state == "login") {
			return state, nil
		}
		if !sleepCtx(runCtx, 450*time.Millisecond) {
			return "", context.Canceled
		}
	}
	return "", errors.New("等待页面加载超时，请检查网络或目标网址是否正确")
}

func (b *Bot) performLogin(runCtx, browserCtx context.Context, acc AccountCred, remember bool) error {
	return b.performLoginWithVerifyHook(runCtx, browserCtx, acc, remember, 90*time.Second, func() {
		b.setStatus(func(s *BotStatus) {
			s.State = "waiting_verify"
			s.StateText = "请在左侧浏览器画面中手动完成安全验证..."
		})
		b.Log("warn", "检测到安全验证弹窗，请直接在左侧可视化浏览器中手动完成验证，完成后将自动继续...")
	})
}

func (b *Bot) performLoginWithVerifyHook(
	runCtx, browserCtx context.Context,
	acc AccountCred,
	remember bool,
	verifyTimeout time.Duration,
	onVerifyOpen func(),
) error {
	b.Log("info", "已到达登录页，自动输入账号: %s", acc.Account)

	{
		ctx, cancel := context.WithTimeout(browserCtx, 5*time.Second)
		_ = chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](`(() => {
			const tabs = document.querySelectorAll('#tab li');
			for (const li of tabs) {
				if ((li.innerText || '').includes('密码登录') && !li.classList.contains('form-tab-active')) {
					li.click();
				}
			}
		})()`))
		cancel()
	}

	if !sleepCtx(runCtx, 250*time.Millisecond) {
		return context.Canceled
	}

	accountSel := `.user-form input[placeholder="请输入手机号或账号"]`
	passwordSel := `.user-form input[placeholder="请输入登录密码"]`

	if err := b.fillVueInput(runCtx, browserCtx, accountSel, acc.Account); err != nil {
		return fmt.Errorf("输入账号失败: %w", err)
	}
	b.Log("info", "已自动输入账号: %s", acc.Account)

	if !sleepCtx(runCtx, 250*time.Millisecond) {
		return context.Canceled
	}

	if err := b.fillVueInput(runCtx, browserCtx, passwordSel, acc.Password); err != nil {
		return fmt.Errorf("输入密码失败: %w", err)
	}
	b.Log("info", "已自动输入密码")

	if remember {
		ctx, cancel := context.WithTimeout(browserCtx, 5*time.Second)
		_ = chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](`(() => {
			const cb = document.querySelector('.user-form .el-checkbox');
			if (cb && !cb.classList.contains('is-checked')) {
				cb.click();
			}
		})()`))
		cancel()
	}

	if !sleepCtx(runCtx, 300*time.Millisecond) {
		return context.Canceled
	}

	b.Log("info", "正在点击登录按钮...")
	{
		ctx, cancel := context.WithTimeout(browserCtx, 10*time.Second)
		err := chromedp.Do(ctx, chromedp.Click(chromedp.CSS(`.user-form button.primarybtn.bigbtn`)))
		cancel()
		if err != nil {
			return fmt.Errorf("点击登录按钮失败: %w", err)
		}
	}

	type loginPoll struct {
		Home       bool   `json:"home"`
		VerifyOpen bool   `json:"verify_open"`
		ErrorMsg   string `json:"error_msg"`
		Path       string `json:"path"`
	}

	if verifyTimeout <= 0 {
		verifyTimeout = 90 * time.Second
	}
	deadline := time.Now().Add(verifyTimeout)
	notifiedVerify := false
	for time.Now().Before(deadline) {
		if runCtx.Err() != nil {
			return context.Canceled
		}
		ctx, cancel := context.WithTimeout(browserCtx, 5*time.Second)
		res, err := chromedp.Run(ctx, chromedp.Evaluate[loginPoll](`(() => {
			const home = !!(document.querySelector('#tioim-chat-list') || document.querySelector('.navbar'));
			const vb = document.querySelector('.verifybox');
			const verifyOpen = !!(vb && vb.offsetParent !== null);
			let errText = '';
			const botErr = document.querySelector('.bot-group span');
			if (botErr && botErr.innerText.trim()) errText = botErr.innerText.trim();
			const toast = document.querySelector('.vl-notify-msg, .vl-notify-content, .el-message--error .el-message__content, .el-message__content');
			if (!errText && toast && toast.innerText.trim()) {
				const t = toast.innerText.trim();
				if (t.includes('错误') || t.includes('失败') || t.includes('不存在') || t.includes('密码') || t.includes('异常') || t.includes('禁用')) {
					errText = t;
				}
			}
			return { home, verify_open: verifyOpen, error_msg: errText, path: location.pathname };
		})()`))
		cancel()

		if err == nil {
			if res.Home {
				b.Log("ok", "账号 %s 登录成功！", acc.Account)
				return nil
			}
			if res.VerifyOpen && !notifiedVerify {
				notifiedVerify = true
				if onVerifyOpen != nil {
					onVerifyOpen()
				}
			}
			if res.ErrorMsg != "" {
				return fmt.Errorf("网站提示登录失败: %s", res.ErrorMsg)
			}
		}

		if !sleepCtx(runCtx, 400*time.Millisecond) {
			return context.Canceled
		}
	}
	return errors.New("等待登录完成超时，请检查账号密码是否正确")
}

func (b *Bot) fillVueInput(runCtx, browserCtx context.Context, selector, value string) error {
	if runCtx.Err() != nil {
		return context.Canceled
	}
	ctx, cancel := context.WithTimeout(browserCtx, 10*time.Second)
	defer cancel()

	clearJS := fmt.Sprintf(`(() => {
		const el = document.querySelector(%q);
		if (!el) return false;
		el.focus();
		const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value').set;
		setter.call(el, '');
		el.dispatchEvent(new Event('input', { bubbles: true }));
		return true;
	})()`, selector)

	found, err := chromedp.Run(ctx, chromedp.Evaluate[bool](clearJS))
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("未找到输入框: %s", selector)
	}

	if err := chromedp.Do(ctx, chromedp.SendKeys(chromedp.CSS(selector), value)); err != nil {
		return err
	}

	verifyJS := fmt.Sprintf(`((expected) => {
		const el = document.querySelector(%q);
		if (!el) return '';
		if (el.value !== expected) {
			const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value').set;
			setter.call(el, expected);
			el.dispatchEvent(new Event('input', { bubbles: true }));
			el.dispatchEvent(new Event('change', { bubbles: true }));
		}
		return el.value;
	})(%q)`, selector, value)

	actual, err := chromedp.Run(ctx, chromedp.Evaluate[string](verifyJS))
	if err != nil {
		return err
	}
	if actual != value {
		return fmt.Errorf("输入框内容校验不一致")
	}
	return nil
}

// openGroupByID executes: Click "+" -> Click "加好友/群" -> Input groupID -> Click "查找" ->
// Click "查看" (or if not yet in the group, Click "加群" -> "确定申请" -> close modal -> enter group) -> Wait for #chat-editor.
func (b *Bot) openGroupByID(runCtx, browserCtx context.Context, groupID string) (string, error) {
	b.Log("info", "开始按群号查找流程，目标群号: %s", groupID)
	prevChat := b.readActiveChatName(browserCtx)

	{
		ctx, cancel := context.WithTimeout(browserCtx, 4*time.Second)
		_ = chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](`(() => {
			const closeAdd = document.querySelector('.modelbody.addfriend .iconIMweb_cancel_cancel');
			if (closeAdd) closeAdd.click();
			const closeSearch = document.querySelector('.hide-search-icon');
			if (closeSearch) closeSearch.click();
		})()`))
		cancel()
	}
	if !sleepCtx(runCtx, 250*time.Millisecond) {
		return "", context.Canceled
	}

	b.Log("info", "正在点击页面「+」号按钮...")
	{
		ctx, cancel := context.WithTimeout(browserCtx, 8*time.Second)
		clicked, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
			const plus = document.querySelector('.search-in i.iconIMweb_add.addicon') || document.querySelector('i.iconIMweb_add');
			if (!plus) return false;
			plus.click();
			return true;
		})()`))
		cancel()
		if err != nil || !clicked {
			return "", errors.New("未找到界面上的「+」号按钮")
		}
	}

	if !sleepCtx(runCtx, 400*time.Millisecond) {
		return "", context.Canceled
	}

	b.Log("info", "正在点击「加好友/群」...")
	{
		ctx, cancel := context.WithTimeout(browserCtx, 8*time.Second)
		clicked, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
			const items = Array.from(document.querySelectorAll('.search-in .more-oper li.more-item, .more-oper li.more-item'));
			for (const li of items) {
				const txt = (li.innerText || '').trim();
				if (txt.includes('加好友/群') || txt.includes('添加好友/群') || li.querySelector('.iconIMweb_addfriends')) {
					li.click();
					return true;
				}
			}
			return false;
		})()`))
		cancel()
		if err != nil || !clicked {
			return "", errors.New("点击「+」后未找到「加好友/群」菜单项")
		}
	}

	inputSel := `.modelbody.addfriend input[placeholder="请输入手机号、账号、群号"]`
	dialogReady := false
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if runCtx.Err() != nil {
			return "", context.Canceled
		}
		ctx, cancel := context.WithTimeout(browserCtx, 3*time.Second)
		ok, _ := chromedp.Run(ctx, chromedp.Evaluate[bool](fmt.Sprintf(`!!document.querySelector(%q)`, inputSel)))
		cancel()
		if ok {
			dialogReady = true
			break
		}
		if !sleepCtx(runCtx, 200*time.Millisecond) {
			return "", context.Canceled
		}
	}
	if !dialogReady {
		inputSel = `.modelbody.addfriend .search-input input`
		ctx, cancel := context.WithTimeout(browserCtx, 3*time.Second)
		ok, _ := chromedp.Run(ctx, chromedp.Evaluate[bool](fmt.Sprintf(`!!document.querySelector(%q)`, inputSel)))
		cancel()
		if !ok {
			return "", errors.New("未弹出「加好友/群」搜索窗口")
		}
	}

	if err := b.fillVueInput(runCtx, browserCtx, inputSel, groupID); err != nil {
		return "", fmt.Errorf("输入群号失败: %w", err)
	}
	b.Log("info", "已自动输入群号: %s", groupID)

	if !sleepCtx(runCtx, 250*time.Millisecond) {
		return "", context.Canceled
	}

	b.Log("info", "正在点击「查找」按钮...")
	{
		ctx, cancel := context.WithTimeout(browserCtx, 8*time.Second)
		clicked, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
			const btn = document.querySelector('.modelbody.addfriend .user-search button.primarybtn');
			if (!btn) return false;
			btn.click();
			return true;
		})()`))
		cancel()
		if err != nil || !clicked {
			return "", errors.New("未找到「查找」按钮")
		}
	}

	type lookupRes struct {
		Status   string `json:"status"`
		Name     string `json:"name"`
		BtnLabel string `json:"btn_label"`
		Toast    string `json:"toast"`
	}

	searchDeadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(searchDeadline) {
		if runCtx.Err() != nil {
			return "", context.Canceled
		}
		ctx, cancel := context.WithTimeout(browserCtx, 4*time.Second)
		res, err := chromedp.Run(ctx, chromedp.Evaluate[lookupRes](`(() => {
			const list = document.querySelector('#searchUserList');
			const toasts = Array.from(document.querySelectorAll('.vl-notify-msg, .vl-notify-content, .el-message__content'))
				.map(el => (el.innerText || '').trim()).filter(Boolean);
			const toast = toasts.length ? toasts[toasts.length - 1] : '';
			if (list && list.querySelector('.search-nouser')) {
				return { status: 'not_found', name: '', btn_label: '', toast };
			}
			const rows = list ? Array.from(list.querySelectorAll('li.search-row')) : [];
			if (rows.length > 0) {
				// Priority 1: Already in group -> click "查看"
				for (const row of rows) {
					const btn = row.querySelector('.apply-add');
					const nickEl = row.querySelector('.search-nick');
					const label = btn ? (btn.innerText || '').trim() : '';
					const nick = nickEl ? (nickEl.innerText || '').trim() : '';
					if (btn && label === '查看') {
						btn.click();
						return { status: 'clicked_view', name: nick, btn_label: label, toast };
					}
				}
				// Priority 2: Not in group yet -> click "加群"
				for (const row of rows) {
					const btn = row.querySelector('.apply-add');
					const nickEl = row.querySelector('.search-nick');
					const label = btn ? (btn.innerText || '').trim() : '';
					const nick = nickEl ? (nickEl.innerText || '').trim() : '';
					if (btn && (label === '加群' || (label.includes('加群') && !label.includes('已加群')))) {
						btn.click();
						return { status: 'clicked_join', name: nick, btn_label: label, toast };
					}
				}
				const first = rows[0];
				const btn = first.querySelector('.apply-add');
				const nickEl = first.querySelector('.search-nick');
				return {
					status: 'other_action',
					name: nickEl ? (nickEl.innerText || '').trim() : '',
					btn_label: btn ? (btn.innerText || '').trim() : '',
					toast
				};
			}
			if (toast && (toast.includes('不存在') || toast.includes('失败') || toast.includes('错误') || toast.includes('没有找到') || toast.includes('异常'))) {
				return { status: 'toast_err', name: '', btn_label: '', toast };
			}
			return { status: 'pending', name: '', btn_label: '', toast: '' };
		})()`))
		cancel()

		if err == nil {
			switch res.Status {
			case "not_found":
				return "", fmt.Errorf("未查找到群号 %s", groupID)
			case "toast_err":
				return "", fmt.Errorf("查找群号 %s 失败（%s）", groupID, res.Toast)
			case "clicked_view":
				b.Log("ok", "已查找到群聊「%s」并点击「查看」", res.Name)
				return b.waitGroupChatReady(runCtx, browserCtx, groupID, res.Name, prevChat, 10*time.Second)
			case "clicked_join":
				b.Log("info", "群聊「%s」未显示「查看」（当前账号未进群），已自动点击「%s」...", res.Name, res.BtnLabel)
				return b.completeJoinGroup(runCtx, browserCtx, groupID, res.Name, prevChat)
			case "other_action":
				return "", fmt.Errorf("搜索结果「%s」右侧按钮为「%s」（非「查看」或「加群」）", res.Name, res.BtnLabel)
			}
		}

		if !sleepCtx(runCtx, 200*time.Millisecond) {
			return "", context.Canceled
		}
	}

	return "", fmt.Errorf("查找群号 %s 超时", groupID)
}

func (b *Bot) closeAddFriendDialog(browserCtx context.Context) {
	ctx, cancel := context.WithTimeout(browserCtx, 3*time.Second)
	defer cancel()
	_ = chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](`(() => {
		const closeAdd = document.querySelector('.modelbody.addfriend .iconIMweb_cancel_cancel');
		if (closeAdd) closeAdd.click();
	})()`))
}

// waitGroupChatReady waits until #chat-editor is visible and active chat has switched to the target group.
func (b *Bot) waitGroupChatReady(runCtx, browserCtx context.Context, groupID, groupName, prevChat string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	needSwitch := prevChat != "" && groupName != "" && !strings.Contains(prevChat, groupName) && !strings.Contains(groupName, prevChat)
	var switchedCheckedAt time.Time

	for time.Now().Before(deadline) {
		if runCtx.Err() != nil {
			return "", context.Canceled
		}
		ctx, cancel := context.WithTimeout(browserCtx, 3*time.Second)
		ready, _ := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
			const ed = document.querySelector('#chat-editor');
			return !!(ed && ed.offsetParent !== null);
		})()`))
		cancel()

		if ready {
			active := b.readActiveChatName(browserCtx)
			if !needSwitch || (active != "" && active != prevChat) || (groupName != "" && strings.Contains(active, groupName)) {
				if active == "" {
					active = groupName
				}
				if active == "" {
					active = "群 " + groupID
				}
				return active, nil
			}
			// Give async chatActChat up to 3.5s to switch away from prevChat before accepting
			if switchedCheckedAt.IsZero() {
				switchedCheckedAt = time.Now()
			} else if time.Since(switchedCheckedAt) >= 3500*time.Millisecond {
				break
			}
		}
		if !sleepCtx(runCtx, 200*time.Millisecond) {
			return "", context.Canceled
		}
	}
	return "", fmt.Errorf("聊天输入栏未切换到目标群「%s」（群号 %s）", groupName, groupID)
}

// completeJoinGroup handles the TioIM flow after clicking "加群":
// 1) Clicks "确定申请" in the "加群申请" modal (auto-fills a greeting if backend requires a reason).
// 2) Detects "加入成功" -> closes leftover .modelbody.addfriend dialog -> enters group chat ready to send.
// 3) Detects "申请成功" (group requires admin review) or failure toasts with clear error messages.
func (b *Bot) completeJoinGroup(runCtx, browserCtx context.Context, groupID, groupName, prevChat string) (string, error) {
	displayName := groupName
	if displayName == "" {
		displayName = "群 " + groupID
	}

	type joinPoll struct {
		ReviewOpen   bool     `json:"review_open"`
		ConfirmState string   `json:"confirm_state"` // none, clicked, disabled
		AddFriendUp  bool     `json:"add_friend_up"`
		HasViewBtn   bool     `json:"has_view_btn"`
		Toasts       []string `json:"toasts"`
		ActiveChat   string   `json:"active_chat"`
	}

	confirmClicked := false
	filledReason := false
	retriedSearch := false
	enteredAt := time.Now()
	var confirmClickedAt time.Time
	staleToasts := map[string]bool{}

	// Snapshot any pre-existing toasts so we don't misinterpret an older login/search toast.
	{
		ctx, cancel := context.WithTimeout(browserCtx, 2*time.Second)
		existing, _ := chromedp.Run(ctx, chromedp.Evaluate[[]string](`(() => {
			return Array.from(document.querySelectorAll('.vl-notify-msg, .vl-notify-content, .el-message__content'))
				.map(el => (el.innerText || '').trim()).filter(Boolean);
		})()`))
		cancel()
		for _, t := range existing {
			staleToasts[t] = true
		}
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if runCtx.Err() != nil {
			return "", context.Canceled
		}

		wantClickConfirm := !confirmClicked
		ctx, cancel := context.WithTimeout(browserCtx, 4*time.Second)
		st, err := chromedp.Run(ctx, chromedp.Evaluate[joinPoll](fmt.Sprintf(`((wantClick) => {
			const bodies = Array.from(document.querySelectorAll('.modelbody'));
			const reviewModal = bodies.find(el => {
				if (el.classList.contains('addfriend')) return false;
				const title = el.querySelector('.maintitle');
				return title && ((title.innerText || '').includes('加群申请') || (title.innerText || '').includes('进群'));
			});
			let confirmState = 'none';
			if (reviewModal) {
				const btns = Array.from(reviewModal.querySelectorAll('button.primarybtn'));
				const confirmBtn = btns.find(b => !b.classList.contains('default') && ((b.innerText || '').includes('确定') || (b.innerText || '').includes('申请')));
				if (confirmBtn) {
					if (confirmBtn.disabled) {
						confirmState = 'disabled';
					} else if (wantClick) {
						confirmBtn.click();
						confirmState = 'clicked';
					}
				}
			}
			const addFriendUp = !!document.querySelector('.modelbody.addfriend');
			let hasViewBtn = false;
			if (addFriendUp) {
				const btns = Array.from(document.querySelectorAll('#searchUserList li.search-row .apply-add'));
				hasViewBtn = btns.some(b => (b.innerText || '').trim() === '查看');
			}
			const toasts = Array.from(document.querySelectorAll('.vl-notify-msg, .vl-notify-content, .el-message__content'))
				.map(el => (el.innerText || '').trim()).filter(Boolean);
			const activeEl = document.querySelector('#tioim-chat-list .chat-col.active .chat-name')
				|| document.querySelector('.chat-top .chat-name, .msg-top .chat-name');
			const activeChat = activeEl ? (activeEl.innerText || '').trim() : '';
			return {
				review_open: !!reviewModal,
				confirm_state: confirmState,
				add_friend_up: addFriendUp,
				has_view_btn: hasViewBtn,
				toasts,
				active_chat: activeChat
			};
		})(%t)`, wantClickConfirm)))
		cancel()

		if err == nil {
			if st.ConfirmState == "clicked" {
				confirmClicked = true
				confirmClickedAt = time.Now()
				b.Log("info", "已弹出「加群申请」确认框，已自动点击「确定申请」，等待加入群聊「%s」...", displayName)
			}

			// Evaluate newly appeared toasts (plus always recognize "加入成功" / "申请成功")
			for _, toast := range st.Toasts {
				if strings.Contains(toast, "加入成功") {
					b.Log("ok", "已成功自动加入群聊「%s」，正在进入群聊准备发言...", displayName)
					b.closeAddFriendDialog(browserCtx)
					if !sleepCtx(runCtx, 500*time.Millisecond) {
						return "", context.Canceled
					}
					if active, werr := b.waitGroupChatReady(runCtx, browserCtx, groupID, groupName, prevChat, 6*time.Second); werr == nil {
						return active, nil
					}
					// Fallback if searchLiClick didn't auto-switch chats: open by group name from chat list/search
					if groupName != "" {
						if active, oerr := b.openTargetChat(runCtx, browserCtx, groupName); oerr == nil {
							return active, nil
						}
					}
					return "", fmt.Errorf("已加入群「%s」，但未能自动切换到该群聊输入栏", displayName)
				}

				if strings.Contains(toast, "申请成功") {
					b.closeAddFriendDialog(browserCtx)
					return "", fmt.Errorf("群「%s」开启了入群审核，已自动提交加群申请（需等待管理员通过后才能发言）", displayName)
				}

				if staleToasts[toast] {
					continue
				}

				// If backend asks for a join reason while review modal is open, auto-fill and re-submit once
				if strings.Contains(toast, "理由") && st.ReviewOpen && !filledReason {
					filledReason = true
					b.Log("info", "检测到需要填写进群理由，正在自动填入并重新提交...")
					_ = b.fillVueInput(runCtx, browserCtx, `.modelbody input[placeholder*="理由"]`, "你好")
					confirmClicked = false
					staleToasts[toast] = true
					break
				}

				// Already in group -> re-search or open directly
				if strings.Contains(toast, "已在群") || strings.Contains(toast, "已加入") || strings.Contains(toast, "已经是群成员") {
					b.Log("info", "提示「%s」，正在直接打开群聊「%s」...", toast, displayName)
					b.closeAddFriendDialog(browserCtx)
					if groupName != "" {
						if active, oerr := b.openTargetChat(runCtx, browserCtx, groupName); oerr == nil {
							return active, nil
						}
					}
				}

				// Definite error toast from applyJoinGroup
				if !st.ReviewOpen && (strings.Contains(toast, "失败") || strings.Contains(toast, "禁止") ||
					strings.Contains(toast, "拒绝") || strings.Contains(toast, "上限") ||
					strings.Contains(toast, "已满") || strings.Contains(toast, "不能") ||
					strings.Contains(toast, "不允许") || strings.Contains(toast, "黑名单") ||
					strings.Contains(toast, "频繁") || strings.Contains(toast, "错误") ||
					strings.Contains(toast, "异常") || strings.Contains(toast, "不存在")) {
					b.closeAddFriendDialog(browserCtx)
					return "", fmt.Errorf("自动加群「%s」失败（%s）", displayName, toast)
				}
			}

			// Fast-toast fallback: if "加入成功" toast vanished before our poll saw it,
			// detect that the review dialog closed AND active chat already switched to the target group.
			readyForSwitchFallback := (confirmClicked && time.Since(confirmClickedAt) >= 400*time.Millisecond) ||
				(!confirmClicked && time.Since(enteredAt) >= 1200*time.Millisecond)
			chatSwitched := st.ActiveChat != "" &&
				((prevChat != "" && st.ActiveChat != prevChat) || (prevChat == "" && (groupName == "" || strings.Contains(st.ActiveChat, groupName))))
			if readyForSwitchFallback && !st.ReviewOpen && chatSwitched {
				b.Log("ok", "已自动加群并进入群聊「%s」", st.ActiveChat)
				b.closeAddFriendDialog(browserCtx)
				if !sleepCtx(runCtx, 300*time.Millisecond) {
					return "", context.Canceled
				}
				return b.waitGroupChatReady(runCtx, browserCtx, groupID, groupName, "", 6*time.Second)
			}

			// If the search list button turned into "查看" (or after 2.5s post-submit we re-click 查找), click "查看"
			if confirmClicked && !st.ReviewOpen && st.AddFriendUp {
				if st.HasViewBtn {
					ctx2, cancel2 := context.WithTimeout(browserCtx, 3*time.Second)
					_ = chromedp.Do(ctx2, chromedp.Evaluate[chromedp.Void](`(() => {
						const btns = Array.from(document.querySelectorAll('#searchUserList li.search-row .apply-add'));
						const v = btns.find(b => (b.innerText || '').trim() === '查看');
						if (v) v.click();
					})()`))
					cancel2()
					b.Log("ok", "加群后已检测到「查看」，正在进入群聊「%s」...", displayName)
					return b.waitGroupChatReady(runCtx, browserCtx, groupID, groupName, prevChat, 8*time.Second)
				}
				if !retriedSearch && time.Since(confirmClickedAt) >= 2500*time.Millisecond {
					retriedSearch = true
					ctx2, cancel2 := context.WithTimeout(browserCtx, 3*time.Second)
					_ = chromedp.Do(ctx2, chromedp.Evaluate[chromedp.Void](`(() => {
						const btn = document.querySelector('.modelbody.addfriend .user-search button.primarybtn');
						if (btn) btn.click();
					})()`))
					cancel2()
				}
			}
		}

		if !sleepCtx(runCtx, 200*time.Millisecond) {
			return "", context.Canceled
		}
	}

	b.closeAddFriendDialog(browserCtx)
	return "", fmt.Errorf("自动点击「加群」后等待进入群聊「%s」超时", displayName)
}

func isFavoritesTarget(target string) bool {
	t := strings.TrimSpace(target)
	return t == "" || t == "收藏夹" || t == "我的收藏" || t == "收藏"
}

func (b *Bot) openTargetChat(runCtx, browserCtx context.Context, target string) (string, error) {
	favMode := isFavoritesTarget(target)
	b.Log("info", "正在查找目标会话: %s", target)

	{
		js := fmt.Sprintf(`((target, favMode) => {
			const cols = Array.from(document.querySelectorAll('#tioim-chat-list .chat-col'));
			const getName = (el) => {
				const n = el.querySelector('.chat-name');
				return n ? (n.innerText || n.textContent || '').trim() : '';
			};
			for (const col of cols) {
				const name = getName(col);
				if (name === target || (favMode && (name === '我的收藏' || name === '收藏夹'))) {
					col.click();
					return name;
				}
			}
			for (const col of cols) {
				const name = getName(col);
				if ((target && name.includes(target)) || (favMode && name.includes('收藏'))) {
					col.click();
					return name;
				}
			}
			return '';
		})(%q, %t)`, target, favMode)

		ctx, cancel := context.WithTimeout(browserCtx, 6*time.Second)
		matchedName, _ := chromedp.Run(ctx, chromedp.Evaluate[string](js))
		cancel()

		if matchedName != "" {
			b.Log("info", "在会话列表中找到并点击了「%s」", matchedName)
			if b.waitChatEditor(runCtx, browserCtx, 8*time.Second) {
				return matchedName, nil
			}
		}
	}

	if favMode {
		b.Log("info", "正在通过左上角头像 ->「发消息」打开我的收藏会话...")
		ctx, cancel := context.WithTimeout(browserCtx, 10*time.Second)
		avatarClicked, _ := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
			const av = document.querySelector('.navbar .nav-top .user-avatar') || document.querySelector('.navbar .nav-top .el-image');
			if (!av) return false;
			av.click();
			return true;
		})()`))
		cancel()

		if avatarClicked {
			if !sleepCtx(runCtx, 700*time.Millisecond) {
				return "", context.Canceled
			}
			ctx2, cancel2 := context.WithTimeout(browserCtx, 8*time.Second)
			sendBtnClicked, _ := chromedp.Run(ctx2, chromedp.Evaluate[bool](`(() => {
				const btns = Array.from(document.querySelectorAll('.info-group-btn button'));
				for (const btn of btns) {
					if ((btn.innerText || '').includes('发消息')) {
						btn.click();
						return true;
					}
				}
				return false;
			})()`))
			cancel2()

			if sendBtnClicked && b.waitChatEditor(runCtx, browserCtx, 10*time.Second) {
				name := b.readActiveChatName(browserCtx)
				if name == "" {
					name = "我的收藏"
				}
				return name, nil
			}
		}
	}

	b.Log("info", "尝试通过搜索栏查找会话「%s」...", target)
	{
		searchTerm := target
		if favMode {
			searchTerm = "我的收藏"
		}
		ctx, cancel := context.WithTimeout(browserCtx, 8*time.Second)
		opened, _ := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
			const inp = document.querySelector('.search-ipt input[readonly]') || document.querySelector('.search-ipt input');
			if (!inp) return false;
			inp.click();
			return true;
		})()`))
		cancel()

		if opened {
			if !sleepCtx(runCtx, 450*time.Millisecond) {
				return "", context.Canceled
			}
			_ = b.fillVueInput(runCtx, browserCtx, `#list-search`, searchTerm)
			if !sleepCtx(runCtx, 1100*time.Millisecond) {
				return "", context.Canceled
			}

			ctx2, cancel2 := context.WithTimeout(browserCtx, 6*time.Second)
			clickedName, _ := chromedp.Run(ctx2, chromedp.Evaluate[string](fmt.Sprintf(`((term) => {
				const rows = Array.from(document.querySelectorAll('#search-mail-list li.trans-row'));
				for (const row of rows) {
					const n = row.querySelector('.row-name');
					const text = n ? (n.innerText || '').trim() : '';
					if (text === term || text.includes(term)) {
						row.click();
						return text;
					}
				}
				if (rows.length > 0) {
					const n = rows[0].querySelector('.row-name');
					const text = n ? (n.innerText || '').trim() : term;
					rows[0].click();
					return text;
				}
				return '';
			})(%q)`, searchTerm)))
			cancel2()

			if clickedName != "" && b.waitChatEditor(runCtx, browserCtx, 8*time.Second) {
				return clickedName, nil
			}
		}
	}

	return "", fmt.Errorf("未能打开目标会话「%s」", target)
}

func (b *Bot) waitChatEditor(runCtx, browserCtx context.Context, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if runCtx.Err() != nil {
			return false
		}
		ctx, cancel := context.WithTimeout(browserCtx, 3*time.Second)
		ready, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
			const ed = document.querySelector('#chat-editor');
			return !!(ed && ed.offsetParent !== null);
		})()`))
		cancel()
		if err == nil && ready {
			return true
		}
		if !sleepCtx(runCtx, 250*time.Millisecond) {
			return false
		}
	}
	return false
}

func (b *Bot) readActiveChatName(browserCtx context.Context) string {
	ctx, cancel := context.WithTimeout(browserCtx, 3*time.Second)
	defer cancel()
	name, _ := chromedp.Run(ctx, chromedp.Evaluate[string](`(() => {
		const active = document.querySelector('#tioim-chat-list .chat-col.active .chat-name');
		if (active && active.innerText.trim()) return active.innerText.trim();
		const hdr = document.querySelector('.chat-top .chat-name, .msg-top .chat-name, .chat-header .name');
		if (hdr && hdr.innerText.trim()) return hdr.innerText.trim();
		return '';
	})()`))
	return name
}

func (b *Bot) sendMessagesLoop(runCtx, browserCtx context.Context, cfg Config, accountName, accountNick string) (int, error) {
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	referrerPool := ParseNickPool(cfg.NickPoolText)
	newbiePool := ParseNickPool(cfg.NewbieNickPoolText)
	tiers := cfg.AmountTiers
	if len(tiers) == 0 {
		tiers = DefaultAmountTiers()
	}
	var activeTier AmountTier
	hasActiveTier := false
	rechargeOffset := 0
	rmbOffset := 0
	tierLogged := false
	sent := 0
	idx := 0

	for {
		if runCtx.Err() != nil {
			return sent, context.Canceled
		}

		var rawMsg string
		msgSlot := 0
		switch cfg.SendMode {
		case "once":
			if idx >= len(cfg.Messages) {
				return sent, nil
			}
			msgSlot = idx
			rawMsg = cfg.Messages[idx]
			idx++
		case "loop":
			msgSlot = idx % len(cfg.Messages)
			rawMsg = cfg.Messages[msgSlot]
			idx++
		case "random":
			msgSlot = rng.Intn(len(cfg.Messages))
			rawMsg = cfg.Messages[msgSlot]
		}

		// Pick a fresh random recharge/RMB tier at the start of each logical message block
		// (and resolve any multi-value random pools like RMB3 once) so split-by-line sends
		// keep 充值金额 + 人民币1 + 人民币2 + 人民币3 100% consistent.
		if cfg.AutoRandomAmount && len(tiers) > 0 && (!cfg.SplitByLine || msgSlot == 0 || !hasActiveTier) {
			activeTier = ResolveAmountTier(tiers[rng.Intn(len(tiers))], rng)
			hasActiveTier = true
			rechargeOffset = 0
			rmbOffset = 0
			tierLogged = false
		}

		// In loop/random mode, on subsequent logical rounds (sent > 0), also cycle the referrer
		// nickname from NickPoolText and rename the account before sending the next message.
		if sent > 0 && (cfg.SendMode == "loop" || cfg.SendMode == "random") && cfg.AutoChangeNick && len(referrerPool) > 0 {
			if !cfg.SplitByLine || msgSlot == 0 {
				if newNick, err := b.autoApplyNickBeforeChat(runCtx, browserCtx, referrerPool); err != nil {
					if errors.Is(err, context.Canceled) {
						return sent, context.Canceled
					}
					b.Log("warn", "循环修改推荐人昵称提示: %v（沿用当前昵称）", err)
				} else if newNick != "" {
					accountNick = newNick
					b.setStatus(func(s *BotStatus) { s.CurrentNick = accountNick })
				}
			}
		}

		var newbieNick string
		var newbieUsedIdx, newbieNextCur int
		var newbieWrapped, usedNewbiePool bool
		if cfg.AutoReplaceNewbie && len(newbiePool) > 0 && HasNewbieField(rawMsg) {
			b.mu.Lock()
			ncur := b.newbieNickCursor
			b.mu.Unlock()
			for tries := 0; tries < len(newbiePool); tries++ {
				cand, uIdx, nCur, wrap := PickCyclingNick(newbiePool, ncur)
				newbieNick, newbieUsedIdx, newbieNextCur, newbieWrapped = cand, uIdx, nCur, wrap
				if cand != "" && (!strings.EqualFold(cand, strings.TrimSpace(accountNick)) || len(newbiePool) == 1) {
					break
				}
				ncur = nCur
			}
			if newbieNick != "" {
				usedNewbiePool = true
			}
		}

		msg := RenderMessageTemplateWithNewbie(
			rawMsg,
			accountName,
			accountNick,
			newbieNick,
			time.Now().Format("15:04:05"),
			sent+1,
			cfg.AutoReplaceReferrer,
			cfg.AutoReplaceNewbie && usedNewbiePool,
		)

		if cfg.AutoRandomAmount && hasActiveTier && HasAmountFields(rawMsg) {
			var usedRecharge, usedRMB int
			beforeAmount := msg
			msg, usedRecharge, usedRMB = ApplyAmountTierWithOffsets(msg, activeTier, rechargeOffset, rmbOffset)
			rechargeOffset += usedRecharge
			rmbOffset += usedRMB
			if !tierLogged && (usedRecharge > 0 || usedRMB > 0 || msg != beforeAmount) {
				tierLogged = true
				if activeTier.RMB3 != "" {
					b.Log("info", "已随机匹配充值档位：充值金额 %s → 人民币 %s / %s / %s", activeTier.Recharge, activeTier.RMB1, activeTier.RMB2, activeTier.RMB3)
				} else {
					b.Log("info", "已随机匹配充值档位：充值金额 %s → 人民币 %s / %s", activeTier.Recharge, activeTier.RMB1, activeTier.RMB2)
				}
			}
		}

		if err := b.sendSingleMessage(runCtx, browserCtx, msg); err != nil {
			return sent, err
		}

		if usedNewbiePool {
			b.mu.Lock()
			b.newbieNickCursor = newbieNextCur
			b.mu.Unlock()
			b.notifyCursors()
			if newbieWrapped {
				b.Log("info", "已从新人昵称库调取新人昵称: %s（第 %d/%d 个，本轮已用完，下次自动从第 1 个循环）", newbieNick, newbieUsedIdx+1, len(newbiePool))
			} else {
				b.Log("info", "已从新人昵称库调取新人昵称: %s（第 %d/%d 个，自动循环）", newbieNick, newbieUsedIdx+1, len(newbiePool))
			}
		}

		sent++
		b.setStatus(func(s *BotStatus) { s.SentCount++ })
		preview := strings.ReplaceAll(msg, "\n", " ↵ ")
		b.Log("ok", "[%s(%s) 已粘贴发送 #%d] %s", accountName, accountNick, sent, preview)

		if cfg.SendMode == "once" && idx >= len(cfg.Messages) {
			return sent, nil
		}
		if cfg.MaxCount > 0 && sent >= cfg.MaxCount {
			b.Log("info", "当前账号已达单号发送条数上限 (%d 条)", cfg.MaxCount)
			return sent, nil
		}

		delaySec := cfg.IntervalMin
		if cfg.IntervalMax > cfg.IntervalMin {
			delaySec = cfg.IntervalMin + rng.Float64()*(cfg.IntervalMax-cfg.IntervalMin)
		}
		b.Log("info", "等待 %.1f 秒后发送下一条...", delaySec)
		if !sleepCtx(runCtx, time.Duration(delaySec*float64(time.Second))) {
			return sent, context.Canceled
		}
	}
}

func (b *Bot) sendSingleMessage(runCtx, browserCtx context.Context, msg string) error {
	type stepRes struct {
		OK     bool   `json:"ok"`
		Reason string `json:"reason"`
	}
	type checkRes struct {
		Remaining string `json:"remaining"`
		Toast     string `json:"toast"`
	}

	for attempt := 1; attempt <= 2; attempt++ {
		if runCtx.Err() != nil {
			return context.Canceled
		}

		// Step 1: Visibly paste built-in text into #chat-editor so user sees it appear in the left Chrome browser
		ctxPaste, cancelPaste := context.WithTimeout(browserCtx, 10*time.Second)
		pasteRes, err := chromedp.Run(ctxPaste, chromedp.Evaluate[stepRes](fmt.Sprintf(`((text) => {
			const ed = document.querySelector('#chat-editor');
			if (!ed || ed.offsetParent === null) {
				return { ok: false, reason: '聊天输入框不可见，请确认会话已打开' };
			}
			ed.focus();
			ed.innerHTML = '';
			const lines = text.split(/\r?\n/);
			lines.forEach((line, i) => {
				if (i > 0) ed.appendChild(document.createElement('br'));
				ed.appendChild(document.createTextNode(line));
			});
			ed.dispatchEvent(new Event('input', { bubbles: true }));
			return { ok: true, reason: '' };
		})(%q)`, msg)))
		cancelPaste()

		if err != nil {
			return fmt.Errorf("粘贴文本异常: %w", err)
		}
		if !pasteRes.OK {
			return errors.New(pasteRes.Reason)
		}

		// Short visible beat so the user clearly sees the custom text pasted in the left browser before Send
		if !sleepCtx(runCtx, 280*time.Millisecond) {
			return context.Canceled
		}

		// Step 2: Click Send button
		ctxSend, cancelSend := context.WithTimeout(browserCtx, 10*time.Second)
		sendRes, err := chromedp.Run(ctxSend, chromedp.Evaluate[stepRes](`(() => {
			const btn = document.querySelector('.chat-send-bot button.primarybtn');
			if (!btn) {
				return { ok: false, reason: '未找到发送按钮' };
			}
			btn.click();
			return { ok: true, reason: '' };
		})()`))
		cancelSend()

		if err != nil {
			return fmt.Errorf("点击发送按钮异常: %w", err)
		}
		if !sendRes.OK {
			return errors.New(sendRes.Reason)
		}

		if !sleepCtx(runCtx, 500*time.Millisecond) {
			return context.Canceled
		}

		ctx2, cancel2 := context.WithTimeout(browserCtx, 5*time.Second)
		check, _ := chromedp.Run(ctx2, chromedp.Evaluate[checkRes](`(() => {
			const ed = document.querySelector('#chat-editor');
			const toast = document.querySelector('.vl-notify-msg, .vl-notify-content, .el-message__content');
			return {
				remaining: ed ? (ed.innerText || '').trim() : '',
				toast: toast ? (toast.innerText || '').trim() : ''
			};
		})()`))
		cancel2()

		if strings.Contains(check.Toast, "太快") {
			b.Log("warn", "触发发言频率提示（%s），暂停 3 秒后重试...", check.Toast)
			if !sleepCtx(runCtx, 3*time.Second) {
				return context.Canceled
			}
			continue
		}
		if check.Remaining == "" {
			return nil
		}
		b.Log("warn", "输入框未清空，准备重试发送...")
		if !sleepCtx(runCtx, 700*time.Millisecond) {
			return context.Canceled
		}
	}
	return errors.New("消息发送后输入框未清空，请检查网络或页面状态")
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (b *Bot) markDiningHashesUsed(hashes ...string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	seen := makeUsedSet(b.usedDiningHashes)
	for _, h := range hashes {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if _, ok := seen[h]; !ok {
			seen[h] = struct{}{}
			b.usedDiningHashes = append(b.usedDiningHashes, h)
		}
	}
	return append([]string(nil), b.usedDiningHashes...)
}

func (b *Bot) persistDiningState() {
	b.mu.Lock()
	cur := b.diningCursor
	used := append([]string(nil), b.usedDiningHashes...)
	cb := b.onDiningPersist
	b.mu.Unlock()
	if cb != nil {
		cb(cur, used)
	}
}

func (b *Bot) isAlreadyInGroup(browserCtx context.Context, groupID string) (bool, string) {
	ctx, cancel := context.WithTimeout(browserCtx, 3*time.Second)
	defer cancel()
	type checkGroupRes struct {
		Matched bool   `json:"matched"`
		Name    string `json:"name"`
	}
	js := fmt.Sprintf(`((gid) => {
		const ed = document.querySelector('#chat-editor');
		if (!ed || ed.offsetParent === null) return { matched: false, name: '' };
		try {
			const app = document.querySelector('#app');
			const st = app && app.__vue__ && app.__vue__.$store && app.__vue__.$store.state;
			const chatOn = st && st.Ws && st.Ws.chatOn;
			if (chatOn) {
				const ids = [chatOn.bizid, chatOn.groupno, chatOn.id, chatOn.groupid]
					.filter(v => v !== undefined && v !== null)
					.map(v => String(v).trim());
				if (ids.includes(gid)) {
					return { matched: true, name: String(chatOn.name || chatOn.groupname || gid).trim() };
				}
			}
		} catch (e) {}
		return { matched: false, name: '' };
	})(%q)`, groupID)
	res, err := chromedp.Run(ctx, chromedp.Evaluate[checkGroupRes](js))
	if err != nil {
		return false, ""
	}
	return res.Matched, res.Name
}

// SendDiningPhotosToGroup sends 1..9 selected or next-unused HD dining photos (with optional caption)
// to the target group using the account currently logged into the left embedded Chrome browser.
func (b *Bot) SendDiningPhotosToGroup(ctx context.Context, cfg Config, targetGroupID string, fileNames []string, count int, caption string) (DiningSendResult, error) {
	var res DiningSendResult
	b.diningSendMu.Lock()
	defer b.diningSendMu.Unlock()

	gid := strings.TrimSpace(targetGroupID)
	if gid == "" {
		gid = strings.TrimSpace(cfg.DiningTargetGroupID)
	}
	if gid == "" {
		gid = strings.TrimSpace(cfg.GroupID)
	}
	if gid == "" {
		return res, errors.New("请先填写目标群号（留空时自动沿用「话术目标」中的主群号）")
	}
	if count < 1 {
		count = cfg.DiningSendCount
	}
	if count < 1 {
		count = 1
	}
	if count > 9 {
		count = 9
	}
	caption = strings.TrimSpace(caption)

	b.mu.Lock()
	state := b.status.State
	browserCtx := b.browserCtx
	cur := b.diningCursor
	used := append([]string(nil), b.usedDiningHashes...)
	b.mu.Unlock()

	if state == "running" || state == "waiting_verify" || state == "stopping" {
		return res, errors.New("当前正在执行批量自动发言，请先点击底部「暂停」后再手动发聚餐图，避免争抢同一个浏览器")
	}
	if b.AutoReply != nil && b.AutoReply.IsRunning() {
		return res, errors.New("当前「AI 客服」红点监听正在运行，请先停止监听后再发聚餐图，避免争抢同一个浏览器")
	}

	var picked []DiningPhotoInfo
	nextCursor := cur
	autoPicked := len(fileNames) == 0
	var err error
	if autoPicked {
		picked, nextCursor, _, err = PickNextUnusedDiningPhotos(b.appDir, cur, count, used)
		if err != nil {
			return res, err
		}
	} else {
		picked, _, err = ResolveDiningPhotosByNames(b.appDir, fileNames, used)
		if err != nil {
			return res, err
		}
	}

	absPaths := make([]string, 0, len(picked))
	sentNames := make([]string, 0, len(picked))
	sentHashes := make([]string, 0, len(picked))
	for _, it := range picked {
		full := filepath.Join(DiningPhotosDir(b.appDir), it.Name)
		abs, aerr := filepath.Abs(full)
		if aerr != nil {
			abs = full
		}
		if _, serr := os.Stat(abs); serr != nil {
			return res, fmt.Errorf("聚餐图片文件不存在: %s", it.Name)
		}
		absPaths = append(absPaths, abs)
		sentNames = append(sentNames, it.Name)
		sentHashes = append(sentHashes, it.Hash)
	}

	if browserCtx == nil {
		return res, errors.New("左侧内置浏览器尚未启动或已关闭，请先启动浏览器并登录算力IM 账号后再发图")
	}

	// Ensure browser is alive and logged into TioIM home page.
	if b.Viewport != nil {
		b.Viewport.SetIdleMode(false)
	}
	checkCtx, checkCancel := context.WithTimeout(browserCtx, 5*time.Second)
	stopCheck := context.AfterFunc(ctx, checkCancel)
	pageState, perr := chromedp.Run(checkCtx, chromedp.Evaluate[string](`(() => {
		if (document.querySelector('#tioim-chat-list') || document.querySelector('.navbar')) return 'home';
		if (document.querySelector('.user-form input[type="password"]') || document.querySelector('.user-form')) return 'login';
		return 'other';
	})()`))
	stopCheck()
	checkCancel()
	if perr != nil {
		return res, fmt.Errorf("左侧内置浏览器连接异常，请点击「重启浏览器」并登录后重试: %w", perr)
	}
	if pageState != "home" {
		return res, errors.New("左侧浏览器尚未登录算力IM 账号，请先在左侧完成登录后再一键发送聚餐图")
	}

	b.Log("info", "准备一键发送 %d 张高清聚餐图到群号 %s（图片：%s）...", len(picked), gid, strings.Join(sentNames, ", "))

	var activeChat string
	if matched, chatName := b.isAlreadyInGroup(browserCtx, gid); matched {
		activeChat = chatName
		if activeChat == "" {
			activeChat = gid
		}
		b.Log("info", "当前左侧浏览器已在目标群「%s」(%s) 中，直接上传图片...", activeChat, gid)
	} else {
		activeChat, err = b.openGroupByID(ctx, browserCtx, gid)
		if err != nil {
			return res, fmt.Errorf("进入目标群 %s 失败: %w", gid, err)
		}
		b.setStatus(func(s *BotStatus) { s.ActiveChat = activeChat })
		if !sleepCtx(ctx, 350*time.Millisecond) {
			return res, context.Canceled
		}
	}

	if err := b.sendChatImages(ctx, browserCtx, absPaths, caption); err != nil {
		return res, err
	}

	updatedUsed := b.markDiningHashesUsed(sentHashes...)
	if autoPicked {
		b.mu.Lock()
		b.diningCursor = nextCursor
		b.mu.Unlock()
	}
	b.persistDiningState()

	freshPool, _ := ListDiningPhotosWithUsed(b.appDir, updatedUsed)
	b.broadcast("dining_update", freshPool)

	res = DiningSendResult{
		TargetGroupID: gid,
		ActiveChat:    activeChat,
		SentFiles:     sentNames,
		SentCount:     len(sentNames),
		Caption:       caption,
		Pool:          freshPool,
	}
	b.Log("ok", "已成功发送 %d 张高清聚餐图到群「%s」(%s)：%s（剩余未发 %d/%d 张）",
		len(sentNames), activeChat, gid, strings.Join(sentNames, ", "), freshPool.Unused, freshPool.Total)
	if freshPool.Exhausted {
		b.Log("warn", "提示：本地聚餐图库共 %d 张已全部发送完毕！后续自动取图将停发以防群内重复，请采集或导入新图。", freshPool.Total)
	}
	return res, nil
}

// sendChatImages injects local image file(s) into TioIM's main chat toolbar input.chat-send-img via CDP
// DOM.setFileInputFiles, waits for /chat/img/upload to populate Vuex imgUploadResult (or DOM preview),
// optionally pastes caption text into #chat-editor, clicks Send, and verifies dispatch completion.
func (b *Bot) sendChatImages(runCtx, browserCtx context.Context, absPaths []string, caption string) error {
	if len(absPaths) == 0 {
		return errors.New("没有待发送的图片文件")
	}
	if runCtx.Err() != nil {
		return context.Canceled
	}

	type stepRes struct {
		OK     bool   `json:"ok"`
		Reason string `json:"reason"`
	}

	// Step 1: Ensure chat editor is visible, clear any leftover preview, and tag the main chat input.chat-send-img
	// (strictly avoiding the secondary input.chat-send-img inside batch-forward modals).
	prepCtx, prepCancel := context.WithTimeout(browserCtx, 8*time.Second)
	stopPrep := context.AfterFunc(runCtx, prepCancel)
	prep, err := chromedp.Run(prepCtx, chromedp.Evaluate[stepRes](`(() => {
		const ed = document.querySelector('#chat-editor');
		if (!ed || ed.offsetParent === null) {
			return { ok: false, reason: '聊天输入框不可见，请确认目标群聊已打开' };
		}
		try {
			const app = document.querySelector('#app');
			const st = app && app.__vue__ && app.__vue__.$store;
			if (st && st.state && st.state.Call && Array.isArray(st.state.Call.imgUploadResult) && st.state.Call.imgUploadResult.length > 0) {
				if (typeof st.commit === 'function') {
					try { st.commit('setImgUploadResult', []); } catch (e) {}
				}
				st.state.Call.imgUploadResult = [];
			}
		} catch (e) {}
		document.querySelectorAll('input[data-autochat-img-input]').forEach(el => el.removeAttribute('data-autochat-img-input'));
		const all = Array.from(document.querySelectorAll('input.chat-send-img[type="file"], i.iconIMweb_picture input[type="file"]'));
		const isInModal = (el) => !!el.closest('.modelbody, .el-dialog, .el-dialog__wrapper, .batch, [class*="batch"]');
		let target = all.find(el => !isInModal(el) && el.parentElement && el.parentElement.offsetParent !== null);
		if (!target) target = all.find(el => !isInModal(el));
		if (!target) target = all[0];
		if (!target) {
			return { ok: false, reason: '未在当前聊天窗口找到发送图片控件 (input.chat-send-img)' };
		}
		target.value = '';
		target.setAttribute('data-autochat-img-input', '1');
		return { ok: true, reason: '' };
	})()`))
	stopPrep()
	prepCancel()
	if err != nil {
		return fmt.Errorf("准备图片上传控件失败: %w", err)
	}
	if !prep.OK {
		return errors.New(prep.Reason)
	}

	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(browserCtx, 2*time.Second)
		_ = chromedp.Do(cleanCtx, chromedp.Evaluate[chromedp.Void](`(() => {
			document.querySelectorAll('input[data-autochat-img-input]').forEach(el => el.removeAttribute('data-autochat-img-input'));
		})()`))
		cleanCancel()
	}()

	// Step 2: Inject local image files via CDP DOM.setFileInputFiles (triggers TioIM's native uploadImg -> /chat/img/upload).
	uploadCtx, uploadCancel := context.WithTimeout(browserCtx, 15*time.Second)
	stopUp := context.AfterFunc(runCtx, uploadCancel)
	err = chromedp.Do(uploadCtx, chromedp.SetUploadFiles(chromedp.CSS(`input[data-autochat-img-input="1"]`), absPaths))
	stopUp()
	uploadCancel()
	if err != nil {
		return fmt.Errorf("注入待发图片文件失败: %w", err)
	}

	// Step 3: Poll until TioIM finishes uploading all images to /chat/img/upload.
	type uploadPoll struct {
		HasStore    bool   `json:"has_store"`
		Loading     bool   `json:"loading"`
		StoreCount  int    `json:"store_count"`
		DomPreview  int    `json:"dom_preview"`
		Toast       string `json:"toast"`
	}
	expected := len(absPaths)
	uploadDeadline := time.Now().Add(30 * time.Second)
	uploaded := false
	for time.Now().Before(uploadDeadline) {
		if runCtx.Err() != nil {
			return context.Canceled
		}
		pCtx, pCancel := context.WithTimeout(browserCtx, 4*time.Second)
		st, perr := chromedp.Run(pCtx, chromedp.Evaluate[uploadPoll](`(() => {
			let hasStore = false, loading = false, storeCount = 0;
			try {
				const app = document.querySelector('#app');
				const callSt = app && app.__vue__ && app.__vue__.$store && app.__vue__.$store.state && app.__vue__.$store.state.Call;
				if (callSt) {
					hasStore = true;
					loading = !!callSt.fileLoading;
					storeCount = Array.isArray(callSt.imgUploadResult) ? callSt.imgUploadResult.length : 0;
				}
			} catch (e) {}
			const domPreview = document.querySelectorAll('.upload-img-item, .upload-file-box img, .chat-upload-preview img, [data-upload-preview-item]').length;
			const toastEl = document.querySelector('.vl-notify-msg, .vl-notify-content, .el-message--error .el-message__content, .el-message__content');
			const toast = toastEl ? (toastEl.innerText || '').trim() : '';
			return { has_store: hasStore, loading, store_count: storeCount, dom_preview: domPreview, toast };
		})()`))
		pCancel()
		if perr == nil {
			if st.Toast != "" && (strings.Contains(st.Toast, "失败") || strings.Contains(st.Toast, "太大") || strings.Contains(st.Toast, "不支持") || strings.Contains(st.Toast, "超出")) {
				return fmt.Errorf("图片上传被服务端拒绝: %s", st.Toast)
			}
			if !st.Loading && ((st.HasStore && st.StoreCount >= expected) || (!st.HasStore && st.DomPreview >= expected)) {
				uploaded = true
				break
			}
		}
		if !sleepCtx(runCtx, 220*time.Millisecond) {
			return context.Canceled
		}
	}
	if !uploaded {
		return errors.New("等待图片上传到群聊超时（30秒），请检查网络或当前账号是否具备群内发图权限")
	}

	// Short visible beat so the user sees the uploaded HD image preview inside the left browser before sending.
	if !sleepCtx(runCtx, 260*time.Millisecond) {
		return context.Canceled
	}

	// Step 4: If user entered optional caption text, paste it into #chat-editor before clicking Send.
	if caption != "" {
		capCtx, capCancel := context.WithTimeout(browserCtx, 8*time.Second)
		capRes, cerr := chromedp.Run(capCtx, chromedp.Evaluate[stepRes](fmt.Sprintf(`((text) => {
			const ed = document.querySelector('#chat-editor');
			if (!ed || ed.offsetParent === null) return { ok: false, reason: '聊天输入框不可见' };
			ed.focus();
			ed.innerHTML = '';
			const lines = text.split(/\r?\n/);
			lines.forEach((line, i) => {
				if (i > 0) ed.appendChild(document.createElement('br'));
				ed.appendChild(document.createTextNode(line));
			});
			ed.dispatchEvent(new Event('input', { bubbles: true }));
			return { ok: true, reason: '' };
		})(%q)`, caption)))
		capCancel()
		if cerr != nil {
			return fmt.Errorf("填入附言失败: %w", cerr)
		}
		if !capRes.OK {
			return errors.New(capRes.Reason)
		}
		if !sleepCtx(runCtx, 180*time.Millisecond) {
			return context.Canceled
		}
	}

	// Step 5: Click Send button and wait for imgUploadResult to clear (confirming actual dispatch).
	for attempt := 1; attempt <= 2; attempt++ {
		sendCtx, sendCancel := context.WithTimeout(browserCtx, 8*time.Second)
		sendRes, serr := chromedp.Run(sendCtx, chromedp.Evaluate[stepRes](`(() => {
			const btn = document.querySelector('.chat-send-bot button.primarybtn');
			if (!btn) return { ok: false, reason: '未找到聊天发送按钮 (.chat-send-bot button.primarybtn)' };
			btn.click();
			return { ok: true, reason: '' };
		})()`))
		sendCancel()
		if serr != nil {
			return fmt.Errorf("点击发送按钮异常: %w", serr)
		}
		if !sendRes.OK {
			return errors.New(sendRes.Reason)
		}

		confirmDeadline := time.Now().Add(8 * time.Second)
		rateLimited := false
		for time.Now().Before(confirmDeadline) {
			if runCtx.Err() != nil {
				return context.Canceled
			}
			cCtx, cCancel := context.WithTimeout(browserCtx, 4*time.Second)
			st, cerr := chromedp.Run(cCtx, chromedp.Evaluate[uploadPoll](`(() => {
				let hasStore = false, loading = false, storeCount = 0;
				try {
					const app = document.querySelector('#app');
					const callSt = app && app.__vue__ && app.__vue__.$store && app.__vue__.$store.state && app.__vue__.$store.state.Call;
					if (callSt) {
						hasStore = true;
						loading = !!callSt.fileLoading;
						storeCount = Array.isArray(callSt.imgUploadResult) ? callSt.imgUploadResult.length : 0;
					}
				} catch (e) {}
				const domPreview = document.querySelectorAll('.upload-img-item, .upload-file-box img, .chat-upload-preview img, [data-upload-preview-item]').length;
				const toastEl = document.querySelector('.vl-notify-msg, .vl-notify-content, .el-message__content');
				const toast = toastEl ? (toastEl.innerText || '').trim() : '';
				return { has_store: hasStore, loading, store_count: storeCount, dom_preview: domPreview, toast };
			})()`))
			cCancel()
			if cerr == nil {
				if strings.Contains(st.Toast, "太快") {
					rateLimited = true
					break
				}
				if strings.Contains(st.Toast, "禁言") || strings.Contains(st.Toast, "拒绝") || strings.Contains(st.Toast, "无权") {
					return fmt.Errorf("发送图片失败: %s", st.Toast)
				}
				if !st.Loading && ((st.HasStore && st.StoreCount == 0) || (!st.HasStore && st.DomPreview == 0)) {
					return nil
				}
			}
			if !sleepCtx(runCtx, 250*time.Millisecond) {
				return context.Canceled
			}
		}
		if rateLimited && attempt == 1 {
			b.Log("warn", "触发群聊发图频率提示，等待 2.5 秒后自动重试发送...")
			if !sleepCtx(runCtx, 2500*time.Millisecond) {
				return context.Canceled
			}
			continue
		}
		if attempt == 1 {
			b.Log("warn", "图片待发区暂未清空，尝试再次点击发送...")
			if !sleepCtx(runCtx, 500*time.Millisecond) {
				return context.Canceled
			}
		}
	}
	return errors.New("点击发送后图片上传区未清空，请检查网络或目标群禁言设置")
}

