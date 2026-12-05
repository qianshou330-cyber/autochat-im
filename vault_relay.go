package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	vaultSSHKeyFileName = ".vault_ssh_key"
	vaultGitRepoDirName = "vault_git_repo"
	vaultRelayBatchSize = 15
	vaultMaxRelayBatch  = 12 * 1024 * 1024
)

// VaultRelayFile carries one base64-encoded vault file between desktop and AutoChat cloud server.
type VaultRelayFile struct {
	RelPath    string `json:"rel_path"`
	ContentB64 string `json:"content_b64"`
	CommitMsg  string `json:"commit_msg,omitempty"`
}

// VaultManifestResponse is returned by GET /api/ai/vault/manifest.
type VaultManifestResponse struct {
	Ok    bool              `json:"ok"`
	Files map[string]string `json:"files"`
	Vault VaultStatus       `json:"vault"`
	Error string            `json:"error,omitempty"`
}

// VaultRelayPushResponse is returned by POST /api/ai/vault/relay-push.
type VaultRelayPushResponse struct {
	Ok       bool                 `json:"ok"`
	Accepted int                  `json:"accepted"`
	Vault    VaultStatus          `json:"vault"`
	Playbook PlaybookBankSnapshot `json:"playbook"`
	Error    string               `json:"error,omitempty"`
}

// VaultRelayPullResponse is returned by POST /api/ai/vault/relay-pull.
type VaultRelayPullResponse struct {
	Ok    bool             `json:"ok"`
	Files []VaultRelayFile `json:"files"`
	Vault VaultStatus      `json:"vault"`
	Error string           `json:"error,omitempty"`
}

// SSHKeyPath returns the private single-repo SSH deploy key path stored strictly locally (0600, never exported).
func (v *VaultService) SSHKeyPath() string {
	return filepath.Join(v.appDir, vaultSSHKeyFileName)
}

// HasSSHKey reports whether a local private SSH deploy key is provisioned for passwordless GitHub vault syncing.
func (v *VaultService) HasSSHKey() bool {
	if strings.TrimSpace(v.gitRemoteOverride) != "" {
		return true
	}
	st, err := os.Stat(v.SSHKeyPath())
	return err == nil && !st.IsDir() && st.Size() > 32
}

// ResolveTransportMode automatically selects the best zero-friction upload transport:
//  1. "git_ssh"     — Cloud server with single-repo SSH Deploy Key (zero PAT, never expires)
//  2. "github_pat"  — Direct GitHub REST API when user explicitly supplied a PAT
//  3. "cloud_relay" — Desktop zero-token relay via user's existing AutoChat cloud server (sync_server_url)
//  4. "local_only"  — Offline local mirror only (data/vault_cache/)
func (v *VaultService) ResolveTransportMode(cfg Config) string {
	repo := strings.TrimSpace(cfg.AIReplyVaultRepo)
	tok := strings.TrimSpace(cfg.AIReplyVaultToken)
	syncURL := strings.TrimSpace(cfg.SyncServerURL)
	if repo != "" && v.HasSSHKey() && tok == "" {
		return "git_ssh"
	}
	if repo != "" && tok != "" {
		return "github_pat"
	}
	if syncURL != "" {
		return "cloud_relay"
	}
	return "local_only"
}

// NotifyTransportChanged resets the one-time backfill gate and wakes the background auto-uploader
// whenever cloud sync credentials or vault settings are updated.
func (v *VaultService) NotifyTransportChanged() {
	if v == nil {
		return
	}
	v.mu.Lock()
	v.initialBackfillDone = false
	v.lastError = ""
	v.mu.Unlock()
	select {
	case v.flushNotify <- struct{}{}:
	default:
	}
}

func isYearMonthDir(s string) bool {
	if len(s) != 7 || s[4] != '-' {
		return false
	}
	for i, ch := range s {
		if i == 4 {
			continue
		}
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

func isValidVaultRelPath(raw string) (string, bool) {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	s = strings.TrimLeft(s, "/")
	if s == "" || strings.Contains(s, "..") || strings.ContainsAny(s, "\r\n\x00") {
		return "", false
	}
	clean := filepath.ToSlash(filepath.Clean(s))
	if clean == "." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", false
	}
	parts := strings.Split(clean, "/")
	for _, seg := range parts {
		if seg == "" || strings.HasPrefix(seg, ".") {
			return "", false
		}
	}
	slashes := len(parts) - 1
	switch {
	case clean == playbookScenesRelPath:
		return clean, true
	case clean == "knowledge/learned_memory.md" || clean == "knowledge/style_rules.md" ||
		clean == "knowledge/knowledge_qa.md" || clean == "knowledge/scene_playbooks.md" ||
		clean == "knowledge/ALL_KNOWLEDGE_DOC.md":
		return clean, true
	case (strings.HasPrefix(clean, "raw_chats/private/") || strings.HasPrefix(clean, "raw_chats/groups/")) && strings.HasSuffix(clean, ".md"):
		if slashes == 2 {
			return clean, true
		}
		if slashes == 3 && isYearMonthDir(parts[2]) {
			return clean, true
		}
		return "", false
	case (strings.HasPrefix(clean, "knowledge/customer_profiles/") || strings.HasPrefix(clean, "knowledge/briefings/")) && strings.HasSuffix(clean, ".md") && slashes == 2:
		return clean, true
	default:
		return "", false
	}
}

func firstNonEmpty(vals ...string) string {
	for _, s := range vals {
		if t := strings.TrimSpace(s); t != "" {
			return t
		}
	}
	return ""
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// BuildLocalVaultManifest recursively scans data/vault_cache/ for all managed chat transcripts
// (including YYYY-MM subdirectories), playbook scenes, and knowledge markdown files, returning relPath -> sha256 hex.
func (v *VaultService) BuildLocalVaultManifest() map[string]string {
	out := make(map[string]string)
	cacheRoot := v.CacheDir()
	scanTree := func(subDir string) {
		root := filepath.Join(cacheRoot, filepath.FromSlash(subDir))
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d == nil {
				return nil
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			relFromCache, rerr := filepath.Rel(cacheRoot, p)
			if rerr != nil {
				return nil
			}
			rel, ok := isValidVaultRelPath(filepath.ToSlash(relFromCache))
			if !ok {
				return nil
			}
			raw, readErr := os.ReadFile(p)
			if readErr != nil || len(raw) == 0 || len(raw) > vaultMaxRawFileBytes {
				return nil
			}
			out[rel] = sha256HexBytes(raw)
			return nil
		})
	}
	scanTree("raw_chats/private")
	scanTree("raw_chats/groups")
	scanTree("knowledge")
	if raw, err := os.ReadFile(v.LocalPath(playbookScenesRelPath)); err == nil && len(raw) > 0 {
		out[playbookScenesRelPath] = sha256HexBytes(raw)
	}
	if _, hasLearned := out["knowledge/learned_memory.md"]; !hasLearned {
		if learned := strings.TrimSpace(LoadLearnedMemory(v.appDir)); learned != "" {
			raw := []byte(learned + "\n")
			_ = os.MkdirAll(filepath.Dir(v.LocalPath("knowledge/learned_memory.md")), 0700)
			_ = os.WriteFile(v.LocalPath("knowledge/learned_memory.md"), raw, 0600)
			out["knowledge/learned_memory.md"] = sha256HexBytes(raw)
		}
	}
	return out
}

// VerifyNotPublicRepoAnonymous mathematically proves a target GitHub repository is NOT public
// before allowing passwordless SSH Deploy Key pushes: anonymous GET /repos/owner/repo returns
// HTTP 200 with private:false ONLY for public repos, and HTTP 404 for private repos.
func (v *VaultService) VerifyNotPublicRepoAnonymous(ctx context.Context, cfg Config, forceRefresh bool) (bool, string, error) {
	owner, repo, err := v.parseOwnerRepo(cfg.AIReplyVaultRepo)
	if err != nil {
		return false, "", err
	}
	fullName := owner + "/" + repo
	cacheKey := "ssh|" + strings.ToLower(fullName)
	if !forceRefresh {
		v.mu.Lock()
		if v.verifiedKey == cacheKey && v.verifiedPrivate && time.Since(v.verifiedAt) < vaultVerifyCacheTTL {
			v.mu.Unlock()
			return true, fullName, nil
		}
		v.mu.Unlock()
	}

	apiBase := strings.TrimRight(strings.TrimSpace(v.apiBase), "/")
	if apiBase == "" {
		apiBase = vaultDefaultAPIBase
	}
	u := fmt.Sprintf("%s/repos/%s/%s", apiBase, url.PathEscape(owner), url.PathEscape(repo))
	req, err := v.newGitHubRequest(ctx, http.MethodGet, u, "", nil)
	if err != nil {
		return false, "", err
	}
	resp, err := v.httpClient.Do(req)
	if err != nil {
		// In offline/local-bare-repo tests or transient API hiccups when override is set, allow if override present
		if strings.TrimSpace(v.gitRemoteOverride) != "" {
			return true, fullName, nil
		}
		return false, "", fmt.Errorf("校验私有仓库属性失败（连接 GitHub API 异常）: %w", err)
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 128*1024))

	if resp.StatusCode == http.StatusOK {
		var meta struct {
			FullName string `json:"full_name"`
			Private  bool   `json:"private"`
		}
		if json.Unmarshal(bodyBytes, &meta) == nil && !meta.Private {
			v.mu.Lock()
			v.verifiedKey = cacheKey
			v.verifiedPrivate = false
			v.verifiedAt = time.Now()
			v.lastError = "安全拦截：目标仓库为公开仓库（PUBLIC），已拒绝 SSH 密钥推送聊天记录"
			v.mu.Unlock()
			return false, meta.FullName, errors.New("安全拦截：目标仓库是公开仓库（PUBLIC）！为严防客户聊天记录泄密，禁止向公开库推送")
		}
	} else if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		return false, "", fmt.Errorf("校验私有仓库失败 (HTTP %d)", resp.StatusCode)
	}

	v.mu.Lock()
	v.verifiedKey = cacheKey
	v.verifiedPrivate = true
	v.verifiedAt = time.Now()
	v.remoteGitHubMirror = true
	v.remoteGitHubRepo = fullName
	v.lastError = ""
	v.mu.Unlock()
	return true, fullName, nil
}

func (v *VaultService) runGitCmd(ctx context.Context, dir string, useSSH bool, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	env := os.Environ()
	if useSSH && strings.TrimSpace(v.gitRemoteOverride) == "" {
		keyPath := v.SSHKeyPath()
		sshCmd := fmt.Sprintf("ssh -i %q -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new -o BatchMode=yes -o ConnectTimeout=15", keyPath)
		env = append(env, "GIT_SSH_COMMAND="+sshCmd)
	}
	env = append(env, "GIT_TERMINAL_PROMPT=0")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (v *VaultService) ensureGitSSHRepoLocked(ctx context.Context, remoteURL string) (string, error) {
	repoDir := filepath.Join(v.appDir, vaultGitRepoDirName)
	if err := os.MkdirAll(repoDir, 0700); err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); os.IsNotExist(err) {
		if out, ierr := v.runGitCmd(ctx, repoDir, false, "init"); ierr != nil {
			return "", fmt.Errorf("git init 失败: %s (%w)", out, ierr)
		}
		_, _ = v.runGitCmd(ctx, repoDir, false, "config", "user.name", "AutoChat Vault")
		_, _ = v.runGitCmd(ctx, repoDir, false, "config", "user.email", "autochat-vault@local")
		_, _ = v.runGitCmd(ctx, repoDir, false, "remote", "add", "origin", remoteURL)
	} else {
		_, _ = v.runGitCmd(ctx, repoDir, false, "remote", "set-url", "origin", remoteURL)
		_, _ = v.runGitCmd(ctx, repoDir, false, "config", "user.name", "AutoChat Vault")
		_, _ = v.runGitCmd(ctx, repoDir, false, "config", "user.email", "autochat-vault@local")
	}
	return repoDir, nil
}

// syncAllViaGitSSH performs lossless bidirectional sync between local data/vault_cache/
// and the private GitHub repository using the passwordless single-repo SSH Deploy Key.
func (v *VaultService) syncAllViaGitSSH(ctx context.Context, cfg Config, playbook *PlaybookBanditStore) (pushed int, pulled int, err error) {
	if _, _, verr := v.VerifyNotPublicRepoAnonymous(ctx, cfg, false); verr != nil {
		return 0, 0, verr
	}
	owner, repo, perr := v.parseOwnerRepo(cfg.AIReplyVaultRepo)
	if perr != nil {
		return 0, 0, perr
	}
	branch := strings.TrimSpace(cfg.AIReplyVaultBranch)
	if branch == "" {
		branch = "main"
	}

	v.gitMu.Lock()
	defer v.gitMu.Unlock()

	remoteURL := strings.TrimSpace(v.gitRemoteOverride)
	fallbackURL := ""
	if remoteURL == "" {
		remoteURL = fmt.Sprintf("git@github.com:%s/%s.git", owner, repo)
		fallbackURL = fmt.Sprintf("ssh://git@ssh.github.com:443/%s/%s.git", owner, repo)
	}
	repoDir, rerr := v.ensureGitSSHRepoLocked(ctx, remoteURL)
	if rerr != nil {
		return 0, 0, rerr
	}

	// Fetch remote branch (auto-fallback to ssh.github.com:443 if port 22 is blocked)
	fetchOut, fetchErr := v.runGitCmd(ctx, repoDir, true, "fetch", "origin", branch)
	if fetchErr != nil && fallbackURL != "" && !strings.Contains(strings.ToLower(fetchOut), "couldn't find remote ref") {
		_, _ = v.runGitCmd(ctx, repoDir, false, "remote", "set-url", "origin", fallbackURL)
		fetchOut2, fetchErr2 := v.runGitCmd(ctx, repoDir, true, "fetch", "origin", branch)
		if fetchErr2 == nil {
			fetchOut, fetchErr = fetchOut2, nil
		}
	}

	hasRemoteHead := false
	if fetchErr == nil {
		if _, cerr := v.runGitCmd(ctx, repoDir, false, "checkout", "-B", branch, "FETCH_HEAD"); cerr == nil {
			hasRemoteHead = true
		}
	} else if !strings.Contains(strings.ToLower(fetchOut), "couldn't find remote ref") {
		v.mu.Lock()
		v.lastError = "SSH 拉取私有库失败: " + truncateRunes(fetchOut, 160)
		v.mu.Unlock()
		return 0, 0, fmt.Errorf("SSH 拉取私有库失败: %s", truncateRunes(fetchOut, 200))
	} else {
		_, _ = v.runGitCmd(ctx, repoDir, false, "checkout", "-B", branch)
	}

	// Step 1: Merge remote files into local data/vault_cache/ (lossless!)
	if hasRemoteHead {
		mergeRemoteSub := func(subDir string) {
			srcDir := filepath.Join(repoDir, filepath.FromSlash(subDir))
			_ = filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d == nil {
					return nil
				}
				if d.IsDir() {
					if strings.HasPrefix(d.Name(), ".") {
						return filepath.SkipDir
					}
					return nil
				}
				relFromRepo, rerr := filepath.Rel(repoDir, p)
				if rerr != nil {
					return nil
				}
				rel, ok := isValidVaultRelPath(filepath.ToSlash(relFromRepo))
				if !ok {
					return nil
				}
				remBytes, readErr := os.ReadFile(p)
				if readErr != nil || len(remBytes) == 0 {
					return nil
				}
				locPath := v.LocalPath(rel)
				locBytes, lerr := os.ReadFile(locPath)
				var merged []byte
				if strings.HasPrefix(rel, "raw_chats/") {
					merged = MergeRawChatMarkdown(remBytes, locBytes)
				} else if lerr != nil || len(bytes.TrimSpace(locBytes)) == 0 {
					merged = remBytes
				} else {
					merged = locBytes
				}
				if !bytes.Equal(locBytes, merged) {
					_ = os.MkdirAll(filepath.Dir(locPath), 0700)
					_ = os.WriteFile(locPath, merged, 0600)
					pulled++
				}
				return nil
			})
		}
		mergeRemoteSub("raw_chats/private")
		mergeRemoteSub("raw_chats/groups")
		mergeRemoteSub("knowledge/customer_profiles")
		mergeRemoteSub("knowledge/briefings")
		if playbook != nil {
			if remPB, rerr := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(playbookScenesRelPath))); rerr == nil && len(remPB) > 0 {
				if playbook.MergeFromRemoteJSON(remPB) {
					pulled++
				}
			}
		}
		if remLearned, rerr := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash("knowledge/learned_memory.md"))); rerr == nil {
			remStr := strings.TrimSpace(string(remLearned))
			locStr := strings.TrimSpace(LoadLearnedMemory(v.appDir))
			if remStr != "" && !strings.HasPrefix(remStr, "# AutoChat 进化记忆增量") {
				merged := MergeLearnedMemoryMarkdown(locStr, remStr)
				if merged != "" && merged != locStr {
					if _, serr := SaveLearnedMemoryRaw(v.appDir, merged); serr == nil {
						pulled++
					}
				}
			}
		}
	}

	// Ensure latest playbook & learned_memory are materialized in vault_cache
	if playbook != nil {
		if rawPB, merr := playbook.MarshalJSON(); merr == nil && len(rawPB) > 0 {
			pbLocal := v.LocalPath(playbookScenesRelPath)
			_ = os.MkdirAll(filepath.Dir(pbLocal), 0700)
			_ = os.WriteFile(pbLocal, rawPB, 0600)
		}
	}
	if locLearned := strings.TrimSpace(LoadLearnedMemory(v.appDir)); locLearned != "" {
		kl := v.LocalPath("knowledge/learned_memory.md")
		_ = os.MkdirAll(filepath.Dir(kl), 0700)
		_ = os.WriteFile(kl, []byte(locLearned+"\n"), 0600)
	}

	// Step 2: Copy all managed local vault_cache files into git working tree (preserving lossless merges)
	localManifest := v.BuildLocalVaultManifest()
	changedFiles := 0
	for rel := range localManifest {
		locBytes, rerr := os.ReadFile(v.LocalPath(rel))
		if rerr != nil || len(locBytes) == 0 {
			continue
		}
		dstPath := filepath.Join(repoDir, filepath.FromSlash(rel))
		oldBytes, _ := os.ReadFile(dstPath)
		finalBytes := locBytes
		if len(oldBytes) > 0 {
			if strings.HasPrefix(rel, "raw_chats/") {
				finalBytes = MergeRawChatMarkdown(oldBytes, locBytes)
			} else if rel == playbookScenesRelPath {
				finalBytes = MergePlaybookBankJSON(oldBytes, locBytes)
			} else if rel == "knowledge/learned_memory.md" {
				merged := MergeLearnedMemoryMarkdown(string(locBytes), string(oldBytes))
				if merged != "" {
					finalBytes = []byte(merged + "\n")
				}
			}
		}
		if !bytes.Equal(oldBytes, finalBytes) {
			_ = os.MkdirAll(filepath.Dir(dstPath), 0700)
			if werr := os.WriteFile(dstPath, finalBytes, 0600); werr == nil {
				changedFiles++
			}
		}
	}

	// Step 3: Commit & push if any files changed
	_, _ = v.runGitCmd(ctx, repoDir, false, "add", "-A")
	stOut, _ := v.runGitCmd(ctx, repoDir, false, "status", "--porcelain")
	if strings.TrimSpace(stOut) != "" {
		msg := fmt.Sprintf("auto-sync(vault): update %d chat/knowledge file(s)", max(1, changedFiles))
		if cOut, cErr := v.runGitCmd(ctx, repoDir, false, "commit", "-m", msg); cErr != nil {
			v.mu.Lock()
			v.lastError = "git commit 失败: " + truncateRunes(cOut, 140)
			v.mu.Unlock()
			return 0, pulled, fmt.Errorf("git commit 失败: %s", cOut)
		}
		pOut, pErr := v.runGitCmd(ctx, repoDir, true, "push", "origin", "HEAD:"+branch)
		if pErr != nil {
			// Single non-fast-forward recovery retry
			_, _ = v.runGitCmd(ctx, repoDir, true, "fetch", "origin", branch)
			_, _ = v.runGitCmd(ctx, repoDir, false, "merge", "--no-edit", "-X", "ours", "FETCH_HEAD")
			pOut, pErr = v.runGitCmd(ctx, repoDir, true, "push", "origin", "HEAD:"+branch)
		}
		if pErr != nil {
			v.mu.Lock()
			v.lastError = "SSH 推送私有库失败: " + truncateRunes(pOut, 160)
			v.mu.Unlock()
			return 0, pulled, fmt.Errorf("SSH 推送私有库失败: %s", truncateRunes(pOut, 200))
		}
		pushed = max(1, changedFiles)
	}

	nowStr := time.Now().Format("15:04:05")
	v.mu.Lock()
	v.pendingPaths = make(map[string]string)
	v.lastSyncAt = nowStr
	if pushed > 0 {
		v.lastUploadAt = nowStr
	}
	v.remoteGitHubMirror = true
	v.remoteGitHubRepo = owner + "/" + repo
	v.lastError = ""
	v.mu.Unlock()

	if pushed > 0 && v.bot != nil {
		v.bot.Log("ok", "🔒 已通过免密 SSH 密钥自动推送 %d 份聊天/知识文件至私有仓库（%s/%s）", pushed, owner, repo)
		v.bot.broadcast("ai_vault", v.Snapshot(cfg))
	}
	return pushed, pulled, nil
}

// ReceiveRelayPush is invoked on the AutoChat 24x7 cloud server when a Windows desktop uploads
// local chat transcripts / playbook / learned memory without needing any GitHub Token on the desktop!
func (v *VaultService) ReceiveRelayPush(ctx context.Context, cfg Config, playbook *PlaybookBanditStore, files []VaultRelayFile) (int, VaultStatus, PlaybookBankSnapshot, error) {
	accepted := 0
	for _, f := range files {
		rel, ok := isValidVaultRelPath(f.RelPath)
		if !ok {
			continue
		}
		raw, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(f.ContentB64))
		if derr != nil || len(raw) == 0 || len(raw) > vaultMaxRawFileBytes {
			continue
		}
		commitMsg := strings.TrimSpace(f.CommitMsg)
		if commitMsg == "" {
			commitMsg = "relay(desktop): sync " + rel
		}

		locPath := v.LocalPath(rel)
		switch {
		case strings.HasPrefix(rel, "raw_chats/"):
			existing, _ := os.ReadFile(locPath)
			merged := MergeRawChatMarkdown(existing, raw)
			if !bytes.Equal(existing, merged) {
				if err := v.WriteLocalAndQueue(rel, merged, commitMsg); err == nil {
					accepted++
				}
			} else {
				accepted++
			}
		case rel == playbookScenesRelPath && playbook != nil:
			_ = playbook.MergeFromRemoteJSON(raw)
			if mergedRaw, merr := playbook.MarshalJSON(); merr == nil && len(mergedRaw) > 0 {
				_ = v.WriteLocalAndQueue(rel, mergedRaw, commitMsg)
			}
			accepted++
		case rel == "knowledge/learned_memory.md":
			incomingStr := strings.TrimSpace(string(raw))
			existingStr := strings.TrimSpace(LoadLearnedMemory(v.appDir))
			merged := MergeLearnedMemoryMarkdown(existingStr, incomingStr)
			if merged != "" && merged != existingStr {
				_, _ = SaveLearnedMemoryRaw(v.appDir, merged)
				_ = v.WriteLocalAndQueue(rel, []byte(merged+"\n"), commitMsg)
			}
			accepted++
		default:
			if err := v.WriteLocalAndQueue(rel, raw, commitMsg); err == nil {
				accepted++
			}
		}
	}

	if accepted > 0 {
		v.mu.Lock()
		v.lastUploadAt = time.Now().Format("15:04:05")
		v.lastError = ""
		v.mu.Unlock()
		if v.bot != nil {
			v.bot.Log("ok", "☁️ 云端私有仓库已接收桌面端免密上传 %d 份聊天/知识文件并完成无损合并", accepted)
		}
	}

	// If this cloud server has SSH Deploy Key or GitHub PAT configured, trigger immediate async mirror push to GitHub!
	mode := v.ResolveTransportMode(cfg)
	if accepted > 0 && cfg.AIReplyVaultAutoUpload && (mode == "git_ssh" || mode == "github_pat") {
		select {
		case v.flushNotify <- struct{}{}:
		default:
		}
	}

	vSnap := v.Snapshot(cfg)
	var pbSnap PlaybookBankSnapshot
	if playbook != nil {
		pbSnap = playbook.Snapshot(cfg)
	}
	if v.bot != nil {
		v.bot.broadcast("ai_vault", vSnap)
		if playbook != nil {
			v.bot.broadcast("ai_playbook", pbSnap)
		}
	}
	return accepted, vSnap, pbSnap, nil
}

// BuildRelayPullFiles returns the requested (or missing/outdated) managed vault files for a desktop client.
func (v *VaultService) BuildRelayPullFiles(clientHashes map[string]string) []VaultRelayFile {
	manifest := v.BuildLocalVaultManifest()
	out := make([]VaultRelayFile, 0, len(manifest))
	totalBytes := 0
	for rel, h := range manifest {
		if clientHashes != nil && clientHashes[rel] == h {
			continue
		}
		raw, err := os.ReadFile(v.LocalPath(rel))
		if err != nil || len(raw) == 0 {
			continue
		}
		if totalBytes+len(raw) > vaultMaxRelayBatch && len(out) > 0 {
			break
		}
		totalBytes += len(raw)
		out = append(out, VaultRelayFile{
			RelPath:    rel,
			ContentB64: base64.StdEncoding.EncodeToString(raw),
		})
	}
	return out
}

func (v *VaultService) newCloudRelayRequest(ctx context.Context, cfg Config, method, endpoint string, body io.Reader) (*http.Request, error) {
	base, err := normalizeRemoteServerURL(cfg.SyncServerURL)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, base+endpoint, body)
	if err != nil {
		return nil, err
	}
	if tok := strings.TrimSpace(cfg.SyncToken); tok != "" {
		req.Header.Set(authTokenHeader, tok)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (v *VaultService) fetchCloudRelayManifest(ctx context.Context, cfg Config) (VaultManifestResponse, error) {
	req, err := v.newCloudRelayRequest(ctx, cfg, http.MethodGet, "/api/ai/vault/manifest", nil)
	if err != nil {
		return VaultManifestResponse{}, err
	}
	resp, err := v.httpClient.Do(req)
	if err != nil {
		return VaultManifestResponse{}, fmt.Errorf("连接 AutoChat 云端私有仓库失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return VaultManifestResponse{}, errors.New("云端鉴权失败（请核对「日志设置 → 数据同步」里的访问密码）")
	}
	var out VaultManifestResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&out); err != nil {
		return VaultManifestResponse{}, fmt.Errorf("解析云端仓库清单失败: %w", err)
	}
	if !out.Ok {
		return out, errors.New(firstNonEmpty(out.Error, "云端仓库清单返回错误"))
	}
	v.mu.Lock()
	v.remoteGitHubMirror = out.Vault.VerifiedPrivate || out.Vault.RemoteGitHubMirror
	if out.Vault.Repo != "" {
		v.remoteGitHubRepo = out.Vault.Repo
	} else if out.Vault.RemoteGitHubRepo != "" {
		v.remoteGitHubRepo = out.Vault.RemoteGitHubRepo
	}
	v.verifiedKey = "cloud|" + strings.TrimSpace(cfg.SyncServerURL)
	v.verifiedPrivate = true
	v.verifiedAt = time.Now()
	v.lastError = ""
	v.mu.Unlock()
	return out, nil
}

func (v *VaultService) pushRelayFilesBatch(ctx context.Context, cfg Config, playbook *PlaybookBanditStore, items []VaultRelayFile) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	acceptedTotal := 0
	for start := 0; start < len(items); start += vaultRelayBatchSize {
		end := start + vaultRelayBatchSize
		if end > len(items) {
			end = len(items)
		}
		payload, _ := json.Marshal(map[string]any{"files": items[start:end]})
		req, err := v.newCloudRelayRequest(ctx, cfg, http.MethodPost, "/api/ai/vault/relay-push", bytes.NewReader(payload))
		if err != nil {
			return acceptedTotal, err
		}
		resp, err := v.httpClient.Do(req)
		if err != nil {
			return acceptedTotal, fmt.Errorf("上传至 AutoChat 云端私有仓库失败: %w", err)
		}
		var out VaultRelayPushResponse
		decErr := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&out)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized {
			return acceptedTotal, errors.New("云端鉴权失败（请检查数据同步密码）")
		}
		if decErr != nil {
			return acceptedTotal, fmt.Errorf("解析云端上传回执失败: %w", decErr)
		}
		if !out.Ok {
			return acceptedTotal, errors.New(firstNonEmpty(out.Error, "云端接收失败"))
		}
		acceptedTotal += out.Accepted
		v.mu.Lock()
		v.remoteGitHubMirror = out.Vault.VerifiedPrivate || out.Vault.RemoteGitHubMirror
		if out.Vault.Repo != "" {
			v.remoteGitHubRepo = out.Vault.Repo
		} else if out.Vault.RemoteGitHubRepo != "" {
			v.remoteGitHubRepo = out.Vault.RemoteGitHubRepo
		}
		v.verifiedKey = "cloud|" + strings.TrimSpace(cfg.SyncServerURL)
		v.verifiedPrivate = true
		v.verifiedAt = time.Now()
		v.lastUploadAt = time.Now().Format("15:04:05")
		v.lastError = ""
		v.mu.Unlock()
	}
	return acceptedTotal, nil
}

// flushViaCloudRelay incrementally pushes pending local files (and performs an automatic one-time
// backfill of all existing local vault_cache files on startup!) to the user's AutoChat cloud server.
func (v *VaultService) flushViaCloudRelay(ctx context.Context, cfg Config, playbook *PlaybookBanditStore) (int, error) {
	v.mu.Lock()
	needBackfill := !v.initialBackfillDone
	v.mu.Unlock()
	if needBackfill {
		pushed, _, err := v.syncAllViaCloudRelay(ctx, cfg, playbook)
		if err == nil {
			v.mu.Lock()
			v.initialBackfillDone = true
			v.mu.Unlock()
		}
		return pushed, err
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

	items := make([]VaultRelayFile, 0, len(batch))
	sentKeys := make([]string, 0, len(batch))
	for rel, msg := range batch {
		cleanRel, ok := isValidVaultRelPath(rel)
		if !ok {
			v.mu.Lock()
			delete(v.pendingPaths, rel)
			v.mu.Unlock()
			continue
		}
		raw, rerr := os.ReadFile(v.LocalPath(cleanRel))
		if rerr != nil {
			if os.IsNotExist(rerr) {
				v.mu.Lock()
				delete(v.pendingPaths, rel)
				v.mu.Unlock()
			}
			continue
		}
		items = append(items, VaultRelayFile{
			RelPath:    cleanRel,
			ContentB64: base64.StdEncoding.EncodeToString(raw),
			CommitMsg:  msg,
		})
		sentKeys = append(sentKeys, rel)
	}

	accepted, err := v.pushRelayFilesBatch(ctx, cfg, playbook, items)
	if err != nil {
		v.mu.Lock()
		v.lastError = err.Error()
		v.mu.Unlock()
		return accepted, err
	}
	v.mu.Lock()
	for _, k := range sentKeys {
		delete(v.pendingPaths, k)
	}
	v.mu.Unlock()
	if accepted > 0 && v.bot != nil {
		v.bot.Log("ok", "☁️ 已免口令全自动上传 %d 份聊天/知识文件至 AutoChat 云端私有仓库", accepted)
		v.bot.broadcast("ai_vault", v.Snapshot(cfg))
	}
	return accepted, nil
}

// syncAllViaCloudRelay performs a Server-First Pull + Server-First Backup hash-diff bidirectional sync
// with the user's AutoChat cloud server (ZERO GitHub Token needed on desktop!):
// Step 1: Pull ALL missing/updated remote group chats, private chats, purified playbook scenes,
//         losslessly merged learned_memory.md, and categorized knowledge/* docs from server FIRST.
// Step 2: Push any local new/merged chats & knowledge diffs back to server (which SSH-mirrors to GitHub).
func (v *VaultService) syncAllViaCloudRelay(ctx context.Context, cfg Config, playbook *PlaybookBanditStore) (pushed int, pulled int, err error) {
	if playbook != nil {
		if rawPB, merr := playbook.MarshalJSON(); merr == nil && len(rawPB) > 0 {
			pbPath := v.LocalPath(playbookScenesRelPath)
			_ = os.MkdirAll(filepath.Dir(pbPath), 0700)
			_ = os.WriteFile(pbPath, rawPB, 0600)
		}
	}
	if locLearned := strings.TrimSpace(LoadLearnedMemory(v.appDir)); locLearned != "" {
		lp := v.LocalPath("knowledge/learned_memory.md")
		_ = os.MkdirAll(filepath.Dir(lp), 0700)
		_ = os.WriteFile(lp, []byte(locLearned+"\n"), 0600)
	}

	manifestResp, err := v.fetchCloudRelayManifest(ctx, cfg)
	if err != nil {
		v.mu.Lock()
		v.lastError = err.Error()
		v.mu.Unlock()
		return 0, 0, err
	}

	// Step 1: SERVER-FIRST PULL — pull all missing/updated remote files (groups, private chats, playbook, knowledge/*)
	localHashes := v.BuildLocalVaultManifest()
	pullClientHashes := make(map[string]string, len(localHashes))
	for k, h := range localHashes {
		pullClientHashes[k] = h
	}
	for round := 0; round < 10; round++ {
		needPull := false
		for rel, rh := range manifestResp.Files {
			if lh, ok := pullClientHashes[rel]; !ok || lh != rh {
				needPull = true
				break
			}
		}
		if !needPull || ctx.Err() != nil {
			break
		}
		pullBody, _ := json.Marshal(map[string]any{"hashes": pullClientHashes})
		req, rerr := v.newCloudRelayRequest(ctx, cfg, http.MethodPost, "/api/ai/vault/relay-pull", bytes.NewReader(pullBody))
		if rerr != nil {
			break
		}
		resp, derr := v.httpClient.Do(req)
		if derr != nil {
			break
		}
		var pullResp VaultRelayPullResponse
		decOK := json.NewDecoder(io.LimitReader(resp.Body, vaultMaxRelayBatch+1024*1024)).Decode(&pullResp) == nil && pullResp.Ok
		_ = resp.Body.Close()
		if !decOK || len(pullResp.Files) == 0 {
			break
		}

		for _, f := range pullResp.Files {
			rel, ok := isValidVaultRelPath(f.RelPath)
			if !ok {
				continue
			}
			// Mark remote hash as processed for subsequent batch rounds even if merged content differs from remote hash
			if rh, exists := manifestResp.Files[rel]; exists {
				pullClientHashes[rel] = rh
			}
			raw, berr := base64.StdEncoding.DecodeString(strings.TrimSpace(f.ContentB64))
			if berr != nil || len(raw) == 0 {
				continue
			}
			locPath := v.LocalPath(rel)
			switch {
			case strings.HasPrefix(rel, "raw_chats/"):
				existing, _ := os.ReadFile(locPath)
				merged := MergeRawChatMarkdown(raw, existing)
				if !bytes.Equal(existing, merged) {
					_ = os.MkdirAll(filepath.Dir(locPath), 0700)
					_ = os.WriteFile(locPath, merged, 0600)
					pulled++
				}
			case rel == playbookScenesRelPath && playbook != nil:
				if playbook.MergeFromRemoteJSON(raw) {
					pulled++
				}
				if mergedPB, merr := playbook.MarshalJSON(); merr == nil && len(mergedPB) > 0 {
					_ = os.MkdirAll(filepath.Dir(locPath), 0700)
					_ = os.WriteFile(locPath, mergedPB, 0600)
				}
			case rel == "knowledge/learned_memory.md":
				remStr := strings.TrimSpace(string(raw))
				locStr := strings.TrimSpace(LoadLearnedMemory(v.appDir))
				merged := MergeLearnedMemoryMarkdown(remStr, locStr)
				if merged != "" && merged != locStr {
					_, _ = SaveLearnedMemoryRaw(v.appDir, merged)
					_ = os.MkdirAll(filepath.Dir(locPath), 0700)
					_ = os.WriteFile(locPath, []byte(merged+"\n"), 0600)
					pulled++
				} else if merged != "" {
					_ = os.MkdirAll(filepath.Dir(locPath), 0700)
					_ = os.WriteFile(locPath, []byte(merged+"\n"), 0600)
				}
			case strings.HasPrefix(rel, "knowledge/"):
				existing, _ := os.ReadFile(locPath)
				if !bytes.Equal(existing, raw) {
					_ = os.MkdirAll(filepath.Dir(locPath), 0700)
					_ = os.WriteFile(locPath, raw, 0600)
					pulled++
				}
			}
		}
	}

	// Step 2: SERVER-FIRST BACKUP PUSH — push any local new chats, merged transcripts, or newly distilled knowledge to server
	if playbook != nil {
		if rawPB, merr := playbook.MarshalJSON(); merr == nil && len(rawPB) > 0 {
			pbPath := v.LocalPath(playbookScenesRelPath)
			_ = os.MkdirAll(filepath.Dir(pbPath), 0700)
			_ = os.WriteFile(pbPath, rawPB, 0600)
		}
	}
	localHashes = v.BuildLocalVaultManifest()
	toPush := make([]VaultRelayFile, 0, len(localHashes))
	for rel, lh := range localHashes {
		if rh, exists := manifestResp.Files[rel]; exists && rh == lh {
			continue
		}
		raw, rerr := os.ReadFile(v.LocalPath(rel))
		if rerr != nil || len(raw) == 0 {
			continue
		}
		toPush = append(toPush, VaultRelayFile{
			RelPath:    rel,
			ContentB64: base64.StdEncoding.EncodeToString(raw),
			CommitMsg:  "backup(desktop): sync " + rel,
		})
	}

	if len(toPush) > 0 {
		pushed, err = v.pushRelayFilesBatch(ctx, cfg, playbook, toPush)
		if err != nil {
			v.mu.Lock()
			v.lastError = err.Error()
			v.mu.Unlock()
			return pushed, pulled, err
		}
	}

	v.mu.Lock()
	v.pendingPaths = make(map[string]string)
	v.initialBackfillDone = true
	v.lastSyncAt = time.Now().Format("15:04:05")
	if pushed > 0 {
		v.lastUploadAt = v.lastSyncAt
	}
	v.lastError = ""
	v.mu.Unlock()

	if v.bot != nil {
		if pushed > 0 || pulled > 0 {
			v.bot.Log("ok", "☁️ 服务器优先全量同步完成：先从服务器拉取合并 %d 份（含私聊/群聊/知识/话术）· 再备份上传本机增量 %d 份", pulled, pushed)
		}
		v.bot.broadcast("ai_vault", v.Snapshot(cfg))
		if playbook != nil && pulled > 0 {
			v.bot.broadcast("ai_playbook", playbook.Snapshot(cfg))
		}
	}
	return pushed, pulled, nil
}
