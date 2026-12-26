package main

import (
	"encoding/json"
	"math"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// AccountCred represents one parsed account/password pair from the batch list.
type AccountCred struct {
	Account  string `json:"account"`
	Password string `json:"password"`
}

// AmountTier defines one linked recharge & multi-RMB amount combination randomly picked when sending.
// Any field (most commonly RMB3) may contain a comma/space/slash-separated candidate pool (e.g. "700,1400,2100,2800,3500")
// from which one concrete value is uniformly sampled per message.
type AmountTier struct {
	Recharge string `json:"recharge"` // 充值金额，例如 20000 / 16000 / 12000
	RMB1     string `json:"rmb1"`     // 第 1 个人民币金额，例如 3300 / 2500 / 2000
	RMB2     string `json:"rmb2"`     // 第 2 个人民币金额，例如 200 / 160 / 120
	RMB3     string `json:"rmb3"`     // 第 3 个人民币金额或随机候选池，例如 700,1400,2100,2800,3500
}

func DefaultAmountTiers() []AmountTier {
	return []AmountTier{
		{Recharge: "20000", RMB1: "3300", RMB2: "200", RMB3: "700,1400,2100,2800,3500"},
		{Recharge: "16000", RMB1: "2500", RMB2: "160", RMB3: "500,1000,1500,2000,2500"},
		{Recharge: "12000", RMB1: "2000", RMB2: "120", RMB3: "200,400,600,800,1000"},
	}
}

func defaultRMB3ForRecharge(recharge string) string {
	switch strings.TrimSpace(recharge) {
	case "20000":
		return "700,1400,2100,2800,3500"
	case "16000":
		return "500,1000,1500,2000,2500"
	case "12000":
		return "200,400,600,800,1000"
	default:
		return ""
	}
}

// QuickQAItem defines one user-authored standard customer Q&A entry stored in Config (auto-synced with Cloud).
type QuickQAItem struct {
	ID        string `json:"id"`
	Question  string `json:"question"`
	Answer    string `json:"answer"`
	UpdatedAt string `json:"updated_at,omitempty"`
}

// DailyBriefingItem stores one dated group speech / daily announcement in private local/cloud Config (v1.8.0+).
type DailyBriefingItem struct {
	ID        string   `json:"id"`
	Date      string   `json:"date"`                 // normalized YYYY-MM-DD (e.g. "2026-12-02")
	Title     string   `json:"title"`                // concise theme headline
	Speaker   string   `json:"speaker,omitempty"`    // optional speaker label
	KeyPoints []string `json:"key_points,omitempty"` // atomic topic-tagged points: "[主题] 精炼结论"
	RawText   string   `json:"raw_text,omitempty"`   // cleaned verbatim transcript
	UpdatedAt string   `json:"updated_at,omitempty"`
}

// Config holds all user-editable settings persisted ONLY locally in config.json next to AutoChat.exe.
// No real credentials are ever hardcoded in the binary or uploaded to GitHub.
type Config struct {
	URL                 string       `json:"url"`
	AccountsText        string       `json:"accounts_text"`         // batch list: one "account password" per line
	Account             string       `json:"account,omitempty"`     // legacy single-account fallback
	Password            string       `json:"password,omitempty"`    // legacy single-account fallback
	TargetMode          string       `json:"target_mode"`           // "group_id" or "chat_name"
	GroupID             string       `json:"group_id"`              // e.g. "1231231"
	TargetChat          string       `json:"target_chat"`           // e.g. "我的收藏"
	MessageText         string       `json:"message_text"`          // custom built-in text to copy/paste & send
	AutoReplaceReferrer bool         `json:"auto_replace_referrer"` // auto-replace "推荐人：xxx" with current account nickname
	AutoRandomAmount    bool         `json:"auto_random_amount"`    // auto-recognize "充值金额" + "人民币" and randomly pick one of the 3 tiers
	AmountTiers         []AmountTier `json:"amount_tiers"`          // linked tiers: 20000->3300/200, 16000->2500/160, 12000->2000/120
	AutoChangeAvatar    bool         `json:"auto_change_avatar"`    // auto-change avatar from local ./avatars pool before joining group
	AutoAvatarProb      int          `json:"auto_avatar_prob"`      // probability (0-100, default 30) to change avatar per account
	AvatarKeyword       string       `json:"avatar_keyword"`        // search keyword or search URL for collecting local avatars
	AvatarFetchCount    int          `json:"avatar_fetch_count"`    // number of avatars to fetch per collect run
	AvatarCursor        int          `json:"avatar_cursor"`         // next avatar index in sequential scan
	AvatarCollectPage   int          `json:"avatar_collect_page"`   // next pagination offset for manual avatar collection
	UsedAvatarHashes    []string     `json:"used_avatar_hashes"`    // SHA-256 short hashes of already-used avatars (never reused)
	DiningKeyword       string       `json:"dining_keyword"`        // search keyword for auto-collecting HD watermark-free dining photos
	DiningFetchCount    int          `json:"dining_fetch_count"`    // number of dining photos to fetch per collect run (1-100)
	DiningTargetGroupID string       `json:"dining_target_group_id"` // optional dedicated target group ID for dining photo send (blank = inherit GroupID)
	DiningSendCount     int          `json:"dining_send_count"`     // photos per one-click send (1-9, default 1)
	DiningCaption       string       `json:"dining_caption"`        // optional caption sent alongside dining photo(s)
	DiningTrimBottom    bool         `json:"dining_trim_bottom"`    // auto-trim bottom 6% corner watermark strip during auto-collect (never affects manual import)
	DiningCursor        int          `json:"dining_cursor"`         // next dining photo index in sequential scan
	DiningCollectPage   int          `json:"dining_collect_page"`   // next pagination offset for dining photo auto-collect
	UsedDiningHashes    []string     `json:"used_dining_hashes"`    // SHA-256 short hashes of already-sent dining photos
	AutoChangeNick      bool         `json:"auto_change_nick"`      // auto-rename account from NickPoolText before joining group
	NickPoolText        string       `json:"nick_pool_text"`        // manually pasted referrer nickname pool (cycles automatically)
	NickCursor          int          `json:"nick_cursor"`           // next referrer nickname index in cycling rotation
	AutoReplaceNewbie   bool         `json:"auto_replace_newbie"`   // auto-replace newbie/partner nickname in message text from NewbieNickPoolText
	NewbieNickPoolText  string       `json:"newbie_nick_pool_text"` // manually pasted newbie nickname pool (cycles automatically)
	NewbieNickCursor    int          `json:"newbie_nick_cursor"`    // next newbie nickname index in cycling rotation
	SplitByLine         bool         `json:"split_by_line"`         // false = paste whole text; true = send line by line
	Messages            []string     `json:"messages"`              // computed list of messages per account
	SendMode            string       `json:"send_mode"`             // "once", "loop", "random"
	IntervalMin         float64      `json:"interval_min"`          // delay between messages (seconds)
	IntervalMax         float64      `json:"interval_max"`          // delay between messages (seconds)
	MaxCount              int          `json:"max_count"`                // max messages per account in loop/random mode (0 = unlimited)
	AccountSwitchDelayMin float64      `json:"account_switch_delay_min"` // min random delay before switching accounts (seconds, default 180)
	AccountSwitchDelayMax float64      `json:"account_switch_delay_max"` // max random delay before switching accounts (seconds, default 600)
	AccountSwitchDelay    float64      `json:"account_switch_delay,omitempty"`
	LoopAccounts           bool         `json:"loop_accounts"`             // automatically loop back to account #1 after finishing all accounts until manually stopped
	SkipOnError            bool         `json:"skip_on_error"`             // continue to next account if one account fails
	SkipFailedInNextRounds bool         `json:"skip_failed_in_next_rounds"` // skip accounts that failed in earlier rounds when looping
	StartAccountIndex      int          `json:"start_account_index"`       // 1-indexed checkpoint account number to resume from
	BrowserRecycleEvery    int          `json:"browser_recycle_every"`     // periodically recycle embedded Chrome every N accounts (default 15, 0 = disabled)
	AutoSaveConfig         bool         `json:"auto_save_config"`          // auto-save config edits after 1.5s debounce & hot-reload
	ForceRelogin           bool         `json:"force_relogin"`             // always clear session before first account
	RememberLogin          bool         `json:"remember_login"`
	AutoStart              bool         `json:"auto_start"`
	BrowserPath            string       `json:"browser_path"`
	KeepBrowser            bool         `json:"keep_browser"`
	UpdateURL              string       `json:"update_url"`
	AutoCheckUpdate        bool         `json:"auto_check_update"`
	SyncServerURL          string       `json:"sync_server_url,omitempty"`
	SyncToken              string       `json:"sync_token,omitempty"`
	SyncAutoPullOnStart    bool         `json:"sync_auto_pull_on_start"` // desktop: automatically pull latest cloud knowledge/chats/QAs/playbook first on startup (default true)

	// Standalone Manual-Start AI Red-Dot Customer Service Auto-Reply (v1.5.0+)
	AIReplyAccount           string        `json:"ai_reply_account"`            // designated IM customer-service account (blank = reuse current browser login)
	AIReplyPassword          string        `json:"ai_reply_password,omitempty"` // designated IM customer-service password (local/server private config only)
	AIReplyAutoRelogin       bool          `json:"ai_reply_auto_relogin"`       // auto-relogin designated account if dropped back to login screen (24x7 guard)
	AIReplyAutoStartMonitor  bool          `json:"ai_reply_auto_start_monitor"` // desktop: auto-start red-dot monitoring on launch when keywords set & mode is safe "draft" (zero auto-send)
	AIReplyMode              string        `json:"ai_reply_mode"`               // "draft" (default safe click-to-send learning), "graduated_auto", "auto", or "silent_learn"
	AIReplyKeywords          string        `json:"ai_reply_keywords"`           // comma/newline separated OR keywords
	AIReplyIgnoreKeywords    string        `json:"ai_reply_ignore_keywords"`    // optional blacklist keywords to skip
	AIReplySensitiveKeywords string        `json:"ai_reply_sensitive_keywords"` // force human review in auto mode when customer mentions any of these
	AIReplyPrivateOnly       bool          `json:"ai_reply_private_only"`       // monitor private chats (chatmode==1) only
	AIReplyAlertOnMedia      bool          `json:"ai_reply_alert_on_media"`     // flag non-image media (voice/video/file/redpacket) & financial receipts for human review
	AIReplyAutoVisionReply   bool          `json:"ai_reply_auto_vision_reply"`  // auto-recognize & explain customer images in both draft and full-auto modes (default true)
	AIReplyAutoOpenInDraft    bool          `json:"ai_reply_auto_open_in_draft"`  // true: auto-open & pre-generate draft; false: preserve red dot until manual click
	AIReplyExitChatAfterReply bool          `json:"ai_reply_exit_chat_after_reply"` // auto-refresh to exit chat window after replying/drafting so Tio-IM restores red-dot alerts (default true)
	AIReplySplitSegments      bool          `json:"ai_reply_split_segments"`      // send segmented short lines with natural 1.5~3.5s pause
	AIReplyPollSec            int           `json:"ai_reply_poll_sec"`            // unread scan interval in seconds (3~60, default 5)
	AIReplyDebounceSec        int           `json:"ai_reply_debounce_sec"`        // burst wait before replying (2~60, default 10)
	AIReplyThinkDelayMin      int           `json:"ai_reply_think_delay_min"`     // natural human reading+typing buffer min seconds before full-auto send (0~60, default 4)
	AIReplyThinkDelayMax      int           `json:"ai_reply_think_delay_max"`     // natural human reading+typing buffer max seconds before full-auto send (0~60, default 9)
	AIReplyHistoryCount       int           `json:"ai_reply_history_count"`       // recent messages to scrape per chat (5~40, default 20)
	AIReplyCooldownSec        int           `json:"ai_reply_cooldown_sec"`        // per-contact auto-reply cooldown (0~600, default 10)
	AIReplyMaxPerHour        int           `json:"ai_reply_max_per_hour"`       // hourly auto-send safety cap (1~300, default 60)
	AIReplyMemorySyncURL     string        `json:"ai_reply_memory_sync_url"`    // Google Docs share/export URL or private Apps Script URL
	AIReplyMemorySyncMin     int           `json:"ai_reply_memory_sync_min"`    // auto-refresh interval in minutes (0=manual, default 10)
	AIReplyMemoryUploadURL   string        `json:"ai_reply_memory_upload_url"`  // optional Google Apps Script doPost URL (blank = auto-reuse sync URL if Apps Script)
	AIReplyLearnEnabled      bool          `json:"ai_reply_learn_enabled"`      // capture manual human replies and distill learning proposals
	AIReplyLearnIntervalMin  int           `json:"ai_reply_learn_interval_min"` // learning digest cadence in minutes (5~1440, default 15)
	AIReplyLearnAutoPublish  bool          `json:"ai_reply_learn_auto_publish"` // auto-publish zero-redline-conflict distilled knowledge to local/server/vault/docs (default true; conflicted proposals still require manual review)
	AIReplyLearnAutoSyncQAs  bool          `json:"ai_reply_learn_auto_sync_qas"` // auto-merge zero-conflict distilled Q&As into QuickQAs and group speeches into DailyBriefings (default true)
	AIReplyHardRedlines      string        `json:"ai_reply_hard_redlines"`      // highest-priority per-line business redlines & fact overrides (hot-reloaded & cloud-synced)
	AIReplyQuickQAs          []QuickQAItem       `json:"ai_reply_quick_qas,omitempty"`       // highest-priority structured Q&A entries (1-click CRUD + cloud-synced)
	AIReplyDailyBriefings    []DailyBriefingItem `json:"ai_reply_daily_briefings,omitempty"` // dated group speeches & announcements with atomic key points (always-on + high-priority recall)
	AIReplyExtraPrompt       string        `json:"ai_reply_extra_prompt"`       // optional user custom instructions appended to system prompt
	AIReplyTemperature       float64       `json:"ai_reply_temperature"`        // model temperature (0.0~1.2, default 0.55)
	AIReplyPrimaryPreset     string        `json:"ai_reply_primary_preset"`     // e.g. "gemini_free", "zhipu_free", "deepseek", ...
	AIReplyPrimaryProto      string        `json:"ai_reply_primary_proto"`      // "gemini" or "openai"
	AIReplyPrimaryURL        string        `json:"ai_reply_primary_url"`        // base API URL
	AIReplyPrimaryModel      string        `json:"ai_reply_primary_model"`      // model identifier
	AIReplyPrimaryKey        string        `json:"ai_reply_primary_key,omitempty"`
	AIReplyVisionModel       string        `json:"ai_reply_vision_model,omitempty"` // optional vision model override (blank = auto-route e.g. glm-4-flash -> glm-4v-flash)
	AIReplyFallbackEnabled   bool          `json:"ai_reply_fallback_enabled"`
	AIReplyFallbackPreset    string        `json:"ai_reply_fallback_preset"`
	AIReplyFallbackProto     string        `json:"ai_reply_fallback_proto"`
	AIReplyFallbackURL       string        `json:"ai_reply_fallback_url"`
	AIReplyFallbackModel     string        `json:"ai_reply_fallback_model"`
	AIReplyFallbackKey       string        `json:"ai_reply_fallback_key,omitempty"`

	// Proactive Follow-Up Engine settings (v1.6.0+)
	AIReplyFollowUpAutoEnabled    bool   `json:"ai_reply_followup_auto_enabled"`    // default false: manual scan -> draft review; true: scheduled auto within active window
	AIReplyFollowUpKeywords       string `json:"ai_reply_followup_keywords"`        // blank = reuse AIReplyKeywords
	AIReplyFollowUpSilenceDays    int    `json:"ai_reply_followup_silence_days"`    // silent days before eligible (1~30, default 3)
	AIReplyFollowUpCooldownDays   int    `json:"ai_reply_followup_cooldown_days"`   // per-contact cooldown days between follow-ups (1~30, default 5)
	AIReplyFollowUpMaxConsecutive int    `json:"ai_reply_followup_max_consecutive"` // max consecutive unanswered follow-ups before auto-stop (1~5, default 2)
	AIReplyFollowUpDailyCap       int    `json:"ai_reply_followup_daily_cap"`       // max proactive follow-ups sent per day (1~50, default 15)
	AIReplyFollowUpWindow         string `json:"ai_reply_followup_window"`          // active daytime window HH:MM-HH:MM (default "09:30-21:30")
	AIReplyFollowUpIntervalMin    int    `json:"ai_reply_followup_interval_min"`    // min random spacing in minutes (1~60, default 3)
	AIReplyFollowUpIntervalMax    int    `json:"ai_reply_followup_interval_max"`    // max random spacing in minutes (1~120, default 8)
	AIReplyFollowUpHook           string `json:"ai_reply_followup_hook"`            // optional natural topic hook woven into follow-up drafts

	// Zero-Red-Dot Silent Observer + Full-History Deep Pagination + Private GitHub Knowledge Vault + Graduated Probabilistic Auto-Reply (v2.0.0~v2.2.0)
	AIReplySilentLearnEnabled     bool    `json:"ai_reply_silent_learn_enabled"`      // scan already-read zero-red-dot private chats in background (default true)
	AIReplySilentLearnIntervalMin int     `json:"ai_reply_silent_learn_interval_min"` // silent scan cadence in minutes (2~60, default 5)
	AIReplySilentLearnKeywords    string  `json:"ai_reply_silent_learn_keywords"`     // optional extra private-contact keywords to learn silently without replying
	AIReplySilentFullHistory      bool    `json:"ai_reply_silent_full_history"`       // scroll up to paginate full chat history beyond 20 messages during silent learning (default true)
	AIReplySilentMaxPages         int     `json:"ai_reply_silent_max_pages"`          // max upward pagination pages per chat during deep backfill (1~50, default 20)
	AIReplySilentMaxMessages      int     `json:"ai_reply_silent_max_messages"`       // max messages scraped per chat during full-history learning (40~1000, default 400)
	AIReplySilentGroupEnabled          bool    `json:"ai_reply_silent_group_enabled"`            // scan already-read group chats & official announcement groups (default true)
	AIReplySilentAllowMutedGroupUnread bool    `json:"ai_reply_silent_allow_muted_group_unread"` // opt-in: allow silent learning to open muted groups that still have an unread dot (default false: strict zero-red-dot for ALL chats!)
	AIReplySilentHotCooldownSec        int     `json:"ai_reply_silent_hot_cooldown_sec"`         // skip chats active within the last N seconds during automatic silent learning to avoid swallowing incoming burst red dots (0~600, default 90)
	AIReplySilentGroupKeywords         string  `json:"ai_reply_silent_group_keywords"`           // keywords matching read group chats to archive & learn
	AIReplySilentGroupCooldownMin      int     `json:"ai_reply_silent_group_cooldown_min"`       // per-group anti-flood cooldown in minutes (5~240, default 20)
	AIReplyVaultAutoUpload        bool    `json:"ai_reply_vault_auto_upload"`         // auto-upload full scanned chat logs, playbook stats & approved knowledge to private GitHub repo (default true)
	AIReplyVaultRepo              string  `json:"ai_reply_vault_repo"`                // private GitHub repository in owner/repo format
	AIReplyVaultBranch            string  `json:"ai_reply_vault_branch"`              // target git branch (default "main")
	AIReplyVaultToken             string  `json:"ai_reply_vault_token,omitempty"`     // GitHub PAT scoped to the private vault repo (local 0600 only, stripped from zip exports)
	AIReplyPlaybookFirstEnabled   bool    `json:"ai_reply_playbook_first_enabled"`    // search private vault keywords BEFORE falling back to docs & human review (default true)
	AIReplyProbAutoEnabled        bool    `json:"ai_reply_prob_auto_enabled"`         // allow graduated scenes (>= MinSamples human selections) to auto-send by empirical probability (default true)
	AIReplyProbAutoMinSamples     int     `json:"ai_reply_prob_auto_min_samples"`     // human selections required before a scene graduates to probabilistic auto-send (3~20, default 5)
	AIReplyProbOptionMinPicks     int     `json:"ai_reply_prob_option_min_picks"`     // minimum real human picks per individual sentence option to enter auto-send pool (1~5, default 1)
	AIReplyProbAutoMinScore       float64 `json:"ai_reply_prob_auto_min_score"`       // minimum keyword/semantic match confidence score for probabilistic auto-send (0.55~0.95, default 0.72)
}

const (
	DefaultTargetURL    = "https://web.wlxlts0.com/home"
	DefaultTargetOrigin = "https://web.wlxlts0.com"
	DefaultUpdateURL    = "https://api.github.com/repos/qianshou330-cyber/autochat-im/releases/latest"
)

const DefaultAIReplySensitiveKeywords = "退本, 退款, 报警, 骗子, 反诈, 投诉, 银行卡, 冻结, 公安, 派出所, 律师"

// isLegacyDeadTargetURL reports whether raw points to a retired IM domain
// (currently web.jasyqm.com returning CloudFront 502) that should be
// transparently migrated to DefaultTargetURL on config load/sync.
func isLegacyDeadTargetURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	low := strings.ToLower(s)
	if u, err := url.Parse(s); err == nil && u.Hostname() != "" {
		host := strings.ToLower(u.Hostname())
		return host == "web.jasyqm.com" || host == "jasyqm.com" || strings.HasSuffix(host, ".jasyqm.com")
	}
	return strings.Contains(low, "web.jasyqm.com")
}

func DefaultConfig() Config {
	defaultText := "👤 推荐人：鱼\n👤 新伙伴：杜"
	return Config{
		URL:                      DefaultTargetURL,
		AccountsText:             "",
		TargetMode:               "group_id",
		GroupID:                  "",
		TargetChat:               "我的收藏",
		MessageText:              defaultText,
		AutoReplaceReferrer:      true,
		AutoRandomAmount:         true,
		AmountTiers:              DefaultAmountTiers(),
		AutoChangeAvatar:         true,
		AutoAvatarProb:           30,
		AvatarKeyword:            "头像",
		AvatarFetchCount:         20,
		AvatarCursor:             0,
		AvatarCollectPage:        0,
		UsedAvatarHashes:         []string{},
		DiningKeyword:            DefaultDiningKeyword,
		DiningFetchCount:         20,
		DiningTargetGroupID:      "",
		DiningSendCount:          1,
		DiningCaption:            "",
		DiningTrimBottom:         true,
		DiningCursor:             0,
		DiningCollectPage:        0,
		UsedDiningHashes:         []string{},
		AutoChangeNick:           true,
		NickPoolText:             "",
		NickCursor:               0,
		AutoReplaceNewbie:        true,
		NewbieNickPoolText:       "",
		NewbieNickCursor:         0,
		SplitByLine:              false,
		Messages:                 []string{defaultText},
		SendMode:                 "once",
		IntervalMin:              2,
		IntervalMax:              4,
		MaxCount:                 0,
		AccountSwitchDelayMin:    180,
		AccountSwitchDelayMax:    600,
		AccountSwitchDelay:       180,
		LoopAccounts:             true,
		SkipOnError:              true,
		SkipFailedInNextRounds:   false,
		StartAccountIndex:        1,
		BrowserRecycleEvery:      15,
		AutoSaveConfig:           true,
		ForceRelogin:             false,
		RememberLogin:            true,
		AutoStart:                false,
		BrowserPath:              "",
		KeepBrowser:              true,
		UpdateURL:                DefaultUpdateURL,
		AutoCheckUpdate:          true,
		SyncServerURL:            "",
		SyncToken:                "",
		SyncAutoPullOnStart:      true,
		AIReplyAccount:           "",
		AIReplyPassword:          "",
		AIReplyAutoRelogin:       true,
		AIReplyAutoStartMonitor:  true,
		AIReplyMode:              "draft",
		AIReplyKeywords:          "",
		AIReplyIgnoreKeywords:    "",
		AIReplySensitiveKeywords: DefaultAIReplySensitiveKeywords,
		AIReplyPrivateOnly:       true,
		AIReplyAlertOnMedia:      true,
		AIReplyAutoVisionReply:   true,
		AIReplyAutoOpenInDraft:    true,
		AIReplyExitChatAfterReply: true,
		AIReplySplitSegments:      true,
		AIReplyPollSec:            5,
		AIReplyDebounceSec:        10,
		AIReplyThinkDelayMin:      4,
		AIReplyThinkDelayMax:      9,
		AIReplyHistoryCount:       20,
		AIReplyCooldownSec:        10,
		AIReplyMaxPerHour:        60,
		AIReplyMemorySyncURL:     "",
		AIReplyMemorySyncMin:     10,
		AIReplyMemoryUploadURL:   "",
		AIReplyLearnEnabled:      true,
		AIReplyLearnIntervalMin:  15,
		AIReplyLearnAutoPublish:  true,
		AIReplyLearnAutoSyncQAs:  true,
		AIReplyHardRedlines:      "",
		AIReplyQuickQAs:          []QuickQAItem{},
		AIReplyExtraPrompt:       "",
		AIReplyTemperature:       0.55,
		AIReplyPrimaryPreset:     "gemini_free",
		AIReplyPrimaryProto:      "gemini",
		AIReplyPrimaryURL:        "https://generativelanguage.googleapis.com",
		AIReplyPrimaryModel:      "gemini-3-flash-preview",
		AIReplyPrimaryKey:        "",
		AIReplyFallbackEnabled:   false,
		AIReplyFallbackPreset:    "zhipu_free",
		AIReplyFallbackProto:     "openai",
		AIReplyFallbackURL:            "https://open.bigmodel.cn/api/paas/v4",
		AIReplyFallbackModel:          "glm-4-flash",
		AIReplyFallbackKey:            "",
		AIReplyFollowUpAutoEnabled:    false,
		AIReplyFollowUpKeywords:       "",
		AIReplyFollowUpSilenceDays:    3,
		AIReplyFollowUpCooldownDays:   5,
		AIReplyFollowUpMaxConsecutive: 2,
		AIReplyFollowUpDailyCap:       15,
		AIReplyFollowUpWindow:         defaultFollowUpWindow,
		AIReplyFollowUpIntervalMin:    3,
		AIReplyFollowUpIntervalMax:    8,
		AIReplyFollowUpHook:           "",
		AIReplySilentLearnEnabled:     true,
		AIReplySilentLearnIntervalMin: 5,
		AIReplySilentLearnKeywords:    "",
		AIReplySilentFullHistory:      true,
		AIReplySilentMaxPages:         20,
		AIReplySilentMaxMessages:      400,
		AIReplySilentGroupEnabled:          true,
		AIReplySilentAllowMutedGroupUnread: false,
		AIReplySilentHotCooldownSec:        90,
		AIReplySilentGroupKeywords:         "",
		AIReplySilentGroupCooldownMin:      20,
		AIReplyVaultAutoUpload:        true,
		AIReplyVaultRepo:              "",
		AIReplyVaultBranch:            "main",
		AIReplyVaultToken:             "",
		AIReplyPlaybookFirstEnabled:   true,
		AIReplyProbAutoEnabled:        true,
		AIReplyProbAutoMinSamples:     5,
		AIReplyProbOptionMinPicks:     1,
		AIReplyProbAutoMinScore:       0.72,
	}
}

func (c *Config) Normalize() {
	c.URL = strings.TrimSpace(c.URL)
	if c.URL == "" || isLegacyDeadTargetURL(c.URL) {
		c.URL = DefaultTargetURL
	}
	c.UpdateURL = strings.TrimSpace(c.UpdateURL)
	if c.UpdateURL == "" {
		c.UpdateURL = DefaultUpdateURL
	}
	c.SyncServerURL = strings.TrimSpace(c.SyncServerURL)
	c.SyncToken = strings.TrimSpace(c.SyncToken)
	// Migrate legacy single account/password into AccountsText if AccountsText is empty
	if strings.TrimSpace(c.AccountsText) == "" && strings.TrimSpace(c.Account) != "" && c.Password != "" {
		c.AccountsText = strings.TrimSpace(c.Account) + " " + c.Password
	}
	c.Account = ""
	c.Password = ""

	c.GroupID = strings.TrimSpace(c.GroupID)
	c.TargetChat = strings.TrimSpace(c.TargetChat)
	if c.TargetChat == "" {
		c.TargetChat = "我的收藏"
	}
	if c.TargetMode != "group_id" && c.TargetMode != "chat_name" {
		if c.GroupID != "" {
			c.TargetMode = "group_id"
		} else {
			c.TargetMode = "chat_name"
		}
	}
	if c.AutoAvatarProb < 0 {
		c.AutoAvatarProb = 0
	}
	if c.AutoAvatarProb > 100 {
		c.AutoAvatarProb = 100
	}
	c.AvatarKeyword = strings.TrimSpace(c.AvatarKeyword)
	if c.AvatarKeyword == "" {
		c.AvatarKeyword = "头像"
	}
	if c.AvatarFetchCount < 1 {
		c.AvatarFetchCount = 20
	}
	if c.AvatarFetchCount > 100 {
		c.AvatarFetchCount = 100
	}
	if c.AvatarCursor < 0 {
		c.AvatarCursor = 0
	}
	if c.AvatarCollectPage < 0 {
		c.AvatarCollectPage = 0
	}
	seenUsed := make(map[string]struct{}, len(c.UsedAvatarHashes))
	cleanUsed := make([]string, 0, len(c.UsedAvatarHashes))
	for _, h := range c.UsedAvatarHashes {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if _, ok := seenUsed[h]; ok {
			continue
		}
		seenUsed[h] = struct{}{}
		cleanUsed = append(cleanUsed, h)
	}
	c.UsedAvatarHashes = cleanUsed
	c.DiningKeyword = strings.TrimSpace(c.DiningKeyword)
	if c.DiningKeyword == "" {
		c.DiningKeyword = DefaultDiningKeyword
	}
	if c.DiningFetchCount < 1 {
		c.DiningFetchCount = 20
	}
	if c.DiningFetchCount > 100 {
		c.DiningFetchCount = 100
	}
	c.DiningTargetGroupID = strings.TrimSpace(c.DiningTargetGroupID)
	if c.DiningSendCount < 1 {
		c.DiningSendCount = 1
	}
	if c.DiningSendCount > 9 {
		c.DiningSendCount = 9
	}
	c.DiningCaption = strings.TrimSpace(c.DiningCaption)
	if c.DiningCursor < 0 {
		c.DiningCursor = 0
	}
	if c.DiningCollectPage < 0 {
		c.DiningCollectPage = 0
	}
	seenDining := make(map[string]struct{}, len(c.UsedDiningHashes))
	cleanDining := make([]string, 0, len(c.UsedDiningHashes))
	for _, h := range c.UsedDiningHashes {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if _, ok := seenDining[h]; ok {
			continue
		}
		seenDining[h] = struct{}{}
		cleanDining = append(cleanDining, h)
	}
	c.UsedDiningHashes = cleanDining
	if c.NickCursor < 0 {
		c.NickCursor = 0
	}
	if c.NewbieNickCursor < 0 {
		c.NewbieNickCursor = 0
	}
	cleanTiers := make([]AmountTier, 0, len(c.AmountTiers))
	for _, t := range c.AmountTiers {
		t.Recharge = strings.TrimSpace(t.Recharge)
		t.RMB1 = strings.TrimSpace(t.RMB1)
		t.RMB2 = strings.TrimSpace(t.RMB2)
		t.RMB3 = strings.TrimSpace(t.RMB3)
		if t.Recharge == "" && t.RMB1 == "" && t.RMB2 == "" && t.RMB3 == "" {
			continue
		}
		cleanTiers = append(cleanTiers, t)
	}
	if len(cleanTiers) == 0 {
		cleanTiers = DefaultAmountTiers()
	}
	c.AmountTiers = cleanTiers
	if c.SendMode != "once" && c.SendMode != "loop" && c.SendMode != "random" {
		c.SendMode = "once"
	}
	if c.IntervalMin < 0.5 {
		c.IntervalMin = 0.5
	}
	if c.IntervalMax < c.IntervalMin {
		c.IntervalMax = c.IntervalMin
	}
	if c.AccountSwitchDelayMin < 0.5 {
		c.AccountSwitchDelayMin = 0.5
	}
	if c.AccountSwitchDelayMax < c.AccountSwitchDelayMin {
		c.AccountSwitchDelayMax = c.AccountSwitchDelayMin
	}
	c.AccountSwitchDelay = c.AccountSwitchDelayMin
	if c.MaxCount < 0 {
		c.MaxCount = 0
	}
	if c.StartAccountIndex < 1 {
		c.StartAccountIndex = 1
	}
	if c.BrowserRecycleEvery < 0 {
		c.BrowserRecycleEvery = 0
	}
	if c.BrowserRecycleEvery > 500 {
		c.BrowserRecycleEvery = 500
	}

	if strings.TrimSpace(c.MessageText) == "" && len(c.Messages) > 0 {
		c.MessageText = strings.Join(c.Messages, "\n")
	}
	c.Messages = c.BuildMessageList()

	// Normalize AI Red-Dot Customer Service Auto-Reply settings
	c.AIReplyAccount = strings.TrimSpace(c.AIReplyAccount)
	c.AIReplyPassword = strings.Trim(c.AIReplyPassword, "\r\n")
	c.AIReplyMode = strings.TrimSpace(strings.ToLower(c.AIReplyMode))
	if c.AIReplyMode != "draft" && c.AIReplyMode != "auto" && c.AIReplyMode != "graduated_auto" && c.AIReplyMode != "silent_learn" {
		c.AIReplyMode = "draft"
	}
	c.AIReplyKeywords = strings.TrimSpace(c.AIReplyKeywords)
	c.AIReplyIgnoreKeywords = strings.TrimSpace(c.AIReplyIgnoreKeywords)
	c.AIReplySensitiveKeywords = strings.TrimSpace(c.AIReplySensitiveKeywords)
	if c.AIReplyPollSec < 3 {
		c.AIReplyPollSec = 5
	}
	if c.AIReplyPollSec > 60 {
		c.AIReplyPollSec = 60
	}
	if c.AIReplyDebounceSec < 2 {
		c.AIReplyDebounceSec = 10
	}
	if c.AIReplyDebounceSec > 60 {
		c.AIReplyDebounceSec = 60
	}
	if c.AIReplyThinkDelayMin < 0 {
		c.AIReplyThinkDelayMin = 0
	}
	if c.AIReplyThinkDelayMin > 60 {
		c.AIReplyThinkDelayMin = 60
	}
	if c.AIReplyThinkDelayMax < 0 {
		c.AIReplyThinkDelayMax = 0
	}
	if c.AIReplyThinkDelayMax > 60 {
		c.AIReplyThinkDelayMax = 60
	}
	if c.AIReplyThinkDelayMax < c.AIReplyThinkDelayMin {
		c.AIReplyThinkDelayMin, c.AIReplyThinkDelayMax = c.AIReplyThinkDelayMax, c.AIReplyThinkDelayMin
	}
	if c.AIReplyHistoryCount < 5 {
		c.AIReplyHistoryCount = 20
	}
	if c.AIReplyHistoryCount > 40 {
		c.AIReplyHistoryCount = 40
	}
	if c.AIReplyCooldownSec < 0 {
		c.AIReplyCooldownSec = 10
	}
	if c.AIReplyCooldownSec > 600 {
		c.AIReplyCooldownSec = 600
	}
	if c.AIReplyMaxPerHour < 1 {
		c.AIReplyMaxPerHour = 60
	}
	if c.AIReplyMaxPerHour > 300 {
		c.AIReplyMaxPerHour = 300
	}
	c.AIReplyMemorySyncURL = strings.TrimSpace(c.AIReplyMemorySyncURL)
	if c.AIReplyMemorySyncMin < 0 {
		c.AIReplyMemorySyncMin = 0
	}
	if c.AIReplyMemorySyncMin > 1440 {
		c.AIReplyMemorySyncMin = 1440
	}
	c.AIReplyMemoryUploadURL = strings.TrimSpace(c.AIReplyMemoryUploadURL)
	if c.AIReplyLearnIntervalMin <= 0 {
		c.AIReplyLearnIntervalMin = 15
	}
	if c.AIReplyLearnIntervalMin < 5 {
		c.AIReplyLearnIntervalMin = 5
	}
	if c.AIReplyLearnIntervalMin > 1440 {
		c.AIReplyLearnIntervalMin = 1440
	}
	c.AIReplyHardRedlines = strings.TrimSpace(strings.ReplaceAll(c.AIReplyHardRedlines, "\r\n", "\n"))
	cleanQAs := make([]QuickQAItem, 0, len(c.AIReplyQuickQAs))
	seenQAIDs := make(map[string]struct{}, len(c.AIReplyQuickQAs))
	for _, qa := range c.AIReplyQuickQAs {
		q := strings.TrimSpace(strings.ReplaceAll(qa.Question, "\r\n", "\n"))
		a := strings.TrimSpace(strings.ReplaceAll(qa.Answer, "\r\n", "\n"))
		if q == "" || a == "" {
			continue
		}
		id := strings.TrimSpace(qa.ID)
		if id == "" {
			id = "qa_" + shortSHA256([]byte(q+"\n"+a))[:10]
		}
		if _, dup := seenQAIDs[id]; dup {
			id = "qa_" + shortSHA256([]byte(id+":"+strconv.Itoa(len(cleanQAs))+":"+q))[:10]
		}
		seenQAIDs[id] = struct{}{}
		cleanQAs = append(cleanQAs, QuickQAItem{
			ID:        id,
			Question:  q,
			Answer:    a,
			UpdatedAt: strings.TrimSpace(qa.UpdatedAt),
		})
		if len(cleanQAs) >= 200 {
			break
		}
	}
	c.AIReplyQuickQAs = cleanQAs
	cleanBriefings := make([]DailyBriefingItem, 0, len(c.AIReplyDailyBriefings))
	seenBriefIDs := make(map[string]struct{}, len(c.AIReplyDailyBriefings))
	for _, b := range c.AIReplyDailyBriefings {
		dateStr := strings.TrimSpace(b.Date)
		title := strings.TrimSpace(strings.ReplaceAll(b.Title, "\r\n", "\n"))
		speaker := strings.TrimSpace(b.Speaker)
		rawText := strings.TrimSpace(strings.ReplaceAll(b.RawText, "\r\n", "\n"))
		pts := make([]string, 0, len(b.KeyPoints))
		seenPts := make(map[string]struct{}, len(b.KeyPoints))
		for _, kp := range b.KeyPoints {
			kp = strings.TrimSpace(strings.ReplaceAll(kp, "\r\n", " "))
			kp = strings.Join(strings.Fields(kp), " ")
			if kp == "" {
				continue
			}
			if _, ok := seenPts[kp]; ok {
				continue
			}
			seenPts[kp] = struct{}{}
			pts = append(pts, kp)
			if len(pts) >= 20 {
				break
			}
		}
		if len(pts) == 0 && rawText == "" && title == "" {
			continue
		}
		if title == "" {
			if dateStr != "" {
				title = dateStr + " 大群讲话要点"
			} else {
				title = "大群讲话要点"
			}
		}
		id := strings.TrimSpace(b.ID)
		if id == "" {
			id = "br_" + shortSHA256([]byte(dateStr+"|"+title+"|"+rawText))[:10]
		}
		if _, dup := seenBriefIDs[id]; dup {
			id = "br_" + shortSHA256([]byte(id+":"+strconv.Itoa(len(cleanBriefings))+":"+title))[:10]
		}
		seenBriefIDs[id] = struct{}{}
		cleanBriefings = append(cleanBriefings, DailyBriefingItem{
			ID:        id,
			Date:      dateStr,
			Title:     title,
			Speaker:   speaker,
			KeyPoints: pts,
			RawText:   rawText,
			UpdatedAt: strings.TrimSpace(b.UpdatedAt),
		})
	}
	sort.SliceStable(cleanBriefings, func(i, j int) bool {
		if cleanBriefings[i].Date != cleanBriefings[j].Date {
			return cleanBriefings[i].Date > cleanBriefings[j].Date
		}
		return cleanBriefings[i].UpdatedAt > cleanBriefings[j].UpdatedAt
	})
	if len(cleanBriefings) > 30 {
		cleanBriefings = cleanBriefings[:30]
	}
	c.AIReplyDailyBriefings = cleanBriefings
	c.AIReplyExtraPrompt = strings.TrimSpace(c.AIReplyExtraPrompt)
	if c.AIReplyTemperature < 0 || c.AIReplyTemperature > 1.2 || math.IsNaN(c.AIReplyTemperature) {
		c.AIReplyTemperature = 0.55
	}
	c.AIReplyPrimaryPreset = strings.TrimSpace(c.AIReplyPrimaryPreset)
	if c.AIReplyPrimaryPreset == "" {
		c.AIReplyPrimaryPreset = "gemini_free"
	}
	c.AIReplyPrimaryProto = strings.TrimSpace(strings.ToLower(c.AIReplyPrimaryProto))
	if c.AIReplyPrimaryProto != "gemini" && c.AIReplyPrimaryProto != "openai" {
		c.AIReplyPrimaryProto = "gemini"
	}
	c.AIReplyPrimaryURL = strings.TrimSpace(c.AIReplyPrimaryURL)
	if c.AIReplyPrimaryURL == "" {
		if c.AIReplyPrimaryProto == "gemini" {
			c.AIReplyPrimaryURL = "https://generativelanguage.googleapis.com"
		} else {
			c.AIReplyPrimaryURL = "https://open.bigmodel.cn/api/paas/v4"
		}
	}
	c.AIReplyPrimaryModel = strings.TrimSpace(c.AIReplyPrimaryModel)
	if c.AIReplyPrimaryModel == "" {
		if c.AIReplyPrimaryProto == "gemini" {
			c.AIReplyPrimaryModel = "gemini-3-flash-preview"
		} else {
			c.AIReplyPrimaryModel = "glm-4-flash"
		}
	}
	c.AIReplyPrimaryKey = strings.TrimSpace(c.AIReplyPrimaryKey)
	c.AIReplyVisionModel = strings.TrimSpace(c.AIReplyVisionModel)

	c.AIReplyFallbackPreset = strings.TrimSpace(c.AIReplyFallbackPreset)
	if c.AIReplyFallbackPreset == "" {
		c.AIReplyFallbackPreset = "zhipu_free"
	}
	c.AIReplyFallbackProto = strings.TrimSpace(strings.ToLower(c.AIReplyFallbackProto))
	if c.AIReplyFallbackProto != "gemini" && c.AIReplyFallbackProto != "openai" {
		c.AIReplyFallbackProto = "openai"
	}
	c.AIReplyFallbackURL = strings.TrimSpace(c.AIReplyFallbackURL)
	if c.AIReplyFallbackURL == "" {
		if c.AIReplyFallbackProto == "gemini" {
			c.AIReplyFallbackURL = "https://generativelanguage.googleapis.com"
		} else {
			c.AIReplyFallbackURL = "https://open.bigmodel.cn/api/paas/v4"
		}
	}
	c.AIReplyFallbackModel = strings.TrimSpace(c.AIReplyFallbackModel)
	if c.AIReplyFallbackModel == "" {
		if c.AIReplyFallbackProto == "gemini" {
			c.AIReplyFallbackModel = "gemini-3-flash-preview"
		} else {
			c.AIReplyFallbackModel = "glm-4-flash"
		}
	}
	c.AIReplyFallbackKey = strings.TrimSpace(c.AIReplyFallbackKey)

	c.AIReplyFollowUpKeywords = strings.TrimSpace(c.AIReplyFollowUpKeywords)
	if c.AIReplyFollowUpSilenceDays <= 0 {
		c.AIReplyFollowUpSilenceDays = 3
	}
	if c.AIReplyFollowUpSilenceDays < 1 {
		c.AIReplyFollowUpSilenceDays = 1
	}
	if c.AIReplyFollowUpSilenceDays > 30 {
		c.AIReplyFollowUpSilenceDays = 30
	}
	if c.AIReplyFollowUpCooldownDays <= 0 {
		c.AIReplyFollowUpCooldownDays = 5
	}
	if c.AIReplyFollowUpCooldownDays < 1 {
		c.AIReplyFollowUpCooldownDays = 1
	}
	if c.AIReplyFollowUpCooldownDays > 30 {
		c.AIReplyFollowUpCooldownDays = 30
	}
	if c.AIReplyFollowUpMaxConsecutive <= 0 {
		c.AIReplyFollowUpMaxConsecutive = 2
	}
	if c.AIReplyFollowUpMaxConsecutive < 1 {
		c.AIReplyFollowUpMaxConsecutive = 1
	}
	if c.AIReplyFollowUpMaxConsecutive > 5 {
		c.AIReplyFollowUpMaxConsecutive = 5
	}
	if c.AIReplyFollowUpDailyCap <= 0 {
		c.AIReplyFollowUpDailyCap = 15
	}
	if c.AIReplyFollowUpDailyCap < 1 {
		c.AIReplyFollowUpDailyCap = 1
	}
	if c.AIReplyFollowUpDailyCap > 50 {
		c.AIReplyFollowUpDailyCap = 50
	}
	c.AIReplyFollowUpWindow = normalizeFollowUpWindow(c.AIReplyFollowUpWindow)
	if c.AIReplyFollowUpIntervalMin <= 0 {
		c.AIReplyFollowUpIntervalMin = 3
	}
	if c.AIReplyFollowUpIntervalMin > 60 {
		c.AIReplyFollowUpIntervalMin = 60
	}
	if c.AIReplyFollowUpIntervalMax <= 0 {
		c.AIReplyFollowUpIntervalMax = 8
	}
	if c.AIReplyFollowUpIntervalMax < c.AIReplyFollowUpIntervalMin {
		c.AIReplyFollowUpIntervalMax = c.AIReplyFollowUpIntervalMin
	}
	if c.AIReplyFollowUpIntervalMax > 120 {
		c.AIReplyFollowUpIntervalMax = 120
	}
	c.AIReplyFollowUpHook = strings.TrimSpace(c.AIReplyFollowUpHook)

	// Normalize v2.0.0 silent-scan observer, private GitHub vault & probabilistic graduation fields
	if c.AIReplySilentLearnIntervalMin <= 0 {
		c.AIReplySilentLearnIntervalMin = 5
	}
	if c.AIReplySilentLearnIntervalMin < 2 {
		c.AIReplySilentLearnIntervalMin = 2
	}
	if c.AIReplySilentLearnIntervalMin > 60 {
		c.AIReplySilentLearnIntervalMin = 60
	}
	c.AIReplySilentLearnKeywords = strings.TrimSpace(c.AIReplySilentLearnKeywords)
	if c.AIReplySilentMaxPages <= 0 {
		c.AIReplySilentMaxPages = 20
	}
	if c.AIReplySilentMaxPages > 50 {
		c.AIReplySilentMaxPages = 50
	}
	if c.AIReplySilentMaxMessages <= 0 {
		c.AIReplySilentMaxMessages = 400
	}
	if c.AIReplySilentMaxMessages < 40 {
		c.AIReplySilentMaxMessages = 40
	}
	if c.AIReplySilentMaxMessages > 1000 {
		c.AIReplySilentMaxMessages = 1000
	}
	c.AIReplySilentGroupKeywords = strings.TrimSpace(c.AIReplySilentGroupKeywords)
	if c.AIReplySilentHotCooldownSec < 0 {
		c.AIReplySilentHotCooldownSec = 90
	}
	if c.AIReplySilentHotCooldownSec > 600 {
		c.AIReplySilentHotCooldownSec = 600
	}
	if c.AIReplySilentGroupCooldownMin <= 0 {
		c.AIReplySilentGroupCooldownMin = 20
	}
	if c.AIReplySilentGroupCooldownMin < 5 {
		c.AIReplySilentGroupCooldownMin = 5
	}
	if c.AIReplySilentGroupCooldownMin > 240 {
		c.AIReplySilentGroupCooldownMin = 240
	}
	c.AIReplyVaultRepo = normalizeGitHubRepoSlug(c.AIReplyVaultRepo)
	c.AIReplyVaultBranch = strings.TrimSpace(c.AIReplyVaultBranch)
	if c.AIReplyVaultBranch == "" {
		c.AIReplyVaultBranch = "main"
	}
	c.AIReplyVaultToken = strings.TrimSpace(c.AIReplyVaultToken)
	if c.AIReplyProbAutoMinSamples <= 0 {
		c.AIReplyProbAutoMinSamples = 5
	}
	if c.AIReplyProbAutoMinSamples < 3 {
		c.AIReplyProbAutoMinSamples = 3
	}
	if c.AIReplyProbAutoMinSamples > 20 {
		c.AIReplyProbAutoMinSamples = 20
	}
	if c.AIReplyProbOptionMinPicks <= 0 {
		c.AIReplyProbOptionMinPicks = 1
	}
	if c.AIReplyProbOptionMinPicks > 5 {
		c.AIReplyProbOptionMinPicks = 5
	}
	if c.AIReplyProbAutoMinScore <= 0 || math.IsNaN(c.AIReplyProbAutoMinScore) {
		c.AIReplyProbAutoMinScore = 0.72
	}
	if c.AIReplyProbAutoMinScore < 0.55 {
		c.AIReplyProbAutoMinScore = 0.55
	}
	if c.AIReplyProbAutoMinScore > 0.95 {
		c.AIReplyProbAutoMinScore = 0.95
	}
}

func normalizeGitHubRepoSlug(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "https://github.com/")
	s = strings.TrimPrefix(s, "http://github.com/")
	s = strings.TrimPrefix(s, "github.com/")
	s = strings.TrimSuffix(s, ".git")
	s = strings.Trim(s, "/ ")
	return s
}

// ParseKeywordList splits comma/Chinese-comma/semicolon/newline-separated keywords into clean deduplicated entries.
func ParseKeywordList(raw string) []string {
	replacer := strings.NewReplacer("，", "\n", ",", "\n", "、", "\n", ";", "\n", "；", "\n", "\r", "\n")
	lines := strings.Split(replacer.Replace(raw), "\n")
	seen := make(map[string]struct{}, len(lines))
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		k := strings.TrimSpace(l)
		if k == "" {
			continue
		}
		lk := strings.ToLower(k)
		if _, ok := seen[lk]; ok {
			continue
		}
		seen[lk] = struct{}{}
		out = append(out, k)
	}
	return out
}

// MatchAnyKeyword checks whether text contains any keyword from list (case-insensitive OR match).
func MatchAnyKeyword(text string, keywords []string) (string, bool) {
	lt := strings.ToLower(strings.TrimSpace(text))
	if lt == "" || len(keywords) == 0 {
		return "", false
	}
	for _, kw := range keywords {
		if kw != "" && strings.Contains(lt, strings.ToLower(kw)) {
			return kw, true
		}
	}
	return "", false
}

// PickAccountSwitchDelay picks a random switch wait duration in [minSec, maxSec].
func PickAccountSwitchDelay(minSec, maxSec float64) float64 {
	if minSec <= 0 {
		minSec = 0.5
	}
	if maxSec <= minSec {
		return minSec
	}
	val := minSec + rand.Float64()*(maxSec-minSec)
	if maxSec-minSec >= 2 {
		val = math.Round(val)
		if val < minSec {
			val = minSec
		}
		if val > maxSec {
			val = maxSec
		}
	}
	return val
}

func (c *Config) BuildMessageList() []string {
	text := strings.TrimSpace(c.MessageText)
	if text == "" {
		return nil
	}
	if !c.SplitByLine {
		return []string{text}
	}
	rawLines := strings.Split(strings.ReplaceAll(c.MessageText, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

var (
	labeledPairRe    = regexp.MustCompile(`(?i)(?:账号|帐号|用户名?|user(?:name)?|account)\s*[:：=]\s*(\S+)\s+(?:密码|pass(?:word)?|pwd)\s*[:：=]\s*(\S+)`)
	multiSepRe       = regexp.MustCompile(`----|--|\t|\||,|，|：|:|\s+`)
	referrerLineRe   = regexp.MustCompile(`(?m)(^|[^被])(推荐人(?:昵称)?\s*[:：]\s*)([^\r\n]*)`)
	newbieLineRe     = regexp.MustCompile(`(?m)((?:新伙伴|新人(?:昵称)?|新成员|新朋友|新同学|新会员|新用户|新同事|新加入|新进群|被推荐人|受邀人|伙伴)\s*[:：]\s*)([^\r\n]*)`)
	// Strictly require horizontal whitespace only (never cross newlines!) so a blank line
	// ("💰额外奖励人民币：\n增值单：...") ends BEFORE \n and fills right on that line — NEVER on the next line!
	rechargeAmountRe = regexp.MustCompile(`(?m)(充值金额[ \t]*[:：][ \t]*)(\d[\d,\.]*)?`)
	rmbAmountRe      = regexp.MustCompile(`(?m)(人民币[ \t]*[:：][ \t]*)(\d[\d,\.]*)?`)
	tierPoolSplitRe  = regexp.MustCompile(`[,，/、;；|\s]+`)
	nickSplitRe      = regexp.MustCompile(`[,，、;；|\t]+`)
)

// ParseTierValuePool splits a tier field specification into candidate values
// (e.g. "700,1400,2100,2800,3500" -> ["700", "1400", "2100", "2800", "3500"]).
func ParseTierValuePool(spec string) []string {
	s := strings.TrimSpace(spec)
	if s == "" {
		return nil
	}
	parts := tierPoolSplitRe.Split(s, -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// PickTierValueWithRand samples one concrete value from a single value or multi-value pool.
func PickTierValueWithRand(spec string, rng *rand.Rand) string {
	pool := ParseTierValuePool(spec)
	if len(pool) == 0 {
		return ""
	}
	if len(pool) == 1 {
		return pool[0]
	}
	if rng != nil {
		return pool[rng.Intn(len(pool))]
	}
	return pool[rand.Intn(len(pool))]
}

// ResolveAmountTier collapses any multi-value random pools in tier into single concrete values
// so a single logical message (including SplitByLine sends) stays 100% self-consistent.
func ResolveAmountTier(tier AmountTier, rng *rand.Rand) AmountTier {
	return AmountTier{
		Recharge: PickTierValueWithRand(tier.Recharge, rng),
		RMB1:     PickTierValueWithRand(tier.RMB1, rng),
		RMB2:     PickTierValueWithRand(tier.RMB2, rng),
		RMB3:     PickTierValueWithRand(tier.RMB3, rng),
	}
}

// isValidAmountSuffix checks that the characters immediately following a matched amount number
// represent a genuine monetary value boundary (EOL, space, punctuation, or currency unit) rather
// than a non-monetary counter/unit such as "5次", "6天", "3期", "50%".
func isValidAmountSuffix(rest string) bool {
	if rest == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(rest)
	switch r {
	case '\r', '\n', ' ', '\t', ',', '，', '.', '。', ';', '；', '!', '！', '?', '？',
		')', '）', '(', '（', '/', '~', '-', '+', '、', '】', ']', '元', '块', '圆', '万', '￥', '¥':
		return true
	}
	low := strings.ToLower(rest)
	for _, unit := range []string{"usdt", "rmb", "cny", "w", "u"} {
		if strings.HasPrefix(low, unit) {
			after := rest[len(unit):]
			if after == "" {
				return true
			}
			nr, _ := utf8.DecodeRuneInString(after)
			if nr == '\r' || nr == '\n' || nr == ' ' || nr == '\t' || nr == ',' || nr == '，' ||
				nr == '。' || nr == ')' || nr == '）' || nr == '!' || nr == '！' {
				return true
			}
		}
	}
	return false
}

// isEligibleAmountMatch checks whether one regex match is either:
//  1. A numeric amount followed by a valid monetary/punctuation/EOL boundary, OR
//  2. A strictly blank slot at end-of-line ("人民币：" followed immediately by \r/\n/EOF).
//
// Custom non-numeric copy on the same line ("人民币：增值单：工作日5次") and explicit "{...}"
// placeholders are strictly excluded so unsolicited digits are NEVER prepended onto custom text.
func isEligibleAmountMatch(raw string, loc []int) bool {
	if len(loc) < 6 {
		return false
	}
	mEnd := loc[1]
	numStart, numEnd := loc[4], loc[5]
	hasDigits := numStart >= 0 && numEnd > numStart
	rest := raw[mEnd:]
	if rest != "" && rest[0] == '{' {
		return false
	}
	if hasDigits {
		return isValidAmountSuffix(rest)
	}
	return rest == "" || rest[0] == '\n' || rest[0] == '\r'
}

func hasEligibleAmountMatch(raw string, re *regexp.Regexp) bool {
	locs := re.FindAllStringSubmatchIndex(raw, -1)
	for _, loc := range locs {
		if isEligibleAmountMatch(raw, loc) {
			return true
		}
	}
	return false
}

// HasAmountFields reports whether raw message text contains recognizable "充值金额" / "人民币"
// numeric or blank-at-EOL fields, or explicit placeholders ({充值金额}, {人民币1..3}).
func HasAmountFields(raw string) bool {
	if hasEligibleAmountMatch(raw, rechargeAmountRe) || hasEligibleAmountMatch(raw, rmbAmountRe) {
		return true
	}
	for _, tok := range []string{"{recharge}", "{充值金额}", "{rmb1}", "{人民币1}", "{rmb2}", "{人民币2}", "{rmb3}", "{人民币3}"} {
		if strings.Contains(raw, tok) {
			return true
		}
	}
	return false
}

func replaceAmountField(text string, re *regexp.Regexp, valueForSlot func(slotIndex int) string) (string, int) {
	locs := re.FindAllStringSubmatchIndex(text, -1)
	if len(locs) == 0 {
		return text, 0
	}
	var b strings.Builder
	b.Grow(len(text) + 16)
	lastEnd := 0
	slotCount := 0
	for _, loc := range locs {
		mStart, mEnd := loc[0], loc[1]
		labelStart, labelEnd := loc[2], loc[3]
		if !isEligibleAmountMatch(text, loc) {
			b.WriteString(text[lastEnd:mEnd])
			lastEnd = mEnd
			continue
		}
		val := strings.TrimSpace(valueForSlot(slotCount))
		slotCount++
		if val == "" {
			b.WriteString(text[lastEnd:mEnd])
			lastEnd = mEnd
			continue
		}
		b.WriteString(text[lastEnd:mStart])
		b.WriteString(text[labelStart:labelEnd])
		b.WriteString(val)
		lastEnd = mEnd
	}
	b.WriteString(text[lastEnd:])
	return b.String(), slotCount
}

// ApplyAmountTier replaces ONLY the 1st eligible "充值金额：" and up to the first 3 eligible
// "人民币：" fields (1st -> RMB1, 2nd -> RMB2, 3rd -> RMB3 random pool) plus explicit placeholders
// ({recharge}/{充值金额}, {rmb1..3}/{人民币1..3}). Non-numeric custom copy on the same line,
// non-currency counts ("5次"), and 4th+ "人民币：" lines are always preserved verbatim.
func ApplyAmountTier(raw string, tier AmountTier, rmbOffset int) (string, int) {
	msg, _, rmbConsumed := ApplyAmountTierWithOffsets(raw, tier, 0, rmbOffset)
	return msg, rmbConsumed
}

// ApplyAmountTierWithOffsets supports SplitByLine sends by tracking both rechargeOffset and rmbOffset
// across lines of the same logical message block.
func ApplyAmountTierWithOffsets(raw string, tier AmountTier, rechargeOffset, rmbOffset int) (string, int, int) {
	resolved := ResolveAmountTier(tier, nil)
	msg := raw
	var rechargeConsumed int
	msg, rechargeConsumed = replaceAmountField(msg, rechargeAmountRe, func(idx int) string {
		if rechargeOffset+idx == 0 {
			return resolved.Recharge
		}
		return ""
	})
	if resolved.Recharge != "" {
		msg = strings.ReplaceAll(msg, "{recharge}", resolved.Recharge)
		msg = strings.ReplaceAll(msg, "{充值金额}", resolved.Recharge)
	}
	var rmbConsumed int
	msg, rmbConsumed = replaceAmountField(msg, rmbAmountRe, func(idx int) string {
		switch rmbOffset + idx {
		case 0:
			return resolved.RMB1
		case 1:
			return resolved.RMB2
		case 2:
			return resolved.RMB3
		default:
			return ""
		}
	})
	if resolved.RMB1 != "" {
		msg = strings.ReplaceAll(msg, "{rmb1}", resolved.RMB1)
		msg = strings.ReplaceAll(msg, "{人民币1}", resolved.RMB1)
	}
	if resolved.RMB2 != "" {
		msg = strings.ReplaceAll(msg, "{rmb2}", resolved.RMB2)
		msg = strings.ReplaceAll(msg, "{人民币2}", resolved.RMB2)
	}
	if resolved.RMB3 != "" {
		msg = strings.ReplaceAll(msg, "{rmb3}", resolved.RMB3)
		msg = strings.ReplaceAll(msg, "{人民币3}", resolved.RMB3)
	}
	return msg, rechargeConsumed, rmbConsumed
}

// ParseNickPool parses manually pasted nicknames (one per line or comma/semicolon/顿号 separated).
func ParseNickPool(raw string) []string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		parts := nickSplitRe.Split(line, -1)
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// PickCyclingNick returns the next nickname from pool at cursor and advances cursor cyclically
// (wrapping back to 0 once the end of the pool is reached).
func PickCyclingNick(pool []string, cursor int) (nick string, usedIdx int, nextCursor int, wrapped bool) {
	if len(pool) == 0 {
		return "", 0, 0, false
	}
	if cursor < 0 {
		cursor = 0
	}
	usedIdx = cursor % len(pool)
	nextCursor = (usedIdx + 1) % len(pool)
	wrapped = nextCursor == 0
	return strings.TrimSpace(pool[usedIdx]), usedIdx, nextCursor, wrapped
}

// HasNewbieField reports whether raw message text contains a recognizable newbie/partner field
// (such as "新伙伴：杜", "新人：xxx", "新成员：xxx", or "{新人}" / "{新伙伴}" / "{newbie}").
func HasNewbieField(raw string) bool {
	if newbieLineRe.MatchString(raw) {
		return true
	}
	for _, tok := range []string{"{newbie}", "{新人}", "{新伙伴}", "{新人昵称}"} {
		if strings.Contains(raw, tok) {
			return true
		}
	}
	return false
}

// ExtractAvatarKeyword extracts the search keyword from either plain text (e.g. "头像")
// or a pasted search URL (e.g. "https://www.google.com/search?q=%E5%A4%B4%E5%83%8F...").
func ExtractAvatarKeyword(input string) string {
	s := strings.TrimSpace(input)
	if s == "" {
		return "头像"
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		if u, err := url.Parse(s); err == nil {
			q := u.Query()
			for _, key := range []string{"q", "word", "wd", "query", "oq", "keyword"} {
				if val := strings.TrimSpace(q.Get(key)); val != "" {
					return val
				}
			}
		}
		return "头像"
	}
	return s
}

// RenderMessageTemplate applies dynamic placeholders ({nick}, {昵称}, {推荐人}, {time}, {account}, {index})
// and, when autoReplaceReferrer is enabled, automatically replaces the name after "推荐人：" / "推荐人:"
// with the currently logged-in account's collected nickname.
func RenderMessageTemplate(raw, account, nick, nowTime string, index int, autoReplaceReferrer bool) string {
	return RenderMessageTemplateWithNewbie(raw, account, nick, "", nowTime, index, autoReplaceReferrer, false)
}

// RenderMessageTemplateWithNewbie applies both referrer nickname replacement ("推荐人：...")
// and newbie/partner nickname replacement ("新伙伴：..." / "新人：..." / "{新人}" / "{新伙伴}" / "{newbie}").
func RenderMessageTemplateWithNewbie(raw, account, nick, newbieNick, nowTime string, index int, autoReplaceReferrer, autoReplaceNewbie bool) string {
	effectiveNick := strings.TrimSpace(nick)
	if effectiveNick == "" {
		effectiveNick = account
	}
	msg := raw
	if autoReplaceReferrer && effectiveNick != "" {
		msg = referrerLineRe.ReplaceAllStringFunc(msg, func(match string) string {
			sub := referrerLineRe.FindStringSubmatch(match)
			if len(sub) < 4 {
				return match
			}
			if strings.Contains(sub[3], "{") && strings.Contains(sub[3], "}") {
				return match
			}
			return sub[1] + sub[2] + effectiveNick
		})
	}
	trimmedNewbie := strings.TrimSpace(newbieNick)
	if autoReplaceNewbie && trimmedNewbie != "" {
		msg = newbieLineRe.ReplaceAllStringFunc(msg, func(match string) string {
			sub := newbieLineRe.FindStringSubmatch(match)
			if len(sub) < 3 {
				return match
			}
			if strings.Contains(sub[2], "{") && strings.Contains(sub[2], "}") {
				return match
			}
			return sub[1] + trimmedNewbie
		})
		msg = strings.ReplaceAll(msg, "{newbie}", trimmedNewbie)
		msg = strings.ReplaceAll(msg, "{新人}", trimmedNewbie)
		msg = strings.ReplaceAll(msg, "{新伙伴}", trimmedNewbie)
		msg = strings.ReplaceAll(msg, "{新人昵称}", trimmedNewbie)
	}
	msg = strings.ReplaceAll(msg, "{nick}", effectiveNick)
	msg = strings.ReplaceAll(msg, "{昵称}", effectiveNick)
	msg = strings.ReplaceAll(msg, "{推荐人}", effectiveNick)
	msg = strings.ReplaceAll(msg, "{time}", nowTime)
	msg = strings.ReplaceAll(msg, "{index}", strconv.Itoa(index))
	msg = strings.ReplaceAll(msg, "{account}", account)
	return msg
}

// ParseAccounts parses batch-pasted account/password lines supporting spaces, tabs, ----, :, ,, |.
func ParseAccounts(raw string) []AccountCred {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	out := make([]AccountCred, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		if m := labeledPairRe.FindStringSubmatch(line); len(m) == 3 {
			out = append(out, AccountCred{Account: strings.TrimSpace(m[1]), Password: strings.TrimSpace(m[2])})
			continue
		}
		parts := multiSepRe.Split(line, 2)
		if len(parts) == 2 {
			acc := strings.TrimSpace(parts[0])
			pwd := strings.TrimSpace(parts[1])
			// Strip optional trailing separator remnants if user typed "acc ---- pwd"
			pwd = strings.TrimLeft(pwd, "-:：|,， \t")
			pwd = strings.TrimSpace(pwd)
			if acc != "" && pwd != "" {
				out = append(out, AccountCred{Account: acc, Password: pwd})
			}
		}
	}
	return out
}

func GetAppDir() string {
	exe, err := os.Executable()
	if err != nil {
		wd, _ := os.Getwd()
		return wd
	}
	realPath, err := filepath.EvalSymlinks(exe)
	if err == nil {
		exe = realPath
	}
	return filepath.Dir(exe)
}

func ConfigPath(customPath string) string {
	return ConfigPathInDir(GetAppDir(), customPath)
}

func ConfigPathInDir(dataDir, customPath string) string {
	if customPath != "" {
		return customPath
	}
	if strings.TrimSpace(dataDir) == "" {
		dataDir = GetAppDir()
	}
	return filepath.Join(dataDir, "config.json")
}

// backfillLegacyTierRMB3 populates default RMB3 random pools when loading a pre-v2.2.5 config.json
// whose amount_tiers entries did not yet contain the "rmb3" key. Once saved by v2.2.5+, even an
// explicitly cleared "rmb3": "" key is present in JSON and will be respected untouched.
func backfillLegacyTierRMB3(rawJSON []byte, cfg *Config) {
	var probe struct {
		AmountTiers []map[string]json.RawMessage `json:"amount_tiers"`
	}
	if err := json.Unmarshal(rawJSON, &probe); err != nil || len(probe.AmountTiers) == 0 {
		return
	}
	for _, item := range probe.AmountTiers {
		if _, hasKey := item["rmb3"]; hasKey {
			return
		}
	}
	for i := range cfg.AmountTiers {
		if strings.TrimSpace(cfg.AmountTiers[i].RMB3) == "" {
			if def := defaultRMB3ForRecharge(cfg.AmountTiers[i].Recharge); def != "" {
				cfg.AmountTiers[i].RMB3 = def
			}
		}
	}
}

func LoadConfig(path string) (Config, error) {
	cfg := DefaultConfig()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			cfg.Normalize()
			_ = SaveConfig(path, cfg)
			return cfg, nil
		}
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return DefaultConfig(), err
	}
	backfillLegacyTierRMB3(data, &cfg)
	cfg.Normalize()
	return cfg, nil
}

func SaveConfig(path string, cfg Config) error {
	cfg.Normalize()
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}
