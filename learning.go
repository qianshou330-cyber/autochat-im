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

// ManualReplySample records one authentic human reply or silent-read private/group conversation so AI can learn from it.
type ManualReplySample struct {
	ID             string `json:"id"`
	ChatID         string `json:"chat_id"`
	ContactName    string `json:"contact_name"`
	MatchedKeyword string `json:"matched_keyword,omitempty"`
	Source         string `json:"source"` // "draft_edited" | "manual_card" | "manual_left_im" | "silent_read_private" | "silent_read_group"
	IsCustomerTurn bool   `json:"is_customer_turn,omitempty"`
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
	case "option_picked":
		return "人工点选其他候选回复"
	case "silent_read_private":
		return "无红点已读私聊"
	case "silent_read_group":
		return "免打扰/已读群聊"
	default:
		return "人工回复"
	}
}

// LearningProposal holds one AI-distilled self-evolution addendum awaiting human approval.
type LearningProposal struct {
	ID                 string                     `json:"id"`
	Status             string                     `json:"status"` // "pending_approval" | "approved_local" | "uploaded_cloud" | "rejected" | "reverted"
	SampleCount        int                        `json:"sample_count"`
	SampleContacts     []string                   `json:"sample_contacts,omitempty"`
	SampleSources      []string                   `json:"sample_sources,omitempty"`
	Heading            string                     `json:"heading"`
	Summary            string                     `json:"summary"`
	Markdown           string                     `json:"markdown"`
	ConflictWarnings   []string                   `json:"conflict_warnings,omitempty"`
	ProfileUpdates     []LearnedProfileUpdate     `json:"profile_updates,omitempty"`
	KnowledgeQAs       []LearnedQAItem            `json:"knowledge_qas,omitempty"`
	StyleOptimizations []string                   `json:"style_optimizations,omitempty"`
	PlaybookExamples   []LearnedPlaybookExample   `json:"playbook_examples,omitempty"`
	BriefingCandidates []LearnedBriefingCandidate `json:"briefing_candidates,omitempty"`
	AutoPublished      bool                       `json:"auto_published,omitempty"`
	UsedChannel        string                     `json:"used_channel,omitempty"`
	UsedModel          string                     `json:"used_model,omitempty"`
	LatencyMs          int64                      `json:"latency_ms,omitempty"`
	CreatedAt          string                     `json:"created_at"`
	ApprovedAt         string                     `json:"approved_at,omitempty"`
	CloudSynced        bool                       `json:"cloud_synced,omitempty"`
	CloudSyncError     string                     `json:"cloud_sync_error,omitempty"`
	VaultSynced        bool                       `json:"vault_synced,omitempty"`
	Reverted           bool                       `json:"reverted,omitempty"`
	UploadError        string                     `json:"upload_error,omitempty"`
}

// LearningSnapshot is exposed in /api/state, /api/ai/state, and SSE "ai_learning_update".
type LearningSnapshot struct {
	Enabled         bool               `json:"enabled"`
	IntervalMin     int                `json:"interval_min"`
	PendingSamples  int                `json:"pending_samples"`
	PendingApproval int                `json:"pending_approval"`
	TotalSamples    int                `json:"total_samples"`
	LearnedChars    int                `json:"learned_chars"`
	LastDigestAt    string             `json:"last_digest_at,omitempty"`
	NextDigestAt    string             `json:"next_digest_at,omitempty"`
	LastError       string             `json:"last_error,omitempty"`
	Proposals       []LearningProposal `json:"proposals"`
}

// LearningService captures manual/silent conversations, runs AI distillation, and commits 0-conflict knowledge
// automatically (or gates conflicted proposals on human review) with full 1-click revert support.
type LearningService struct {
	bot      *Bot
	appDir   string
	vault    *VaultService
	playbook *PlaybookBanditStore

	mu                 sync.Mutex
	digestMu           sync.Mutex
	samples            []ManualReplySample
	proposals          []LearningProposal
	lastDigestAt       time.Time
	lastError          string
	schedStarted       bool
	schedEnabled       bool
	intervalMin        int
	onKnowledgeApplied func(qas []QuickQAItem, briefings []DailyBriefingItem) Config
	onSyncedConfig     func(mergedCfg Config)
}

func NewLearningService(bot *Bot, appDir string) *LearningService {
	ls := &LearningService{
		bot:          bot,
		appDir:       appDir,
		samples:      []ManualReplySample{},
		proposals:    []LearningProposal{},
		schedEnabled: true,
		intervalMin:  15,
	}
	ls.loadPersisted()
	return ls
}

func (l *LearningService) SetVault(v *VaultService) {
	l.mu.Lock()
	l.vault = v
	l.mu.Unlock()
}

func (l *LearningService) SetPlaybook(pb *PlaybookBanditStore) {
	l.mu.Lock()
	l.playbook = pb
	l.mu.Unlock()
}

// SetKnowledgeApplier registers a callback used to merge newly learned clean Q&As & briefings into live config.json.
func (l *LearningService) SetKnowledgeApplier(fn func(qas []QuickQAItem, briefings []DailyBriefingItem) Config) {
	l.mu.Lock()
	l.onKnowledgeApplied = fn
	l.mu.Unlock()
}

// SetConfigSyncApplier registers a callback used to persist server-merged Q&As/briefings/redlines after server sync.
func (l *LearningService) SetConfigSyncApplier(fn func(mergedCfg Config)) {
	l.mu.Lock()
	l.onSyncedConfig = fn
	l.mu.Unlock()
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
	learnedChars := len([]rune(LoadLearnedMemory(l.appDir)))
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
		intv = 15
	}
	snap := LearningSnapshot{
		Enabled:         l.schedEnabled,
		IntervalMin:     intv,
		PendingSamples:  pendingSamples,
		PendingApproval: pendingApproval,
		TotalSamples:    len(l.samples),
		LearnedChars:    learnedChars,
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

// RecordManualSample deduplicates and appends one human reply or silent conversation sample to the learning pool.
func (l *LearningService) RecordManualSample(sp ManualReplySample) bool {
	sp.HumanReplyText = strings.TrimSpace(sp.HumanReplyText)
	sp.CustomerText = strings.TrimSpace(sp.CustomerText)
	sp.ContextSnippet = strings.TrimSpace(sp.ContextSnippet)
	if sp.HumanReplyText == "" && (!sp.IsCustomerTurn || (sp.CustomerText == "" && sp.ContextSnippet == "")) {
		return false
	}
	sp.ContactName = strings.TrimSpace(sp.ContactName)
	sp.ChatID = strings.TrimSpace(sp.ChatID)
	sp.AIOriginalText = strings.TrimSpace(sp.AIOriginalText)
	sp.LastSelfMid = strings.TrimSpace(sp.LastSelfMid)
	if sp.CapturedAt == "" {
		sp.CapturedAt = time.Now().Format("2006-01-02 15:04:05")
	}
	if sp.DedupKey == "" {
		if sp.ChatID != "" && sp.LastSelfMid != "" {
			sp.DedupKey = "mid:" + sp.ChatID + ":" + sp.LastSelfMid
		} else {
			fp := shortSHA256([]byte(sp.ChatID + "|" + sp.Source + "|" + sp.CustomerText + "|" + sp.HumanReplyText))[:16]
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
		l.bot.Log("info", "🧠 已捕获 1 条实战学习样本（%s · 对象「%s」），待整理样本共 %d 条", sp.SourceLabel(), sp.ContactName, pendingCnt)
	}
	l.broadcastUpdate()
	return true
}

// HasDedupKey checks whether a given reply/turn dedup key was already captured.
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

// DigestPendingSamplesNow distills all un-digested samples into a single structured LearningProposal
// with deduplication and redline conflict warnings, requiring explicit human approval before commit.
func (l *LearningService) DigestPendingSamplesNow(ctx context.Context, cfg Config) (LearningProposal, error) {
	cfg.Normalize()
	if strings.TrimSpace(cfg.AIReplyPrimaryKey) == "" && (!cfg.AIReplyFallbackEnabled || strings.TrimSpace(cfg.AIReplyFallbackKey) == "") {
		return LearningProposal{}, errors.New("请先在「④ AI 大模型通道」填写 API Key 才能整理学习记录")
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
		return LearningProposal{}, errors.New("当前没有新增的实战/静默学习样本需要整理")
	}

	baseMem, _ := LoadCombinedMemoryArchive(l.appDir)
	outline := ExtractMemoryOutline(baseMem)
	existingLearned := LoadLearnedMemory(l.appDir)

	digestRes, err := GenerateLearningDigestV2(ctx, cfg, pending, outline, cfg.AIReplyHardRedlines, existingLearned)
	if err != nil {
		l.mu.Lock()
		l.lastError = err.Error()
		l.mu.Unlock()
		l.broadcastUpdate()
		return LearningProposal{}, err
	}

	contactSeen := make(map[string]struct{})
	sourceSeen := make(map[string]struct{})
	contacts := make([]string, 0, len(pending))
	sources := make([]string, 0, 4)
	sampleIDs := make(map[string]struct{}, len(pending))
	for _, s := range pending {
		sampleIDs[s.ID] = struct{}{}
		if name := strings.TrimSpace(s.ContactName); name != "" {
			if _, ok := contactSeen[name]; !ok {
				contactSeen[name] = struct{}{}
				contacts = append(contacts, name)
			}
		}
		if lbl := s.SourceLabel(); lbl != "" {
			if _, ok := sourceSeen[lbl]; !ok {
				sourceSeen[lbl] = struct{}{}
				sources = append(sources, lbl)
			}
		}
	}

	now := time.Now()
	prop := LearningProposal{
		ID:                 fmt.Sprintf("lp_%d_%s", now.UnixMilli(), shortSHA256([]byte(digestRes.Markdown))[:6]),
		Status:             "pending_approval",
		SampleCount:        len(pending),
		SampleContacts:     contacts,
		SampleSources:      sources,
		Heading:            digestRes.Heading,
		Summary:            digestRes.Summary,
		Markdown:           digestRes.Markdown,
		ConflictWarnings:   digestRes.ConflictWarnings,
		ProfileUpdates:     digestRes.ProfileUpdates,
		KnowledgeQAs:       digestRes.KnowledgeQAs,
		StyleOptimizations: digestRes.StyleOptimizations,
		PlaybookExamples:   digestRes.PlaybookExamples,
		BriefingCandidates: digestRes.BriefingCandidates,
		UsedChannel:        digestRes.UsedChannel,
		UsedModel:          digestRes.UsedModel,
		LatencyMs:          digestRes.LatencyMs,
		CreatedAt:          now.Format("2006-01-02 15:04:05"),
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

	// v2.2.0: When AIReplyLearnAutoPublish is enabled AND ZERO hard-redline conflicts exist,
	// automatically publish & sync to local memory, Q&As, clean Playbook options (PickCount=0),
	// categorized Vault docs (incl. ALL_KNOWLEDGE_DOC.md), Server backup, Private Repo, and Google Docs!
	if cfg.AIReplyLearnAutoPublish && len(prop.ConflictWarnings) == 0 {
		autoProp, _, aerr := l.approveProposalInternal(ctx, cfg, prop.ID, "", true)
		if aerr == nil {
			return autoProp, nil
		}
		if l.bot != nil {
			l.bot.Log("warn", "🧠 全自动分类入库暂未完成（已保留为待审核提案，可随时手动同意）: %v", aerr)
		}
	}

	if l.bot != nil {
		if len(prop.ConflictWarnings) > 0 {
			l.bot.Log("warn", "🧠⚠️ 已整理 %d 条样本生成进化提案（发现 %d 条硬红线冲突，已自动拦停等待人工核对后再决定是否同意！）", prop.SampleCount, len(prop.ConflictWarnings))
		} else {
			l.bot.Log("ok", "🧠 已整理 %d 条样本生成自我进化提案（%s），请审核同意后同步入库！", prop.SampleCount, prop.Summary)
		}
	}
	l.broadcastUpdate()
	return prop, nil
}

// convertLearnedToConfigItems converts AI-distilled Q&As and group briefings into deduplicable Config items,
// strictly filtering out noisy/PII/non-reusable Q&As via the v2.1.0 purifier guards.
func convertLearnedToConfigItems(qas []LearnedQAItem, briefings []LearnedBriefingCandidate) ([]QuickQAItem, []DailyBriefingItem) {
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	todayStr := time.Now().Format("2006-01-02")
	var outQAs []QuickQAItem
	for _, qa := range qas {
		q := strings.TrimSpace(qa.Question)
		a := strings.TrimSpace(qa.Answer)
		if q == "" || a == "" || len([]rune(q)) < 4 || len([]rune(a)) < 6 {
			continue
		}
		if isNoisyQuestionText(q) || isNoisyOptionText(a) {
			continue
		}
		id := "qa_auto_" + shortSHA256([]byte(q+"|"+a))[:8]
		outQAs = append(outQAs, QuickQAItem{
			ID:        id,
			Question:  truncateRunes(q, 180),
			Answer:    truncateRunes(a, 1200),
			UpdatedAt: nowStr,
		})
	}
	var outBriefs []DailyBriefingItem
	for _, bc := range briefings {
		title := strings.TrimSpace(bc.Title)
		var pts []string
		for _, pt := range bc.KeyPoints {
			if p := strings.TrimSpace(pt); p != "" {
				pts = append(pts, truncateRunes(p, 260))
			}
		}
		if title == "" && len(pts) == 0 {
			continue
		}
		if title == "" {
			title = truncateRunes(pts[0], 40)
		}
		dt := strings.TrimSpace(bc.Date)
		if dt == "" {
			dt = todayStr
		}
		id := "brief_auto_" + strings.ReplaceAll(dt, "-", "") + "_" + shortSHA256([]byte(dt+"|"+title))[:6]
		outBriefs = append(outBriefs, DailyBriefingItem{
			ID:        id,
			Date:      dt,
			Title:     truncateRunes(title, 120),
			Speaker:   truncateRunes(strings.TrimSpace(bc.Speaker), 40),
			KeyPoints: pts,
			UpdatedAt: nowStr,
		})
	}
	return outQAs, outBriefs
}

func renderKnowledgeQAMarkdown(qas []QuickQAItem) string {
	var sb strings.Builder
	sb.WriteString("# AutoChat 通用业务知识点与标准 Q&A 分类库\n")
	sb.WriteString(fmt.Sprintf("> 自动更新：%s · 共 %d 条（已去人名/去隐私净化）\n\n", time.Now().Format("2006-01-02 15:04:05"), len(qas)))
	for i, qa := range qas {
		if strings.TrimSpace(qa.Question) == "" || strings.TrimSpace(qa.Answer) == "" {
			continue
		}
		sb.WriteString(fmt.Sprintf("### %d. %s\n", i+1, strings.TrimSpace(qa.Question)))
		sb.WriteString(strings.TrimSpace(qa.Answer) + "\n\n")
	}
	return sb.String()
}

func renderScenePlaybooksMarkdown(pbSnap PlaybookBankSnapshot) string {
	var sb strings.Builder
	sb.WriteString("# AutoChat 场景解答话术库（净化版）\n")
	sb.WriteString(fmt.Sprintf("> 自动更新：%s · 共 %d 个场景 · 已毕业 %d 个 · 真实人工点选 %d 次\n\n",
		time.Now().Format("2006-01-02 15:04:05"), pbSnap.TotalScenes, pbSnap.GraduatedScenes, pbSnap.TotalHumanPicks))
	for i, sc := range pbSnap.Scenes {
		sb.WriteString(fmt.Sprintf("### %d. %s\n", i+1, strings.TrimSpace(sc.Title)))
		if len(sc.Keywords) > 0 {
			sb.WriteString("- 关键词：" + strings.Join(sc.Keywords, " / ") + "\n")
		}
		for j, opt := range sc.Options {
			if j >= 5 {
				break
			}
			txt := strings.TrimSpace(strings.Join(opt.Segments, " / "))
			if txt == "" {
				continue
			}
			sb.WriteString(fmt.Sprintf("- 候选话术 %d（人工点选 %d 次 · 静默观察 %d 次）：%s\n", j+1, opt.PickCount, opt.ObservedCount, txt))
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

func (l *LearningService) syncLearnedToVaultAndCloud(ctx context.Context, cfg Config, prop *LearningProposal) {
	learnedAll := LoadLearnedMemory(l.appDir)
	l.mu.Lock()
	vault := l.vault
	pb := l.playbook
	onSynced := l.onSyncedConfig
	l.mu.Unlock()

	var pbSnap *PlaybookBankSnapshot
	if pb != nil {
		s := pb.Snapshot(cfg)
		pbSnap = &s
	}

	// Track 2: Write categorized knowledge files + ALL_KNOWLEDGE_DOC.md into Vault offline cache & queue
	if vault != nil {
		if learnedAll != "" {
			if err := vault.WriteLocalAndQueue("knowledge/learned_memory.md", []byte(learnedAll+"\n"), "knowledge: update learned_memory.md"); err == nil && prop != nil {
				prop.VaultSynced = true
			}
		}
		if prop != nil && len(prop.StyleOptimizations) > 0 {
			var sb strings.Builder
			sb.WriteString("# AutoChat AI 自我进化优化准则\n\n")
			sb.WriteString(fmt.Sprintf("> 更新时间：%s\n\n", time.Now().Format("2006-01-02 15:04:05")))
			for _, r := range prop.StyleOptimizations {
				if rt := strings.TrimSpace(r); rt != "" {
					sb.WriteString("- " + rt + "\n")
				}
			}
			_ = vault.WriteLocalAndQueue("knowledge/style_rules.md", []byte(sb.String()), "knowledge: update style_rules.md")
		}
		if prop != nil {
			for _, pu := range prop.ProfileUpdates {
				if strings.TrimSpace(pu.ContactName) == "" {
					continue
				}
				h8 := shortSHA256([]byte("profile:" + strings.TrimSpace(pu.ContactName)))[:8]
				body := fmt.Sprintf("# 客户进展档案：%s\n> 更新时间：%s\n\n- 最新状态：%s\n- 应对要点：%s\n",
					strings.TrimSpace(pu.ContactName), time.Now().Format("2006-01-02 15:04:05"), strings.TrimSpace(pu.Progress), strings.TrimSpace(pu.NextStrategy))
				_ = vault.WriteLocalAndQueue("knowledge/customer_profiles/profile_"+h8+".md", []byte(body), "knowledge: update customer profile "+h8)
			}
			for _, bc := range prop.BriefingCandidates {
				title := strings.TrimSpace(bc.Title)
				if title == "" && len(bc.KeyPoints) == 0 {
					continue
				}
				dt := strings.TrimSpace(bc.Date)
				if dt == "" {
					dt = time.Now().Format("2006-01-02")
				}
				safeDate := strings.Map(func(r rune) rune {
					if (r >= '0' && r <= '9') || r == '-' {
						return r
					}
					return -1
				}, dt)
				if safeDate == "" {
					safeDate = time.Now().Format("2006-01-02")
				}
				h6 := shortSHA256([]byte(safeDate + "|" + title))[:6]
				var bsb strings.Builder
				bsb.WriteString(fmt.Sprintf("# %s · %s\n", safeDate, title))
				if spk := strings.TrimSpace(bc.Speaker); spk != "" {
					bsb.WriteString(fmt.Sprintf("> 发言人：%s · 归档时间：%s\n\n", spk, time.Now().Format("2006-01-02 15:04:05")))
				}
				for _, pt := range bc.KeyPoints {
					if p := strings.TrimSpace(pt); p != "" {
						bsb.WriteString("- " + p + "\n")
					}
				}
				_ = vault.WriteLocalAndQueue("knowledge/briefings/"+safeDate+"_"+h6+".md", []byte(bsb.String()), "knowledge: archive briefing "+safeDate)
			}
		}
		if len(cfg.AIReplyQuickQAs) > 0 {
			_ = vault.WriteLocalAndQueue("knowledge/knowledge_qa.md", []byte(renderKnowledgeQAMarkdown(cfg.AIReplyQuickQAs)), "knowledge: update knowledge_qa.md")
		}
		if pbSnap != nil && len(pbSnap.Scenes) > 0 {
			_ = vault.WriteLocalAndQueue("knowledge/scene_playbooks.md", []byte(renderScenePlaybooksMarkdown(*pbSnap)), "knowledge: update scene_playbooks.md")
		}
		if masterDoc := BuildMasterKnowledgeDoc(l.appDir, cfg, pbSnap); strings.TrimSpace(masterDoc) != "" {
			if err := vault.WriteLocalAndQueue("knowledge/ALL_KNOWLEDGE_DOC.md", []byte(masterDoc), "knowledge: update ALL_KNOWLEDGE_DOC.md"); err == nil && prop != nil {
				prop.VaultSynced = true
			}
		}
	}

	// Track 3: SERVER-FIRST BACKUP — immediately sync full knowledge bundle to AutoChat Cloud Server
	// (which saves Q&As/Briefings/Redlines/LearnedMemory/Playbook/MasterDoc AND SSH-mirrors to GitHub!)
	if strings.TrimSpace(cfg.SyncServerURL) != "" {
		mergedCfg, _, err := SyncKnowledgeServerFirst(ctx, l.appDir, cfg, pb, false)
		if err != nil {
			if prop != nil {
				prop.CloudSynced = false
				prop.CloudSyncError = err.Error()
			}
		} else {
			if prop != nil {
				prop.CloudSynced = true
				prop.CloudSyncError = ""
			}
			if onSynced != nil {
				onSynced(mergedCfg)
			}
		}
	}

	// Wake Vault uploader immediately so newly generated categorized files & transcripts upload right away
	if vault != nil && cfg.AIReplyVaultAutoUpload {
		select {
		case vault.flushNotify <- struct{}{}:
		default:
		}
	}
}

// ApproveProposal commits a human-approved (optionally edited) proposal via 4-track persistence.
func (l *LearningService) ApproveProposal(ctx context.Context, cfg Config, proposalID, editedMarkdown string) (LearningProposal, MemoryMeta, error) {
	return l.approveProposalInternal(ctx, cfg, proposalID, editedMarkdown, false)
}

// approveProposalInternal commits an approved or zero-conflict auto-published proposal via 4-track persistence:
// Local memory_learned.md (+ ContactNotes + QuickQAs + DailyBriefings + clean Playbook options)
// -> Categorized Vault Docs (incl. ALL_KNOWLEDGE_DOC.md) -> Server-First Backup -> Optional Google Docs Apps Script.
func (l *LearningService) approveProposalInternal(ctx context.Context, cfg Config, proposalID, editedMarkdown string, autoPublished bool) (LearningProposal, MemoryMeta, error) {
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
	onApply := l.onKnowledgeApplied
	pb := l.playbook
	l.mu.Unlock()

	md := strings.TrimSpace(editedMarkdown)
	if md == "" {
		md = strings.TrimSpace(prop.Markdown)
	}
	if md == "" {
		return prop, MemoryMeta{}, errors.New("学习归档内容不能为空")
	}
	prop.Markdown = md

	// Track 1: Local memory_learned.md (with proposal anchor for 1-click revert) + ContactNotes
	meta, err := AppendLearnedMemoryWithID(l.appDir, prop.ID, prop.Heading, prop.Markdown)
	if err != nil {
		return prop, meta, fmt.Errorf("写入本地增量记忆失败: %w", err)
	}
	for _, pu := range prop.ProfileUpdates {
		if strings.TrimSpace(pu.ContactName) != "" && strings.TrimSpace(pu.Progress) != "" {
			AppendContactNote(l.appDir, "learned:"+strings.TrimSpace(pu.ContactName), strings.TrimSpace(pu.ContactName), ContactNoteEntry{
				CustomerMsg:   "【静默进化归档】",
				IntentSummary: truncateRunes(pu.Progress, 80),
				ReplySummary:  truncateRunes(pu.NextStrategy, 80),
				MatchedTarget: pu.ContactName,
			})
		}
	}

	// Auto-merge zero-conflict purified KnowledgeQAs & BriefingCandidates into live Config (cap 50 Q&As / 30 Briefings)
	if cfg.AIReplyLearnAutoSyncQAs && (len(prop.KnowledgeQAs) > 0 || len(prop.BriefingCandidates) > 0) {
		newQAs, newBriefs := convertLearnedToConfigItems(prop.KnowledgeQAs, prop.BriefingCandidates)
		if len(newQAs) > 0 || len(newBriefs) > 0 {
			if onApply != nil {
				cfg = onApply(newQAs, newBriefs)
				cfg.Normalize()
			} else {
				if len(newQAs) > 0 {
					cfg.AIReplyQuickQAs = MergeQuickQAs(cfg.AIReplyQuickQAs, newQAs, 50)
				}
				if len(newBriefs) > 0 {
					cfg.AIReplyDailyBriefings = MergeDailyBriefings(cfg.AIReplyDailyBriefings, newBriefs, 30)
				}
				cfg.Normalize()
			}
			if l.bot != nil {
				l.bot.Log("ok", "📚 已自动去重合并新知识点 Q&A %d 条、群讲话 %d 场（当前共 %d 条 Q&A）", len(newQAs), len(newBriefs), len(cfg.AIReplyQuickQAs))
			}
		}
	}

	// Promote approved AI-distilled PlaybookExamples into PlaybookBanditStore as clean observed options (PickCount=0 until human clicks!)
	if pb != nil && len(prop.PlaybookExamples) > 0 {
		promoted := 0
		for _, ex := range prop.PlaybookExamples {
			if _, ok := pb.RecordCuratedObservedExample(ex.Scenario, ex.Scenario, ex.Reply, nil); ok {
				promoted++
			}
		}
		if promoted > 0 && l.bot != nil {
			l.bot.Log("ok", "📚 已将进化提案中 %d 条干净实战话术同步注入候选选项库（仅计静默观察，待人工点选确认后计入毕业）", promoted)
			l.bot.broadcast("ai_playbook", pb.Snapshot(cfg))
		}
	}

	prop.ApprovedAt = time.Now().Format("2006-01-02 15:04:05")
	prop.Status = "approved_local"
	prop.AutoPublished = autoPublished
	prop.Reverted = false
	prop.UploadError = ""

	// Track 2 & 3: Categorized Vault Docs (incl. ALL_KNOWLEDGE_DOC.md) + Server-First Backup -> Cloud SSH GitHub Mirror
	l.syncLearnedToVaultAndCloud(ctx, cfg, &prop)

	// Track 4: Optional Google Docs Apps Script writeback
	uploadURL := EffectiveMemoryUploadURL(cfg)
	modeLabel := "人工同意审核"
	if autoPublished {
		modeLabel = "⚡ 0 红线冲突全自动分类入库"
	}
	if uploadURL != "" {
		if uerr := UploadApprovedMemoryToRemote(ctx, uploadURL, prop.Heading, prop.Markdown); uerr != nil {
			prop.UploadError = uerr.Error()
			if l.bot != nil {
				l.bot.Log("warn", "🧠 %s：已优先同步本地/服务器/私有仓库，但回写 Google 文档暂未成功（可稍后点重传）: %v", modeLabel, uerr)
			}
		} else {
			prop.Status = "uploaded_cloud"
			prop.UploadError = ""
			if l.bot != nil {
				l.bot.Log("ok", "☁️ %s：已全自动四轨同步（本地 + 优先备份服务器 + 私有仓库总文档 + Google 文档）立即生效！", modeLabel)
			}
		}
	} else {
		if l.bot != nil {
			l.bot.Log("ok", "📘 %s：已同步本地、优先备份服务器并生成私有仓库分类总文档（ALL_KNOWLEDGE_DOC.md），仍支持一键撤销回滚！", modeLabel)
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

// ApproveAllPending batch-approves all pending proposals that have ZERO redline conflict warnings.
// Proposals with ConflictWarnings are safely skipped for explicit human review.
func (l *LearningService) ApproveAllPending(ctx context.Context, cfg Config) (approved int, skippedConflicted int, err error) {
	l.mu.Lock()
	var safeIDs []string
	for _, p := range l.proposals {
		if p.Status != "pending_approval" {
			continue
		}
		if len(p.ConflictWarnings) > 0 {
			skippedConflicted++
			continue
		}
		safeIDs = append(safeIDs, p.ID)
	}
	l.mu.Unlock()

	for _, id := range safeIDs {
		if _, _, aerr := l.ApproveProposal(ctx, cfg, id, ""); aerr != nil {
			err = aerr
		} else {
			approved++
		}
	}
	return approved, skippedConflicted, err
}

// RevertProposal cleanly rolls back an already-approved proposal from memory_learned.md and syncs Vault/Cloud.
func (l *LearningService) RevertProposal(ctx context.Context, cfg Config, proposalID string) (LearningProposal, MemoryMeta, error) {
	cfg.Normalize()
	meta, removed, err := RevertLearnedMemoryProposal(l.appDir, proposalID)
	if err != nil {
		return LearningProposal{}, meta, err
	}

	l.mu.Lock()
	var prop LearningProposal
	found := false
	for i := range l.proposals {
		if l.proposals[i].ID == proposalID {
			l.proposals[i].Status = "reverted"
			l.proposals[i].Reverted = true
			prop = l.proposals[i]
			found = true
			break
		}
	}
	if found {
		l.persistProposalsLocked()
	}
	l.mu.Unlock()
	if !found && !removed {
		return LearningProposal{}, meta, errors.New("未找到可撤销的提案记录")
	}

	l.syncLearnedToVaultAndCloud(ctx, cfg, nil)
	if l.bot != nil {
		l.bot.Log("info", "↩️ 已精准撤销回滚学习提案 %s（本地与仓库/云端已同步恢复）", proposalID)
		l.bot.broadcast("ai_memory_update", meta)
	}
	l.broadcastUpdate()
	return prop, meta, nil
}

// PreviewCompaction generates an AI-compacted preview of memory_learned.md without modifying disk yet.
func (l *LearningService) PreviewCompaction(ctx context.Context, cfg Config) (CompactionPreviewResult, error) {
	cfg.Normalize()
	learned := LoadLearnedMemory(l.appDir)
	return CompactLearnedMemoryWithAI(ctx, cfg, learned, cfg.AIReplyHardRedlines)
}

// ApplyCompaction replaces memory_learned.md atomically (saving .bak) after human confirmation and syncs Vault/Cloud.
func (l *LearningService) ApplyCompaction(ctx context.Context, cfg Config, compactedMarkdown string) (MemoryMeta, error) {
	cfg.Normalize()
	md := strings.TrimSpace(compactedMarkdown)
	if md == "" {
		return MemoryMeta{}, errors.New("整合后的记忆正文不能为空")
	}
	meta, err := SaveLearnedMemoryRaw(l.appDir, md)
	if err != nil {
		return meta, err
	}
	l.syncLearnedToVaultAndCloud(ctx, cfg, nil)
	if l.bot != nil {
		l.bot.Log("ok", "✨ 已应用进化记忆瘦身整合（保留 .bak 备份，当前增量 %d 字并已同步仓库/云端）", len([]rune(md)))
		l.bot.broadcast("ai_memory_update", meta)
	}
	l.broadcastUpdate()
	return meta, nil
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

// StartScheduler starts the background automatic learning digest loop (default every 15 minutes,
// or early whenever >= 3 new conversation chunks accumulate after 5 minutes).
// If no new samples arrived during the interval, it silently skips (0 tokens used).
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
				elapsed := time.Since(l.lastDigestAt)
				pendingCnt := 0
				for _, s := range l.samples {
					if s.DigestID == "" {
						pendingCnt++
					}
				}
				dueByTime := elapsed >= time.Duration(cfg.AIReplyLearnIntervalMin)*time.Minute
				dueByBatch := pendingCnt >= 3 && elapsed >= 5*time.Minute
				l.mu.Unlock()

				if !cfg.AIReplyLearnEnabled || (!dueByTime && !dueByBatch) {
					continue
				}
				if pendingCnt == 0 {
					l.mu.Lock()
					l.lastDigestAt = time.Now()
					l.mu.Unlock()
					continue
				}
				ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
				_, err := l.DigestPendingSamplesNow(ctx, cfg)
				cancel()
				if err != nil && l.bot != nil {
					l.bot.Log("warn", "🧠 定时整理人工回复学习样本失败: %v", err)
				}
			}
		}
	}()
}
