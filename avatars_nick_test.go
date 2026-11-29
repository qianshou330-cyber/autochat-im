package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

func makeTestPNG(w, h int, c color.RGBA) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func TestParseNickPool(t *testing.T) {
	raw := `
# comment
林深
阿鱼, 清风、南枝
星河; 明月|云朵
`
	got := ParseNickPool(raw)
	want := []string{"林深", "阿鱼", "清风", "南枝", "星河", "明月", "云朵"}
	if len(got) != len(want) {
		t.Fatalf("got %d nicks %v, want %d %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("idx %d: got %q, want %q", i, got[i], want[i])
		}
	}
}

func TestExtractAvatarKeyword(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", "头像"},
		{"  动漫头像  ", "动漫头像"},
		{"https://www.google.com/search?q=%E5%A4%B4%E5%83%8F&udm=2&sclient=gws-wiz-img#ip=1", "头像"},
		{"https://cn.bing.com/images/search?q=%E5%A5%B3%E7%94%9F%E5%A4%B4%E5%83%8F", "女生头像"},
		{"https://example.com/no-query", "头像"},
	}
	for _, tc := range cases {
		if got := ExtractAvatarKeyword(tc.in); got != tc.want {
			t.Fatalf("ExtractAvatarKeyword(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSaveNormalizeAndRotateAvatars(t *testing.T) {
	dir := t.TempDir()

	p1 := makeTestPNG(420, 220, color.RGBA{R: 220, G: 60, B: 80, A: 255})
	p2 := makeTestPNG(200, 360, color.RGBA{R: 40, G: 130, B: 230, A: 255})

	av1, created1, err := SaveNormalizedAvatar(dir, p1)
	if err != nil || !created1 {
		t.Fatalf("save p1 failed: created=%v err=%v", created1, err)
	}
	// Duplicate must not create a second file
	_, createdDup, err := SaveNormalizedAvatar(dir, p1)
	if err != nil || createdDup {
		t.Fatalf("expected duplicate to be skipped: created=%v err=%v", createdDup, err)
	}
	av2, created2, err := SaveNormalizedAvatar(dir, p2)
	if err != nil || !created2 {
		t.Fatalf("save p2 failed: created=%v err=%v", created2, err)
	}

	// Verify normalized output is a 300x300 JPEG
	raw1, err := LoadAvatarUploadBytes(dir, av1.Name)
	if err != nil {
		t.Fatalf("LoadAvatarUploadBytes: %v", err)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(raw1))
	if err != nil {
		t.Fatalf("decode normalized jpeg: %v", err)
	}
	if decoded.Bounds().Dx() != 300 || decoded.Bounds().Dy() != 300 {
		t.Fatalf("expected 300x300 normalized avatar, got %dx%d", decoded.Bounds().Dx(), decoded.Bounds().Dy())
	}

	// Verify rotation picks two distinct avatars in sequence
	pick0, next0, err := PickNextAvatar(dir, 0)
	if err != nil {
		t.Fatalf("PickNextAvatar(0): %v", err)
	}
	pick1, next1, err := PickNextAvatar(dir, next0)
	if err != nil {
		t.Fatalf("PickNextAvatar(1): %v", err)
	}
	if pick0.Name == pick1.Name || next1 != 0 {
		t.Fatalf("unexpected rotation: pick0=%s pick1=%s next1=%d (av1=%s av2=%s)", pick0.Name, pick1.Name, next1, av1.Name, av2.Name)
	}

	if err := ClearAvatars(dir); err != nil {
		t.Fatalf("ClearAvatars: %v", err)
	}
	remaining, _ := ListAvatars(dir)
	if len(remaining) != 0 {
		t.Fatalf("expected 0 avatars after clear, got %d", len(remaining))
	}
}

func TestFullPreChatAvatarNickJoinSendFlow(t *testing.T) {
	if _, err := FindBrowser(""); err != nil {
		t.Skipf("no Chrome/Edge installed in test environment: %v", err)
	}

	var (
		mu             sync.Mutex
		currNick       = "初始旧昵称"
		uploadedBytes  int
		uploadedToken  string
		renamedTo      string
		renameToken    string
		renameFormSex  string
		avatarRefCount int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mytio/user/curr.tio_x":
			mu.Lock()
			nick := currNick
			avCnt := avatarRefCount
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"data": map[string]any{
					"id":          10086,
					"nick":        nick,
					"sign":        "签名",
					"sex":         1,
					"fdvalidtype": 1,
					"searchflag":  1,
					"avatar":      "/img/av" + string(rune('0'+avCnt)) + ".jpg",
				},
			})
		case "/mytio/user/updateAvatar.tio_x":
			if err := r.ParseMultipartForm(10 << 20); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f, _, err := r.FormFile("uploadFile")
			if err != nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "msg": "missing uploadFile"})
				return
			}
			raw, _ := io.ReadAll(f)
			_ = f.Close()
			if len(raw) < 100 || raw[0] != 0xff || raw[1] != 0xd8 {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "msg": "invalid jpeg"})
				return
			}
			mu.Lock()
			uploadedBytes = len(raw)
			uploadedToken = r.Header.Get("token")
			avatarRefCount++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/mytio/user/updatUser.tio_x":
			_ = r.ParseForm()
			mu.Lock()
			renamedTo = r.FormValue("nick")
			renameFormSex = r.FormValue("sex")
			renameToken = r.Header.Get("token")
			if renamedTo != "" {
				currNick = renamedTo
			}
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			// Inject #app.__vue__.$store and tio_token onto the faithful TioIM mock
			page := strings.Replace(mockTioIMHTML, "<body>", `<body>
<div id="app"></div>
<script>
  localStorage.setItem('tio_token', JSON.stringify('test-token-xyz'));
  const store = {
    state: { User: { currUser: { id: 10086, nick: '初始旧昵称', sign: '签名', sex: 1, fdvalidtype: 1, searchflag: 1, avatar: '/old.jpg' } } },
    commit(mut, val) {
      if (mut === 'setCurrUser') this.state.User.currUser = val;
    },
    async dispatch(act) {
      if (act === 'getCurrUser') {
        const r = await fetch('/mytio/user/curr.tio_x?appid=1');
        const d = await r.json();
        if (d && d.ok && d.data) this.state.User.currUser = d.data;
      }
    }
  };
  document.getElementById('app').__vue__ = { $store: store };
</script>`, 1)
			_, _ = w.Write([]byte(page))
		}
	}))
	defer srv.Close()

	appDir := t.TempDir()
	// Pre-seed two local avatars
	_, _, err := SaveNormalizedAvatar(appDir, makeTestPNG(320, 320, color.RGBA{R: 20, G: 180, B: 120, A: 255}))
	if err != nil {
		t.Fatalf("seed avatar: %v", err)
	}

	bot := NewBot(appDir, true)
	defer bot.CloseBrowser()

	var savedAvatarCur, savedNickCur int
	bot.SetCursorsCallback(func(ac, nc int) {
		savedAvatarCur = ac
		savedNickCur = nc
	})

	cfg := DefaultConfig()
	cfg.URL = srv.URL
	cfg.AutoChangeAvatar = true
	cfg.AutoChangeNick = true
	cfg.NickPoolText = "林深\n阿鱼"
	browserCtx, _, err := bot.ensureBrowser(cfg, true)
	if err != nil {
		t.Fatalf("ensureBrowser: %v", err)
	}

	ctx, cancel := context.WithTimeout(browserCtx, 10*time.Second)
	if err := chromedp.Do(ctx, chromedp.Navigate(srv.URL)); err != nil {
		cancel()
		t.Fatalf("navigate: %v", err)
	}
	cancel()

	// 1) Auto-change avatar
	if err := bot.autoApplyAvatarBeforeChat(context.Background(), browserCtx, cfg); err != nil {
		t.Fatalf("autoApplyAvatarBeforeChat: %v", err)
	}
	mu.Lock()
	gotBytes, gotTok := uploadedBytes, uploadedToken
	mu.Unlock()
	if gotBytes < 500 || gotTok != "test-token-xyz" {
		t.Fatalf("avatar upload mismatch: bytes=%d token=%q", gotBytes, gotTok)
	}

	// 2) Auto-change nickname from pool
	newNick, err := bot.autoApplyNickBeforeChat(context.Background(), browserCtx, ParseNickPool(cfg.NickPoolText))
	if err != nil || newNick != "林深" {
		t.Fatalf("autoApplyNickBeforeChat: nick=%q err=%v", newNick, err)
	}
	mu.Lock()
	gotRename, gotSex, gotRTok := renamedTo, renameFormSex, renameToken
	mu.Unlock()
	if gotRename != "林深" || gotSex != "1" || gotRTok != "test-token-xyz" {
		t.Fatalf("rename mismatch: nick=%q sex=%q token=%q", gotRename, gotSex, gotRTok)
	}
	if savedNickCur != 1 || savedAvatarCur != 0 {
		t.Fatalf("expected cursors avatar=0(wrapped 1->0) nick=1, got avatar=%d nick=%d", savedAvatarCur, savedNickCur)
	}

	// 3) Collect updated nickname -> should read "林深"!
	collected := bot.fetchCurrentUserNick(context.Background(), browserCtx)
	if collected != "林深" {
		t.Fatalf("fetchCurrentUserNick = %q, want 林深", collected)
	}

	// 4) Auto-join group 222222 (no 查看 -> 加群 -> 确定申请 -> enter 新加目标群)
	active, err := bot.openGroupByID(context.Background(), browserCtx, "222222")
	if err != nil || active != "新加目标群" {
		t.Fatalf("openGroupByID: active=%q err=%v", active, err)
	}

	// 5) Send rendered message with newly set referrer nickname
	rendered := RenderMessageTemplate("👤 推荐人：鱼\n👤 新伙伴：杜", "acc1", collected, "12:00:00", 1, true)
	if err := bot.sendSingleMessage(context.Background(), browserCtx, rendered); err != nil {
		t.Fatalf("sendSingleMessage: %v", err)
	}

	type sentItem struct {
		Chat string `json:"chat"`
		Text string `json:"text"`
	}
	ctx2, cancel2 := context.WithTimeout(browserCtx, 3*time.Second)
	sent, err := chromedp.Run(ctx2, chromedp.Evaluate[[]sentItem](`window.__sentMessages`))
	cancel2()
	if err != nil || len(sent) != 1 || sent[0].Chat != "新加目标群" || !strings.Contains(sent[0].Text, "推荐人：林深") {
		t.Fatalf("unexpected sent messages: %+v (err=%v)", sent, err)
	}
}
