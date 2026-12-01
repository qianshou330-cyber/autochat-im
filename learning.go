package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	learningPoolFileName      = "autoreply_learning_pool.json"
	learningProposalsFileName = "autoreply_learning_proposals.json"
	maxLearningSamples        = 200
	maxLearningProposals      = 60
)

// ManualReplySample records one authentic human reply to a customer so AI can learn from it.
type ManualReplySample struct {
	ID             string `json:"id"`
	ChatID         string `json:"chat_id"`
	ContactName    string `json:"contact_name"`
	MatchedKeyword string `json:"matched_keyword,omitempty"`
	Source         string `json:"source"` // "draft_edited" | "manual_card" | "manual_left_im"
	CustomerText   string `json:"customer_text"`
	AIOriginalText string `json:"ai_original_text,omitempty"`
	HumanReplyText string `json:"human_reply_text"`
	ContextSnippet string `json:"context_snippet,omitempty"`
	LastSelfMid    string `json:"last_self_mid,omitempty"`
	DedupKey       string `json:"dedup_key"`
	CapturedAt     string `json:"captured_at"`
	DigestID       string `json:"digest_id,omitempty"` // non-empty once distilled into a proposal
}

func (m ManualReplySample) SourceLabel() string {
	switch m.Source {
	case "draft_edited":
		return "人工修改 AI 草稿"
	case "manual_card":
		return "人工在标黄卡片手写回复"
	case "manual_left_im":
		return "人工在左屏直接回复"
	default:
		return "人工回复"
	}
}

// LearningProposal holds one hourly AI-distilled Markdown archive addendum awaiting human approval.
type LearningProposal struct {
	ID             string   `json:"id"`
	Status         string   `json:"status"` // "pending_approval" | "approved_local" | "uploaded_cloud" | "rejected"
	SampleCount    int      `json:"sample_count"`
	SampleContacts []string `json:"sample_contacts,omitempty"`
	Heading        string   `json:"heading"`
	Summary        string   `json:"summary"`
	Markdown       string   `json:"markdown"`
	UsedChannel    string   `json:"used_channel,omitempty"`
	UsedModel      string   `json:"used_model,omitempty"`
	LatencyMs      int64    `json:"latency_ms,omitempty"`
	CreatedAt      string   `json:"created_at"`
	ApprovedAt     string   `json:"approved_at,omitempty"`
	UploadError    string   `json:"upload_error,omitempty"`
}

// LearningSnapshot is exposed in /api/state, /api/ai/state, and SSE "ai_learning_update".
type LearningSnapshot struct {
	Enabled         bool               `json:"enabled"`
	IntervalMin     int                `json:"interval_min"`
	PendingSamples  int                `json:"pending_samples"`
	PendingApproval int                `json:"pending_approval"`
	TotalSamples    int                `json:"total_samples"`
	LastDigestAt    string             `json:"last_digest_at,omitempty"`
	NextDigestAt    string             `json:"next_digest_at,omitempty"`
	LastError       string             `json:"last_error,omitempty"`
	Proposals       []LearningProposal `json:"proposals"`
}

// LearningService captures manual replies, runs hourly AI distillation, and gates archive uploads on human approval.
type LearningService struct {
	bot    *Bot
	appDir string

	mu           sync.Mutex
	digestMu     sync.Mutex
	samples      []ManualReplySample
	proposals    []LearningProposal
	lastDigestAt time.Time
	lastError    string
	schedStarted bool
	schedEnabled bool
	intervalMin  int
}

func NewLearningService(bot *Bot, appDir string) *LearningService {
	ls := &LearningService{
		bot:          bot,
		appDir:       appDir,
		samples:      []ManualReplySample{},
		proposals:    []LearningProposal{},
		schedEnabled: true,
		intervalMin:  60,
	}
	ls.loadPersisted()
	return ls
}

func (l *LearningService) poolPath() string {
	return filepath.Join(l.appDir, learningPoolFileName)
}

func (l *LearningService) proposalsPath() string {
	return filepath.Join(l.appDir, learningProposalsFileName)
}

func (l *LearningService) loadPersisted() {
	if raw, err := os.ReadFile(l.poolPath()); err == nil {
		var list []ManualReplySample
		if json.Unmarshal(raw, &list) == nil && len(list) > 0 {
			l.samples = list
		}
	}
	if raw, err := os.ReadFile(l.proposalsPath()); err == nil {
		var list []LearningProposal
		if json.Unmarshal(raw, &list) == nil && len(list) > 0 {
			l.proposals = list
		}
	}
}

func (l *LearningService) persistPoolLocked() {
	if len(l.samples) > maxLearningSamples {
		l.samples = l.samples[len(l.samples)-maxLearningSamples:]
	}
	if b, err := json.MarshalIndent(l.samples, "", "  "); err == nil {
		_ = atomicWritePrivateFile(l.poolPath(), b)
	}
}

func (l *LearningService) persistProposalsLocked() {
	if len(l.proposals) > maxLearningProposals {
		l.proposals = l.proposals[:maxLearningProposals]
	}
	if b, err := json.MarshalIndent(l.proposals, "", "  "); err == nil {
		_ = atomicWritePrivateFile(l.proposalsPath(), b)
	}
}

func (l *LearningService) broadcastUpdate() {
	if l.bot != nil {
		l.bot.broadcast("ai_learning_update", l.Snapshot())
	}
}

// Snapshot returns a concurrency-safe copy of the learning status & proposals list.
func (l *LearningService) Snapshot() LearningSnapshot {
	l.mu.Lock()
	defer l.mu.Unlock()

	pendingSamples := 0
	for _, s := range l.samples {
		if s.DigestID == "" {
			pendingSamples++
		}
	}
	pendingApproval := 0
	props := make([]LearningProposal, len(l.proposals))
	copy(props, l.proposals)
	for _, p := range props {
		if p.Status == "pending_approval" {
			pendingApproval++
		}
	}
	intv := l.intervalMin
	if intv <= 0 {
		intv = 60
	}
	snap := LearningSnapshot{
		Enabled:         l.schedEnabled,
		IntervalMin:     intv,
		PendingSamples:  pendingSamples,
		PendingApproval: pendingApproval,
		TotalSamples:    len(l.samples),
		LastError:       l.lastError,
		Proposals:       props,
	}
	if !l.lastDigestAt.IsZero() {
		snap.LastDigestAt = l.lastDigestAt.Format("15:04:05")
		snap.NextDigestAt = l.lastDigestAt.Add(time.Duration(intv) * time.Minute).Format("15:04")
	} else {
		snap.NextDigestAt = time.Now().Add(time.Duration(intv) * time.Minute).Format("15:04")
	}
	return snap
}

// RecordManualSample deduplicates and appends one human reply sample to the learning pool.
func (l *LearningService) RecordManualSample(sp ManualReplySample) bool {
	sp.HumanReplyText = strings.TrimSpace(sp.HumanReplyText)
	if sp.HumanReplyText == "" {
		return false
	}
	sp.ContactName = strings.TrimSpace(sp.ContactName)
	sp.ChatID = strings.TrimSpace(sp.ChatID)
	sp.CustomerText = strings.TrimSpace(sp.CustomerText)
	sp.AIOriginalText = strings.TrimSpace(sp.AIOriginalText)
	sp.LastSelfMid = strings.TrimSpace(sp.LastSelfMid)
	if sp.CapturedAt == "" {
		sp.CapturedAt = time.Now().Format("2006-01-02 15:04:05")
	}
	if sp.DedupKey == "" {
		if sp.ChatID != "" && sp.LastSelfMid != "" {
			sp.DedupKey = "mid:" + sp.ChatID + ":" + sp.LastSelfMid
		} else {
			fp := shortSHA256([]byte(sp.ChatID + "|" + sp.CustomerText + "|" + sp.HumanReplyText))[:16]
			sp.DedupKey = "fp:" + fp
		}
	}

	l.mu.Lock()
	for _, existing := range l.samples {
		if existing.DedupKey == sp.DedupKey {
			l.mu.Unlock()
			return false
		}
	}
	if sp.ID == "" {
		sp.ID = fmt.Sprintf("ls_%d_%s", time.Now().UnixMilli(), shortSHA256([]byte(sp.DedupKey))[:6])
	}
	l.samples = append(l.samples, sp)
	l.persistPoolLocked()
	pendingCnt := 0
	for _, x := range l.samples {
		if x.DigestID == "" {
			pendingCnt++
		}
	}
	l.mu.Unlock()

	if l.bot != nil {
		l.bot.Log("info", "🧠 已捕获 1 条人工真实回复（%s · 客户「%s」），待整理学习样本共 %d 条", sp.SourceLabel(), sp.ContactName, pendingCnt)
	}
	l.broadcastUpdate()
	return true
}

// HasDedupKey checks whether a given left-IM manual reply mid was already captured.
func (l *LearningService) HasDedupKey(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.samples {
		if s.DedupKey == key {
			return true
		}
	}
	return false
}

// DigestPendingSamplesNow distills all un-digested manual replies into a single LearningProposal
// requiring explicit human approval before writing to any memory archive.
func (l *LearningService) DigestPendingSamplesNow(ctx context.Context, cfg Config) (LearningProposal, error) {
	cfg.Normalize()
	if strings.TrimSpace(cfg.AIReplyPrimaryKey) == "" && (!cfg.AIReplyFallbackEnabled || strings.TrimSpace(cfg.AIReplyFallbackKey) == "") {
		return LearningProposal{}, errors.New("请先在「④ AI 大模型通道」填写 API Key 才能整理人工回复学习记录")
	}

	l.digestMu.Lock()
	defer l.digestMu.Unlock()

	l.mu.Lock()
	pending := make([]ManualReplySample, 0)
	for _, s := range l.samples {
		if s.DigestID == "" {
			pending = append(pending, s)
		}
	}
	l.mu.Unlock()

	if len(pending) == 0 {
		l.mu.Lock()
		l.lastDigestAt = time.Now()
		l.lastError = ""
		l.mu.Unlock()
		l.broadcastUpdate()
		return LearningProposal{}, errors.New("当前没有新增的人工回复样本需要整理（人工修改草稿或直接在左屏回复后会自动收录）")
	}

	baseMem, _ := LoadCombinedMemoryArchive(l.appDir)
	outline := ExtractMemoryOutline(baseMem)

	digestRes, err := GenerateLearningDigest(ctx, cfg, pending, outline)
	if err != nil {
		l.mu.Lock()
		l.lastError = err.Error()
		l.mu.Unlock()
		l.broadcastUpdate()
		return LearningProposal{}, err
	}

	contactSeen := make(map[string]struct{})
	contacts := make([]string, 0, len(pending))
	sampleIDs := make(map[string]struct{}, len(pending))
	for _, s := range pending {
		sampleIDs[s.ID] = struct{}{}
		name := strings.TrimSpace(s.ContactName)
		if name != "" {
			if _, ok := contactSeen[name]; !ok {
				contactSeen[name] = struct{}{}
				contacts = append(contacts, name)
			}
		}
	}

	now := time.Now()
	prop := LearningProposal{
		ID:             fmt.Sprintf("lp_%d_%s", now.UnixMilli(), shortSHA256([]byte(digestRes.Markdown))[:6]),
		Status:         "pending_approval",
		SampleCount:    len(pending),
		SampleContacts: contacts,
		Heading:        digestRes.Heading,
		Summary:        digestRes.Summary,
		Markdown:       digestRes.Markdown,
		UsedChannel:    digestRes.UsedChannel,
		UsedModel:      digestRes.UsedModel,
		LatencyMs:      digestRes.LatencyMs,
		CreatedAt:      now.Format("2006-01-02 15:04:05"),
	}

	l.mu.Lock()
	for i := range l.samples {
		if _, ok := sampleIDs[l.samples[i].ID]; ok {
			l.samples[i].DigestID = prop.ID
		}
	}
	l.proposals = append([]LearningProposal{prop}, l.proposals...)
	l.lastDigestAt = now
	l.lastError = ""
	l.persistPoolLocked()
	l.persistProposalsLocked()
	l.mu.Unlock()

	if l.bot != nil {
		l.bot.Log("ok", "🧠 已整理 %d 条人工回复生成档案学习提案（%s），请审核同意后再写入上传！", prop.SampleCount, prop.Summary)
	}
	l.broadcastUpdate()
	return prop, nil
}

// ApproveProposal commits an approved (optionally human-edited) proposal to memory_learned.md
// immediately and uploads it to the remote Google Docs Apps Script URL if configured.
func (l *LearningService) ApproveProposal(ctx context.Context, cfg Config, proposalID, editedMarkdown string) (LearningProposal, MemoryMeta, error) {
	cfg.Normalize()
	l.mu.Lock()
	idx := -1
	for i := range l.proposals {
		if l.proposals[i].ID == proposalID {
			idx = i
			break
		}
	}
	if idx < 0 {
		l.mu.Unlock()
		return LearningProposal{}, MemoryMeta{}, errors.New("未找到该学习审核提案")
	}
	prop := l.proposals[idx]
	l.mu.Unlock()

	md := strings.TrimSpace(editedMarkdown)
	if md == "" {
		md = strings.TrimSpace(prop.Markdown)
	}
	if md == "" {
		return prop, MemoryMeta{}, errors.New("学习归档内容不能为空")
	}
	prop.Markdown = md

	// Step 1: Always commit to local memory_learned.md first so AI immediately learns & read-only sync never overwrites it.
	meta, err := AppendLearnedMemory(l.appDir, prop.Heading, prop.Markdown)
	if err != nil {
		return prop, meta, fmt.Errorf("写入本地增量记忆失败: %w", err)
	}

	prop.ApprovedAt = time.Now().Format("2006-01-02 15:04:05")
	prop.Status = "approved_local"
	prop.UploadError = ""

	// Step 2: If a bidirectional Google Apps Script upload URL is configured, upload directly to Google Docs V3!
	uploadURL := EffectiveMemoryUploadURL(cfg)
	if uploadURL != "" {
		if uerr := UploadApprovedMemoryToRemote(ctx, uploadURL, prop.Heading, prop.Markdown); uerr != nil {
			prop.UploadError = uerr.Error()
			if l.bot != nil {
				l.bot.Log("warn", "🧠 人工已同意学习提案并本地立即生效，但回写云端文档暂未成功（可稍后点重传）: %v", uerr)
			}
		} else {
			prop.Status = "uploaded_cloud"
			prop.UploadError = ""
			if l.bot != nil {
				l.bot.Log("ok", "☁️ 人工同意审核：学习归档已同步上传写入 Google 文档并本地生效！")
			}
		}
	} else {
		if l.bot != nil {
			l.bot.Log("ok", "📘 人工同意审核：学习归档已写入私有记忆档案并立即生效（配置双向 Apps Script 地址后可自动直传 Google 文档）")
		}
	}

	l.mu.Lock()
	for i := range l.proposals {
		if l.proposals[i].ID == proposalID {
			l.proposals[i] = prop
			break
		}
	}
	l.persistProposalsLocked()
	l.mu.Unlock()

	if l.bot != nil {
		l.bot.broadcast("ai_memory_update", meta)
	}
	l.broadcastUpdate()
	return prop, meta, nil
}

// RetryUploadProposal retries pushing an already-approved local proposal to the configured remote archive URL.
func (l *LearningService) RetryUploadProposal(ctx context.Context, cfg Config, proposalID string) (LearningProposal, error) {
	cfg.Normalize()
	uploadURL := EffectiveMemoryUploadURL(cfg)
	if uploadURL == "" {
		return LearningProposal{}, errors.New("请先在「③ 前置记忆档案」填写双向 Google Apps Script 地址")
	}

	l.mu.Lock()
	var prop LearningProposal
	found := false
	for _, p := range l.proposals {
		if p.ID == proposalID {
			prop = p
			found = true
			break
		}
	}
	l.mu.Unlock()
	if !found {
		return LearningProposal{}, errors.New("未找到该学习提案")
	}

	if err := UploadApprovedMemoryToRemote(ctx, uploadURL, prop.Heading, prop.Markdown); err != nil {
		prop.UploadError = err.Error()
		l.mu.Lock()
		for i := range l.proposals {
			if l.proposals[i].ID == proposalID {
				l.proposals[i] = prop
				break
			}
		}
		l.persistProposalsLocked()
		l.mu.Unlock()
		l.broadcastUpdate()
		return prop, err
	}

	prop.Status = "uploaded_cloud"
	prop.UploadError = ""
	l.mu.Lock()
	for i := range l.proposals {
		if l.proposals[i].ID == proposalID {
			l.proposals[i] = prop
			break
		}
	}
	l.persistProposalsLocked()
	l.mu.Unlock()
	if l.bot != nil {
		l.bot.Log("ok", "☁️ 学习提案已重传并成功写入远端 Google 文档！")
	}
	l.broadcastUpdate()
	return prop, nil
}

// RejectProposal marks a pending proposal as rejected without touching any memory archive.
func (l *LearningService) RejectProposal(proposalID string) error {
	l.mu.Lock()
	found := false
	for i := range l.proposals {
		if l.proposals[i].ID == proposalID {
			l.proposals[i].Status = "rejected"
			l.proposals[i].UploadError = ""
			found = true
			break
		}
	}
	if found {
		l.persistProposalsLocked()
	}
	l.mu.Unlock()
	if !found {
		return errors.New("未找到该学习提案")
	}
	if l.bot != nil {
		l.bot.Log("info", "🧠 已驳回忽略该条学习提案（未修改任何档案）")
	}
	l.broadcastUpdate()
	return nil
}

// ClearFinishedProposals removes approved/rejected proposals from the visible list while keeping pending ones.
func (l *LearningService) ClearFinishedProposals() {
	l.mu.Lock()
	kept := make([]LearningProposal, 0, len(l.proposals))
	for _, p := range l.proposals {
		if p.Status == "pending_approval" {
			kept = append(kept, p)
		}
	}
	l.proposals = kept
	l.persistProposalsLocked()
	l.mu.Unlock()
	l.broadcastUpdate()
}

// StartScheduler starts the background hourly learning digest loop (default every 60 minutes).
// If no new manual reply samples arrived during the interval, it silently skips (0 tokens used).
func (l *LearningService) StartScheduler(stopCh <-chan struct{}, cfgGetter func() Config) {
	l.mu.Lock()
	if l.schedStarted {
		l.mu.Unlock()
		return
	}
	l.schedStarted = true
	if l.lastDigestAt.IsZero() {
		l.lastDigestAt = time.Now()
	}
	l.mu.Unlock()

	go func() {
		ticker := time.NewTicker(1 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				if cfgGetter == nil {
					continue
				}
				cfg := cfgGetter()
				cfg.Normalize()

				l.mu.Lock()
				l.schedEnabled = cfg.AIReplyLearnEnabled
				l.intervalMin = cfg.AIReplyLearnIntervalMin
				due := time.Since(l.lastDigestAt) >= time.Duration(cfg.AIReplyLearnIntervalMin)*time.Minute
				pendingCnt := 0
				for _, s := range l.samples {
					if s.DigestID == "" {
						pendingCnt++
					}
				}
				l.mu.Unlock()

				if !cfg.AIReplyLearnEnabled || !due {
					continue
				}
				if pendingCnt == 0 {
					l.mu.Lock()
					l.lastDigestAt = time.Now()
					l.mu.Unlock()
					continue
				}
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				_, err := l.DigestPendingSamplesNow(ctx, cfg)
				cancel()
				if err != nil && l.bot != nil {
					l.bot.Log("warn", "🧠 定时整理人工回复学习样本失败: %v", err)
				}
			}
		}
	}()
}
