package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

func makeTestDiningJPEG(t *testing.T, w, h int, seed byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x*3 + int(seed)*29) % 256),
				G: uint8((y*5 + int(seed)*47) % 256),
				B: uint8(((x + y) + int(seed)*71) % 256),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg %dx%d: %v", w, h, err)
	}
	// Ensure >= 8KB so downloadDiningImage accepts it as non-thumbnail
	if buf.Len() < 9000 {
		// Re-encode with noisy pattern so JPEG size exceeds 8KB
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				v := uint8((x*17 ^ y*31 ^ int(seed)*13) & 0xff)
				img.SetRGBA(x, y, color.RGBA{R: v, G: uint8(v ^ 0x55), B: uint8(v ^ 0xaa), A: 255})
			}
		}
		buf.Reset()
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
			t.Fatalf("re-encode noisy jpeg: %v", err)
		}
	}
	return buf.Bytes()
}

func makeTestDiningPNG(t *testing.T, w, h int, seed byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x + int(seed)*19) % 256),
				G: uint8((y + int(seed)*37) % 256),
				B: uint8((x ^ y) % 256),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestDiningWatermarkHostBlacklist(t *testing.T) {
	blockedCases := []struct {
		imgURL  string
		pageURL string
	}{
		{"https://img.vcg.com/a/b.jpg", ""},
		{"https://pic.699pic.com/photo/123.jpg", ""},
		{"https://img.58pic.com/01.jpg", ""},
		{"https://cdn.shutterstock.com/food.jpg", ""},
		{"https://media.gettyimages.com/dinner.jpg", ""},
		{"https://p0.meituan.net/deal/abc.jpg", ""},
		{"https://qcloud.dpfile.com/pc/food.jpg", ""},
		{"https://sns-webpic-qc.xhscdn.com/abc.jpg", ""},
		{"https://wx1.sinaimg.cn/large/abc.jpg", ""},
		{"https://cdn.example.com/clean.jpg", "https://www.vcg.com/creative/123"},
		{"https://cdn.example.com/clean.jpg", "xiaohongshu.com"},
		{"https://cdn.example.com/photo_watermark_1200.jpg", ""},
		{"https://cdn.example.com/shuiyin/table.jpg", ""},
	}
	for _, tc := range blockedCases {
		if !isWatermarkedHost(tc.imgURL, tc.pageURL) {
			t.Errorf("expected watermarked host/path to be blocked: img=%q page=%q", tc.imgURL, tc.pageURL)
		}
	}

	allowedCases := []struct {
		imgURL  string
		pageURL string
	}{
		{"https://img.example-blog.cn/uploads/2026/dinner_table.jpg", "https://blog.example.cn/post/1"},
		{"https://p3.qhimg.com/t01abcdef1234567890.jpg", "https://food.sohu.com/a/12345"},
		{"https://img2.baidu.com/it/u=123,456&fm=253&fmt=auto", "www.sohu.com"},
	}
	for _, tc := range allowedCases {
		if isWatermarkedHost(tc.imgURL, tc.pageURL) {
			t.Errorf("expected clean source to be allowed: img=%q page=%q", tc.imgURL, tc.pageURL)
		}
	}

	for _, badTitle := range []string{"朋友聚餐漫画插画", "饭店海报模板", "聚餐搞笑表情包", "聚餐电视剧剧照"} {
		if !isNonPhotoTitle(badTitle) {
			t.Errorf("expected non-photo title to be filtered: %q", badTitle)
		}
	}
	for _, goodTitle := range []string{"周末和朋友聚餐点了一大桌家常菜", "家人团圆饭圆桌美食实拍"} {
		if isNonPhotoTitle(goodTitle) {
			t.Errorf("expected real photo title to be allowed: %q", goodTitle)
		}
	}
}

func TestDiningPhotoNormalizationAndResolutionFilter(t *testing.T) {
	// 1. Auto-collect rejects low-res thumbnail (400x300)
	lowRes := makeTestDiningJPEG(t, 400, 300, 1)
	if _, _, _, err := normalizeDiningPhotoJPEG(lowRes, false, 6); err == nil {
		t.Fatalf("expected auto-collect to reject 400x300 low-res image")
	}

	// 2. Auto-collect rejects tall marketing poster (600x1800)
	poster := makeTestDiningJPEG(t, 600, 1800, 2)
	if _, _, _, err := normalizeDiningPhotoJPEG(poster, false, 6); err == nil {
		t.Fatalf("expected auto-collect to reject tall poster 600x1800")
	}

	// 3. Auto-collect trims bottom 6% cleanly on HD 1200x900 photo -> 1200x846
	hdPhoto := makeTestDiningJPEG(t, 1200, 900, 3)
	outAuto, wAuto, hAuto, err := normalizeDiningPhotoJPEG(hdPhoto, false, 6)
	if err != nil {
		t.Fatalf("expected HD photo to pass auto-collect: %v", err)
	}
	if wAuto != 1200 || hAuto != 846 {
		t.Fatalf("expected bottom-6%% trimmed dimensions 1200x846, got %dx%d", wAuto, hAuto)
	}
	if len(outAuto) < 1024 {
		t.Fatalf("expected valid JPEG bytes, got %d bytes", len(outAuto))
	}

	// 4. Manual import NEVER crops even if trimBottomPercent=6 is passed, and accepts 320x240
	_, wMan, hMan, err := normalizeDiningPhotoJPEG(hdPhoto, true, 6)
	if err != nil {
		t.Fatalf("manual HD photo failed: %v", err)
	}
	if wMan != 1200 || hMan != 900 {
		t.Fatalf("expected manual import to NEVER crop (1200x900), got %dx%d", wMan, hMan)
	}
	smallManual := makeTestDiningPNG(t, 320, 240, 4)
	if _, wSmall, hSmall, err := normalizeDiningPhotoJPEG(smallManual, true, 6); err != nil || wSmall != 320 || hSmall != 240 {
		t.Fatalf("expected manual import 320x240 PNG to succeed untouched, got %dx%d err=%v", wSmall, hSmall, err)
	}

	// 5. Oversized 2400x1600 scales proportionally to 1440x960
	huge := makeTestDiningJPEG(t, 2400, 1600, 5)
	_, wScaled, hScaled, err := normalizeDiningPhotoJPEG(huge, true, 0)
	if err != nil {
		t.Fatalf("oversized manual photo failed: %v", err)
	}
	if wScaled != 1440 || hScaled != 960 {
		t.Fatalf("expected proportional downscale to 1440x960, got %dx%d", wScaled, hScaled)
	}
}

func TestDiningCollectAndSequentialNoRepeat(t *testing.T) {
	hd1 := makeTestDiningJPEG(t, 1024, 768, 11)
	hd2 := makeTestDiningJPEG(t, 960, 720, 22)
	hd3 := makeTestDiningJPEG(t, 1280, 960, 33)
	lowRes := makeTestDiningJPEG(t, 320, 240, 44)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/so360":
			// 360 returns 1 watermarked host (must be skipped), 1 low-res (skipped), 1 clean HD
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"list": []map[string]any{
					{"img": "https://img.vcg.com/watermarked.jpg", "link": "https://www.vcg.com/1", "width": "1200", "height": "900"},
					{"img": srv.URL + "/img/low.jpg", "link": "https://clean.example/low", "width": "1200", "height": "900"},
					{"img": srv.URL + "/img/hd1.jpg", "link": "https://clean.example/1", "width": "1024", "height": "768"},
				},
			})
		case "/baidu":
			// Baidu fallback tops up with 2 more clean HD photos
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"middleURL":   srv.URL + "/img/hd2.jpg",
						"fromURLHost": "clean-blog.example.cn",
						"width":       960,
						"height":      720,
						"replaceUrl":  []map[string]any{{"ObjURL": srv.URL + "/img/hd2.jpg", "FromURL": "https://clean-blog.example.cn/p1"}},
					},
					{
						"middleURL":   srv.URL + "/img/hd3.jpg",
						"fromURLHost": "food.example.cn",
						"width":       1280,
						"height":      960,
					},
					{
						"middleURL":   srv.URL + "/img/hd1.jpg",
						"fromURLHost": "www.dianping.com", // watermarked UGC host must be blocked
						"width":       1024,
						"height":      768,
					},
				},
			})
		case "/img/hd1.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(hd1)
		case "/img/hd2.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(hd2)
		case "/img/hd3.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(hd3)
		case "/img/low.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(lowRes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	orig360 := dining360Endpoint
	origBaidu := diningBaiduEndpoint
	origBuckets := diningBaiduBuckets
	dining360Endpoint = srv.URL + "/so360"
	diningBaiduEndpoint = srv.URL + "/baidu"
	diningBaiduBuckets = [][2]int{{1080, 810}}
	defer func() {
		dining360Endpoint = orig360
		diningBaiduEndpoint = origBaidu
		diningBaiduBuckets = origBuckets
	}()

	appDir := t.TempDir()
	res, err := CollectDiningPhotosWithOptions(context.Background(), appDir, "朋友聚餐 实拍", 10, 0, true, nil, nil)
	if err != nil {
		t.Fatalf("CollectDiningPhotosWithOptions failed: %v", err)
	}
	if res.Added != 3 {
		t.Fatalf("expected 3 clean HD dining photos added, got %d (skippedWM=%d lowRes=%d)", res.Added, res.SkippedWatermark, res.SkippedLowRes)
	}
	if res.SkippedWatermark < 2 {
		t.Fatalf("expected >= 2 watermarked hosts blocked, got %d", res.SkippedWatermark)
	}
	if res.SkippedLowRes < 1 {
		t.Fatalf("expected >= 1 low-res image filtered, got %d", res.SkippedLowRes)
	}

	// Verify sequential no-repeat picking and exhaustion protection
	var used []string
	cur := 0
	picked1, next1, _, err := PickNextUnusedDiningPhotos(appDir, cur, 2, used)
	if err != nil || len(picked1) != 2 {
		t.Fatalf("expected 2 photos on first pick, got %d err=%v", len(picked1), err)
	}
	for _, it := range picked1 {
		used = append(used, it.Hash)
	}
	cur = next1

	picked2, next2, _, err := PickNextUnusedDiningPhotos(appDir, cur, 2, used)
	if err != nil || len(picked2) != 1 {
		t.Fatalf("expected 1 remaining photo on second pick, got %d err=%v", len(picked2), err)
	}
	used = append(used, picked2[0].Hash)
	cur = next2

	// Exhausted -> MUST return ErrDiningPhotosExhausted and NEVER repeat
	if _, _, summary, err := PickNextUnusedDiningPhotos(appDir, cur, 1, used); err != ErrDiningPhotosExhausted || !summary.Exhausted {
		t.Fatalf("expected ErrDiningPhotosExhausted when all sent, got err=%v exhausted=%v", err, summary.Exhausted)
	}

	// Explicit gallery selection STILL allows resolving a specific photo safely
	explicit, _, err := ResolveDiningPhotosByNames(appDir, []string{picked1[0].Name}, used)
	if err != nil || len(explicit) != 1 || explicit[0].Name != picked1[0].Name {
		t.Fatalf("expected explicit ResolveDiningPhotosByNames to succeed, got %v err=%v", explicit, err)
	}

	// Path traversal protection on DeleteDiningPhotoFile
	if err := DeleteDiningPhotoFile(appDir, "../config.json"); err == nil {
		t.Fatalf("expected path traversal delete to fail")
	}
	if err := DeleteDiningPhotoFile(appDir, picked1[0].Name); err != nil {
		t.Fatalf("expected valid delete to succeed: %v", err)
	}

	// Recursive manual folder import (no bottom cropping!)
	srcDir := t.TempDir()
	subDir := filepath.Join(srcDir, "sub")
	_ = os.MkdirAll(subDir, 0755)
	manualRaw := makeTestDiningJPEG(t, 800, 600, 77)
	_ = os.WriteFile(filepath.Join(subDir, "feast.jpg"), manualRaw, 0644)
	_ = os.WriteFile(filepath.Join(subDir, "note.txt"), []byte("ignore me"), 0644)
	impRes, err := ImportDiningPhotosFromDir(appDir, srcDir, used)
	if err != nil {
		t.Fatalf("ImportDiningPhotosFromDir failed: %v", err)
	}
	if impRes.Added != 1 || impRes.TotalFiles != 1 {
		t.Fatalf("expected 1 manual image imported, got added=%d total=%d", impRes.Added, impRes.TotalFiles)
	}
	foundUncropped := false
	for _, it := range impRes.Pool.Items {
		if it.Width == 800 && it.Height == 600 {
			foundUncropped = true
		}
	}
	if !foundUncropped {
		t.Fatalf("expected manually imported 800x600 photo to keep exact 800x600 uncropped dimensions")
	}
}

func TestSendChatImagesEndToEndWithMockTioIM(t *testing.T) {
	browserPath, err := FindBrowserWithAppDir(t.TempDir(), "")
	if err != nil {
		t.Skipf("skipping headless Chrome E2E test (no browser installed): %v", err)
	}

	var (
		mu              sync.Mutex
		uploadedNames   []string
		uploadedSizes   []int
		dispatchedMsgs  []map[string]any
		modalInputFired bool
	)

	mockHTML := `<!DOCTYPE html>
<html>
<head><meta charset="utf-8"><title>Mock TioIM</title></head>
<body>
  <div id="app">
    <div class="navbar">Navbar</div>
    <div id="tioim-chat-list">
      <div class="chat-col active"><span class="chat-name">聚餐测试群</span></div>
    </div>

    <!-- Decoy modal with secondary input.chat-send-img (like TioIM batch forward dialog) -->
    <div class="modelbody batch-forward" style="display:none;">
      <input class="chat-send-img" type="file" multiple id="modalImgInput" />
    </div>

    <!-- Main chat editor & toolbar -->
    <div class="chat-main">
      <div class="chat-tools">
        <i class="iconfont iconIMweb_picture" title="发送图片">
          <input class="chat-send-img" name="images" type="file" accept="image/*" multiple id="mainImgInput" />
        </i>
      </div>
      <div id="chat-editor" contenteditable="true" style="width:300px;height:60px;border:1px solid #ccc;"></div>
      <div class="chat-send-bot">
        <button type="button" class="primarybtn" id="sendBtn">发送</button>
      </div>
    </div>
  </div>
  <script>
    const storeState = {
      Ws: { chatOn: { bizid: '888999', groupno: '888999', name: '聚餐测试群', chatmode: 2 } },
      Call: { fileLoading: false, imgUploadResult: [] }
    };
    const appEl = document.getElementById('app');
    appEl.__vue__ = {
      $store: {
        state: storeState,
        commit(name, val) {
          if (name === 'setImgUploadResult') storeState.Call.imgUploadResult = val || [];
        }
      }
    };

    document.getElementById('modalImgInput').addEventListener('change', () => {
      fetch('/modal-triggered', { method: 'POST' });
    });

    document.getElementById('mainImgInput').addEventListener('change', async (e) => {
      const files = Array.from(e.target.files || []);
      if (!files.length) return;
      storeState.Call.fileLoading = true;
      try {
        for (const f of files) {
          const fd = new FormData();
          fd.append('images', f, f.name);
          const resp = await fetch('/chat/img/upload', { method: 'POST', body: fd });
          const data = await resp.json();
          if (data.ok) {
            storeState.Call.imgUploadResult.push({ url: data.url, name: data.name });
          }
        }
      } finally {
        storeState.Call.fileLoading = false;
      }
    });

    document.getElementById('sendBtn').addEventListener('click', async () => {
      const ed = document.getElementById('chat-editor');
      const text = (ed.innerText || '').trim();
      const imgs = storeState.Call.imgUploadResult.slice();
      await fetch('/chat/send', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ text, imgs })
      });
      storeState.Call.imgUploadResult = [];
      ed.innerHTML = '';
    });
  </script>
</body>
</html>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/home":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(mockHTML))
		case "/modal-triggered":
			mu.Lock()
			modalInputFired = true
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case "/chat/img/upload":
			if err := r.ParseMultipartForm(16 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f, hdr, err := r.FormFile("images")
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(f)
			_ = f.Close()
			mu.Lock()
			uploadedNames = append(uploadedNames, hdr.Filename)
			uploadedSizes = append(uploadedSizes, buf.Len())
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "name": hdr.Filename, "url": "/cdn/" + hdr.Filename})
		case "/chat/send":
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			dispatchedMsgs = append(dispatchedMsgs, payload)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	appDir := t.TempDir()
	// Populate 1 HD photo into dining_photos
	raw := makeTestDiningJPEG(t, 1024, 768, 99)
	info, status, err := SaveDiningPhotoWithStatus(appDir, raw, nil, true, 0)
	if err != nil || status != DiningSavedNew {
		t.Fatalf("failed to seed dining photo: status=%v err=%v", status, err)
	}

	bot := NewBot(appDir, false)
	var persistedHashes []string
	var persistedCur int
	bot.SetDiningPersistCallback(func(cur int, hashes []string) {
		persistedCur = cur
		persistedHashes = append([]string(nil), hashes...)
	})

	cfg := DefaultConfig()
	cfg.BrowserPath = browserPath
	cfg.URL = srv.URL + "/home"
	cfg.GroupID = "888999"

	browserCtx, _, err := bot.ensureBrowser(cfg, true)
	if err != nil {
		t.Fatalf("failed to launch headless Chrome for E2E test: %v", err)
	}
	defer bot.CloseBrowser()

	navCtx, navCancel := context.WithTimeout(browserCtx, 15*time.Second)
	err = chromedp.Do(navCtx, chromedp.Navigate(cfg.URL))
	navCancel()
	if err != nil {
		t.Fatalf("navigate mock TioIM failed: %v", err)
	}
	if !bot.waitChatEditor(context.Background(), browserCtx, 8*time.Second) {
		t.Fatalf("mock chat editor never became visible")
	}

	// Send with blank targetGroupID -> inherits cfg.GroupID ("888999"), optional caption attached
	sendCtx, sendCancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer sendCancel()
	res, err := bot.SendDiningPhotosToGroup(sendCtx, cfg, "", nil, 1, "今晚聚餐真丰盛")
	if err != nil {
		t.Fatalf("SendDiningPhotosToGroup failed: %v", err)
	}
	if res.TargetGroupID != "888999" || res.ActiveChat != "聚餐测试群" || res.SentCount != 1 {
		t.Fatalf("unexpected send result: %+v", res)
	}
	if !res.Pool.Exhausted || res.Pool.Unused != 0 {
		t.Fatalf("expected pool to be marked exhausted after sending only photo, got %+v", res.Pool)
	}
	if len(persistedHashes) != 1 || persistedHashes[0] != info.Hash {
		t.Fatalf("expected persisted hash %q, got %v (cur=%d)", info.Hash, persistedHashes, persistedCur)
	}

	mu.Lock()
	defer mu.Unlock()
	if modalInputFired {
		t.Fatalf("secondary modal input.chat-send-img was mistakenly triggered instead of main chat input")
	}
	if len(uploadedNames) != 1 || uploadedNames[0] != info.Name || uploadedSizes[0] < 1000 {
		t.Fatalf("unexpected uploaded files: names=%v sizes=%v", uploadedNames, uploadedSizes)
	}
	if len(dispatchedMsgs) != 1 {
		t.Fatalf("expected 1 dispatched chat send, got %d", len(dispatchedMsgs))
	}
	if fmt.Sprint(dispatchedMsgs[0]["text"]) != "今晚聚餐真丰盛" {
		t.Fatalf("expected caption '今晚聚餐真丰盛', got %v", dispatchedMsgs[0]["text"])
	}
	imgsAny, _ := dispatchedMsgs[0]["imgs"].([]any)
	if len(imgsAny) != 1 {
		t.Fatalf("expected 1 uploaded image attached to send payload, got %v", dispatchedMsgs[0]["imgs"])
	}

	// Second auto-pick call must stop with ErrDiningPhotosExhausted (zero repeat)
	if _, err := bot.SendDiningPhotosToGroup(sendCtx, cfg, "", nil, 1, ""); err == nil || !strings.Contains(err.Error(), "已全部发送完毕") {
		t.Fatalf("expected exhausted error on second auto-pick send, got %v", err)
	}
}
