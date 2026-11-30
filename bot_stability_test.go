package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/cdproto/page"
)

func TestBatch1000AccountsDeltaEventsAndPeriodicRecycle(t *testing.T) {
	bot := NewBot(t.TempDir(), true)

	// Build 1,000 accounts matching large production pools (e.g. 997 accounts)
	accounts := make([]AccountCred, 1000)
	var sb strings.Builder
	for i := 0; i < 1000; i++ {
		acc := fmt.Sprintf("user%04d", i+1)
		accounts[i] = AccountCred{Account: acc, Password: "pass"}
		fmt.Fprintf(&sb, "%s pass\n", acc)
	}

	var mu sync.Mutex
	var visited []string
	var recycleReasons []string
	var checkpoints []int

	bot.SetStartIndexCallback(func(nextIdx int) {
		mu.Lock()
		checkpoints = append(checkpoints, nextIdx)
		mu.Unlock()
	})
	bot.browserRecycler = func(cfg Config, reason string) (context.Context, error) {
		mu.Lock()
		recycleReasons = append(recycleReasons, reason)
		mu.Unlock()
		return context.Background(), nil
	}

	// Capture SSE events to verify countdown/progress broadcasts are tiny deltas, NOT 100KB full arrays
	subCh := bot.Subscribe()
	defer bot.Unsubscribe(subCh)

	var sseMu sync.Mutex
	metaCount := 0
	accountDeltaCount := 0
	oversizedMeta := 0
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		for raw := range subCh {
			var ev struct {
				Type string          `json:"type"`
				Data json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal([]byte(raw), &ev); err != nil {
				continue
			}
			sseMu.Lock()
			switch ev.Type {
			case "status_meta":
				metaCount++
				if len(raw) > 1024 || strings.Contains(raw, "account_statuses") {
					oversizedMeta++
				}
			case "account_update":
				accountDeltaCount++
			}
			sseMu.Unlock()
		}
	}()

	runCtx, runCancel := context.WithCancel(context.Background())
	bot.accountRunner = func(ctx, _ context.Context, _ Config, acc AccountCred, idx, total int) (int, error) {
		mu.Lock()
		visited = append(visited, acc.Account)
		n := len(visited)
		mu.Unlock()
		if n >= 7 {
			// Stop after processing accounts #71..#77 (7 accounts -> triggers periodic recycle at 3 and 6)
			runCancel()
		}
		return 1, nil
	}

	cfg := DefaultConfig()
	cfg.AccountsText = sb.String()
	cfg.GroupID = "1231231"
	cfg.StartAccountIndex = 71 // Resume checkpoint at #71!
	cfg.BrowserRecycleEvery = 3
	cfg.LoopAccounts = false
	cfg.AccountSwitchDelayMin = 0.01
	cfg.AccountSwitchDelayMax = 0.01

	// Initialize AccountStatuses via Start-like setup so updateAccountState emits deltas
	acctStatuses := make([]AccountStatus, len(accounts))
	for i, a := range accounts {
		acctStatuses[i] = AccountStatus{Index: i + 1, Account: a.Account, State: "pending"}
	}
	bot.mu.Lock()
	bot.status.AccountStatuses = acctStatuses
	bot.status.AccountTotal = len(accounts)
	bot.mu.Unlock()

	bot.runBatchLoopFrom(runCtx, nil, cfg, accounts, 70)

	// Allow SSE reader goroutine to drain
	time.Sleep(30 * time.Millisecond)

	mu.Lock()
	gotVisited := append([]string(nil), visited...)
	gotRecycles := append([]string(nil), recycleReasons...)
	gotCheckpoints := append([]int(nil), checkpoints...)
	mu.Unlock()

	wantVisited := []string{"user0071", "user0072", "user0073", "user0074", "user0075", "user0076", "user0077"}
	if strings.Join(gotVisited, ",") != strings.Join(wantVisited, ",") {
		t.Fatalf("visited = %v, want %v", gotVisited, wantVisited)
	}
	if len(gotRecycles) != 2 || gotRecycles[0] != "periodic" || gotRecycles[1] != "periodic" {
		t.Fatalf("expected 2 periodic Chrome recycles for 7 accounts (every 3), got %v", gotRecycles)
	}
	if len(gotCheckpoints) == 0 || gotCheckpoints[0] != 72 {
		t.Fatalf("expected checkpoint to advance from 71 -> 72..., got %v", gotCheckpoints)
	}

	sseMu.Lock()
	gotMeta, gotDelta, gotOversized := metaCount, accountDeltaCount, oversizedMeta
	sseMu.Unlock()
	if gotMeta == 0 || gotDelta == 0 {
		t.Fatalf("expected both status_meta (%d) and account_update (%d) delta SSE events", gotMeta, gotDelta)
	}
	if gotOversized > 0 {
		t.Fatalf("found %d oversized status_meta payloads containing account_statuses!", gotOversized)
	}
}

func TestBatchCrashAutoRecoveryAndSingleRetry(t *testing.T) {
	bot := NewBot(t.TempDir(), true)
	bot.singleAcctTimeout = 45 * time.Millisecond

	var mu sync.Mutex
	var attempts = map[string]int{}
	var recycleReasons []string

	bot.browserRecycler = func(cfg Config, reason string) (context.Context, error) {
		mu.Lock()
		recycleReasons = append(recycleReasons, reason)
		mu.Unlock()
		return context.Background(), nil
	}

	bot.accountRunner = func(ctx, _ context.Context, _ Config, acc AccountCred, idx, total int) (int, error) {
		mu.Lock()
		attempts[acc.Account]++
		n := attempts[acc.Account]
		mu.Unlock()

		if acc.Account == "accCrash" && n == 1 {
			return 0, errors.New("websocket: target closed")
		}
		if acc.Account == "accHang" && n == 1 {
			// Simulate hung Chrome page exceeding the single-account watchdog
			<-ctx.Done()
			return 0, ctx.Err()
		}
		return 1, nil
	}

	accounts := []AccountCred{
		{Account: "accCrash", Password: "p1"},
		{Account: "accHang", Password: "p2"},
	}
	cfg := DefaultConfig()
	cfg.LoopAccounts = false
	cfg.BrowserRecycleEvery = 0
	cfg.AccountSwitchDelayMin = 0.01
	cfg.AccountSwitchDelayMax = 0.01

	bot.runBatchLoopFrom(context.Background(), nil, cfg, accounts, 0)

	st, _ := bot.Snapshot()
	if st.State != "done" || st.SuccessCount != 2 || st.FailCount != 0 {
		t.Fatalf("expected both accounts to auto-recover & succeed on retry, got state=%q ok=%d fail=%d",
			st.State, st.SuccessCount, st.FailCount)
	}

	mu.Lock()
	gotReasons := append([]string(nil), recycleReasons...)
	mu.Unlock()
	if len(gotReasons) != 2 || gotReasons[0] != "crash-recovery" || gotReasons[1] != "crash-recovery" {
		t.Fatalf("expected 2 crash-recovery browser rebuilds, got %v", gotReasons)
	}
}

func TestBotPauseResumeSkipWaitHotReloadAndSkipFailedNextRound(t *testing.T) {
	bot := NewBot(t.TempDir(), true)

	var cfgMu sync.Mutex
	liveCfg := DefaultConfig()
	liveCfg.GroupID = "1231231"
	liveCfg.MessageText = "初始话术"
	liveCfg.LoopAccounts = true
	liveCfg.SkipOnError = true
	liveCfg.SkipFailedInNextRounds = true
	liveCfg.BrowserRecycleEvery = 0
	liveCfg.AccountSwitchDelayMin = 120
	liveCfg.AccountSwitchDelayMax = 120
	liveCfg.AccountsText = "accBad p1\naccGood p2"

	bot.SetConfigProvider(func() Config {
		cfgMu.Lock()
		defer cfgMu.Unlock()
		return liveCfg
	})

	var mu sync.Mutex
	var seenRuns []string
	var seenMsgs []string
	firstWaitReached := make(chan struct{}, 1)
	doneTest := make(chan struct{})

	bot.accountRunner = func(ctx, _ context.Context, cfg Config, acc AccountCred, idx, total int) (int, error) {
		mu.Lock()
		seenRuns = append(seenRuns, acc.Account)
		seenMsgs = append(seenMsgs, cfg.MessageText)
		runNo := len(seenRuns)
		mu.Unlock()

		if acc.Account == "accBad" {
			// Hot-update message text right after accBad runs so accGood picks it up without restarting!
			cfgMu.Lock()
			liveCfg.MessageText = "热更新后的新话术"
			cfgMu.Unlock()
			select {
			case firstWaitReached <- struct{}{}:
			default:
			}
			return 0, errors.New("网站提示登录失败: 密码错误")
		}
		if runNo >= 3 {
			// Round 2 skipped accBad and ran accGood directly -> finish test!
			go bot.Stop()
			select {
			case <-doneTest:
			default:
				close(doneTest)
			}
		}
		return 1, nil
	}

	if err := bot.Start(liveCfg); err != nil {
		t.Fatalf("bot.Start failed: %v", err)
	}

	// Wait until bot enters the 120s countdown after accBad fails
	select {
	case <-firstWaitReached:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for accBad to finish")
	}

	waitDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitDeadline) {
		st, _ := bot.Snapshot()
		if st.WaitingSwitch {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Test Pause -> Resume -> SkipSwitchWait during the 120s countdown
	if !bot.Pause() {
		t.Fatal("expected bot.Pause() to succeed while waiting")
	}
	if st, _ := bot.Snapshot(); !st.Paused || st.State != "paused" {
		t.Fatalf("expected paused state, got %+v", st)
	}
	time.Sleep(60 * time.Millisecond)
	if !bot.Resume() {
		t.Fatal("expected bot.Resume() to succeed")
	}
	skipStart := time.Now()
	if !bot.SkipSwitchWait() {
		t.Fatal("expected bot.SkipSwitchWait() to succeed during 120s countdown")
	}

	// After accGood finishes Round 1, skip the round-end 120s countdown too so Round 2 starts immediately
	round2WaitDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(round2WaitDeadline) {
		select {
		case <-doneTest:
			goto verify
		default:
		}
		st, _ := bot.Snapshot()
		if st.WaitingSwitch && st.AccountIndex == 2 {
			bot.SkipSwitchWait()
		}
		time.Sleep(20 * time.Millisecond)
	}

verify:
	select {
	case <-doneTest:
	case <-time.After(3 * time.Second):
		bot.Stop()
		t.Fatal("timed out waiting for round 2 to execute after skipping countdown")
	}
	if time.Since(skipStart) > 3*time.Second {
		t.Fatalf("SkipSwitchWait took too long: %v", time.Since(skipStart))
	}

	bot.stopAndWait(2 * time.Second)

	mu.Lock()
	gotRuns := append([]string(nil), seenRuns...)
	gotMsgs := append([]string(nil), seenMsgs...)
	mu.Unlock()

	// Round 1: accBad -> accGood; Round 2: accBad skipped -> accGood!
	wantRuns := []string{"accBad", "accGood", "accGood"}
	if strings.Join(gotRuns, ",") != strings.Join(wantRuns, ",") {
		t.Fatalf("runs = %v, want %v (accBad must be skipped in round 2)", gotRuns, wantRuns)
	}
	if len(gotMsgs) < 2 || gotMsgs[1] != "热更新后的新话术" {
		t.Fatalf("expected hot-reloaded message text on 2nd account, got %v", gotMsgs)
	}
}

func TestViewportLatestAckAndIdleMode(t *testing.T) {
	bot := NewBot(t.TempDir(), true)
	vb := bot.Viewport

	var ackMu sync.Mutex
	var acked []int64
	var lastAck atomic.Int64
	vb.ackSender = func(_ context.Context, sid int64) {
		time.Sleep(1 * time.Millisecond)
		ackMu.Lock()
		acked = append(acked, sid)
		ackMu.Unlock()
		lastAck.Store(sid)
	}
	vb.snapshotInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	vb.AttachBrowser(ctx)
	defer vb.DetachBrowser()

	// Burst 200 screencast frames rapidly; latest SessionID (200) must NEVER be dropped!
	for sid := int64(1); sid <= 200; sid++ {
		vb.HandleCDPEvent(&page.EventScreencastFrame{
			Data:      []byte("fakejpeg"),
			SessionID: sid,
		})
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if lastAck.Load() == 200 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := lastAck.Load(); got != 200 {
		t.Fatalf("expected latest screencast SessionID 200 to be ACKed without deadlock, got %d", got)
	}

	// Exercise idle-mode and user-activity wake transitions under -race
	vb.SetIdleMode(true)
	time.Sleep(35 * time.Millisecond)
	vb.touchUserActivity()
	vb.SetIdleMode(false)
}

func TestDeleteAvatarFileSecurity(t *testing.T) {
	appDir := t.TempDir()
	_ = EnsureAvatarsDir(appDir)

	img := makeTestPNG(120, 120, color.RGBA{R: 100, G: 150, B: 200, A: 255})
	info, created, err := SaveNormalizedAvatar(appDir, img)
	if err != nil || !created {
		t.Fatalf("SaveNormalizedAvatar failed: created=%v err=%v", created, err)
	}

	// Traversal & non-image deletions MUST be rejected
	for _, bad := range []string{"", "../config.json", "sub/a.jpg", "..\\a.jpg", avatarFolderReadmeName} {
		if err := DeleteAvatarFile(appDir, bad); err == nil {
			t.Fatalf("expected DeleteAvatarFile(%q) to fail", bad)
		}
	}

	// Valid avatar deletion succeeds and removes the file
	if err := DeleteAvatarFile(appDir, info.Name); err != nil {
		t.Fatalf("DeleteAvatarFile(%q) failed: %v", info.Name, err)
	}
	if _, err := os.Stat(filepath.Join(AvatarsDir(appDir), info.Name)); !os.IsNotExist(err) {
		t.Fatalf("expected deleted avatar file to be gone, stat err=%v", err)
	}
}
