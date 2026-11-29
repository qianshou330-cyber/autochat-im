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
	"image/jpeg"
	_ "image/png"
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

// AvatarInfo describes one locally cached avatar file under <appDir>/avatars.
type AvatarInfo struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	URL  string `json:"url"`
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

func isAvatarExt(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".jpg" || ext == ".jpeg" || ext == ".png"
}

// ListAvatars returns all locally stored avatar images in <appDir>/avatars sorted by filename.
func ListAvatars(appDir string) ([]AvatarInfo, error) {
	dir := AvatarsDir(appDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []AvatarInfo{}, nil
		}
		return nil, err
	}
	items := make([]AvatarInfo, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !isAvatarExt(e.Name()) {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil || info.Size() == 0 {
			continue
		}
		items = append(items, AvatarInfo{
			Name: e.Name(),
			Size: info.Size(),
			URL:  "/api/avatars/file?name=" + url.QueryEscape(e.Name()),
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return items, nil
}

// ClearAvatars deletes all local avatar image files under <appDir>/avatars.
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

// SaveNormalizedAvatar validates, center-crops & scales raw image bytes into a crisp 300x300 JPEG,
// and saves it deduplicated by SHA-256 into <appDir>/avatars.
func SaveNormalizedAvatar(appDir string, raw []byte) (AvatarInfo, bool, error) {
	jpegBytes, err := normalizeAvatarJPEG(raw)
	if err != nil {
		return AvatarInfo{}, false, err
	}
	dir := AvatarsDir(appDir)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return AvatarInfo{}, false, err
	}
	sum := sha256.Sum256(jpegBytes)
	name := "avatar_" + hex.EncodeToString(sum[:6]) + ".jpg"
	dst := filepath.Join(dir, name)
	if st, err := os.Stat(dst); err == nil && st.Size() > 0 {
		return AvatarInfo{
			Name: name,
			Size: st.Size(),
			URL:  "/api/avatars/file?name=" + url.QueryEscape(name),
		}, false, nil
	}
	if err := os.WriteFile(dst, jpegBytes, 0644); err != nil {
		return AvatarInfo{}, false, err
	}
	return AvatarInfo{
		Name: name,
		Size: int64(len(jpegBytes)),
		URL:  "/api/avatars/file?name=" + url.QueryEscape(name),
	}, true, nil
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

// PickNextAvatar selects the next avatar in rotation from <appDir>/avatars.
func PickNextAvatar(appDir string, cursor int) (AvatarInfo, int, error) {
	items, err := ListAvatars(appDir)
	if err != nil {
		return AvatarInfo{}, cursor, err
	}
	if len(items) == 0 {
		return AvatarInfo{}, 0, errors.New("本地头像库为空")
	}
	if cursor < 0 {
		cursor = 0
	}
	idx := cursor % len(items)
	next := (idx + 1) % len(items)
	return items[idx], next, nil
}

// CollectAvatars fetches public avatar images for keywordOrURL into <appDir>/avatars,
// deduplicating against already-stored files and normalizing every image to 300x300 JPEG.
func CollectAvatars(ctx context.Context, appDir, keywordOrURL string, wantCount int, logFn func(level, format string, args ...any)) (int, int, error) {
	if wantCount < 1 {
		wantCount = 20
	}
	if wantCount > 100 {
		wantCount = 100
	}
	keyword := ExtractAvatarKeyword(keywordOrURL)
	if logFn != nil {
		logFn("info", "开始自动采集头像到本地（关键词：%s，目标新增 %d 张）...", keyword, wantCount)
	}

	client := &http.Client{Timeout: 12 * time.Second}
	candidates, err := discoverAvatarURLs(ctx, client, keyword, wantCount*3)
	if err != nil || len(candidates) == 0 {
		if err == nil {
			err = errors.New("未搜索到可下载的头像图片")
		}
		return 0, 0, fmt.Errorf("采集头像搜索失败: %w", err)
	}

	var (
		mu      sync.Mutex
		added   int
		jobs    = make(chan string, len(candidates))
		wg      sync.WaitGroup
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
				_, created, serr := SaveNormalizedAvatar(appDir, raw)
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
					logFn("info", "头像采集进度：%d/%d 张已保存到本地 avatars 目录", cur, wantCount)
				}
			}
		}()
	}
	wg.Wait()

	items, _ := ListAvatars(appDir)
	if added == 0 && len(items) == 0 {
		return 0, 0, errors.New("未能成功下载有效头像图片，请检查网络或手动将图片放入 avatars 文件夹")
	}
	if logFn != nil {
		logFn("ok", "头像采集完成：本次新增 %d 张，本地头像库共 %d 张（目录：%s）", added, len(items), AvatarsDir(appDir))
	}
	return added, len(items), nil
}

func discoverAvatarURLs(ctx context.Context, client *http.Client, keyword string, maxURLs int) ([]string, error) {
	seen := make(map[string]struct{})
	out := make([]string, 0, maxURLs)
	var lastErr error

	for _, base := range avatarSearchEndpoints {
		for pageIdx := 0; pageIdx < 4 && len(out) < maxURLs; pageIdx++ {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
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
				break
			}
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
		if len(out) > 0 {
			return out, nil
		}
	}
	return out, lastErr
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

// normalizeAvatarJPEG decodes JPEG/PNG, center-crops to a square, bilinear-scales to 300x300,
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
