package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	memoryArchiveFileName = "memory_archive.md"
	memoryLearnedFileName = "memory_learned.md"
	memoryMetaFileName    = "memory_meta.json"
	contactNotesFileName  = "autoreply_notes.json"
	maxMemorySyncBytes    = 2 * 1024 * 1024 // 2 MB cap
	maxNotesPerContact    = 5
	maxTrackedContacts    = 400
)

// MemoryMeta stores non-sensitive summary metadata about the locally persisted memory archive.
type MemoryMeta struct {
	HasContent       bool   `json:"has_content"`
	CharCount        int    `json:"char_count"`
	LearnedCharCount int    `json:"learned_char_count,omitempty"`
	ByteSize         int    `json:"byte_size"`
	SHA256           string `json:"sha256"`
	Source           string `json:"source"`       // "local_edit", "file_upload", "remote_url", "seed"
	SourceURL        string `json:"source_url"`   // normalized or raw sync URL when fetched remotely
	UpdatedAt        string `json:"updated_at"`   // local timestamp string
	LastSyncErr      string `json:"last_sync_err,omitempty"`
}

// ContactNoteEntry captures a lightweight summary of one sent reply for cross-session continuity.
type ContactNoteEntry struct {
	Time          string `json:"time"`
	CustomerMsg   string `json:"customer_msg"`
	IntentSummary string `json:"intent_summary"`
	ReplySummary  string `json:"reply_summary"`
	MatchedTarget string `json:"matched_profile,omitempty"`
}

// ContactMemoryRecord holds the rolling recent 5 interaction notes for a single customer chat.
type ContactMemoryRecord struct {
	ChatID      string             `json:"chat_id"`
	ContactName string             `json:"contact_name"`
	UpdatedAt   string             `json:"updated_at"`
	Notes       []ContactNoteEntry `json:"notes"`
}

var (
	memoryStoreMu  sync.Mutex
	googleDocIDRe  = regexp.MustCompile(`docs\.google\.com/document/(?:u/\d+/)?d/([A-Za-z0-9_-]+)`)
	driveFileIDRe  = regexp.MustCompile(`drive\.google\.com/file/d/([A-Za-z0-9_-]+)`)
	htmlTagCheckRe = regexp.MustCompile(`(?i)^\s*(?:<!doctype\s+html|<html\b|<head\b|<body\b)`)
)

func MemoryArchivePath(appDir string) string {
	return filepath.Join(appDir, memoryArchiveFileName)
}

func LearnedMemoryPath(appDir string) string {
	return filepath.Join(appDir, memoryLearnedFileName)
}

func MemoryMetaPath(appDir string) string {
	return filepath.Join(appDir, memoryMetaFileName)
}

func ContactNotesPath(appDir string) string {
	return filepath.Join(appDir, contactNotesFileName)
}

func shortSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func atomicWritePrivateFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// LoadMemoryArchive reads the local memory archive and reconciles its metadata.
func LoadMemoryArchive(appDir string) (string, MemoryMeta) {
	memoryStoreMu.Lock()
	defer memoryStoreMu.Unlock()

	var meta MemoryMeta
	if rawMeta, err := os.ReadFile(MemoryMetaPath(appDir)); err == nil {
		_ = json.Unmarshal(rawMeta, &meta)
	}
	if rawLearned, lerr := os.ReadFile(LearnedMemoryPath(appDir)); lerr == nil {
		meta.LearnedCharCount = len([]rune(strings.TrimSpace(string(rawLearned))))
	} else {
		meta.LearnedCharCount = 0
	}
	raw, err := os.ReadFile(MemoryArchivePath(appDir))
	if err != nil {
		meta.HasContent = meta.LearnedCharCount > 0
		meta.CharCount = 0
		meta.ByteSize = 0
		meta.SHA256 = ""
		return "", meta
	}
	text := strings.TrimSpace(string(raw))
	meta.HasContent = text != "" || meta.LearnedCharCount > 0
	meta.CharCount = len([]rune(text))
	meta.ByteSize = len(raw)
	meta.SHA256 = shortSHA256(raw)
	if meta.UpdatedAt == "" {
		if st, serr := os.Stat(MemoryArchivePath(appDir)); serr == nil {
			meta.UpdatedAt = st.ModTime().Format("2006-01-02 15:04:05")
		}
	}
	if meta.Source == "" && meta.HasContent {
		meta.Source = "local_file"
	}
	return text, meta
}

// SaveMemoryArchive atomically writes the memory archive locally with 0600 permissions.
func SaveMemoryArchive(appDir, content, source, sourceURL string) (MemoryMeta, bool, error) {
	memoryStoreMu.Lock()
	defer memoryStoreMu.Unlock()

	cleaned := strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
	if cleaned == "" {
		return MemoryMeta{}, false, errors.New("记忆档案内容不能为空")
	}
	if len(cleaned) > maxMemorySyncBytes {
		return MemoryMeta{}, false, fmt.Errorf("记忆档案超过最大 2MB 限制（当前 %d 字节）", len(cleaned))
	}

	raw := []byte(cleaned + "\n")
	newHash := shortSHA256(raw)

	var prevMeta MemoryMeta
	if rawMeta, err := os.ReadFile(MemoryMetaPath(appDir)); err == nil {
		_ = json.Unmarshal(rawMeta, &prevMeta)
	}
	changed := prevMeta.SHA256 != newHash
	if _, err := os.Stat(MemoryArchivePath(appDir)); err != nil {
		changed = true
	}

	if err := atomicWritePrivateFile(MemoryArchivePath(appDir), raw); err != nil {
		return MemoryMeta{}, false, err
	}
	meta := MemoryMeta{
		HasContent:  true,
		CharCount:   len([]rune(cleaned)),
		ByteSize:    len(raw),
		SHA256:      newHash,
		Source:      source,
		SourceURL:   strings.TrimSpace(sourceURL),
		UpdatedAt:   time.Now().Format("2006-01-02 15:04:05"),
		LastSyncErr: "",
	}
	if b, err := json.MarshalIndent(meta, "", "  "); err == nil {
		_ = atomicWritePrivateFile(MemoryMetaPath(appDir), b)
	}
	return meta, changed, nil
}

func recordMemorySyncError(appDir, errMsg string) MemoryMeta {
	_, meta := LoadMemoryArchive(appDir)
	memoryStoreMu.Lock()
	defer memoryStoreMu.Unlock()
	meta.LastSyncErr = strings.TrimSpace(errMsg)
	if b, err := json.MarshalIndent(meta, "", "  "); err == nil {
		_ = atomicWritePrivateFile(MemoryMetaPath(appDir), b)
	}
	return meta
}

// NormalizeGoogleDocsSyncURL turns standard Google Docs share/edit links into plain-text export URLs
// while keeping Google Apps Script Web App links and direct Markdown/TXT URLs intact.
func NormalizeGoogleDocsSyncURL(rawURL string) string {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return ""
	}
	if m := googleDocIDRe.FindStringSubmatch(u); len(m) == 2 {
		// Already an export URL with format specified? Keep it.
		if strings.Contains(u, "/export") && strings.Contains(u, "format=") {
			return u
		}
		return "https://docs.google.com/document/d/" + m[1] + "/export?format=txt"
	}
	if m := driveFileIDRe.FindStringSubmatch(u); len(m) == 2 {
		return "https://drive.google.com/uc?export=download&id=" + m[1]
	}
	return u
}

// SyncMemoryFromURL fetches the latest memory document from Google Docs export URL,
// private Google Apps Script Web App URL, or raw HTTPS URL, rejecting HTML login pages.
func SyncMemoryFromURL(ctx context.Context, appDir, rawURL string) (MemoryMeta, bool, error) {
	fetchURL := NormalizeGoogleDocsSyncURL(rawURL)
	if fetchURL == "" {
		return MemoryMeta{}, false, errors.New("请先填写 Google 文档链接、私有 Apps Script 同步链接或直链地址")
	}
	parsed, err := url.Parse(fetchURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return MemoryMeta{}, false, errors.New("同步链接格式无效，仅支持 http:// 或 https:// 地址")
	}

	reqCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, fetchURL, nil)
	if err != nil {
		return MemoryMeta{}, false, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/plain, text/markdown, application/json;q=0.8, */*;q=0.5")

	client := &http.Client{Timeout: 25 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		meta := recordMemorySyncError(appDir, "网络拉取失败: "+err.Error())
		return meta, false, fmt.Errorf("拉取云端记忆档案失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMemorySyncBytes+1))
	if err != nil {
		meta := recordMemorySyncError(appDir, "读取响应失败: "+err.Error())
		return meta, false, fmt.Errorf("读取云端档案失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := fmt.Sprintf("远端返回 HTTP %d（若为 Google 文档请检查是否开启「知道链接的人可查看」，或使用私有 Apps Script 同步地址）", resp.StatusCode)
		meta := recordMemorySyncError(appDir, msg)
		return meta, false, errors.New(msg)
	}
	if len(body) > maxMemorySyncBytes {
		msg := "远端文档超过 2MB 大小上限，已拒绝覆盖本地档案"
		meta := recordMemorySyncError(appDir, msg)
		return meta, false, errors.New(msg)
	}

	// Support JSON wrapper from Google Apps Script: {"ok":true,"content":"..."} or {"text":"..."}
	text := strings.TrimPrefix(string(body), "\xef\xbb\xbf")
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		var payload struct {
			OK      *bool  `json:"ok"`
			Content string `json:"content"`
			Text    string `json:"text"`
			Error   string `json:"error"`
		}
		if json.Unmarshal([]byte(trimmed), &payload) == nil {
			if payload.OK != nil && !*payload.OK {
				msg := "同步接口返回失败: " + strings.TrimSpace(payload.Error)
				meta := recordMemorySyncError(appDir, msg)
				return meta, false, errors.New(msg)
			}
			if strings.TrimSpace(payload.Content) != "" {
				trimmed = strings.TrimSpace(payload.Content)
			} else if strings.TrimSpace(payload.Text) != "" {
				trimmed = strings.TrimSpace(payload.Text)
			}
		}
	}

	// Reject Google Sign-In / HTML error pages so existing local memory is never wiped!
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/html") || htmlTagCheckRe.MatchString(trimmed) ||
		strings.Contains(strings.ToLower(trimmed), "accounts.google.com/servicelogin") ||
		strings.Contains(strings.ToLower(trimmed), "<title>google docs") {
		msg := "检测到远端返回了网页/Google 登录页（未开放只读权限），已拒绝覆盖本地档案；请将文档设为「知道链接的人可查看」或配置私有 Apps Script 接口"
		meta := recordMemorySyncError(appDir, msg)
		return meta, false, errors.New(msg)
	}
	if len([]rune(trimmed)) < 20 {
		msg := "远端拉取内容过短（不足 20 字），已拒绝覆盖本地档案"
		meta := recordMemorySyncError(appDir, msg)
		return meta, false, errors.New(msg)
	}

	return SaveMemoryArchive(appDir, trimmed, "remote_url", rawURL)
}

// BuildEffectiveMemoryPrompt prepares the memory archive for the LLM system prompt.
// Normal archives (< 48,000 runes) are injected 100% verbatim; huge archives are smartly budgeted.
func BuildEffectiveMemoryPrompt(fullText, contactName string, maxRunes int) string {
	text := strings.TrimSpace(fullText)
	if text == "" {
		return ""
	}
	if maxRunes <= 0 {
		maxRunes = 48000
	}
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	// Preserve opening (role & profiles) and closing (style & core playbook) when oversized.
	headLen := maxRunes * 6 / 10
	tailLen := maxRunes - headLen - 40
	if tailLen < 1000 {
		return string(runes[:maxRunes])
	}
	return string(runes[:headLen]) + "\n\n...(档案过长，已自动保留首尾核心规则与风格部分)...\n\n" + string(runes[len(runes)-tailLen:])
}

// LoadLearnedMemory reads the human-approved incremental learning archive (memory_learned.md).
func LoadLearnedMemory(appDir string) string {
	memoryStoreMu.Lock()
	defer memoryStoreMu.Unlock()
	raw, err := os.ReadFile(LearnedMemoryPath(appDir))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// AppendLearnedMemory atomically appends a human-approved learning section to memory_learned.md (0600).
// Keeping approved addenda in memory_learned.md guarantees read-only Google Docs sync never wipes them.
func AppendLearnedMemory(appDir, heading, markdown string) (MemoryMeta, error) {
	md := strings.TrimSpace(strings.ReplaceAll(markdown, "\r\n", "\n"))
	if md == "" {
		return MemoryMeta{}, errors.New("学习增量内容不能为空")
	}
	hd := strings.TrimSpace(heading)
	if hd == "" {
		hd = "### 人工审核归档（" + time.Now().Format("2006-01-02 15:04") + "）"
	} else if !strings.HasPrefix(hd, "#") {
		hd = "### " + hd
	}

	memoryStoreMu.Lock()
	existing := ""
	if raw, err := os.ReadFile(LearnedMemoryPath(appDir)); err == nil {
		existing = strings.TrimSpace(string(raw))
	}
	var sb strings.Builder
	if existing != "" {
		sb.WriteString(existing)
		sb.WriteString("\n\n")
	}
	sb.WriteString(hd)
	sb.WriteString("\n\n")
	sb.WriteString(md)
	sb.WriteString("\n")
	if err := atomicWritePrivateFile(LearnedMemoryPath(appDir), []byte(sb.String())); err != nil {
		memoryStoreMu.Unlock()
		return MemoryMeta{}, err
	}
	memoryStoreMu.Unlock()

	_, meta := LoadMemoryArchive(appDir)
	return meta, nil
}

// LoadCombinedMemoryArchive returns the base V3 memory archive merged with human-approved learned addenda.
func LoadCombinedMemoryArchive(appDir string) (string, MemoryMeta) {
	base, meta := LoadMemoryArchive(appDir)
	learned := LoadLearnedMemory(appDir)
	if learned == "" {
		return base, meta
	}
	if base == "" {
		return learned, meta
	}
	return base + "\n\n## 【人工审核通过的最新实战学习增量（最高优先级对齐）】\n\n" + learned, meta
}

// FormatQuickQAsMarkdown renders user-authored QuickQAItem pairs as atomic high-priority Markdown chunks.
// Each Q&A stays under one H3 heading without "- **" bullet prefixes so question and answer never split apart.
func FormatQuickQAsMarkdown(items []QuickQAItem) string {
	if len(items) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("## 【快捷标准 Q&A（最高优先级问答库）】\n\n")
	idx := 0
	for _, qa := range items {
		q := strings.TrimSpace(strings.ReplaceAll(qa.Question, "\r\n", "\n"))
		a := strings.TrimSpace(strings.ReplaceAll(qa.Answer, "\r\n", "\n"))
		if q == "" || a == "" {
			continue
		}
		idx++
		headTitle := strings.ReplaceAll(q, "\n", " ")
		headTitle = strings.Join(strings.Fields(headTitle), " ")
		headTitle = truncateRunes(headTitle, 36)
		sb.WriteString(fmt.Sprintf("### 快捷问答 #%d：%s\n", idx, headTitle))
		sb.WriteString("客户常见提问：" + q + "\n")
		sb.WriteString("标准回答：" + a + "\n\n")
	}
	if idx == 0 {
		return ""
	}
	return strings.TrimSpace(sb.String())
}

// MergeMemoryWithQuickQAs appends formatted Quick Q&As to an existing memory archive string.
func MergeMemoryWithQuickQAs(base string, qas []QuickQAItem) string {
	qaMd := FormatQuickQAsMarkdown(qas)
	base = strings.TrimSpace(base)
	if qaMd == "" {
		return base
	}
	if base == "" {
		return qaMd
	}
	return base + "\n\n" + qaMd
}

// LoadCombinedMemoryArchiveWithQuickQAs returns base memory + approved learned addenda + configured Quick Q&As.
func LoadCombinedMemoryArchiveWithQuickQAs(appDir string, qas []QuickQAItem) (string, MemoryMeta) {
	combined, meta := LoadCombinedMemoryArchive(appDir)
	merged := MergeMemoryWithQuickQAs(combined, qas)
	if strings.TrimSpace(merged) != "" {
		meta.HasContent = true
	}
	return merged, meta
}

// ExtractMemoryOutline returns a compact heading outline of the archive for the hourly learning prompt.
func ExtractMemoryOutline(fullText string) string {
	lines := strings.Split(strings.ReplaceAll(fullText, "\r\n", "\n"), "\n")
	out := make([]string, 0, 32)
	for _, l := range lines {
		s := strings.TrimSpace(l)
		if strings.HasPrefix(s, "#") || strings.HasPrefix(s, "- **对象") {
			out = append(out, truncateRunes(s, 80))
			if len(out) >= 32 {
				break
			}
		}
	}
	return strings.Join(out, "\n")
}

// EffectiveMemoryUploadURL returns the configured upload webhook / Apps Script URL.
// If AIReplyMemoryUploadURL is blank but AIReplyMemorySyncURL is a Google Apps Script Web App (/macros/.../exec),
// it automatically reuses the same URL so users only paste it once.
func EffectiveMemoryUploadURL(cfg Config) string {
	if u := strings.TrimSpace(cfg.AIReplyMemoryUploadURL); u != "" {
		return u
	}
	syncU := strings.TrimSpace(cfg.AIReplyMemorySyncURL)
	low := strings.ToLower(syncU)
	if strings.Contains(low, "script.google.com/macros/") || strings.Contains(low, "/exec") {
		return syncU
	}
	return ""
}

// UploadApprovedMemoryToRemote POSTs a human-approved learning section to a bidirectional Google Apps Script
// Web App (doPost) or compatible archive webhook. It rejects HTML sign-in pages and validates JSON responses.
func UploadApprovedMemoryToRemote(ctx context.Context, uploadURL, heading, markdown string) error {
	target := strings.TrimSpace(uploadURL)
	if target == "" {
		return errors.New("未配置远端档案回写地址")
	}
	parsed, err := url.Parse(target)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return errors.New("远端档案回写地址格式无效")
	}
	token := parsed.Query().Get("token")
	payload := map[string]any{
		"action":   "append",
		"token":    token,
		"heading":  strings.TrimSpace(heading),
		"markdown": strings.TrimSpace(markdown),
		"time":     time.Now().Format("2006-01-02 15:04:05"),
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	reqCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, target, bytes.NewReader(rawBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Accept", "application/json, text/plain, */*")

	client := &http.Client{Timeout: 25 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("上传远端档案网络异常: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return err
	}
	trimmed := strings.TrimSpace(strings.TrimPrefix(string(body), "\xef\xbb\xbf"))
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "text/html") || htmlTagCheckRe.MatchString(trimmed) ||
		strings.Contains(strings.ToLower(trimmed), "accounts.google.com/servicelogin") {
		return errors.New("远端返回了登录网页，请确认 Google Apps Script 已部署为 Web 应用且包含 doPost 函数")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("远端档案接口返回 HTTP %d: %s", resp.StatusCode, truncateRunes(trimmed, 160))
	}
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		var res struct {
			OK    *bool  `json:"ok"`
			Error string `json:"error"`
		}
		if json.Unmarshal([]byte(trimmed), &res) == nil && res.OK != nil && !*res.OK {
			return fmt.Errorf("远端档案回写被拒绝: %s", strings.TrimSpace(res.Error))
		}
	}
	return nil
}

// ---- Lightweight Per-Contact Rolling Interaction Notes (local private storage only) ----

func loadContactNotesMapLocked(appDir string) map[string]ContactMemoryRecord {
	out := make(map[string]ContactMemoryRecord)
	raw, err := os.ReadFile(ContactNotesPath(appDir))
	if err != nil {
		return out
	}
	_ = json.Unmarshal(raw, &out)
	return out
}

func saveContactNotesMapLocked(appDir string, m map[string]ContactMemoryRecord) error {
	// Cap total tracked contacts to prevent unbounded disk growth
	if len(m) > maxTrackedContacts {
		type kv struct {
			k string
			t string
		}
		arr := make([]kv, 0, len(m))
		for k, v := range m {
			arr = append(arr, kv{k: k, t: v.UpdatedAt})
		}
		sort.Slice(arr, func(i, j int) bool { return arr[i].t > arr[j].t })
		kept := make(map[string]ContactMemoryRecord, maxTrackedContacts)
		for i := 0; i < maxTrackedContacts && i < len(arr); i++ {
			kept[arr[i].k] = m[arr[i].k]
		}
		m = kept
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return atomicWritePrivateFile(ContactNotesPath(appDir), b)
}

// AppendContactNote stores one rolling summary (max 5 per contact) in local autoreply_notes.json.
func AppendContactNote(appDir, chatID, contactName string, entry ContactNoteEntry) {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return
	}
	memoryStoreMu.Lock()
	defer memoryStoreMu.Unlock()

	m := loadContactNotesMapLocked(appDir)
	rec := m[chatID]
	rec.ChatID = chatID
	if strings.TrimSpace(contactName) != "" {
		rec.ContactName = strings.TrimSpace(contactName)
	}
	if entry.Time == "" {
		entry.Time = time.Now().Format("2006-01-02 15:04")
	}
	rec.UpdatedAt = time.Now().Format("2006-01-02 15:04:05")
	rec.Notes = append(rec.Notes, entry)
	if len(rec.Notes) > maxNotesPerContact {
		rec.Notes = rec.Notes[len(rec.Notes)-maxNotesPerContact:]
	}
	m[chatID] = rec
	_ = saveContactNotesMapLocked(appDir, m)
}

// GetContactNotes returns the recent local interaction notes for one customer.
func GetContactNotes(appDir, chatID string) []ContactNoteEntry {
	memoryStoreMu.Lock()
	defer memoryStoreMu.Unlock()
	m := loadContactNotesMapLocked(appDir)
	rec, ok := m[strings.TrimSpace(chatID)]
	if !ok || len(rec.Notes) == 0 {
		return nil
	}
	out := make([]ContactNoteEntry, len(rec.Notes))
	copy(out, rec.Notes)
	return out
}

// ExportAllContactNotesMarkdown formats all local per-contact notes as clean Markdown
// so the user can copy-paste recent progress back into their master Google Doc V3 anytime.
func ExportAllContactNotesMarkdown(appDir string) (string, int) {
	memoryStoreMu.Lock()
	defer memoryStoreMu.Unlock()
	m := loadContactNotesMapLocked(appDir)
	if len(m) == 0 {
		return "", 0
	}
	records := make([]ContactMemoryRecord, 0, len(m))
	for _, r := range m {
		if len(r.Notes) > 0 {
			records = append(records, r)
		}
	}
	sort.Slice(records, func(i, j int) bool { return records[i].UpdatedAt > records[j].UpdatedAt })

	var sb strings.Builder
	sb.WriteString("### 近期自动回复单客交互摘要（可复制到记忆档案 V3）\n\n")
	totalNotes := 0
	for _, r := range records {
		sb.WriteString(fmt.Sprintf("- **%s**（最近更新：%s）\n", r.ContactName, r.UpdatedAt))
		for _, n := range r.Notes {
			totalNotes++
			sb.WriteString(fmt.Sprintf("  - **%s**：客户说「%s」｜意图：%s｜我方回复：%s\n",
				n.Time, truncateRunes(n.CustomerMsg, 48), truncateRunes(n.IntentSummary, 48), truncateRunes(n.ReplySummary, 64)))
		}
	}
	return sb.String(), totalNotes
}

func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// ---- Local Sub-Millisecond Markdown Scenario Precision Retrieval Engine (v1.5.4) ----

// MemoryChunk represents one semantically meaningful section, scenario entry, table, or profile
// parsed from the local Markdown memory archive.
type MemoryChunk struct {
	SectionPath string `json:"section_path"`
	Title       string `json:"title"`
	Content     string `json:"content"`
	Kind        string `json:"kind"` // "learned" | "playbook" | "rule" | "profile" | "log" | "general"
}

// RetrievedMemoryChunk pairs a matched archive chunk with its retrieval relevance score.
type RetrievedMemoryChunk struct {
	Chunk MemoryChunk `json:"chunk"`
	Score float64     `json:"score"`
}

var (
	mdHeadingRe         = regexp.MustCompile(`^(#{1,4})\s+(.+?)\s*$`)
	mdBoldBulletRe      = regexp.MustCompile(`^(?:[-*•]|\d+[.)、])\s+\*\*([^*]{2,48})\*\*(.*)$`)
	mdDividerOnlyRe     = regexp.MustCompile(`^[-=*_\s]{3,}$`)
	mdTableSepRe        = regexp.MustCompile(`^\|?[\s:|-]+\|[\s:|-]*$`)
	mdProfileItemHeadRe = regexp.MustCompile(`对象[一二三四五六七八九十百0-9]*[：:]`)
)

func cleanMarkdownHeading(s string) string {
	s = strings.TrimSpace(s)
	// Unescape common Google Docs Markdown export backslash escapes (e.g. "5\.", "\+", "\=")
	replacer := strings.NewReplacer(`\.`, ".", `\+`, "+", `\=`, "=", `\-`, "-", `\(`, "(", `\)`, ")", `\_`, "_")
	s = replacer.Replace(s)
	s = strings.TrimRight(s, "#：:")
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "`", "")
	return strings.TrimSpace(s)
}

func buildChunkSectionPath(headings [4]string, leafTitle string) string {
	parts := make([]string, 0, 4)
	for i, h := range headings {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		// Skip top-level H1 document title when deeper sub-headings or leaf title exist
		if i == 0 && (strings.TrimSpace(headings[1]) != "" || strings.TrimSpace(headings[2]) != "" || strings.TrimSpace(leafTitle) != "") {
			continue
		}
		parts = append(parts, h)
	}
	leafTitle = strings.TrimSpace(leafTitle)
	if leafTitle != "" {
		if len(parts) == 0 || !strings.EqualFold(parts[len(parts)-1], leafTitle) {
			parts = append(parts, leafTitle)
		}
	}
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	if len(parts) == 0 {
		return "通用档案条目"
	}
	return strings.Join(parts, " > ")
}

func classifyMemoryChunkKind(sectionPath, title, content string) string {
	head := strings.ToLower(sectionPath + " " + title)
	switch {
	case containsAnySubstr(head, "快捷标准 q&a", "快捷问答", "标准问答库"):
		return "quick_qa"
	case containsAnySubstr(head, "人工审核", "学习增量", "实战学习", "审核归档"):
		return "learned"
	case containsAnySubstr(head, "更新记录", "协作与更新", "版本记录", "修改日志", "修订记录", "变更记录", "交接记录", "待办清单", "更新日志"):
		return "log"
	case mdProfileItemHeadRe.MatchString(head) || containsAnySubstr(head, "对象档案", "跟进对象", "客户档案", "重点跟进", "重点对象", "个人档案", "联系人档案", "客户画像", "单客"):
		if !containsAnySubstr(head, "话术", "方法", "模板") {
			return "profile"
		}
		return "playbook"
	case containsAnySubstr(head, "话术", "方法", "实战", "应对", "异议", "质疑", "反驳", "拓展", "沟通", "技巧", "模板", "示例", "问答", "faq", "场景", "破冰", "激励", "分享", "发圈", "带团队"):
		return "playbook"
	case containsAnySubstr(head, "规则", "制度", "奖励", "报销", "补贴", "补助", "分润", "返佣", "提现", "充值", "流程", "标准", "政策", "阶梯", "机制", "条件", "待遇", "扶持", "支持", "表"):
		return "rule"
	}
	if strings.Contains(content, "| ---") || strings.Contains(content, "|---") {
		return "rule"
	}
	return "general"
}

func containsAnySubstr(s string, subs ...string) bool {
	for _, sub := range subs {
		if sub != "" && strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// SplitMemoryArchiveChunks parses a Markdown memory archive (including learned addenda)
// into fine-grained scenario, rule, table, and profile chunks with hierarchical breadcrumbs.
func SplitMemoryArchiveChunks(fullText string) []MemoryChunk {
	text := strings.TrimSpace(strings.ReplaceAll(fullText, "\r\n", "\n"))
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")

	var headings [4]string
	var chunks []MemoryChunk

	curLeaf := ""
	var buf []string

	flush := func() {
		body := strings.TrimSpace(strings.Join(buf, "\n"))
		buf = nil
		if body == "" || mdDividerOnlyRe.MatchString(body) {
			curLeaf = ""
			return
		}
		if len([]rune(body)) < 8 {
			curLeaf = ""
			return
		}
		title := curLeaf
		if title == "" {
			for i := 3; i >= 0; i-- {
				if headings[i] != "" {
					title = headings[i]
					break
				}
			}
		}
		secPath := buildChunkSectionPath(headings, title)
		kind := classifyMemoryChunkKind(secPath, title, body)
		chunks = append(chunks, MemoryChunk{
			SectionPath: secPath,
			Title:       title,
			Content:     body,
			Kind:        kind,
		})
		curLeaf = ""
	}

	isTableRow := func(trimmed string) bool {
		return strings.HasPrefix(trimmed, "|") && strings.Count(trimmed, "|") >= 2
	}

	for i := 0; i < len(lines); i++ {
		rawLine := lines[i]
		trimmed := strings.TrimSpace(rawLine)

		// 1) Markdown heading (# / ## / ### / ####)
		if m := mdHeadingRe.FindStringSubmatch(trimmed); len(m) == 3 {
			flush()
			lvl := len(m[1]) - 1
			if lvl < 0 {
				lvl = 0
			}
			if lvl > 3 {
				lvl = 3
			}
			headings[lvl] = cleanMarkdownHeading(m[2])
			for j := lvl + 1; j < 4; j++ {
				headings[j] = ""
			}
			continue
		}

		// 2) Horizontal rule separator
		if mdDividerOnlyRe.MatchString(trimmed) {
			flush()
			continue
		}

		// 3) Markdown table block (split huge tables in groups of 10 rows while preserving header)
		if isTableRow(trimmed) && i+1 < len(lines) && mdTableSepRe.MatchString(strings.TrimSpace(lines[i+1])) {
			flush()
			headerLine := rawLine
			sepLine := lines[i+1]
			i += 2
			var rows []string
			for i < len(lines) && isTableRow(strings.TrimSpace(lines[i])) {
				rows = append(rows, lines[i])
				i++
			}
			i-- // outer loop increments
			if len(rows) == 0 {
				continue
			}
			const rowsPerChunk = 10
			for start := 0; start < len(rows); start += rowsPerChunk {
				end := start + rowsPerChunk
				if end > len(rows) {
					end = len(rows)
				}
				var tb strings.Builder
				tb.WriteString(headerLine)
				tb.WriteString("\n")
				tb.WriteString(sepLine)
				for _, r := range rows[start:end] {
					tb.WriteString("\n")
					tb.WriteString(r)
				}
				buf = []string{tb.String()}
				flush()
			}
			continue
		}

		// 4) Top-level bold scenario/item bullet (no leading indentation):
		// e.g. "- **市场拓展方法**：..." or "1. **常见质疑反驳**：..."
		leadingSpaces := len(rawLine) - len(strings.TrimLeft(rawLine, " \t"))
		if leadingSpaces <= 1 {
			if m := mdBoldBulletRe.FindStringSubmatch(trimmed); len(m) == 3 {
				flush()
				curLeaf = cleanMarkdownHeading(m[1])
				buf = append(buf, rawLine)
				continue
			}
		}

		// 5) Regular content line
		if trimmed == "" {
			if len(buf) > 0 && buf[len(buf)-1] != "" {
				buf = append(buf, "")
			}
			continue
		}
		buf = append(buf, rawLine)
	}
	flush()

	return chunks
}

var commonChineseStopBigrams = map[string]struct{}{
	"的是": {}, "了呢": {}, "了吗": {}, "什么": {}, "怎么": {}, "怎样": {}, "如何": {},
	"这个": {}, "那个": {}, "一下": {}, "可以": {}, "我们": {}, "你们": {}, "他们": {},
	"咱们": {}, "自己": {}, "现在": {}, "就是": {}, "还是": {}, "已经": {}, "因为": {},
	"所以": {}, "如果": {}, "但是": {}, "然后": {}, "没有": {}, "不是": {}, "一个": {},
	"一些": {}, "比较": {}, "非常": {}, "有点": {}, "真的": {}, "确实": {}, "其实": {},
	"应该": {}, "知道": {}, "觉得": {}, "感觉": {}, "今天": {}, "明天": {}, "最近": {},
	"这边": {}, "那边": {}, "哈哈": {}, "好的": {}, "嗯嗯": {}, "谢谢": {}, "您好": {},
	"你好": {}, "请问": {}, "一下吧": {}, "有没有": {}, "能不能": {}, "是不是": {},
}

// Universal generic Chinese sales/customer-service synonym clusters (zero private terms).
// When a customer's query matches any cue in a cluster, companion concepts are added as
// retrieval expansion tokens so natural phrasing reliably hits formal playbook headings.
var universalScenarioSynonymClusters = [][]string{
	{
		"做市场", "搞市场", "跑市场", "发展市场", "发展团队", "市场", "拓客", "拓展", "推广", "拉人", "招人", "拉新",
		"引流", "开发客户", "带团队", "做团队", "团队", "发圈", "朋友圈", "邀约", "邀请",
		"分享", "转介绍", "地推", "裂变", "起步", "怎么干", "怎么做", "怎么推", "怎么拓", "从哪入手", "方法", "实操",
	},
	{
		"收益", "赚钱", "赚多少", "盈利", "利润", "回报", "复利", "分红", "利息", "奖励",
		"提成", "佣金", "返佣", "分润", "补助", "补贴", "工资", "底薪", "收入", "待遇",
		"政策", "阶梯", "级别", "升级", "业绩",
	},
	{
		"报销", "吃饭", "请客", "聚餐", "餐补", "团建", "饭钱", "路费", "油费", "差旅",
		"车费", "开车", "补贴", "费用", "扶持", "活动", "经费",
	},
	{
		"骗人", "骗子", "骗局", "传销", "资金盘", "跑路", "合法", "合规", "靠谱", "安全",
		"真假", "质疑", "怀疑", "反驳", "担心", "怕亏", "亏了", "赔了", "亏损", "包赔",
		"保障", "风控", "稳不稳", "风险", "背书", "信任",
	},
	{
		"充值", "入金", "打款", "转账", "提现", "提款", "出金", "到账", "手续费", "额度",
		"加仓", "本金", "钱包", "账户", "绑卡",
	},
	{
		"资金不足", "余额不足", "金额不足", "可提现金额不足", "可提金额不足", "提现失败",
		"操作失败", "提不了现", "提不出来", "无法提现", "不能提现", "增值单", "跟单",
		"跟单结束", "结算", "结算后", "流入市场", "资金占用", "冻结中",
	},
	{
		"底仓", "锁仓", "解仓", "退出", "退本", "本金结算", "收回奖励", "原路退回", "不做了", "撤资",
	},
	{
		"进群", "入群", "拉群", "拉进群", "进大群", "加群", "旁听", "体验",
		"没充值", "未充值", "不充值", "正式成员", "门槛", "先看看",
	},
	{
		"修改密码", "改密码", "换密码", "修改登录密码", "改登录密码", "登录密码", "重置密码",
		"密码怎么改", "密码在哪改", "怎么改密码", "安全中心", "当前密码", "新密码", "确认密码",
	},
	{
		"新人", "新手", "小白", "不会", "没经验", "培训", "学习", "带教", "指导", "开会",
		"听课", "教程", "步骤", "流程", "操作", "上手", "成长",
	},
	{
		"没时间", "太忙", "怕被拒绝", "拉不下脸", "不好意思", "没人脉", "朋友不信",
		"家人反对", "犹豫", "观望", "再看看", "没信心", "坚持", "心态", "鼓励",
	},
}

func normalizeRetrievalText(s string) string {
	var sb strings.Builder
	sb.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.Is(unicode.Han, r):
			sb.WriteRune(r)
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			sb.WriteRune(r)
		default:
			sb.WriteByte(' ')
		}
	}
	return sb.String()
}

func extractWeightedQueryTokens(text string, baseWeight float64, out map[string]float64) {
	norm := normalizeRetrievalText(text)
	if strings.TrimSpace(norm) == "" || baseWeight <= 0 {
		return
	}
	addTok := func(tok string, w float64) {
		if tok == "" {
			return
		}
		if _, stop := commonChineseStopBigrams[tok]; stop {
			return
		}
		if prev, ok := out[tok]; !ok || w > prev {
			out[tok] = w
		}
	}

	// Walk runs of contiguous Han runes or ASCII alphanumerics.
	runes := []rune(norm)
	for i := 0; i < len(runes); {
		r := runes[i]
		if unicode.Is(unicode.Han, r) {
			j := i
			for j < len(runes) && unicode.Is(unicode.Han, runes[j]) {
				j++
			}
			seg := runes[i:j]
			if len(seg) == 2 {
				addTok(string(seg), baseWeight)
			} else if len(seg) >= 3 {
				for k := 0; k+2 <= len(seg); k++ {
					addTok(string(seg[k:k+2]), baseWeight)
				}
				for k := 0; k+3 <= len(seg); k++ {
					addTok(string(seg[k:k+3]), baseWeight*1.35)
				}
			}
			i = j
			continue
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			j := i
			for j < len(runes) && ((runes[j] >= 'a' && runes[j] <= 'z') || (runes[j] >= '0' && runes[j] <= '9')) {
				j++
			}
			if j-i >= 2 {
				addTok(string(runes[i:j]), baseWeight)
			}
			i = j
			continue
		}
		i++
	}

	// Universal synonym bridge expansion
	compact := strings.ReplaceAll(norm, " ", "")
	for _, cluster := range universalScenarioSynonymClusters {
		matched := false
		for _, cue := range cluster {
			if strings.Contains(compact, cue) {
				matched = true
				break
			}
		}
		if matched {
			for _, companion := range cluster {
				addTok(companion, baseWeight*0.75)
			}
		}
	}
}

func extractContactNameKeys(contactName string) []string {
	raw := strings.TrimSpace(contactName)
	if raw == "" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		switch r {
		case ' ', '\t', '-', '_', '/', '|', '·', '—', '(', ')', '（', '）', '[', ']', '【', '】', ',', '，', ':', '：':
			return true
		}
		return false
	})
	seen := make(map[string]struct{}, len(parts)+1)
	out := make([]string, 0, len(parts)+1)
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if len([]rune(s)) < 2 {
			return
		}
		switch s {
		case "客户", "好友", "微信", "联系人", "团队", "新人", "代理", "群友", "默认":
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	add(raw)
	for _, p := range parts {
		add(p)
	}
	return out
}

var bracketEmojiRe = regexp.MustCompile(`\[[^\]]{1,10}\]`)

var lowSignalAckWords = map[string]struct{}{
	"好": {}, "好的": {}, "好嘞": {}, "好哒": {}, "好呀": {}, "行": {}, "行的": {}, "行吧": {},
	"嗯": {}, "嗯嗯": {}, "嗯呢": {}, "哦": {}, "哦哦": {}, "收到": {}, "明白": {}, "知道了": {},
	"了解": {}, "谢谢": {}, "感谢": {}, "多谢": {}, "哈哈": {}, "哈哈哈": {}, "呵呵": {}, "嘿嘿": {},
	"ok": {}, "yes": {}, "666": {}, "厉害": {}, "牛": {}, "赞": {}, "加油": {}, "可以": {},
	"没问题": {}, "太好了": {}, "辛苦了": {}, "早安": {}, "晚安": {}, "在吗": {}, "在么": {}, "你好": {}, "您好": {},
}

func isLowSignalCustomerText(text string) bool {
	stripped := bracketEmojiRe.ReplaceAllString(strings.TrimSpace(text), "")
	core := strings.ReplaceAll(normalizeRetrievalText(stripped), " ", "")
	if core == "" {
		return true
	}
	if _, ok := lowSignalAckWords[core]; ok {
		return true
	}
	if len([]rune(core)) <= 2 {
		// Short 2-char domain terms like "报销"/"提现"/"发圈"/"市场" still carry real intent.
		if containsAnySubstr(core, "市场", "报销", "提现", "提款", "发圈", "骗人", "收益", "复利", "加仓", "团队", "拓展", "推广", "奖励", "补助", "亏损", "包赔") {
			return false
		}
		return true
	}
	return false
}

// ExtractPrimaryCustomerQuestion locates the customer's most recent substantive question.
// If the trailing customer message(s) are only emojis (e.g. "[微笑]", "😊") or short fillers
// ("好的", "嗯嗯"), it carries over the most recent substantive customer question from recent turns
// so neither retrieval nor the LLM loses focus on what the customer actually asked.
func ExtractPrimaryCustomerQuestion(messages []ChatMessageContext) (string, bool) {
	if len(messages) == 0 {
		return "", false
	}
	end := len(messages) - 1
	for end >= 0 && messages[end].Role != "customer" {
		end--
	}
	if end < 0 {
		return "", false
	}
	start := end
	for start > 0 && messages[start-1].Role == "customer" {
		start--
	}
	var substantiveLatest []string
	var rawLatest []string
	for i := start; i <= end; i++ {
		t := strings.TrimSpace(messages[i].Text)
		if t == "" {
			continue
		}
		rawLatest = append(rawLatest, t)
		if !isLowSignalCustomerText(t) {
			substantiveLatest = append(substantiveLatest, t)
		}
	}
	if len(substantiveLatest) > 0 {
		return strings.Join(substantiveLatest, " "), false
	}

	// Trailing customer burst was only emoji / short acknowledgement -> look back up to 8 turns
	// for the most recent substantive customer question.
	checked := 0
	for i := start - 1; i >= 0 && checked < 8; i-- {
		if messages[i].Role == "system" {
			continue
		}
		checked++
		if messages[i].Role != "customer" {
			continue
		}
		t := strings.TrimSpace(messages[i].Text)
		if t != "" && !isLowSignalCustomerText(t) {
			return t, true
		}
	}
	return strings.Join(rawLatest, " "), false
}

func extractRetrievalQueryText(messages []ChatMessageContext) (string, string) {
	if len(messages) == 0 {
		return "", ""
	}
	primary, _ := ExtractPrimaryCustomerQuestion(messages)

	// Up to 6 recent non-system messages as secondary context
	var ctxParts []string
	for i := len(messages) - 1; i >= 0 && len(ctxParts) < 6; i-- {
		if messages[i].Role == "system" {
			continue
		}
		if t := strings.TrimSpace(messages[i].Text); t != "" {
			ctxParts = append(ctxParts, t)
		}
	}
	return primary, strings.Join(ctxParts, " ")
}

func chunkKindMultiplier(kind string) float64 {
	switch kind {
	case "quick_qa":
		return 1.65
	case "learned":
		return 1.45
	case "playbook":
		return 1.35
	case "rule":
		return 1.25
	case "log":
		return 0.25
	default:
		return 1.0
	}
}

func chunkKindDisplayName(kind string) string {
	switch kind {
	case "quick_qa":
		return "快捷标准 Q&A"
	case "learned":
		return "人工审核学习增量"
	case "playbook":
		return "实战话术/方法"
	case "rule":
		return "制度/规则"
	case "profile":
		return "客户专属档案"
	case "log":
		return "历史记录"
	default:
		return "档案条目"
	}
}

// RetrieveRelevantMemoryChunks runs sub-millisecond local hybrid retrieval over a Markdown
// memory archive, returning the highest-signal scenario, playbook, rule, and contact-profile
// chunks for the current customer conversation.
func RetrieveRelevantMemoryChunks(fullText, contactName string, messages []ChatMessageContext, maxChunks int) []RetrievedMemoryChunk {
	chunks := SplitMemoryArchiveChunks(fullText)
	if len(chunks) == 0 {
		return nil
	}
	if maxChunks <= 0 {
		maxChunks = 6
	}

	latestBurst, recentCtx := extractRetrievalQueryText(messages)
	queryTokens := make(map[string]float64, 64)
	extractWeightedQueryTokens(latestBurst, 3.0, queryTokens)
	extractWeightedQueryTokens(recentCtx, 1.0, queryTokens)
	contactKeys := extractContactNameKeys(contactName)

	if len(queryTokens) == 0 && len(contactKeys) == 0 {
		return nil
	}

	type scored struct {
		idx   int
		chunk MemoryChunk
		score float64
	}
	results := make([]scored, 0, len(chunks))

	for idx, ch := range chunks {
		titleNorm := strings.ReplaceAll(normalizeRetrievalText(ch.SectionPath+" "+ch.Title), " ", "")
		bodyNorm := strings.ReplaceAll(normalizeRetrievalText(ch.Content), " ", "")
		rawHeadLow := strings.ToLower(ch.SectionPath + " " + ch.Title)
		rawBodyLow := strings.ToLower(ch.Content)

		score := 0.0
		for tok, w := range queryTokens {
			if tok == "" {
				continue
			}
			inTitle := strings.Contains(titleNorm, tok)
			inBody := strings.Contains(bodyNorm, tok)
			if inTitle {
				score += 3.2 * w
			}
			if inBody {
				score += 1.0 * w
			}
		}

		// Contact-name专属档案匹配 & 防止其他客户档案串联干扰
		contactHit := false
		for _, ck := range contactKeys {
			if strings.Contains(rawHeadLow, ck) || strings.Contains(rawBodyLow, ck) {
				contactHit = true
				break
			}
		}
		if contactHit {
			if ch.Kind == "profile" {
				score += 24.0
			} else {
				score += 4.5
			}
		} else if ch.Kind == "profile" {
			// Other customers' profiles should almost never pollute this customer's reply
			score *= 0.18
		}

		// Kind weighting (boosts learned/playbook/rule, strongly down-weights historical logs)
		score *= chunkKindMultiplier(ch.Kind)

		// Mild length normalization so concise scenario cards aren't drowned out by huge blocks
		runeLen := len([]rune(ch.Content))
		if runeLen > 0 {
			score /= 1.0 + 0.12*math.Log1p(float64(runeLen)/180.0)
		}

		if score >= 5.0 {
			results = append(results, scored{idx: idx, chunk: ch, score: math.Round(score*10) / 10})
		}
	}

	if len(results) == 0 {
		return nil
	}

	sort.Slice(results, func(i, j int) bool {
		if results[i].score != results[j].score {
			return results[i].score > results[j].score
		}
		return results[i].idx < results[j].idx
	})

	const maxTotalRunes = 3200
	const maxSingleChunkRunes = 950
	out := make([]RetrievedMemoryChunk, 0, maxChunks)
	seenContent := make(map[string]struct{}, maxChunks)
	usedRunes := 0

	for _, r := range results {
		if len(out) >= maxChunks {
			break
		}
		sig := r.chunk.SectionPath + "|" + truncateRunes(r.chunk.Content, 60)
		if _, dup := seenContent[sig]; dup {
			continue
		}
		contentRunes := []rune(r.chunk.Content)
		trimmedContent := r.chunk.Content
		if len(contentRunes) > maxSingleChunkRunes {
			trimmedContent = string(contentRunes[:maxSingleChunkRunes]) + "…"
		}
		cLen := len([]rune(trimmedContent))
		if len(out) > 0 && usedRunes+cLen > maxTotalRunes {
			continue
		}
		seenContent[sig] = struct{}{}
		usedRunes += cLen
		chCopy := r.chunk
		chCopy.Content = trimmedContent
		out = append(out, RetrievedMemoryChunk{
			Chunk: chCopy,
			Score: r.score,
		})
	}

	return out
}

// FormatRetrievedMemorySection renders the top retrieved verbatim archive chunks
// for high-priority injection right above the recent chat transcript in userPrompt.
func FormatRetrievedMemorySection(chunks []RetrievedMemoryChunk) string {
	if len(chunks) == 0 {
		return ""
	}
	var sb strings.Builder
	for i, item := range chunks {
		sb.WriteString(fmt.Sprintf("[%d] 《%s》（%s）\n", i+1, item.Chunk.SectionPath, chunkKindDisplayName(item.Chunk.Kind)))
		sb.WriteString(strings.TrimSpace(item.Chunk.Content))
		sb.WriteString("\n\n")
	}
	return strings.TrimSpace(sb.String())
}

// RetrievedChunkLabels returns deduplicated human-readable section labels for UI badges and logs.
// Prefers the crisp leaf scenario Title so UI cyan pills never clip off the specific scenario name.
func RetrievedChunkLabels(chunks []RetrievedMemoryChunk) []string {
	if len(chunks) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(chunks))
	out := make([]string, 0, len(chunks))
	for _, c := range chunks {
		lbl := strings.TrimSpace(c.Chunk.Title)
		if lbl == "" {
			lbl = strings.TrimSpace(c.Chunk.SectionPath)
		}
		if lbl == "" {
			continue
		}
		lbl = truncateRunes(lbl, 28)
		if _, ok := seen[lbl]; ok {
			continue
		}
		seen[lbl] = struct{}{}
		out = append(out, lbl)
		if len(out) >= 5 {
			break
		}
	}
	return out
}
