package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

const (
	autoReplySeenFileName             = "autoreply_seen.json"
	autoReplyDraftsFileName           = "autoreply_drafts.json"
	autoReplySilentWatermarksFileName = "autoreply_silent_watermarks.json"
	maxPersistedSeenKeys              = 500
	maxPersistedDrafts                = 80
)

// SilentLearnWatermark tracks the last observed message ID for an already-read private chat or muted/read group.
type SilentLearnWatermark struct {
	ChatID            string `json:"chat_id"`
	ChatName          string `json:"chat_name"`
	ChatMode          int    `json:"chat_mode"` // 1=private, 2=group
	LastObservedMid   string `json:"last_observed_mid"`
	OldestArchivedMid string `json:"oldest_archived_mid,omitempty"`
	TotalArchivedMsgs int    `json:"total_archived_msgs,omitempty"`
	DeepBackfilled    bool   `json:"deep_backfilled,omitempty"`
	LastDistilledMid  string `json:"last_distilled_mid,omitempty"`
	LastMsgTime       string `json:"last_msg_time,omitempty"`
	ObservedAt        string `json:"observed_at,omitempty"`
	LastGroupScanUnix int64  `json:"last_group_scan_unix,omitempty"`
}

// SilentScanCandidate represents one recently active already-read private chat or muted/read group for batch catch-up.
type SilentScanCandidate struct {
	ChatID         string `json:"chat_id"`
	ChatName       string `json:"chat_name"`
	ChatMode       int    `json:"chat_mode"` // 1=private, 2=group
	IsMutedGroup   bool   `json:"is_muted_group,omitempty"`
	LastMsgID      string `json:"last_msg_id"`
	LastSenderRole string `json:"last_sender_role"` // "self" | "customer" | "group"
	MsgResume      string `json:"msg_resume"`
	SendTime       string `json:"send_time,omitempty"`
	AlreadyLearned bool   `json:"already_learned"`
	MatchedKeyword string `json:"matched_keyword,omitempty"`
}

// UnreadChatItem represents one chat entry extracted from Tio-IM's Vue $store.state.Ws.chatList (or DOM fallback).
type UnreadChatItem struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	ChatMode     int    `json:"chatmode"` // 1=private, 2=group
	NotReadCount int    `json:"notreadcount"`
	ReadFlag     int    `json:"readflag,omitempty"`       // Tio-IM chat readflag (2 = explicitly unread / marked unread)
	AtReadFlag   int    `json:"atreadflag,omitempty"`     // Tio-IM group @me unread flag (2 = unread @me mention)
	DOMHasUnread bool   `json:"dom_has_unread,omitempty"` // visible DOM red-dot badge detected on this chat row
	MsgFreeFlag  int    `json:"msgfreeflag"`
	LastMsgID    string `json:"lastmsgid"`
	LastMsgUID   string `json:"lastmsguid"`
	MsgResume    string `json:"msgresume"`
	SendTime     string `json:"sendtime,omitempty"`
	ToReadFlag   int    `json:"toreadflag,omitempty"` // 1=peer read our message, 2=peer unread
}

// HasAnyUnread reports whether ANY Vuex or DOM unread/red-dot signal is active on this chat.
func (c UnreadChatItem) HasAnyUnread() bool {
	return c.NotReadCount > 0 || c.ReadFlag == 2 || c.AtReadFlag == 2 || c.DOMHasUnread
}

// IsBlockedBySilentUnreadShield reports whether silent learning MUST skip this chat to avoid
// touching or clearing a red dot. Private chats (and any non-group chat) are ALWAYS strictly
// blocked if ANY unread signal exists. Group chats are also strictly blocked by default; only
// when allowMutedGroupUnread is explicitly opted in may a muted group (msgfreeflag==1) without
// an unread @me mention (atreadflag!=2) be opened by silent learning.
func (c UnreadChatItem) IsBlockedBySilentUnreadShield(allowMutedGroupUnread bool) bool {
	if !c.HasAnyUnread() {
		return false
	}
	if allowMutedGroupUnread && c.ChatMode == 2 && c.MsgFreeFlag == 1 && c.AtReadFlag != 2 {
		return false
	}
	return true
}

// ReplyDraftItem represents one detected unread customer message or generated reply draft persisted in the queue.
type ReplyDraftItem struct {
	ID                   string                 `json:"id"`
	ChatID               string                 `json:"chat_id"`
	ContactName          string                 `json:"contact_name"`
	MatchedKeyword       string                 `json:"matched_keyword"`
	MatchedProfile       string                 `json:"matched_profile"`
	MatchedSections      []string               `json:"matched_sections,omitempty"`
	LookupTier           string                 `json:"lookup_tier,omitempty"` // "vault_graduated" | "vault_review" | "doc_grounded" | "no_answer_human"
	DocEvidence          string                 `json:"doc_evidence,omitempty"`
	MatchedSceneID       string                 `json:"matched_scene_id,omitempty"`
	MatchedSceneTitle    string                 `json:"matched_scene_title,omitempty"`
	MatchedSceneScore    float64                `json:"matched_scene_score,omitempty"`
	SceneTotalSelections int                    `json:"scene_total_selections,omitempty"`
	SceneMinSamples      int                    `json:"scene_min_samples,omitempty"`
	ProbAutoRolled       bool                   `json:"prob_auto_rolled,omitempty"`
	ProbAuditNote        string                 `json:"prob_audit_note,omitempty"`
	VaultHitCount        int                    `json:"vault_hit_count,omitempty"`
	SelectedOptionID     string                 `json:"selected_option_id,omitempty"`
	CandidateOptions     []ReplyCandidateOption `json:"candidate_options,omitempty"`
	Status               string                 `json:"status"` // unread_pending | needs_review | needs_human | sending | sent | dismissed | error
	UnreadCount          int                    `json:"unread_count"`
	LastMsgID            string                 `json:"last_msg_id"`
	LatestCustomerText   string                 `json:"latest_customer_text"`
	ContextMessages      []ChatMessageContext   `json:"context_messages,omitempty"`
	IntentSummary        string                 `json:"intent_summary"`
	Thought              string                 `json:"thought,omitempty"`
	Segments             []string               `json:"segments"`
	Reason               string                 `json:"reason"`
	MediaAlert           bool                   `json:"media_alert"`
	MediaTypes           []string               `json:"media_types,omitempty"`
	VisionAnalyzed       bool                   `json:"vision_analyzed,omitempty"`
	VisionImageCount     int                    `json:"vision_image_count,omitempty"`
	ImageCategory        string                 `json:"image_category,omitempty"`
	VisionSummary        string                 `json:"vision_summary,omitempty"`
	RiskAlert            bool                   `json:"risk_alert"`
	RiskKeyword          string                 `json:"risk_keyword,omitempty"`
	UsedChannel          string                 `json:"used_channel,omitempty"`
	UsedModel            string                 `json:"used_model,omitempty"`
	LatencyMs            int64                  `json:"latency_ms,omitempty"`
	FallbackNote         string                 `json:"fallback_note,omitempty"`
	ErrorMsg             string                 `json:"error_msg,omitempty"`
	IsDryRun             bool                   `json:"is_dry_run,omitempty"`
	IsFollowUp           bool                   `json:"is_followup,omitempty"`
	FollowUpSilentDays   float64                `json:"followup_silent_days,omitempty"`
	CreatedAt            string                 `json:"created_at"`
	UpdatedAt            string                 `json:"updated_at"`
	SentAt               string                 `json:"sent_at,omitempty"`
}

// AutoReplyStatus describes the current runtime state & counters of the standalone AI Red-Dot watcher.
type AutoReplyStatus struct {
	Running                  bool   `json:"running"`
	SilentLearnOnly          bool   `json:"silent_learn_only"`
	Mode                     string `json:"mode"` // "silent_learn" | "graduated_auto" | "draft" | "auto"
	StateText                string `json:"state_text"`
	LoggedInAccount          string `json:"logged_in_account,omitempty"`
	LoggedInNick             string `json:"logged_in_nick,omitempty"`
	WaitingVerify            bool   `json:"waiting_verify,omitempty"`
	LastScanAt               string `json:"last_scan_at"`
	LastSilentScanAt         string `json:"last_silent_scan_at,omitempty"`
	SilentScannedChats       int    `json:"silent_scanned_chats"`
	SilentSkippedUnreadCount int    `json:"silent_skipped_unread_count"`
	LastSilentSkipReason     string `json:"last_silent_skip_reason,omitempty"`
	TotalChatsSeen           int    `json:"total_chats_seen"`
	DetectedCount            int    `json:"detected_count"`
	PendingReview            int    `json:"pending_review"`
	NeedsHumanCount          int    `json:"needs_human_count"`
	SentCount                int    `json:"sent_count"`
	SentThisHour             int    `json:"sent_this_hour"`
	LastError                string `json:"last_error,omitempty"`
}

// AutoReplySnapshot is returned by GET /api/ai/state and embedded in /api/state.
type AutoReplySnapshot struct {
	Status   AutoReplyStatus      `json:"status"`
	Drafts   []ReplyDraftItem     `json:"drafts"`
	Memory   MemoryMeta           `json:"memory"`
	Learning LearningSnapshot     `json:"learning"`
	FollowUp FollowUpSnapshot     `json:"followup"`
	Vault    VaultStatus          `json:"vault"`
	Playbook PlaybookBankSnapshot `json:"playbook"`
	Presets  []AIProviderPreset   `json:"presets"`
}

type debounceEntry struct {
	LastMsgID   string
	FirstSeen   time.Time
	LastChanged time.Time
}

// AutoReplyService manages the standalone manual-start AI red-dot watcher, hard-locked silent learning observer,
// private GitHub knowledge vault, and graduation-gated probabilistic playbook engine.
type AutoReplyService struct {
	bot      *Bot
	appDir   string
	Learning *LearningService
	FollowUp *FollowUpStore
	Vault    *VaultService
	Playbook *PlaybookBanditStore

	mu   sync.Mutex
	opMu sync.Mutex // serializes Chrome DOM/Vue actions (scan, open, send, login)

	running             bool
	silentLearnOnly     bool // HARD SEND LOCK: when true, auto-reply / red-dot opening / outbound sending are unconditionally blocked!
	runCancel           context.CancelFunc
	runDone             chan struct{}
	status              AutoReplyStatus
	drafts              []ReplyDraftItem
	seen                map[string]int64
	aiSentMids          map[string]int64
	knownSelfMid        map[string]string
	knownOpenCustMid    map[string]string
	silentWatermarks    map[string]SilentLearnWatermark
	silentBaselineReady bool
	lastSilentScanAt    time.Time
	baselineCaptured    bool
	debounce            map[string]*debounceEntry
	cooldown            map[string]time.Time
	sentTimes           []time.Time
	lastMemAt           time.Time
	lastReloginAt       time.Time
	reloginFailures     int
	reloginCooldown     time.Duration
	maxReloginFailures  int
	lastFollowUpScanAt  string
	followUpCandidates  []FollowUpCandidate
	nextAutoFollowUpAt  time.Time
}

func NewAutoReplyService(bot *Bot, appDir string) *AutoReplyService {
	vault := NewVaultService(bot, appDir)
	playbook := NewPlaybookBanditStore(bot, appDir, vault)
	learning := NewLearningService(bot, appDir)
	learning.SetVault(vault)
	learning.SetPlaybook(playbook)
	svc := &AutoReplyService{
		bot:                bot,
		appDir:             appDir,
		Learning:           learning,
		FollowUp:           NewFollowUpStore(appDir),
		Vault:              vault,
		Playbook:           playbook,
		status:             AutoReplyStatus{Mode: "draft", StateText: "未启动（默认人工选发学习 · 0擅自回复）"},
		drafts:             []ReplyDraftItem{},
		seen:               make(map[string]int64),
		aiSentMids:         make(map[string]int64),
		knownSelfMid:       make(map[string]string),
		knownOpenCustMid:   make(map[string]string),
		silentWatermarks:   make(map[string]SilentLearnWatermark),
		debounce:           make(map[string]*debounceEntry),
		cooldown:           make(map[string]time.Time),
		reloginCooldown:    30 * time.Second,
		maxReloginFailures: 3,
		followUpCandidates: []FollowUpCandidate{},
	}
	svc.loadPersistedState()
	svc.recomputeCountersLocked()
	return svc
}

func (s *AutoReplyService) seenPath() string {
	return filepath.Join(s.appDir, autoReplySeenFileName)
}

func (s *AutoReplyService) draftsPath() string {
	return filepath.Join(s.appDir, autoReplyDraftsFileName)
}

func (s *AutoReplyService) silentWatermarksPath() string {
	return filepath.Join(s.appDir, autoReplySilentWatermarksFileName)
}

func (s *AutoReplyService) loadPersistedState() {
	if raw, err := os.ReadFile(s.seenPath()); err == nil {
		m := make(map[string]int64)
		if json.Unmarshal(raw, &m) == nil {
			s.seen = m
		}
	}
	if raw, err := os.ReadFile(s.draftsPath()); err == nil {
		var list []ReplyDraftItem
		if json.Unmarshal(raw, &list) == nil && len(list) > 0 {
			for i := range list {
				if list[i].Status == "sending" {
					list[i].Status = "needs_review"
				}
			}
			s.drafts = list
		}
	}
	if raw, err := os.ReadFile(s.silentWatermarksPath()); err == nil {
		m := make(map[string]SilentLearnWatermark)
		if json.Unmarshal(raw, &m) == nil && len(m) > 0 {
			s.silentWatermarks = m
			s.silentBaselineReady = true
		}
	}
}

func (s *AutoReplyService) persistSilentWatermarksLocked() {
	if len(s.silentWatermarks) > 1500 {
		// Trim oldest entries if watermark map grows huge
		type kv struct {
			id string
			ts string
		}
		all := make([]kv, 0, len(s.silentWatermarks))
		for id, wm := range s.silentWatermarks {
			all = append(all, kv{id, wm.ObservedAt})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].ts > all[j].ts })
		kept := make(map[string]SilentLearnWatermark, 1000)
		for i := 0; i < len(all) && i < 1000; i++ {
			kept[all[i].id] = s.silentWatermarks[all[i].id]
		}
		s.silentWatermarks = kept
	}
	if b, err := json.MarshalIndent(s.silentWatermarks, "", "  "); err == nil {
		_ = atomicWritePrivateFile(s.silentWatermarksPath(), b)
	}
}

func (s *AutoReplyService) persistSeenLocked() {
	if len(s.seen) > maxPersistedSeenKeys {
		type kv struct {
			k string
			t int64
		}
		arr := make([]kv, 0, len(s.seen))
		for k, t := range s.seen {
			arr = append(arr, kv{k: k, t: t})
		}
		sort.Slice(arr, func(i, j int) bool { return arr[i].t > arr[j].t })
		kept := make(map[string]int64, maxPersistedSeenKeys)
		for i := 0; i < maxPersistedSeenKeys && i < len(arr); i++ {
			kept[arr[i].k] = arr[i].t
		}
		s.seen = kept
	}
	if b, err := json.MarshalIndent(s.seen, "", "  "); err == nil {
		_ = atomicWritePrivateFile(s.seenPath(), b)
	}
}

func (s *AutoReplyService) persistDraftsLocked() {
	if len(s.drafts) > maxPersistedDrafts {
		// Always keep all active pending items first, then most recent historical ones
		pending := make([]ReplyDraftItem, 0, len(s.drafts))
		done := make([]ReplyDraftItem, 0, len(s.drafts))
		for _, d := range s.drafts {
			if isActiveDraftStatus(d.Status) {
				pending = append(pending, d)
			} else {
				done = append(done, d)
			}
		}
		room := maxPersistedDrafts - len(pending)
		if room < 0 {
			room = 0
		}
		if len(done) > room {
			done = done[:room]
		}
		s.drafts = append(pending, done...)
	}
	if b, err := json.MarshalIndent(s.drafts, "", "  "); err == nil {
		_ = atomicWritePrivateFile(s.draftsPath(), b)
	}
}

func isActiveDraftStatus(st string) bool {
	return st == "unread_pending" || st == "needs_review" || st == "needs_human" || st == "sending" || st == "error"
}

func (s *AutoReplyService) recomputeCountersLocked() {
	pending := 0
	human := 0
	for _, d := range s.drafts {
		if d.Status == "needs_human" {
			human++
			pending++
		} else if d.Status == "needs_review" || d.Status == "unread_pending" || d.Status == "error" {
			pending++
		}
	}
	cutoff := time.Now().Add(-1 * time.Hour)
	kept := s.sentTimes[:0]
	for _, ts := range s.sentTimes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	s.sentTimes = kept
	s.status.PendingReview = pending
	s.status.NeedsHumanCount = human
	s.status.SentThisHour = len(s.sentTimes)
}

func (s *AutoReplyService) IsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

// IsSilentLearnOnly reports whether the service is currently in dedicated Silent-Scan Learning Mode
// where ALL automatic outbound replies and unread red-dot openings are physically locked off.
func (s *AutoReplyService) IsSilentLearnOnly() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running && s.silentLearnOnly
}

func (s *AutoReplyService) Snapshot() AutoReplySnapshot {
	_, memMeta := LoadMemoryArchive(s.appDir)
	var learnSnap LearningSnapshot
	if s.Learning != nil {
		learnSnap = s.Learning.Snapshot()
	}
	cfg := s.currentConfig(DefaultConfig())
	var vaultSnap VaultStatus
	if s.Vault != nil {
		vaultSnap = s.Vault.Snapshot(cfg)
	}
	var pbSnap PlaybookBankSnapshot
	if s.Playbook != nil {
		pbSnap = s.Playbook.Snapshot(cfg)
	}
	s.mu.Lock()
	s.recomputeCountersLocked()
	st := s.status
	draftsCopy := make([]ReplyDraftItem, len(s.drafts))
	copy(draftsCopy, s.drafts)
	lastFUScan := s.lastFollowUpScanAt
	fuCands := make([]FollowUpCandidate, len(s.followUpCandidates))
	copy(fuCands, s.followUpCandidates)
	nextFU := s.nextAutoFollowUpAt
	s.mu.Unlock()
	var fuSnap FollowUpSnapshot
	if s.FollowUp != nil {
		fuSnap = s.FollowUp.Snapshot(cfg, followUpNow(), lastFUScan, fuCands, nextFU)
	}
	return AutoReplySnapshot{
		Status:   st,
		Drafts:   draftsCopy,
		Memory:   memMeta,
		Learning: learnSnap,
		FollowUp: fuSnap,
		Vault:    vaultSnap,
		Playbook: pbSnap,
		Presets:  AIProviderPresets(),
	}
}

func (s *AutoReplyService) broadcastUpdate() {
	snap := s.Snapshot()
	s.bot.broadcast("ai_status", snap.Status)
	s.bot.broadcast("ai_drafts", snap.Drafts)
	s.bot.broadcast("ai_followup", snap.FollowUp)
	s.bot.broadcast("ai_vault", snap.Vault)
	s.bot.broadcast("ai_playbook", snap.Playbook)
}

func (s *AutoReplyService) currentConfig(fallback Config) Config {
	s.bot.mu.Lock()
	fn := s.bot.onConfigReload
	s.bot.mu.Unlock()
	if fn != nil {
		c := fn()
		c.Normalize()
		return c
	}
	fallback.Normalize()
	return fallback
}

func (s *AutoReplyService) seenKey(chatID, lastMsgID string) string {
	return strings.TrimSpace(chatID) + ":" + strings.TrimSpace(lastMsgID)
}

func aiModeLabel(mode string) string {
	switch mode {
	case "silent_learn":
		return "静默扫描学习模式（绝对禁发）"
	case "graduated_auto":
		return "毕业准入自发（仅满5次毕业句自发）"
	case "auto":
		return "旧版全自动模式"
	default:
		return "人工选发学习(0自发)"
	}
}

func (s *AutoReplyService) resetAccountSessionBaselineLocked() {
	s.knownSelfMid = make(map[string]string)
	s.knownOpenCustMid = make(map[string]string)
	s.debounce = make(map[string]*debounceEntry)
	s.baselineCaptured = false
}

func (s *AutoReplyService) updateOnlineIdentity(ident CurrentUserIdentity, fallbackAcc string) {
	acc := ident.DisplayAccount(fallbackAcc)
	nick := strings.TrimSpace(ident.Nick)
	s.mu.Lock()
	if acc != "" {
		s.status.LoggedInAccount = acc
	}
	if nick != "" {
		s.status.LoggedInNick = nick
	}
	s.status.WaitingVerify = false
	s.mu.Unlock()
}

func formatAccountDisplay(acc, nick string) string {
	acc = strings.TrimSpace(acc)
	nick = strings.TrimSpace(nick)
	if acc != "" && nick != "" {
		return fmt.Sprintf("%s（%s）", acc, nick)
	}
	if acc != "" {
		return acc
	}
	return nick
}

func (s *AutoReplyService) checkBatchMutualExclusion() error {
	s.bot.mu.Lock()
	batchState := s.bot.status.State
	s.bot.mu.Unlock()
	if batchState == "running" || batchState == "waiting_verify" || batchState == "paused" || batchState == "stopping" {
		return errors.New("当前正在执行批量切号任务，请先点击底部「停止」后再操作「AI 客服」")
	}
	return nil
}

// loginOrReuseSessionLocked must be called while holding s.opMu.
func (s *AutoReplyService) loginOrReuseSessionLocked(
	ctx context.Context,
	cfg Config,
	allowSwitch bool,
	isRelogin bool,
) (context.Context, CurrentUserIdentity, bool, error) {
	onProgress := func(msg string) {
		s.mu.Lock()
		s.status.StateText = msg
		s.status.WaitingVerify = false
		s.mu.Unlock()
		s.broadcastUpdate()
	}
	onVerifyOpen := func() {
		s.mu.Lock()
		s.status.WaitingVerify = true
		s.status.StateText = "请在左屏手动完成安全验证，完成后自动继续..."
		s.mu.Unlock()
		s.bot.Log("warn", "🤖 检测到安全验证弹窗，请直接在左侧可视化浏览器中手动完成验证，完成后将自动继续...")
		s.broadcastUpdate()
	}

	acc := AccountCred{
		Account:  strings.TrimSpace(cfg.AIReplyAccount),
		Password: cfg.AIReplyPassword,
	}
	browserCtx, ident, switched, err := s.bot.EnsureAccountLoggedIn(ctx, cfg, acc, allowSwitch, onProgress, onVerifyOpen)
	if err != nil {
		s.mu.Lock()
		s.status.WaitingVerify = false
		s.mu.Unlock()
		return nil, CurrentUserIdentity{}, false, err
	}

	s.updateOnlineIdentity(ident, acc.Account)
	s.mu.Lock()
	s.reloginFailures = 0
	s.status.LastError = ""
	if switched {
		s.resetAccountSessionBaselineLocked()
	}
	if s.running {
		if s.silentLearnOnly {
			s.status.StateText = "📚 静默扫描学习中（已物理锁死禁发，只录聊天 + 统计人工概率）"
		} else {
			s.status.StateText = "监听中（" + aiModeLabel(cfg.AIReplyMode) + "）"
		}
	}
	s.mu.Unlock()

	if switched {
		disp := formatAccountDisplay(ident.DisplayAccount(acc.Account), ident.Nick)
		if isRelogin {
			s.bot.Log("ok", "🔄 检测到客服号掉线，已自动重登 %s 并恢复运行！", disp)
		} else {
			s.bot.Log("ok", "🤖 已自动登录指定客服号：%s（已重置本号学习基线）", disp)
		}
	}
	s.broadcastUpdate()
	return browserCtx, ident, switched, nil
}

// LoginDesignatedAccount manually logs into (or verifies/reuses) the configured AI customer-service account without starting the watcher.
func (s *AutoReplyService) LoginDesignatedAccount(ctx context.Context, cfg Config) (AutoReplySnapshot, error) {
	cfg.Normalize()
	if err := s.checkBatchMutualExclusion(); err != nil {
		return s.Snapshot(), err
	}
	if strings.TrimSpace(cfg.AIReplyAccount) == "" {
		return s.Snapshot(), errors.New("请先填写「指定客服账号」后再点击立即登录")
	}
	if cfg.AIReplyPassword == "" {
		return s.Snapshot(), errors.New("请先填写指定客服账号对应的「登录密码」")
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	_, ident, switched, err := s.loginOrReuseSessionLocked(ctx, cfg, true, false)
	if err != nil {
		s.mu.Lock()
		s.status.LastError = err.Error()
		if !s.running {
			s.status.StateText = "登录失败：" + err.Error()
		}
		s.mu.Unlock()
		s.broadcastUpdate()
		return s.Snapshot(), err
	}

	disp := formatAccountDisplay(ident.DisplayAccount(cfg.AIReplyAccount), ident.Nick)
	if !switched {
		s.bot.Log("ok", "🤖 指定客服号 %s 已在聊天主页，已直接复用当前会话", disp)
	}
	s.mu.Lock()
	if !s.running {
		if switched {
			s.status.StateText = "已登录客服号 " + disp + "（待启动监听或静默学习）"
		} else {
			s.status.StateText = "客服号已在线 " + disp + "（待启动监听或静默学习）"
		}
	}
	s.mu.Unlock()
	s.broadcastUpdate()
	return s.Snapshot(), nil
}

// StartSilentLearning starts the dedicated hard-send-locked Silent-Scan Learning Mode:
// NEVER opens unread red-dot chats, NEVER sends any outbound reply, ONLY silently observes already-read
// private chats & muted/read groups, auto-uploads full transcripts to the Private GitHub Vault,
// and records real human (Question -> Reply) frequencies & empirical probabilities!
func (s *AutoReplyService) StartSilentLearning(cfg Config) error {
	cfg.Normalize()
	if strings.TrimSpace(cfg.AIReplyAccount) != "" && cfg.AIReplyPassword == "" {
		return errors.New("已填写指定客服账号，请同时填写登录密码（或清空账号栏沿用左屏当前账号）")
	}
	if err := s.checkBatchMutualExclusion(); err != nil {
		return err
	}

	s.mu.Lock()
	if s.running {
		wasSilent := s.silentLearnOnly
		s.mu.Unlock()
		if wasSilent {
			return errors.New("静默扫描学习模式已在运行中")
		}
		return errors.New("AI 红点客服监听正在运行中，请先点击停止后再切换静默扫描学习模式")
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	s.running = true
	s.silentLearnOnly = true
	s.runCancel = runCancel
	s.runDone = runDone
	s.debounce = make(map[string]*debounceEntry)
	s.reloginFailures = 0
	s.lastReloginAt = time.Time{}
	s.status.Running = true
	s.status.SilentLearnOnly = true
	s.status.Mode = "silent_learn"
	s.status.WaitingVerify = false
	s.status.StateText = "📚 静默扫描学习中（已物理锁死禁发，只录聊天 + 统计人工概率）"
	s.status.LastError = ""
	s.mu.Unlock()

	s.bot.Log("ok", "📚 已启动「静默扫描学习模式（绝对禁发）」：全程物理锁死 0 自动回复、不碰未读红点，只安静记录完整聊天、默认全自动上传私有仓库并统计人工回复频次与概率！")
	s.broadcastUpdate()

	go s.runPollLoop(runCtx, runDone, cfg)
	return nil
}

// Start manually activates the standalone AI red-dot monitor loop (or delegates to StartSilentLearning if mode=="silent_learn").
func (s *AutoReplyService) Start(cfg Config) error {
	cfg.Normalize()
	if cfg.AIReplyMode == "silent_learn" {
		return s.StartSilentLearning(cfg)
	}
	if len(ParseKeywordList(cfg.AIReplyKeywords)) == 0 {
		return errors.New("请先在「AI 客服」填写至少一个监控关键词（例如：关键词A, 关键词B，支持逗号或换行分隔）")
	}
	if strings.TrimSpace(cfg.AIReplyAccount) != "" && cfg.AIReplyPassword == "" {
		return errors.New("已填写指定客服账号，请同时填写登录密码（或清空账号栏沿用左屏当前账号）")
	}
	if strings.TrimSpace(cfg.AIReplyPrimaryKey) == "" && (!cfg.AIReplyFallbackEnabled || strings.TrimSpace(cfg.AIReplyFallbackKey) == "") {
		return errors.New("请先在「④ AI 大模型引擎」填写主通道 API Key（如 Gemini 或智谱免费 Key）")
	}

	// Mutual exclusion: never contend with batch account switching on the same Chrome browser
	if err := s.checkBatchMutualExclusion(); err != nil {
		return err
	}

	s.mu.Lock()
	if s.running {
		wasSilent := s.silentLearnOnly
		s.mu.Unlock()
		if wasSilent {
			return errors.New("当前正在静默扫描学习中，请先点击「停止静默学习」后再启动红点客服")
		}
		return errors.New("AI 红点客服监听已在运行中")
	}
	runCtx, runCancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	s.running = true
	s.silentLearnOnly = false
	s.runCancel = runCancel
	s.runDone = runDone
	s.debounce = make(map[string]*debounceEntry)
	s.reloginFailures = 0
	s.lastReloginAt = time.Time{}
	modeLabel := aiModeLabel(cfg.AIReplyMode)
	s.status.Running = true
	s.status.SilentLearnOnly = false
	s.status.Mode = cfg.AIReplyMode
	s.status.WaitingVerify = false
	if strings.TrimSpace(cfg.AIReplyAccount) != "" {
		s.status.StateText = "正在核验/自动登录客服号 " + strings.TrimSpace(cfg.AIReplyAccount) + "..."
	} else {
		s.status.StateText = "监听中（" + modeLabel + "）"
	}
	s.status.LastError = ""
	s.mu.Unlock()

	if strings.TrimSpace(cfg.AIReplyAccount) != "" {
		s.bot.Log("ok", "🤖 已手动启动「AI 红点客服」监听（%s，指定客服号：%s，关键词：%s）", modeLabel, cfg.AIReplyAccount, strings.Join(ParseKeywordList(cfg.AIReplyKeywords), " / "))
	} else {
		s.bot.Log("ok", "🤖 已手动启动「AI 红点客服」监听（%s，关键词：%s）", modeLabel, strings.Join(ParseKeywordList(cfg.AIReplyKeywords), " / "))
	}
	s.broadcastUpdate()

	go s.runPollLoop(runCtx, runDone, cfg)
	return nil
}

// Stop gracefully terminates either the AI red-dot monitor or Silent-Scan Learning mode.
func (s *AutoReplyService) Stop() {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	wasSilent := s.silentLearnOnly
	cancel := s.runCancel
	done := s.runDone
	s.running = false
	s.silentLearnOnly = false
	s.runCancel = nil
	s.status.Running = false
	s.status.SilentLearnOnly = false
	s.status.WaitingVerify = false
	s.status.StateText = "已停止（待人工启动监听或静默学习）"
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
	if wasSilent {
		s.bot.Log("warn", "📚 「静默扫描学习模式」已停止")
	} else {
		s.bot.Log("warn", "🤖 「AI 红点客服」监听已停止")
	}
	s.broadcastUpdate()
}

// StartMemorySyncDaemon runs an independent background memory-archive refresher so remote Google Docs
// (Markdown) stay fresh at process startup and every AIReplyMemorySyncMin minutes even before the red-dot
// watcher is started manually.
func (s *AutoReplyService) StartMemorySyncDaemon(ctx context.Context, getCfg func() Config) {
	if s == nil || getCfg == nil {
		return
	}
	syncOnce := func(isStartup bool) {
		cfg := getCfg()
		syncURL := strings.TrimSpace(cfg.AIReplyMemorySyncURL)
		if syncURL == "" {
			return
		}
		if !isStartup {
			if cfg.AIReplyMemorySyncMin <= 0 {
				return
			}
			s.mu.Lock()
			due := s.lastMemAt.IsZero() || time.Since(s.lastMemAt) >= time.Duration(cfg.AIReplyMemorySyncMin)*time.Minute
			if due {
				s.lastMemAt = time.Now()
			}
			s.mu.Unlock()
			if !due {
				return
			}
		} else {
			s.mu.Lock()
			s.lastMemAt = time.Now()
			s.mu.Unlock()
		}
		if meta, changed, err := SyncMemoryFromURL(ctx, s.appDir, syncURL); err == nil {
			if isStartup || changed {
				s.bot.Log("ok", "📘 后台保鲜同步记忆档案成功（共 %d 字，变更=%v）", meta.CharCount, changed)
			}
			s.bot.broadcast("ai_memory_update", meta)
		} else if ctx.Err() == nil {
			s.bot.Log("warn", "📘 后台保鲜同步记忆档案异常（继续沿用本地缓存）: %v", err)
		}
	}

	go func() {
		// Brief 2s delay on boot so HTTP server starts instantaneously
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
		syncOnce(true)

		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				syncOnce(false)
			}
		}
	}()
}

func (s *AutoReplyService) runPollLoop(runCtx context.Context, runDone chan struct{}, initialCfg Config) {
	defer close(runDone)

	// Optional initial remote memory sync if URL configured and stale/empty
	if strings.TrimSpace(initialCfg.AIReplyMemorySyncURL) != "" {
		s.mu.Lock()
		needsInitSync := s.lastMemAt.IsZero() || time.Since(s.lastMemAt) >= 2*time.Minute
		if needsInitSync {
			s.lastMemAt = time.Now()
		}
		s.mu.Unlock()
		if needsInitSync {
			if meta, changed, err := SyncMemoryFromURL(runCtx, s.appDir, initialCfg.AIReplyMemorySyncURL); err == nil {
				if changed {
					s.bot.Log("ok", "📘 已自动从云端同步最新记忆档案（%d 字）", meta.CharCount)
				}
				s.bot.broadcast("ai_memory_update", meta)
			} else {
				s.bot.Log("warn", "📘 启动时拉取云端记忆档案失败: %v", err)
			}
		}
	}

	// Startup designated-account check / auto-login / auto-switch
	if strings.TrimSpace(initialCfg.AIReplyAccount) != "" {
		s.opMu.Lock()
		_, ident, switched, err := s.loginOrReuseSessionLocked(runCtx, initialCfg, true, false)
		s.opMu.Unlock()
		if err != nil {
			if runCtx.Err() != nil {
				return
			}
			s.bot.Log("error", "🤖 启动自动登录指定客服号 %s 失败: %v", initialCfg.AIReplyAccount, err)
			s.mu.Lock()
			s.running = false
			s.runCancel = nil
			s.status.Running = false
			s.status.WaitingVerify = false
			s.status.LastError = err.Error()
			s.status.StateText = "启动登录失败：" + err.Error()
			s.mu.Unlock()
			s.broadcastUpdate()
			return
		}
		if !switched {
			disp := formatAccountDisplay(ident.DisplayAccount(initialCfg.AIReplyAccount), ident.Nick)
			s.bot.Log("ok", "🤖 指定客服号 %s 已在聊天主页，直接复用当前会话开始监听", disp)
		}
	}

	for {
		if runCtx.Err() != nil {
			return
		}
		cfg := s.currentConfig(initialCfg)

		// Periodic remote memory archive hot refresh
		if strings.TrimSpace(cfg.AIReplyMemorySyncURL) != "" && cfg.AIReplyMemorySyncMin > 0 {
			s.mu.Lock()
			due := time.Since(s.lastMemAt) >= time.Duration(cfg.AIReplyMemorySyncMin)*time.Minute
			if due {
				s.lastMemAt = time.Now()
			}
			s.mu.Unlock()
			if due {
				if meta, changed, err := SyncMemoryFromURL(runCtx, s.appDir, cfg.AIReplyMemorySyncURL); err == nil {
					if changed {
						s.bot.Log("ok", "📘 定时热同步记忆档案成功（内容已更新，共 %d 字）", meta.CharCount)
					}
					s.bot.broadcast("ai_memory_update", meta)
				} else if runCtx.Err() == nil {
					s.bot.Log("warn", "📘 定时同步记忆档案异常（继续沿用本地缓存）: %v", err)
				}
			}
		}

		// Check if batch bot somehow started
		s.bot.mu.Lock()
		batchState := s.bot.status.State
		s.bot.mu.Unlock()
		if batchState == "running" || batchState == "waiting_verify" {
			s.bot.Log("warn", "检测到批量切号任务正在运行，自动暂停 AI 红点监听")
			go s.Stop()
			return
		}

		if err := s.runScanCycle(runCtx, cfg, false); err != nil && runCtx.Err() == nil {
			s.mu.Lock()
			s.status.LastError = err.Error()
			if s.running {
				s.status.StateText = err.Error()
			}
			s.mu.Unlock()
			s.broadcastUpdate()
		}

		pollSec := cfg.AIReplyPollSec
		if pollSec < 3 {
			pollSec = 5
		}
		if !sleepCtx(runCtx, time.Duration(pollSec)*time.Second) {
			return
		}
	}
}

// ScanNow runs one immediate scan cycle (bypasses burst debounce wait for instant responsiveness).
// If left Chrome is logged out and a designated customer-service account+password is configured, it auto-logs in first;
// if left Chrome is already logged into any account, it scans without kicking or switching accounts.
func (s *AutoReplyService) ScanNow(ctx context.Context, cfg Config) (AutoReplySnapshot, error) {
	cfg.Normalize()
	if len(ParseKeywordList(cfg.AIReplyKeywords)) == 0 {
		return s.Snapshot(), errors.New("请先填写至少一个监控关键词")
	}
	err := s.runScanCycle(ctx, cfg, true)
	return s.Snapshot(), err
}

func (s *AutoReplyService) ensureBrowserForScanLocked(ctx context.Context, cfg Config, isManualScan bool) (context.Context, error) {
	browserCtx, _, err := s.bot.ensureBrowser(cfg, false)
	if err != nil {
		return nil, err
	}
	if s.bot.isBrowserOnHome(browserCtx) {
		s.mu.Lock()
		s.reloginFailures = 0
		needIdent := s.status.LoggedInAccount == ""
		s.mu.Unlock()
		if needIdent {
			ident := s.bot.fetchCurrentUserIdentity(ctx, browserCtx)
			if ident.DisplayAccount("") != "" || ident.Nick != "" {
				s.updateOnlineIdentity(ident, "")
			}
		}
		return browserCtx, nil
	}

	// Browser is NOT on chat home (either never logged in or dropped/kicked back to login screen).
	hasDesignated := strings.TrimSpace(cfg.AIReplyAccount) != "" && cfg.AIReplyPassword != ""
	if isManualScan {
		if !hasDesignated {
			return nil, errors.New("左侧浏览器尚未登录目标 IM 账号，请先在左屏手动登录，或填写指定客服账号与密码")
		}
		s.bot.Log("info", "🤖 立即扫描检测到左屏未登录，正在自动登录指定客服号 %s...", cfg.AIReplyAccount)
		bctx, _, _, lerr := s.loginOrReuseSessionLocked(ctx, cfg, false, false)
		return bctx, lerr
	}

	// Steady watcher polling path: enforce 24x7 auto-relogin policy with 30s cooldown & 3-strike guard.
	if !cfg.AIReplyAutoRelogin || !hasDesignated {
		return nil, errors.New("左侧浏览器尚未登录或已掉线，请在左屏重新登录，或填写指定客服账号密码并开启「掉线自动重登」")
	}

	s.mu.Lock()
	maxFails := s.maxReloginFailures
	if maxFails <= 0 {
		maxFails = 3
	}
	cool := s.reloginCooldown
	if cool <= 0 {
		cool = 30 * time.Second
	}
	if s.reloginFailures >= maxFails {
		fails := s.reloginFailures
		s.mu.Unlock()
		return nil, fmt.Errorf("客服号掉线自动重登已连续失败 %d 次，已暂停自动重试防锁号，请检查账号密码或点击「立即登录」", fails)
	}
	if !s.lastReloginAt.IsZero() && time.Since(s.lastReloginAt) < cool {
		remain := int((cool - time.Since(s.lastReloginAt)).Seconds())
		if remain < 1 {
			remain = 1
		}
		s.mu.Unlock()
		return nil, fmt.Errorf("检测到客服号掉线，%d 秒后自动重登 %s...", remain, cfg.AIReplyAccount)
	}
	s.lastReloginAt = time.Now()
	s.mu.Unlock()

	s.bot.Log("warn", "🔄 检测到客服号掉线退回登录页，正在自动重新登录 %s（强保 24×7 在线）...", cfg.AIReplyAccount)
	bctx, _, _, lerr := s.loginOrReuseSessionLocked(ctx, cfg, true, true)
	if lerr != nil {
		if ctx.Err() != nil {
			return nil, lerr
		}
		s.mu.Lock()
		s.reloginFailures++
		s.lastReloginAt = time.Now()
		fails := s.reloginFailures
		s.mu.Unlock()
		s.bot.Log("error", "🔄 自动重登客服号 %s 失败（第 %d/%d 次）: %v", cfg.AIReplyAccount, fails, maxFails, lerr)
		return nil, fmt.Errorf("掉线自动重登失败（第 %d/%d 次）: %w", fails, maxFails, lerr)
	}
	return bctx, nil
}

func (s *AutoReplyService) ensureLoggedInBrowser(ctx context.Context, cfg Config) (context.Context, error) {
	browserCtx, _, err := s.bot.ensureBrowser(cfg, false)
	if err != nil {
		return nil, err
	}
	if !s.bot.isBrowserOnHome(browserCtx) {
		return nil, errors.New("左侧浏览器尚未登录目标 IM 账号，请先在左屏完成登录或点击「立即登录」")
	}
	return browserCtx, nil
}

type chatListScanResult struct {
	CurrUID        string           `json:"curruid"`
	ChatOn         string           `json:"chat_on"`
	ActiveLastMid  string           `json:"active_last_mid"`
	ActiveLastUID  string           `json:"active_last_uid"`
	ActiveLastRole string           `json:"active_last_role"` // "customer" | "self" | ""
	ActiveLastText string           `json:"active_last_text"`
	Total          int              `json:"total"`
	Source         string           `json:"source"`
	Items          []UnreadChatItem `json:"items"`
}

func scanChatListFromBrowser(browserCtx context.Context) (chatListScanResult, error) {
	ctx, cancel := context.WithTimeout(browserCtx, 6*time.Second)
	defer cancel()
	const js = `(() => {
		const appVue = document.querySelector('#app') && document.querySelector('#app').__vue__;
		const store = appVue && appVue.$store;
		const findComp = (vm, pred, d = 0) => {
			if (!vm || d > 10) return null;
			if (pred(vm)) return vm;
			const ch = vm.$children || [];
			for (let i = 0; i < ch.length; i++) {
				const f = findComp(ch[i], pred, d + 1);
				if (f) return f;
			}
			return null;
		};
		let chatList = store && store.state && store.state.Ws && Array.isArray(store.state.Ws.chatList)
			? store.state.Ws.chatList : null;
		if (!chatList && appVue) {
			const clComp = findComp(appVue, vm => Array.isArray(vm.chatList));
			if (clComp) chatList = clComp.chatList;
		}
		const currUid = String(
			(store && store.state && store.state.User && (store.state.User.currUid || (store.state.User.currUser && store.state.User.currUser.id)))
			|| ''
		);
		const wsState = store && store.state && store.state.Ws;
		const chatOn = String((wsState && wsState.chatOn) || '');

		// Inspect the currently open chat's trailing non-system message so incoming customer messages
		// are detected even when Tio-IM suppresses the red dot (notreadcount == 0) while the chat is open!
		let activeLastMid = '';
		let activeLastUid = '';
		let activeLastRole = '';
		let activeLastText = '';
		const stripHtml = (s) => String(s || '').replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ').trim();
		const msgList = wsState && Array.isArray(wsState.MessageList) ? wsState.MessageList : null;
		if (chatOn && Array.isArray(msgList) && msgList.length > 0) {
			for (let i = msgList.length - 1; i >= 0; i--) {
				const m = msgList[i];
				if (!m) continue;
				const mType = Number(m.type || 0);
				if (mType === 3 || mType === 4 || Number(m.sendbysys || 0) === 1) continue;
				const mid = String(m.mid || m.id || '');
				const uid = String(m.uid || m.f || '');
				let role = '';
				if (mType === 1 || (currUid && uid && uid === currUid)) role = 'self';
				else if (mType === 2 || (currUid && uid && uid !== currUid)) role = 'customer';
				activeLastMid = mid;
				activeLastUid = uid;
				activeLastRole = role;
				activeLastText = stripHtml(m.html || m.c || m.text || '');
				break;
			}
		} else if (chatOn) {
			const nodes = Array.from(document.querySelectorAll('#msgcontainer li.msg-col'));
			for (let i = nodes.length - 1; i >= 0; i--) {
				const n = nodes[i];
				if (n.classList.contains('msg-center-col')) continue;
				activeLastMid = String(n.dataset.mid || n.id || '');
				activeLastRole = n.classList.contains('msg-right-col') ? 'self' : 'customer';
				activeLastText = (n.innerText || n.textContent || '').trim();
				break;
			}
		}

		const badgeSel = '.chat-notread, .msgfreeNotread, .el-badge__content, .red-dot, .unread-dot, .unread-badge, .notread-num, [data-unread="true"], [data-unread="1"]';
		const isElVisible = (el) => {
			if (!el) return false;
			try {
				const st = window.getComputedStyle ? window.getComputedStyle(el) : null;
				if (st && (st.display === 'none' || st.visibility === 'hidden' || parseFloat(st.opacity || '1') === 0)) return false;
			} catch (e) {}
			return !!(el.offsetParent !== null || (el.getClientRects && el.getClientRects().length > 0));
		};
		const colHasUnreadBadge = (col) => {
			if (!col) return false;
			const badges = col.querySelectorAll(badgeSel);
			for (const b of badges) {
				if (!isElVisible(b)) continue;
				const txt = (b.innerText || b.textContent || '').trim();
				if (txt === '0') continue;
				return true;
			}
			return false;
		};
		const domUnreadIds = new Set();
		const domUnreadNames = new Set();
		const allDomCols = Array.from(document.querySelectorAll('#tioim-chat-list .chat-col'));
		for (const col of allDomCols) {
			if (!colHasUnreadBadge(col)) continue;
			const vItem = col.__vue__ && (col.__vue__.item || col.__vue__.chat || col.__vue__.chatItem);
			const colId = String(
				col.dataset.chatId || col.dataset.id || col.getAttribute('chatlinkid') || col.getAttribute('data-chatlinkid') ||
				(vItem && (vItem.id || vItem.chatlinkid)) || ''
			);
			const nameEl = col.querySelector('.chat-name');
			const colName = nameEl ? (nameEl.innerText || nameEl.textContent || '').trim() : '';
			if (colId) domUnreadIds.add(colId);
			else if (colName) domUnreadNames.add(colName);
		}

		if (Array.isArray(chatList) && chatList.length > 0) {
			return {
				curruid: currUid,
				chat_on: chatOn,
				active_last_mid: activeLastMid,
				active_last_uid: activeLastUid,
				active_last_role: activeLastRole,
				active_last_text: activeLastText,
				total: chatList.length,
				source: 'vuex',
				items: chatList.map(c => {
					const cid = String(c.id || c.chatlinkid || '');
					const cname = String(c.name || '').trim();
					const nrc = Math.max(
						Number(c.notreadcount || 0),
						Number(c.unreadCount || 0),
						Number(c.notReadCount || 0),
						Number(c.notread || 0)
					);
					const rf = Number(c.readflag || 0);
					const arf = Number(c.atreadflag || 0);
					const domUnread = !!(
						(cid && domUnreadIds.has(cid)) ||
						(cname && domUnreadNames.has(cname))
					);
					return {
						id: cid,
						name: String(c.name || ''),
						chatmode: Number(c.chatmode || 1),
						notreadcount: nrc,
						readflag: rf,
						atreadflag: arf,
						dom_has_unread: domUnread,
						msgfreeflag: Number(c.msgfreeflag || 2),
						lastmsgid: String(c.lastmsgid || ''),
						lastmsguid: String(c.lastmsguid || ''),
						msgresume: String(c.msgresume || ''),
						sendtime: String(c.sendtime || c.t || c.updatetime || ''),
						toreadflag: Number(c.toreadflag || 0)
					};
				})
			};
		}

		// DOM fallback for non-Vue or mock pages
		const items = allDomCols.map((col, idx) => {
			const nameEl = col.querySelector('.chat-name');
			const name = nameEl ? (nameEl.innerText || nameEl.textContent || '').trim() : '';
			const badgeEl = col.querySelector(badgeSel);
			let unread = Number(col.dataset.notreadcount || 0);
			let domUnread = false;
			if (badgeEl && isElVisible(badgeEl)) {
				const txt = (badgeEl.innerText || badgeEl.textContent || '').trim();
				if (txt !== '0') {
					domUnread = true;
					const raw = txt.replace(/[^0-9]/g, '');
					const parsed = raw ? parseInt(raw, 10) : 1;
					if (parsed > unread) unread = parsed;
				}
			}
			const rf = Number(col.dataset.readflag || 0);
			const arf = Number(col.dataset.atreadflag || 0);
			const resumeEl = col.querySelector('.chat-last-bot, .chat-last-msg');
			const resume = resumeEl ? (resumeEl.innerText || resumeEl.textContent || '').trim() : '';
			const timeEl = col.querySelector('.chat-time, .chat-last-time');
			const domTime = timeEl ? (timeEl.innerText || timeEl.textContent || '').trim() : '';
			return {
				id: String(col.dataset.chatId || col.dataset.id || ('dom_' + idx + '_' + name)),
				name: name,
				chatmode: Number(col.dataset.chatmode || 1),
				notreadcount: unread,
				readflag: rf,
				atreadflag: arf,
				dom_has_unread: domUnread,
				msgfreeflag: Number(col.dataset.msgfreeflag || 2),
				lastmsgid: String(col.dataset.lastmsgid || (resume + '_' + unread)),
				lastmsguid: String(col.dataset.lastmsguid || ''),
				msgresume: resume,
				sendtime: String(col.dataset.sendtime || domTime || ''),
				toreadflag: Number(col.dataset.toreadflag || 0)
			};
		});
		return {
			curruid: currUid,
			chat_on: chatOn,
			active_last_mid: activeLastMid,
			active_last_uid: activeLastUid,
			active_last_role: activeLastRole,
			active_last_text: activeLastText,
			total: items.length,
			source: 'dom',
			items
		};
	})()`
	return chromedp.Run(ctx, chromedp.Evaluate[chatListScanResult](js))
}

// chatOpenGuard configures the single-frame atomic pre-click shield executed synchronously inside
// the browser right before clicking any chat item (0ms TOCTOU gap).
type chatOpenGuard struct {
	ForbidUnread          bool   // hard block opening if ANY Vuex/DOM unread signal is detected
	AllowMutedGroupUnread bool   // opt-in exception for muted groups (chatmode==2 && msgfreeflag==1 && atreadflag!=2)
	ExpectedLastMid       string // if non-empty, abort with SKIP_NEW_MSG_RACE if live lastmsgid changed since scan
	RequireExactID        bool   // disable loose contactName fallback to prevent duplicate-name red-dot collisions
}

type browserOpenAttemptResult struct {
	Opened  string `json:"opened"`
	Skipped string `json:"skipped"`
}

func openChatByIDInBrowser(runCtx, browserCtx context.Context, chatID, contactName string) (string, error) {
	opened, _, err := openChatByIDInBrowserWithGuard(runCtx, browserCtx, chatID, contactName, chatOpenGuard{})
	return opened, err
}

// openChatByIDInBrowserWithGuard opens a chat by ID while optionally running a synchronous single-tick
// zero-red-dot atomic guard inside Chrome immediately before invoking chatColClick/click.
// If the guard aborts to protect a red dot, it returns ("", skipReason, nil) with ZERO click executed!
func openChatByIDInBrowserWithGuard(
	runCtx, browserCtx context.Context,
	chatID, contactName string,
	guard chatOpenGuard,
) (string, string, error) {
	js := fmt.Sprintf(`((chatID, contactName, forbidUnread, allowMutedGrp, expectedLastMid, requireExactID) => {
		const badgeSel = '.chat-notread, .msgfreeNotread, .el-badge__content, .red-dot, .unread-dot, .unread-badge, .notread-num, [data-unread="true"], [data-unread="1"]';
		const isElVisible = (el) => {
			if (!el) return false;
			try {
				const st = window.getComputedStyle ? window.getComputedStyle(el) : null;
				if (st && (st.display === 'none' || st.visibility === 'hidden' || parseFloat(st.opacity || '1') === 0)) return false;
			} catch (e) {}
			return !!(el.offsetParent !== null || (el.getClientRects && el.getClientRects().length > 0));
		};
		const colHasUnreadBadge = (col) => {
			if (!col) return false;
			const badges = col.querySelectorAll(badgeSel);
			for (const b of badges) {
				if (!isElVisible(b)) continue;
				const txt = (b.innerText || b.textContent || '').trim();
				if (txt === '0') continue;
				return true;
			}
			return false;
		};
		const domUnreadIds = new Set();
		const domUnreadNames = new Set();
		const allCols = Array.from(document.querySelectorAll('#tioim-chat-list .chat-col'));
		if (forbidUnread) {
			for (const col of allCols) {
				if (!colHasUnreadBadge(col)) continue;
				const vItem = col.__vue__ && (col.__vue__.item || col.__vue__.chat || col.__vue__.chatItem);
				const colId = String(
					col.dataset.chatId || col.dataset.id || col.getAttribute('chatlinkid') || col.getAttribute('data-chatlinkid') ||
					(vItem && (vItem.id || vItem.chatlinkid)) || ''
				);
				const nameEl = col.querySelector('.chat-name');
				const colName = nameEl ? (nameEl.innerText || nameEl.textContent || '').trim() : '';
				if (colId) domUnreadIds.add(colId);
				else if (colName) domUnreadNames.add(colName);
			}
		}

		const appVue = document.querySelector('#app') && document.querySelector('#app').__vue__;
		const findComp = (vm, pred, d = 0) => {
			if (!vm || d > 10) return null;
			if (pred(vm)) return vm;
			const ch = vm.$children || [];
			for (let i = 0; i < ch.length; i++) {
				const f = findComp(ch[i], pred, d + 1);
				if (f) return f;
			}
			return null;
		};
		const clComp = findComp(appVue, vm => Array.isArray(vm.chatList) && typeof vm.chatColClick === 'function');
		if (clComp) {
			let item = null;
			if (chatID) item = clComp.chatList.find(c => String(c.id || c.chatlinkid || '') === chatID);
			if (!item && !requireExactID && contactName) {
				item = clComp.chatList.find(c => String(c.name || '') === contactName);
			}
			if (item) {
				if (forbidUnread) {
					const cid = String(item.id || item.chatlinkid || '');
					const cname = String(item.name || '').trim();
					const chatMode = Number(item.chatmode || 1);
					const msgFree = Number(item.msgfreeflag || 2);
					const nrc = Math.max(
						Number(item.notreadcount || 0),
						Number(item.unreadCount || 0),
						Number(item.notReadCount || 0),
						Number(item.notread || 0)
					);
					const rf = Number(item.readflag || 0);
					const arf = Number(item.atreadflag || 0);
					const domUnread = !!((cid && domUnreadIds.has(cid)) || (cname && domUnreadNames.has(cname)));
					if (arf === 2) {
						return { opened: '', skipped: 'SKIP_UNREAD_VUEX:atreadflag=2' };
					}
					const mutedAllowed = !!(allowMutedGrp && chatMode === 2 && msgFree === 1);
					if (!mutedAllowed) {
						if (nrc > 0) return { opened: '', skipped: 'SKIP_UNREAD_VUEX:notreadcount=' + nrc };
						if (rf === 2) return { opened: '', skipped: 'SKIP_UNREAD_VUEX:readflag=2' };
						if (domUnread) return { opened: '', skipped: 'SKIP_UNREAD_DOM_BADGE' };
					}
					const liveLastMid = String(item.lastmsgid || '');
					if (expectedLastMid && liveLastMid && liveLastMid !== expectedLastMid) {
						return { opened: '', skipped: 'SKIP_NEW_MSG_RACE:' + expectedLastMid + '->' + liveLastMid };
					}
				}
				clComp.chatColClick(item);
				return { opened: String(item.name || contactName || chatID), skipped: '' };
			}
			if (requireExactID) {
				return { opened: '', skipped: 'SKIP_EXACT_ID_NOT_FOUND' };
			}
		}
		// DOM fallback
		for (const col of allCols) {
			const id = String(col.dataset.chatId || col.dataset.id || col.getAttribute('chatlinkid') || '');
			const nEl = col.querySelector('.chat-name');
			const n = nEl ? (nEl.innerText || nEl.textContent || '').trim() : '';
			const matched = requireExactID
				? !!(chatID && id === chatID)
				: !!((chatID && id === chatID) || (contactName && n === contactName));
			if (matched) {
				if (forbidUnread) {
					const chatMode = Number(col.dataset.chatmode || 1);
					const msgFree = Number(col.dataset.msgfreeflag || 2);
					const nrc = Number(col.dataset.notreadcount || 0);
					const rf = Number(col.dataset.readflag || 0);
					const arf = Number(col.dataset.atreadflag || 0);
					const hasDomBadge = colHasUnreadBadge(col);
					if (arf === 2) return { opened: '', skipped: 'SKIP_UNREAD_DOM:atreadflag=2' };
					const mutedAllowed = !!(allowMutedGrp && chatMode === 2 && msgFree === 1);
					if (!mutedAllowed) {
						if (nrc > 0) return { opened: '', skipped: 'SKIP_UNREAD_DOM:notreadcount=' + nrc };
						if (rf === 2) return { opened: '', skipped: 'SKIP_UNREAD_DOM:readflag=2' };
						if (hasDomBadge) return { opened: '', skipped: 'SKIP_UNREAD_DOM_BADGE' };
					}
					const domLastMid = String(col.dataset.lastmsgid || '');
					if (expectedLastMid && domLastMid && domLastMid !== expectedLastMid) {
						return { opened: '', skipped: 'SKIP_NEW_MSG_RACE:' + expectedLastMid + '->' + domLastMid };
					}
				}
				col.click();
				return { opened: n || contactName || chatID, skipped: '' };
			}
		}
		return { opened: '', skipped: '' };
	})(%q, %q, %t, %t, %q, %t)`, chatID, contactName, guard.ForbidUnread, guard.AllowMutedGroupUnread, strings.TrimSpace(guard.ExpectedLastMid), guard.RequireExactID)

	ctx, cancel := context.WithTimeout(browserCtx, 6*time.Second)
	res, err := chromedp.Run(ctx, chromedp.Evaluate[browserOpenAttemptResult](js))
	cancel()
	if err != nil {
		return "", "", err
	}
	if res.Skipped != "" {
		return "", res.Skipped, nil
	}
	opened := res.Opened
	if opened == "" {
		return "", "", fmt.Errorf("未在会话列表中找到客户「%s」", contactName)
	}
	// Wait for #chat-editor and message list to populate, then confirm message count & last mid stabilize
	// across two consecutive 450ms checks (capped at 3.2s) so all recent 20 messages finish loading before scraping.
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if runCtx.Err() != nil {
			return "", "", context.Canceled
		}
		c2, cancel2 := context.WithTimeout(browserCtx, 3*time.Second)
		ready, _ := chromedp.Run(c2, chromedp.Evaluate[bool](fmt.Sprintf(`((wantId) => {
			const ed = document.querySelector('#chat-editor');
			if (!ed || ed.offsetParent === null) return false;
			const appVue = document.querySelector('#app') && document.querySelector('#app').__vue__;
			const ws = appVue && appVue.$store && appVue.$store.state && appVue.$store.state.Ws;
			if (ws && wantId && String(ws.chatOn || '') && String(ws.chatOn) !== wantId) return false;
			const hasMsgs = (ws && Array.isArray(ws.MessageList) && ws.MessageList.length > 0)
				|| document.querySelectorAll('#msgcontainer li.msg-col').length > 0;
			return hasMsgs;
		})(%q)`, chatID)))
		cancel2()
		if ready {
			break
		}
		if !sleepCtx(runCtx, 250*time.Millisecond) {
			return "", "", context.Canceled
		}
	}

	stableDeadline := time.Now().Add(3200 * time.Millisecond)
	prevSig := ""
	stableStreak := 0
	for time.Now().Before(stableDeadline) {
		if runCtx.Err() != nil {
			return "", "", context.Canceled
		}
		c3, cancel3 := context.WithTimeout(browserCtx, 2*time.Second)
		sig, _ := chromedp.Run(c3, chromedp.Evaluate[string](fmt.Sprintf(`((wantId) => {
			const appVue = document.querySelector('#app') && document.querySelector('#app').__vue__;
			const ws = appVue && appVue.$store && appVue.$store.state && appVue.$store.state.Ws;
			if (ws && Array.isArray(ws.MessageList) && ws.MessageList.length > 0 && (!wantId || !ws.chatOn || String(ws.chatOn) === wantId)) {
				const last = ws.MessageList[ws.MessageList.length - 1] || {};
				return String(ws.MessageList.length) + ':' + String(last.mid || last.id || '');
			}
			const rows = document.querySelectorAll('#msgcontainer li.msg-col');
			if (rows.length > 0) {
				const lastEl = rows[rows.length - 1];
				return String(rows.length) + ':' + String(lastEl.getAttribute('mid') || lastEl.getAttribute('data-mid') || lastEl.id || '');
			}
			return '';
		})(%q)`, chatID)))
		cancel3()
		if sig != "" && sig == prevSig {
			stableStreak++
			if stableStreak >= 2 {
				break
			}
		} else {
			prevSig = sig
			stableStreak = 0
		}
		if !sleepCtx(runCtx, 450*time.Millisecond) {
			return "", "", context.Canceled
		}
	}
	return opened, "", nil
}

type chatHistoryPageState struct {
	Count     int    `json:"count"`
	OldestMid string `json:"oldest_mid"`
	NewestMid string `json:"newest_mid"`
	Triggered bool   `json:"triggered"`
}

// loadFullChatHistoryInBrowser breaks Tio-IM's default 20-message single-page limit during silent learning / catch-up:
// it scrolls the message list container to top (plus Vue component pagination fallback) page by page until reaching
// the earliest message, maxPages/maxMessages cap, stopBeforeMid watermark (for incremental scans), user mouse yield,
// OR an incoming brand-new message detected on newest_mid (newMsgArrived=true -> caller immediately exits chat!).
func loadFullChatHistoryInBrowser(
	runCtx, browserCtx context.Context,
	chatID string,
	maxPages, maxMessages int,
	stopBeforeMid string,
	shouldYield func() bool,
) (pagesLoaded int, totalLoaded int, newMsgArrived bool) {
	if maxPages <= 0 {
		maxPages = 20
	}
	if maxPages > 50 {
		maxPages = 50
	}
	if maxMessages < 40 {
		maxMessages = 400
	}
	if maxMessages > 1000 {
		maxMessages = 1000
	}
	stopMid := strings.TrimSpace(stopBeforeMid)

	readState := func() (chatHistoryPageState, bool) {
		c, cancel := context.WithTimeout(browserCtx, 2500*time.Millisecond)
		defer cancel()
		js := fmt.Sprintf(`((wantId) => {
			const appVue = document.querySelector('#app') && document.querySelector('#app').__vue__;
			const ws = appVue && appVue.$store && appVue.$store.state && appVue.$store.state.Ws;
			if (ws && Array.isArray(ws.MessageList) && ws.MessageList.length > 0 && (!wantId || !ws.chatOn || String(ws.chatOn) === wantId)) {
				const vis = ws.MessageList.filter(m => m && !m.delwhere && m.singleshow !== false);
				if (vis.length > 0) {
					return {
						count: vis.length,
						oldest_mid: String(vis[0].mid || vis[0].id || ''),
						newest_mid: String(vis[vis.length - 1].mid || vis[vis.length - 1].id || ''),
						triggered: false
					};
				}
			}
			const rows = Array.from(document.querySelectorAll('#msgcontainer li.msg-col'));
			if (rows.length > 0) {
				return {
					count: rows.length,
					oldest_mid: String(rows[0].getAttribute('mid') || rows[0].getAttribute('data-mid') || rows[0].id || ''),
					newest_mid: String(rows[rows.length - 1].getAttribute('mid') || rows[rows.length - 1].getAttribute('data-mid') || rows[rows.length - 1].id || ''),
					triggered: false
				};
			}
			return { count: 0, oldest_mid: '', newest_mid: '', triggered: false };
		})(%q)`, chatID)
		st, err := chromedp.Run(c, chromedp.Evaluate[chatHistoryPageState](js))
		return st, err == nil
	}

	hasStopMidLoaded := func() bool {
		if stopMid == "" {
			return false
		}
		c, cancel := context.WithTimeout(browserCtx, 2*time.Second)
		defer cancel()
		js := fmt.Sprintf(`((wantId, targetMid) => {
			const appVue = document.querySelector('#app') && document.querySelector('#app').__vue__;
			const ws = appVue && appVue.$store && appVue.$store.state && appVue.$store.state.Ws;
			if (ws && Array.isArray(ws.MessageList) && (!wantId || !ws.chatOn || String(ws.chatOn) === wantId)) {
				return ws.MessageList.some(m => m && String(m.mid || m.id || '') === targetMid);
			}
			return !!document.querySelector('#msgcontainer li.msg-col[mid="' + targetMid + '"]');
		})(%q, %q)`, chatID, stopMid)
		found, err := chromedp.Run(c, chromedp.Evaluate[bool](js))
		return err == nil && found
	}

	triggerLoadOlder := func(tryVueMethod bool) bool {
		c, cancel := context.WithTimeout(browserCtx, 3*time.Second)
		defer cancel()
		js := fmt.Sprintf(`((tryVue) => {
			let fired = false;
			// 1. Check explicit "load more / older messages" button if present
			const moreBtns = Array.from(document.querySelectorAll('#msgcontainer .more-msg, #msgcontainer .load-more, .msg-more, .chat-more-msg, #msgcontainer button, #msgcontainer a'));
			for (const b of moreBtns) {
				const t = (b.innerText || b.textContent || '').trim();
				if (t && /(更多|历史|加载)/.test(t) && b.offsetParent !== null) {
					try { b.click(); fired = true; } catch (e) {}
					break;
				}
			}
			// 2. Locate true scrollable container (#msgcontainer or nearest scrollable ancestor) and trigger top-scroll + wheel
			const base = document.querySelector('#msgcontainer');
			let scroller = null;
			for (let el = base; el && el !== document.body; el = el.parentElement) {
				if (el.scrollHeight > el.clientHeight + 8) {
					scroller = el;
					break;
				}
			}
			if (!scroller) scroller = base;
			if (scroller) {
				try {
					if (scroller.scrollTop === 0 && scroller.scrollHeight > scroller.clientHeight + 16) {
						scroller.scrollTop = Math.min(80, scroller.scrollHeight - scroller.clientHeight);
					}
					scroller.scrollTop = 0;
					scroller.dispatchEvent(new Event('scroll', { bubbles: true }));
					scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: -800, bubbles: true }));
					fired = true;
				} catch (e) {}
			}
			// 3. Fallback: invoke native Tio-IM Vue message pagination method if exposed
			if (tryVue) {
				const appVue = document.querySelector('#app') && document.querySelector('#app').__vue__;
				const findComp = (vm, pred, d = 0) => {
					if (!vm || d > 10) return null;
					if (pred(vm)) return vm;
					for (const ch of (vm.$children || [])) {
						const f = findComp(ch, pred, d + 1);
						if (f) return f;
					}
					return null;
				};
				const mc = findComp(appVue, vm => Array.isArray(vm.MessageList) || (vm.$el && vm.$el.querySelector && vm.$el.querySelector('#msgcontainer')));
				if (mc) {
					const methodNames = ['getChatMsgList', 'getMsgList', 'loadMoreMsg', 'loadMore', 'chatOnScroll', 'msgListScroll'];
					for (const fn of methodNames) {
						if (typeof mc[fn] === 'function') {
							try {
								mc[fn]({ target: scroller || { scrollTop: 0 } });
								fired = true;
								break;
							} catch (e) {}
						}
					}
				}
			}
			return fired;
		})(%t)`, tryVueMethod)
		ok, err := chromedp.Run(c, chromedp.Evaluate[bool](js))
		return err == nil && ok
	}

	cur, ok := readState()
	if !ok || cur.Count == 0 {
		return 0, 0, false
	}
	initialNewestMid := strings.TrimSpace(cur.NewestMid)
	totalLoaded = cur.Count
	if totalLoaded >= maxMessages || hasStopMidLoaded() {
		return 0, totalLoaded, false
	}

	noGrowthStreak := 0
	for page := 0; page < maxPages; page++ {
		if runCtx.Err() != nil {
			break
		}
		if shouldYield != nil && shouldYield() {
			break
		}
		if totalLoaded >= maxMessages || hasStopMidLoaded() {
			break
		}
		prevCount := cur.Count
		prevOldest := cur.OldestMid

		// Trigger DOM scroll first; on retry streak >= 1 also try Vue method fallback
		triggerLoadOlder(noGrowthStreak >= 1)

		grew := false
		waitDeadline := time.Now().Add(2200 * time.Millisecond)
		for time.Now().Before(waitDeadline) {
			if runCtx.Err() != nil {
				return pagesLoaded, totalLoaded, newMsgArrived
			}
			if !sleepCtx(runCtx, 220*time.Millisecond) {
				return pagesLoaded, totalLoaded, newMsgArrived
			}
			next, nok := readState()
			if !nok {
				continue
			}
			if initialNewestMid != "" && strings.TrimSpace(next.NewestMid) != "" && strings.TrimSpace(next.NewestMid) != initialNewestMid {
				totalLoaded = next.Count
				return pagesLoaded, totalLoaded, true
			}
			if next.Count > prevCount || (next.OldestMid != "" && next.OldestMid != prevOldest) {
				cur = next
				totalLoaded = next.Count
				pagesLoaded++
				grew = true
				noGrowthStreak = 0
				// Brief settle pause so DOM/Vuex batch finishes before next page trigger
				_ = sleepCtx(runCtx, 180*time.Millisecond)
				break
			}
		}
		if !grew {
			noGrowthStreak++
			if noGrowthStreak >= 2 {
				break // Reached true beginning of chat history!
			}
		}
	}
	return pagesLoaded, totalLoaded, false
}

type scrapedActiveChat struct {
	ChatID      string               `json:"chat_id"`
	ContactName string               `json:"contact_name"`
	CurrUID     string               `json:"curruid"`
	Messages    []ChatMessageContext `json:"messages"`
}

func scrapeActiveChatMessages(browserCtx context.Context, limit int) (scrapedActiveChat, error) {
	if limit < 5 {
		limit = 20
	}
	timeout := 6 * time.Second
	if limit > 60 {
		timeout = 12 * time.Second
	}
	ctx, cancel := context.WithTimeout(browserCtx, timeout)
	defer cancel()
	js := fmt.Sprintf(`((limit) => {
		const stripHtml = (raw) => {
			if (!raw) return '';
			const div = document.createElement('div');
			div.innerHTML = String(raw).replace(/<br\s*\/?>/gi, '\n');
			return (div.textContent || div.innerText || '').trim();
		};
		const appVue = document.querySelector('#app') && document.querySelector('#app').__vue__;
		const store = appVue && appVue.$store;
		const ws = store && store.state && store.state.Ws;
		const currUid = String((store && store.state && store.state.User && (store.state.User.currUid || (store.state.User.currUser && store.state.User.currUser.id))) || '');
		let chatId = String((ws && ws.chatOn) || '');
		let contactName = String((ws && ws.chatInfo && ws.chatInfo.name) || '');
		if (!contactName) {
			const activeEl = document.querySelector('#tioim-chat-list .chat-col.active .chat-name')
				|| document.querySelector('.chat-top .chat-name, .msg-top .chat-name, .chat-header .name');
			if (activeEl) contactName = (activeEl.innerText || activeEl.textContent || '').trim();
		}
		if (!chatId) {
			const actCol = document.querySelector('#tioim-chat-list .chat-col.active');
			if (actCol) chatId = String(actCol.dataset.chatId || actCol.dataset.id || ('dom_' + contactName));
		}

		let resServer = '';
		try {
			const confRaw = sessionStorage.getItem('tiocomconfig') || localStorage.getItem('tiocomconfig');
			if (confRaw) {
				const conf = JSON.parse(confRaw);
				if (conf && conf.res_server) {
					resServer = String(conf.res_server).trim().replace(/\/+$/, '');
				}
			}
		} catch (e) {}

		const formatContent = (ct, cRaw, htmlRaw, bodyData) => {
			const c = String(cRaw || '');
			let h = stripHtml(htmlRaw || '');
			switch (Number(ct || 1)) {
				case 1: return stripHtml(c || htmlRaw);
				case 4: return '[语音消息]';
				case 5: return '[视频消息]';
				case 6: return '[图片消息]';
				case 15: return '[GIF表情包]';
				case 8: {
					if (!h && bodyData && bodyData.text) h = stripHtml(bodyData.text);
					if (!h && c.trim().startsWith('{')) {
						try {
							const p = JSON.parse(c);
							if (p && p.text) h = stripHtml(p.text);
						} catch (e) {}
					}
					return h ? ('[图文消息] ' + h) : '[图文消息]';
				}
				case 9: return '[文件消息]';
				case 12: return '[红包消息]';
				default: return stripHtml(h || c) || ('[类型' + ct + '消息]');
			}
		};

		// Replicate Tio-IM native resUrl(path): resolve relative image paths against tiocomconfig.res_server (NOT location.href!)
		const resolveTioResUrl = (raw) => {
			const u = String(raw || '').trim();
			if (!u || u.startsWith('javascript:')) return '';
			if (u.startsWith('data:image/')) {
				// Reject tiny bundled placeholder data-URIs (e.g. v-lazy loading spinner)
				return u.length >= 2048 ? u : '';
			}
			if (/^https?:\/\//i.test(u)) return u;
			if (resServer) {
				return u.startsWith('/') ? (resServer + u) : (resServer + '/' + u);
			}
			try {
				const abs = new URL(u, location.href).href;
				if (/^https?:\/\//i.test(abs)) return abs;
			} catch (e) {}
			return '';
		};
		const isLikelyPlaceholderOrAvatar = (u, imgEl, isExplicitMedia) => {
			const low = String(u || '').toLowerCase();
			if (!low) return true;
			if (/\/(static\/img|avatar|head|icon|logo)\b|placeholder|loading|\.(svg)(\?|$)/i.test(low)) return true;
			if (!isExplicitMedia && /\/(emoji|face|emotion|bq)\b|emoji_|face_/i.test(low)) return true;
			if (low.startsWith('data:image/') && u.length < 2048) return true;
			if (imgEl) {
				const lazyAttr = String(imgEl.getAttribute('lazy') || '').toLowerCase();
				if (lazyAttr === 'loading' || lazyAttr === 'error') return true;
				const cls = String(imgEl.className || '').toLowerCase();
				if (cls.includes('avatar') || cls.includes('head') || cls.includes('error-img')) return true;
				if (!isExplicitMedia && (cls.includes('emoji') || cls.includes('face'))) return true;
				const minDim = isExplicitMedia ? 28 : 65;
				const nw = Number(imgEl.naturalWidth || 0);
				const nh = Number(imgEl.naturalHeight || 0);
				const rw = Number(imgEl.clientWidth || 0);
				const rh = Number(imgEl.clientHeight || 0);
				if ((nw > 0 && nw < minDim && nh > 0 && nh < minDim) || (nw === 0 && rw > 0 && rw < minDim && rh > 0 && rh < minDim)) return true;
			}
			return false;
		};
		const extractDomImages = (li, isExplicitMedia) => {
			if (!li) return [];
			const bodyEl = li.querySelector('.msg-bot') || li;
			const outImgs = [];
			const seen = new Set();
			for (const imgEl of Array.from(bodyEl.querySelectorAll('img'))) {
				const cand = imgEl.getAttribute('data-original') || imgEl.getAttribute('data-src') || imgEl.currentSrc || imgEl.getAttribute('src') || '';
				const u = resolveTioResUrl(cand);
				if (!u || seen.has(u) || isLikelyPlaceholderOrAvatar(u, imgEl, isExplicitMedia)) continue;
				seen.add(u);
				outImgs.push(u);
			}
			return outImgs;
		};
		const domByMid = new Map();
		for (const li of Array.from(document.querySelectorAll('#msgcontainer li.msg-col'))) {
			const midKey = String(li.getAttribute('mid') || li.dataset.mid || '');
			if (midKey) domByMid.set(midKey, li);
		}
		// Tio-IM stores full-resolution original URLs (resUrl(c.url)) for ct=6 and ct=15 in ws.imgList!
		const hdImgByMid = new Map();
		if (ws && Array.isArray(ws.imgList)) {
			for (const it of ws.imgList) {
				if (it && it.mid && it.imgsrc) {
					const u = resolveTioResUrl(it.imgsrc);
					if (u) hdImgByMid.set(String(it.mid), u);
				}
			}
		}
		const extractVueImages = (m, ct, mid) => {
			const isExplicitMedia = (ct === 6 || ct === 8 || ct === 15);
			const outImgs = [];
			const fbImgs = [];
			const seen = new Set();
			const seenFb = new Set();
			const pushUrl = (raw) => {
				const u = resolveTioResUrl(raw);
				if (!u || seen.has(u) || isLikelyPlaceholderOrAvatar(u, null, isExplicitMedia)) return;
				seen.add(u);
				outImgs.push(u);
			};
			const pushFallback = (raw) => {
				const u = resolveTioResUrl(raw);
				if (!u || seen.has(u) || seenFb.has(u) || isLikelyPlaceholderOrAvatar(u, null, isExplicitMedia)) return;
				seenFb.add(u);
				fbImgs.push(u);
			};
			// Priority 1: Full HD original URLs from Tio-IM Vuex (ws.imgList -> m.bodyData -> m.c JSON)
			if (ct === 6 || ct === 15) {
				if (mid && hdImgByMid.has(mid)) pushUrl(hdImgByMid.get(mid));
				if (m.bodyData && typeof m.bodyData === 'object') {
					pushUrl(m.bodyData.url || m.bodyData.imgsrc || '');
					if (outImgs.length === 0) pushUrl(m.bodyData.coverurl || '');
					else pushFallback(m.bodyData.coverurl || '');
				}
			} else if (ct === 8) {
				if (m.bodyData && Array.isArray(m.bodyData.fileList)) {
					for (const f of m.bodyData.fileList) {
						if (!f || f.fps) continue; // skip videos inside mixed media messages
						const prevLen = outImgs.length;
						pushUrl(f.imgsrc || f.url || '');
						if (outImgs.length === prevLen) pushUrl(f.coverurl || '');
						else pushFallback(f.coverurl || '');
					}
				}
			}
			if (isExplicitMedia) {
				if (typeof m.c === 'string' && m.c.trim().startsWith('{')) {
					try {
						const parsed = JSON.parse(m.c);
						if (parsed && typeof parsed === 'object') {
							if (Array.isArray(parsed.fileList)) {
								if (outImgs.length === 0) {
									for (const f of parsed.fileList) {
										if (!f || f.fps) continue;
										const prevLen = outImgs.length;
										pushUrl(f.imgsrc || f.url || '');
										if (outImgs.length === prevLen) pushUrl(f.coverurl || '');
										else pushFallback(f.coverurl || '');
									}
								}
							} else {
								if (outImgs.length === 0) pushUrl(parsed.url || parsed.path || parsed.img || '');
								if (outImgs.length === 0) pushUrl(parsed.coverurl || '');
								else pushFallback(parsed.coverurl || '');
							}
						}
					} catch (e) {}
				}
				if (outImgs.length === 0) {
					const ic = m.ic || m.img || m.image || m.pic;
					if (typeof ic === 'string') pushUrl(ic);
					else if (ic && typeof ic === 'object') {
						pushUrl(ic.url || ic.coverurl || ic.path || ic.src || '');
					}
					pushUrl(m.url || m.coverurl || '');
				}
				if (outImgs.length === 0 && typeof m.html === 'string' && m.html.includes('<img')) {
					const div = document.createElement('div');
					div.innerHTML = m.html;
					for (const imgEl of Array.from(div.querySelectorAll('img'))) {
						pushUrl(imgEl.getAttribute('data-original') || imgEl.getAttribute('data-src') || imgEl.getAttribute('src') || '');
					}
				}
			}
			// Priority 2 (last resort): DOM rendered <img> only when Vuex had no image URL (or add as fallback for ct=6/15)
			if (mid && domByMid.has(mid)) {
				const domImgs = extractDomImages(domByMid.get(mid), isExplicitMedia);
				if (outImgs.length === 0) {
					for (const u of domImgs) pushUrl(u);
				} else if (isExplicitMedia) {
					for (const u of domImgs) pushFallback(u);
				}
			}
			return { urls: outImgs, fallbacks: fbImgs };
		};

		let list = ws && Array.isArray(ws.MessageList) ? ws.MessageList : null;
		if (!list && appVue) {
			const findComp = (vm, d = 0) => {
				if (!vm || d > 10) return null;
				if (Array.isArray(vm.MessageList)) return vm;
				for (const ch of (vm.$children || [])) {
					const f = findComp(ch, d + 1);
					if (f) return f;
				}
				return null;
			};
			const mc = findComp(appVue);
			if (mc) list = mc.MessageList;
		}

		const out = [];
		if (Array.isArray(list) && list.length > 0) {
			const visible = list.filter(m => m && !m.delwhere && m.singleshow !== false);
			const slice = visible.slice(-limit);
			for (const m of slice) {
				const ct = Number(m.ct || 1);
				let role = 'system';
				if (Number(m.type) === 1 || (currUid && String(m.uid || '') === currUid)) role = 'self';
				else if (Number(m.type) === 2) role = 'customer';
				const text = formatContent(ct, m.c, m.html, m.bodyData);
				const mid = String(m.mid || '');
				const imgRes = extractVueImages(m, ct, mid);
				const imgUrls = imgRes.urls;
				if (!text && imgUrls.length === 0) continue;
				out.push({
					mid,
					role,
					sender: String(m.remarkname || m.nick || m.name || ''),
					content_type: ct,
					text: text || (ct === 15 ? '[GIF表情包]' : '[图片消息]'),
					image_urls: imgUrls,
					fallback_image_urls: imgRes.fallbacks,
					time: String(m.t || '')
				});
			}
			return { chat_id: chatId, contact_name: contactName, curruid: currUid, messages: out };
		}

		// DOM fallback
		const nodes = Array.from(document.querySelectorAll('#msgcontainer li.msg-col')).slice(-limit);
		for (const li of nodes) {
			let role = 'system';
			if (li.classList.contains('msg-right-col')) role = 'self';
			else if (li.classList.contains('msg-left-col')) role = 'customer';
			let ct = Number(li.dataset.ct || 1);
			const bodyEl = li.querySelector('.msg-bot') || li;
			const timeEl = li.querySelector('.msg-time');
			const imgUrls = extractDomImages(li, ct === 6 || ct === 8 || ct === 15);
			if (ct === 1 && imgUrls.length > 0) {
				const rawInner = (bodyEl.innerText || bodyEl.textContent || '').trim();
				ct = rawInner ? 8 : 6;
			}
			const txt = formatContent(ct, bodyEl.innerText || bodyEl.textContent || '', '', null);
			if (!txt && imgUrls.length === 0) continue;
			out.push({
				mid: String(li.getAttribute('mid') || ''),
				role,
				sender: '',
				content_type: ct,
				text: txt || (ct === 15 ? '[GIF表情包]' : '[图片消息]'),
				image_urls: imgUrls,
				time: timeEl ? (timeEl.innerText || '').trim() : ''
			});
		}
		return { chat_id: chatId, contact_name: contactName, curruid: currUid, messages: out };
	})(%d)`, limit)
	return chromedp.Run(ctx, chromedp.Evaluate[scrapedActiveChat](js))
}

func isNonTextMediaCT(ct int) (string, bool) {
	switch ct {
	case 4:
		return "语音", true
	case 5:
		return "视频", true
	case 6, 15:
		return "图片", true
	case 8:
		return "图文", true
	case 9:
		return "文件", true
	case 12:
		return "红包", true
	default:
		return "", false
	}
}

func extractLatestCustomerBurst(msgs []ChatMessageContext) ([]ChatMessageContext, string, []string) {
	lastSelfIdx := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "self" {
			lastSelfIdx = i
			break
		}
	}
	burst := make([]ChatMessageContext, 0, 6)
	for i := lastSelfIdx + 1; i < len(msgs); i++ {
		if msgs[i].Role == "customer" {
			burst = append(burst, msgs[i])
		}
	}
	if len(burst) == 0 {
		// Fallback for dry-run on chats where latest message was self (e.g. Favorites)
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role != "system" {
				burst = append(burst, msgs[i])
				break
			}
		}
	}
	textParts := make([]string, 0, len(burst))
	mediaSet := make(map[string]struct{})
	mediaTypes := make([]string, 0)
	for _, m := range burst {
		if label, isMedia := isNonTextMediaCT(m.ContentType); isMedia {
			if _, ok := mediaSet[label]; !ok {
				mediaSet[label] = struct{}{}
				mediaTypes = append(mediaTypes, label)
			}
		}
		if t := strings.TrimSpace(m.Text); t != "" {
			textParts = append(textParts, t)
		}
	}
	return burst, strings.Join(textParts, "\n"), mediaTypes
}

// classifyMediaBurst distinguishes image/mixed messages (ct=6,8,15) from non-image media (ct=4,5,9,12)
// and collects deduplicated recent image URLs from the latest customer burst.
func classifyMediaBurst(burst []ChatMessageContext) (hasImage bool, hasNonImage bool, imageURLs []string) {
	seen := make(map[string]struct{}, 4)
	allURLs := make([]string, 0, 4)
	for _, m := range burst {
		switch m.ContentType {
		case 6, 8, 15:
			hasImage = true
		case 4, 5, 9, 12:
			hasNonImage = true
		}
		for _, u := range m.ImageURLs {
			u = strings.TrimSpace(u)
			if u == "" {
				continue
			}
			if _, ok := seen[u]; ok {
				continue
			}
			seen[u] = struct{}{}
			allURLs = append(allURLs, u)
			hasImage = true
		}
	}
	if len(allURLs) > 4 {
		allURLs = allURLs[len(allURLs)-4:]
	}
	return hasImage, hasNonImage, allURLs
}

func extractBurstImageMids(burst []ChatMessageContext) []string {
	seen := make(map[string]struct{}, 6)
	mids := make([]string, 0, 6)
	for _, m := range burst {
		if m.ContentType != 6 && m.ContentType != 8 && m.ContentType != 15 && len(m.ImageURLs) == 0 {
			continue
		}
		mid := strings.TrimSpace(m.Mid)
		if mid == "" {
			continue
		}
		if _, ok := seen[mid]; ok {
			continue
		}
		seen[mid] = struct{}{}
		mids = append(mids, mid)
	}
	if len(mids) > 4 {
		mids = mids[len(mids)-4:]
	}
	return mids
}

// extractBurstImageFallbacks maps each primary image URL in the burst to any backup URLs (e.g. Tio-IM coverurl)
// scraped from the same message so Tier 1/2 capture can retry automatically if the primary URL fails.
func extractBurstImageFallbacks(burst []ChatMessageContext) map[string][]string {
	out := make(map[string][]string)
	for _, m := range burst {
		if len(m.ImageURLs) == 0 || len(m.FallbackImageURLs) == 0 {
			continue
		}
		fbs := make([]string, 0, len(m.FallbackImageURLs))
		for _, fb := range m.FallbackImageURLs {
			fb = strings.TrimSpace(fb)
			if fb != "" {
				fbs = append(fbs, fb)
			}
		}
		if len(fbs) == 0 {
			continue
		}
		for _, u := range m.ImageURLs {
			u = strings.TrimSpace(u)
			if u != "" {
				out[u] = append(out[u], fbs...)
			}
		}
	}
	return out
}

// hasSubstantiveCustomerText returns true when the latest customer burst contains actual text
// beyond media placeholders like "[图片消息]" / "[图文消息]" / "[GIF表情包]".
func hasSubstantiveCustomerText(burst []ChatMessageContext) bool {
	for _, m := range burst {
		t := strings.TrimSpace(m.Text)
		t = strings.TrimPrefix(t, "[图文消息]")
		t = strings.TrimPrefix(t, "[图片消息]")
		t = strings.TrimPrefix(t, "[GIF表情包]")
		t = strings.TrimSpace(t)
		if t != "" && !strings.HasPrefix(t, "[语音") && !strings.HasPrefix(t, "[视频") && !strings.HasPrefix(t, "[文件") && !strings.HasPrefix(t, "[红包") {
			return true
		}
	}
	return false
}

var visualFollowUpCueRe = regexp.MustCompile(`(?i)表情包|动图|gif|这张图|刚才那张|上面那张|那张图|这张|截图里|图里|图片里|画面里|里面(?:到底)?(?:是|藏|画|写|啥|什么)|这是谁|哪位|什么内容|看出来|猜猜|认得|啥意思|什么意思|笑死|好可爱|萌娃|小宝宝|小女孩|小男孩`)

// extractRecentVisualFollowUp looks back up to 6 preceding messages when the customer's latest text-only burst
// asks about a recently sent GIF/sticker/image (e.g. "你知道这个表情包里面是什么内容吗？" / "猜猜这是谁"),
// returning up to 2 most recent customer visual items so the vision model can actually see the referenced image.
func extractRecentVisualFollowUp(messages []ChatMessageContext, burst []ChatMessageContext) (urls []string, fallbacks map[string][]string, mids []string, carried bool) {
	if len(messages) == 0 {
		return nil, nil, nil, false
	}
	burstStart := len(messages)
	if len(burst) > 0 {
		if bm := strings.TrimSpace(burst[0].Mid); bm != "" {
			for i := len(messages) - 1; i >= 0; i-- {
				if strings.TrimSpace(messages[i].Mid) == bm {
					burstStart = i
					break
				}
			}
		}
		if burstStart == len(messages) {
			for i := len(messages) - 1; i >= 0; i-- {
				if messages[i].Role == "self" {
					burstStart = i + 1
					break
				}
			}
		}
	}
	if burstStart <= 0 {
		return nil, nil, nil, false
	}
	minIdx := burstStart - 6
	if minIdx < 0 {
		minIdx = 0
	}
	var visualMsgs []ChatMessageContext
	for i := burstStart - 1; i >= minIdx; i-- {
		m := messages[i]
		if m.Role != "customer" {
			continue
		}
		if m.ContentType == 6 || m.ContentType == 8 || m.ContentType == 15 || len(m.ImageURLs) > 0 {
			visualMsgs = append(visualMsgs, m)
			if len(visualMsgs) >= 2 {
				break
			}
		}
	}
	if len(visualMsgs) == 0 {
		return nil, nil, nil, false
	}
	// Restore chronological order (oldest -> newest)
	for l, r := 0, len(visualMsgs)-1; l < r; l, r = l+1, r-1 {
		visualMsgs[l], visualMsgs[r] = visualMsgs[r], visualMsgs[l]
	}
	_, _, urls = classifyMediaBurst(visualMsgs)
	if len(urls) > 2 {
		urls = urls[len(urls)-2:]
	}
	mids = extractBurstImageMids(visualMsgs)
	if len(mids) > 2 {
		mids = mids[len(mids)-2:]
	}
	fallbacks = extractBurstImageFallbacks(visualMsgs)
	return urls, fallbacks, mids, len(urls) > 0 || len(mids) > 0
}

// shouldBlockDowngradedVisionReply prevents blind bluffing whenever vision downgraded to text-only
// and the customer sent an image/GIF (pure or short caption) or asked about a visual/sticker follow-up.
func shouldBlockDowngradedVisionReply(aiRes AIReplyResult, burst []ChatMessageContext, latestCustText string, carriedVisualContext bool) bool {
	if !aiRes.VisionDowngraded {
		return false
	}
	if !hasSubstantiveCustomerText(burst) || carriedVisualContext || visualFollowUpCueRe.MatchString(latestCustText) {
		return true
	}
	for _, m := range burst {
		if m.ContentType == 15 {
			return true
		}
	}
	return len([]rune(strings.TrimSpace(latestCustText))) <= 24
}

// decideMediaHandlingPolicy enforces safety boundaries for non-text customer messages:
//   - "none": no media (or full-auto with both auto-vision and alert disabled)
//   - "yellow_only": voice/video/file/redpacket in ALL modes, OR images in full-auto when AIReplyAutoVisionReply=false
//   - "vision_explain": image/mixed-only burst -> multimodal vision auto-explain (draft pre-gen, or safe full-auto reply)
func decideMediaHandlingPolicy(cfg Config, isDryRun bool, mediaTypes []string, hasImage, hasNonImage bool) string {
	if len(mediaTypes) == 0 && !hasImage && !hasNonImage {
		return "none"
	}
	if hasNonImage {
		if isDryRun || !cfg.AIReplyAlertOnMedia {
			return "none"
		}
		return "yellow_only"
	}
	if hasImage {
		if !isDryRun && cfg.AIReplyMode == "auto" && !cfg.AIReplyAutoVisionReply {
			if !cfg.AIReplyAlertOnMedia {
				return "none"
			}
			return "yellow_only"
		}
		return "vision_explain"
	}
	if isDryRun || !cfg.AIReplyAlertOnMedia {
		return "none"
	}
	return "yellow_only"
}

type browserCapturedImage struct {
	URL        string `json:"url"`
	MimeType   string `json:"mime_type"`
	DataBase64 string `json:"data_base64"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	Method     string `json:"method"`
}

func isRawGIFBytes(raw []byte) bool {
	return len(raw) >= 6 && (bytes.HasPrefix(raw, []byte("GIF87a")) || bytes.HasPrefix(raw, []byte("GIF89a")))
}

func sampleFrameSig(img *image.RGBA) (sig [64][3]uint8, spread int) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return sig, 0
	}
	minR, minG, minB := 255, 255, 255
	maxR, maxG, maxB := 0, 0, 0
	idx := 0
	for gy := 0; gy < 8; gy++ {
		y := b.Min.Y + (gy*2+1)*h/16
		if y >= b.Max.Y {
			y = b.Max.Y - 1
		}
		for gx := 0; gx < 8; gx++ {
			x := b.Min.X + (gx*2+1)*w/16
			if x >= b.Max.X {
				x = b.Max.X - 1
			}
			c := img.RGBAAt(x, y)
			sig[idx] = [3]uint8{c.R, c.G, c.B}
			idx++
			if int(c.R) < minR {
				minR = int(c.R)
			}
			if int(c.R) > maxR {
				maxR = int(c.R)
			}
			if int(c.G) < minG {
				minG = int(c.G)
			}
			if int(c.G) > maxG {
				maxG = int(c.G)
			}
			if int(c.B) < minB {
				minB = int(c.B)
			}
			if int(c.B) > maxB {
				maxB = int(c.B)
			}
		}
	}
	return sig, (maxR - minR) + (maxG - minG) + (maxB - minB)
}

func frameSigDelta(a, b [64][3]uint8) float64 {
	var sum int
	for i := 0; i < 64; i++ {
		dr := int(a[i][0]) - int(b[i][0])
		if dr < 0 {
			dr = -dr
		}
		dg := int(a[i][1]) - int(b[i][1])
		if dg < 0 {
			dg = -dg
		}
		db := int(a[i][2]) - int(b[i][2])
		if db < 0 {
			db = -db
		}
		sum += dr + dg + db
	}
	return float64(sum) / (64.0 * 3.0)
}

// compositeOverWhiteAndResize renders any Go image onto an opaque #FFFFFF white canvas at tw x th
// so transparent PNG/GIF stickers never turn solid black when JPEG-encoded.
func compositeOverWhiteAndResize(src image.Image, tw, th int) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if tw <= 0 {
		tw = max(1, w)
	}
	if th <= 0 {
		th = max(1, h)
	}
	dst := image.NewRGBA(image.Rect(0, 0, tw, th))
	white := image.NewUniform(color.RGBA{R: 255, G: 255, B: 255, A: 255})
	draw.Draw(dst, dst.Bounds(), white, image.Point{}, draw.Src)
	if w <= 0 || h <= 0 {
		return dst
	}
	if tw == w && th == h {
		draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Over)
		return dst
	}
	for y := 0; y < th; y++ {
		sy := b.Min.Y + y*h/th
		for x := 0; x < tw; x++ {
			sx := b.Min.X + x*w/tw
			r, g, bl, a := src.At(sx, sy).RGBA()
			invA := uint32(65535) - a
			or := r + invA
			if or > 65535 {
				or = 65535
			}
			og := g + invA
			if og > 65535 {
				og = 65535
			}
			ob := bl + invA
			if ob > 65535 {
				ob = 65535
			}
			dst.SetRGBA(x, y, color.RGBA{R: uint8(or >> 8), G: uint8(og >> 8), B: uint8(ob >> 8), A: 255})
		}
	}
	return dst
}

// decodeGIFToVisionJPEG decodes static or animated GIFs in pure Go with full DisposalMethod
// compositing over a #FFFFFF white background, skips near-blank fade-in frames, and stitches
// 3 representative keyframes (15%/50%/85%) horizontally into a crisp JPEG storyboard for animated GIFs.
func decodeGIFToVisionJPEG(raw []byte) (jpegBytes []byte, width int, height int, isAnimatedStoryboard bool, frameCount int, ok bool) {
	g, err := gif.DecodeAll(bytes.NewReader(raw))
	if err != nil || len(g.Image) == 0 {
		return nil, 0, 0, false, 0, false
	}
	totalFrames := len(g.Image)
	screenW, screenH := g.Config.Width, g.Config.Height
	if screenW <= 0 || screenH <= 0 {
		b0 := g.Image[0].Bounds()
		screenW, screenH = b0.Dx(), b0.Dy()
	}
	if screenW <= 0 || screenH <= 0 || screenW > 4096 || screenH > 4096 {
		return nil, 0, 0, false, totalFrames, false
	}

	const maxCompositeFrames = 200
	scanCount := totalFrames
	if scanCount > maxCompositeFrames {
		scanCount = maxCompositeFrames
	}

	white := image.NewUniform(color.RGBA{R: 255, G: 255, B: 255, A: 255})
	runPass := func(limit int, captureSet map[int]struct{}) (sigs [][64][3]uint8, spreads []int, captured map[int]*image.RGBA) {
		canvas := image.NewRGBA(image.Rect(0, 0, screenW, screenH))
		draw.Draw(canvas, canvas.Bounds(), white, image.Point{}, draw.Src)
		if captureSet == nil {
			sigs = make([][64][3]uint8, limit)
			spreads = make([]int, limit)
		} else {
			captured = make(map[int]*image.RGBA, len(captureSet))
		}
		var prevBackup *image.RGBA
		for i := 0; i < limit; i++ {
			frame := g.Image[i]
			disposal := byte(gif.DisposalNone)
			if i < len(g.Disposal) {
				disposal = g.Disposal[i]
			}
			if disposal == gif.DisposalPrevious {
				if prevBackup == nil {
					prevBackup = image.NewRGBA(canvas.Bounds())
				}
				copy(prevBackup.Pix, canvas.Pix)
			}
			draw.Draw(canvas, frame.Bounds(), frame, frame.Bounds().Min, draw.Over)
			if captureSet == nil {
				sigs[i], spreads[i] = sampleFrameSig(canvas)
			} else if _, want := captureSet[i]; want {
				snap := image.NewRGBA(canvas.Bounds())
				copy(snap.Pix, canvas.Pix)
				captured[i] = snap
			}
			switch disposal {
			case gif.DisposalBackground:
				draw.Draw(canvas, frame.Bounds(), white, image.Point{}, draw.Src)
			case gif.DisposalPrevious:
				if prevBackup != nil {
					copy(canvas.Pix, prevBackup.Pix)
				}
			}
		}
		return sigs, spreads, captured
	}

	sigs, spreads, _ := runPass(scanCount, nil)
	validIndices := make([]int, 0, scanCount)
	for i := 0; i < scanCount; i++ {
		if spreads[i] >= 24 {
			validIndices = append(validIndices, i)
		}
	}
	if len(validIndices) == 0 {
		validIndices = []int{0}
	}

	distinctCount := 1
	lastDistinct := validIndices[0]
	for _, idx := range validIndices[1:] {
		if frameSigDelta(sigs[idx], sigs[lastDistinct]) >= 4.0 {
			distinctCount++
			lastDistinct = idx
		}
	}

	var chosen []int
	wantStoryboard := len(validIndices) >= 3 && distinctCount >= 2
	if wantStoryboard {
		if len(validIndices) == 3 {
			chosen = []int{validIndices[0], validIndices[1], validIndices[2]}
		} else {
			n := len(validIndices)
			p0 := (n - 1) * 15 / 100
			p1 := (n - 1) * 50 / 100
			p2 := (n - 1) * 85 / 100
			if p1 <= p0 {
				p1 = min(n-2, p0+1)
			}
			if p2 <= p1 {
				p2 = min(n-1, p1+1)
			}
			chosen = []int{validIndices[p0], validIndices[p1], validIndices[p2]}
		}
	} else {
		bestIdx := validIndices[0]
		bestSpread := spreads[bestIdx]
		for _, idx := range validIndices[1:] {
			if spreads[idx] > bestSpread {
				bestSpread = spreads[idx]
				bestIdx = idx
			}
		}
		chosen = []int{bestIdx}
	}

	captureSet := make(map[int]struct{}, len(chosen))
	maxTargetIdx := 0
	for _, idx := range chosen {
		captureSet[idx] = struct{}{}
		if idx > maxTargetIdx {
			maxTargetIdx = idx
		}
	}
	_, _, snaps := runPass(maxTargetIdx+1, captureSet)

	if wantStoryboard && len(chosen) == 3 {
		panelW, panelH := screenW, screenH
		const maxPanelW, maxPanelH = 480, 640
		if panelW > maxPanelW || panelH > maxPanelH {
			scaleW := float64(maxPanelW) / float64(panelW)
			scaleH := float64(maxPanelH) / float64(panelH)
			scale := scaleW
			if scaleH < scale {
				scale = scaleH
			}
			panelW = max(1, int(float64(panelW)*scale+0.5))
			panelH = max(1, int(float64(panelH)*scale+0.5))
		}
		const divider = 4
		totalW := panelW*3 + divider*2
		board := image.NewRGBA(image.Rect(0, 0, totalW, panelH))
		draw.Draw(board, board.Bounds(), white, image.Point{}, draw.Src)
		divColor := image.NewUniform(color.RGBA{R: 226, G: 232, B: 240, A: 255})
		draw.Draw(board, image.Rect(panelW, 0, panelW+divider, panelH), divColor, image.Point{}, draw.Src)
		draw.Draw(board, image.Rect(panelW*2+divider, 0, panelW*2+divider*2, panelH), divColor, image.Point{}, draw.Src)

		for pIdx, frameIdx := range chosen {
			snap := snaps[frameIdx]
			if snap == nil {
				continue
			}
			panel := compositeOverWhiteAndResize(snap, panelW, panelH)
			offX := pIdx * (panelW + divider)
			draw.Draw(board, image.Rect(offX, 0, offX+panelW, panelH), panel, image.Point{}, draw.Src)
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, board, &jpeg.Options{Quality: 88}); err == nil && buf.Len() > 0 {
			return buf.Bytes(), totalW, panelH, true, totalFrames, true
		}
		return nil, 0, 0, false, totalFrames, false
	}

	snap := snaps[chosen[0]]
	if snap == nil {
		return nil, 0, 0, false, totalFrames, false
	}
	tw, th := screenW, screenH
	const maxEdge = 1600
	if tw > maxEdge || th > maxEdge {
		if tw >= th {
			th = max(1, th*maxEdge/tw)
			tw = maxEdge
		} else {
			tw = max(1, tw*maxEdge/th)
			th = maxEdge
		}
	}
	outImg := compositeOverWhiteAndResize(snap, tw, th)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, outImg, &jpeg.Options{Quality: 88}); err == nil && buf.Len() > 0 {
		return buf.Bytes(), tw, th, false, totalFrames, true
	}
	return nil, 0, 0, false, totalFrames, false
}

// normalizeImageBytesForVision keeps crisp readability (max edge 1600px) while ensuring compact JPEG
// payloads (< ~1.2MB) and converting any GIF sticker into a universal white-background JPEG (or 3-panel storyboard).
func normalizeImageBytesForVision(raw []byte, detectedMime string) (mime string, out []byte, width int, height int) {
	mime, out, width, height, _, _ = normalizeImageBytesForVisionDetailed(raw, detectedMime)
	return mime, out, width, height
}

// normalizeImageBytesForVisionDetailed normalizes chat images for universal multimodal LLM compatibility,
// returning animated GIF storyboard metadata when a multi-frame GIF is decoded.
func normalizeImageBytesForVisionDetailed(raw []byte, detectedMime string) (mime string, out []byte, width int, height int, isAnimatedGIF bool, frameCount int) {
	mime = strings.TrimSpace(detectedMime)
	out = raw
	if strings.EqualFold(mime, "image/gif") || isRawGIFBytes(raw) {
		if jBytes, gw, gh, anim, frames, ok := decodeGIFToVisionJPEG(raw); ok {
			return "image/jpeg", jBytes, gw, gh, anim, frames
		}
	}
	img, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return mime, out, 0, 0, false, 0
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	width, height = w, h
	const maxEdge = 1600
	needResize := w > maxEdge || h > maxEdge
	needCompress := len(raw) > 1200*1024 || strings.EqualFold(mime, "image/bmp") || strings.EqualFold(mime, "image/gif") || strings.EqualFold(format, "gif")
	if !needResize && !needCompress {
		return mime, out, width, height, false, 0
	}
	tw, th := w, h
	if needResize {
		if w >= h {
			tw = maxEdge
			th = max(1, h*maxEdge/w)
		} else {
			th = maxEdge
			tw = max(1, w*maxEdge/h)
		}
	}
	dst := compositeOverWhiteAndResize(img, tw, th)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 86}); err == nil && buf.Len() > 0 {
		return "image/jpeg", buf.Bytes(), tw, th, false, 0
	}
	return mime, out, width, height, false, 0
}

// captureChatImagesAsBase64 captures up to maxImages recent chat screenshots as compact Base64 images.
func captureChatImagesAsBase64(browserCtx context.Context, imageURLs []string, maxImages int) []AIImageAttachment {
	return captureChatImagesWithMids(browserCtx, imageURLs, nil, "https://web.jasyqm.com/", maxImages)
}

// captureChatImagesWithMids runs the 4-tier zero-CORS capture pipeline:
//   - Tier 0: Direct inline data:image/... URIs (>= 2KB; GIFs converted to white-bg JPEG storyboard)
//   - Tier 1: In-browser CORS-smart fetch (raw GIF blobs routed to Go multi-frame storyboard decoder; static images drawn on white canvas <=1600px JPEG)
//   - Tier 2: Direct Go HTTP GET with Tio-IM Referer/Origin headers + pure-Go GIF storyboard / white-bg normalization (8MB cap)
//   - Tier 3: Nuclear Zero-CORS CDP element screenshot of #copyImg<mid> directly from Chrome's compositor
func captureChatImagesWithMids(browserCtx context.Context, imageURLs []string, fallbackMids []string, pageReferer string, maxImages int) []AIImageAttachment {
	return captureChatImagesWithFallbacks(browserCtx, imageURLs, nil, fallbackMids, pageReferer, maxImages)
}

func captureURLBatchIntoMap(browserCtx context.Context, fetchTargets []string, pageReferer, originHeader string, capturedByURL map[string]AIImageAttachment) {
	if len(fetchTargets) == 0 {
		return
	}
	// Tier 1: In-browser CORS-smart fetch (GIFs passed raw to Go for multi-frame storyboard decoding; non-GIFs drawn on white canvas JPEG)
	if browserCtx != nil {
		rawURLsJSON, _ := json.Marshal(fetchTargets)
		js := fmt.Sprintf(`(async (urls) => {
			const maxEdge = 1600;
			const drawToJpeg = (srcObj, w, h) => {
				if (!w || !h) return null;
				let tw = w, th = h;
				if (Math.max(tw, th) > maxEdge) {
					const scale = maxEdge / Math.max(tw, th);
					tw = Math.max(1, Math.round(tw * scale));
					th = Math.max(1, Math.round(th * scale));
				}
				const canvas = document.createElement('canvas');
				canvas.width = tw;
				canvas.height = th;
				const ctx = canvas.getContext('2d');
				if (!ctx) return null;
				ctx.fillStyle = '#ffffff';
				ctx.fillRect(0, 0, tw, th);
				ctx.drawImage(srcObj, 0, 0, tw, th);
				const dataUrl = canvas.toDataURL('image/jpeg', 0.86);
				const idx = dataUrl.indexOf(',');
				if (idx <= 0) return null;
				return { b64: dataUrl.slice(idx + 1), w: tw, h: th, mime: 'image/jpeg' };
			};
			const blobToRawBase64 = (blob) => new Promise((resolve) => {
				const reader = new FileReader();
				reader.onload = () => {
					const s = String(reader.result || '');
					const idx = s.indexOf(',');
					resolve(idx > 0 ? s.slice(idx + 1) : '');
				};
				reader.onerror = () => resolve('');
				reader.readAsDataURL(blob);
			});
			const loadImg = (u) => new Promise((resolve) => {
				const img = new Image();
				img.crossOrigin = 'anonymous';
				const timer = setTimeout(() => resolve(null), 6000);
				img.onload = () => { clearTimeout(timer); resolve(img); };
				img.onerror = () => { clearTimeout(timer); resolve(null); };
				img.src = u;
			});
			const tryFetch = async (u, creds) => {
				try {
					const resp = await fetch(u, { credentials: creds, mode: 'cors' });
					if (!resp || !resp.ok) return null;
					const blob = await resp.blob();
					if (!blob || blob.size < 256 || blob.size > 8 * 1024 * 1024) return null;
					const bt = (blob.type || '').toLowerCase();
					if (bt.startsWith('text/') || bt.includes('html') || bt.includes('json')) return null;
					let isGif = false;
					try {
						const head = await blob.slice(0, 4).text();
						if (head === 'GIF8') isGif = true;
					} catch (e) {}
					if (isGif) {
						const rawB64 = await blobToRawBase64(blob);
						if (rawB64) return { b64: rawB64, w: 0, h: 0, mime: 'image/gif' };
					}
					const objUrl = URL.createObjectURL(blob);
					try {
						const img = await loadImg(objUrl);
						if (!img) return null;
						return drawToJpeg(img, img.naturalWidth || img.width, img.naturalHeight || img.height);
					} finally {
						URL.revokeObjectURL(objUrl);
					}
				} catch (e) {
					return null;
				}
			};
			const results = [];
			for (const u of urls) {
				let sameOrigin = false;
				try { sameOrigin = new URL(u, location.href).origin === location.origin; } catch (e) {}
				let res = null;
				let method = '';
				if (sameOrigin) {
					res = await tryFetch(u, 'include');
					if (res) method = 'browser-fetch-include';
					else {
						res = await tryFetch(u, 'omit');
						if (res) method = 'browser-fetch-omit';
					}
				} else {
					res = await tryFetch(u, 'omit');
					if (res) method = 'browser-cors-omit';
					else {
						res = await tryFetch(u, 'include');
						if (res) method = 'browser-cors-include';
					}
				}
				if (!res) {
					try {
						const domImg = Array.from(document.querySelectorAll('#msgcontainer img')).find(el => {
							const s = el.currentSrc || el.getAttribute('src') || el.getAttribute('data-original') || '';
							const lazy = String(el.getAttribute('lazy') || '').toLowerCase();
							return s === u && el.complete && lazy !== 'loading' && lazy !== 'error' && (el.naturalWidth || 0) >= 28;
						});
						if (domImg) {
							res = drawToJpeg(domImg, domImg.naturalWidth, domImg.naturalHeight);
							if (res) method = 'browser-dom-canvas';
						}
					} catch (e) {}
				}
				if (res && res.b64) {
					results.push({ url: u, mime_type: res.mime || 'image/jpeg', data_base64: res.b64, width: res.w || 0, height: res.h || 0, method });
				}
			}
			return results;
		})(%s)`, string(rawURLsJSON))
		cCtx, cancel := context.WithTimeout(browserCtx, 14*time.Second)
		items, err := chromedp.Run(cCtx, chromedp.Evaluate[[]browserCapturedImage](js, chromedp.EvalAwaitPromise))
		cancel()
		if err == nil {
			for _, it := range items {
				b64 := strings.TrimSpace(it.DataBase64)
				if b64 == "" {
					continue
				}
				mime := strings.TrimSpace(it.MimeType)
				if mime == "" {
					mime = "image/jpeg"
				}
				w, h := it.Width, it.Height
				byteSize := len(b64) * 3 / 4
				isAnim := false
				frames := 0
				method := it.Method
				if strings.EqualFold(mime, "image/gif") {
					rawBytes, derr := base64.StdEncoding.DecodeString(b64)
					if derr != nil || !isRawGIFBytes(rawBytes) {
						continue
					}
					normMime, normBytes, nw, nh, anim, fc := normalizeImageBytesForVisionDetailed(rawBytes, "image/gif")
					if strings.EqualFold(normMime, "image/gif") || len(normBytes) == 0 {
						continue
					}
					mime = normMime
					b64 = base64.StdEncoding.EncodeToString(normBytes)
					w, h = nw, nh
					byteSize = len(normBytes)
					isAnim = anim
					frames = fc
					if anim {
						method += "+gif-storyboard"
					} else if fc > 0 {
						method += "+gif-jpeg"
					}
				}
				capturedByURL[it.URL] = AIImageAttachment{
					MimeType:      mime,
					DataBase64:    b64,
					SourceURL:     it.URL,
					Width:         w,
					Height:        h,
					ByteSize:      byteSize,
					CaptureMethod: method,
					IsAnimatedGIF: isAnim,
					FrameCount:    frames,
				}
			}
		}
	}

	// Tier 2: Direct Go HTTP fallback (carries Tio-IM Referer/Origin headers & pure-Go GIF storyboard / white-bg resize)
	const maxDownloadBytes = 8 * 1024 * 1024
	httpClient := &http.Client{Timeout: 15 * time.Second}
	for _, u := range fetchTargets {
		if _, ok := capturedByURL[u]; ok {
			continue
		}
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			continue
		}
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
		req.Header.Set("Referer", pageReferer)
		req.Header.Set("Origin", originHeader)
		req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/*,*/*;q=0.8")
		resp, err := httpClient.Do(req)
		if err != nil {
			continue
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxDownloadBytes+1))
		_ = resp.Body.Close()
		if rerr != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 || len(body) == 0 || len(body) > maxDownloadBytes {
			continue
		}
		mime := http.DetectContentType(body)
		switch mime {
		case "image/jpeg", "image/png", "image/webp", "image/gif":
			normMime, normBytes, w, h, isAnim, frames := normalizeImageBytesForVisionDetailed(body, mime)
			method := "go-http-cdn"
			if isAnim {
				method += "+gif-storyboard"
			} else if frames > 0 {
				method += "+gif-jpeg"
			}
			capturedByURL[u] = AIImageAttachment{
				MimeType:      normMime,
				DataBase64:    base64.StdEncoding.EncodeToString(normBytes),
				SourceURL:     u,
				Width:         w,
				Height:        h,
				ByteSize:      len(normBytes),
				CaptureMethod: method,
				IsAnimatedGIF: isAnim,
				FrameCount:    frames,
			}
		}
	}
}

func captureChatImagesWithFallbacks(browserCtx context.Context, imageURLs []string, fallbackURLsByPrimary map[string][]string, fallbackMids []string, pageReferer string, maxImages int) []AIImageAttachment {
	if maxImages <= 0 || maxImages > 4 {
		maxImages = 4
	}
	targets := imageURLs
	if len(targets) > maxImages {
		targets = targets[len(targets)-maxImages:]
	}
	if strings.TrimSpace(pageReferer) == "" {
		pageReferer = "https://web.jasyqm.com/"
	}
	originHeader := "https://web.jasyqm.com"
	if parsedRef, perr := url.Parse(pageReferer); perr == nil && parsedRef.Scheme != "" && parsedRef.Host != "" {
		originHeader = parsedRef.Scheme + "://" + parsedRef.Host
	}

	capturedByURL := make(map[string]AIImageAttachment, len(targets))

	// Tier 0: Handle inline data:image/... URIs directly (converting GIF data-URIs to universal JPEG storyboard)
	fetchTargets := make([]string, 0, len(targets))
	for _, u := range targets {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(u), "data:image/") {
			if comma := strings.Index(u, ","); comma > 0 {
				meta := u[5:comma]
				mime := strings.SplitN(meta, ";", 2)[0]
				b64 := strings.TrimSpace(u[comma+1:])
				if mime != "" && len(b64) >= 200 && len(b64) <= 6*1024*1024 {
					att := AIImageAttachment{
						MimeType:      mime,
						DataBase64:    b64,
						SourceURL:     "data-uri",
						ByteSize:      len(b64) * 3 / 4,
						CaptureMethod: "data-uri",
					}
					if strings.EqualFold(mime, "image/gif") {
						if rawBytes, derr := base64.StdEncoding.DecodeString(b64); derr == nil && len(rawBytes) > 0 {
							nm, nb, nw, nh, anim, fc := normalizeImageBytesForVisionDetailed(rawBytes, "image/gif")
							att.MimeType = nm
							att.DataBase64 = base64.StdEncoding.EncodeToString(nb)
							att.Width = nw
							att.Height = nh
							att.ByteSize = len(nb)
							att.IsAnimatedGIF = anim
							att.FrameCount = fc
						}
					}
					capturedByURL[u] = att
					continue
				}
			}
		}
		fetchTargets = append(fetchTargets, u)
	}

	// Tier 1 + Tier 2 on primary URLs
	captureURLBatchIntoMap(browserCtx, fetchTargets, pageReferer, originHeader, capturedByURL)

	// Per-message backup URL (coverurl) pass ONLY for primary URLs that failed both Tier 1 & Tier 2
	if len(fallbackURLsByPrimary) > 0 {
		missingFallbacks := make([]string, 0, 4)
		fbOwner := make(map[string]string, 4)
		seenFB := make(map[string]struct{}, 4)
		for _, primary := range fetchTargets {
			if _, ok := capturedByURL[primary]; ok {
				continue
			}
			for _, fb := range fallbackURLsByPrimary[primary] {
				fb = strings.TrimSpace(fb)
				if fb == "" {
					continue
				}
				if _, dup := seenFB[fb]; dup {
					continue
				}
				seenFB[fb] = struct{}{}
				missingFallbacks = append(missingFallbacks, fb)
				fbOwner[fb] = primary
			}
		}
		if len(missingFallbacks) > 0 {
			fbCaptured := make(map[string]AIImageAttachment, len(missingFallbacks))
			captureURLBatchIntoMap(browserCtx, missingFallbacks, pageReferer, originHeader, fbCaptured)
			for _, fb := range missingFallbacks {
				att, ok := fbCaptured[fb]
				if !ok {
					continue
				}
				primary := fbOwner[fb]
				if _, already := capturedByURL[primary]; !already {
					att.CaptureMethod += "+cover"
					capturedByURL[primary] = att
				}
			}
		}
	}

	out := make([]AIImageAttachment, 0, maxImages)
	for _, u := range targets {
		if att, ok := capturedByURL[strings.TrimSpace(u)]; ok {
			out = append(out, att)
		}
	}

	// Tier 3: Nuclear Zero-CORS CDP element screenshot of #copyImg<mid> directly from Blink compositor
	if len(out) == 0 && browserCtx != nil && len(fallbackMids) > 0 {
		for _, mid := range fallbackMids {
			if len(out) >= maxImages {
				break
			}
			att, ok := captureElementScreenshotByMid(browserCtx, mid)
			if ok {
				out = append(out, att)
			}
		}
	}
	return out
}

type domImageRect struct {
	Found  bool    `json:"found"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

func captureElementScreenshotByMid(browserCtx context.Context, mid string) (AIImageAttachment, bool) {
	mid = strings.TrimSpace(mid)
	if browserCtx == nil || mid == "" {
		return AIImageAttachment{}, false
	}
	js := fmt.Sprintf(`(async (mid) => {
		const findImg = () => document.getElementById('copyImg' + mid)
			|| document.querySelector('#msgcontainer li.msg-col[mid="' + mid + '"] .imgcol img')
			|| document.querySelector('#msgcontainer li.msg-col[mid="' + mid + '"] .msg-bot img');
		const el = findImg();
		if (!el) return { found: false };
		try { el.scrollIntoView({ block: 'center', inline: 'nearest' }); } catch (e) {}
		const deadline = Date.now() + 2500;
		while (Date.now() < deadline) {
			const lazy = String(el.getAttribute('lazy') || '').toLowerCase();
			if (el.complete && lazy !== 'loading' && lazy !== 'error' && (el.naturalWidth || 0) >= 28) {
				break;
			}
			await new Promise(r => setTimeout(r, 120));
		}
		const r = el.getBoundingClientRect();
		if (!r || r.width < 24 || r.height < 24) return { found: false };
		return { found: true, x: r.left, y: r.top, width: r.width, height: r.height };
	})(%q)`, mid)
	cCtx, cancel := context.WithTimeout(browserCtx, 5*time.Second)
	rect, err := chromedp.Run(cCtx, chromedp.Evaluate[domImageRect](js, chromedp.EvalAwaitPromise))
	cancel()
	if err != nil || !rect.Found || rect.Width < 24 || rect.Height < 24 {
		return AIImageAttachment{}, false
	}

	q := int64(88)
	sCtx, sCancel := context.WithTimeout(browserCtx, 5*time.Second)
	defer sCancel()
	var data []byte
	err = chromedp.Do(sCtx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		res, cerr := cdp.Call(ctx, t, page.CaptureScreenshot, page.CaptureScreenshotParams{
			Format:  page.CaptureScreenshotFormatJpeg,
			Quality: &q,
			Clip: &page.Viewport{
				X:      rect.X,
				Y:      rect.Y,
				Width:  rect.Width,
				Height: rect.Height,
				Scale:  2,
			},
		})
		if cerr != nil {
			return cerr
		}
		data = res.Data
		return nil
	}))
	if err != nil || len(data) < 256 {
		return AIImageAttachment{}, false
	}
	normMime, normBytes, w, h := normalizeImageBytesForVision(data, "image/jpeg")
	return AIImageAttachment{
		MimeType:      normMime,
		DataBase64:    base64.StdEncoding.EncodeToString(normBytes),
		SourceURL:     "cdp-element:#copyImg" + mid,
		Width:         w,
		Height:        h,
		ByteSize:      len(normBytes),
		CaptureMethod: "cdp-element-screenshot",
	}, true
}

func formatCapturedImagesDiag(imgs []AIImageAttachment) string {
	if len(imgs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(imgs))
	for i, img := range imgs {
		kb := img.ByteSize / 1024
		if kb < 1 {
			kb = 1
		}
		gifTag := ""
		if img.IsAnimatedGIF {
			if img.FrameCount > 0 {
				gifTag = fmt.Sprintf("GIF(%d帧→3格分镜) ", img.FrameCount)
			} else {
				gifTag = "GIF(3格分镜) "
			}
		} else if img.FrameCount > 0 {
			gifTag = fmt.Sprintf("GIF(%d帧→JPEG) ", img.FrameCount)
		}
		if img.Width > 0 && img.Height > 0 {
			parts = append(parts, fmt.Sprintf("#%d %s%dx%d/%dKB/%s", i+1, gifTag, img.Width, img.Height, kb, img.CaptureMethod))
		} else {
			parts = append(parts, fmt.Sprintf("#%d %s%dKB/%s", i+1, gifTag, kb, img.CaptureMethod))
		}
	}
	return strings.Join(parts, ", ")
}

func (s *AutoReplyService) upsertDraftLocked(item ReplyDraftItem) {
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	item.UpdatedAt = nowStr
	if item.CreatedAt == "" {
		item.CreatedAt = nowStr
	}
	for i := range s.drafts {
		if s.drafts[i].ID == item.ID || (item.ChatID != "" && item.LastMsgID != "" && s.drafts[i].ChatID == item.ChatID && s.drafts[i].LastMsgID == item.LastMsgID) {
			item.CreatedAt = s.drafts[i].CreatedAt
			s.drafts[i] = item
			s.recomputeCountersLocked()
			s.persistDraftsLocked()
			return
		}
	}
	s.drafts = append([]ReplyDraftItem{item}, s.drafts...)
	s.recomputeCountersLocked()
	s.persistDraftsLocked()
}

func (s *AutoReplyService) runScanCycle(runCtx context.Context, cfg Config, bypassDebounce bool) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()

	browserCtx, err := s.ensureBrowserForScanLocked(runCtx, cfg, bypassDebounce)
	if err != nil {
		return err
	}

	isSilentOnly := s.IsSilentLearnOnly() || cfg.AIReplyMode == "silent_learn"
	keywords := ParseKeywordList(cfg.AIReplyKeywords)
	ignores := ParseKeywordList(cfg.AIReplyIgnoreKeywords)
	if !isSilentOnly && len(keywords) == 0 {
		return nil
	}

	scanRes, err := scanChatListFromBrowser(browserCtx)
	if err != nil {
		return fmt.Errorf("扫描会话列表失败: %w", err)
	}

	now := time.Now()
	s.mu.Lock()
	s.status.LastScanAt = now.Format("15:04:05")
	s.status.TotalChatsSeen = scanRes.Total
	s.status.LastError = ""
	if isSilentOnly {
		s.status.Mode = "silent_learn"
		s.status.SilentLearnOnly = true
		if s.running {
			s.status.StateText = "📚 静默扫描学习中（已物理锁死禁发，只录聊天 + 统计人工概率）"
		}
	} else {
		s.status.Mode = cfg.AIReplyMode
		s.status.SilentLearnOnly = false
		if s.running {
			s.status.StateText = "监听中（" + aiModeLabel(cfg.AIReplyMode) + "）"
		}
	}
	s.mu.Unlock()

	// HARD ISOLATION BRANCH: In Silent-Scan Learning Mode, NEVER open unread red-dot chats, NEVER generate
	// auto-replies, NEVER run proactive follow-ups, and NEVER send outbound messages!
	if isSilentOnly {
		s.maybeRunSilentReadLearnLocked(runCtx, browserCtx, cfg, scanRes, bypassDebounce, true)
		s.broadcastUpdate()
		return nil
	}

	type candidate struct {
		chat UnreadChatItem
		kw   string
	}
	readyList := make([]candidate, 0)
	manualLearnList := make([]candidate, 0)

	s.mu.Lock()
	activeChatIDs := make(map[string]struct{})
	for _, c := range scanRes.Items {
		if cfg.AIReplyPrivateOnly && c.ChatMode != 1 {
			continue
		}
		if _, ignored := MatchAnyKeyword(c.Name, ignores); ignored {
			continue
		}
		hitKw, matched := MatchAnyKeyword(c.Name, keywords)
		if !matched {
			continue
		}

		isActiveOpen := scanRes.ChatOn != "" && c.ID == scanRes.ChatOn
		// Synchronize active open-chat trailing message metadata from ws.MessageList (Tio-IM does not
		// show a red dot while a chat window is open, and may lag updating chatList.lastmsguid).
		if isActiveOpen && scanRes.ActiveLastMid != "" {
			c.LastMsgID = scanRes.ActiveLastMid
			if scanRes.ActiveLastUID != "" {
				c.LastMsgUID = scanRes.ActiveLastUID
			}
			if strings.TrimSpace(scanRes.ActiveLastText) != "" && strings.TrimSpace(c.MsgResume) == "" {
				c.MsgResume = scanRes.ActiveLastText
			}
		}

		isSelfLast := (scanRes.CurrUID != "" && c.LastMsgUID != "" && c.LastMsgUID == scanRes.CurrUID) ||
			(isActiveOpen && scanRes.ActiveLastRole == "self")
		isCustLast := !isSelfLast && ((isActiveOpen && scanRes.ActiveLastRole == "customer") ||
			(scanRes.CurrUID != "" && c.LastMsgUID != "" && c.LastMsgUID != scanRes.CurrUID))

		// Channel B: Detect manual human reply typed directly in the left IM browser!
		if c.NotReadCount == 0 && isSelfLast && c.LastMsgID != "" {
			prevSelfMid, known := s.knownSelfMid[c.ID]
			// Check whether there was an active pending draft for this chat (human just answered it manually!)
			hasActiveDraft := false
			for _, d := range s.drafts {
				if d.ChatID == c.ID && isActiveDraftStatus(d.Status) {
					hasActiveDraft = true
					break
				}
			}
			skSelf := s.seenKey(c.ID, c.LastMsgID)
			_, sentByAI := s.aiSentMids[skSelf]

			if !s.baselineCaptured && !hasActiveDraft {
				// First scan baseline: record existing self mids so we never bulk-import ancient history
				s.knownSelfMid[c.ID] = c.LastMsgID
			} else if !sentByAI && (hasActiveDraft || (known && prevSelfMid != c.LastMsgID) || (!known && s.baselineCaptured)) {
				s.knownSelfMid[c.ID] = c.LastMsgID
				if cfg.AIReplyLearnEnabled && s.Learning != nil && !s.Learning.HasDedupKey("mid:"+c.ID+":"+c.LastMsgID) {
					manualLearnList = append(manualLearnList, candidate{chat: c, kw: hitKw})
				}
			} else {
				s.knownSelfMid[c.ID] = c.LastMsgID
			}
			continue
		}

		// Layer 2: Active open-chat zero-red-dot penetration!
		// When a customer replies while left Chrome is still inside their chat window, Tio-IM keeps
		// notreadcount == 0 (no red dot). Detect brand-new post-baseline customer messages seamlessly.
		if c.NotReadCount <= 0 {
			if !(isActiveOpen && isCustLast && c.LastMsgID != "") {
				continue
			}
			if !s.baselineCaptured {
				// Protect against replying to ancient already-read messages sitting open on startup.
				s.knownOpenCustMid[c.ID] = c.LastMsgID
				continue
			}
			if prevOpenMid, ok := s.knownOpenCustMid[c.ID]; ok && prevOpenMid == c.LastMsgID {
				continue
			}
		}
		if isSelfLast {
			continue
		}
		// Customer replied! Automatically reset consecutive unanswered follow-up counter to 0.
		if s.FollowUp != nil && c.ID != "" && c.LastMsgID != "" {
			if s.FollowUp.RecordCustomerActivity(c.ID, c.Name, c.LastMsgID) {
				s.bot.Log("info", "🔔 静默客户「%s」已主动回复，自动清零连追未回计数并无缝交棒红点客服", c.Name)
			}
		}
		sk := s.seenKey(c.ID, c.LastMsgID)
		if _, alreadySeen := s.seen[sk]; alreadySeen {
			continue
		}
		// Skip if an active draft for this exact chat+lastMsgID already exists
		dupDraft := false
		for _, d := range s.drafts {
			if d.ChatID == c.ID && d.LastMsgID == c.LastMsgID && (isActiveDraftStatus(d.Status) || d.Status == "sent" || d.Status == "dismissed" || d.Status == "manual_replied") {
				dupDraft = true
				break
			}
		}
		if dupDraft {
			continue
		}

		activeChatIDs[c.ID] = struct{}{}

		// Option: In Draft/Graduated mode with AutoOpenInDraft=false, preserve left red dot and list immediately as unread_pending!
		if (cfg.AIReplyMode == "draft" || cfg.AIReplyMode == "graduated_auto") && !cfg.AIReplyAutoOpenInDraft {
			draftID := fmt.Sprintf("dr_%d_%s", now.UnixMilli(), shortSHA256([]byte(sk))[:8])
			s.status.DetectedCount++
			s.upsertDraftLocked(ReplyDraftItem{
				ID:                 draftID,
				ChatID:             c.ID,
				ContactName:        c.Name,
				MatchedKeyword:     hitKw,
				Status:             "unread_pending",
				UnreadCount:        c.NotReadCount,
				LastMsgID:          c.LastMsgID,
				LatestCustomerText: strings.TrimSpace(c.MsgResume),
				Reason:             "已保留左屏原始红点，点击「读取并生成草稿」后点开抓取近 20 条记录并检索仓库/文档",
			})
			continue
		}

		// Debounce customer burst messages so we don't reply mid-sentence
		deb, ok := s.debounce[c.ID]
		if !ok {
			deb = &debounceEntry{LastMsgID: c.LastMsgID, FirstSeen: now, LastChanged: now}
			s.debounce[c.ID] = deb
		} else if deb.LastMsgID != c.LastMsgID {
			deb.LastMsgID = c.LastMsgID
			deb.LastChanged = now
		}

		// Layer 3: In full-auto or graduated-auto mode, if the customer sends a quick follow-up inside the per-contact
		// cooldown window, defer cleanly until cooldown expires instead of downgrading to a draft!
		if (cfg.AIReplyMode == "auto" || cfg.AIReplyMode == "graduated_auto") && !bypassDebounce && cfg.AIReplyCooldownSec > 0 {
			if lastSent, hasCD := s.cooldown[c.ID]; hasCD {
				if now.Sub(lastSent) < time.Duration(cfg.AIReplyCooldownSec)*time.Second {
					continue
				}
			}
		}

		debounceDur := time.Duration(cfg.AIReplyDebounceSec) * time.Second
		if bypassDebounce || now.Sub(deb.LastChanged) >= debounceDur || now.Sub(deb.FirstSeen) >= 20*time.Second {
			delete(s.debounce, c.ID)
			readyList = append(readyList, candidate{chat: c, kw: hitKw})
		}
	}
	s.baselineCaptured = true
	// Prune stale debounce keys
	for cid := range s.debounce {
		if _, ok := activeChatIDs[cid]; !ok {
			delete(s.debounce, cid)
		}
	}
	hasDebouncingRedDots := len(s.debounce) > 0
	s.mu.Unlock()

	// Capture newly detected left-IM manual replies into the learning pool, private vault & playbook probability bank
	for i, mc := range manualLearnList {
		if i >= 3 || runCtx.Err() != nil {
			break
		}
		s.captureManualLeftIMReplyLocked(runCtx, browserCtx, mc.chat, mc.kw)
	}

	if len(readyList) == 0 {
		// Low-priority silent zero-red-dot observer: ONLY runs when red-dot queue & debounce queue are 100% idle!
		if !bypassDebounce && !hasDebouncingRedDots && (cfg.AIReplySilentLearnEnabled || cfg.AIReplySilentGroupEnabled) && s.IsRunning() && runCtx.Err() == nil {
			s.maybeRunSilentReadLearnLocked(runCtx, browserCtx, cfg, scanRes, false, false)
		}
		// Low-priority scheduled proactive follow-up: ONLY runs when red-dot queue AND burst-debounce queue are 100% idle!
		if !bypassDebounce && !hasDebouncingRedDots && cfg.AIReplyFollowUpAutoEnabled && s.IsRunning() && runCtx.Err() == nil {
			s.maybeRunScheduledFollowUpLocked(runCtx, browserCtx, cfg, scanRes)
		}
		s.broadcastUpdate()
		return nil
	}

	s.bot.Viewport.SetIdleMode(false)
	for _, cand := range readyList {
		if runCtx.Err() != nil {
			return context.Canceled
		}
		s.processMatchedChatLocked(runCtx, browserCtx, cfg, cand.chat, cand.kw, false, "")
	}

	// Layer 1: Auto-exit the active chat window back to idle ("请选择一个会话") once all matched chats
	// in this cycle have been processed, releasing Tio-IM server-side chat focus so follow-ups show red dots!
	if cfg.AIReplyExitChatAfterReply && runCtx.Err() == nil {
		s.exitActiveChatWindowLocked(runCtx, browserCtx, cfg)
	}

	s.broadcastUpdate()
	return nil
}

func effectiveSilentPrivateKeywords(cfg Config) []string {
	merged := strings.TrimSpace(cfg.AIReplyKeywords)
	if extra := strings.TrimSpace(cfg.AIReplySilentLearnKeywords); extra != "" {
		if merged != "" {
			merged += "\n" + extra
		} else {
			merged = extra
		}
	}
	return ParseKeywordList(merged)
}

// recordSilentUnreadSkip increments the zero-red-dot shield counter and optionally emits a clear log entry.
func (s *AutoReplyService) recordSilentUnreadSkip(contactName, reason string, logToUI bool) {
	label := strings.TrimSpace(contactName)
	if label == "" {
		label = "未知会话"
	}
	summary := fmt.Sprintf("「%s」%s", label, reason)
	s.mu.Lock()
	s.status.SilentSkippedUnreadCount++
	s.status.LastSilentSkipReason = summary
	s.mu.Unlock()
	if logToUI && s.bot != nil {
		s.bot.Log("info", "🛡️ [静默学习红点护盾] 已拦截跳过「%s」（%s），零点击保留原始红点", label, reason)
	}
}

func formatSilentSkipReasonCN(raw string) string {
	switch {
	case strings.HasPrefix(raw, "SKIP_UNREAD_VUEX:notreadcount="):
		return "点击瞬间检测到未读红点(" + strings.TrimPrefix(raw, "SKIP_UNREAD_VUEX:") + ")"
	case raw == "SKIP_UNREAD_VUEX:readflag=2" || raw == "SKIP_UNREAD_DOM:readflag=2":
		return "会话处于标为未读状态(readflag=2)"
	case raw == "SKIP_UNREAD_VUEX:atreadflag=2" || raw == "SKIP_UNREAD_DOM:atreadflag=2":
		return "群聊含未读 @我 提醒(atreadflag=2)"
	case strings.HasPrefix(raw, "SKIP_UNREAD_DOM"):
		return "页面可见未读红点角标"
	case strings.HasPrefix(raw, "SKIP_NEW_MSG_RACE:"):
		return "点击前刚收到最新消息(防竞态吞红点)"
	case raw == "SKIP_EXACT_ID_NOT_FOUND":
		return "未匹配到精确会话 ID(禁用同名模糊回退)"
	default:
		return raw
	}
}

// maybeRunSilentReadLearnLocked scans strictly zero-red-dot already-read private chats and group chats
// (7-layer physical zero-red-dot shield: full Vuex+DOM unread block, strict group zero-red-dot default,
// active-chat skip, 90s hot-chat cooldown, single-tick atomic pre-click JS guard, mid-scroll new-msg
// watchdog, per-chat immediate exit, and inter-chat red-dot/user preemption).
// Caller MUST hold s.opMu.
func (s *AutoReplyService) maybeRunSilentReadLearnLocked(
	runCtx, browserCtx context.Context,
	cfg Config,
	scanRes chatListScanResult,
	forceNow bool,
	isDedicatedSilentMode bool,
) int {
	if runCtx.Err() != nil {
		return 0
	}
	if !isDedicatedSilentMode && !cfg.AIReplySilentLearnEnabled && !cfg.AIReplySilentGroupEnabled {
		return 0
	}
	// Protect user's active left-pane typing/clicking unless explicitly force-triggered
	if !forceNow && s.bot != nil && s.bot.Viewport != nil && s.bot.Viewport.IsUserRecentlyActive(20*time.Second) {
		return 0
	}

	now := time.Now()
	interval := time.Duration(cfg.AIReplySilentLearnIntervalMin) * time.Minute
	if isDedicatedSilentMode {
		// Dedicated silent learning mode checks every 30s (still yields on user activity & deduplicates by watermark!)
		interval = 30 * time.Second
	}
	s.mu.Lock()
	due := forceNow || s.lastSilentScanAt.IsZero() || now.Sub(s.lastSilentScanAt) >= interval
	baselineReady := s.silentBaselineReady
	s.mu.Unlock()
	if !due {
		return 0
	}

	privKWs := effectiveSilentPrivateKeywords(cfg)
	grpKWs := ParseKeywordList(cfg.AIReplySilentGroupKeywords)
	ignores := ParseKeywordList(cfg.AIReplyIgnoreKeywords)
	grpCooldownSec := int64(cfg.AIReplySilentGroupCooldownMin) * 60
	hotCooldown := time.Duration(cfg.AIReplySilentHotCooldownSec) * time.Second
	allowMutedGrpUnread := cfg.AIReplySilentAllowMutedGroupUnread

	type silentTarget struct {
		chat   UnreadChatItem
		hitKw  string
		isCust bool
	}
	var targets []silentTarget
	var baselineUpdates []SilentLearnWatermark
	skippedUnreadCnt := 0
	lastSkipLabel := ""

	s.mu.Lock()
	for _, c := range scanRes.Items {
		if strings.TrimSpace(c.ID) == "" || strings.TrimSpace(c.LastMsgID) == "" {
			continue
		}
		if _, ignored := MatchAnyKeyword(c.Name, ignores); ignored {
			continue
		}
		// Never hijack or scroll a chat currently open in left Chrome!
		if scanRes.ChatOn != "" && c.ID == scanRes.ChatOn {
			continue
		}

		// Target Type 1: Already-read zero-red-dot private chat (NEVER touches ANY unread/red-dot private chat!)
		if c.ChatMode == 1 {
			if !cfg.AIReplySilentLearnEnabled && !isDedicatedSilentMode {
				continue
			}
			hitKw := ""
			if len(privKWs) > 0 {
				var ok bool
				hitKw, ok = MatchAnyKeyword(c.Name, privKWs)
				if !ok {
					continue
				}
			} else if !isDedicatedSilentMode {
				continue
			}
			if c.IsBlockedBySilentUnreadShield(false) {
				skippedUnreadCnt++
				lastSkipLabel = fmt.Sprintf("「%s」未读红点(私聊硬拦截)", c.Name)
				continue // HARD GUARD: NEVER steal unread private red dots (Vuex or DOM or readflag)!
			}
			wm, hasWM := s.silentWatermarks[c.ID]
			if !baselineReady && !forceNow && !hasWM {
				baselineUpdates = append(baselineUpdates, SilentLearnWatermark{
					ChatID:          c.ID,
					ChatName:        c.Name,
					ChatMode:        1,
					LastObservedMid: c.LastMsgID,
					LastMsgTime:     c.SendTime,
					ObservedAt:      now.Format("2006-01-02 15:04:05"),
				})
				continue
			}
			if hasWM && wm.LastObservedMid == c.LastMsgID && (!cfg.AIReplySilentFullHistory || wm.DeepBackfilled) {
				continue
			}
			// If last message was sent by unmodified AI auto-reply (and already deep-backfilled), advance watermark silently without re-scraping
			if _, sentByAI := s.aiSentMids[s.seenKey(c.ID, c.LastMsgID)]; sentByAI && (!cfg.AIReplySilentFullHistory || wm.DeepBackfilled) {
				wm.ChatID = c.ID
				wm.ChatName = c.Name
				wm.ChatMode = 1
				wm.LastObservedMid = c.LastMsgID
				wm.LastMsgTime = c.SendTime
				wm.ObservedAt = now.Format("2006-01-02 15:04:05")
				s.silentWatermarks[c.ID] = wm
				continue
			}
			isSelfLast := scanRes.CurrUID != "" && c.LastMsgUID != "" && c.LastMsgUID == scanRes.CurrUID
			// Layer 3: Hot-chat cooldown guard (avoid opening an active live chat where a follow-up burst could be swallowed as read!)
			if hotCooldown > 0 {
				if ts, ok := parseTioSendTime(c.SendTime, now.Location()); ok {
					age := now.Sub(ts)
					if age >= -30*time.Second && age < hotCooldown {
						skippedUnreadCnt++
						lastSkipLabel = fmt.Sprintf("「%s」热聊冷静期(%ds内活跃)", c.Name, cfg.AIReplySilentHotCooldownSec)
						continue
					}
					if !isSelfLast && age >= -30*time.Second && age < 5*time.Minute {
						skippedUnreadCnt++
						lastSkipLabel = fmt.Sprintf("「%s」客户刚发消息待人工回复(<5m)", c.Name)
						continue
					}
				}
			}
			targets = append(targets, silentTarget{chat: c, hitKw: hitKw, isCust: !isSelfLast})
			continue
		}

		// Target Type 2: Already-read group chat / official announcement group (strict zero-red-dot by default!)
		if c.ChatMode == 2 && cfg.AIReplySilentGroupEnabled {
			if len(grpKWs) == 0 {
				continue // Require explicit group keywords for automatic background group scanning
			}
			hitKw, ok := MatchAnyKeyword(c.Name, grpKWs)
			if !ok {
				continue
			}
			if c.IsBlockedBySilentUnreadShield(allowMutedGrpUnread) {
				skippedUnreadCnt++
				lastSkipLabel = fmt.Sprintf("「%s」群未读红点(零红点硬拦截)", c.Name)
				continue
			}
			wm, hasWM := s.silentWatermarks[c.ID]
			if !baselineReady && !forceNow && !hasWM {
				baselineUpdates = append(baselineUpdates, SilentLearnWatermark{
					ChatID:            c.ID,
					ChatName:          c.Name,
					ChatMode:          2,
					LastObservedMid:   c.LastMsgID,
					LastMsgTime:       c.SendTime,
					ObservedAt:        now.Format("2006-01-02 15:04:05"),
					LastGroupScanUnix: now.Unix(),
				})
				continue
			}
			if hasWM && wm.LastObservedMid == c.LastMsgID && (!cfg.AIReplySilentFullHistory || wm.DeepBackfilled) {
				continue
			}
			if hasWM && !forceNow && wm.LastGroupScanUnix > 0 && now.Unix()-wm.LastGroupScanUnix < grpCooldownSec && (!cfg.AIReplySilentFullHistory || wm.DeepBackfilled) {
				continue // Anti-flood group cooldown
			}
			if hotCooldown > 0 {
				if ts, ok := parseTioSendTime(c.SendTime, now.Location()); ok {
					age := now.Sub(ts)
					if age >= -30*time.Second && age < hotCooldown {
						skippedUnreadCnt++
						lastSkipLabel = fmt.Sprintf("「%s」群热聊冷静期(%ds内活跃)", c.Name, cfg.AIReplySilentHotCooldownSec)
						continue
					}
				}
			}
			targets = append(targets, silentTarget{chat: c, hitKw: hitKw})
		}
	}
	if skippedUnreadCnt > 0 {
		s.status.SilentSkippedUnreadCount += skippedUnreadCnt
		if lastSkipLabel != "" {
			s.status.LastSilentSkipReason = lastSkipLabel
		}
	}
	if len(baselineUpdates) > 0 {
		for _, wm := range baselineUpdates {
			s.silentWatermarks[wm.ChatID] = wm
		}
		s.silentBaselineReady = true
		s.persistSilentWatermarksLocked()
	} else if !s.silentBaselineReady {
		s.silentBaselineReady = true
	}
	s.lastSilentScanAt = now
	s.mu.Unlock()

	if len(baselineUpdates) > 0 && s.bot != nil {
		s.bot.Log("info", "📚 静默学习水位线基线已建立（共登记 %d 个零红点已读会话；后续将自动深抓完整历史与新增对话）", len(baselineUpdates))
	}
	if len(targets) == 0 {
		return 0
	}

	monKWs := ParseKeywordList(cfg.AIReplyKeywords)
	harvested := 0
	for i, tg := range targets {
		if harvested >= 3 || i >= 12 || runCtx.Err() != nil {
			break
		}
		if !forceNow && s.bot != nil && s.bot.Viewport != nil && s.bot.Viewport.IsUserRecentlyActive(20*time.Second) {
			break
		}
		// Layer 7: Between chats in hybrid mode, yield immediately if a new monitored red dot just arrived!
		if i > 0 && !isDedicatedSilentMode && len(monKWs) > 0 {
			if quickScan, qerr := scanChatListFromBrowser(browserCtx); qerr == nil {
				hasFreshRedDot := false
				for _, item := range quickScan.Items {
					if item.ChatMode == 1 && item.HasAnyUnread() {
						if _, ign := MatchAnyKeyword(item.Name, ignores); !ign {
							if _, m := MatchAnyKeyword(item.Name, monKWs); m {
								hasFreshRedDot = true
								break
							}
						}
					}
				}
				if hasFreshRedDot {
					if s.bot != nil {
						s.bot.Log("info", "🛡️ [静默学习让路] 检测到新未读客户红点，立刻暂停本轮静默批抓并交还红点监控")
					}
					break
				}
			}
		}

		ok, openedWindow := s.harvestSingleSilentChatWithStateLocked(runCtx, browserCtx, cfg, tg.chat, tg.hitKw)
		if ok {
			harvested++
		}
		// Layer 6: Immediately exit back to idle after EACH single silently-opened chat so no window is ever left open swallowing new red dots!
		if openedWindow && runCtx.Err() == nil && cfg.AIReplyExitChatAfterReply {
			userBusy := s.bot != nil && s.bot.Viewport != nil && s.bot.Viewport.IsUserRecentlyActive(20*time.Second)
			if !userBusy {
				s.exitActiveChatWindowLocked(runCtx, browserCtx, cfg)
			}
		}
	}
	if harvested > 0 {
		s.mu.Lock()
		s.status.LastSilentScanAt = time.Now().Format("15:04:05")
		s.status.SilentScannedChats += harvested
		s.mu.Unlock()
	}
	return harvested
}

// harvestSingleSilentChatLocked opens one already-read zero-red-dot private or group chat,
// optionally paginates upward to break the 20-message limit, auto-archives the complete transcript
// to the Private Vault, extracts real human Q&A frequencies into PlaybookBanditStore (for private chats),
// and feeds the full new conversation in chronological chunks into LearningService.
// Caller MUST hold s.opMu.
func (s *AutoReplyService) harvestSingleSilentChatLocked(runCtx, browserCtx context.Context, cfg Config, chat UnreadChatItem, hitKw string) bool {
	ok, _ := s.harvestSingleSilentChatWithStateLocked(runCtx, browserCtx, cfg, chat, hitKw)
	return ok
}

func (s *AutoReplyService) harvestSingleSilentChatWithStateLocked(runCtx, browserCtx context.Context, cfg Config, chat UnreadChatItem, hitKw string) (harvested bool, openedWindow bool) {
	if chat.ID == "" {
		return false, false
	}
	// Pre-check snapshot metadata as defense-in-depth before even touching the browser
	if chat.IsBlockedBySilentUnreadShield(cfg.AIReplySilentAllowMutedGroupUnread) {
		s.recordSilentUnreadSkip(chat.Name, "快照检测到未读红点", true)
		return false, false
	}
	// Layer 4: Single-tick synchronous browser atomic guard (0ms TOCTOU gap!) right before clicking!
	guard := chatOpenGuard{
		ForbidUnread:          true,
		AllowMutedGroupUnread: cfg.AIReplySilentAllowMutedGroupUnread,
		ExpectedLastMid:       strings.TrimSpace(chat.LastMsgID),
		RequireExactID:        true,
	}
	_, skippedReason, err := openChatByIDInBrowserWithGuard(runCtx, browserCtx, chat.ID, chat.Name, guard)
	if skippedReason != "" {
		s.recordSilentUnreadSkip(chat.Name, formatSilentSkipReasonCN(skippedReason), true)
		return false, false
	}
	if err != nil {
		return false, false
	}
	openedWindow = true

	s.mu.Lock()
	prevWM, hasPrevWM := s.silentWatermarks[chat.ID]
	s.mu.Unlock()

	fetchCnt := cfg.AIReplyHistoryCount
	if fetchCnt < 20 {
		fetchCnt = 20
	}
	chatType := "private"
	if chat.ChatMode == 2 {
		chatType = "group"
		if fetchCnt < 40 {
			fetchCnt = 40
		}
	}

	pagesLoaded := 0
	yieldedMidScroll := false
	newMsgMidScroll := false
	if cfg.AIReplySilentFullHistory {
		maxPages := cfg.AIReplySilentMaxPages
		if maxPages <= 0 {
			maxPages = 20
		}
		maxMsgs := cfg.AIReplySilentMaxMessages
		if maxMsgs < 40 {
			maxMsgs = 400
		}
		stopBeforeMid := ""
		if hasPrevWM && prevWM.DeepBackfilled && strings.TrimSpace(prevWM.LastObservedMid) != "" {
			stopBeforeMid = strings.TrimSpace(prevWM.LastObservedMid)
		}
		shouldYield := func() bool {
			if s.bot != nil && s.bot.Viewport != nil && s.bot.Viewport.IsUserRecentlyActive(20*time.Second) {
				yieldedMidScroll = true
				return true
			}
			return false
		}
		var loadedCount int
		pagesLoaded, loadedCount, newMsgMidScroll = loadFullChatHistoryInBrowser(runCtx, browserCtx, chat.ID, maxPages, maxMsgs, stopBeforeMid, shouldYield)
		if newMsgMidScroll {
			yieldedMidScroll = true
			s.recordSilentUnreadSkip(chat.Name, "翻页期间检测到新消息到达，已立刻停翻退窗防吞红点", false)
			if s.bot != nil {
				s.bot.Log("warn", "🛡️ [静默学习看门狗] 深抓「%s」期间收到最新消息，已立即终止翻页并退出窗口，请人工留意该客户消息！", chat.Name)
			}
		}
		if maxMsgs > fetchCnt {
			fetchCnt = maxMsgs
		}
		if loadedCount+20 > fetchCnt {
			fetchCnt = loadedCount + 20
		}
		if fetchCnt > 1000 {
			fetchCnt = 1000
		}
	}

	scraped, err := scrapeActiveChatMessages(browserCtx, fetchCnt)
	if err != nil || len(scraped.Messages) == 0 {
		return false, openedWindow
	}
	chatName := strings.TrimSpace(chat.Name)
	if chatName == "" {
		chatName = scraped.ContactName
	}
	lastMid := strings.TrimSpace(chat.LastMsgID)
	if lastMid == "" {
		lastMid = scraped.Messages[len(scraped.Messages)-1].Mid
	}
	oldestMid := strings.TrimSpace(scraped.Messages[0].Mid)
	if oldestMid == "" {
		oldestMid = prevWM.OldestArchivedMid
	}

	// 1. Default Auto-Upload Full Chat Transcript to Private GitHub Vault (deduplicated by mid)
	addedMsgs := 0
	if s.Vault != nil {
		if n, _, verr := s.Vault.AppendRawChatTranscript(chatType, chat.ID, chatName, scraped.Messages); verr == nil {
			addedMsgs = n
		}
	}

	// 2. Private chats: Extract real (Customer Question -> Human Reply) turns to train Playbook frequencies & probabilities!
	pbRecorded := 0
	if chatType == "private" && s.Playbook != nil {
		turns := ExtractHumanQATurns(scraped.Messages)
		for _, turn := range turns {
			if turn.LastSelfMid != "" {
				s.mu.Lock()
				_, sentByAI := s.aiSentMids[s.seenKey(chat.ID, turn.LastSelfMid)]
				s.mu.Unlock()
				if sentByAI {
					continue // Never count pure unmodified AI auto-replies as human preference!
				}
			}
			turnKey := ""
			if turn.LastSelfMid != "" {
				turnKey = chat.ID + ":" + turn.LastSelfMid
			}
			if sc, ok := s.Playbook.RecordObservedHumanTurn(turn.CustomerText, turn.HumanSegments, turnKey); ok {
				pbRecorded++
				if s.bot != nil {
					minS := effectiveSceneMinSamples(sc, cfg)
					s.bot.Log("info", "📊 静默学习观察到干净人工回复 → 场景「%s」（静默观察 %d 次 · 人工点选 %d/%d 次，已入队同步服务器/仓库）", sc.Title, sc.ObservedTotal, sc.TotalSelections, minS)
				}
			}
		}
	}

	// 3. Feed FULL newly harvested conversation in chronological chunks (max 45 msgs / ~3200 runes per chunk) into LearningService
	chunksQueued := 0
	if s.Learning != nil {
		distillMsgs := scraped.Messages
		if hasPrevWM && prevWM.DeepBackfilled && strings.TrimSpace(prevWM.LastDistilledMid) != "" {
			for idx, m := range scraped.Messages {
				if strings.TrimSpace(m.Mid) == strings.TrimSpace(prevWM.LastDistilledMid) {
					if idx+1 < len(scraped.Messages) {
						distillMsgs = scraped.Messages[idx+1:]
					} else {
						distillMsgs = nil
					}
					break
				}
			}
		}

		// Filter to substantive messages
		validMsgs := make([]ChatMessageContext, 0, len(distillMsgs))
		for _, m := range distillMsgs {
			if m.Role == "system" || strings.TrimSpace(m.Text) == "" {
				continue
			}
			validMsgs = append(validMsgs, m)
		}

		const maxChunkMsgs = 45
		const maxChunkRunes = 3200
		flushChunk := func(chunk []ChatMessageContext) {
			if len(chunk) == 0 {
				return
			}
			var ctxLines []string
			var custLines []string
			var selfLines []string
			for _, m := range chunk {
				txt := strings.TrimSpace(m.Text)
				who := "客户"
				if chatType == "group" {
					if strings.TrimSpace(m.Sender) != "" {
						who = strings.TrimSpace(m.Sender)
					} else {
						who = "群成员"
					}
				}
				if m.Role == "self" {
					who = "人工(我方)"
					selfLines = append(selfLines, txt)
				} else {
					custLines = append(custLines, txt)
				}
				prefix := who
				if ts := strings.TrimSpace(m.Time); ts != "" {
					prefix = "[" + ts + "] " + who
				}
				ctxLines = append(ctxLines, prefix+": "+txt)
			}
			joinedCust := strings.TrimSpace(strings.Join(custLines, "\n"))
			joinedSelf := strings.TrimSpace(strings.Join(selfLines, "\n"))
			if isTrivialChatText(joinedCust) && isTrivialChatText(joinedSelf) {
				return
			}
			firstMid := strings.TrimSpace(chunk[0].Mid)
			endMid := strings.TrimSpace(chunk[len(chunk)-1].Mid)
			if firstMid == "" {
				firstMid = shortSHA256([]byte(chunk[0].Text + "|" + chunk[0].Time))[:8]
			}
			if endMid == "" {
				endMid = shortSHA256([]byte(chunk[len(chunk)-1].Text + "|" + chunk[len(chunk)-1].Time))[:8]
			}
			src := "silent_read_private"
			isCustTurn := joinedSelf == ""
			if chatType == "group" {
				src = "silent_read_group"
				isCustTurn = true
			}
			if s.Learning.RecordManualSample(ManualReplySample{
				ChatID:         chat.ID,
				ContactName:    chatName,
				MatchedKeyword: hitKw,
				Source:         src,
				IsCustomerTurn: isCustTurn,
				CustomerText:   truncateRunes(joinedCust, 900),
				HumanReplyText: truncateRunes(joinedSelf, 900),
				ContextSnippet: strings.Join(ctxLines, "\n"),
				LastSelfMid:    endMid,
				DedupKey:       fmt.Sprintf("silent_chunk:%s:%s:%s-%s", chatType, chat.ID, firstMid, endMid),
			}) {
				chunksQueued++
			}
		}

		curChunk := make([]ChatMessageContext, 0, maxChunkMsgs)
		curRunes := 0
		for _, m := range validMsgs {
			lineRunes := len([]rune(strings.TrimSpace(m.Text))) + 24
			if len(curChunk) > 0 && (len(curChunk) >= maxChunkMsgs || curRunes+lineRunes > maxChunkRunes) {
				flushChunk(curChunk)
				curChunk = curChunk[:0]
				curRunes = 0
			}
			curChunk = append(curChunk, m)
			curRunes += lineRunes
		}
		flushChunk(curChunk)
	}

	// 4. Advance persistent silent watermark (marking DeepBackfilled once full-history pagination completed uninterrupted)
	now := time.Now()
	totalArchived := prevWM.TotalArchivedMsgs + addedMsgs
	if len(scraped.Messages) > totalArchived {
		totalArchived = len(scraped.Messages)
	}
	deepBackfilled := prevWM.DeepBackfilled
	if cfg.AIReplySilentFullHistory && !yieldedMidScroll && !newMsgMidScroll && runCtx.Err() == nil {
		deepBackfilled = true
	}
	lastDistilled := strings.TrimSpace(scraped.Messages[len(scraped.Messages)-1].Mid)
	if lastDistilled == "" {
		lastDistilled = lastMid
	}
	s.mu.Lock()
	s.silentWatermarks[chat.ID] = SilentLearnWatermark{
		ChatID:            chat.ID,
		ChatName:          chatName,
		ChatMode:          chat.ChatMode,
		LastObservedMid:   lastMid,
		OldestArchivedMid: oldestMid,
		TotalArchivedMsgs: totalArchived,
		DeepBackfilled:    deepBackfilled,
		LastDistilledMid:  lastDistilled,
		LastMsgTime:       chat.SendTime,
		ObservedAt:        now.Format("2006-01-02 15:04:05"),
		LastGroupScanUnix: now.Unix(),
	}
	s.persistSilentWatermarksLocked()
	s.mu.Unlock()

	if s.bot != nil && (addedMsgs > 0 || pbRecorded > 0 || chunksQueued > 0 || pagesLoaded > 0) {
		kindLabel := "已读无红点私聊"
		if chatType == "group" {
			kindLabel = "已读无红点群聊"
		}
		s.bot.Log("ok", "📚 [静默学习] 深抓完整历史完成（%s「%s」）：翻页 +%d 页共抓 %d 条，新增归档 %d 条，提取干净问答 %d 轮，切分 %d 段送 AI 分类吸收",
			kindLabel, chatName, pagesLoaded, len(scraped.Messages), addedMsgs, pbRecorded, chunksQueued)
	}
	return true, openedWindow
}

// ScanSilentReadCandidates lists recently active already-read zero-red-dot private & group chats (default 7 days)
// without opening any window (zero interference), so the user can batch-harvest history into Vault & Playbook.
func (s *AutoReplyService) ScanSilentReadCandidates(ctx context.Context, cfg Config, days int) ([]SilentScanCandidate, error) {
	cfg.Normalize()
	if days <= 0 {
		days = 7
	}
	if days > 60 {
		days = 60
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()

	browserCtx, err := s.ensureBrowserForScanLocked(ctx, cfg, true)
	if err != nil {
		return nil, err
	}
	scanRes, err := scanChatListFromBrowser(browserCtx)
	if err != nil {
		return nil, fmt.Errorf("扫描会话列表失败: %w", err)
	}

	privKWs := effectiveSilentPrivateKeywords(cfg)
	grpKWs := ParseKeywordList(cfg.AIReplySilentGroupKeywords)
	ignores := ParseKeywordList(cfg.AIReplyIgnoreKeywords)
	cutoff := followUpNow().AddDate(0, 0, -days)

	s.mu.Lock()
	wmCopy := make(map[string]SilentLearnWatermark, len(s.silentWatermarks))
	for k, v := range s.silentWatermarks {
		wmCopy[k] = v
	}
	s.mu.Unlock()

	out := make([]SilentScanCandidate, 0, 32)
	for _, c := range scanRes.Items {
		if strings.TrimSpace(c.ID) == "" || strings.TrimSpace(c.LastMsgID) == "" {
			continue
		}
		if _, ignored := MatchAnyKeyword(c.Name, ignores); ignored {
			continue
		}
		if c.ChatMode != 1 && c.ChatMode != 2 {
			continue
		}
		// Strict zero-red-dot shield across BOTH private and group chats!
		if c.IsBlockedBySilentUnreadShield(cfg.AIReplySilentAllowMutedGroupUnread) {
			continue
		}
		if ts, ok := parseTioSendTime(c.SendTime, followUpNow().Location()); ok && ts.Before(cutoff) {
			continue
		}
		hitKw := ""
		if c.ChatMode == 1 && len(privKWs) > 0 {
			hitKw, _ = MatchAnyKeyword(c.Name, privKWs)
		} else if c.ChatMode == 2 && len(grpKWs) > 0 {
			hitKw, _ = MatchAnyKeyword(c.Name, grpKWs)
		}
		role := "customer"
		if c.ChatMode == 2 {
			role = "group"
		} else if scanRes.CurrUID != "" && c.LastMsgUID == scanRes.CurrUID {
			role = "self"
		}
		wm, hasWM := wmCopy[c.ID]
		learned := hasWM && wm.LastObservedMid == c.LastMsgID && (!cfg.AIReplySilentFullHistory || wm.DeepBackfilled)
		out = append(out, SilentScanCandidate{
			ChatID:         c.ID,
			ChatName:       c.Name,
			ChatMode:       c.ChatMode,
			IsMutedGroup:   c.ChatMode == 2 && c.MsgFreeFlag == 1,
			LastMsgID:      c.LastMsgID,
			LastSenderRole: role,
			MsgResume:      truncateRunes(strings.TrimSpace(c.MsgResume), 60),
			SendTime:       c.SendTime,
			AlreadyLearned: learned,
			MatchedKeyword: hitKw,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].AlreadyLearned != out[j].AlreadyLearned {
			return !out[i].AlreadyLearned
		}
		return out[i].SendTime > out[j].SendTime
	})
	if len(out) > 60 {
		out = out[:60]
	}
	return out, nil
}

// HarvestSilentReadChats batch-reads selected already-read zero-red-dot private & group chats,
// auto-uploads complete transcripts to Private GitHub Vault, records human reply frequencies,
// and optionally triggers AI self-evolution proposal distillation immediately.
func (s *AutoReplyService) HarvestSilentReadChats(ctx context.Context, cfg Config, chatIDs []string, triggerDigest bool) (int, AutoReplySnapshot, error) {
	cfg.Normalize()
	if len(chatIDs) == 0 {
		return 0, s.Snapshot(), errors.New("请先勾选至少 1 个已读私聊或群聊会话")
	}
	if len(chatIDs) > 20 {
		chatIDs = chatIDs[:20]
	}

	s.opMu.Lock()
	browserCtx, err := s.ensureBrowserForScanLocked(ctx, cfg, true)
	if err != nil {
		s.opMu.Unlock()
		return 0, s.Snapshot(), err
	}
	scanRes, err := scanChatListFromBrowser(browserCtx)
	if err != nil {
		s.opMu.Unlock()
		return 0, s.Snapshot(), err
	}
	byID := make(map[string]UnreadChatItem, len(scanRes.Items))
	for _, c := range scanRes.Items {
		byID[c.ID] = c
	}

	harvested := 0
	for _, cid := range chatIDs {
		if ctx.Err() != nil {
			break
		}
		c, ok := byID[strings.TrimSpace(cid)]
		if !ok {
			continue
		}
		// Strict zero-red-dot shield across BOTH private and group chats!
		if c.IsBlockedBySilentUnreadShield(cfg.AIReplySilentAllowMutedGroupUnread) {
			s.recordSilentUnreadSkip(c.Name, "7天补学跳过未读红点会话", true)
			continue
		}
		okH, openedWindow := s.harvestSingleSilentChatWithStateLocked(ctx, browserCtx, cfg, c, "历史补学")
		if okH {
			harvested++
		}
		if openedWindow && ctx.Err() == nil && cfg.AIReplyExitChatAfterReply {
			s.exitActiveChatWindowLocked(ctx, browserCtx, cfg)
		}
	}
	if harvested > 0 {
		s.mu.Lock()
		s.status.LastSilentScanAt = time.Now().Format("15:04:05")
		s.status.SilentScannedChats += harvested
		s.mu.Unlock()
	}
	s.opMu.Unlock()

	if triggerDigest && harvested > 0 && s.Learning != nil {
		_, _ = s.Learning.DigestPendingSamplesNow(ctx, cfg)
	}
	s.broadcastUpdate()
	return harvested, s.Snapshot(), nil
}

// exitActiveChatWindowLocked refreshes the Tio-IM page while holding s.opMu so the server releases
// active-chat focus and subsequent messages from the same customer show a fresh red dot.
// Because s.opMu is held until #tioim-chat-list is back, background polling never mistakes the reload for a disconnect.
func (s *AutoReplyService) exitActiveChatWindowLocked(runCtx, browserCtx context.Context, cfg Config) {
	if !cfg.AIReplyExitChatAfterReply || runCtx.Err() != nil {
		return
	}
	checkCtx, cancel := context.WithTimeout(browserCtx, 3*time.Second)
	hasOpenChat, _ := chromedp.Run(checkCtx, chromedp.Evaluate[bool](`(() => {
		const appVue = document.querySelector('#app') && document.querySelector('#app').__vue__;
		const ws = appVue && appVue.$store && appVue.$store.state && appVue.$store.state.Ws;
		if (ws && String(ws.chatOn || '').trim() !== '') return true;
		const ed = document.querySelector('#chat-editor');
		return !!(ed && ed.offsetParent !== null);
	})()`))
	cancel()
	if !hasOpenChat {
		return
	}

	s.bot.Log("info", "🔄 读稿/静默采集完成，自动刷新退出当前聊天窗口以恢复红点提示...")
	relCtx, relCancel := context.WithTimeout(browserCtx, 15*time.Second)
	stopWatch := context.AfterFunc(runCtx, relCancel)
	err := chromedp.Do(relCtx, chromedp.Reload())
	stopWatch()
	relCancel()
	if err != nil {
		if runCtx.Err() == nil {
			s.bot.Log("warn", "🔄 自动刷新退出窗口提示（已由当前窗口穿透扫描兜底）: %v", err)
		}
		return
	}
	if state, werr := s.bot.waitPageState(runCtx, browserCtx, 15*time.Second); werr != nil || state != "home" {
		if runCtx.Err() == nil {
			s.bot.Log("warn", "🔄 刷新后等待会话列表就绪提示（state=%q err=%v）", state, werr)
		}
		return
	}
	_ = sleepCtx(runCtx, 450*time.Millisecond)
	s.bot.Viewport.PushSnapshotFrame(browserCtx)
}

// captureManualLeftIMReplyLocked scrapes a chat where the human just typed a direct reply in the left IM,
// auto-archives it to the Private Vault, records human reply frequency in PlaybookBanditStore,
// records the Q&A pair for hourly AI learning, and resolves any stale pending card for that customer.
// Uses the single-tick atomic zero-red-dot guard so it NEVER steals a newly-arrived unread message!
// Caller must hold s.opMu.
func (s *AutoReplyService) captureManualLeftIMReplyLocked(runCtx, browserCtx context.Context, chat UnreadChatItem, hitKw string) {
	if s.Learning == nil || chat.ID == "" {
		return
	}
	_, skippedReason, err := openChatByIDInBrowserWithGuard(runCtx, browserCtx, chat.ID, chat.Name, chatOpenGuard{
		ForbidUnread:          true,
		AllowMutedGroupUnread: false,
		ExpectedLastMid:       strings.TrimSpace(chat.LastMsgID),
		RequireExactID:        true,
	})
	if skippedReason != "" {
		s.recordSilentUnreadSkip(chat.Name, "后台捕获人工回复时拦截红点："+formatSilentSkipReasonCN(skippedReason), true)
		return
	}
	if err != nil {
		return
	}
	scraped, err := scrapeActiveChatMessages(browserCtx, 16)
	if err != nil || len(scraped.Messages) == 0 {
		return
	}
	if s.Vault != nil {
		_, _, _ = s.Vault.AppendRawChatTranscript("private", chat.ID, chat.Name, scraped.Messages)
	}

	// Extract trailing self burst (human's reply) and the immediately preceding customer burst
	selfLines := make([]string, 0, 4)
	custLines := make([]string, 0, 4)
	lastSelfMid := chat.LastMsgID
	idx := len(scraped.Messages) - 1
	for idx >= 0 && scraped.Messages[idx].Role == "system" {
		idx--
	}
	for idx >= 0 && scraped.Messages[idx].Role == "self" {
		t := strings.TrimSpace(scraped.Messages[idx].Text)
		if t != "" {
			selfLines = append([]string{t}, selfLines...)
		}
		if lastSelfMid == "" && scraped.Messages[idx].Mid != "" {
			lastSelfMid = scraped.Messages[idx].Mid
		}
		idx--
	}
	for idx >= 0 && scraped.Messages[idx].Role == "system" {
		idx--
	}
	for idx >= 0 && scraped.Messages[idx].Role == "customer" {
		t := strings.TrimSpace(scraped.Messages[idx].Text)
		if t != "" {
			custLines = append([]string{t}, custLines...)
		}
		idx--
	}
	if len(selfLines) == 0 {
		return
	}

	var ctxBuf strings.Builder
	startCtx := len(scraped.Messages) - 6
	if startCtx < 0 {
		startCtx = 0
	}
	for _, m := range scraped.Messages[startCtx:] {
		if m.Role == "system" {
			continue
		}
		who := "客户"
		if m.Role == "self" {
			who = "人工(我方)"
		}
		ctxBuf.WriteString(who + ": " + strings.TrimSpace(m.Text) + "\n")
	}

	// If there was an active AI draft for this chat, capture its original draft for side-by-side learning & resolve the card
	aiOrig := ""
	s.mu.Lock()
	for i := range s.drafts {
		if s.drafts[i].ChatID == chat.ID && isActiveDraftStatus(s.drafts[i].Status) {
			if len(s.drafts[i].Segments) > 0 && aiOrig == "" {
				aiOrig = strings.Join(s.drafts[i].Segments, "\n")
			}
			s.drafts[i].Status = "manual_replied"
			s.drafts[i].Reason = "检测到人工已在左屏亲手回复，已自动收录到待学习样本池"
			s.drafts[i].UpdatedAt = time.Now().Format("2006-01-02 15:04:05")
		}
	}
	s.recomputeCountersLocked()
	s.persistDraftsLocked()
	s.mu.Unlock()

	s.Learning.RecordManualSample(ManualReplySample{
		ChatID:         chat.ID,
		ContactName:    chat.Name,
		MatchedKeyword: hitKw,
		Source:         "manual_left_im",
		CustomerText:   strings.Join(custLines, "\n"),
		AIOriginalText: aiOrig,
		HumanReplyText: strings.Join(selfLines, "\n"),
		ContextSnippet: strings.TrimSpace(ctxBuf.String()),
		LastSelfMid:    lastSelfMid,
		DedupKey:       "mid:" + chat.ID + ":" + lastSelfMid,
	})
	if s.Playbook != nil && len(custLines) > 0 {
		turnKey := ""
		if lastSelfMid != "" {
			turnKey = chat.ID + ":" + lastSelfMid
		}
		_, _ = s.Playbook.RecordObservedHumanTurn(strings.Join(custLines, "\n"), selfLines, turnKey)
	}
}

var (
	personalPhotoExemptRe   = regexp.MustCompile(`朋友圈|聚餐|团建|报销|截图|凭证|小票|执照|产品|水果|果园|发圈|宣传图|素材|合同`)
	personalPhotoReqRe      = regexp.MustCompile(`(?:发|给|传|来)(?:一张|张|个|几张|点)?(?:你|你的|您|您的|本人|自己|真实)?(?:的)?(?:照片|自拍|相片|生活照|近照|玉照)|(?:看看|看一下|看下|想看|瞧瞧|看)(?:你|你的|您|您的)(?:的)?(?:照片|自拍|相片|生活照|本人|样子|长啥样|长什么样)|(?:你|您)长(?:啥|什么)样|爆照|(?:有没有|有)(?:你|你的|您|您的)(?:的)?(?:照片|自拍|生活照|近照)`)
	personalCallReqRe       = regexp.MustCompile(`(?:打|拨|来|通)(?:个|一下|通)?(?:视频|语音|电话)|(?:开|连)(?:个|一下)?(?:视频|语音)|(?:视频|语音)(?:通话|连线|连麦|聊一下|聊聊|看看)|(?:接|回)(?:个|一下)?电话|(?:给我|帮我)打(?:个|一下)?电话|(?:留|发|给|告诉我)(?:个|一下)?(?:电话|手机号|手机号码|号码)|(?:你|你的|您|您的)?手机号(?:码)?(?:多少|发我|给我|是啥|是什么)`)
	personalWechatExemptRe  = regexp.MustCompile(`微信群|朋友圈|提现|收款|付款|转账|支付|截图|小票`)
	personalWechatReqRe     = regexp.MustCompile(`(?:加|添)(?:你|您|个|一下)?(?:的)?(?:微信|vx|v信|威信|微信号)|(?:你|你的|您|您的)?微信号(?:多少|发我|给我|是啥|是什么)?|(?:换|转|去|移步)(?:个|到)?微信(?:聊|说|沟通)|(?:有没有|有)(?:你|你的|您|您的)?微信`)
	personalOfflineExemptRe = regexp.MustCompile(`工作室费用|开工作室|工作室支持|工作室物资|申请工作室|工作室补贴|报销|政策|团建`)
	personalOfflineReqRe    = regexp.MustCompile(`(?:你|你的|您|您的|你们)?工作室(?:具体)?(?:在|地址在)?哪|(?:发|给|共享)(?:个|一下)?(?:定位|位置|地址)|(?:你|您)(?:现在|目前|平时)?(?:在|住|常驻)(?:哪个城市|哪里|哪儿|什么地方)|(?:线下|约个时间|约个地方|抽空)?(?:见个面|见面聊|当面聊|当面见|线下见)|(?:我|我们)?(?:去|过去|过来)(?:找你|你那|你那边|你工作室)`)
)

// detectPersonalOrOfflineBoundaryRequest catches personal/physical/offline requests that a text AI
// cannot legitimately fulfill (asking for personal photos/selfies, video/voice calls, private WeChat,
// or personal studio address / offline meetups), while exempting legitimate business queries.
func detectPersonalOrOfflineBoundaryRequest(text string) (category, matched string, ok bool) {
	s := strings.TrimSpace(text)
	if s == "" {
		return "", "", false
	}
	low := strings.ToLower(s)
	if !personalPhotoExemptRe.MatchString(s) {
		if m := personalPhotoReqRe.FindString(s); m != "" {
			return "索要本人照片/自拍", m, true
		}
	}
	if m := personalCallReqRe.FindString(s); m != "" {
		return "要求视频/语音/电话", m, true
	}
	if !personalWechatExemptRe.MatchString(s) {
		if m := personalWechatReqRe.FindString(low); m != "" {
			return "索要私人微信", m, true
		}
	}
	if !personalOfflineExemptRe.MatchString(s) {
		if m := personalOfflineReqRe.FindString(s); m != "" {
			return "询问本人地址/约线下见面", m, true
		}
	}
	return "", "", false
}

// buildVaultCandidateOptions builds deduplicated clickable ReplyCandidateOptions from a matched PlaybookScene
// and any high-scoring VaultRawChatHits.
func buildVaultCandidateOptions(cfg Config, scene *PlaybookScene, sceneScore float64, rawHits []VaultRawChatHit) []ReplyCandidateOption {
	opts := make([]ReplyCandidateOption, 0, 4)
	seenFP := make(map[string]struct{})

	if scene != nil {
		minS := effectiveSceneMinSamples(*scene, cfg)
		grad := scene.TotalSelections >= minS
		isCurated := strings.HasPrefix(scene.ID, "curated_")
		for _, o := range scene.Options {
			if o.Disabled || len(o.Segments) == 0 {
				continue
			}
			joined := strings.Join(o.Segments, "\n")
			if !isCurated && isNoisyOptionText(joined) {
				continue
			}
			fp := normalizeReplyFingerprint(joined)
			if _, dup := seenFP[fp]; dup {
				continue
			}
			seenFP[fp] = struct{}{}
			pct := int(o.Probability*100 + 0.5)
			lbl := fmt.Sprintf("📚 仓库话术 · 人工选中 %d/%d 次 (%d%%)", o.PickCount, scene.TotalSelections, pct)
			if o.PickCount > 0 && o.ObservedCount > 0 {
				lbl = fmt.Sprintf("👤 人工原声 · 选过 %d/%d 次 (%d%%) · 观察 %d 次", o.PickCount, scene.TotalSelections, pct, o.ObservedCount)
			} else if o.PickCount == 0 && o.ObservedCount > 0 {
				lbl = fmt.Sprintf("👤 静默观察 %d 次 · 待人工点选 (0/%d)", o.ObservedCount, minS)
			} else if o.PickCount == 0 {
				lbl = fmt.Sprintf("📚 仓库候选 · 待人工点选 (0/%d)", minS)
			}
			opts = append(opts, ReplyCandidateOption{
				OptionID:      o.ID,
				SceneID:       scene.ID,
				Source:        "vault_scene",
				Label:         lbl,
				Segments:      append([]string(nil), o.Segments...),
				PickCount:     o.PickCount,
				ObservedCount: o.ObservedCount,
				TotalPicks:    scene.TotalSelections,
				Probability:   o.Probability,
				MatchScore:    sceneScore,
				Graduated:     grad && o.PickCount >= cfg.AIReplyProbOptionMinPicks,
			})
			if len(opts) >= 3 {
				break
			}
		}
	}

	for i, h := range rawHits {
		if len(opts) >= 3 {
			break
		}
		segs := cleanReplySegments(strings.Split(h.HumanReply, "\n"), cfg.AIReplySplitSegments)
		if len(segs) == 0 {
			continue
		}
		joined := strings.Join(segs, "\n")
		if isNoisyOptionText(joined) {
			continue
		}
		fp := normalizeReplyFingerprint(joined)
		if _, dup := seenFP[fp]; dup {
			continue
		}
		seenFP[fp] = struct{}{}
		opts = append(opts, ReplyCandidateOption{
			OptionID:   fmt.Sprintf("raw_%d_%s", i+1, shortSHA256([]byte(fp))[:6]),
			Source:     "vault_raw_chat",
			Label:      fmt.Sprintf("🗂️ 历史实聊命中（相似度 %.0f%%）", h.Score*100),
			Segments:   segs,
			MatchScore: h.Score,
		})
	}
	return opts
}

// processMatchedChatLocked opens the customer's chat, scrapes recent messages, auto-archives to Private Vault,
// checks media/risk guards, then executes the strict v2.0.0 3-Tier Lookup Waterfall:
//   Tier 1: Search Private Vault keywords (PlaybookBanditStore + raw_chats).
//           ONLY graduated scenes (>= MinSamples human picks + human-picked sentence + redline pass) may auto-send!
//           Ungraduated vault hits ALWAYS surface clickable multi-option review cards for human selection.
//   Tier 2: Vault miss -> Search Document Knowledge Base (QuickQAs / DailyBriefings / memory_archive / memory_learned).
//           Grounded doc hits ALWAYS surface human review cards in graduated_auto/draft modes (0/5 not graduated!).
//   Tier 3: Neither Vault nor Docs have a grounded answer -> Yellow needs_human blank alert (NEVER fabricate!).
// Caller must hold s.opMu.
func (s *AutoReplyService) processMatchedChatLocked(
	runCtx, browserCtx context.Context,
	cfg Config,
	chat UnreadChatItem,
	hitKw string,
	isDryRun bool,
	existingDraftID string,
) ReplyDraftItem {
	// Hard physical guard: NEVER generate or send automatic replies while in Silent-Scan Learning Mode!
	if !isDryRun && (s.IsSilentLearnOnly() || cfg.AIReplyMode == "silent_learn") {
		return ReplyDraftItem{}
	}
	s.bot.Log("info", "🔴 [红点监听读稿] 命中红点客户「%s」（关键词：%s，未读 %d 条），正在抓取近 %d 条记录生成建议...", chat.Name, hitKw, chat.NotReadCount, cfg.AIReplyHistoryCount)

	if !isDryRun && chat.ID != "" {
		if _, err := openChatByIDInBrowser(runCtx, browserCtx, chat.ID, chat.Name); err != nil {
			s.bot.Log("warn", "🤖 打开客户「%s」会话失败: %v", chat.Name, err)
			return ReplyDraftItem{}
		}
	}
	s.bot.Viewport.PushSnapshotFrame(browserCtx)

	scraped, err := scrapeActiveChatMessages(browserCtx, cfg.AIReplyHistoryCount)
	if err != nil {
		s.bot.Log("warn", "🤖 抓取客户「%s」聊天记录失败: %v", chat.Name, err)
		return ReplyDraftItem{}
	}
	contactName := strings.TrimSpace(chat.Name)
	if contactName == "" {
		contactName = scraped.ContactName
	}
	chatID := strings.TrimSpace(chat.ID)
	if chatID == "" {
		chatID = scraped.ChatID
	}
	lastMsgID := strings.TrimSpace(chat.LastMsgID)
	if lastMsgID == "" && len(scraped.Messages) > 0 {
		lastMsgID = scraped.Messages[len(scraped.Messages)-1].Mid
	}

	// Default automatic archival of full scanned private chat to Private GitHub Vault (deduplicated by mid)
	if !isDryRun && s.Vault != nil && len(scraped.Messages) > 0 {
		_, _, _ = s.Vault.AppendRawChatTranscript("private", chatID, contactName, scraped.Messages)
	}

	// Double-check: in normal red-dot mode, never reply if the latest non-system message is already from self
	if !isDryRun && len(scraped.Messages) > 0 {
		for i := len(scraped.Messages) - 1; i >= 0; i-- {
			if scraped.Messages[i].Role == "system" {
				continue
			}
			if scraped.Messages[i].Role == "self" {
				s.mu.Lock()
				s.seen[s.seenKey(chatID, lastMsgID)] = time.Now().Unix()
				s.persistSeenLocked()
				s.mu.Unlock()
				s.bot.Log("info", "🤖 客户「%s」最新一条消息已是我方回复，跳过重复应答", contactName)
				return ReplyDraftItem{}
			}
			break
		}
	}

	burst, latestCustText, mediaTypes := extractLatestCustomerBurst(scraped.Messages)
	hasImageMedia, hasNonImageMedia, burstImgURLs := classifyMediaBurst(burst)
	mediaPolicy := decideMediaHandlingPolicy(cfg, isDryRun, mediaTypes, hasImageMedia, hasNonImageMedia)
	draftID := existingDraftID
	if draftID == "" {
		draftID = fmt.Sprintf("dr_%d_%s", time.Now().UnixMilli(), shortSHA256([]byte(chatID+":"+lastMsgID))[:8])
	}

	item := ReplyDraftItem{
		ID:                 draftID,
		ChatID:             chatID,
		ContactName:        contactName,
		MatchedKeyword:     hitKw,
		UnreadCount:        chat.NotReadCount,
		LastMsgID:          lastMsgID,
		LatestCustomerText: latestCustText,
		ContextMessages:    scraped.Messages,
		IsDryRun:           isDryRun,
	}

	// Guard 1: Non-text media guard
	var visionImages []AIImageAttachment
	carriedVisualContext := false
	if mediaPolicy == "yellow_only" {
		item.Status = "needs_human"
		item.MediaAlert = true
		item.MediaTypes = mediaTypes
		item.IntentSummary = "客户发来了 " + strings.Join(mediaTypes, " / ") + " 消息"
		if hasImageMedia && !hasNonImageMedia && cfg.AIReplyMode == "auto" {
			item.Reason = "当前关闭了「自动识图并解释图片内容」，已按安全策略标黄待人工查看（勾选开启后全自动模式也能自动识图解释安全图片）"
		} else {
			item.Reason = "已按安全策略拦截非文本消息，标黄等待人工查看（可点「定位会话」直接查看，或点「重新生成」让 AI 起草过渡语）"
		}
		s.mu.Lock()
		s.status.DetectedCount++
		s.seen[s.seenKey(chatID, lastMsgID)] = time.Now().Unix()
		s.persistSeenLocked()
		s.upsertDraftLocked(item)
		s.mu.Unlock()
		s.bot.Log("warn", "🟡 客户「%s」发送了 [%s]，已标黄提醒人工查看（未盲目自动回复）", contactName, strings.Join(mediaTypes, "/"))
		return item
	} else if mediaPolicy == "vision_explain" {
		burstImgMids := extractBurstImageMids(burst)
		burstImgFallbacks := extractBurstImageFallbacks(burst)
		visionImages = captureChatImagesWithFallbacks(browserCtx, burstImgURLs, burstImgFallbacks, burstImgMids, cfg.URL, 4)
		if len(visionImages) > 0 {
			item.MediaAlert = true
			item.MediaTypes = mediaTypes
			item.VisionImageCount = len(visionImages)
			s.bot.Log("info", "🖼️ 客户「%s」发来图片/表情包，已抓到 %d 张高清图（%s），正送入多模态 AI 自动识图解释...", contactName, len(visionImages), formatCapturedImagesDiag(visionImages))
		} else if !isDryRun {
			item.Status = "needs_human"
			item.MediaAlert = true
			item.MediaTypes = mediaTypes
			item.IntentSummary = "客户发来了 " + strings.Join(mediaTypes, " / ") + " 消息"
			item.Reason = "未能抓取到图片原图（可能受页面加载或图床限制），已安全降级为标黄待人工查看"
			s.mu.Lock()
			s.status.DetectedCount++
			s.seen[s.seenKey(chatID, lastMsgID)] = time.Now().Unix()
			s.persistSeenLocked()
			s.upsertDraftLocked(item)
			s.mu.Unlock()
			s.bot.Log("warn", "🟡 客户「%s」发送了图片但暂未抓到图像数据（URL=%d, MID=%d），已安全标黄提醒人工查看", contactName, len(burstImgURLs), len(burstImgMids))
			return item
		}
	} else if mediaPolicy == "none" && visualFollowUpCueRe.MatchString(latestCustText) && (isDryRun || cfg.AIReplyMode != "auto" || cfg.AIReplyAutoVisionReply) {
		if fuURLs, fuFallbacks, fuMids, ok := extractRecentVisualFollowUp(scraped.Messages, burst); ok {
			visionImages = captureChatImagesWithFallbacks(browserCtx, fuURLs, fuFallbacks, fuMids, cfg.URL, 2)
			if len(visionImages) > 0 {
				carriedVisualContext = true
				item.MediaAlert = true
				item.VisionImageCount = len(visionImages)
				s.bot.Log("info", "🔁 客户「%s」追问刚发过的图片/表情包内容，已自动回溯带回 %d 张历史图（%s）送入多模态 AI 精准作答...", contactName, len(visionImages), formatCapturedImagesDiag(visionImages))
			}
		}
	}

	// Guard 1.5: Personal / physical / offline boundary requests -> 0-token Yellow Human Alert!
	if bCat, bHit, isBoundary := detectPersonalOrOfflineBoundaryRequest(latestCustText); isBoundary {
		item.Status = "needs_human"
		item.Segments = []string{}
		item.IntentSummary = "客户提出「" + bCat + "」等私人/线下请求"
		item.Reason = fmt.Sprintf("命中私人/实体边界守卫（%s：「%s」），AI 无法代发本人照片、接听音视频或做线下承诺，已留空标黄待人工亲手回复（若需 AI 起草婉拒语可点「重新生成」）", bCat, bHit)
		s.mu.Lock()
		if !isDryRun {
			s.status.DetectedCount++
			s.seen[s.seenKey(chatID, lastMsgID)] = time.Now().Unix()
			s.persistSeenLocked()
		}
		s.upsertDraftLocked(item)
		s.mu.Unlock()
		s.bot.Log("warn", "🟡 客户「%s」提出【%s】私人/线下请求（命中「%s」），已留空标黄待人工亲手处理（未盲回）", contactName, bCat, bHit)
		return item
	}

	// Guard 2: Sensitive keyword circuit breaker (NEVER auto-sends even on graduated scenes!)
	sensitiveKWs := ParseKeywordList(cfg.AIReplySensitiveKeywords)
	if riskKw, hitRisk := MatchAnyKeyword(latestCustText, sensitiveKWs); hitRisk {
		item.RiskAlert = true
		item.RiskKeyword = riskKw
	}

	// =========================================================================
	// TIER 1: Private Vault Keyword Search FIRST (< 2ms local mirror lookup!)
	// =========================================================================
	var matchedScene *PlaybookScene
	var sceneScore float64
	var rawVaultHits []VaultRawChatHit
	var vaultCandidates []ReplyCandidateOption
	if cfg.AIReplyPlaybookFirstEnabled && len(visionImages) == 0 && !item.MediaAlert {
		if s.Playbook != nil {
			matchedScene, sceneScore, _ = s.Playbook.MatchScene(latestCustText)
		}
		if s.Vault != nil {
			rawVaultHits = s.Vault.SearchRawChatQA(latestCustText, 3)
		}
		item.VaultHitCount = len(rawVaultHits)
		if matchedScene != nil {
			item.MatchedSceneID = matchedScene.ID
			item.MatchedSceneTitle = matchedScene.Title
			item.MatchedSceneScore = sceneScore
			item.SceneTotalSelections = matchedScene.TotalSelections
			item.SceneMinSamples = effectiveSceneMinSamples(*matchedScene, cfg)
		}
		vaultCandidates = buildVaultCandidateOptions(cfg, matchedScene, sceneScore, rawVaultHits)

		// Tier 1A — GRADUATED SENTENCE PROBABILISTIC AUTO-SEND (the ONLY non-legacy auto-send gate!)
		if matchedScene != nil && !isDryRun && !item.RiskAlert && !item.MediaAlert && (cfg.AIReplyMode == "graduated_auto" || cfg.AIReplyMode == "auto") && cfg.AIReplyProbAutoEnabled {
			redlineChecker := func(segs []string) (string, bool) {
				if issues, violated := CheckTextAgainstHardRedlines(cfg, segs); violated && len(issues) > 0 {
					return issues[0], true
				}
				return "", false
			}
			gradRes := s.Playbook.EvaluateGraduationAndSample(cfg, matchedScene, sceneScore, redlineChecker, nil)
			if gradRes.Allowed {
				s.mu.Lock()
				s.recomputeCountersLocked()
				lastSent, hasCD := s.cooldown[chatID]
				overHourCap := len(s.sentTimes) >= cfg.AIReplyMaxPerHour
				inCooldown := hasCD && time.Since(lastSent) < time.Duration(cfg.AIReplyCooldownSec)*time.Second
				s.mu.Unlock()

				if !overHourCap && !inCooldown {
					item.LookupTier = "vault_graduated"
					item.IntentSummary = "命中毕业仓库场景：" + gradRes.Scene.Title
					item.Segments = append([]string(nil), gradRes.SelectedOption.Segments...)
					item.SelectedOptionID = gradRes.SelectedOption.ID
					item.CandidateOptions = vaultCandidates
					item.ProbAutoRolled = true
					item.ProbAuditNote = gradRes.AuditNote
					item.Reason = gradRes.AuditNote
					item.UsedChannel = "vault_playbook"
					item.UsedModel = "empirical_probability"
					item.Status = "sending"
					s.mu.Lock()
					s.status.DetectedCount++
					s.upsertDraftLocked(item)
					s.mu.Unlock()

					// Natural human reading+typing buffer before sending graduated reply
					if cfg.AIReplyThinkDelayMax > 0 {
						minS, maxS := cfg.AIReplyThinkDelayMin, cfg.AIReplyThinkDelayMax
						if minS < 0 {
							minS = 0
						}
						if maxS < minS {
							maxS = minS
						}
						waitMs := int64(minS) * 1000
						if maxS > minS {
							waitMs += rand.Int63n(int64(maxS-minS) * 1000)
						}
						if waitMs > 250 {
							s.bot.Log("info", "⏳ 毕业句拟人打字缓冲 %.1fs 后发送（%s）", float64(waitMs)/1000.0, gradRes.Scene.Title)
							if !sleepCtx(runCtx, time.Duration(waitMs)*time.Millisecond) {
								item.Status = "needs_review"
								item.Reason = "拟人缓冲期间监听已停止，已转为人工草稿"
								s.mu.Lock()
								s.upsertDraftLocked(item)
								s.mu.Unlock()
								return item
							}
						}
					}

					if sendErr := s.sendSegmentsToChatLocked(runCtx, browserCtx, chatID, contactName, item.Segments); sendErr != nil {
						item.Status = "error"
						item.ErrorMsg = sendErr.Error()
						s.mu.Lock()
						s.upsertDraftLocked(item)
						s.mu.Unlock()
						s.bot.Log("error", "🎲 毕业句概率自动发送给客户「%s」失败: %v", contactName, sendErr)
						return item
					}
					item.Status = "sent"
					item.SentAt = time.Now().Format("2006-01-02 15:04:05")
					s.mu.Lock()
					s.seen[s.seenKey(chatID, lastMsgID)] = time.Now().Unix()
					s.persistSeenLocked()
					s.cooldown[chatID] = time.Now()
					s.sentTimes = append(s.sentTimes, time.Now())
					s.status.SentCount++
					s.upsertDraftLocked(item)
					s.mu.Unlock()

					AppendContactNote(s.appDir, chatID, contactName, ContactNoteEntry{
						CustomerMsg:   truncateRunes(latestCustText, 80),
						IntentSummary: item.IntentSummary,
						ReplySummary:  truncateRunes(strings.Join(item.Segments, " / "), 100),
						MatchedTarget: gradRes.Scene.Title,
					})
					s.bot.Log("ok", "✅%s → 已自动发给「%s」", gradRes.AuditNote, contactName)
					return item
				}
			} else if gradRes.BlockReason != "" && matchedScene != nil {
				item.ProbAuditNote = gradRes.BlockReason
			}
		}
	}

	// =========================================================================
	// TIER 2: Document Knowledge Base Lookup (+ AI Option alongside ungraduated Vault hits)
	// =========================================================================
	memText, _ := LoadCombinedMemoryArchiveAll(s.appDir, cfg.AIReplyQuickQAs, cfg.AIReplyDailyBriefings)
	contactNotes := GetContactNotes(s.appDir, chatID)
	strictDocGrounding := (cfg.AIReplyMode == "graduated_auto" || cfg.AIReplyMode == "draft") && len(visionImages) == 0 && !item.MediaAlert && len(vaultCandidates) == 0
	hasLLMKey := strings.TrimSpace(cfg.AIReplyPrimaryKey) != "" || (cfg.AIReplyFallbackEnabled && strings.TrimSpace(cfg.AIReplyFallbackKey) != "")

	var aiRes AIReplyResult
	var aiErr error
	if hasLLMKey {
		aiRes, aiErr = GenerateAIReply(runCtx, cfg, AIReplyRequest{
			ContactName:        contactName,
			MatchedKeyword:     hitKw,
			Messages:           scraped.Messages,
			Images:             visionImages,
			ContactNotes:       contactNotes,
			MemoryArchive:      memText,
			QuickQAs:           cfg.AIReplyQuickQAs,
			DailyBriefings:     cfg.AIReplyDailyBriefings,
			HardRedlines:       cfg.AIReplyHardRedlines,
			ExtraPrompt:        cfg.AIReplyExtraPrompt,
			SplitSegments:      cfg.AIReplySplitSegments,
			StrictDocGrounding: strictDocGrounding,
			VaultReferenceHits: rawVaultHits,
		})
	} else if len(vaultCandidates) == 0 {
		aiErr = errors.New("未配置 AI 大模型 API Key 且私有仓库未命中关键词")
	}

	// If Tier 1 already found Vault candidates, surface multi-option review card even if LLM errored!
	if len(vaultCandidates) > 0 {
		if aiErr == nil && aiRes.ShouldReply && !aiRes.NeedsHuman && len(aiRes.Segments) > 0 {
			aiFP := normalizeReplyFingerprint(strings.Join(aiRes.Segments, "\n"))
			dupAI := false
			for _, vc := range vaultCandidates {
				if normalizeReplyFingerprint(strings.Join(vc.Segments, "\n")) == aiFP {
					dupAI = true
					break
				}
			}
			if !dupAI {
				vaultCandidates = append(vaultCandidates, ReplyCandidateOption{
					OptionID: "ai_ctx_" + shortSHA256([]byte(aiFP))[:6],
					SceneID:  item.MatchedSceneID,
					Source:   "ai_contextual",
					Label:    "✨ AI 结合记忆现拟（点选发送后将自动入库计 1 次）",
					Segments: append([]string(nil), aiRes.Segments...),
				})
			}
			item.MatchedProfile = aiRes.MatchedProfile
			item.MatchedSections = append([]string(nil), aiRes.MatchedSections...)
			item.Thought = aiRes.Thought
			item.UsedChannel = aiRes.UsedChannel
			item.UsedModel = aiRes.UsedModel
			item.LatencyMs = aiRes.LatencyMs
		}
		item.LookupTier = "vault_review"
		item.CandidateOptions = vaultCandidates
		item.Segments = append([]string(nil), vaultCandidates[0].Segments...)
		item.SelectedOptionID = vaultCandidates[0].OptionID
		item.Status = "needs_review"
		if item.IntentSummary == "" {
			if matchedScene != nil {
				item.IntentSummary = "命中仓库场景：" + matchedScene.Title
			} else {
				item.IntentSummary = "命中私有仓库历史实聊话术"
			}
		}
		if item.RiskAlert {
			item.Reason = fmt.Sprintf("⚠️ 命中高敏词「%s」：已列出仓库话术选项，强制人工审核发送", item.RiskKeyword)
		} else if matchedScene != nil {
			rem := item.SceneMinSamples - item.SceneTotalSelections
			if rem < 0 {
				rem = 0
			}
			if cfg.AIReplyMode == "draft" {
				item.Reason = fmt.Sprintf("🛡️ 人工选发学习模式（0擅自回复）：命中场景「%s」（人工选 %d/%d 次 · 观察 %d 次），请点击下方选项自动发送并学习",
					matchedScene.Title, item.SceneTotalSelections, item.SceneMinSamples, matchedScene.ObservedTotal)
			} else if item.ProbAuditNote != "" {
				item.Reason = "📚 第1阶命中仓库话术（" + item.ProbAuditNote + "），请人工点选下方选项发送"
			} else {
				item.Reason = fmt.Sprintf("📚 第1阶命中仓库场景「%s」（已训练 %d/%d 次，再选 %d 次解锁按概率自发），请点击下方选项发送",
					matchedScene.Title, item.SceneTotalSelections, item.SceneMinSamples, rem)
			}
		} else {
			if cfg.AIReplyMode == "draft" {
				item.Reason = fmt.Sprintf("🛡️ 人工选发学习模式（0擅自回复）：命中 %d 条历史实聊话术，请点击下方选项自动发送并开始学习", len(rawVaultHits))
			} else {
				item.Reason = fmt.Sprintf("🗂️ 第1阶命中 %d 条历史实聊话术（尚未建立毕业场景），请人工点选发送并开始累计概率", len(rawVaultHits))
			}
		}
		s.mu.Lock()
		if !isDryRun {
			s.status.DetectedCount++
			s.seen[s.seenKey(chatID, lastMsgID)] = time.Now().Unix()
			s.persistSeenLocked()
		}
		s.upsertDraftLocked(item)
		s.mu.Unlock()
		s.bot.Log("ok", "📚 客户「%s」第1阶命中仓库话术，已生成 %d 个可选回复待人工点选发送（累计概率训练中）", contactName, len(vaultCandidates))
		return item
	}

	if aiErr != nil {
		item.Status = "error"
		item.ErrorMsg = aiErr.Error()
		item.Reason = "AI 查文档与生成话术失败，可点击「重新生成」重试或检查模型 Key"
		s.mu.Lock()
		s.status.DetectedCount++
		s.upsertDraftLocked(item)
		s.mu.Unlock()
		s.bot.Log("error", "🤖 为客户「%s」生成话术失败: %v", contactName, aiErr)
		return item
	}

	item.MatchedProfile = aiRes.MatchedProfile
	item.MatchedSections = append([]string(nil), aiRes.MatchedSections...)
	item.DocEvidence = aiRes.DocEvidence
	item.IntentSummary = aiRes.IntentSummary
	item.Thought = aiRes.Thought
	item.Segments = aiRes.Segments
	item.Reason = aiRes.Reason
	item.UsedChannel = aiRes.UsedChannel
	item.UsedModel = aiRes.UsedModel
	item.LatencyMs = aiRes.LatencyMs
	item.FallbackNote = aiRes.FallbackNote
	item.VisionAnalyzed = aiRes.VisionUsed
	item.ImageCategory = aiRes.ImageCategory
	item.VisionSummary = aiRes.VisionSummary
	if !aiRes.VisionUsed {
		item.VisionImageCount = 0
	}
	if len(item.MatchedSections) > 0 {
		s.bot.Log("info", "🎯 客户「%s」精准命中档案情景：%s", contactName, strings.Join(item.MatchedSections, " ｜ "))
	}
	if aiRes.VisionUsed && strings.TrimSpace(aiRes.VisionSummary) != "" {
		s.bot.Log("info", "🔍 客户「%s」识图完成（分类：%s）：%s", contactName, aiRes.ImageCategory, truncateRunes(aiRes.VisionSummary, 80))
	}
	if aiRes.GuardRewritten {
		s.bot.Log("info", "🛡️ 客户「%s」触发六合一质检哨兵（硬红线/去AI味/上线降层/理念防反/称呼地点/反画饼），已自动静默纠偏重写", contactName)
	}
	if aiRes.FallbackNote != "" {
		s.bot.Log("warn", "🤖 %s", aiRes.FallbackNote)
	}

	// Honest vision guard: if the model downgraded to text-only and customer sent an image/GIF or asked about visual/sticker content, NEVER fabricate a blind reply!
	if shouldBlockDowngradedVisionReply(aiRes, burst, latestCustText, carriedVisualContext) {
		item.Status = "needs_human"
		item.Segments = []string{}
		item.MediaAlert = true
		item.VisionAnalyzed = false
		item.Reason = fmt.Sprintf("当前模型 %s 不支持多模态识图（已降级纯文本，未盲回）。建议主通道用 Gemini 3 Flash，或国内配置智谱（同 Key 自动免费切 glm-4v-flash 识图）", aiRes.UsedModel)
		s.mu.Lock()
		if !isDryRun {
			s.status.DetectedCount++
			s.seen[s.seenKey(chatID, lastMsgID)] = time.Now().Unix()
			s.persistSeenLocked()
		}
		s.upsertDraftLocked(item)
		s.mu.Unlock()
		s.bot.Log("warn", "🟡 客户「%s」涉及图片/表情包内容，但当前模型 %s 降级纯文本不支持识图，已诚实标黄待人工处理（未盲回）", contactName, aiRes.UsedModel)
		return item
	}

	// =========================================================================
	// TIER 3: Neither Vault NOR Document Knowledge Base Has Answer -> Yellow Human Escalation!
	// =========================================================================
	if aiRes.ImageCategory == "financial_verify" || !aiRes.AnswerFoundInDocs || aiRes.NeedsHuman || !aiRes.ShouldReply || len(aiRes.Segments) == 0 {
		item.LookupTier = "no_answer_human"
		item.Status = "needs_human"
		item.Segments = []string{}
		if strings.TrimSpace(item.Reason) == "" {
			if aiRes.ImageCategory == "financial_verify" {
				item.Reason = "图片属于转账回执/个人查账核验或模糊无法辨认，已安全标黄待人工核实"
			} else if !aiRes.AnswerFoundInDocs {
				item.Reason = "🟡 第3阶：私有仓库与记忆文档库均未找到明确答案，已留空请人工回复（回复后将自动录入仓库并开始累计概率）"
			} else {
				item.Reason = "涉及具体查账/加仓/特批或档案未覆盖事项，AI 已留空不盲回，请人工核实后亲手回复"
			}
		}
		s.mu.Lock()
		if !isDryRun {
			s.status.DetectedCount++
			s.seen[s.seenKey(chatID, lastMsgID)] = time.Now().Unix()
			s.persistSeenLocked()
		}
		s.upsertDraftLocked(item)
		s.mu.Unlock()
		s.bot.Log("warn", "🟡 客户「%s」第3阶转人工：仓库与文档均无明确依据或需人工核实，已留空标黄待人工处理（原因：%s）", contactName, item.Reason)
		return item
	}

	// Tier 2 Grounded Document Answer: wrap as CandidateOption #1 for human confirmation!
	item.LookupTier = "doc_grounded"
	docLbl := "📄 第2阶命中文档知识库（尚未毕业 0/5 · 审核点击发送后计入仓库）"
	if strings.TrimSpace(item.DocEvidence) != "" {
		docLbl = fmt.Sprintf("📄 文档库命中（依据：%s · 未毕业 0/5）", truncateRunes(item.DocEvidence, 26))
	}
	docOptID := "doc_" + shortSHA256([]byte(strings.Join(aiRes.Segments, "\n")))[:6]
	item.CandidateOptions = []ReplyCandidateOption{
		{
			OptionID: docOptID,
			Source:   "doc_grounded",
			Label:    docLbl,
			Segments: append([]string(nil), aiRes.Segments...),
		},
	}
	item.SelectedOptionID = docOptID

	// Decide: Auto-Send vs Human Draft Review
	// STRICT GRADUATION IRON LAW:
	// - In "graduated_auto" mode, Tier 2 ungraduated doc answers NEVER auto-send (only Tier 1 graduated sentences auto-send)!
	// - Only legacy compatibility mode "auto" preserves direct LLM auto-sending for backward compatibility.
	imageAutoAllowed := !item.MediaAlert || (cfg.AIReplyAutoVisionReply && item.VisionAnalyzed && item.ImageCategory != "financial_verify")
	shouldAutoSend := !isDryRun && cfg.AIReplyMode == "auto" && !item.RiskAlert && imageAutoAllowed && aiRes.ShouldReply && !aiRes.NeedsHuman && len(aiRes.Segments) > 0
	if shouldAutoSend {
		// Safety caps: per-contact cooldown & hourly max auto-sends
		s.mu.Lock()
		s.recomputeCountersLocked()
		lastSent, hasCD := s.cooldown[chatID]
		overHourCap := len(s.sentTimes) >= cfg.AIReplyMaxPerHour
		inCooldown := hasCD && time.Since(lastSent) < time.Duration(cfg.AIReplyCooldownSec)*time.Second
		s.mu.Unlock()

		if overHourCap {
			shouldAutoSend = false
			item.Reason = fmt.Sprintf("已达每小时自动回复上限（%d 次），自动降级为人工草稿审核", cfg.AIReplyMaxPerHour)
		} else if inCooldown {
			shouldAutoSend = false
			item.Reason = fmt.Sprintf("该客户仍在 %d 秒冷却期内，自动降级为人工草稿审核", cfg.AIReplyCooldownSec)
		}
	}

	if item.RiskAlert {
		item.Reason = fmt.Sprintf("⚠️ 命中高敏熔断词「%s」：已按档案生成安抚草稿，强制人工确认后方可发送", item.RiskKeyword)
	} else if !shouldAutoSend && cfg.AIReplyMode == "draft" {
		if strings.TrimSpace(item.DocEvidence) != "" {
			item.Reason = fmt.Sprintf("🛡️ 人工选发学习模式（0擅自回复）：仓库未命中，已从文档找到参考答案（%s），请点击下方选项自动发送并入库学习", item.DocEvidence)
		} else {
			item.Reason = "🛡️ 人工选发学习模式（0擅自回复）：仓库未命中，已从记忆文档生成参考选项，请点击下方「⚡ 选这条并发送」或微调后发出并学习"
		}
	} else if !shouldAutoSend && cfg.AIReplyMode == "graduated_auto" {
		if strings.TrimSpace(item.DocEvidence) != "" {
			item.Reason = fmt.Sprintf("📄 第2阶：仓库未命中，已从文档找到依据（%s），因尚未满 %d 次毕业门槛，请人工审核点击发送并计 1 次训练", item.DocEvidence, cfg.AIReplyProbAutoMinSamples)
		} else {
			item.Reason = fmt.Sprintf("📄 第2阶：仓库未命中，已从记忆文档生成参考草稿（未达 %d 次毕业条件，绝不擅自自动发），请人工审核发送", cfg.AIReplyProbAutoMinSamples)
		}
	}

	if !shouldAutoSend {
		item.Status = "needs_review"
		s.mu.Lock()
		if !isDryRun {
			s.status.DetectedCount++
			s.seen[s.seenKey(chatID, lastMsgID)] = time.Now().Unix()
			s.persistSeenLocked()
		}
		s.upsertDraftLocked(item)
		s.mu.Unlock()
		if item.RiskAlert {
			s.bot.Log("warn", "🛡️ 客户「%s」触发高敏词「%s」熔断，已生成 %d 段安抚草稿等待人工确认（模型 %s · %dms）",
				contactName, item.RiskKeyword, len(item.Segments), item.UsedModel, item.LatencyMs)
		} else {
			s.bot.Log("ok", "📄 第2阶文档查答：已为客户「%s」生成 %d 段参考草稿（匹配：%s · 模型 %s · %dms），等待人工点击发送（未毕业绝不自动发）",
				contactName, len(item.Segments), item.MatchedProfile, item.UsedModel, item.LatencyMs)
		}
		return item
	}

	// Execute full-auto segmented sending (with realistic human reading+typing pause minus LLM latency)
	item.Status = "sending"
	s.mu.Lock()
	s.status.DetectedCount++
	s.upsertDraftLocked(item)
	s.mu.Unlock()

	if cfg.AIReplyThinkDelayMax > 0 {
		minS := cfg.AIReplyThinkDelayMin
		maxS := cfg.AIReplyThinkDelayMax
		if minS < 0 {
			minS = 0
		}
		if maxS < minS {
			maxS = minS
		}
		targetMs := int64(minS) * 1000
		if maxS > minS {
			targetMs += rand.Int63n(int64(maxS-minS) * 1000)
		}
		remainMs := targetMs - item.LatencyMs
		if remainMs > 250 {
			s.bot.Log("info", "⏳ 客户「%s」拟人阅读打字缓冲 %.1fs 后发送（模型审题 %.1fs）",
				contactName, float64(remainMs)/1000.0, float64(item.LatencyMs)/1000.0)
			if !sleepCtx(runCtx, time.Duration(remainMs)*time.Millisecond) {
				item.Status = "needs_review"
				item.Reason = "拟人缓冲期间监听已停止，已转为人工草稿"
				s.mu.Lock()
				s.upsertDraftLocked(item)
				s.mu.Unlock()
				return item
			}
		}
	}

	if sendErr := s.sendSegmentsToChatLocked(runCtx, browserCtx, chatID, contactName, item.Segments); sendErr != nil {
		item.Status = "error"
		item.ErrorMsg = sendErr.Error()
		s.mu.Lock()
		s.upsertDraftLocked(item)
		s.mu.Unlock()
		s.bot.Log("error", "🤖 自动回复客户「%s」发送失败: %v", contactName, sendErr)
		return item
	}

	item.Status = "sent"
	item.SentAt = time.Now().Format("2006-01-02 15:04:05")
	s.mu.Lock()
	s.seen[s.seenKey(chatID, lastMsgID)] = time.Now().Unix()
	s.persistSeenLocked()
	s.cooldown[chatID] = time.Now()
	s.sentTimes = append(s.sentTimes, time.Now())
	s.status.SentCount++
	s.upsertDraftLocked(item)
	s.mu.Unlock()

	AppendContactNote(s.appDir, chatID, contactName, ContactNoteEntry{
		CustomerMsg:   truncateRunes(latestCustText, 80),
		IntentSummary: item.IntentSummary,
		ReplySummary:  truncateRunes(strings.Join(item.Segments, " / "), 100),
		MatchedTarget: item.MatchedProfile,
	})
	if item.VisionAnalyzed {
		s.bot.Log("ok", "✅🖼️ 已全自动识图并发送图解回复给客户「%s」（识图×%d · 分类 %s · 共 %d 句 · %s · %dms）",
			contactName, item.VisionImageCount, item.ImageCategory, len(item.Segments), item.UsedModel, item.LatencyMs)
	} else {
		s.bot.Log("ok", "✅ 已全自动分段回复客户「%s」（共 %d 句 · 模型 %s · %dms）", contactName, len(item.Segments), item.UsedModel, item.LatencyMs)
	}
	return item
}

func (s *AutoReplyService) recordChatLastMidAsAISent(browserCtx context.Context, chatID string) {
	if chatID == "" {
		return
	}
	c, cancel := context.WithTimeout(browserCtx, 3*time.Second)
	mid, _ := chromedp.Run(c, chromedp.Evaluate[string](fmt.Sprintf(`((cid) => {
		const appVue = document.querySelector('#app') && document.querySelector('#app').__vue__;
		const store = appVue && appVue.$store;
		const ws = store && store.state && store.state.Ws;
		if (!ws) return '';
		const currUid = String((store.state.User && (store.state.User.currUid || (store.state.User.currUser && store.state.User.currUser.id))) || '');
		if (String(ws.chatOn || '') === cid && Array.isArray(ws.MessageList)) {
			for (let i = ws.MessageList.length - 1; i >= 0; i--) {
				const m = ws.MessageList[i];
				if (!m) continue;
				const t = Number(m.type || 0);
				const u = String(m.uid || m.f || '');
				if (t === 1 || (currUid && u && u === currUid)) {
					const id = String(m.mid || m.id || '');
					if (id) return id;
				}
			}
		}
		if (Array.isArray(ws.chatList)) {
			const item = ws.chatList.find(x => String(x.id || x.chatlinkid || '') === cid);
			if (item && item.lastmsgid) return String(item.lastmsgid);
		}
		return '';
	})(%q)`, chatID)))
	cancel()
	if strings.TrimSpace(mid) == "" {
		return
	}
	s.mu.Lock()
	s.aiSentMids[s.seenKey(chatID, mid)] = time.Now().Unix()
	s.knownSelfMid[chatID] = mid
	s.mu.Unlock()
}

func (s *AutoReplyService) sendSegmentsToChatLocked(runCtx, browserCtx context.Context, chatID, contactName string, segments []string) error {
	if s.IsSilentLearnOnly() {
		return errors.New("当前处于「静默扫描学习模式」，已物理锁死绝对禁止发送消息（请先停止静默学习后再发信）")
	}
	if len(segments) == 0 {
		return errors.New("回复内容为空")
	}
	// Layer 5 Physical Outbound Firewall: strictly forbid raw JSON / internal AI protocol fields
	// from EVER being typed or sent into the IM window (protects both auto-send and draft confirm-send).
	if err := validateOutboundChatSegments(segments); err != nil {
		if s.bot != nil {
			s.bot.Log("error", "🛑 安全防火墙拦截（客户「%s」）：%v", contactName, err)
		}
		return err
	}
	// Ensure target chat is active right before sending so we NEVER send to the wrong person!
	if chatID != "" || contactName != "" {
		if _, err := openChatByIDInBrowser(runCtx, browserCtx, chatID, contactName); err != nil {
			return fmt.Errorf("切回目标会话失败（已取消发送防发错人）: %w", err)
		}
	}
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	for i, seg := range segments {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		if err := s.bot.sendSingleMessage(runCtx, browserCtx, seg); err != nil {
			return fmt.Errorf("发送第 %d 句失败: %w", i+1, err)
		}
		if i+1 < len(segments) {
			// Natural human-like pause between segmented sentences (1.5 ~ 3.5s)
			pauseMs := 1500 + rng.Intn(2000)
			if !sleepCtx(runCtx, time.Duration(pauseMs)*time.Millisecond) {
				return context.Canceled
			}
		}
	}
	// Allow brief WebSocket send echo to land in Vuex chatList/MessageList before recording mid or refreshing.
	_ = sleepCtx(runCtx, 550*time.Millisecond)
	s.recordChatLastMidAsAISent(browserCtx, chatID)
	s.bot.Viewport.PushSnapshotFrame(browserCtx)
	return nil
}

// TestActiveChatDraft scrapes the currently open conversation in the left browser and generates
// a preview draft using V3 memory + Gemini/LLM WITHOUT ever auto-sending.
func (s *AutoReplyService) TestActiveChatDraft(ctx context.Context, cfg Config) (ReplyDraftItem, error) {
	cfg.Normalize()
	if strings.TrimSpace(cfg.AIReplyPrimaryKey) == "" && (!cfg.AIReplyFallbackEnabled || strings.TrimSpace(cfg.AIReplyFallbackKey) == "") {
		return ReplyDraftItem{}, errors.New("请先在「④ AI 大模型引擎」填写 API Key")
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()

	browserCtx, err := s.ensureLoggedInBrowser(ctx, cfg)
	if err != nil {
		return ReplyDraftItem{}, err
	}
	scraped, err := scrapeActiveChatMessages(browserCtx, cfg.AIReplyHistoryCount)
	if err != nil {
		return ReplyDraftItem{}, fmt.Errorf("读取当前会话失败: %w", err)
	}
	if strings.TrimSpace(scraped.ContactName) == "" && len(scraped.Messages) == 0 {
		return ReplyDraftItem{}, errors.New("左侧浏览器尚未点开任何聊天窗口，请先在左屏点击一个好友会话后再试跑")
	}
	chat := UnreadChatItem{
		ID:           scraped.ChatID,
		Name:         scraped.ContactName,
		ChatMode:     1,
		NotReadCount: 0,
	}
	if len(scraped.Messages) > 0 {
		chat.LastMsgID = scraped.Messages[len(scraped.Messages)-1].Mid
	}
	item := s.processMatchedChatLocked(ctx, browserCtx, cfg, chat, "当前会话试跑", true, "")
	s.broadcastUpdate()
	if item.Status == "error" {
		return item, errors.New(item.ErrorMsg)
	}
	return item, nil
}

// FetchUnreadDraft manually opens a preserved "unread_pending" chat, scrapes its context, and drafts a reply.
func (s *AutoReplyService) FetchUnreadDraft(ctx context.Context, cfg Config, draftID string) (ReplyDraftItem, error) {
	cfg.Normalize()
	s.mu.Lock()
	var target *ReplyDraftItem
	for i := range s.drafts {
		if s.drafts[i].ID == draftID {
			cp := s.drafts[i]
			target = &cp
			break
		}
	}
	s.mu.Unlock()
	if target == nil {
		return ReplyDraftItem{}, errors.New("未找到该待处理记录")
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()
	browserCtx, err := s.ensureLoggedInBrowser(ctx, cfg)
	if err != nil {
		return ReplyDraftItem{}, err
	}
	chat := UnreadChatItem{
		ID:           target.ChatID,
		Name:         target.ContactName,
		ChatMode:     1,
		NotReadCount: target.UnreadCount,
		LastMsgID:    target.LastMsgID,
	}
	// Force draft mode during manual fetch so user always reviews before sending
	draftCfg := cfg
	draftCfg.AIReplyMode = "draft"
	item := s.processMatchedChatLocked(ctx, browserCtx, draftCfg, chat, target.MatchedKeyword, false, target.ID)
	s.broadcastUpdate()
	if item.ID == "" {
		return ReplyDraftItem{}, errors.New("未能生成草稿，请查看运行日志")
	}
	return item, nil
}

// FocusDraftChat switches the left Chrome browser directly to that customer's conversation.
func (s *AutoReplyService) FocusDraftChat(ctx context.Context, cfg Config, draftID string) (string, error) {
	s.mu.Lock()
	var chatID, contactName string
	for _, d := range s.drafts {
		if d.ID == draftID {
			chatID = d.ChatID
			contactName = d.ContactName
			break
		}
	}
	s.mu.Unlock()
	if chatID == "" && contactName == "" {
		return "", errors.New("未找到该客户记录")
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()
	browserCtx, err := s.ensureLoggedInBrowser(ctx, cfg)
	if err != nil {
		return "", err
	}
	s.bot.Viewport.SetIdleMode(false)
	opened, err := openChatByIDInBrowser(ctx, browserCtx, chatID, contactName)
	if err != nil {
		return "", err
	}
	s.bot.Viewport.PushSnapshotFrame(browserCtx)
	return opened, nil
}

// ConfirmSendDraft preserves backward compatibility by delegating to ConfirmSendDraftWithOption.
func (s *AutoReplyService) ConfirmSendDraft(ctx context.Context, cfg Config, draftID, editedText string) (ReplyDraftItem, error) {
	return s.ConfirmSendDraftWithOption(ctx, cfg, draftID, editedText, "")
}

// ConfirmSendDraftWithOption sends the human-selected option (or edited/handwritten reply) to that exact customer,
// then records the human's choice in PlaybookBanditStore to update frequencies, empirical probabilities, and graduation progress.
func (s *AutoReplyService) ConfirmSendDraftWithOption(ctx context.Context, cfg Config, draftID, editedText, selectedOptionID string) (ReplyDraftItem, error) {
	cfg.Normalize()
	s.mu.Lock()
	idx := -1
	for i := range s.drafts {
		if s.drafts[i].ID == draftID {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		return ReplyDraftItem{}, errors.New("未找到该草稿记录")
	}
	item := s.drafts[idx]
	s.mu.Unlock()

	origStatus := item.Status
	origSegsText := strings.TrimSpace(strings.Join(item.Segments, "\n"))

	segs := item.Segments
	chosenOptID := strings.TrimSpace(selectedOptionID)
	chosenOptSource := "card_picked"
	if chosenOptID != "" {
		for _, opt := range item.CandidateOptions {
			if opt.OptionID == chosenOptID && len(opt.Segments) > 0 {
				segs = append([]string(nil), opt.Segments...)
				if opt.Source == "doc_grounded" {
					chosenOptSource = "doc_promoted"
				} else if opt.Source == "ai_contextual" {
					chosenOptSource = "card_picked"
				}
				break
			}
		}
	}
	if strings.TrimSpace(editedText) != "" {
		rawLines := strings.Split(strings.ReplaceAll(editedText, "\r\n", "\n"), "\n")
		segs = cleanReplySegments(rawLines, cfg.AIReplySplitSegments)
		if origStatus == "needs_human" {
			chosenOptSource = "manual_new"
		} else {
			chosenOptSource = "card_edited"
		}
	}
	if len(segs) == 0 {
		return item, errors.New("发送内容不能为空")
	}
	finalSegsText := strings.TrimSpace(strings.Join(segs, "\n"))

	s.opMu.Lock()
	defer s.opMu.Unlock()
	browserCtx, err := s.ensureLoggedInBrowser(ctx, cfg)
	if err != nil {
		return item, err
	}

	item.Segments = segs
	if chosenOptID != "" {
		item.SelectedOptionID = chosenOptID
	}
	item.Status = "sending"
	item.ErrorMsg = ""
	s.mu.Lock()
	s.upsertDraftLocked(item)
	s.mu.Unlock()
	s.broadcastUpdate()

	s.bot.Viewport.SetIdleMode(false)
	if err := s.sendSegmentsToChatLocked(ctx, browserCtx, item.ChatID, item.ContactName, segs); err != nil {
		item.Status = "error"
		item.ErrorMsg = err.Error()
		s.mu.Lock()
		s.upsertDraftLocked(item)
		s.mu.Unlock()
		s.broadcastUpdate()
		return item, err
	}

	item.Status = "sent"
	item.SentAt = time.Now().Format("2006-01-02 15:04:05")
	s.mu.Lock()
	if item.ChatID != "" && item.LastMsgID != "" && !item.IsFollowUp {
		s.seen[s.seenKey(item.ChatID, item.LastMsgID)] = time.Now().Unix()
		s.persistSeenLocked()
	}
	s.cooldown[item.ChatID] = time.Now()
	s.sentTimes = append(s.sentTimes, time.Now())
	s.status.SentCount++
	s.upsertDraftLocked(item)
	if item.IsFollowUp {
		s.pruneFollowUpCandidateLocked(item.ChatID)
	}
	s.mu.Unlock()

	if item.IsFollowUp && s.FollowUp != nil {
		s.FollowUp.RecordFollowUpSent(item.ChatID, item.ContactName, followUpNow())
	}

	AppendContactNote(s.appDir, item.ChatID, item.ContactName, ContactNoteEntry{
		CustomerMsg:   truncateRunes(item.LatestCustomerText, 80),
		IntentSummary: item.IntentSummary,
		ReplySummary:  truncateRunes(strings.Join(segs, " / "), 100),
		MatchedTarget: item.MatchedProfile,
	})

	// Record human option choice into PlaybookBanditStore to update empirical frequencies & graduation progress!
	if !item.IsFollowUp && s.Playbook != nil && strings.TrimSpace(item.LatestCustomerText) != "" {
		if sc, opt, recorded := s.Playbook.RecordCardSelection(item.MatchedSceneID, chosenOptID, item.LatestCustomerText, item.IntentSummary, segs, chosenOptSource); recorded {
			minS := effectiveSceneMinSamples(sc, cfg)
			item.MatchedSceneID = sc.ID
			item.MatchedSceneTitle = sc.Title
			item.SceneTotalSelections = sc.TotalSelections
			item.SceneMinSamples = minS
			item.SelectedOptionID = opt.ID
			s.mu.Lock()
			s.upsertDraftLocked(item)
			s.mu.Unlock()
			pct := int(opt.Probability*100 + 0.5)
			if sc.TotalSelections >= minS {
				s.bot.Log("ok", "🎓 人工选择已计入场景「%s」：累计 %d/%d 次（✅ 已毕业！该句当前占比 %d%%，后续命中可按概率自动发送）", sc.Title, sc.TotalSelections, minS, pct)
			} else {
				s.bot.Log("info", "📊 人工选择已计入场景「%s」：累计 %d/%d 次（该句占比 %d%%，再选 %d 次解锁概率自发）", sc.Title, sc.TotalSelections, minS, pct, minS-sc.TotalSelections)
			}
		}
	}

	// Channel A: Capture human-handwritten (needs_human), human-edited drafts, or alternate option clicks for hourly learning!
	if cfg.AIReplyLearnEnabled && s.Learning != nil {
		if origStatus == "needs_human" {
			s.Learning.RecordManualSample(ManualReplySample{
				ChatID:         item.ChatID,
				ContactName:    item.ContactName,
				MatchedKeyword: item.MatchedKeyword,
				Source:         "manual_card",
				CustomerText:   item.LatestCustomerText,
				HumanReplyText: finalSegsText,
			})
		} else if strings.TrimSpace(editedText) != "" && finalSegsText != origSegsText {
			s.Learning.RecordManualSample(ManualReplySample{
				ChatID:         item.ChatID,
				ContactName:    item.ContactName,
				MatchedKeyword: item.MatchedKeyword,
				Source:         "draft_edited",
				CustomerText:   item.LatestCustomerText,
				AIOriginalText: origSegsText,
				HumanReplyText: finalSegsText,
			})
		} else if chosenOptID != "" && finalSegsText != origSegsText {
			s.Learning.RecordManualSample(ManualReplySample{
				ChatID:         item.ChatID,
				ContactName:    item.ContactName,
				MatchedKeyword: item.MatchedKeyword,
				Source:         "option_picked",
				CustomerText:   item.LatestCustomerText,
				AIOriginalText: origSegsText,
				HumanReplyText: finalSegsText,
			})
		}
	}

	if item.IsFollowUp {
		s.bot.Log("ok", "✅ 主动回访确认：已分段发送 %d 句轻关怀给「%s」（静默 %.1f 天，台账已自动登记冷却）", len(segs), item.ContactName, item.FollowUpSilentDays)
	} else {
		s.bot.Log("ok", "✅ 人工审核确认：已分段发送 %d 句回复给「%s」", len(segs), item.ContactName)
	}
	if cfg.AIReplyExitChatAfterReply && s.IsRunning() {
		s.exitActiveChatWindowLocked(ctx, browserCtx, cfg)
	}
	s.broadcastUpdate()
	return item, nil
}

// RegenerateDraft re-invokes AI for an existing draft (optionally with a human refinement hint).
func (s *AutoReplyService) RegenerateDraft(ctx context.Context, cfg Config, draftID, hint string) (ReplyDraftItem, error) {
	cfg.Normalize()
	s.mu.Lock()
	var item ReplyDraftItem
	found := false
	for _, d := range s.drafts {
		if d.ID == draftID {
			item = d
			found = true
			break
		}
	}
	s.mu.Unlock()
	if !found {
		return ReplyDraftItem{}, errors.New("未找到该草稿记录")
	}

	memText, _ := LoadCombinedMemoryArchiveAll(s.appDir, cfg.AIReplyQuickQAs, cfg.AIReplyDailyBriefings)
	contactNotes := GetContactNotes(s.appDir, item.ChatID)
	burst, latestCustText, _ := extractLatestCustomerBurst(item.ContextMessages)
	_, _, burstImgURLs := classifyMediaBurst(burst)
	burstImgMids := extractBurstImageMids(burst)
	burstImgFallbacks := extractBurstImageFallbacks(burst)
	maxImgs := 4
	if !item.IsFollowUp && len(burstImgURLs) == 0 && len(burstImgMids) == 0 && visualFollowUpCueRe.MatchString(latestCustText) {
		if fuURLs, fuFallbacks, fuMids, ok := extractRecentVisualFollowUp(item.ContextMessages, burst); ok {
			burstImgURLs = fuURLs
			burstImgFallbacks = fuFallbacks
			burstImgMids = fuMids
			maxImgs = 2
		}
	}
	var visionImages []AIImageAttachment
	if !item.IsFollowUp && (len(burstImgURLs) > 0 || len(burstImgMids) > 0) {
		var browserCtx context.Context
		if s.bot != nil {
			s.opMu.Lock()
			bctx, berr := s.ensureLoggedInBrowser(ctx, cfg)
			if berr == nil {
				browserCtx = bctx
			}
			visionImages = captureChatImagesWithFallbacks(browserCtx, burstImgURLs, burstImgFallbacks, burstImgMids, cfg.URL, maxImgs)
			s.opMu.Unlock()
		} else {
			visionImages = captureChatImagesWithFallbacks(nil, burstImgURLs, burstImgFallbacks, burstImgMids, cfg.URL, maxImgs)
		}
	}
	aiRes, err := GenerateAIReply(ctx, cfg, AIReplyRequest{
		ContactName:        item.ContactName,
		MatchedKeyword:     item.MatchedKeyword,
		Messages:           item.ContextMessages,
		Images:             visionImages,
		ContactNotes:       contactNotes,
		MemoryArchive:      memText,
		QuickQAs:           cfg.AIReplyQuickQAs,
		DailyBriefings:     cfg.AIReplyDailyBriefings,
		HardRedlines:       cfg.AIReplyHardRedlines,
		ExtraPrompt:        cfg.AIReplyExtraPrompt,
		RegenerateHint:     strings.TrimSpace(hint),
		SplitSegments:      cfg.AIReplySplitSegments,
		IsFollowUp:         item.IsFollowUp,
		FollowUpSilentDays: item.FollowUpSilentDays,
		FollowUpHook:       cfg.AIReplyFollowUpHook,
	})
	if err != nil {
		return item, err
	}
	item.VisionAnalyzed = aiRes.VisionUsed
	item.ImageCategory = aiRes.ImageCategory
	item.VisionSummary = aiRes.VisionSummary
	if aiRes.VisionUsed {
		item.VisionImageCount = len(visionImages)
	} else {
		item.VisionImageCount = 0
	}
	item.MatchedProfile = aiRes.MatchedProfile
	item.MatchedSections = append([]string(nil), aiRes.MatchedSections...)
	item.IntentSummary = aiRes.IntentSummary
	item.Segments = aiRes.Segments
	item.Reason = aiRes.Reason
	item.UsedChannel = aiRes.UsedChannel
	item.UsedModel = aiRes.UsedModel
	item.LatencyMs = aiRes.LatencyMs
	item.FallbackNote = aiRes.FallbackNote
	item.ErrorMsg = ""
	if aiRes.NeedsHuman || !aiRes.ShouldReply || len(aiRes.Segments) == 0 {
		item.Status = "needs_human"
		item.Segments = []string{}
	} else if item.Status == "error" || item.Status == "needs_human" || item.Status == "unread_pending" {
		item.Status = "needs_review"
	}

	s.mu.Lock()
	s.upsertDraftLocked(item)
	s.mu.Unlock()
	if len(item.MatchedSections) > 0 {
		s.bot.Log("info", "🎯 客户「%s」重生成命中档案情景：%s", item.ContactName, strings.Join(item.MatchedSections, " ｜ "))
	}
	if aiRes.GuardRewritten {
		s.bot.Log("info", "🛡️ 客户「%s」重生成触发反画饼质检，已自动纠偏重写为落地干货", item.ContactName)
	}
	s.bot.Log("ok", "🔄 已重新为「%s」生成 %d 段话术草稿（模型 %s · %dms）", item.ContactName, len(item.Segments), item.UsedModel, item.LatencyMs)
	s.broadcastUpdate()
	return item, nil
}

// DismissDraft marks a draft ignored so it leaves the pending review queue and won't re-trigger.
func (s *AutoReplyService) DismissDraft(draftID string) error {
	s.mu.Lock()
	found := false
	for i := range s.drafts {
		if s.drafts[i].ID == draftID {
			s.drafts[i].Status = "dismissed"
			s.drafts[i].UpdatedAt = time.Now().Format("2006-01-02 15:04:05")
			if s.drafts[i].ChatID != "" && s.drafts[i].LastMsgID != "" {
				s.seen[s.seenKey(s.drafts[i].ChatID, s.drafts[i].LastMsgID)] = time.Now().Unix()
				s.persistSeenLocked()
			}
			found = true
			break
		}
	}
	if found {
		s.recomputeCountersLocked()
		s.persistDraftsLocked()
	}
	s.mu.Unlock()
	if !found {
		return errors.New("未找到该草稿记录")
	}
	s.broadcastUpdate()
	return nil
}

// ClearCompletedDrafts removes sent/dismissed history cards from the queue.
func (s *AutoReplyService) ClearCompletedDrafts() {
	s.mu.Lock()
	kept := make([]ReplyDraftItem, 0, len(s.drafts))
	for _, d := range s.drafts {
		if isActiveDraftStatus(d.Status) {
			kept = append(kept, d)
		}
	}
	s.drafts = kept
	s.recomputeCountersLocked()
	s.persistDraftsLocked()
	s.mu.Unlock()
	s.broadcastUpdate()
}

func (s *AutoReplyService) activeDraftChatIDMapLocked() map[string]bool {
	out := make(map[string]bool)
	for _, d := range s.drafts {
		if d.ChatID != "" && isActiveDraftStatus(d.Status) {
			out[d.ChatID] = true
		}
	}
	return out
}

func (s *AutoReplyService) pruneFollowUpCandidateLocked(chatID string) {
	if chatID == "" || len(s.followUpCandidates) == 0 {
		return
	}
	kept := make([]FollowUpCandidate, 0, len(s.followUpCandidates))
	for _, c := range s.followUpCandidates {
		if c.ChatID != chatID {
			kept = append(kept, c)
		}
	}
	s.followUpCandidates = kept
}

func pickNextFollowUpSpacing(cfg Config) time.Duration {
	minM := cfg.AIReplyFollowUpIntervalMin
	maxM := cfg.AIReplyFollowUpIntervalMax
	if minM < 1 {
		minM = 3
	}
	if maxM < minM {
		maxM = minM
	}
	if maxM == minM {
		return time.Duration(minM) * time.Minute
	}
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	secRange := (maxM - minM) * 60
	return time.Duration(minM)*time.Minute + time.Duration(rng.Intn(secRange+1))*time.Second
}

// ScanFollowUpCandidates scans Tio-IM chatList for silent contacts eligible for proactive follow-up.
func (s *AutoReplyService) ScanFollowUpCandidates(ctx context.Context, cfg Config) (FollowUpSnapshot, error) {
	cfg.Normalize()
	if len(effectiveFollowUpKeywords(cfg)) == 0 {
		return s.Snapshot().FollowUp, errors.New("请先填写「监控关键词」或「主动回访专属关键词」再扫描静默客户")
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	browserCtx, err := s.ensureBrowserForScanLocked(ctx, cfg, true)
	if err != nil {
		return s.Snapshot().FollowUp, err
	}
	scanRes, err := scanChatListFromBrowser(browserCtx)
	if err != nil {
		return s.Snapshot().FollowUp, fmt.Errorf("扫描会话列表失败: %w", err)
	}

	nowCN := followUpNow()
	memText, _ := LoadCombinedMemoryArchiveAll(s.appDir, cfg.AIReplyQuickQAs, cfg.AIReplyDailyBriefings)

	s.mu.Lock()
	activeMap := s.activeDraftChatIDMapLocked()
	s.mu.Unlock()

	cands := BuildFollowUpCandidates(scanRes, cfg, s.FollowUp, memText, activeMap, nowCN)

	s.mu.Lock()
	s.followUpCandidates = cands
	s.lastFollowUpScanAt = nowCN.Format("15:04:05")
	s.mu.Unlock()

	s.bot.Log("ok", "🔔 静默客户扫描完成：在 %d 个会话中筛选出 %d 位建议主动回访对象（静默≥%d天 · 冷却%d天 · 连追上限%d次）",
		scanRes.Total, len(cands), cfg.AIReplyFollowUpSilenceDays, cfg.AIReplyFollowUpCooldownDays, cfg.AIReplyFollowUpMaxConsecutive)
	s.broadcastUpdate()
	return s.Snapshot().FollowUp, nil
}

// GenerateFollowUpDrafts opens each selected silent customer's chat, reads recent history + V3 memory,
// and generates personalized proactive follow-up drafts (NEVER auto-sends).
func (s *AutoReplyService) GenerateFollowUpDrafts(ctx context.Context, cfg Config, chatIDs []string, hookOverride string) ([]ReplyDraftItem, AutoReplySnapshot, error) {
	cfg.Normalize()
	if strings.TrimSpace(cfg.AIReplyPrimaryKey) == "" && (!cfg.AIReplyFallbackEnabled || strings.TrimSpace(cfg.AIReplyFallbackKey) == "") {
		return nil, s.Snapshot(), errors.New("请先在「④ AI 大模型引擎」填写 API Key")
	}
	if len(chatIDs) == 0 {
		return nil, s.Snapshot(), errors.New("请先勾选至少 1 位待回访静默客户")
	}
	if len(chatIDs) > maxFollowUpBatchDrafts {
		chatIDs = chatIDs[:maxFollowUpBatchDrafts]
	}

	effCfg := cfg
	if strings.TrimSpace(hookOverride) != "" {
		effCfg.AIReplyFollowUpHook = strings.TrimSpace(hookOverride)
	}

	s.mu.Lock()
	candByID := make(map[string]FollowUpCandidate, len(s.followUpCandidates))
	for _, c := range s.followUpCandidates {
		candByID[c.ChatID] = c
	}
	s.mu.Unlock()

	targets := make([]FollowUpCandidate, 0, len(chatIDs))
	seenReq := make(map[string]bool, len(chatIDs))
	for _, cid := range chatIDs {
		cid = strings.TrimSpace(cid)
		if cid == "" || seenReq[cid] {
			continue
		}
		seenReq[cid] = true
		if c, ok := candByID[cid]; ok {
			targets = append(targets, c)
		} else {
			targets = append(targets, FollowUpCandidate{
				ChatID:         cid,
				ContactName:    cid,
				MatchedKeyword: "主动回访",
				SilentDays:     float64(effCfg.AIReplyFollowUpSilenceDays),
			})
		}
	}
	if len(targets) == 0 {
		return nil, s.Snapshot(), errors.New("未找到有效的待回访客户")
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	browserCtx, err := s.ensureBrowserForScanLocked(ctx, effCfg, true)
	if err != nil {
		return nil, s.Snapshot(), err
	}

	s.bot.Viewport.SetIdleMode(false)
	s.bot.Log("info", "🔔 开始为勾选的 %d 位静默客户批量生成千人千面回访草稿...", len(targets))
	results := make([]ReplyDraftItem, 0, len(targets))
	for _, cand := range targets {
		if ctx.Err() != nil {
			break
		}
		item := s.processFollowUpCandidateLocked(ctx, browserCtx, effCfg, cand, false)
		if item.ID != "" {
			results = append(results, item)
		}
	}
	if effCfg.AIReplyExitChatAfterReply && ctx.Err() == nil {
		s.exitActiveChatWindowLocked(ctx, browserCtx, effCfg)
	}
	s.broadcastUpdate()
	return results, s.Snapshot(), nil
}

// SetFollowUpDND toggles permanent do-not-disturb status for a contact.
func (s *AutoReplyService) SetFollowUpDND(chatID, contactName string, dnd bool) FollowUpSnapshot {
	if s.FollowUp != nil {
		s.FollowUp.SetDoNotDisturb(chatID, contactName, dnd)
	}
	if dnd {
		s.mu.Lock()
		s.pruneFollowUpCandidateLocked(chatID)
		s.mu.Unlock()
		s.bot.Log("info", "🔕 已将「%s」加入永久免回访名单", contactName)
	} else {
		s.bot.Log("info", "🔔 已取消「%s」的免回访限制", contactName)
	}
	s.broadcastUpdate()
	return s.Snapshot().FollowUp
}

// ResetFollowUpContact clears unanswered count, cooldown, and DND for a contact (or "*" for all).
func (s *AutoReplyService) ResetFollowUpContact(chatID string) FollowUpSnapshot {
	if s.FollowUp != nil {
		n := s.FollowUp.ResetContact(chatID)
		if n > 0 {
			if chatID == "*" {
				s.bot.Log("info", "🔔 已重置全部 %d 条主动回访台账记录", n)
			} else {
				s.bot.Log("info", "🔔 已重置客户 %s 的主动回访冷却与连追计数", chatID)
			}
		}
	}
	s.broadcastUpdate()
	return s.Snapshot().FollowUp
}

// maybeRunScheduledFollowUpLocked advances at most ONE top-priority silent customer during idle watcher cycles.
// Caller MUST hold s.opMu and MUST ensure red-dot readyList is empty!
func (s *AutoReplyService) maybeRunScheduledFollowUpLocked(runCtx, browserCtx context.Context, cfg Config, scanRes chatListScanResult) {
	if !cfg.AIReplyFollowUpAutoEnabled || s.FollowUp == nil || runCtx.Err() != nil {
		return
	}
	if strings.TrimSpace(cfg.AIReplyPrimaryKey) == "" && (!cfg.AIReplyFallbackEnabled || strings.TrimSpace(cfg.AIReplyFallbackKey) == "") {
		return
	}
	nowCN := followUpNow()
	if !isWithinActiveWindow(cfg.AIReplyFollowUpWindow, nowCN) {
		return
	}
	if s.FollowUp.DailySentCount(nowCN) >= cfg.AIReplyFollowUpDailyCap {
		return
	}
	s.mu.Lock()
	nextAllowed := s.nextAutoFollowUpAt
	activeMap := s.activeDraftChatIDMapLocked()
	s.mu.Unlock()
	if !nextAllowed.IsZero() && nowCN.Before(nextAllowed) {
		return
	}

	memText, _ := LoadCombinedMemoryArchiveAll(s.appDir, cfg.AIReplyQuickQAs, cfg.AIReplyDailyBriefings)
	cands := BuildFollowUpCandidates(scanRes, cfg, s.FollowUp, memText, activeMap, nowCN)
	s.mu.Lock()
	s.followUpCandidates = cands
	s.lastFollowUpScanAt = nowCN.Format("15:04:05")
	s.mu.Unlock()
	if len(cands) == 0 {
		return
	}

	top := cands[0]
	s.bot.Viewport.SetIdleMode(false)
	s.bot.Log("info", "🔔 红点空闲 · 定时主动回访触发：正在为静默 %.1f 天的「%s」起草并温和发送轻关怀（今日 %d/%d）...",
		top.SilentDays, top.ContactName, s.FollowUp.DailySentCount(nowCN)+1, cfg.AIReplyFollowUpDailyCap)
	s.processFollowUpCandidateLocked(runCtx, browserCtx, cfg, top, true)

	// Schedule randomized 3~8 min human spacing before next proactive follow-up
	spacing := pickNextFollowUpSpacing(cfg)
	s.mu.Lock()
	s.nextAutoFollowUpAt = followUpNow().Add(spacing)
	s.mu.Unlock()

	if cfg.AIReplyExitChatAfterReply && runCtx.Err() == nil {
		s.exitActiveChatWindowLocked(runCtx, browserCtx, cfg)
	}
}

// processFollowUpCandidateLocked opens one silent customer's chat, generates a personalized follow-up,
// and either saves a 🔔 review draft (autoSend=false) or sends it directly with safety guards (autoSend=true).
// Caller MUST hold s.opMu.
func (s *AutoReplyService) processFollowUpCandidateLocked(
	runCtx, browserCtx context.Context,
	cfg Config,
	cand FollowUpCandidate,
	autoSend bool,
) ReplyDraftItem {
	openedName, skippedReason, err := openChatByIDInBrowserWithGuard(runCtx, browserCtx, cand.ChatID, cand.ContactName, chatOpenGuard{
		ForbidUnread:          true,
		AllowMutedGroupUnread: false,
		RequireExactID:        true,
	})
	if skippedReason != "" {
		s.recordSilentUnreadSkip(cand.ContactName, "主动回访前检测到新红点已让路："+formatSilentSkipReasonCN(skippedReason), true)
		return ReplyDraftItem{}
	}
	if err != nil {
		s.bot.Log("warn", "🔔 打开静默客户「%s」会话失败: %v", cand.ContactName, err)
		return ReplyDraftItem{}
	}
	contactName := strings.TrimSpace(cand.ContactName)
	if contactName == "" {
		contactName = openedName
	}

	scraped, err := scrapeActiveChatMessages(browserCtx, cfg.AIReplyHistoryCount)
	if err != nil {
		s.bot.Log("warn", "🔔 读取静默客户「%s」近期记录失败: %v", contactName, err)
		return ReplyDraftItem{}
	}
	if contactName == "" {
		contactName = scraped.ContactName
	}
	chatID := cand.ChatID
	if chatID == "" {
		chatID = scraped.ChatID
	}

	var lastSnippet string
	for i := len(scraped.Messages) - 1; i >= 0; i-- {
		if scraped.Messages[i].Role != "system" && strings.TrimSpace(scraped.Messages[i].Text) != "" {
			prefix := "客户"
			if scraped.Messages[i].Role == "self" {
				prefix = "我方"
			}
			lastSnippet = prefix + "：" + truncateRunes(strings.TrimSpace(scraped.Messages[i].Text), 60)
			break
		}
	}
	if lastSnippet == "" && strings.TrimSpace(cand.LastMsgSnippet) != "" {
		lastSnippet = cand.LastMsgSnippet
	}

	now := time.Now()
	draftID := fmt.Sprintf("fu_%d_%s", now.UnixMilli(), shortSHA256([]byte(chatID+":"+strconv.FormatInt(now.UnixNano(), 10)))[:8])
	item := ReplyDraftItem{
		ID:                 draftID,
		ChatID:             chatID,
		ContactName:        contactName,
		MatchedKeyword:     cand.MatchedKeyword,
		Status:             "needs_review",
		LatestCustomerText: lastSnippet,
		ContextMessages:    scraped.Messages,
		IsFollowUp:         true,
		FollowUpSilentDays: cand.SilentDays,
	}

	// Sensitive keyword check across last 4 customer messages: NEVER auto-send if recent chat had sensitive topic!
	sensitiveKWs := ParseKeywordList(cfg.AIReplySensitiveKeywords)
	var recentCustTexts []string
	for i := len(scraped.Messages) - 1; i >= 0 && len(recentCustTexts) < 4; i-- {
		if scraped.Messages[i].Role == "customer" && strings.TrimSpace(scraped.Messages[i].Text) != "" {
			recentCustTexts = append(recentCustTexts, scraped.Messages[i].Text)
		}
	}
	if riskKw, hitRisk := MatchAnyKeyword(strings.Join(recentCustTexts, "\n"), sensitiveKWs); hitRisk {
		item.RiskAlert = true
		item.RiskKeyword = riskKw
	}

	memText, _ := LoadCombinedMemoryArchiveAll(s.appDir, cfg.AIReplyQuickQAs, cfg.AIReplyDailyBriefings)
	contactNotes := GetContactNotes(s.appDir, chatID)
	aiRes, aiErr := GenerateAIReply(runCtx, cfg, AIReplyRequest{
		ContactName:        contactName,
		MatchedKeyword:     cand.MatchedKeyword,
		Messages:           scraped.Messages,
		ContactNotes:       contactNotes,
		MemoryArchive:      memText,
		QuickQAs:           cfg.AIReplyQuickQAs,
		DailyBriefings:     cfg.AIReplyDailyBriefings,
		HardRedlines:       cfg.AIReplyHardRedlines,
		ExtraPrompt:        cfg.AIReplyExtraPrompt,
		SplitSegments:      cfg.AIReplySplitSegments,
		IsFollowUp:         true,
		FollowUpSilentDays: cand.SilentDays,
		FollowUpHook:       cfg.AIReplyFollowUpHook,
	})
	if aiErr != nil {
		item.Status = "error"
		item.ErrorMsg = aiErr.Error()
		item.Reason = "主动回访话术生成失败，可点击「重新生成」重试"
		s.mu.Lock()
		s.upsertDraftLocked(item)
		s.mu.Unlock()
		s.bot.Log("error", "🔔 为静默客户「%s」生成回访话术失败: %v", contactName, aiErr)
		return item
	}

	item.MatchedProfile = aiRes.MatchedProfile
	item.MatchedSections = append([]string(nil), aiRes.MatchedSections...)
	item.IntentSummary = aiRes.IntentSummary
	item.Segments = aiRes.Segments
	item.Reason = aiRes.Reason
	item.UsedChannel = aiRes.UsedChannel
	item.UsedModel = aiRes.UsedModel
	item.LatencyMs = aiRes.LatencyMs
	item.FallbackNote = aiRes.FallbackNote

	if aiRes.GuardRewritten {
		s.bot.Log("info", "🛡️ 主动回访「%s」触发质量哨兵（去套话/字数/辈分/红线），已自动纠偏重写", contactName)
	}

	if aiRes.NeedsHuman || !aiRes.ShouldReply || len(aiRes.Segments) == 0 {
		item.Status = "needs_human"
		item.Segments = []string{}
		if strings.TrimSpace(item.Reason) == "" {
			item.Reason = "AI 识别该客户近期存在敏感/拒绝信号，已主动跳过防打扰"
		}
		s.mu.Lock()
		s.upsertDraftLocked(item)
		s.pruneFollowUpCandidateLocked(chatID)
		s.mu.Unlock()
		s.bot.Log("warn", "🟡 主动回访「%s」已自动跳过防打扰（原因：%s）", contactName, item.Reason)
		return item
	}

	if item.RiskAlert {
		item.Reason = fmt.Sprintf("⚠️ 该客户近期聊过敏感词「%s」，已强制降级为草稿审核，绝不自动发出", item.RiskKeyword)
		autoSend = false
	}

	if !autoSend {
		item.Status = "needs_review"
		s.mu.Lock()
		s.upsertDraftLocked(item)
		s.pruneFollowUpCandidateLocked(chatID)
		s.mu.Unlock()
		s.bot.Log("ok", "🔔 已为静默 %.1f 天的「%s」生成主动回访草稿（%d 句 · %s · %dms），待审核确认",
			cand.SilentDays, contactName, len(item.Segments), item.UsedModel, item.LatencyMs)
		return item
	}

	// Scheduled auto-send execution
	item.Status = "sending"
	s.mu.Lock()
	s.upsertDraftLocked(item)
	s.mu.Unlock()

	if sendErr := s.sendSegmentsToChatLocked(runCtx, browserCtx, chatID, contactName, item.Segments); sendErr != nil {
		item.Status = "error"
		item.ErrorMsg = sendErr.Error()
		s.mu.Lock()
		s.upsertDraftLocked(item)
		s.mu.Unlock()
		s.bot.Log("error", "🔔 定时主动回访「%s」发送失败: %v", contactName, sendErr)
		return item
	}

	item.Status = "sent"
	item.SentAt = time.Now().Format("2006-01-02 15:04:05")
	s.mu.Lock()
	s.cooldown[chatID] = time.Now()
	s.sentTimes = append(s.sentTimes, time.Now())
	s.status.SentCount++
	s.upsertDraftLocked(item)
	s.pruneFollowUpCandidateLocked(chatID)
	s.mu.Unlock()

	if s.FollowUp != nil {
		s.FollowUp.RecordFollowUpSent(chatID, contactName, followUpNow())
	}
	AppendContactNote(s.appDir, chatID, contactName, ContactNoteEntry{
		CustomerMsg:   truncateRunes(lastSnippet, 80),
		IntentSummary: "主动回访（静默 " + fmt.Sprintf("%.1f", cand.SilentDays) + " 天）",
		ReplySummary:  truncateRunes(strings.Join(item.Segments, " / "), 100),
		MatchedTarget: item.MatchedProfile,
	})
	s.bot.Log("ok", "✅ 定时主动回访已发送给「%s」（静默 %.1f 天 · %d 句 · %s）", contactName, cand.SilentDays, len(item.Segments), item.UsedModel)
	return item
}

