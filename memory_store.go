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
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

var memoryNowFunc = func() time.Time { return time.Now().In(chinaFixedLoc) }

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

// NormalizeGoogleDocsSyncURL turns standard Google Docs share/edit links into Markdown export URLs
// (preserving headings, tables, and bold scenario bullets for precision retrieval) while keeping
// explicit export formats, Google Apps Script Web App links, and direct HTTPS URLs intact.
func NormalizeGoogleDocsSyncURL(rawURL string) string {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return ""
	}
	if m := googleDocIDRe.FindStringSubmatch(u); len(m) == 2 {
		// Already an export URL with format specified? Keep it as authored.
		if strings.Contains(u, "/export") && strings.Contains(u, "format=") {
			return u
		}
		return "https://docs.google.com/document/d/" + m[1] + "/export?format=md"
	}
	if m := driveFileIDRe.FindStringSubmatch(u); len(m) == 2 {
		return "https://drive.google.com/uc?export=download&id=" + m[1]
	}
	return u
}

func fetchRemoteMemoryBytes(ctx context.Context, fetchURL string) ([]byte, int, string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, fetchURL, nil)
	if err != nil {
		return nil, 0, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/markdown, text/plain, application/json;q=0.8, */*;q=0.5")

	client := &http.Client{Timeout: 25 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMemorySyncBytes+1))
	if err != nil {
		return nil, resp.StatusCode, resp.Header.Get("Content-Type"), err
	}
	return body, resp.StatusCode, resp.Header.Get("Content-Type"), nil
}

// SyncMemoryFromURL fetches the latest memory document from Google Docs export URL (default Markdown),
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

	body, statusCode, contentType, err := fetchRemoteMemoryBytes(ctx, fetchURL)
	if err != nil {
		meta := recordMemorySyncError(appDir, "网络拉取失败: "+err.Error())
		return meta, false, fmt.Errorf("拉取云端记忆档案失败: %w", err)
	}
	// If Google Docs Markdown export ever returns a non-2xx error, transparently retry plain-text export once.
	if (statusCode < 200 || statusCode >= 300) && strings.Contains(fetchURL, "/export?format=md") {
		txtURL := strings.Replace(fetchURL, "/export?format=md", "/export?format=txt", 1)
		if fbBody, fbCode, fbCT, fbErr := fetchRemoteMemoryBytes(ctx, txtURL); fbErr == nil && fbCode >= 200 && fbCode < 300 {
			body, statusCode, contentType = fbBody, fbCode, fbCT
		}
	}
	if statusCode < 200 || statusCode >= 300 {
		msg := fmt.Sprintf("远端返回 HTTP %d（若为 Google 文档请检查是否开启「知道链接的人可查看」，或使用私有 Apps Script 同步地址）", statusCode)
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
	ct := strings.ToLower(contentType)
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

// BuildFocusedMemoryPromptDetailed eliminates context rot and 48k hard truncation on growing archives (v1.8.0+):
// - Preserves 100% of persona/goals, core rules, playbooks, daily briefings, Quick Q&As, and learned addenda.
// - Keeps ONLY the profile chunk(s) matching contactName, filtering out unrelated customers' histories and routine changelog boilerplate.
// - Falls back to verbatim injection for tiny or plain-text archives so small fixtures remain untouched.
func BuildFocusedMemoryPromptDetailed(fullText, contactName string, maxRunes int) (string, int, int, int, int) {
	text := strings.TrimSpace(fullText)
	if text == "" {
		return "", 0, 0, 0, 0
	}
	if maxRunes <= 0 {
		maxRunes = 48000
	}
	rawRunes := []rune(text)
	rawChars := len(rawRunes)

	chunks := SplitMemoryArchiveChunks(text)
	profileCount := 0
	logCount := 0
	for _, ch := range chunks {
		switch ch.Kind {
		case "profile":
			profileCount++
		case "log", "style_group":
			logCount++
		}
	}

	// Small/plain archives with ZERO customer profiles and ZERO log/group-style noise stay verbatim.
	// Whenever even 1 single-customer profile chunk exists (e.g., first learned customer progress),
	// always run contact-key filtering so Customer A's progress NEVER leaks to Customer B.
	if len(chunks) == 0 || (rawChars <= 4000 && profileCount == 0 && logCount == 0) {
		if rawChars <= maxRunes {
			return text, rawChars, rawChars, 0, 0
		}
		headLen := maxRunes * 6 / 10
		tailLen := maxRunes - headLen - 40
		if tailLen < 1000 {
			out := string(rawRunes[:maxRunes])
			return out, rawChars, len([]rune(out)), 0, 0
		}
		out := string(rawRunes[:headLen]) + "\n\n...(档案过长，已自动保留首尾核心规则与风格部分)...\n\n" + string(rawRunes[rawChars-tailLen:])
		return out, rawChars, len([]rune(out)), 0, 0
	}

	contactKeys := extractContactNameKeys(contactName)
	matchesContact := func(ch MemoryChunk) bool {
		if len(contactKeys) == 0 {
			return false
		}
		headLow := strings.ToLower(ch.SectionPath + " " + ch.Title)
		bodyLow := strings.ToLower(ch.Content)
		for _, ck := range contactKeys {
			if strings.Contains(headLow, ck) || strings.Contains(bodyLow, ck) {
				return true
			}
		}
		return false
	}

	kept := make([]MemoryChunk, 0, len(chunks))
	skippedProfiles := 0
	skippedLogs := 0
	for _, ch := range chunks {
		switch ch.Kind {
		case "profile":
			if matchesContact(ch) {
				kept = append(kept, ch)
			} else {
				skippedProfiles++
			}
		case "log", "style_group":
			skippedLogs++
		default:
			kept = append(kept, ch)
		}
	}

	// Safety net: never drop everything if a document happened to be categorized purely as profile/log.
	if len(kept) == 0 {
		if rawChars <= maxRunes {
			return text, rawChars, rawChars, 0, 0
		}
		out := string(rawRunes[:maxRunes])
		return out, rawChars, len([]rune(out)), 0, 0
	}

	renderChunks := func(list []MemoryChunk) string {
		var sb strings.Builder
		if skippedProfiles > 0 || skippedLogs > 0 {
			sb.WriteString(fmt.Sprintf("（智能聚焦模式：已保留角色事实、核心规则、每日讲话、快捷问答及当前客户档案，自动过滤 %d 条无关客户私聊记录与 %d 条旧日志/大群修辞模板，杜绝串客与 AI 说教腔）\n\n", skippedProfiles, skippedLogs))
		}
		lastHead := ""
		for _, ch := range list {
			sec := strings.TrimSpace(ch.SectionPath)
			if sec != "" && sec != lastHead {
				sb.WriteString("### " + sec + "\n")
				lastHead = sec
			}
			sb.WriteString(strings.TrimSpace(ch.Content))
			sb.WriteString("\n\n")
		}
		return strings.TrimSpace(sb.String())
	}

	focused := renderChunks(kept)
	focusedChars := len([]rune(focused))
	if focusedChars <= maxRunes {
		return focused, rawChars, focusedChars, skippedProfiles, skippedLogs
	}

	// If even the denoised core exceeds maxRunes, retain highest-priority chunks first without losing
	// matched profile, quick Q&As, rules, persona facts, or concise briefing overviews (atomic briefing
	// cards and verbatim speech excerpts are already precision-injected via RetrieveRelevantMemoryChunks).
	chunkRank := func(ch MemoryChunk) int {
		switch ch.Kind {
		case "profile":
			return 0
		case "quick_qa":
			return 1
		case "learned":
			if strings.Contains(ch.Title, "自我进化优化准则") || strings.Contains(ch.Title, "AI 自我优化") {
				return 1
			}
			return 2
		case "briefing":
			if strings.Contains(ch.Title, "每日讲话知识点") || strings.Contains(ch.Title, "每日讲话原话节录") {
				return 7
			}
			return 3
		case "rule":
			return 4
		case "general":
			return 5
		case "playbook":
			return 6
		default:
			return 8
		}
	}
	type rankedChunk struct {
		origIdx int
		rank    int
		runes   int
		ch      MemoryChunk
	}
	ranked := make([]rankedChunk, len(kept))
	for i, ch := range kept {
		ranked[i] = rankedChunk{
			origIdx: i,
			rank:    chunkRank(ch),
			runes:   len([]rune(ch.SectionPath)) + len([]rune(ch.Content)) + 8,
			ch:      ch,
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].rank != ranked[j].rank {
			return ranked[i].rank < ranked[j].rank
		}
		return ranked[i].origIdx < ranked[j].origIdx
	})
	selected := make([]rankedChunk, 0, len(ranked))
	budget := maxRunes - 120
	used := 0
	for _, rc := range ranked {
		if used+rc.runes > budget && len(selected) > 0 {
			continue
		}
		selected = append(selected, rc)
		used += rc.runes
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].origIdx < selected[j].origIdx })
	finalList := make([]MemoryChunk, len(selected))
	for i, rc := range selected {
		finalList[i] = rc.ch
	}
	focused = renderChunks(finalList)
	if fr := []rune(focused); len(fr) > maxRunes {
		focused = string(fr[:maxRunes])
	}
	return focused, rawChars, len([]rune(focused)), skippedProfiles, skippedLogs
}

// BuildEffectiveMemoryPrompt prepares a focused, denoised memory prompt for the LLM system instruction.
func BuildEffectiveMemoryPrompt(fullText, contactName string, maxRunes int) string {
	focused, _, _, _, _ := BuildFocusedMemoryPromptDetailed(fullText, contactName, maxRunes)
	return focused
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
	return AppendLearnedMemoryWithID(appDir, "", heading, markdown)
}

// AppendLearnedMemoryWithID atomically appends an approved proposal block wrapped in invisible HTML
// anchor markers so RevertLearnedMemoryProposal can remove any individual proposal cleanly on demand.
func AppendLearnedMemoryWithID(appDir, proposalID, heading, markdown string) (MemoryMeta, error) {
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
	pid := strings.TrimSpace(proposalID)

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
	if pid != "" {
		sb.WriteString("<!-- autochat_proposal:" + pid + " -->\n")
	}
	sb.WriteString(hd)
	sb.WriteString("\n\n")
	sb.WriteString(md)
	if pid != "" {
		sb.WriteString("\n<!-- /autochat_proposal:" + pid + " -->")
	}
	sb.WriteString("\n")
	if err := atomicWritePrivateFile(LearnedMemoryPath(appDir), []byte(sb.String())); err != nil {
		memoryStoreMu.Unlock()
		return MemoryMeta{}, err
	}
	memoryStoreMu.Unlock()

	_, meta := LoadMemoryArchive(appDir)
	return meta, nil
}

// SaveLearnedMemoryRaw atomically replaces memory_learned.md after saving a .bak backup copy (0600).
func SaveLearnedMemoryRaw(appDir, content string) (MemoryMeta, error) {
	clean := strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
	path := LearnedMemoryPath(appDir)

	memoryStoreMu.Lock()
	if prev, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(prev)) > 0 {
		_ = atomicWritePrivateFile(path+".bak", prev)
	}
	var payload []byte
	if clean != "" {
		payload = []byte(clean + "\n")
	}
	if err := atomicWritePrivateFile(path, payload); err != nil {
		memoryStoreMu.Unlock()
		return MemoryMeta{}, err
	}
	memoryStoreMu.Unlock()

	_, meta := LoadMemoryArchive(appDir)
	return meta, nil
}

// RevertLearnedMemoryProposal cleanly strips an anchored proposal block from memory_learned.md (leaving a .bak backup).
func RevertLearnedMemoryProposal(appDir, proposalID string) (MemoryMeta, bool, error) {
	pid := strings.TrimSpace(proposalID)
	if pid == "" {
		return MemoryMeta{}, false, errors.New("提案 ID 不能为空")
	}
	startTag := "<!-- autochat_proposal:" + pid + " -->"
	endTag := "<!-- /autochat_proposal:" + pid + " -->"
	path := LearnedMemoryPath(appDir)

	memoryStoreMu.Lock()
	raw, err := os.ReadFile(path)
	if err != nil {
		memoryStoreMu.Unlock()
		if os.IsNotExist(err) {
			return MemoryMeta{}, false, nil
		}
		return MemoryMeta{}, false, err
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	st := strings.Index(text, startTag)
	if st < 0 {
		memoryStoreMu.Unlock()
		_, meta := LoadMemoryArchive(appDir)
		return meta, false, nil
	}
	ed := strings.Index(text[st:], endTag)
	if ed < 0 {
		memoryStoreMu.Unlock()
		_, meta := LoadMemoryArchive(appDir)
		return meta, false, nil
	}
	edIdx := st + ed + len(endTag)
	_ = atomicWritePrivateFile(path+".bak", raw)
	before := strings.TrimRight(text[:st], "\n \t")
	after := strings.TrimLeft(text[edIdx:], "\n \t")
	var updated string
	switch {
	case before != "" && after != "":
		updated = before + "\n\n" + after + "\n"
	case before != "":
		updated = before + "\n"
	case after != "":
		updated = after + "\n"
	default:
		updated = ""
	}
	if err := atomicWritePrivateFile(path, []byte(updated)); err != nil {
		memoryStoreMu.Unlock()
		return MemoryMeta{}, false, err
	}
	memoryStoreMu.Unlock()

	_, meta := LoadMemoryArchive(appDir)
	return meta, true, nil
}

// ExportFullMergedMemoryMarkdown compiles the base memory archive, approved learned addenda,
// Quick Q&As, and Daily Briefings into a single clean downloadable Markdown document.
func ExportFullMergedMemoryMarkdown(appDir string, cfg Config) string {
	combined, _ := LoadCombinedMemoryArchiveAll(appDir, cfg.AIReplyQuickQAs, cfg.AIReplyDailyBriefings)
	var sb strings.Builder
	sb.WriteString("# AutoChat 完整合并记忆知识档案\n")
	sb.WriteString(fmt.Sprintf("> 导出时间：%s\n\n", time.Now().Format("2006-01-02 15:04:05")))
	if strings.TrimSpace(cfg.AIReplyHardRedlines) != "" {
		sb.WriteString("## 【硬性业务红线（最高优先级）】\n\n")
		sb.WriteString(strings.TrimSpace(cfg.AIReplyHardRedlines))
		sb.WriteString("\n\n")
	}
	if strings.TrimSpace(combined) != "" {
		sb.WriteString(strings.TrimSpace(combined))
		sb.WriteString("\n")
	}
	return sb.String()
}

// MergeLearnedMemoryMarkdown losslessly merges server and local memory_learned.md documents,
// deduplicating anchored proposal blocks (<!-- autochat_proposal:ID -->) and H3 sections so
// neither server-first pulls nor local backups ever drop approved knowledge.
func MergeLearnedMemoryMarkdown(primaryMD, secondaryMD string) string {
	p := strings.TrimSpace(strings.ReplaceAll(primaryMD, "\r\n", "\n"))
	s := strings.TrimSpace(strings.ReplaceAll(secondaryMD, "\r\n", "\n"))
	if p == "" {
		return s
	}
	if s == "" || p == s {
		return p
	}
	if strings.Contains(p, s) {
		return p
	}
	if strings.Contains(s, p) {
		return s
	}

	splitBlocks := func(doc string) []string {
		lines := strings.Split(doc, "\n")
		var blocks []string
		var cur []string
		inProposal := false
		flush := func() {
			txt := strings.TrimSpace(strings.Join(cur, "\n"))
			if txt != "" {
				blocks = append(blocks, txt)
			}
			cur = nil
		}
		for _, ln := range lines {
			trim := strings.TrimSpace(ln)
			if strings.HasPrefix(trim, "<!-- autochat_proposal:") {
				flush()
				inProposal = true
				cur = append(cur, ln)
				continue
			}
			if strings.HasPrefix(trim, "<!-- /autochat_proposal:") {
				cur = append(cur, ln)
				flush()
				inProposal = false
				continue
			}
			if !inProposal && strings.HasPrefix(trim, "### ") && len(cur) > 0 {
				flush()
			}
			cur = append(cur, ln)
		}
		flush()
		return blocks
	}

	extractBlockKey := func(block string) string {
		if idx := strings.Index(block, "<!-- autochat_proposal:"); idx >= 0 {
			rest := block[idx+len("<!-- autochat_proposal:"):]
			if end := strings.Index(rest, "-->"); end > 0 {
				return "pid:" + strings.TrimSpace(rest[:end])
			}
		}
		return "fp:" + shortSHA256([]byte(normalizeReplyFingerprint(block)))[:16]
	}

	seen := make(map[string]struct{})
	out := make([]string, 0, 16)
	addAll := func(doc string) {
		for _, blk := range splitBlocks(doc) {
			if strings.HasPrefix(blk, "# AutoChat 进化记忆增量") && len(out) > 0 {
				continue
			}
			key := extractBlockKey(blk)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, blk)
		}
	}
	addAll(p)
	addAll(s)
	return strings.TrimSpace(strings.Join(out, "\n\n"))
}

// MergeQuickQAs losslessly merges remote (server-first) and local QuickQAs, deduplicating by ID
// or high question similarity (>=0.82) while keeping fresher UpdatedAt entries on top.
func MergeQuickQAs(primary, secondary []QuickQAItem, maxItems int) []QuickQAItem {
	if maxItems <= 0 {
		maxItems = 200
	}
	byID := make(map[string]QuickQAItem, len(primary)+len(secondary))
	order := make([]string, 0, len(primary)+len(secondary))
	addList := func(items []QuickQAItem, preferNewer bool) {
		for _, it := range items {
			q := strings.TrimSpace(it.Question)
			a := strings.TrimSpace(it.Answer)
			if q == "" || a == "" {
				continue
			}
			id := strings.TrimSpace(it.ID)
			if id == "" {
				id = "qa_" + shortSHA256([]byte(q+"\n"+a))[:10]
			}
			it.ID = id
			it.Question = q
			it.Answer = a
			if ex, ok := byID[id]; ok {
				if preferNewer && it.UpdatedAt > ex.UpdatedAt {
					byID[id] = it
				}
				continue
			}
			// Check high question similarity to avoid semantic duplicate auto-QAs
			dupID := ""
			for _, eid := range order {
				ex := byID[eid]
				if normalizeReplyFingerprint(ex.Question) == normalizeReplyFingerprint(q) || diceBigramSimilarity(ex.Question, q) >= 0.84 {
					dupID = eid
					break
				}
			}
			if dupID != "" {
				if preferNewer && it.UpdatedAt > byID[dupID].UpdatedAt {
					it.ID = dupID
					byID[dupID] = it
				}
				continue
			}
			byID[id] = it
			order = append(order, id)
		}
	}
	addList(primary, false)
	addList(secondary, true)
	out := make([]QuickQAItem, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
		if len(out) >= maxItems {
			break
		}
	}
	return out
}

// MergeDailyBriefings losslessly merges server and local DailyBriefings by ID or date+title.
func MergeDailyBriefings(primary, secondary []DailyBriefingItem, maxItems int) []DailyBriefingItem {
	if maxItems <= 0 {
		maxItems = 30
	}
	byID := make(map[string]DailyBriefingItem, len(primary)+len(secondary))
	order := make([]string, 0, len(primary)+len(secondary))
	addList := func(items []DailyBriefingItem) {
		for _, it := range items {
			title := strings.TrimSpace(it.Title)
			if title == "" && len(it.KeyPoints) == 0 && strings.TrimSpace(it.RawText) == "" {
				continue
			}
			id := strings.TrimSpace(it.ID)
			if id == "" {
				id = "br_" + shortSHA256([]byte(it.Date+"|"+title+"|"+it.RawText))[:10]
			}
			it.ID = id
			if ex, ok := byID[id]; ok {
				if len(it.KeyPoints) > len(ex.KeyPoints) || it.UpdatedAt > ex.UpdatedAt {
					byID[id] = it
				}
				continue
			}
			dupID := ""
			for _, eid := range order {
				ex := byID[eid]
				if ex.Date == it.Date && normalizeReplyFingerprint(ex.Title) == normalizeReplyFingerprint(title) {
					dupID = eid
					break
				}
			}
			if dupID != "" {
				if len(it.KeyPoints) > len(byID[dupID].KeyPoints) || it.UpdatedAt > byID[dupID].UpdatedAt {
					it.ID = dupID
					byID[dupID] = it
				}
				continue
			}
			byID[id] = it
			order = append(order, id)
		}
	}
	addList(primary)
	addList(secondary)
	out := make([]DailyBriefingItem, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date > out[j].Date
		}
		return out[i].UpdatedAt > out[j].UpdatedAt
	})
	if len(out) > maxItems {
		out = out[:maxItems]
	}
	return out
}

// BuildMasterKnowledgeDoc renders a clean, categorized, human-readable master knowledge document
// (knowledge/ALL_KNOWLEDGE_DOC.md) synced across Server, Private GitHub Vault, and ready for Google Docs.
func BuildMasterKnowledgeDoc(appDir string, cfg Config, pbSnap *PlaybookBankSnapshot) string {
	var sb strings.Builder
	sb.WriteString("# AutoChat 分类知识与场景话术总文档\n")
	sb.WriteString(fmt.Sprintf("> 自动汇总更新时间：%s\n\n", time.Now().Format("2006-01-02 15:04:05")))

	if rl := strings.TrimSpace(cfg.AIReplyHardRedlines); rl != "" {
		sb.WriteString("## 一、硬性业务红线（最高优先级）\n\n")
		sb.WriteString(rl + "\n\n")
	}

	if len(cfg.AIReplyQuickQAs) > 0 {
		sb.WriteString(fmt.Sprintf("## 二、通用标准 Q&A 知识库（共 %d 条 · 1.65× 高权重）\n\n", len(cfg.AIReplyQuickQAs)))
		for i, qa := range cfg.AIReplyQuickQAs {
			sb.WriteString(fmt.Sprintf("### Q%d：%s\n", i+1, strings.TrimSpace(qa.Question)))
			sb.WriteString(strings.TrimSpace(qa.Answer) + "\n\n")
		}
	}

	if len(cfg.AIReplyDailyBriefings) > 0 {
		sb.WriteString(fmt.Sprintf("## 三、官方群通知与每日讲话要点（共 %d 场）\n\n", len(cfg.AIReplyDailyBriefings)))
		for _, br := range cfg.AIReplyDailyBriefings {
			sb.WriteString(fmt.Sprintf("### %s · %s\n", strings.TrimSpace(br.Date), strings.TrimSpace(br.Title)))
			for _, pt := range br.KeyPoints {
				sb.WriteString("- " + strings.TrimSpace(pt) + "\n")
			}
			sb.WriteString("\n")
		}
	}

	if pbSnap != nil && len(pbSnap.Scenes) > 0 {
		sb.WriteString(fmt.Sprintf("## 四、纯净场景解答话术库（共 %d 场景）\n\n", len(pbSnap.Scenes)))
		maxShow := len(pbSnap.Scenes)
		if maxShow > 80 {
			maxShow = 80
		}
		for i := 0; i < maxShow; i++ {
			sc := pbSnap.Scenes[i]
			sb.WriteString(fmt.Sprintf("### %d. %s（人工选 %d 次 · 观察 %d 次）\n", i+1, sc.Title, sc.TotalSelections, sc.ObservedTotal))
			if len(sc.Keywords) > 0 {
				sb.WriteString("- 关键词：" + strings.Join(sc.Keywords, " / ") + "\n")
			}
			for j, opt := range sc.Options {
				if opt.Disabled || len(opt.Segments) == 0 || j >= 3 {
					continue
				}
				sb.WriteString(fmt.Sprintf("- 推荐回复 #%d（人工 %d 次 / 观察 %d 次）：%s\n", j+1, opt.PickCount, opt.ObservedCount, strings.Join(opt.Segments, " / ")))
			}
			sb.WriteString("\n")
		}
	}

	if learned := LoadLearnedMemory(appDir); learned != "" {
		sb.WriteString("## 五、实战进化归档与单客隔离进展\n\n")
		sb.WriteString(learned + "\n")
	}
	return strings.TrimSpace(sb.String()) + "\n"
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

func formatBriefingDateAliases(dateStr string) (string, string) {
	s := strings.TrimSpace(dateStr)
	if t, err := time.Parse("2006-01-02", s); err == nil {
		m := int(t.Month())
		d := t.Day()
		zh := fmt.Sprintf("%d月%d日", m, d)
		aliases := fmt.Sprintf("%04d-%02d-%02d / %02d-%02d / %d月%d日 / %d月%d号 / %d.%d",
			t.Year(), m, d, m, d, m, d, m, d, m, d)
		return zh, aliases
	}
	return s, s
}

func relativeChineseDayLabel(dateStr string, now time.Time) string {
	t, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(dateStr), chinaFixedLoc)
	if err != nil {
		return ""
	}
	nowDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, chinaFixedLoc)
	diffDays := int(math.Round(nowDay.Sub(t).Hours() / 24.0))
	switch diffDays {
	case 0:
		return "今天"
	case 1:
		return "昨天"
	case 2:
		return "前天"
	default:
		return ""
	}
}

func splitBriefingPointTopic(kp string) (string, string) {
	s := strings.TrimSpace(kp)
	if strings.HasPrefix(s, "[") {
		if end := strings.Index(s, "]"); end > 1 && end <= 48 {
			return strings.TrimSpace(s[1:end]), strings.TrimSpace(s[end+1:])
		}
	}
	if strings.HasPrefix(s, "【") {
		if end := strings.Index(s, "】"); end > len("【") && end <= 72 {
			return strings.TrimSpace(s[len("【"):end]), strings.TrimSpace(s[end+len("】"):])
		}
	}
	for _, sep := range []string{"：", ":"} {
		if idx := strings.Index(s, sep); idx > 0 && idx <= 42 {
			return strings.TrimSpace(s[:idx]), strings.TrimSpace(s[idx+len(sep):])
		}
	}
	return truncateRunes(s, 18), s
}

// FormatDailyBriefingsMarkdown renders dated group speeches / daily announcements with dual indexing:
// 1) One dated overview chunk per speech (for date queries like "12月2日/昨天讲了什么");
// 2) One atomic topic chunk per KeyPoint (for single-topic precision recall without length dilution);
// 3) One compact verbatim excerpt chunk when RawText contains additional phrasing/quotes.
func FormatDailyBriefingsMarkdown(items []DailyBriefingItem) string {
	if len(items) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("## 【每日讲话 / 群公告永久记忆库（最高优先级）】\n\n")
	written := 0
	for _, b := range items {
		dateStr := strings.TrimSpace(b.Date)
		title := strings.TrimSpace(b.Title)
		if title == "" && len(b.KeyPoints) == 0 && strings.TrimSpace(b.RawText) == "" {
			continue
		}
		written++
		zhDate, aliases := formatBriefingDateAliases(dateStr)
		if title == "" {
			if zhDate != "" {
				title = zhDate + "大群讲话重点"
			} else {
				title = "大群讲话重点"
			}
		}
		dateTag := dateStr
		if zhDate != "" && zhDate != dateStr {
			dateTag = fmt.Sprintf("%s（%s）", dateStr, zhDate)
		}

		// 1) Dated overview chunk
		sb.WriteString(fmt.Sprintf("### 每日讲话总览 · %s：%s\n", dateTag, title))
		if aliases != "" {
			sb.WriteString("讲话日期：" + aliases + "\n")
		}
		if strings.TrimSpace(b.Speaker) != "" {
			sb.WriteString("主讲人：" + strings.TrimSpace(b.Speaker) + "\n")
		}
		if len(b.KeyPoints) > 0 {
			sb.WriteString("核心重点：\n")
			for i, kp := range b.KeyPoints {
				sb.WriteString(fmt.Sprintf("%d. %s\n", i+1, strings.TrimSpace(kp)))
			}
		} else if strings.TrimSpace(b.RawText) != "" {
			sb.WriteString("讲话要点：" + truncateRunes(b.RawText, 500) + "\n")
		}
		sb.WriteString("\n")

		// 2) Atomic topic-tagged knowledge-point chunks for razor-sharp single-question retrieval
		for _, kp := range b.KeyPoints {
			kp = strings.TrimSpace(kp)
			if kp == "" {
				continue
			}
			topic, body := splitBriefingPointTopic(kp)
			if body == "" {
				body = kp
			}
			sb.WriteString(fmt.Sprintf("#### 每日讲话知识点（%s）· %s\n", dateTag, topic))
			sb.WriteString(fmt.Sprintf("出处：%s %s\n", aliases, title))
			sb.WriteString("知识点：" + kp + "\n\n")
		}

		// 3) Compact verbatim transcript reference chunk for exact quotes/analogies
		if raw := strings.TrimSpace(b.RawText); raw != "" {
			sb.WriteString(fmt.Sprintf("#### 每日讲话原话节录（%s）· %s\n", dateTag, truncateRunes(title, 26)))
			sb.WriteString(truncateRunes(raw, 1400) + "\n\n")
		}
	}
	if written == 0 {
		return ""
	}
	return strings.TrimSpace(sb.String())
}

// FormatRecentBriefingsAlwaysOn produces a compact always-on summary of the latest N daily briefings
// (tagged with Beijing relative-day labels like 今天/昨天/前天 + M月D日) for top-of-prompt injection.
func FormatRecentBriefingsAlwaysOn(items []DailyBriefingItem, now time.Time, maxItems int) string {
	if len(items) == 0 {
		return ""
	}
	if maxItems <= 0 {
		maxItems = 5
	}
	var sb strings.Builder
	usedRunes := 0
	const maxTotalRunes = 1800
	count := 0
	for _, b := range items {
		if count >= maxItems || usedRunes >= maxTotalRunes {
			break
		}
		dateStr := strings.TrimSpace(b.Date)
		zhDate, _ := formatBriefingDateAliases(dateStr)
		rel := relativeChineseDayLabel(dateStr, now)
		header := dateStr
		if zhDate != "" && zhDate != dateStr {
			header = fmt.Sprintf("%s（%s", dateStr, zhDate)
			if rel != "" {
				header += " · " + rel
			}
			header += "）"
		} else if rel != "" {
			header = fmt.Sprintf("%s（%s）", dateStr, rel)
		}
		title := strings.TrimSpace(b.Title)
		if title == "" {
			title = "大群讲话"
		}
		var block strings.Builder
		block.WriteString(fmt.Sprintf("【%s｜%s】\n", header, title))
		if len(b.KeyPoints) > 0 {
			for _, kp := range b.KeyPoints {
				kp = strings.TrimSpace(kp)
				if kp == "" {
					continue
				}
				block.WriteString("· " + truncateRunes(kp, 120) + "\n")
			}
		} else if raw := strings.TrimSpace(b.RawText); raw != "" {
			block.WriteString("· " + truncateRunes(raw, 220) + "\n")
		}
		block.WriteString("\n")
		bStr := block.String()
		bRunes := len([]rune(bStr))
		if count > 0 && usedRunes+bRunes > maxTotalRunes {
			break
		}
		sb.WriteString(bStr)
		usedRunes += bRunes
		count++
	}
	return strings.TrimSpace(sb.String())
}

// MergeMemoryWithBriefings appends formatted Daily Briefings to an existing memory archive string.
func MergeMemoryWithBriefings(base string, briefings []DailyBriefingItem) string {
	brMd := FormatDailyBriefingsMarkdown(briefings)
	base = strings.TrimSpace(base)
	if brMd == "" {
		return base
	}
	if base == "" {
		return brMd
	}
	return base + "\n\n" + brMd
}

// LoadCombinedMemoryArchiveAll merges base memory + approved learned addenda + Quick Q&As + Daily Briefings.
func LoadCombinedMemoryArchiveAll(appDir string, qas []QuickQAItem, briefings []DailyBriefingItem) (string, MemoryMeta) {
	merged, meta := LoadCombinedMemoryArchiveWithQuickQAs(appDir, qas)
	merged = MergeMemoryWithBriefings(merged, briefings)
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
	Kind        string `json:"kind"` // "briefing" | "quick_qa" | "learned" | "playbook" | "rule" | "profile" | "style_group" | "log" | "general"
}

// RetrievedMemoryChunk pairs a matched archive chunk with its retrieval relevance score.
type RetrievedMemoryChunk struct {
	Chunk MemoryChunk `json:"chunk"`
	Score float64     `json:"score"`
}

var (
	mdHeadingRe         = regexp.MustCompile(`^(#{1,4})\s+(.+?)\s*$`)
	mdBoldBulletRe      = regexp.MustCompile(`^(?:[-*•]|\d+[.)、])\s+\*\*([^*]{2,180})\*\*(.*)$`)
	mdDividerOnlyRe     = regexp.MustCompile(`^[-=*_\s]{3,}$`)
	mdTableSepRe        = regexp.MustCompile(`^\|?[\s:|-]+\|[\s:|-]*$`)
	mdProfileItemHeadRe = regexp.MustCompile(`对象[一二三四五六七八九十百0-9]*[：:]`)
	profilePhoneRe      = regexp.MustCompile(`(?:^|[^0-9])1[3-9]\d{9}(?:$|[^0-9])`)
	profileNarrativeRe  = regexp.MustCompile(`通过邀请码|注册建联|待激活|已激活|已建联|建联对象|个人微信|推荐人[:：]|手机号[:：]|沟通进展|近期动向`)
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

func isProfileSubFieldTitle(title string) bool {
	t := strings.TrimSpace(title)
	if t == "" {
		return false
	}
	return containsAnySubstr(t, "画像", "背景", "进展", "应对要点", "跟进策略", "跟进要点", "沟通记录", "沟通要点", "备注", "偏好", "联系方式", "家庭", "历史节点", "核心动力", "近期节点")
}

func isStandaloneProfileSubFieldTitle(title string) bool {
	t := strings.ToLower(strings.TrimSpace(title))
	if t == "" || isGlobalKnowledgeTitle(t) || containsAnySubstr(t, "话术", "质疑", "反驳", "异议", "方法", "模板") {
		return false
	}
	return containsAnySubstr(t, "背景与进展", "应对要点", "画像与历史节点", "跟进策略", "跟进要点", "沟通记录", "沟通要点", "客户画像", "个人画像", "个人背景", "家庭背景", "核心动力", "近期节点", "联系方式")
}

func isGlobalKnowledgeTitle(title string) bool {
	t := strings.ToLower(strings.TrimSpace(title))
	if t == "" {
		return false
	}
	return containsAnySubstr(t,
		"演讲", "讲话", "每日讲话", "大群会议", "群聊开会", "会议纪要", "群公告",
		"规则", "制度", "原图", "红线", "口径纠正", "门槛", "锁仓", "底仓", "提现限制", "增值单",
		"所在地纠正", "称呼", "规范", "微调", "话术", "破冰", "反驳", "时间节点", "入档", "口吻",
	)
}

func classifyMemoryChunkKind(sectionPath, title, content string) string {
	head := strings.ToLower(sectionPath + " " + title)
	titleLow := strings.ToLower(strings.TrimSpace(title))
	switch {
	case containsAnySubstr(head, "快捷标准 q&a", "快捷问答", "标准问答库"):
		return "quick_qa"
	case containsAnySubstr(head, "每日讲话", "大群讲话", "大群演讲", "群聊讲话", "群公告", "会议纪要") ||
		(containsAnySubstr(titleLow, "演讲", "讲话", "大群会议记录") && !containsAnySubstr(titleLow, "建档")):
		return "briefing"
	case (!isGlobalKnowledgeTitle(titleLow) && !containsAnySubstr(head, "话术", "方法", "模板") &&
		containsAnySubstr(head, "客户进展", "单客进展", "客户档案", "重点对象", "跟进对象")) ||
		mdProfileItemHeadRe.MatchString(titleLow) ||
		isStandaloneProfileSubFieldTitle(titleLow):
		return "profile"
	case containsAnySubstr(head, "人工审核", "学习增量", "实战学习", "审核归档", "自我进化优化准则", "自我进化"):
		return "learned"
	case containsAnySubstr(titleLow, "建档") && !containsAnySubstr(titleLow, "话术", "规则", "演讲", "讲话"):
		return "log"
	case containsAnySubstr(head, "核心人设与节奏特征", "语言风格与修辞公式", "修辞公式", "大群演讲修辞", "演讲风格模板", "开会修辞"):
		return "style_group"
	case mdProfileItemHeadRe.MatchString(titleLow) ||
		isStandaloneProfileSubFieldTitle(titleLow) ||
		(containsAnySubstr(head, "对象档案", "跟进对象", "客户档案", "重点跟进", "重点对象", "个人档案", "联系人档案", "客户画像", "单客") &&
			!isGlobalKnowledgeTitle(titleLow) && !containsAnySubstr(head, "话术", "方法", "模板")) ||
		(!isGlobalKnowledgeTitle(titleLow) && (profilePhoneRe.MatchString(content) ||
			(profileNarrativeRe.MatchString(content) && !containsAnySubstr(head, "话术", "方法", "规则", "制度", "模板", "报销", "奖励", "提现")))):
		return "profile"
	case containsAnySubstr(titleLow, "规则", "制度", "原图", "红线", "口径纠正", "门槛", "锁仓", "底仓", "提现限制", "增值单", "所在地纠正", "称呼", "规范", "时间节点", "入档"):
		return "rule"
	case containsAnySubstr(titleLow, "话术", "反驳", "破冰", "口吻", "微调", "语气库"):
		return "playbook"
	case containsAnySubstr(head, "更新记录", "协作与更新", "版本记录", "修改日志", "修订记录", "变更记录", "交接记录", "待办清单", "更新日志"):
		return "log"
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

// SplitMemoryArchiveChunks parses a Markdown memory archive (including learned addenda, Quick Q&As,
// and Daily Briefings) into fine-grained scenario, rule, table, briefing, and profile chunks.
func SplitMemoryArchiveChunks(fullText string) []MemoryChunk {
	text := strings.TrimSpace(strings.ReplaceAll(fullText, "\r\n", "\n"))
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")

	var headings [4]string
	var chunks []MemoryChunk

	curLeaf := ""
	inProfileLeaf := false
	var buf []string

	flush := func() {
		body := strings.TrimSpace(strings.Join(buf, "\n"))
		buf = nil
		if body == "" || mdDividerOnlyRe.MatchString(body) {
			curLeaf = ""
			inProfileLeaf = false
			return
		}
		if len([]rune(body)) < 8 {
			curLeaf = ""
			inProfileLeaf = false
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
		inProfileLeaf = false
	}

	isTableRow := func(trimmed string) bool {
		return strings.HasPrefix(trimmed, "|") && strings.Count(trimmed, "|") >= 2
	}

	for i := 0; i < len(lines); i++ {
		rawLine := lines[i]
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "<!--") && strings.HasSuffix(trimmed, "-->") {
			continue
		}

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

		// 4) Top-level or 2-space-indented bold scenario/item bullet (handles Google Docs Markdown exports):
		// - Keep genuine profile sub-fields ("背景与进展", "应对要点") merged inside their parent customer profile
		//   even across blank lines or varying bullet indentation.
		// - Break out into a fresh independent chunk whenever a 2-space bold bullet is a standalone rule/speech/record!
		leadingSpaces := len(rawLine) - len(strings.TrimLeft(rawLine, " \t"))
		if leadingSpaces <= 2 {
			if m := mdBoldBulletRe.FindStringSubmatch(trimmed); len(m) == 3 {
				candidateLeaf := cleanMarkdownHeading(m[1])
				if inProfileLeaf && !mdProfileItemHeadRe.MatchString(candidateLeaf) && !isGlobalKnowledgeTitle(candidateLeaf) && isProfileSubFieldTitle(candidateLeaf) {
					buf = append(buf, rawLine)
					continue
				}
				flush()
				curLeaf = candidateLeaf
				inProfileLeaf = mdProfileItemHeadRe.MatchString(curLeaf)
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
	"应该": {}, "知道": {}, "觉得": {}, "感觉": {}, "明天": {},
	"这边": {}, "那边": {}, "哈哈": {}, "好的": {}, "嗯嗯": {}, "谢谢": {}, "您好": {},
	"你好": {}, "请问": {}, "一下吧": {}, "有没有": {}, "能不能": {}, "是不是": {},
}

// Universal generic Chinese sales/customer-service synonym clusters (zero private terms).
// When a customer's query matches any cue in a cluster, companion concepts are added as
// retrieval expansion tokens so natural phrasing reliably hits formal playbook & briefing chunks.
var universalScenarioSynonymClusters = [][]string{
	{
		"做市场", "搞市场", "跑市场", "发展市场", "发展团队", "市场", "拓客", "拓展", "推广", "拉人", "招人", "拉新",
		"引流", "开发客户", "带团队", "做团队", "团队", "发圈", "朋友圈", "邀约", "邀请",
		"分享", "转介绍", "地推", "裂变", "起步", "怎么干", "怎么做", "怎么推", "怎么拓", "从哪入手", "方法", "实操",
	},
	{
		"收益", "赚钱", "赚多少", "盈利", "利润", "回报", "复利", "分红", "利息", "奖励",
		"提成", "佣金", "返佣", "分润", "补助", "补贴", "工资", "底薪", "收入", "待遇",
		"政策", "阶梯", "级别", "升级", "业绩", "绩效奖", "绩效",
	},
	{
		"报销", "吃饭", "请客", "聚餐", "餐补", "团建", "饭钱", "路费", "油费", "差旅",
		"车费", "开车", "补贴", "费用", "扶持", "活动", "经费", "工作室", "物资",
	},
	{
		"骗人", "骗子", "骗局", "传销", "资金盘", "跑路", "合法", "合规", "靠谱", "安全",
		"真假", "质疑", "怀疑", "反驳", "担心", "怕亏", "亏了", "赔了", "亏损", "包赔",
		"保障", "风控", "稳不稳", "风险", "背书", "信任", "执照", "平安保险", "抖音", "网红带货", "流量",
	},
	{
		"充值", "入金", "打款", "转账", "提现", "提款", "出金", "到账", "手续费", "额度",
		"加仓", "升仓", "本金", "钱包", "账户", "绑卡",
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
		"讲了什么", "讲啥", "讲了啥", "说了什么", "说了啥", "讲话", "演讲", "开会", "会议",
		"群里讲", "大群讲", "通知", "公告", "重点", "纪要", "总结", "总览",
	},
	{
		"亏损", "亏了", "赔了", "兜底", "包赔", "补偿", "补亏", "登记损失", "找客服登记",
		"当天申请", "当天补偿", "过时不候", "隔天", "第二天", "忘了登记", "还能补吗",
	},
	{
		"手续费", "提款手续费", "提现手续费", "手续费高", "扣这么多", "扣得多", "抽成",
		"为什么收手续费", "兜底", "包赔", "实盘",
	},
	{
		"不分享", "不想分享", "不拉人", "不发展", "不做团队", "会被开除", "会被踢", "强制", "强迫",
		"投资理念", "合作共赢", "交易为辅", "团队为主", "无本投资", "本金一倍", "提款展示", "保底收入",
	},
	{
		"上线", "不上线", "上线率", "看群", "在群里", "群里学习", "听课", "自主确认",
		"代操作", "私下转发", "降层", "4层仓", "四层仓", "不上进", "不学习", "端正态度",
		"态度", "开除", "降级", "交易为辅", "团队为主",
	},
	{
		"交易时间", "13点", "19点", "周末", "休市", "节假日", "理财", "0.3",
		"800", "起提", "到账时间", "72小时", "5%", "运营费", "30%",
		"外省", "异地", "机票", "高铁", "住宿", "额外奖励", "生日", "生日福利", "身份证",
	},
	{
		"清退", "退本清退", "冻结", "封号", "虚假报餐", "假报餐", "报假餐", "开小号", "一拖五",
		"套取福利", "吵闹", "为难客服", "蛮横", "红线", "严肃处理",
	},
	{
		"实盘", "实盘交易", "有亏有赚", "浮动", "月回报", "月收益", "静态收益", "静态",
		"不能随便加仓", "加仓有要求", "复利升仓", "红利期", "空白市场", "新板块", "官网更新", "官网地址",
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

var (
	dateYMDRe        = regexp.MustCompile(`(\d{4})[-/.年](\d{1,2})[-/.月](\d{1,2})(?:[日号])?`)
	dateZhMDRe       = regexp.MustCompile(`(\d{1,2})月(\d{1,2})(?:[日号])?`)
	dateDashMDRe     = regexp.MustCompile(`(?:^|[^0-9])(0?[1-9]|1[0-2])[-](0?[1-9]|[12]\d|3[01])(?:$|[^0-9])`)
	briefingAskCueRe = regexp.MustCompile(`讲了什么|讲啥|讲了啥|说了什么|说了啥|讲话|演讲|开会|会议|群里讲|大群讲|重点|纪要|总结|公告|通知`)
)

// extractCanonicalDateTags extracts normalized "dMMDD" tags (e.g. "d1202") from explicit calendar dates,
// and optionally expands Beijing relative day words (今天/昨天/昨晚/前天) when expandRelative is true.
func extractCanonicalDateTags(raw string, now time.Time, expandRelative bool) (map[string]bool, bool) {
	tags := make(map[string]bool)
	hasExplicit := false
	addMD := func(m, d int, explicit bool) {
		if m >= 1 && m <= 12 && d >= 1 && d <= 31 {
			tags[fmt.Sprintf("d%02d%02d", m, d)] = true
			if explicit {
				hasExplicit = true
			}
		}
	}
	for _, m := range dateYMDRe.FindAllStringSubmatch(raw, -1) {
		mo, _ := strconv.Atoi(m[2])
		dy, _ := strconv.Atoi(m[3])
		addMD(mo, dy, true)
	}
	for _, m := range dateZhMDRe.FindAllStringSubmatch(raw, -1) {
		mo, _ := strconv.Atoi(m[1])
		dy, _ := strconv.Atoi(m[2])
		addMD(mo, dy, true)
	}
	for _, m := range dateDashMDRe.FindAllStringSubmatch(raw, -1) {
		mo, _ := strconv.Atoi(m[1])
		dy, _ := strconv.Atoi(m[2])
		addMD(mo, dy, true)
	}
	if expandRelative {
		if containsAnySubstr(raw, "今天", "今日", "今晚") {
			addMD(int(now.Month()), now.Day(), false)
		}
		if containsAnySubstr(raw, "昨天", "昨日", "昨晚", "昨儿") {
			y := now.AddDate(0, 0, -1)
			addMD(int(y.Month()), y.Day(), false)
		}
		if containsAnySubstr(raw, "前天", "前日", "前晚") {
			b := now.AddDate(0, 0, -2)
			addMD(int(b.Month()), b.Day(), false)
		}
	}
	return tags, hasExplicit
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

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isShortASCIIPrefixTag(s string) bool {
	r := []rune(s)
	if len(r) == 0 || len(r) > 6 {
		return false
	}
	for _, ch := range r {
		if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')) {
			return false
		}
	}
	return true
}

func isRegionOrGroupTag(s string) bool {
	for _, suf := range []string{"区", "组", "省", "市", "队", "部", "群", "线", "片"} {
		if strings.HasSuffix(s, suf) {
			return true
		}
	}
	return false
}

// extractContactNameKeys returns high-specificity identity tokens for the target customer ONLY:
// excludes trailing recommender names/phones (after the customer's first 7+ digit phone),
// numeric sequence prefixes (e.g. "01", "2026"), and shared team/region tags (e.g. "区组", "华东区", "VIP")
// whenever a specific personal name token exists, preventing cross-customer profile collisions.
func extractContactNameKeys(contactName string) []string {
	raw := strings.TrimSpace(contactName)
	if raw == "" {
		return nil
	}
	ownPhone := contactPhoneSplitRe.FindString(raw)
	primary := primaryContactDisplayName(raw)
	if primary == "" {
		primary = raw
	}
	parts := strings.FieldsFunc(primary, func(r rune) bool {
		switch r {
		case ' ', '\t', '-', '_', '/', '|', '·', '—', '(', ')', '（', '）', '[', ']', '【', '】', ',', '，', ':', '：':
			return true
		}
		return false
	})
	seen := make(map[string]struct{}, len(parts)+3)
	out := make([]string, 0, len(parts)+3)
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if len([]rune(s)) < 2 {
			return
		}
		switch s {
		case "客户", "好友", "微信", "联系人", "团队", "新人", "代理", "群友", "默认", "vip", "svip", "会员", "老师", "朋友", "伙伴":
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}

	personal := make([]string, 0, len(parts))
	groupTags := make([]string, 0, len(parts))
	for _, p := range parts {
		pl := strings.ToLower(strings.TrimSpace(p))
		if len([]rune(pl)) < 2 {
			continue
		}
		if isAllASCIIDigits(pl) && len(pl) <= 6 {
			continue
		}
		switch pl {
		case "客户", "好友", "微信", "联系人", "团队", "新人", "代理", "群友", "默认", "vip", "svip", "会员", "老师", "朋友", "伙伴":
			continue
		}
		if isShortASCIIPrefixTag(pl) || isRegionOrGroupTag(pl) {
			groupTags = append(groupTags, pl)
		} else {
			personal = append(personal, pl)
		}
	}

	add(primary)
	if ownPhone != "" {
		add(ownPhone)
	}
	if len(personal) > 0 {
		for _, p := range personal {
			add(p)
			// Allow 3-char Han nickname with trailing honorific (e.g. "老周哥" -> "老周") to match profile
			pr := []rune(p)
			if len(pr) == 3 && (pr[2] == '哥' || pr[2] == '姐' || pr[2] == '叔' || pr[2] == '姨') {
				add(string(pr[:2]))
			}
		}
	} else {
		for _, g := range groupTags {
			add(g)
		}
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
		if containsAnySubstr(core, "市场", "报销", "提现", "提款", "发圈", "骗人", "收益", "复利", "加仓", "团队", "拓展", "推广", "奖励", "补助", "亏损", "包赔", "开会", "讲话") {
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
	case "briefing":
		return 1.70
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
	case "style_group":
		return 0.0
	default:
		return 1.0
	}
}

func chunkKindDisplayName(kind string) string {
	switch kind {
	case "briefing":
		return "每日讲话永久记忆"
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
	case "style_group":
		return "大群修辞模板"
	case "log":
		return "历史记录"
	default:
		return "档案条目"
	}
}

// RetrieveRelevantMemoryChunks runs sub-millisecond local hybrid retrieval over a Markdown
// memory archive, returning the highest-signal scenario, briefing, playbook, rule, and contact-profile
// chunks for the current customer conversation.
func RetrieveRelevantMemoryChunks(fullText, contactName string, messages []ChatMessageContext, maxChunks int) []RetrievedMemoryChunk {
	chunks := SplitMemoryArchiveChunks(fullText)
	if len(chunks) == 0 {
		return nil
	}
	if maxChunks <= 0 {
		maxChunks = 8
	}

	nowCN := memoryNowFunc()
	latestBurst, recentCtx := extractRetrievalQueryText(messages)
	queryTokens := make(map[string]float64, 64)
	extractWeightedQueryTokens(latestBurst, 3.0, queryTokens)
	extractWeightedQueryTokens(recentCtx, 1.0, queryTokens)
	queryDateTags, hasExplicitDate := extractCanonicalDateTags(latestBurst, nowCN, true)
	isBriefingAsk := briefingAskCueRe.MatchString(latestBurst)
	contactKeys := extractContactNameKeys(contactName)

	if len(queryTokens) == 0 && len(queryDateTags) == 0 && len(contactKeys) == 0 {
		return nil
	}

	type scored struct {
		idx   int
		chunk MemoryChunk
		score float64
	}
	results := make([]scored, 0, len(chunks))

	for idx, ch := range chunks {
		// Group-meeting rhetoric templates must never pollute 1-on-1 private chat retrieval
		if ch.Kind == "style_group" {
			continue
		}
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

		// Canonical Chinese calendar date & relative day matching (e.g. "12月2日" / "昨天" <-> "2026-12-02")
		if len(queryDateTags) > 0 {
			headDates, _ := extractCanonicalDateTags(ch.SectionPath+" "+ch.Title, nowCN, false)
			bodyDates, _ := extractCanonicalDateTags(ch.Content, nowCN, false)
			titleDateHit := false
			bodyDateHit := false
			for dTag := range queryDateTags {
				if headDates[dTag] {
					titleDateHit = true
				}
				if bodyDates[dTag] {
					bodyDateHit = true
				}
			}
			if titleDateHit {
				score += 24.0
				if ch.Kind == "briefing" && isBriefingAsk && strings.Contains(ch.Title, "每日讲话总览") {
					score += 18.0
				}
			} else if bodyDateHit {
				score += 10.0
			} else if ch.Kind == "briefing" && len(headDates) > 0 && (hasExplicitDate || isBriefingAsk) {
				// Disambiguate different dates when customer explicitly asks about one day's briefing
				score *= 0.45
			}
		} else if ch.Kind == "briefing" && isBriefingAsk && strings.Contains(ch.Title, "每日讲话总览") {
			score += 8.0
		}

		// Contact-name专属档案匹配 & 防止其他客户档案串联干扰
		contactHits := 0
		for _, ck := range contactKeys {
			if strings.Contains(rawHeadLow, ck) || strings.Contains(rawBodyLow, ck) {
				contactHits++
			}
		}
		if contactHits > 0 {
			if ch.Kind == "profile" {
				score += 24.0 + 8.0*float64(contactHits-1)
			} else {
				score += 4.5
			}
		} else if ch.Kind == "profile" {
			// Other customers' profiles must never pollute this customer's reply
			score *= 0.05
		}

		// Kind weighting (boosts briefing/quick_qa/learned/playbook/rule, strongly down-weights routine logs)
		score *= chunkKindMultiplier(ch.Kind)

		// Mild length normalization so concise scenario & atomic briefing cards aren't drowned out by huge blocks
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

	const maxTotalRunes = 4200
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
