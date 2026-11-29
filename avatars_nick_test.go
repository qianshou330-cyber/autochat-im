package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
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

func makeTestJPG(w, h int, c color.RGBA) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90})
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

func TestAvatarProbabilityConfigDefaultsAndZero(t *testing.T) {
	if got := DefaultConfig().AutoAvatarProb; got != 30 {
		t.Fatalf("default AutoAvatarProb = %d, want 30", got)
	}

	tmp := t.TempDir()
	legacyPath := filepath.Join(tmp, "legacy.json")
	if err := os.WriteFile(legacyPath, []byte(`{"url":"https://web.jasyqm.com/home","auto_change_avatar":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	legacyCfg, err := LoadConfig(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if legacyCfg.AutoAvatarProb != 30 {
		t.Fatalf("legacy config without auto_avatar_prob should default to 30, got %d", legacyCfg.AutoAvatarProb)
	}

	zeroPath := filepath.Join(tmp, "zero.json")
	if err := os.WriteFile(zeroPath, []byte(`{"auto_avatar_prob":0}`), 0600); err != nil {
		t.Fatal(err)
	}
	zeroCfg, err := LoadConfig(zeroPath)
	if err != nil {
		t.Fatal(err)
	}
	if zeroCfg.AutoAvatarProb != 0 {
		t.Fatalf("explicit auto_avatar_prob=0 should remain 0, got %d", zeroCfg.AutoAvatarProb)
	}

	// Verify probability roll distribution
	bot := NewBot(tmp, true)
	if hit, _ := bot.shouldChangeAvatar(0); hit {
		t.Fatalf("prob 0 must never hit")
	}
	if hit, _ := bot.shouldChangeAvatar(100); !hit {
		t.Fatalf("prob 100 must always hit")
	}
	hits := 0
	for r := 0; r < 100; r++ {
		val := r
		bot.randPercent = func() int { return val }
		if hit, _ := bot.shouldChangeAvatar(30); hit {
			hits++
		}
	}
	if hits != 30 {
		t.Fatalf("expected exactly 30/100 hits for 30%% probability, got %d", hits)
	}
}

func TestNaturalOrderAndNoRepeatUsedAvatars(t *testing.T) {
	dir := t.TempDir()
	if err := EnsureAvatarsDir(dir); err != nil {
		t.Fatalf("EnsureAvatarsDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(AvatarsDir(dir), avatarFolderReadmeName)); err != nil {
		t.Fatalf("expected guide txt inside avatars folder: %v", err)
	}

	// Drop custom numbered images directly into avatars/ folder (1.jpg, 2.jpg, 10.jpg)
	files := map[string][]byte{
		"10.jpg": makeTestJPG(240, 240, color.RGBA{R: 30, G: 60, B: 220, A: 255}),
		"1.jpg":  makeTestJPG(240, 240, color.RGBA{R: 220, G: 40, B: 40, A: 255}),
		"2.jpg":  makeTestJPG(240, 240, color.RGBA{R: 40, G: 200, B: 60, A: 255}),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(AvatarsDir(dir), name), data, 0644); err != nil {
			t.Fatal(err)
		}
	}

	// Sequential natural order must be 1.jpg -> 2.jpg -> 10.jpg (ignoring readme txt)
	used := []string{}
	cur := 0
	wantOrder := []string{"1.jpg", "2.jpg", "10.jpg"}
	for i, wantName := range wantOrder {
		av, nextCur, summary, err := PickNextUnusedAvatar(dir, cur, used)
		if err != nil {
			t.Fatalf("step %d PickNextUnusedAvatar error: %v", i, err)
		}
		if av.Name != wantName {
			t.Fatalf("step %d picked %q, want %q (all=%+v)", i, av.Name, wantName, summary.Items)
		}
		used = append(used, av.Hash)
		cur = nextCur
	}

	// All 3 used -> next pick MUST return ErrAvatarsExhausted and NEVER repeat 1.jpg!
	_, _, summary, err := PickNextUnusedAvatar(dir, cur, used)
	if !errors.Is(err, ErrAvatarsExhausted) {
		t.Fatalf("expected ErrAvatarsExhausted once all avatars are used, got: %v", err)
	}
	if !summary.Exhausted || summary.Unused != 0 || summary.UsedCount != 3 || summary.Total != 3 {
		t.Fatalf("unexpected exhausted summary: %+v", summary)
	}

	// User manually drops two brand-new custom files (0_new.png & 11.jpg); software skips all used files automatically!
	if err := os.WriteFile(filepath.Join(AvatarsDir(dir), "11.jpg"), makeTestJPG(240, 240, color.RGBA{R: 250, G: 180, B: 20, A: 255}), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(AvatarsDir(dir), "0_new.png"), makeTestPNG(240, 240, color.RGBA{R: 150, G: 40, B: 200, A: 255}), 0644); err != nil {
		t.Fatal(err)
	}

	avA, nextCurA, _, err := PickNextUnusedAvatar(dir, cur, used)
	if err != nil || avA.Used {
		t.Fatalf("expected newly added unused avatar, got av=%+v err=%v", avA, err)
	}
	used = append(used, avA.Hash)
	avB, _, _, err := PickNextUnusedAvatar(dir, nextCurA, used)
	if err != nil || avB.Used || avB.Name == avA.Name {
		t.Fatalf("expected second newly added unused avatar, got avA=%q avB=%q err=%v", avA.Name, avB.Name, err)
	}
	if (avA.Name != "0_new.png" && avA.Name != "11.jpg") || (avB.Name != "0_new.png" && avB.Name != "11.jpg") {
		t.Fatalf("should only pick newly added avatars, got %q and %q", avA.Name, avB.Name)
	}

	// Prune used files leaves only the 1 still-unused file (avB)
	removed, err := ClearUsedAvatarFiles(dir, used)
	if err != nil || removed != 4 {
		t.Fatalf("ClearUsedAvatarFiles removed=%d err=%v, want 4", removed, err)
	}
	afterPrune, _ := ListAvatarsWithUsed(dir, used)
	if afterPrune.Total != 1 || afterPrune.Unused != 1 || afterPrune.Items[0].Name != avB.Name {
		t.Fatalf("unexpected pool after prune: %+v", afterPrune)
	}
}

func TestManualCollectSkipsPreviouslyUsedHashes(t *testing.T) {
	imgOld := makeTestPNG(240, 240, color.RGBA{R: 11, G: 22, B: 33, A: 255})
	imgNew := makeTestPNG(240, 240, color.RGBA{R: 210, G: 120, B: 45, A: 255})
	normOld, err := normalizeAvatarJPEG(imgOld)
	if err != nil {
		t.Fatal(err)
	}
	oldHash := hashBytesShort(normOld)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			// Inject mock bing.net/th?id= URLs rewritten to local server? No, bingThumbRe matches bing.net,
			// so test SaveNormalizedAvatarWithUsed directly below AND test skip-used cleanly!
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	usedSet := makeUsedSet([]string{oldHash})

	// Previously used image MUST be skipped by SaveNormalizedAvatarWithUsed
	if _, created, err := SaveNormalizedAvatarWithUsed(dir, imgOld, usedSet); err != nil || created {
		t.Fatalf("expected previously used avatar to be skipped: created=%v err=%v", created, err)
	}
	// Brand-new image MUST be saved
	avNew, created, err := SaveNormalizedAvatarWithUsed(dir, imgNew, usedSet)
	if err != nil || !created {
		t.Fatalf("expected new avatar to be saved: created=%v err=%v", created, err)
	}
	pool, _ := ListAvatarsWithUsed(dir, []string{oldHash})
	if pool.Total != 1 || pool.Unused != 1 || pool.Items[0].Name != avNew.Name {
		t.Fatalf("unexpected pool after filtered save: %+v", pool)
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

	// Verify sequential selection without used filtering picks two distinct avatars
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
	// Pre-seed ONE local avatar to verify both successful upload AND non-repeating exhaustion
	_, _, err := SaveNormalizedAvatar(appDir, makeTestPNG(320, 320, color.RGBA{R: 20, G: 180, B: 120, A: 255}))
	if err != nil {
		t.Fatalf("seed avatar: %v", err)
	}

	bot := NewBot(appDir, true)
	defer bot.CloseBrowser()

	var savedAvatarCur, savedNickCur, savedNewbieCur int
	var savedUsedHashes []string
	bot.SetStatePersistCallback(func(ac, nc, nnc int, used []string) {
		savedAvatarCur = ac
		savedNickCur = nc
		savedNewbieCur = nnc
		savedUsedHashes = append([]string(nil), used...)
	})

	cfg := DefaultConfig()
	cfg.URL = srv.URL
	cfg.AutoChangeAvatar = true
	cfg.AutoAvatarProb = 100
	cfg.AutoChangeNick = true
	cfg.NickPoolText = "林深\n阿鱼"
	cfg.AutoReplaceNewbie = true
	cfg.NewbieNickPoolText = "小杜\n小明"
	cfg.AutoRandomAmount = true
	cfg.MessageText = "👤 推荐人：鱼\n👤 新伙伴：杜\n充值金额：20000\n人民币：3300\n人民币：200"
	cfg.SendMode = "loop"
	cfg.IntervalMin = 0.05
	cfg.IntervalMax = 0.05
	cfg.MaxCount = 3
	cfg.Normalize()
	cfg.IntervalMin = 0.05
	cfg.IntervalMax = 0.05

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

	// 1) Auto-change avatar -> uploads the single seeded avatar and marks it used
	if err := bot.autoApplyAvatarBeforeChat(context.Background(), browserCtx, cfg); err != nil {
		t.Fatalf("autoApplyAvatarBeforeChat: %v", err)
	}
	mu.Lock()
	gotBytes, gotTok, cnt1 := uploadedBytes, uploadedToken, avatarRefCount
	mu.Unlock()
	if gotBytes < 500 || gotTok != "test-token-xyz" || cnt1 != 1 {
		t.Fatalf("avatar upload mismatch: bytes=%d token=%q cnt=%d", gotBytes, gotTok, cnt1)
	}
	if len(savedUsedHashes) == 0 {
		t.Fatalf("expected used avatar hash to be persisted")
	}

	// 1b) Calling autoApplyAvatarBeforeChat a second time MUST NOT reuse the already-used avatar or auto-scrape!
	if err := bot.autoApplyAvatarBeforeChat(context.Background(), browserCtx, cfg); err == nil || !strings.Contains(err.Error(), "已全部使用完毕") {
		t.Fatalf("expected exhaustion warning on 2nd call without repeating, got: %v", err)
	}
	mu.Lock()
	cnt2 := avatarRefCount
	mu.Unlock()
	if cnt2 != 1 {
		t.Fatalf("must NOT upload an already-used avatar a second time, got upload count %d", cnt2)
	}

	// 2) Auto-change nickname from referrer pool (1st of 2 -> 林深)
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
		t.Fatalf("expected cursors avatar=0 nick=1, got avatar=%d nick=%d", savedAvatarCur, savedNickCur)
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

	// 5) Run sendMessagesLoop for 3 messages with 2-item referrer & 2-item newbie pools -> proves BOTH cycle back to #1!
	sentCount, err := bot.sendMessagesLoop(context.Background(), browserCtx, cfg, "acc1", collected)
	if err != nil || sentCount != 3 {
		t.Fatalf("sendMessagesLoop: sent=%d err=%v", sentCount, err)
	}

	type sentItem struct {
		Chat string `json:"chat"`
		Text string `json:"text"`
	}
	ctx2, cancel2 := context.WithTimeout(browserCtx, 3*time.Second)
	sent, err := chromedp.Run(ctx2, chromedp.Evaluate[[]sentItem](`window.__sentMessages`))
	cancel2()
	if err != nil || len(sent) != 3 {
		t.Fatalf("unexpected sent messages: %+v (err=%v)", sent, err)
	}
	wantPairs := [][2]string{
		{"推荐人：林深", "新伙伴：小杜"},
		{"推荐人：阿鱼", "新伙伴：小明"},
		{"推荐人：林深", "新伙伴：小杜"}, // Both pools wrapped back to #1!
	}
	validAmountBlocks := []string{
		"充值金额：20000\n人民币：3300\n人民币：200",
		"充值金额：16000\n人民币：2500\n人民币：160",
		"充值金额：12000\n人民币：2000\n人民币：120",
	}
	for i, wp := range wantPairs {
		if sent[i].Chat != "新加目标群" || !strings.Contains(sent[i].Text, wp[0]) || !strings.Contains(sent[i].Text, wp[1]) {
			t.Fatalf("msg #%d = %+v, want %q and %q", i+1, sent[i], wp[0], wp[1])
		}
		matchedTier := false
		for _, vb := range validAmountBlocks {
			if strings.Contains(sent[i].Text, vb) {
				matchedTier = true
				break
			}
		}
		if !matchedTier {
			t.Fatalf("msg #%d amount block did not match any valid linked tier: %q", i+1, sent[i].Text)
		}
	}
	if savedNickCur != 1 || savedNewbieCur != 1 {
		t.Fatalf("expected cursors after 3 rounds of 2-item pools to be (1, 1), got nick=%d newbie=%d", savedNickCur, savedNewbieCur)
	}
}

func TestPickCyclingNickFullLoop(t *testing.T) {
	pool := []string{"林深", "阿鱼", "清风"}
	cur := 0
	wantOrder := []string{"林深", "阿鱼", "清风", "林深", "阿鱼", "清风"}
	wantWrap := []bool{false, false, true, false, false, true}
	for i, want := range wantOrder {
		got, usedIdx, nextCur, wrapped := PickCyclingNick(pool, cur)
		if got != want || usedIdx != i%len(pool) || wrapped != wantWrap[i] {
			t.Fatalf("step %d: got=(%q, idx=%d, next=%d, wrap=%v), want=(%q, idx=%d, wrap=%v)",
				i, got, usedIdx, nextCur, wrapped, want, i%len(pool), wantWrap[i])
		}
		cur = nextCur
	}
}

func TestRenderMessageTemplateWithNewbie(t *testing.T) {
	// 1) Exact user template: replaces BOTH referrer AND newbie
	in := "👤 推荐人：鱼\n👤 新伙伴：杜"
	if !HasNewbieField(in) {
		t.Fatalf("HasNewbieField should detect 新伙伴：杜")
	}
	got := RenderMessageTemplateWithNewbie(in, "acc1", "林深", "小杜", "12:00:00", 1, true, true)
	want := "👤 推荐人：林深\n👤 新伙伴：小杜"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// 2) Various newbie labels + 被推荐人 must NOT be clobbered by referrerLineRe
	cases := []struct {
		raw, want string
	}{
		{"推荐人：鱼\n新人：杜", "推荐人：林深\n新人：小杜"},
		{"推荐人昵称：鱼\n新人昵称：杜", "推荐人昵称：林深\n新人昵称：小杜"},
		{"推荐人：鱼\n被推荐人：杜", "推荐人：林深\n被推荐人：小杜"},
		{"推荐人：鱼\n新成员：杜", "推荐人：林深\n新成员：小杜"},
		{"欢迎 {新人}（推荐人：{推荐人}）", "欢迎 小杜（推荐人：林深）"},
		{"欢迎 {新伙伴} / {newbie}", "欢迎 小杜 / 小杜"},
	}
	for _, tc := range cases {
		if !HasNewbieField(tc.raw) {
			t.Fatalf("HasNewbieField(%q) = false, want true", tc.raw)
		}
		res := RenderMessageTemplateWithNewbie(tc.raw, "acc1", "林深", "小杜", "12:00:00", 1, true, true)
		if res != tc.want {
			t.Fatalf("Render(%q) = %q, want %q", tc.raw, res, tc.want)
		}
	}

	// 3) Line without newbie field must NOT trigger HasNewbieField
	if HasNewbieField("👤 推荐人：鱼") {
		t.Fatalf("line with only referrer must not match HasNewbieField")
	}

	// 4) Empty newbieNick preserves original newbie name untouched
	preserved := RenderMessageTemplateWithNewbie(in, "acc1", "林深", "", "12:00:00", 1, true, true)
	if preserved != "👤 推荐人：林深\n👤 新伙伴：杜" {
		t.Fatalf("expected original newbie name preserved when pool empty, got %q", preserved)
	}
}

func TestBatchLoopAccountsCyclesUntilManualStop(t *testing.T) {
	if !DefaultConfig().LoopAccounts {
		t.Fatalf("DefaultConfig().LoopAccounts must default to true")
	}

	// Legacy config.json without loop_accounts must default to true
	tmp := t.TempDir()
	legacyPath := filepath.Join(tmp, "legacy.json")
	if err := os.WriteFile(legacyPath, []byte(`{"url":"https://web.jasyqm.com/home"}`), 0600); err != nil {
		t.Fatal(err)
	}
	legacyCfg, err := LoadConfig(legacyPath)
	if err != nil || !legacyCfg.LoopAccounts {
		t.Fatalf("legacy config should default LoopAccounts=true, got %v err=%v", legacyCfg.LoopAccounts, err)
	}

	accounts := []AccountCred{
		{Account: "accA", Password: "p1"},
		{Account: "accB", Password: "p2"},
	}

	// Case 1: LoopAccounts = true -> automatically cycles Round 1 -> Round 2 -> Round 3 until manual Stop!
	t.Run("ContinuousLoopUntilManualStop", func(t *testing.T) {
		bot := NewBot(t.TempDir(), true)
		var mu sync.Mutex
		var visited []string
		runCtx, runCancel := context.WithCancel(context.Background())

		bot.accountRunner = func(ctx, _ context.Context, _ Config, acc AccountCred, idx, total int) (int, error) {
			mu.Lock()
			visited = append(visited, acc.Account)
			cnt := len(visited)
			mu.Unlock()
			// Simulate last account failing on round 1 to ensure SkipOnError + LoopAccounts STILL loops into round 2!
			if cnt == 2 {
				return 0, errors.New("模拟第1轮最后账号临时失败")
			}
			// Stop manually right after round 3 starts (5th execution = accA in round 3)
			if cnt >= 5 {
				runCancel()
				return 1, nil
			}
			return 1, nil
		}

		cfg := DefaultConfig()
		cfg.LoopAccounts = true
		cfg.SkipOnError = true
		cfg.AccountSwitchDelayMin = 0.01
		cfg.AccountSwitchDelayMax = 0.01
		bot.runBatchLoop(runCtx, cfg, accounts)

		st, _ := bot.Snapshot()
		if st.State != "idle" || st.StateText != "已停止" {
			t.Fatalf("expected manual stop state idle/已停止, got %+v", st)
		}
		if st.Round != 3 {
			t.Fatalf("expected loop to reach round 3 before manual stop, got round=%d", st.Round)
		}
		wantSeq := []string{"accA", "accB", "accA", "accB", "accA"}
		mu.Lock()
		gotSeq := append([]string(nil), visited...)
		mu.Unlock()
		if strings.Join(gotSeq, ",") != strings.Join(wantSeq, ",") {
			t.Fatalf("account sequence = %v, want %v", gotSeq, wantSeq)
		}
	})

	// Case 2: LoopAccounts = false -> stops cleanly after single round with State = "done"
	t.Run("OneShotWhenLoopDisabled", func(t *testing.T) {
		bot := NewBot(t.TempDir(), true)
		var visited []string
		bot.accountRunner = func(ctx, _ context.Context, _ Config, acc AccountCred, idx, total int) (int, error) {
			visited = append(visited, acc.Account)
			return 1, nil
		}
		cfg := DefaultConfig()
		cfg.LoopAccounts = false
		cfg.AccountSwitchDelayMin = 0.01
		cfg.AccountSwitchDelayMax = 0.01
		bot.runBatchLoop(context.Background(), cfg, accounts)

		st, _ := bot.Snapshot()
		if st.State != "done" || len(visited) != 2 {
			t.Fatalf("expected one-shot done after 2 accounts, got state=%q visited=%v", st.State, visited)
		}
	})
}

func TestImportAvatarsFromDirRecursiveAndDedup(t *testing.T) {
	appDir := t.TempDir()
	srcDir := t.TempDir()

	// Create nested folder structure with valid images, duplicate, already-used, invalid/tiny, and non-image files
	sub1 := filepath.Join(srcDir, "女生头像")
	sub2 := filepath.Join(srcDir, "男生头像", "高清")
	if err := os.MkdirAll(sub1, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub2, 0755); err != nil {
		t.Fatal(err)
	}

	imgA := makeTestPNG(120, 120, color.RGBA{R: 220, G: 60, B: 60, A: 255})
	imgB := makeTestJPG(160, 120, color.RGBA{R: 50, G: 180, B: 90, A: 255})
	imgUsed := makeTestPNG(120, 120, color.RGBA{R: 40, G: 90, B: 230, A: 255})
	imgTiny := makeTestPNG(20, 20, color.RGBA{R: 200, G: 200, B: 50, A: 255})

	// Compute normalized hash of imgUsed so we can mark it as already used
	usedNorm, err := normalizeAvatarJPEG(imgUsed)
	if err != nil {
		t.Fatal(err)
	}
	usedHash := hashBytesShort(usedNorm)

	files := map[string][]byte{
		filepath.Join(srcDir, "1.png"):         imgA,
		filepath.Join(sub1, "2.jpg"):           imgB,
		filepath.Join(sub1, "dup_of_1.png"):    imgA,
		filepath.Join(sub2, "used_avatar.png"): imgUsed,
		filepath.Join(sub2, "tiny.png"):        imgTiny,
		filepath.Join(sub2, "corrupt.jpg"):     []byte("not a valid image"),
		filepath.Join(srcDir, "说明.txt"):       []byte("non-image file should be ignored"),
	}
	for p, data := range files {
		if err := os.WriteFile(p, data, 0644); err != nil {
			t.Fatal(err)
		}
	}

	// First import from whole folder
	res, err := ImportAvatarsFromDir(appDir, srcDir, []string{usedHash})
	if err != nil {
		t.Fatalf("ImportAvatarsFromDir failed: %v", err)
	}
	if res.TotalFiles != 6 {
		t.Fatalf("TotalFiles = %d, want 6 (ignoring .txt)", res.TotalFiles)
	}
	if res.Added != 2 || res.SkippedDup != 1 || res.SkippedUsed != 1 || res.SkippedInvalid != 2 {
		t.Fatalf("unexpected import result: %+v", res)
	}
	if res.Pool.Total != 2 || res.Pool.Unused != 2 {
		t.Fatalf("unexpected pool after import: total=%d unused=%d", res.Pool.Total, res.Pool.Unused)
	}

	// Re-importing the same folder must deduplicate everything cleanly
	res2, err := ImportAvatarsFromDir(appDir, srcDir, []string{usedHash})
	if err != nil {
		t.Fatalf("second ImportAvatarsFromDir failed: %v", err)
	}
	if res2.Added != 0 || res2.SkippedDup != 3 || res2.SkippedUsed != 1 || res2.SkippedInvalid != 2 {
		t.Fatalf("unexpected second import result: %+v", res2)
	}

	// Importing the app's own avatars dir into itself must safely no-op
	resSelf, err := ImportAvatarsFromDir(appDir, AvatarsDir(appDir), []string{usedHash})
	if err != nil {
		t.Fatalf("self-folder ImportAvatarsFromDir failed: %v", err)
	}
	if resSelf.Added != 0 || resSelf.Pool.Total != 2 {
		t.Fatalf("unexpected self-folder result: %+v", resSelf)
	}
}

