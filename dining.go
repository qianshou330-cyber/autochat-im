package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/webp"
)

var (
	// ErrDiningPhotosEmpty indicates there are no dining photos inside <appDir>/dining_photos.
	ErrDiningPhotosEmpty = errors.New("本地 dining_photos 文件夹暂无聚餐图片，请先点击「自动采集高清图」或手动导入图片")
	// ErrDiningPhotosExhausted indicates every dining photo in <appDir>/dining_photos has already been sent.
	ErrDiningPhotosExhausted = errors.New("聚餐图库中的所有图片已全部发送完毕（已自动停发避免群内重复），请采集或导入新图，或在画廊手动点选图片")
)

const (
	DefaultDiningKeyword        = "朋友聚餐 吃饭 一大桌菜 手机实拍"
	diningFolderReadmeName      = "聚餐图片存放说明.txt"
	diningFolderReadmeContent   = `【算力IM 自动登录发言助手 · 聚餐发图素材文件夹 (dining_photos)】

使用说明：
1. 你可以直接把准备好的高清聚餐/吃饭实拍图片（支持 .jpg / .jpeg / .png / .webp / .gif / .bmp）放到本文件夹中，或在软件右侧「聚餐发图」页签点击「导入文件夹 / 导入图片 / 拖拽文件夹」导入。
2. 与头像库不同：人工导入的聚餐图片绝不会自动裁剪，完整保留原图构图与高清比例（超大图仅等比缩放到 1440px 以内保证清晰且发送迅速）。
3. 使用「自动采集高清图」时，软件会自动过滤商业水印图库与带角标社交平台来源、过滤低清模糊缩略图，并默认轻裁底边 6% 去除角落网站字样。
4. 每次点击「一键发送聚餐图到指定群」发出的图片会自动标记为「已发」，避免在群内发重穿帮；整库发完后会停止自动取图并提示采集或导入新图。
`
	diningAutoMinLongSide       = 720
	diningAutoMinShortSide      = 480
	diningManualMinSide         = 200
	diningMaxLongSide           = 1440
	diningDefaultTrimBottomPct  = 6
	diningMaxUploadBytes        = 20 * 1024 * 1024
)

// DiningPhotoInfo describes one locally stored dining photo under <appDir>/dining_photos.
type DiningPhotoInfo struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Hash   string `json:"hash"`
	Used   bool   `json:"used"`
	URL    string `json:"url"`
}

// DiningPoolSummary summarizes the local dining_photos folder.
type DiningPoolSummary struct {
	Dir       string            `json:"dir"`
	Total     int               `json:"total"`
	Unused    int               `json:"unused"`
	UsedCount int               `json:"used_count"`
	Exhausted bool              `json:"exhausted"` // true when Total > 0 && Unused == 0
	Items     []DiningPhotoInfo `json:"items"`
}

// DiningSaveStatus reports whether a saved dining photo was newly added, duplicate, or previously sent.
type DiningSaveStatus int

const (
	DiningSavedNew DiningSaveStatus = iota
	DiningSkippedDuplicate
	DiningSkippedUsed
)

// DiningImportResult summarizes a manual folder/file import operation for dining photos.
type DiningImportResult struct {
	Added          int               `json:"added"`
	SkippedDup     int               `json:"skipped_dup"`
	SkippedUsed    int               `json:"skipped_used"`
	SkippedInvalid int               `json:"skipped_invalid"`
	TotalFiles     int               `json:"total_files"`
	Pool           DiningPoolSummary `json:"pool"`
}

// DiningCollectResult summarizes one auto-collection run.
type DiningCollectResult struct {
	Added            int               `json:"added"`
	SkippedWatermark int               `json:"skipped_watermark"`
	SkippedLowRes    int               `json:"skipped_low_res"`
	SkippedDup       int               `json:"skipped_dup"`
	NextPage         int               `json:"next_page"`
	Total            int               `json:"total"`
	Pool             DiningPoolSummary `json:"pool"`
}

// DiningSendResult summarizes a one-click group dining photo send action.
type DiningSendResult struct {
	TargetGroupID string            `json:"target_group_id"`
	ActiveChat    string            `json:"active_chat"`
	SentFiles     []string          `json:"sent_files"`
	SentCount     int               `json:"sent_count"`
	Caption       string            `json:"caption,omitempty"`
	Pool          DiningPoolSummary `json:"pool"`
}

// Package-level endpoints overridable in unit tests.
var (
	dining360Endpoint   = "https://image.so.com/j"
	diningBaiduEndpoint = "https://image.baidu.com/search/acjson"
	diningBaiduBuckets  = [][2]int{
		{1280, 960},
		{1200, 900},
		{1080, 810},
		{1000, 750},
		{800, 600},
		{0, 0},
	}
)

// watermarkedHostBlacklist blocks commercial watermarked stock agencies and social/UGC portals
// that routinely stamp visible corner watermarks onto photos.
var watermarkedHostBlacklist = []string{
	// Chinese commercial stock & watermarked portals
	"vcg.com",
	"699pic.com",
	"58pic.com",
	"nipic.com",
	"huitu.com",
	"ooopic.com",
	"51yuansu.com",
	"ibaotu.com",
	"tuchong.com",
	"hellorf.com",
	"quanjing.com",
	"veer.com",
	"tukuppt.com",
	"photophoto.cn",
	"90sheji.com",
	"88tph.com",
	"16pic.com",
	"sccnn.com",
	"sucai999.com",
	"tooopen.com",
	"ivsky.com",
	"tupianzj.com",
	"redocn.com",
	"zcool.com.cn",
	"poco.cn",
	"zol.com.cn",
	"51miz.com",
	"16sucai.com",
	"sheji999.com",
	"meitu.com",
	// International watermarked stock agencies
	"shutterstock.com",
	"istockphoto.com",
	"gettyimages.com",
	"alamy.com",
	"123rf.com",
	"dreamstime.com",
	"depositphotos.com",
	"vecteezy.com",
	"freepik.com",
	"canstockphoto.com",
	"bigstockphoto.com",
	"pond5.com",
	"envato.com",
	// Corner-watermarked UGC / social / review portals
	"xiaohongshu.com",
	"xhscdn.com",
	"douyin.com",
	"douyinpic.com",
	"weibo.com",
	"sinaimg.cn",
	"toutiao.com",
	"toutiaoimg.com",
	"dianping.com",
	"dpfile.com",
	"meituan.com",
	"meituan.net",
	"mafengwo.net",
	"mafengwo.cn",
	"zhihu.com",
	"zhimg.com",
	"hdslb.com",
	"biliimg.com",
	"kuaishou.com",
	"kwimgs.com",
	"tieba.baidu.com",
	"tiebapic.baidu.com",
}

func DiningPhotosDir(appDir string) string {
	return filepath.Join(appDir, "dining_photos")
}

// EnsureDiningPhotosDir creates <appDir>/dining_photos and writes a usage guide txt if missing.
func EnsureDiningPhotosDir(appDir string) error {
	dir := DiningPhotosDir(appDir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	readmePath := filepath.Join(dir, diningFolderReadmeName)
	if _, err := os.Stat(readmePath); os.IsNotExist(err) {
		_ = os.WriteFile(readmePath, []byte(diningFolderReadmeContent), 0644)
	}
	return nil
}

// ExtractDiningKeyword extracts a search keyword from plain text or a pasted search URL.
func ExtractDiningKeyword(input string) string {
	s := strings.TrimSpace(input)
	if s == "" {
		return DefaultDiningKeyword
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
		return DefaultDiningKeyword
	}
	return s
}

func hostMatchesDomain(host, domain string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	domain = strings.ToLower(strings.TrimSpace(domain))
	if host == "" || domain == "" {
		return false
	}
	if host == domain || strings.HasSuffix(host, "."+domain) {
		return true
	}
	return false
}

// isWatermarkedHost checks whether an image URL or its referring page URL/host comes from
// a known commercial watermarked stock agency, corner-watermarked social site, or explicit watermark path.
func isWatermarkedHost(rawURL, pageURLOrHost string) bool {
	checkOne := func(raw string) bool {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return false
		}
		lower := strings.ToLower(raw)
		for _, badTok := range []string{"watermark", "shuiyin", "sy_mark", "withmark", "/wm/"} {
			if strings.Contains(lower, badTok) {
				return true
			}
		}
		host := ""
		if strings.Contains(raw, "://") {
			if u, err := url.Parse(raw); err == nil {
				host = u.Hostname()
			}
		} else {
			if u, err := url.Parse("https://" + raw); err == nil {
				host = u.Hostname()
			} else {
				host = raw
			}
		}
		for _, blocked := range watermarkedHostBlacklist {
			if hostMatchesDomain(host, blocked) {
				return true
			}
		}
		return false
	}
	return checkOne(rawURL) || checkOne(pageURLOrHost)
}

// ListDiningPhotosWithUsed returns all locally stored dining photos in <appDir>/dining_photos
// sorted in natural order, with dimensions & sent status annotated from usedHashes.
func ListDiningPhotosWithUsed(appDir string, usedHashes []string) (DiningPoolSummary, error) {
	dir := DiningPhotosDir(appDir)
	summary := DiningPoolSummary{
		Dir:   dir,
		Items: []DiningPhotoInfo{},
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return summary, nil
		}
		return summary, err
	}
	usedSet := makeUsedSet(usedHashes)
	items := make([]DiningPhotoInfo, 0, len(entries))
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
		w, ht := 0, 0
		if cfg, _, cerr := image.DecodeConfig(bytes.NewReader(raw)); cerr == nil {
			w, ht = cfg.Width, cfg.Height
		}
		items = append(items, DiningPhotoInfo{
			Name:   e.Name(),
			Size:   info.Size(),
			Width:  w,
			Height: ht,
			Hash:   h,
			Used:   isUsed,
			URL:    "/api/dining/file?name=" + url.QueryEscape(e.Name()),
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

// ClearDiningPhotos deletes all dining photo image files under <appDir>/dining_photos (preserving README txt).
func ClearDiningPhotos(appDir string) error {
	dir := DiningPhotosDir(appDir)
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

// ClearUsedDiningPhotoFiles deletes only already-sent dining photo files while leaving unsent photos intact.
func ClearUsedDiningPhotoFiles(appDir string, usedHashes []string) (int, error) {
	summary, err := ListDiningPhotosWithUsed(appDir, usedHashes)
	if err != nil {
		return 0, err
	}
	dir := DiningPhotosDir(appDir)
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

// DeleteDiningPhotoFile safely deletes one dining photo by basename inside <appDir>/dining_photos.
func DeleteDiningPhotoFile(appDir, name string) error {
	name = strings.TrimSpace(name)
	if name == "" || filepath.Base(name) != name || strings.ContainsAny(name, `/\`) || !isAvatarExt(name) {
		return errors.New("无效的聚餐图片文件名")
	}
	target := filepath.Join(DiningPhotosDir(appDir), name)
	if err := os.Remove(target); err != nil {
		if os.IsNotExist(err) {
			return errors.New("图片文件不存在或已被删除")
		}
		return err
	}
	return nil
}

// SaveDiningPhotoWithStatus validates, normalizes (preserving natural HD aspect ratio; never crops when isManual=true),
// deduplicates by SHA-256 hash against disk & usedSet, and writes the JPEG into <appDir>/dining_photos.
func SaveDiningPhotoWithStatus(appDir string, raw []byte, usedSet map[string]struct{}, isManual bool, trimBottomPercent int) (DiningPhotoInfo, DiningSaveStatus, error) {
	jpegBytes, w, ht, err := normalizeDiningPhotoJPEG(raw, isManual, trimBottomPercent)
	if err != nil {
		return DiningPhotoInfo{}, DiningSkippedDuplicate, err
	}
	h := hashBytesShort(jpegBytes)
	if usedSet != nil {
		if _, alreadyUsed := usedSet[h]; alreadyUsed {
			return DiningPhotoInfo{Hash: h, Width: w, Height: ht, Used: true}, DiningSkippedUsed, nil
		}
	}
	dir := DiningPhotosDir(appDir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return DiningPhotoInfo{}, DiningSkippedDuplicate, err
	}
	name := "dining_" + h[:12] + ".jpg"
	dst := filepath.Join(dir, name)
	if st, err := os.Stat(dst); err == nil && st.Size() > 0 {
		return DiningPhotoInfo{
			Name:   name,
			Size:   st.Size(),
			Width:  w,
			Height: ht,
			Hash:   h,
			URL:    "/api/dining/file?name=" + url.QueryEscape(name),
		}, DiningSkippedDuplicate, nil
	}
	if err := os.WriteFile(dst, jpegBytes, 0644); err != nil {
		return DiningPhotoInfo{}, DiningSkippedDuplicate, err
	}
	return DiningPhotoInfo{
		Name:   name,
		Size:   int64(len(jpegBytes)),
		Width:  w,
		Height: ht,
		Hash:   h,
		URL:    "/api/dining/file?name=" + url.QueryEscape(name),
	}, DiningSavedNew, nil
}

// ImportDiningPhotosFromDir recursively imports all supported dining photos from srcDir into <appDir>/dining_photos
// WITHOUT bottom cropping (preserving user-supplied original framing).
func ImportDiningPhotosFromDir(appDir, srcDir string, usedHashes []string) (DiningImportResult, error) {
	var res DiningImportResult
	srcDir = strings.TrimSpace(srcDir)
	if srcDir == "" {
		return res, errors.New("请先选择有效的聚餐图片文件夹")
	}
	st, err := os.Stat(srcDir)
	if err != nil {
		return res, fmt.Errorf("无法读取文件夹: %w", err)
	}
	if !st.IsDir() {
		return res, errors.New("所选路径不是文件夹")
	}
	_ = EnsureDiningPhotosDir(appDir)

	absDst, _ := filepath.Abs(DiningPhotosDir(appDir))
	absSrc, _ := filepath.Abs(srcDir)
	if absDst != "" && strings.EqualFold(filepath.Clean(absSrc), filepath.Clean(absDst)) {
		pool, _ := ListDiningPhotosWithUsed(appDir, usedHashes)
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
	for _, cf := range files {
		f, oerr := os.Open(cf.full)
		if oerr != nil {
			res.SkippedInvalid++
			continue
		}
		raw, rerr := io.ReadAll(io.LimitReader(f, diningMaxUploadBytes+1))
		_ = f.Close()
		if rerr != nil || len(raw) == 0 || len(raw) > diningMaxUploadBytes {
			res.SkippedInvalid++
			continue
		}
		_, status, serr := SaveDiningPhotoWithStatus(appDir, raw, usedSet, true, 0)
		if serr != nil {
			res.SkippedInvalid++
			continue
		}
		switch status {
		case DiningSavedNew:
			res.Added++
		case DiningSkippedUsed:
			res.SkippedUsed++
		default:
			res.SkippedDup++
		}
	}

	pool, _ := ListDiningPhotosWithUsed(appDir, usedHashes)
	res.Pool = pool
	return res, nil
}

// PickNextUnusedDiningPhotos picks up to count (1..9) unsent dining photos sequentially starting at cursor.
// It NEVER repeats already-sent photos: if all photos are used, returns ErrDiningPhotosExhausted.
func PickNextUnusedDiningPhotos(appDir string, cursor, count int, usedHashes []string) ([]DiningPhotoInfo, int, DiningPoolSummary, error) {
	if count < 1 {
		count = 1
	}
	if count > 9 {
		count = 9
	}
	summary, err := ListDiningPhotosWithUsed(appDir, usedHashes)
	if err != nil {
		return nil, cursor, summary, err
	}
	if len(summary.Items) == 0 {
		return nil, 0, summary, ErrDiningPhotosEmpty
	}
	n := len(summary.Items)
	if cursor < 0 || cursor >= n {
		cursor = 0
	}
	picked := make([]DiningPhotoInfo, 0, count)
	nextCursor := cursor
	for offset := 0; offset < n && len(picked) < count; offset++ {
		idx := (cursor + offset) % n
		if !summary.Items[idx].Used {
			picked = append(picked, summary.Items[idx])
			nextCursor = (idx + 1) % n
		}
	}
	if len(picked) == 0 {
		return nil, cursor, summary, ErrDiningPhotosExhausted
	}
	return picked, nextCursor, summary, nil
}

// ResolveDiningPhotosByNames validates and resolves explicitly gallery-selected photo basenames (max 9).
func ResolveDiningPhotosByNames(appDir string, names []string, usedHashes []string) ([]DiningPhotoInfo, DiningPoolSummary, error) {
	summary, err := ListDiningPhotosWithUsed(appDir, usedHashes)
	if err != nil {
		return nil, summary, err
	}
	byName := make(map[string]DiningPhotoInfo, len(summary.Items))
	for _, it := range summary.Items {
		byName[it.Name] = it
	}
	seen := make(map[string]struct{}, len(names))
	picked := make([]DiningPhotoInfo, 0, len(names))
	for _, rawName := range names {
		name := strings.TrimSpace(rawName)
		if name == "" || filepath.Base(name) != name || strings.ContainsAny(name, `/\`) {
			return nil, summary, fmt.Errorf("无效的图片文件名: %s", rawName)
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		it, ok := byName[name]
		if !ok {
			return nil, summary, fmt.Errorf("所选聚餐图片不存在或已被删除: %s", name)
		}
		picked = append(picked, it)
		if len(picked) >= 9 {
			break
		}
	}
	if len(picked) == 0 {
		return nil, summary, errors.New("未选择有效的聚餐图片")
	}
	return picked, summary, nil
}

type diningCandidate struct {
	ImgURL  string
	PageURL string
	Referer string
}

// CollectDiningPhotosWithOptions searches China-native HD image sources (360 + Baidu multi-resolution HD fallback),
// filters out watermarked stock/social hosts and low-res/poster images, optionally trims bottom 6% corner strip,
// and saves deduplicated HD JPEGs into <appDir>/dining_photos.
func CollectDiningPhotosWithOptions(
	ctx context.Context,
	appDir, keywordOrURL string,
	wantCount, startPage int,
	trimBottom bool,
	usedHashes []string,
	logFn func(level, format string, args ...any),
) (DiningCollectResult, error) {
	var res DiningCollectResult
	if wantCount < 1 {
		wantCount = 20
	}
	if wantCount > 100 {
		wantCount = 100
	}
	if startPage < 0 {
		startPage = 0
	}
	_ = EnsureDiningPhotosDir(appDir)

	keyword := ExtractDiningKeyword(keywordOrURL)
	trimPct := 0
	if trimBottom {
		trimPct = diningDefaultTrimBottomPct
	}
	if logFn != nil {
		trimDesc := "关闭"
		if trimPct > 0 {
			trimDesc = fmt.Sprintf("开启（轻裁底边 %d%% 去角标）", trimPct)
		}
		logFn("info", "开始自动采集高清无水印聚餐图（关键词：%s，目标 %d 张，底边去角标：%s）...", keyword, wantCount, trimDesc)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	candidates, nextPage, skippedWM, err := discoverDiningCandidates(ctx, client, keyword, startPage, wantCount*4)
	res.SkippedWatermark = skippedWM
	res.NextPage = nextPage
	if len(candidates) == 0 {
		pool, _ := ListDiningPhotosWithUsed(appDir, usedHashes)
		res.Pool = pool
		res.Total = pool.Total
		if err == nil {
			err = errors.New("未搜索到符合高清无水印条件的聚餐图片，可更换关键词或人工导入本地图片")
		}
		return res, fmt.Errorf("采集高清聚餐图失败: %w", err)
	}

	usedSet := makeUsedSet(usedHashes)
	var (
		mu                  sync.Mutex
		added               int
		skippedLowRes       int
		skippedDup          int
		jobs                = make(chan diningCandidate, len(candidates))
		wg                  sync.WaitGroup
		stopCtx, stopCancel = context.WithCancel(ctx)
	)
	defer stopCancel()

	for _, c := range candidates {
		jobs <- c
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
			for cand := range jobs {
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
				raw, derr := downloadDiningImage(stopCtx, client, cand)
				if derr != nil {
					continue
				}
				_, status, serr := SaveDiningPhotoWithStatus(appDir, raw, usedSet, false, trimPct)
				if serr != nil {
					mu.Lock()
					skippedLowRes++
					mu.Unlock()
					continue
				}
				if status != DiningSavedNew {
					mu.Lock()
					skippedDup++
					mu.Unlock()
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
					logFn("info", "高清聚餐图采集进度：%d/%d 张已保存到 dining_photos", cur, wantCount)
				}
			}
		}()
	}
	wg.Wait()

	pool, _ := ListDiningPhotosWithUsed(appDir, usedHashes)
	res.Added = added
	res.SkippedLowRes = skippedLowRes
	res.SkippedDup = skippedDup
	res.Total = pool.Total
	res.Pool = pool

	if added == 0 && pool.Unused == 0 {
		return res, errors.New("本批未采集到新的高清无水印聚餐图（可能已被过滤或去重，请切换推荐关键词重试，或直接人工导入本地聚餐图片）")
	}
	if logFn != nil {
		logFn("ok", "高清聚餐图采集完成：本次新增 %d 张（拦截水印源 %d / 过滤低清 %d / 跳过重复 %d），当前可用 %d / 共 %d 张",
			added, res.SkippedWatermark, res.SkippedLowRes, res.SkippedDup, pool.Unused, pool.Total)
	}
	return res, nil
}

func isNonPhotoTitle(title string) bool {
	t := strings.ToLower(strings.TrimSpace(title))
	if t == "" {
		return false
	}
	for _, kw := range []string{
		"漫画", "卡通", "插画", "手绘", "简笔画", "矢量", "素材", "模板",
		"海报", "表情包", "动漫", "宣传单", "广告图", "剧照", "电视剧",
		"电影截图", "视频截图", "logo", "ppt", "背景图", "psd", "ai素材",
	} {
		if strings.Contains(t, kw) {
			return true
		}
	}
	return false
}

func discoverDiningCandidates(ctx context.Context, client *http.Client, keyword string, startPage, maxURLs int) ([]diningCandidate, int, int, error) {
	if maxURLs < 20 {
		maxURLs = 20
	}
	seen := make(map[string]struct{}, maxURLs)
	out := make([]diningCandidate, 0, maxURLs)
	skippedWM := 0
	var lastErr error

	addCandidate := func(imgURL, pageURL, title, referer string, w, h int) bool {
		imgURL = strings.TrimSpace(imgURL)
		if imgURL == "" || (!strings.HasPrefix(imgURL, "http://") && !strings.HasPrefix(imgURL, "https://")) {
			return false
		}
		if isWatermarkedHost(imgURL, pageURL) || isNonPhotoTitle(title) {
			skippedWM++
			return false
		}
		// Pre-filter explicitly reported low-resolution thumbnails when metadata is available.
		if w > 0 && h > 0 {
			longSide, shortSide := w, h
			if shortSide > longSide {
				longSide, shortSide = shortSide, longSide
			}
			if longSide < diningAutoMinLongSide || shortSide < diningAutoMinShortSide {
				return false
			}
			ratio := float64(w) / float64(h)
			if ratio < 0.52 || ratio > 2.05 {
				return false
			}
		}
		if _, dup := seen[imgURL]; dup {
			return false
		}
		seen[imgURL] = struct{}{}
		out = append(out, diningCandidate{ImgURL: imgURL, PageURL: pageURL, Referer: referer})
		return len(out) >= maxURLs
	}

	const pageCycle = 12
	nextPage := (startPage + 1) % pageCycle

	// Source 1: 360 Image Search HD JSON (real Chinese dining photos with explicit width/height + source link)
	for step := 0; step < 3 && len(out) < maxURLs; step++ {
		if ctx.Err() != nil {
			break
		}
		pageIdx := (startPage + step) % pageCycle
		sn := pageIdx * 30
		u := fmt.Sprintf("%s?q=%s&sn=%d&pn=30", dining360Endpoint, url.QueryEscape(keyword), sn)
		items, err := fetch360DiningPage(ctx, client, u)
		if err != nil {
			lastErr = err
			break
		}
		if len(items) == 0 {
			break
		}
		nextPage = (pageIdx + 1) % pageCycle
		for _, it := range items {
			if addCandidate(it.Img, it.Link, it.Title, "https://image.so.com/", it.Width, it.Height) {
				break
			}
		}
	}

	// Source 2: Baidu Image Search JSON across HD dimension buckets (reliable multi-bucket fallback & top-up)
	if len(out) < maxURLs && ctx.Err() == nil {
		bucketCount := len(diningBaiduBuckets)
		for bStep := 0; bStep < bucketCount && len(out) < maxURLs; bStep++ {
			if ctx.Err() != nil {
				break
			}
			bucket := diningBaiduBuckets[(startPage+bStep)%bucketCount]
			pn := ((startPage + bStep) / bucketCount) * 30
			u := fmt.Sprintf("%s?tn=resultjson_com&ipn=rj&ct=201326592&fp=result&word=%s&pn=%d&rn=30",
				diningBaiduEndpoint, url.QueryEscape(keyword), pn)
			if bucket[0] > 0 && bucket[1] > 0 {
				u += fmt.Sprintf("&width=%d&height=%d", bucket[0], bucket[1])
			}
			items, err := fetchBaiduDiningPage(ctx, client, u)
			if err != nil {
				lastErr = err
				continue
			}
			for _, it := range items {
				if addCandidate(it.Img, it.Host, it.Title, "https://image.baidu.com/", it.Width, it.Height) {
					break
				}
			}
		}
	}

	if len(out) > 0 {
		return out, nextPage, skippedWM, nil
	}
	return out, nextPage, skippedWM, lastErr
}

type so360Item struct {
	Img    string
	Link   string
	Title  string
	Width  int
	Height int
}

func parseFlexInt(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var n int
	if err := json.Unmarshal(raw, &n); err == nil {
		return n
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		v, _ := strconv.Atoi(strings.TrimSpace(s))
		return v
	}
	return 0
}

func fetch360DiningPage(ctx context.Context, client *http.Client, searchURL string) ([]so360Item, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, searchURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("Referer", "https://image.so.com/")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("360图片接口 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		List []struct {
			Img    string          `json:"img"`
			Link   string          `json:"link"`
			Title  string          `json:"title"`
			Width  json.RawMessage `json:"width"`
			Height json.RawMessage `json:"height"`
		} `json:"list"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	out := make([]so360Item, 0, len(parsed.List))
	for _, it := range parsed.List {
		if strings.TrimSpace(it.Img) == "" {
			continue
		}
		out = append(out, so360Item{
			Img:    strings.TrimSpace(it.Img),
			Link:   strings.TrimSpace(it.Link),
			Title:  strings.TrimSpace(it.Title),
			Width:  parseFlexInt(it.Width),
			Height: parseFlexInt(it.Height),
		})
	}
	return out, nil
}

type baiduDiningItem struct {
	Img    string
	Host   string
	Title  string
	Width  int
	Height int
}

func fetchBaiduDiningPage(ctx context.Context, client *http.Client, searchURL string) ([]baiduDiningItem, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, searchURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("Referer", "https://image.baidu.com/")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("百度图片接口 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	// Baidu acjson occasionally emits invalid backslash escapes inside titles; sanitize control chars only if decode fails.
	var parsed struct {
		Data []struct {
			MiddleURL        string          `json:"middleURL"`
			HoverURL         string          `json:"hoverURL"`
			ThumbURL         string          `json:"thumbURL"`
			FromURLHost      string          `json:"fromURLHost"`
			FromPageTitleEnc string          `json:"fromPageTitleEnc"`
			FromPageTitle    string          `json:"fromPageTitle"`
			Width            json.RawMessage `json:"width"`
			Height           json.RawMessage `json:"height"`
			ReplaceURL       []struct {
				ObjURL  string `json:"ObjURL"`
				FromURL string `json:"FromURL"`
			} `json:"replaceUrl"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		// Retry after stripping stray invalid escapes
		cleaned := bytes.ReplaceAll(body, []byte(`\'`), []byte(`'`))
		if err2 := json.Unmarshal(cleaned, &parsed); err2 != nil {
			return nil, err
		}
	}
	out := make([]baiduDiningItem, 0, len(parsed.Data))
	for _, it := range parsed.Data {
		w := parseFlexInt(it.Width)
		h := parseFlexInt(it.Height)
		host := strings.TrimSpace(it.FromURLHost)
		title := strings.TrimSpace(it.FromPageTitleEnc)
		if title == "" {
			title = strings.TrimSpace(it.FromPageTitle)
		}
		best := ""
		// Prefer original high-res ObjURL if not watermarked, else hoverURL / middleURL.
		for _, rep := range it.ReplaceURL {
			if host == "" && rep.FromURL != "" {
				host = rep.FromURL
			}
			if u := strings.TrimSpace(rep.ObjURL); strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
				best = u
				break
			}
		}
		if best == "" {
			if u := strings.TrimSpace(it.HoverURL); strings.HasPrefix(u, "http") {
				best = u
			} else if u := strings.TrimSpace(it.MiddleURL); strings.HasPrefix(u, "http") {
				best = u
			} else if u := strings.TrimSpace(it.ThumbURL); strings.HasPrefix(u, "http") {
				best = u
			}
		}
		if best == "" {
			continue
		}
		out = append(out, baiduDiningItem{
			Img:    best,
			Host:   host,
			Title:  title,
			Width:  w,
			Height: h,
		})
	}
	return out, nil
}

func downloadDiningImage(ctx context.Context, client *http.Client, cand diningCandidate) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, cand.ImgURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	if cand.Referer != "" {
		req.Header.Set("Referer", cand.Referer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if ct := strings.ToLower(resp.Header.Get("Content-Type")); ct != "" && !strings.HasPrefix(ct, "image/") && !strings.Contains(ct, "octet-stream") {
		return nil, errors.New("非图片响应")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 12*1024*1024))
	if err != nil {
		return nil, err
	}
	if len(data) < 8*1024 {
		return nil, errors.New("图片体积过小，疑似缩略图")
	}
	return data, nil
}

// normalizeDiningPhotoJPEG decodes JPEG/PNG/GIF/WebP/BMP, enforces HD quality rules for auto-collected images,
// optionally trims bottom corner watermark strip (ONLY when isManual == false), preserves natural aspect ratio
// up to diningMaxLongSide (1440px), and encodes as crisp JPEG Q92 (without EXIF).
func normalizeDiningPhotoJPEG(raw []byte, isManual bool, trimBottomPercent int) ([]byte, int, int, error) {
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, 0, 0, fmt.Errorf("不支持或损坏的图片格式: %w", err)
	}
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= 0 || sh <= 0 {
		return nil, 0, 0, errors.New("无效的图片尺寸")
	}

	if isManual {
		if sw < diningManualMinSide || sh < diningManualMinSide {
			return nil, 0, 0, fmt.Errorf("图片尺寸过小 (%dx%d，人工导入需至少 %dx%d)", sw, sh, diningManualMinSide, diningManualMinSide)
		}
		trimBottomPercent = 0 // Manual imports NEVER crop user photos
	} else {
		longSide, shortSide := sw, sh
		if shortSide > longSide {
			longSide, shortSide = shortSide, longSide
		}
		if longSide < diningAutoMinLongSide || shortSide < diningAutoMinShortSide {
			return nil, 0, 0, fmt.Errorf("分辨率不达高清标准 (%dx%d，需长边>=%d 且短边>=%d)", sw, sh, diningAutoMinLongSide, diningAutoMinShortSide)
		}
		ratio := float64(sw) / float64(sh)
		if ratio < 0.52 || ratio > 2.05 {
			return nil, 0, 0, fmt.Errorf("宽高比异常 (%.2f)，疑似广告长图", ratio)
		}
		if trimBottomPercent < 0 {
			trimBottomPercent = 0
		}
		if trimBottomPercent > 15 {
			trimBottomPercent = 15
		}
	}

	cropX := b.Min.X
	cropY := b.Min.Y
	cropW := sw
	cropH := sh
	if trimBottomPercent > 0 {
		trimPx := int(math.Round(float64(sh) * float64(trimBottomPercent) / 100.0))
		if trimPx > 0 && sh-trimPx >= diningAutoMinShortSide/2 {
			cropH = sh - trimPx
		}
	}

	dstW, dstH := cropW, cropH
	maxSide := cropW
	if cropH > maxSide {
		maxSide = cropH
	}
	if maxSide > diningMaxLongSide {
		scale := float64(diningMaxLongSide) / float64(maxSide)
		dstW = int(math.Round(float64(cropW) * scale))
		dstH = int(math.Round(float64(cropH) * scale))
		if dstW < 1 {
			dstW = 1
		}
		if dstH < 1 {
			dstH = 1
		}
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if dstW == cropW && dstH == cropH {
		for y := 0; y < dstH; y++ {
			for x := 0; x < dstW; x++ {
				r, g, bl, _ := src.At(cropX+x, cropY+y).RGBA()
				dst.SetRGBA(x, y, color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(bl >> 8), A: 255})
			}
		}
	} else {
		scaleX := float64(cropW) / float64(dstW)
		scaleY := float64(cropH) / float64(dstH)
		for y := 0; y < dstH; y++ {
			sy := float64(cropY) + (float64(y)+0.5)*scaleY - 0.5
			y0 := int(sy)
			if y0 < cropY {
				y0 = cropY
			}
			y1 := y0 + 1
			if y1 >= cropY+cropH {
				y1 = cropY + cropH - 1
			}
			fy := sy - float64(y0)
			if fy < 0 {
				fy = 0
			} else if fy > 1 {
				fy = 1
			}
			for x := 0; x < dstW; x++ {
				sx := float64(cropX) + (float64(x)+0.5)*scaleX - 0.5
				x0 := int(sx)
				if x0 < cropX {
					x0 = cropX
				}
				x1 := x0 + 1
				if x1 >= cropX+cropW {
					x1 = cropX + cropW - 1
				}
				fx := sx - float64(x0)
				if fx < 0 {
					fx = 0
				} else if fx > 1 {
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
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 92}); err != nil {
		return nil, 0, 0, err
	}
	return buf.Bytes(), dstW, dstH, nil
}
