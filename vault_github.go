package main

import (
	"bytes"
	"context"
	"encoding/base64"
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
	vaultCacheDirName    = "vault_cache"
	vaultDefaultAPIBase  = "https://api.github.com"
	vaultFlushDebounce   = 12 * time.Second
	vaultVerifyCacheTTL  = 30 * time.Minute
	vaultMaxRawFileBytes = 2 * 1024 * 1024
)

// VaultStatus summarizes the Private Knowledge Vault mirror, active zero-token transport, and auto-upload queue.
type VaultStatus struct {
	Configured           bool   `json:"configured"`
	TransportMode        string `json:"transport_mode"` // "cloud_relay" | "git_ssh" | "github_pat" | "local_only"
	CloudRelayURL        string `json:"cloud_relay_url,omitempty"`
	RemoteGitHubMirror   bool   `json:"remote_github_mirror"`
	RemoteGitHubRepo     string `json:"remote_github_repo,omitempty"`
	AutoUpload           bool   `json:"auto_upload"`
	Repo                 string `json:"repo"`
	Branch               string `json:"branch"`
	VerifiedPrivate      bool   `json:"verified_private"`
	ArchivedPrivateChats int    `json:"archived_private_chats"`
	ArchivedGroupChats   int    `json:"archived_group_chats"`
	ArchivedMessages     int    `json:"archived_messages"`
	PendingUploads       int    `json:"pending_uploads"`
	LastUploadAt         string `json:"last_upload_at,omitempty"`
	LastSyncAt           string `json:"last_sync_at,omitempty"`
	LastError            string `json:"last_error,omitempty"`
}

// VaultRawChatHit represents one matching historical Q&A pair retrieved from raw_chats/ in the vault mirror.
type VaultRawChatHit struct {
	RelPath      string   `json:"rel_path"`
	ChatType     string   `json:"chat_type"`
	Question     string   `json:"question"`
	HumanReply   string   `json:"human_reply"`
	Score        float64  `json:"score"`
	MatchedTerms []string `json:"matched_terms,omitempty"`
}

// VaultService manages the local offline-first mirror (data/vault_cache/) and automatic
// background synchronization via zero-token cloud relay, single-repo SSH Deploy Key, or GitHub REST PAT.
type VaultService struct {
	bot               *Bot
	appDir            string
	apiBase           string
	gitRemoteOverride string
	httpClient        *http.Client

	mu                  sync.Mutex
	gitMu               sync.Mutex
	pendingPaths        map[string]string // relPath -> commit message
	verifiedKey         string
	verifiedPrivate     bool
	verifiedAt          time.Time
	remoteGitHubMirror  bool
	remoteGitHubRepo    string
	initialBackfillDone bool
	lastUploadAt        string
	lastSyncAt          string
	lastError           string
	workerStarted       bool
	flushNotify         chan struct{}
}

func NewVaultService(bot *Bot, appDir string) *VaultService {
	vs := &VaultService{
		bot:          bot,
		appDir:       appDir,
		apiBase:      vaultDefaultAPIBase,
		httpClient:   &http.Client{Timeout: 25 * time.Second},
		pendingPaths: make(map[string]string),
		flushNotify:  make(chan struct{}, 1),
	}
	_ = os.MkdirAll(vs.CacheDir(), 0700)
	return vs
}

func (v *VaultService) CacheDir() string {
	return filepath.Join(v.appDir, vaultCacheDirName)
}

func (v *VaultService) LocalPath(relPath string) string {
	clean := filepath.Clean(strings.TrimLeft(strings.ReplaceAll(relPath, "\\", "/"), "/"))
	return filepath.Join(v.CacheDir(), filepath.FromSlash(clean))
}

func (v *VaultService) IsConfigured(cfg Config) bool {
	return v.ResolveTransportMode(cfg) != "local_only"
}

func (v *VaultService) Snapshot(cfg Config) VaultStatus {
	privCnt, grpCnt, msgCnt := v.countLocalArchivedStats()
	mode := v.ResolveTransportMode(cfg)
	v.mu.Lock()
	pending := len(v.pendingPaths)
	verKey := v.verifiedKey
	verPriv := v.verifiedPrivate
	remGHMirror := v.remoteGitHubMirror
	remGHRepo := v.remoteGitHubRepo
	lastUp := v.lastUploadAt
	lastSy := v.lastSyncAt
	lastErr := v.lastError
	v.mu.Unlock()

	verified := false
	switch mode {
	case "git_ssh":
		wantSSH := "ssh|" + strings.ToLower(strings.TrimSpace(cfg.AIReplyVaultRepo))
		verified = verPriv && verKey == wantSSH
		remGHMirror = verified || remGHMirror
		if remGHRepo == "" {
			remGHRepo = strings.TrimSpace(cfg.AIReplyVaultRepo)
		}
	case "cloud_relay":
		wantCloud := "cloud|" + strings.TrimSpace(cfg.SyncServerURL)
		verified = verPriv && verKey == wantCloud
	case "github_pat":
		wantKey := v.repoVerifyCacheKey(cfg)
		verified = verPriv && verKey != "" && verKey == wantKey
		remGHMirror = verified
		if remGHRepo == "" {
			remGHRepo = strings.TrimSpace(cfg.AIReplyVaultRepo)
		}
	}

	cloudDisplay := ""
	if mode == "cloud_relay" {
		if u, err := normalizeRemoteServerURL(cfg.SyncServerURL); err == nil {
			cloudDisplay = u
		} else {
			cloudDisplay = strings.TrimSpace(cfg.SyncServerURL)
		}
	}

	return VaultStatus{
		Configured:           mode != "local_only",
		TransportMode:        mode,
		CloudRelayURL:        cloudDisplay,
		RemoteGitHubMirror:   remGHMirror,
		RemoteGitHubRepo:     remGHRepo,
		AutoUpload:           cfg.AIReplyVaultAutoUpload,
		Repo:                 cfg.AIReplyVaultRepo,
		Branch:               cfg.AIReplyVaultBranch,
		VerifiedPrivate:      verified,
		ArchivedPrivateChats: privCnt,
		ArchivedGroupChats:   grpCnt,
		ArchivedMessages:     msgCnt,
		PendingUploads:       pending,
		LastUploadAt:         lastUp,
		LastSyncAt:           lastSy,
		LastError:            lastErr,
	}
}

func (v *VaultService) repoVerifyCacheKey(cfg Config) string {
	if strings.TrimSpace(cfg.AIReplyVaultRepo) == "" || strings.TrimSpace(cfg.AIReplyVaultToken) == "" {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(cfg.AIReplyVaultRepo)) + "|" + shortSHA256([]byte(cfg.AIReplyVaultToken))[:12]
}

var (
	vaultMidCommentRe = regexp.MustCompile(`<!--\s*mid:([^\s>]+)\s*-->`)
	vaultUnsafeNameRe = regexp.MustCompile(`[\\/:*?"<>|\r\n\t]+`)
	vaultChatLineRe   = regexp.MustCompile(`^- \[([^\]]+)\]\s+\*\*([^*]+)\*\*[:：]\s*(.+)$`)
)

func sanitizeVaultFileName(raw string) string {
	s := strings.TrimSpace(raw)
	s = vaultUnsafeNameRe.ReplaceAllString(s, "_")
	s = strings.Join(strings.Fields(s), "_")
	s = strings.Trim(s, "._- ")
	if s == "" {
		return "chat"
	}
	r := []rune(s)
	if len(r) > 22 {
		s = string(r[:22])
	}
	return s
}

func extractVaultLineMid(line string) string {
	if m := vaultMidCommentRe.FindStringSubmatch(line); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func vaultMsgDedupID(m ChatMessageContext) string {
	if id := strings.TrimSpace(m.Mid); id != "" {
		return id
	}
	fp := shortSHA256([]byte(m.Role + "|" + strings.TrimSpace(m.Sender) + "|" + strings.TrimSpace(m.Time) + "|" + strings.TrimSpace(m.Text)))[:14]
	return "fp_" + fp
}

func formatVaultChatLine(m ChatMessageContext) string {
	txt := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(m.Text, "\r\n", " "), "\n", " / "))
	if txt == "" {
		if len(m.ImageURLs) > 0 {
			txt = "[图片]"
		} else {
			return ""
		}
	}
	ts := strings.TrimSpace(m.Time)
	if ts == "" {
		ts = time.Now().Format("2006-01-02 15:04:05")
	}
	who := "客户"
	switch m.Role {
	case "self":
		who = "我方(人工)"
	case "system":
		who = "系统"
	default:
		if snd := strings.TrimSpace(m.Sender); snd != "" && snd != "客户" {
			who = "对方(" + truncateRunes(snd, 14) + ")"
		}
	}
	mid := vaultMsgDedupID(m)
	return fmt.Sprintf("- [%s] **%s**：%s <!-- mid:%s -->", ts, who, txt, mid)
}

// MergeRawChatMarkdown merges two raw chat transcript files without losing or duplicating any mid.
func MergeRawChatMarkdown(remoteRaw, localRaw []byte) []byte {
	remoteText := strings.TrimSpace(strings.ReplaceAll(string(remoteRaw), "\r\n", "\n"))
	localText := strings.TrimSpace(strings.ReplaceAll(string(localRaw), "\r\n", "\n"))
	if remoteText == "" {
		return []byte(localText + "\n")
	}
	if localText == "" {
		return []byte(remoteText + "\n")
	}
	seenMids := make(map[string]struct{})
	seenPlain := make(map[string]struct{})
	var headerLines []string
	var bodyLines []string

	collect := func(text string, keepHeader bool) {
		for _, line := range strings.Split(text, "\n") {
			t := strings.TrimSpace(line)
			if t == "" {
				continue
			}
			if strings.HasPrefix(t, "#") || strings.HasPrefix(t, ">") {
				if keepHeader {
					headerLines = append(headerLines, t)
				}
				continue
			}
			if mid := extractVaultLineMid(t); mid != "" {
				if _, dup := seenMids[mid]; dup {
					continue
				}
				seenMids[mid] = struct{}{}
				bodyLines = append(bodyLines, t)
				continue
			}
			if _, dup := seenPlain[t]; dup {
				continue
			}
			seenPlain[t] = struct{}{}
			bodyLines = append(bodyLines, t)
		}
	}
	collect(remoteText, true)
	collect(localText, len(headerLines) == 0)

	var sb strings.Builder
	for _, h := range headerLines {
		sb.WriteString(h)
		sb.WriteString("\n")
	}
	if len(headerLines) > 0 {
		sb.WriteString("\n")
	}
	for _, b := range bodyLines {
		sb.WriteString(b)
		sb.WriteString("\n")
	}
	return []byte(sb.String())
}

// AppendRawChatTranscript incrementally appends complete scanned private or group messages to the local
// vault mirror (strictly deduplicated by message mid) and enqueues automatic GitHub upload.
func (v *VaultService) AppendRawChatTranscript(chatType, chatID, chatName string, msgs []ChatMessageContext) (int, string, error) {
	if len(msgs) == 0 {
		return 0, "", nil
	}
	subDir := "private"
	prefix := "chat"
	typeLabel := "私聊"
	if chatType == "group" {
		subDir = "groups"
		prefix = "group"
		typeLabel = "群聊"
	}
	cid := strings.TrimSpace(chatID)
	if cid == "" {
		cid = strings.TrimSpace(chatName)
	}
	if cid == "" {
		return 0, "", errors.New("会话标识为空")
	}
	hash8 := shortSHA256([]byte(subDir + ":" + cid))[:8]
	safeName := sanitizeVaultFileName(chatName)
	month := time.Now().Format("2006-01")
	relPath := fmt.Sprintf("raw_chats/%s/%s/%s_%s_%s.md", subDir, month, prefix, hash8, safeName)
	fullPath := v.LocalPath(relPath)

	existingBytes, _ := os.ReadFile(fullPath)
	existingText := strings.TrimSpace(strings.ReplaceAll(string(existingBytes), "\r\n", "\n"))
	existingMids := make(map[string]struct{})
	if existingText != "" {
		for _, line := range strings.Split(existingText, "\n") {
			if mid := extractVaultLineMid(line); mid != "" {
				existingMids[mid] = struct{}{}
			}
		}
	}

	var newLines []string
	for _, m := range msgs {
		if m.Role == "system" {
			continue
		}
		mid := vaultMsgDedupID(m)
		if _, dup := existingMids[mid]; dup {
			continue
		}
		line := formatVaultChatLine(m)
		if line == "" {
			continue
		}
		existingMids[mid] = struct{}{}
		newLines = append(newLines, line)
	}
	if len(newLines) == 0 {
		return 0, relPath, nil
	}

	var sb strings.Builder
	if existingText == "" {
		sb.WriteString(fmt.Sprintf("# %s归档：%s\n", typeLabel, strings.TrimSpace(chatName)))
		sb.WriteString(fmt.Sprintf("> chat_id_hash: `%s` | type: `%s` | month: `%s`\n\n", hash8, subDir, month))
	} else {
		sb.WriteString(existingText)
		sb.WriteString("\n")
	}
	for _, l := range newLines {
		sb.WriteString(l)
		sb.WriteString("\n")
	}

	if err := os.MkdirAll(filepath.Dir(fullPath), 0700); err != nil {
		return 0, relPath, err
	}
	if err := atomicWritePrivateFile(fullPath, []byte(sb.String())); err != nil {
		return 0, relPath, err
	}

	v.EnqueueUpload(relPath, fmt.Sprintf("archive(%s): +%d msgs [%s]", subDir, len(newLines), hash8))
	return len(newLines), relPath, nil
}

// WriteLocalAndQueue writes a file to data/vault_cache/<relPath> and enqueues automatic GitHub upload.
func (v *VaultService) WriteLocalAndQueue(relPath string, content []byte, commitMsg string) error {
	clean := strings.TrimLeft(strings.ReplaceAll(relPath, "\\", "/"), "/")
	if clean == "" || strings.Contains(clean, "..") {
		return errors.New("非法仓库相对路径")
	}
	fullPath := v.LocalPath(clean)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0700); err != nil {
		return err
	}
	if err := atomicWritePrivateFile(fullPath, content); err != nil {
		return err
	}
	v.EnqueueUpload(clean, commitMsg)
	return nil
}

// EnqueueUpload marks a local vault file for automatic background upload to the private GitHub repository.
func (v *VaultService) EnqueueUpload(relPath, commitMsg string) {
	clean := strings.TrimLeft(strings.ReplaceAll(relPath, "\\", "/"), "/")
	if clean == "" {
		return
	}
	if strings.TrimSpace(commitMsg) == "" {
		commitMsg = "sync: update " + clean
	}
	v.mu.Lock()
	v.pendingPaths[clean] = commitMsg
	v.mu.Unlock()
	select {
	case v.flushNotify <- struct{}{}:
	default:
	}
}

func (v *VaultService) countLocalArchivedStats() (privChats, grpChats, msgCount int) {
	walkDir := func(sub string, isGroup bool) {
		root := v.LocalPath("raw_chats/" + sub)
		_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil || info == nil || info.IsDir() || !strings.HasSuffix(strings.ToLower(info.Name()), ".md") {
				return nil
			}
			if isGroup {
				grpChats++
			} else {
				privChats++
			}
			if info.Size() <= vaultMaxRawFileBytes {
				if raw, rerr := os.ReadFile(p); rerr == nil {
					msgCount += bytes.Count(raw, []byte("<!-- mid:"))
				}
			}
			return nil
		})
	}
	walkDir("private", false)
	walkDir("groups", true)
	return privChats, grpChats, msgCount
}

func (v *VaultService) parseOwnerRepo(repo string) (string, string, error) {
	slug := normalizeGitHubRepoSlug(repo)
	parts := strings.Split(slug, "/")
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", "", errors.New("仓库格式无效，请填写「owner/repo」（例如：yourname/private-chat-vault）")
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), nil
}

func (v *VaultService) newGitHubRequest(ctx context.Context, method, fullURL, token string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "AutoChat/"+AppVersion)
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// VerifyPrivateRepo checks GitHub connectivity and STRICTLY enforces that the target repository is PRIVATE.
// Uploading raw customer chat logs to a public repository is unconditionally blocked!
func (v *VaultService) VerifyPrivateRepo(ctx context.Context, cfg Config, forceRefresh bool) (bool, string, error) {
	owner, repo, err := v.parseOwnerRepo(cfg.AIReplyVaultRepo)
	if err != nil {
		return false, "", err
	}
	token := strings.TrimSpace(cfg.AIReplyVaultToken)
	if token == "" {
		return false, "", errors.New("请先填写私有 GitHub 仓库的 Personal Access Token（需 Contents 读写权限）")
	}

	cacheKey := v.repoVerifyCacheKey(cfg)
	if !forceRefresh {
		v.mu.Lock()
		if v.verifiedKey == cacheKey && v.verifiedPrivate && time.Since(v.verifiedAt) < vaultVerifyCacheTTL {
			v.mu.Unlock()
			return true, owner + "/" + repo, nil
		}
		v.mu.Unlock()
	}

	apiBase := strings.TrimRight(strings.TrimSpace(v.apiBase), "/")
	if apiBase == "" {
		apiBase = vaultDefaultAPIBase
	}
	u := fmt.Sprintf("%s/repos/%s/%s", apiBase, url.PathEscape(owner), url.PathEscape(repo))
	req, err := v.newGitHubRequest(ctx, http.MethodGet, u, token, nil)
	if err != nil {
		return false, "", err
	}
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return false, "", fmt.Errorf("连接 GitHub API 失败: %w", err)
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return false, "", fmt.Errorf("GitHub Token 鉴权失败 (HTTP %d)，请检查 Token 是否有效且具备该私有仓库的 Contents 读写权限", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNotFound {
		return false, "", fmt.Errorf("未找到仓库 %s/%s（HTTP 404），请核对仓库名或确认 Token 已授权访问该私有仓库", owner, repo)
	}
	if resp.StatusCode != http.StatusOK {
		return false, "", fmt.Errorf("校验仓库失败 (HTTP %d): %s", resp.StatusCode, truncateRunes(string(bodyBytes), 160))
	}
	var meta struct {
		FullName      string `json:"full_name"`
		Private       bool   `json:"private"`
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(bodyBytes, &meta); err != nil {
		return false, "", fmt.Errorf("解析仓库信息失败: %w", err)
	}
	if !meta.Private {
		v.mu.Lock()
		v.verifiedKey = cacheKey
		v.verifiedPrivate = false
		v.verifiedAt = time.Now()
		v.lastError = "安全拦截：目标仓库为公开仓库（PUBLIC），已拒绝上传聊天记录"
		v.mu.Unlock()
		return false, meta.FullName, errors.New("安全拦截：目标仓库是公开仓库（PUBLIC）！为严防客户聊天记录泄密，仅允许上传至私有仓库（private: true）")
	}

	v.mu.Lock()
	v.verifiedKey = cacheKey
	v.verifiedPrivate = true
	v.verifiedAt = time.Now()
	v.lastError = ""
	v.mu.Unlock()
	return true, meta.FullName, nil
}

func encodeGitHubContentsPath(relPath string) string {
	clean := strings.TrimLeft(strings.ReplaceAll(relPath, "\\", "/"), "/")
	segs := strings.Split(clean, "/")
	out := make([]string, 0, len(segs))
	for _, s := range segs {
		if s == "" {
			continue
		}
		out = append(out, url.PathEscape(s))
	}
	return strings.Join(out, "/")
}

// GetVaultFile fetches a file's raw bytes and current Git blob SHA from the private GitHub repository.
func (v *VaultService) GetVaultFile(ctx context.Context, cfg Config, relPath string) (content []byte, sha string, exists bool, err error) {
	owner, repo, err := v.parseOwnerRepo(cfg.AIReplyVaultRepo)
	if err != nil {
		return nil, "", false, err
	}
	branch := strings.TrimSpace(cfg.AIReplyVaultBranch)
	if branch == "" {
		branch = "main"
	}
	apiBase := strings.TrimRight(strings.TrimSpace(v.apiBase), "/")
	if apiBase == "" {
		apiBase = vaultDefaultAPIBase
	}
	u := fmt.Sprintf("%s/repos/%s/%s/contents/%s?ref=%s",
		apiBase, url.PathEscape(owner), url.PathEscape(repo), encodeGitHubContentsPath(relPath), url.QueryEscape(branch))
	req, err := v.newGitHubRequest(ctx, http.MethodGet, u, cfg.AIReplyVaultToken, nil)
	if err != nil {
		return nil, "", false, err
	}
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return nil, "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, "", false, nil
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if resp.StatusCode != http.StatusOK {
		return nil, "", false, fmt.Errorf("读取仓库文件 %s 失败 (HTTP %d): %s", relPath, resp.StatusCode, truncateRunes(string(raw), 160))
	}
	var env struct {
		SHA      string `json:"sha"`
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, "", false, err
	}
	cleanedB64 := strings.ReplaceAll(strings.ReplaceAll(env.Content, "\n", ""), "\r", "")
	decoded, decErr := base64.StdEncoding.DecodeString(cleanedB64)
	if decErr != nil {
		return nil, env.SHA, true, decErr
	}
	return decoded, env.SHA, true, nil
}

// UpsertVaultFile pushes localContent to the private GitHub repository with automatic private-repo verification,
// optional remote merge, and automatic 409 SHA-conflict retry.
func (v *VaultService) UpsertVaultFile(
	ctx context.Context,
	cfg Config,
	relPath string,
	localContent []byte,
	commitMsg string,
	mergeFn func(remote, local []byte) []byte,
) ([]byte, error) {
	if _, _, err := v.VerifyPrivateRepo(ctx, cfg, false); err != nil {
		return nil, err
	}
	owner, repo, err := v.parseOwnerRepo(cfg.AIReplyVaultRepo)
	if err != nil {
		return nil, err
	}
	branch := strings.TrimSpace(cfg.AIReplyVaultBranch)
	if branch == "" {
		branch = "main"
	}
	apiBase := strings.TrimRight(strings.TrimSpace(v.apiBase), "/")
	if apiBase == "" {
		apiBase = vaultDefaultAPIBase
	}
	u := fmt.Sprintf("%s/repos/%s/%s/contents/%s",
		apiBase, url.PathEscape(owner), url.PathEscape(repo), encodeGitHubContentsPath(relPath))

	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		remoteBytes, sha, exists, gerr := v.GetVaultFile(ctx, cfg, relPath)
		if gerr != nil {
			return nil, gerr
		}
		finalBytes := localContent
		if exists && mergeFn != nil {
			finalBytes = mergeFn(remoteBytes, localContent)
		}
		if exists && bytes.Equal(bytes.TrimSpace(remoteBytes), bytes.TrimSpace(finalBytes)) {
			return finalBytes, nil
		}
		payload := map[string]any{
			"message": commitMsg,
			"content": base64.StdEncoding.EncodeToString(finalBytes),
			"branch":  branch,
		}
		if exists && sha != "" {
			payload["sha"] = sha
		}
		bodyJSON, _ := json.Marshal(payload)
		req, rerr := v.newGitHubRequest(ctx, http.MethodPut, u, cfg.AIReplyVaultToken, bytes.NewReader(bodyJSON))
		if rerr != nil {
			return nil, rerr
		}
		resp, derr := v.httpClient.Do(req)
		if derr != nil {
			lastErr = derr
			continue
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
		resp.Body.Close()

		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
			// Write merged result back to local cache if merge enriched it
			if !bytes.Equal(finalBytes, localContent) {
				full := v.LocalPath(relPath)
				_ = os.MkdirAll(filepath.Dir(full), 0700)
				_ = atomicWritePrivateFile(full, finalBytes)
			}
			return finalBytes, nil
		}
		if (resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusUnprocessableEntity) && attempt == 0 {
			lastErr = fmt.Errorf("HTTP %d SHA 冲突，正自动拉取远端合并重试", resp.StatusCode)
			continue
		}
		return nil, fmt.Errorf("上传私有仓库文件 %s 失败 (HTTP %d): %s", relPath, resp.StatusCode, truncateRunes(string(respBody), 180))
	}
	return nil, lastErr
}

// FlushPendingNow immediately uploads all queued local vault files via the active transport
// (zero-token cloud_relay, passwordless single-repo git_ssh, or optional GitHub REST PAT).
func (v *VaultService) FlushPendingNow(ctx context.Context, cfg Config, playbook *PlaybookBanditStore) (int, error) {
	switch v.ResolveTransportMode(cfg) {
	case "local_only":
		return 0, nil
	case "git_ssh":
		pushed, _, err := v.syncAllViaGitSSH(ctx, cfg, playbook)
		return pushed, err
	case "cloud_relay":
		return v.flushViaCloudRelay(ctx, cfg, playbook)
	}
	v.mu.Lock()
	if len(v.pendingPaths) == 0 {
		v.mu.Unlock()
		return 0, nil
	}
	batch := make(map[string]string, len(v.pendingPaths))
	for k, msg := range v.pendingPaths {
		batch[k] = msg
	}
	v.mu.Unlock()

	if _, _, err := v.VerifyPrivateRepo(ctx, cfg, false); err != nil {
		v.mu.Lock()
		v.lastError = err.Error()
		v.mu.Unlock()
		return 0, err
	}

	uploaded := 0
	var firstErr error
	for relPath, msg := range batch {
		if ctx.Err() != nil {
			break
		}
		raw, rerr := os.ReadFile(v.LocalPath(relPath))
		if rerr != nil {
			if os.IsNotExist(rerr) {
				v.mu.Lock()
				delete(v.pendingPaths, relPath)
				v.mu.Unlock()
			}
			continue
		}
		var mergeFn func(remote, local []byte) []byte
		switch {
		case strings.HasPrefix(relPath, "raw_chats/"):
			mergeFn = MergeRawChatMarkdown
		case relPath == playbookScenesRelPath && playbook != nil:
			mergeFn = MergePlaybookBankJSON
		}
		merged, uerr := v.UpsertVaultFile(ctx, cfg, relPath, raw, msg, mergeFn)
		if uerr != nil {
			if firstErr == nil {
				firstErr = uerr
			}
			continue
		}
		if relPath == playbookScenesRelPath && playbook != nil && len(merged) > 0 {
			_ = playbook.MergeFromRemoteJSON(merged)
		}
		uploaded++
		v.mu.Lock()
		if curMsg, ok := v.pendingPaths[relPath]; ok && curMsg == msg {
			delete(v.pendingPaths, relPath)
		}
		v.lastUploadAt = time.Now().Format("15:04:05")
		v.lastError = ""
		v.mu.Unlock()
	}

	if firstErr != nil {
		v.mu.Lock()
		v.lastError = firstErr.Error()
		v.mu.Unlock()
	}
	if uploaded > 0 && v.bot != nil {
		v.bot.Log("ok", "🏛️ 已自动同步 %d 份聊天/知识文件至私有 GitHub 仓库（%s）", uploaded, cfg.AIReplyVaultRepo)
		v.bot.broadcast("ai_vault", v.Snapshot(cfg))
	}
	return uploaded, firstErr
}

// SyncAllWithGitHub performs a full bidirectional sync (including backfill of all local chats,
// playbook_bank/scenes.json, and learned_memory.md) via the active transport mode.
func (v *VaultService) SyncAllWithGitHub(ctx context.Context, cfg Config, playbook *PlaybookBanditStore) (pushed int, pulled int, err error) {
	switch v.ResolveTransportMode(cfg) {
	case "git_ssh":
		return v.syncAllViaGitSSH(ctx, cfg, playbook)
	case "cloud_relay":
		return v.syncAllViaCloudRelay(ctx, cfg, playbook)
	case "local_only":
		return 0, 0, errors.New("尚未连接 AutoChat 云端服务器（请先在「日志设置 → 数据同步」填入你的云端地址即可免口令全自动上传；无云服务器也可展开下方高级设置填写 GitHub Token）")
	}

	if _, _, err := v.VerifyPrivateRepo(ctx, cfg, true); err != nil {
		return 0, 0, err
	}
	// 1. Pull & merge remote playbook_bank/scenes.json
	if playbook != nil {
		if remoteJSON, _, exists, gerr := v.GetVaultFile(ctx, cfg, playbookScenesRelPath); gerr == nil && exists && len(remoteJSON) > 0 {
			if merged := playbook.MergeFromRemoteJSON(remoteJSON); merged {
				pulled++
			}
		}
		// Queue latest merged local playbook bank for push if non-empty
		if raw, rerr := playbook.MarshalJSON(); rerr == nil && len(raw) > 0 {
			_ = v.WriteLocalAndQueue(playbookScenesRelPath, raw, "sync(playbook): bidirectional scenes probability merge")
		}
	}
	// 2. Pull & sync knowledge/learned_memory.md
	if remoteLearned, _, exists, gerr := v.GetVaultFile(ctx, cfg, "knowledge/learned_memory.md"); gerr == nil && exists {
		remoteStr := strings.TrimSpace(string(remoteLearned))
		localStr := strings.TrimSpace(LoadLearnedMemory(v.appDir))
		if remoteStr != "" && localStr == "" && !strings.HasPrefix(remoteStr, "# AutoChat 进化记忆增量") {
			if _, serr := SaveLearnedMemoryRaw(v.appDir, remoteStr); serr == nil {
				pulled++
			}
		} else if localStr != "" {
			_ = v.WriteLocalAndQueue("knowledge/learned_memory.md", []byte(localStr+"\n"), "sync(knowledge): update learned_memory.md")
		}
	} else if localStr := strings.TrimSpace(LoadLearnedMemory(v.appDir)); localStr != "" {
		_ = v.WriteLocalAndQueue("knowledge/learned_memory.md", []byte(localStr+"\n"), "sync(knowledge): upload learned_memory.md")
	}
	// 2.5 Enqueue all local raw_chats/* so any pre-existing offline transcripts are also synced!
	for rel := range v.BuildLocalVaultManifest() {
		if strings.HasPrefix(rel, "raw_chats/") {
			v.EnqueueUpload(rel, "sync(chat): backfill "+rel)
		}
	}

	// 3. Flush all pending files (including any un-uploaded raw_chats/*)
	pushed, ferr := v.FlushPendingNow(ctx, cfg, playbook)
	v.mu.Lock()
	v.lastSyncAt = time.Now().Format("15:04:05")
	if ferr != nil {
		v.lastError = ferr.Error()
	} else {
		v.lastError = ""
	}
	v.mu.Unlock()
	return pushed, pulled, ferr
}

// StartAutoUploader starts the debounced background uploader + 6-second startup backfill worker so
// both newly scanned and previously archived offline chats auto-upload seamlessly without blocking IM.
func (v *VaultService) StartAutoUploader(stopCh <-chan struct{}, cfgGetter func() Config, playbook *PlaybookBanditStore) {
	v.mu.Lock()
	if v.workerStarted {
		v.mu.Unlock()
		return
	}
	v.workerStarted = true
	v.mu.Unlock()

	go func() {
		// Brief startup grace window so server/config finish loading, then auto-backfill any local chats!
		startupTimer := time.NewTimer(6 * time.Second)
		defer startupTimer.Stop()
		ticker := time.NewTicker(vaultFlushDebounce)
		defer ticker.Stop()
		for {
			isStartupTick := false
			select {
			case <-stopCh:
				return
			case <-startupTimer.C:
				isStartupTick = true
			case <-ticker.C:
			case <-v.flushNotify:
				// Brief batching window so multiple updates coalesce into fewer network calls
				select {
				case <-stopCh:
					return
				case <-time.After(3 * time.Second):
				}
			}
			if cfgGetter == nil {
				continue
			}
			cfg := cfgGetter()
			cfg.Normalize()
			if !cfg.AIReplyVaultAutoUpload || !v.IsConfigured(cfg) {
				continue
			}
			v.mu.Lock()
			hasPending := len(v.pendingPaths) > 0
			needBackfill := !v.initialBackfillDone
			v.mu.Unlock()
			if !hasPending && !needBackfill && !isStartupTick {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			if needBackfill || isStartupTick {
				if _, _, err := v.SyncAllWithGitHub(ctx, cfg, playbook); err == nil {
					v.mu.Lock()
					v.initialBackfillDone = true
					v.mu.Unlock()
				}
			} else {
				_, _ = v.FlushPendingNow(ctx, cfg, playbook)
			}
			cancel()
		}
	}()
}

// SearchRawChatQA performs sub-2ms keyword search across local archived private chat logs in
// data/vault_cache/raw_chats/private/ to find past (Customer Question -> Human Reply) pairs.
// Never leaks another customer's name or identity—returns only generic Q&A text patterns.
func (v *VaultService) SearchRawChatQA(query string, limit int) []VaultRawChatHit {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil
	}
	if limit <= 0 {
		limit = 3
	}
	qTokens := extractSearchTokens(q)
	if len(qTokens) == 0 {
		return nil
	}

	root := v.LocalPath("raw_chats/private")
	var hits []VaultRawChatHit
	seenReply := make(map[string]struct{})

	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() || !strings.HasSuffix(strings.ToLower(info.Name()), ".md") || info.Size() > vaultMaxRawFileBytes {
			return nil
		}
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			return nil
		}
		rel, _ := filepath.Rel(v.CacheDir(), p)
		rel = filepath.ToSlash(rel)

		type parsedTurn struct {
			isSelf bool
			text   string
		}
		var turns []parsedTurn
		for _, line := range strings.Split(string(raw), "\n") {
			m := vaultChatLineRe.FindStringSubmatch(strings.TrimSpace(line))
			if len(m) != 4 {
				continue
			}
			who := strings.TrimSpace(m[2])
			txt := strings.TrimSpace(vaultMidCommentRe.ReplaceAllString(m[3], ""))
			if txt == "" || strings.Contains(who, "系统") {
				continue
			}
			isSelf := strings.Contains(who, "我方")
			if len(turns) > 0 && turns[len(turns)-1].isSelf == isSelf {
				turns[len(turns)-1].text += "\n" + txt
			} else {
				turns = append(turns, parsedTurn{isSelf: isSelf, text: txt})
			}
		}

		for i := 0; i+1 < len(turns); i++ {
			if turns[i].isSelf || !turns[i+1].isSelf {
				continue
			}
			custQ := strings.TrimSpace(turns[i].text)
			humanA := strings.TrimSpace(turns[i+1].text)
			if len([]rune(custQ)) < 3 || len([]rune(humanA)) < 4 {
				continue
			}
			score, matched := scoreTokenOverlap(q, qTokens, custQ)
			if score < 0.38 {
				continue
			}
			rk := normalizeReplyFingerprint(humanA)
			if _, dup := seenReply[rk]; dup {
				continue
			}
			seenReply[rk] = struct{}{}
			hits = append(hits, VaultRawChatHit{
				RelPath:      rel,
				ChatType:     "private",
				Question:     truncateRunes(custQ, 120),
				HumanReply:   truncateRunes(humanA, 220),
				Score:        score,
				MatchedTerms: matched,
			})
		}
		return nil
	})

	sort.SliceStable(hits, func(i, j int) bool {
		return hits[i].Score > hits[j].Score
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}
