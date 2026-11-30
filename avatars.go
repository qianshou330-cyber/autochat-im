package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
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

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/webp"
)

var (
	// ErrAvatarsEmpty indicates there are no avatar image files inside <appDir>/avatars.
	ErrAvatarsEmpty = errors.New("本地 avatars 文件夹暂无头像图片")
	// ErrAvatarsExhausted indicates every avatar image in <appDir>/avatars has already been used.
	ErrAvatarsExhausted = errors.New("本地头像库中所有头像已全部使用完毕，已自动避开已用头像，请手动采集新头像或放入新图片")
)

const avatarFolderReadmeName = "头像存放说明.txt"
const avatarFolderReadmeContent = `【算力IM 自动登录发言助手 · 本地头像文件夹 (avatars)】

使用说明：
1. 你可以直接把自定义头像图片（支持 .jpg / .jpeg / .png / .webp / .gif / .bmp）拖放到本文件夹中。
2. 软件运行批量账号时，默认按 30% 概率（可在软件右侧自行调整 0%~100%）在进群发言前自动更换头像。
3. 换头像时软件会按文件名顺序（如 1.jpg、2.jpg、3.jpg...10.jpg）自动调取尚未使用的图片，并记录已使用过的头像。
4. 当本文件夹中的头像全部使用完一遍后，软件会自动循环避开所有已经使用过的头像（不会重复使用旧头像，也不会偷偷后台自动采集），并在界面提示你：
   - 点击软件内的「采集头像」按钮手动采集一批全新头像，或
   - 直接把新的头像图片放入本文件夹后继续运行。
`

// AvatarInfo describes one locally cached avatar file under <appDir>/avatars.
type AvatarInfo struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Hash string `json:"hash"`
	Used bool   `json:"used"`
	URL  string `json:"url"`
}

// AvatarPoolSummary summarizes the local avatars folder including used vs remaining counts.
type AvatarPoolSummary struct {
	Dir       string       `json:"dir"`
	Total     int          `json:"total"`
	Unused    int          `json:"unused"`
	UsedCount int          `json:"used_count"`
	Exhausted bool         `json:"exhausted"` // true when Total > 0 && Unused == 0
	Items     []AvatarInfo `json:"items"`
}

// avatarSearchEndpoints can be overridden in unit tests.
var avatarSearchEndpoints = []string{
	"https://cn.bing.com/images/async",
	"https://www.bing.com/images/async",
}

var bingThumbRe = regexp.MustCompile(`https?://[^"'&<>\s\\]*bing\.net/th(?:/id/|\?id=)[^"'&<>\s\\]+`)

func AvatarsDir(appDir string) string {
	return filepath.Join(appDir, "avatars")
}

// EnsureAvatarsDir creates <appDir>/avatars and writes a usage guide txt if missing,
// so users can immediately drop custom avatar images into the folder next to AutoChat.exe.
func EnsureAvatarsDir(appDir string) error {
	dir := AvatarsDir(appDir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	readmePath := filepath.Join(dir, avatarFolderReadmeName)
	if _, err := os.Stat(readmePath); os.IsNotExist(err) {
		_ = os.WriteFile(readmePath, []byte(avatarFolderReadmeContent), 0644)
	}
	return nil
}

func isAvatarExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp":
		return true
	default:
		return false
	}
}

func avatarContentType(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	default:
		return "image/jpeg"
	}
}

func hashBytesShort(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

func makeUsedSet(usedHashes []string) map[string]struct{} {
	m := make(map[string]struct{}, len(usedHashes))
	for _, h := range usedHashes {
		h = strings.TrimSpace(h)
		if h != "" {
			m[h] = struct{}{}
		}
	}
	return m
}

// naturalLess sorts filenames in human-friendly sequential order (e.g. 1.jpg, 2.jpg, ..., 9.jpg, 10.jpg).
func naturalLess(a, b string) bool {
	la := strings.ToLower(a)
	lb := strings.ToLower(b)
	ia, ib := 0, 0
	for ia < len(la) && ib < len(lb) {
		ca, cb := rune(la[ia]), rune(lb[ib])
		if unicode.IsDigit(ca) && unicode.IsDigit(cb) {
			ja := ia
			for ja < len(la) && unicode.IsDigit(rune(la[ja])) {
				ja++
			}
			jb := ib
			for jb < len(lb) && unicode.IsDigit(rune(lb[jb])) {
				jb++
			}
			na := strings.TrimLeft(la[ia:ja], "0")
			nb := strings.TrimLeft(lb[ib:jb], "0")
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			if na != nb {
				return na < nb
			}
			if (ja - ia) != (jb - ib) {
				return (ja - ia) < (jb - ib)
			}
			ia, ib = ja, jb
			continue
		}
		if ca != cb {
			return ca < cb
		}
		ia++
		ib++
	}
	if len(la) != len(lb) {
		return len(la) < len(lb)
	}
	return a < b
}

// ListAvatarsWithUsed returns all locally stored avatar images in <appDir>/avatars
// sorted in natural sequential order, annotated with Used status from usedHashes.
func ListAvatarsWithUsed(appDir string, usedHashes []string) (AvatarPoolSummary, error) {
	dir := AvatarsDir(appDir)
	summary := AvatarPoolSummary{
		Dir:   dir,
		Items: []AvatarInfo{},
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return summary, nil
		}
		return summary, err
	}
	usedSet := makeUsedSet(usedHashes)
	items := make([]AvatarInfo, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !isAvatarExt(e.Name()) {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil || info.Size() == 0 {
			continue
		}
		full := filepath.Join(dir, e.Name())
		raw, rerr := os.ReadFile(full)
		if rerr != nil || len(raw) == 0 {
			continue
		}
		h := hashBytesShort(raw)
		_, isUsed := usedSet[h]
		items = append(items, AvatarInfo{
			Name: e.Name(),
			Size: info.Size(),
			Hash: h,
			Used: isUsed,
			URL:  "/api/avatars/file?name=" + url.QueryEscape(e.Name()),
		})
	}
	sort.Slice(items, func(i, j int) bool { return naturalLess(items[i].Name, items[j].Name) })

	usedCnt := 0
	for _, it := range items {
		if it.Used {
			usedCnt++
		}
	}
	summary.Items = items
	summary.Total = len(items)
	summary.UsedCount = usedCnt
	summary.Unused = len(items) - usedCnt
	summary.Exhausted = summary.Total > 0 && summary.Unused == 0
	return summary, nil
}

// ListAvatars returns all locally stored avatar images in <appDir>/avatars sorted naturally.
func ListAvatars(appDir string) ([]AvatarInfo, error) {
	summary, err := ListAvatarsWithUsed(appDir, nil)
	return summary.Items, err
}

// ClearAvatars deletes all local avatar image files under <appDir>/avatars (preserving the guide txt).
func ClearAvatars(appDir string) error {
	dir := AvatarsDir(appDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if !e.IsDir() && isAvatarExt(e.Name()) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	return nil
}

// ClearUsedAvatarFiles deletes ONLY already-used avatar image files from <appDir>/avatars,
// leaving unused images untouched (while callers retain usedHashes so re-collection still avoids them).
func ClearUsedAvatarFiles(appDir string, usedHashes []string) (int, error) {
	summary, err := ListAvatarsWithUsed(appDir, usedHashes)
	if err != nil {
		return 0, err
	}
	dir := AvatarsDir(appDir)
	removed := 0
	for _, it := range summary.Items {
		if it.Used {
			if rerr := os.Remove(filepath.Join(dir, it.Name)); rerr == nil {
				removed++
			}
		}
	}
	return removed, nil
}

// DeleteAvatarFile safely deletes one avatar image file by basename inside <appDir>/avatars.
func DeleteAvatarFile(appDir, name string) error {
	name = strings.TrimSpace(name)
	if name == "" || filepath.Base(name) != name || strings.ContainsAny(name, `/\`) || !isAvatarExt(name) {
		return errors.New("无效的头像文件名")
	}
	target := filepath.Join(AvatarsDir(appDir), name)
	if err := os.Remove(target); err != nil {
		if os.IsNotExist(err) {
			return errors.New("头像文件不存在或已被删除")
		}
		return err
	}
	return nil
}

// AvatarSaveStatus indicates whether an imported avatar was saved as new, skipped as duplicate, or skipped as already used.
type AvatarSaveStatus int

const (
	AvatarSavedNew AvatarSaveStatus = iota
	AvatarSkippedDuplicate
	AvatarSkippedUsed
)

// AvatarImportResult summarizes a batch or folder avatar import operation.
type AvatarImportResult struct {
	Added          int               `json:"added"`
	SkippedDup     int               `json:"skipped_dup"`
	SkippedUsed    int               `json:"skipped_used"`
	SkippedInvalid int               `json:"skipped_invalid"`
	TotalFiles     int               `json:"total_files"`
	Pool           AvatarPoolSummary `json:"pool"`
}

// SaveNormalizedAvatar validates, center-crops & scales raw image bytes into a crisp 300x300 JPEG,
// and saves it deduplicated by SHA-256 into <appDir>/avatars.
func SaveNormalizedAvatar(appDir string, raw []byte) (AvatarInfo, bool, error) {
	return SaveNormalizedAvatarWithUsed(appDir, raw, nil)
}

// SaveNormalizedAvatarWithUsed normalizes and saves an avatar into <appDir>/avatars,
// automatically skipping images whose normalized hash is already present in usedSet or on disk.
func SaveNormalizedAvatarWithUsed(appDir string, raw []byte, usedSet map[string]struct{}) (AvatarInfo, bool, error) {
	info, status, err := SaveNormalizedAvatarWithStatus(appDir, raw, usedSet)
	return info, status == AvatarSavedNew, err
}

// SaveNormalizedAvatarWithStatus normalizes and saves an avatar while distinguishing newly added,
// duplicate on-disk, and previously used avatars.
func SaveNormalizedAvatarWithStatus(appDir string, raw []byte, usedSet map[string]struct{}) (AvatarInfo, AvatarSaveStatus, error) {
	jpegBytes, err := normalizeAvatarJPEG(raw)
	if err != nil {
		return AvatarInfo{}, AvatarSkippedDuplicate, err
	}
	h := hashBytesShort(jpegBytes)
	if usedSet != nil {
		if _, alreadyUsed := usedSet[h]; alreadyUsed {
			return AvatarInfo{Hash: h, Used: true}, AvatarSkippedUsed, nil
		}
	}
	dir := AvatarsDir(appDir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return AvatarInfo{}, AvatarSkippedDuplicate, err
	}
	name := "avatar_" + h[:12] + ".jpg"
	dst := filepath.Join(dir, name)
	if st, err := os.Stat(dst); err == nil && st.Size() > 0 {
		return AvatarInfo{
			Name: name,
			Size: st.Size(),
			Hash: h,
			URL:  "/api/avatars/file?name=" + url.QueryEscape(name),
		}, AvatarSkippedDuplicate, nil
	}
	if err := os.WriteFile(dst, jpegBytes, 0644); err != nil {
		return AvatarInfo{}, AvatarSkippedDuplicate, err
	}
	return AvatarInfo{
		Name: name,
		Size: int64(len(jpegBytes)),
		Hash: h,
		URL:  "/api/avatars/file?name=" + url.QueryEscape(name),
	}, AvatarSavedNew, nil
}

// ImportAvatarsFromDir recursively scans srcDir for supported avatar images (jpg/jpeg/png/gif/webp/bmp),
// normalizes them in natural order, deduplicates against existing & used hashes, and saves them into <appDir>/avatars.
func ImportAvatarsFromDir(appDir, srcDir string, usedHashes []string) (AvatarImportResult, error) {
	var res AvatarImportResult
	srcDir = strings.TrimSpace(srcDir)
	if srcDir == "" {
		return res, errors.New("请先选择有效的头像文件夹")
	}
	st, err := os.Stat(srcDir)
	if err != nil {
		return res, fmt.Errorf("无法读取文件夹: %w", err)
	}
	if !st.IsDir() {
		return res, errors.New("所选路径不是文件夹")
	}
	_ = EnsureAvatarsDir(appDir)

	absDst, _ := filepath.Abs(AvatarsDir(appDir))
	absSrc, _ := filepath.Abs(srcDir)
	if absDst != "" && strings.EqualFold(filepath.Clean(absSrc), filepath.Clean(absDst)) {
		pool, _ := ListAvatarsWithUsed(appDir, usedHashes)
		res.Pool = pool
		return res, nil
	}

	type candidateFile struct {
		rel  string
		full string
	}
	var files []candidateFile
	_ = filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if d.IsDir() {
			if absDst != "" {
				if ap, aerr := filepath.Abs(path); aerr == nil && strings.EqualFold(filepath.Clean(ap), filepath.Clean(absDst)) {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !isAvatarExt(d.Name()) {
			return nil
		}
		rel, rerr := filepath.Rel(srcDir, path)
		if rerr != nil {
			rel = d.Name()
		}
		files = append(files, candidateFile{rel: rel, full: path})
		return nil
	})

	sort.Slice(files, func(i, j int) bool {
		return naturalLess(files[i].rel, files[j].rel)
	})
	res.TotalFiles = len(files)

	usedSet := makeUsedSet(usedHashes)
	const maxAvatarFileBytes = 15 * 1024 * 1024
	for _, cf := range files {
		f, oerr := os.Open(cf.full)
		if oerr != nil {
			res.SkippedInvalid++
			continue
		}
		raw, rerr := io.ReadAll(io.LimitReader(f, maxAvatarFileBytes+1))
		_ = f.Close()
		if rerr != nil || len(raw) == 0 || len(raw) > maxAvatarFileBytes {
			res.SkippedInvalid++
			continue
		}
		_, status, serr := SaveNormalizedAvatarWithStatus(appDir, raw, usedSet)
		if serr != nil {
			res.SkippedInvalid++
			continue
		}
		switch status {
		case AvatarSavedNew:
			res.Added++
		case AvatarSkippedUsed:
			res.SkippedUsed++
		default:
			res.SkippedDup++
		}
	}

	pool, _ := ListAvatarsWithUsed(appDir, usedHashes)
	res.Pool = pool
	return res, nil
}

// LoadAvatarUploadBytes reads a local avatar file safely and ensures it is a compact JPEG ready for TioIM upload.
func LoadAvatarUploadBytes(appDir, name string) ([]byte, error) {
	if name == "" || filepath.Base(name) != name || !isAvatarExt(name) {
		return nil, errors.New("无效的头像文件名")
	}
	full := filepath.Join(AvatarsDir(appDir), name)
	raw, err := os.ReadFile(full)
	if err != nil {
		return nil, err
	}
	// If the file is already a normalized JPEG under 400KB, send directly; otherwise normalize in memory.
	if strings.EqualFold(filepath.Ext(name), ".jpg") || strings.EqualFold(filepath.Ext(name), ".jpeg") {
		if len(raw) > 256 && len(raw) < 400*1024 && raw[0] == 0xff && raw[1] == 0xd8 {
			return raw, nil
		}
	}
	return normalizeAvatarJPEG(raw)
}

// PickNextUnusedAvatar scans <appDir>/avatars sequentially starting from cursor (wrapping around once)
// and returns the first avatar NOT in usedHashes. If every avatar has been used, it NEVER repeats an
// old avatar and returns ErrAvatarsExhausted so the user can manually collect or drop new avatars.
func PickNextUnusedAvatar(appDir string, cursor int, usedHashes []string) (AvatarInfo, int, AvatarPoolSummary, error) {
	summary, err := ListAvatarsWithUsed(appDir, usedHashes)
	if err != nil {
		return AvatarInfo{}, cursor, summary, err
	}
	if len(summary.Items) == 0 {
		return AvatarInfo{}, 0, summary, ErrAvatarsEmpty
	}
	n := len(summary.Items)
	if cursor < 0 || cursor >= n {
		cursor = 0
	}
	for offset := 0; offset < n; offset++ {
		idx := (cursor + offset) % n
		if !summary.Items[idx].Used {
			nextCursor := (idx + 1) % n
			return summary.Items[idx], nextCursor, summary, nil
		}
	}
	return AvatarInfo{}, cursor, summary, ErrAvatarsExhausted
}

// PickNextAvatar selects the next avatar in rotation from <appDir>/avatars (legacy wrapper without used filtering).
func PickNextAvatar(appDir string, cursor int) (AvatarInfo, int, error) {
	av, next, _, err := PickNextUnusedAvatar(appDir, cursor, nil)
	return av, next, err
}

// CollectAvatars fetches public avatar images for keywordOrURL into <appDir>/avatars.
func CollectAvatars(ctx context.Context, appDir, keywordOrURL string, wantCount int, logFn func(level, format string, args ...any)) (int, int, error) {
	added, _, total, err := CollectAvatarsWithOptions(ctx, appDir, keywordOrURL, wantCount, 0, nil, logFn)
	return added, total, err
}

// CollectAvatarsWithOptions fetches public avatar images starting at startPage into <appDir>/avatars,
// automatically skipping any image already present on disk OR whose normalized hash is in usedHashes,
// and returns (added, nextPage, totalInFolder, err).
func CollectAvatarsWithOptions(ctx context.Context, appDir, keywordOrURL string, wantCount, startPage int, usedHashes []string, logFn func(level, format string, args ...any)) (int, int, int, error) {
	if wantCount < 1 {
		wantCount = 20
	}
	if wantCount > 100 {
		wantCount = 100
	}
	if startPage < 0 {
		startPage = 0
	}
	_ = EnsureAvatarsDir(appDir)

	keyword := ExtractAvatarKeyword(keywordOrURL)
	if logFn != nil {
		logFn("info", "开始手动采集新头像到本地（关键词：%s，目标新增 %d 张，已自动避开历史已用头像）...", keyword, wantCount)
	}

	client := &http.Client{Timeout: 12 * time.Second}
	candidates, nextPage, err := discoverAvatarURLsPaged(ctx, client, keyword, startPage, wantCount*4)
	if err != nil || len(candidates) == 0 {
		if err == nil {
			err = errors.New("未搜索到可下载的头像图片")
		}
		return 0, startPage, 0, fmt.Errorf("采集头像搜索失败: %w", err)
	}

	usedSet := makeUsedSet(usedHashes)

	var (
		mu                  sync.Mutex
		added               int
		jobs                = make(chan string, len(candidates))
		wg                  sync.WaitGroup
		stopCtx, stopCancel = context.WithCancel(ctx)
	)
	defer stopCancel()

	for _, u := range candidates {
		jobs <- u
	}
	close(jobs)

	workers := 5
	if len(candidates) < workers {
		workers = len(candidates)
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for imgURL := range jobs {
				if stopCtx.Err() != nil {
					return
				}
				mu.Lock()
				done := added >= wantCount
				mu.Unlock()
				if done {
					stopCancel()
					return
				}
				raw, derr := downloadAvatarImage(stopCtx, client, imgURL)
				if derr != nil {
					continue
				}
				_, created, serr := SaveNormalizedAvatarWithUsed(appDir, raw, usedSet)
				if serr != nil || !created {
					continue
				}
				mu.Lock()
				added++
				cur := added
				if cur >= wantCount {
					stopCancel()
				}
				mu.Unlock()
				if logFn != nil && (cur%5 == 0 || cur == wantCount) {
					logFn("info", "新头像采集进度：%d/%d 张已保存到本地 avatars 目录", cur, wantCount)
				}
			}
		}()
	}
	wg.Wait()

	summary, _ := ListAvatarsWithUsed(appDir, usedHashes)
	if added == 0 && summary.Unused == 0 {
		return 0, nextPage, summary.Total, errors.New("未采集到新的未使用头像（可更换关键词如「男生头像 / 女生头像 / 风景头像」后重试，或直接将图片放入 avatars 文件夹）")
	}
	if logFn != nil {
		logFn("ok", "头像采集完成：本次新增 %d 张未使用头像，当前可用 %d / 共 %d 张（目录：%s）", added, summary.Unused, summary.Total, AvatarsDir(appDir))
	}
	return added, nextPage, summary.Total, nil
}

func discoverAvatarURLsPaged(ctx context.Context, client *http.Client, keyword string, startPage, maxURLs int) ([]string, int, error) {
	seen := make(map[string]struct{})
	out := make([]string, 0, maxURLs)
	var lastErr error
	const maxPagesPerBatch = 6
	const pageCycle = 12

	nextPage := (startPage + 2) % pageCycle
	for _, base := range avatarSearchEndpoints {
		pagesHit := 0
		for step := 0; step < maxPagesPerBatch && len(out) < maxURLs; step++ {
			if ctx.Err() != nil {
				return out, nextPage, ctx.Err()
			}
			pageIdx := (startPage + step) % pageCycle
			first := pageIdx*35 + 1
			searchURL := fmt.Sprintf("%s?q=%s&first=%d&count=35&mmasync=1", base, url.QueryEscape(keyword), first)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
			if err != nil {
				lastErr = err
				continue
			}
			req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
			req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")

			resp, err := client.Do(req)
			if err != nil {
				lastErr = err
				break
			}
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
			resp.Body.Close()
			if rerr != nil || resp.StatusCode != http.StatusOK {
				lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
				break
			}

			matches := bingThumbRe.FindAllString(string(body), -1)
			if len(matches) == 0 {
				if step == 0 && startPage > 0 {
					// If startPage overshot available pages, wrap back to 0 and continue
					startPage = 0
					continue
				}
				break
			}
			pagesHit++
			nextPage = (pageIdx + 1) % pageCycle
			for _, rawURL := range matches {
				// Normalize to HD 400x400 square crop from Bing CDN for both /th/id/... and /th?id=... formats.
				var hdURL string
				if strings.Contains(rawURL, "/th?id=") {
					basePart := rawURL
					if ampIdx := strings.IndexByte(basePart, '&'); ampIdx > 0 {
						basePart = basePart[:ampIdx]
					}
					hdURL = basePart + "&w=400&h=400&c=7&rs=1&p=0"
				} else {
					basePart := rawURL
					if qIdx := strings.IndexByte(basePart, '?'); qIdx > 0 {
						basePart = basePart[:qIdx]
					}
					hdURL = basePart + "?w=400&h=400&c=7&rs=1&p=0"
				}
				if _, ok := seen[hdURL]; ok {
					continue
				}
				seen[hdURL] = struct{}{}
				out = append(out, hdURL)
				if len(out) >= maxURLs {
					break
				}
			}
		}
		if len(out) > 0 && pagesHit > 0 {
			return out, nextPage, nil
		}
	}
	return out, nextPage, lastErr
}

func downloadAvatarImage(ctx context.Context, client *http.Client, imgURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imgURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 5*1024*1024))
	if err != nil {
		return nil, err
	}
	if len(data) < 512 {
		return nil, errors.New("image too small")
	}
	return data, nil
}

// normalizeAvatarJPEG decodes JPEG/PNG/GIF/WebP/BMP, center-crops to a square, bilinear-scales to 300x300,
// and encodes as a clean JPEG accepted by TioIM's /user/updateAvatar.tio_x endpoint.
func normalizeAvatarJPEG(raw []byte) ([]byte, error) {
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("不支持或损坏的图片格式: %w", err)
	}
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw < 48 || sh < 48 {
		return nil, errors.New("图片分辨率过小")
	}

	side := sw
	if sh < side {
		side = sh
	}
	cropX := b.Min.X + (sw-side)/2
	cropY := b.Min.Y + (sh-side)/2

	const dstSize = 300
	dst := image.NewRGBA(image.Rect(0, 0, dstSize, dstSize))
	scale := float64(side) / float64(dstSize)

	for y := 0; y < dstSize; y++ {
		sy := float64(cropY) + (float64(y)+0.5)*scale - 0.5
		y0 := int(sy)
		if y0 < cropY {
			y0 = cropY
		}
		y1 := y0 + 1
		if y1 >= cropY+side {
			y1 = cropY + side - 1
		}
		fy := sy - float64(y0)
		if fy < 0 {
			fy = 0
		}
		if fy > 1 {
			fy = 1
		}
		for x := 0; x < dstSize; x++ {
			sx := float64(cropX) + (float64(x)+0.5)*scale - 0.5
			x0 := int(sx)
			if x0 < cropX {
				x0 = cropX
			}
			x1 := x0 + 1
			if x1 >= cropX+side {
				x1 = cropX + side - 1
			}
			fx := sx - float64(x0)
			if fx < 0 {
				fx = 0
			}
			if fx > 1 {
				fx = 1
			}

			r00, g00, b00, _ := src.At(x0, y0).RGBA()
			r10, g10, b10, _ := src.At(x1, y0).RGBA()
			r01, g01, b01, _ := src.At(x0, y1).RGBA()
			r11, g11, b11, _ := src.At(x1, y1).RGBA()

			w00 := (1 - fx) * (1 - fy)
			w10 := fx * (1 - fy)
			w01 := (1 - fx) * fy
			w11 := fx * fy

			r := uint8((float64(r00)*w00 + float64(r10)*w10 + float64(r01)*w01 + float64(r11)*w11) / 257.0)
			g := uint8((float64(g00)*w00 + float64(g10)*w10 + float64(g01)*w01 + float64(g11)*w11) / 257.0)
			bl := uint8((float64(b00)*w00 + float64(b10)*w10 + float64(b01)*w01 + float64(b11)*w11) / 257.0)
			dst.SetRGBA(x, y, color.RGBA{R: r, G: g, B: bl, A: 255})
		}
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 90}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
