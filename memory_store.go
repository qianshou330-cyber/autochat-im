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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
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
