package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

func TestKeywordParsingAndMatch(t *testing.T) {
	kws := ParseKeywordList("关键词甲, 关键词乙\nVIP客户；老朋友")
	if len(kws) != 4 {
		t.Fatalf("expected 4 keywords, got %d: %v", len(kws), kws)
	}
	if m, ok := MatchAnyKeyword("非常长的一段客户完整备注信息-关键词乙-测试编号9988", kws); !ok || m != "关键词乙" {
		t.Fatalf("expected match 关键词乙, got ok=%v m=%q", ok, m)
	}
	if _, ok := MatchAnyKeyword("普通路人甲", kws); ok {
		t.Fatalf("unexpected keyword match on unrelated contact")
	}
	if m, ok := MatchAnyKeyword("hello vip客户 test", kws); !ok || m != "VIP客户" {
		t.Fatalf("expected case-insensitive match VIP客户, got ok=%v m=%q", ok, m)
	}
}

func TestMemoryStoreGoogleDocsURLAndHTMLRejection(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. Google Docs URL normalization (defaults to Markdown to preserve headings/tables, preserves explicit format)
	norm := NormalizeGoogleDocsSyncURL("https://docs.google.com/document/d/1abcDEF_123456/edit?usp=sharing")
	want := "https://docs.google.com/document/d/1abcDEF_123456/export?format=md"
	if norm != want {
		t.Fatalf("NormalizeGoogleDocsSyncURL = %q, want %q", norm, want)
	}
	explicitTxt := "https://docs.google.com/document/d/1abcDEF_123456/export?format=txt"
	if got := NormalizeGoogleDocsSyncURL(explicitTxt); got != explicitTxt {
		t.Fatalf("expected explicit format=txt URL to stay unchanged, got %q", got)
	}

	// 2. HTML sign-in page MUST be rejected without overwriting existing archive
	if _, _, err := SaveMemoryArchive(tmpDir, "# 有效记忆档案 V3\n核心沟通规范：温柔、短句、真诚。", "local_edit", ""); err != nil {
		t.Fatalf("SaveMemoryArchive failed: %v", err)
	}
	// Verify private file mode 0600 on Linux/Unix
	if st, err := os.Stat(MemoryArchivePath(tmpDir)); err == nil {
		if st.Mode().Perm()&0077 != 0 {
			t.Fatalf("expected private file perms 0600, got %o", st.Mode().Perm())
		}
	}

	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<!DOCTYPE html><html><head><title>Sign in - Google Accounts</title></head><body>Login required</body></html>"))
	}))
	defer htmlSrv.Close()

	if _, _, err := SyncMemoryFromURL(context.Background(), tmpDir, htmlSrv.URL); err == nil {
		t.Fatalf("expected SyncMemoryFromURL to reject HTML sign-in page")
	}
	// Existing valid content must remain intact
	content, meta := LoadMemoryArchive(tmpDir)
	if !strings.Contains(content, "有效记忆档案 V3") || !meta.HasContent {
		t.Fatalf("existing memory archive was unexpectedly modified: %q", content)
	}

	// 3. Valid Apps Script JSON sync succeeds
	jsonSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":   true,
			"text": "# 同步后的新版档案 V3.1\n新增高频异议应答话术：先共情再引导。",
		})
	}))
	defer jsonSrv.Close()

	meta2, changed, err := SyncMemoryFromURL(context.Background(), tmpDir, jsonSrv.URL)
	if err != nil {
		t.Fatalf("SyncMemoryFromURL JSON failed: %v", err)
	}
	if !changed || !meta2.HasContent || meta2.CharCount == 0 {
		t.Fatalf("expected changed=true & non-empty meta, got changed=%v meta=%+v", changed, meta2)
	}

	// 4. Rolling 5-note per-contact memory + Markdown export
	for i := 1; i <= 7; i++ {
		AppendContactNote(tmpDir, "chat_1001", "示例客户-甲", ContactNoteEntry{
			CustomerMsg:   "第几次提问",
			IntentSummary: "咨询规则",
			ReplySummary:  "已安抚说明",
			MatchedTarget: "普通客户档案",
		})
	}
	notes := GetContactNotes(tmpDir, "chat_1001")
	if len(notes) != maxNotesPerContact {
		t.Fatalf("expected rolling cap %d notes, got %d", maxNotesPerContact, len(notes))
	}
	md, count := ExportAllContactNotesMarkdown(tmpDir)
	if count != maxNotesPerContact || !strings.Contains(md, "示例客户-甲") {
		t.Fatalf("unexpected contact notes markdown export: count=%d md=%q", count, md)
	}
}

func TestAIClientCascadeAndFailoverAndParse(t *testing.T) {
	// 1. ParseAIReplyOutput formats
	parsedJSON := ParseAIReplyOutput("```json\n{\"should_reply\":true,\"matched_profile\":\"测试档\",\"intent_summary\":\"问进度\",\"segments\":[\"收到啦\",\"我马上帮你核对一下\"],\"reason\":\"先回应再核实\"}\n```", true)
	if !parsedJSON.ShouldReply || len(parsedJSON.Segments) != 2 || parsedJSON.MatchedProfile != "测试档" {
		t.Fatalf("unexpected JSON parse result: %+v", parsedJSON)
	}
	parsedPlain := ParseAIReplyOutput("嗯嗯看到了\n等我两分钟给你发明细", true)
	if !parsedPlain.ShouldReply || len(parsedPlain.Segments) != 2 {
		t.Fatalf("unexpected plain parse result: %+v", parsedPlain)
	}

	// 2. Gemini same-key 503 cascade (gemini-flash-lite-latest -> 503, gemini-3.5-flash-lite -> 200)
	var geminiHits atomic.Int32
	geminiMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := geminiHits.Add(1)
		if strings.Contains(r.URL.Path, "gemini-flash-lite-latest") {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"message":"overloaded"}}`))
			return
		}
		if n < 2 {
			t.Errorf("expected cascade on 2nd request")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"should_reply\":true,\"matched_profile\":\"级联档\",\"intent_summary\":\"问候\",\"segments\":[\"你好呀\",\"刚看到消息\"],\"reason\":\"自然问候\"}"}]}}]}`))
	}))
	defer geminiMock.Close()

	cfgCascade := DefaultConfig()
	cfgCascade.AIReplyPrimaryProto = "gemini"
	cfgCascade.AIReplyPrimaryURL = geminiMock.URL
	cfgCascade.AIReplyPrimaryModel = "gemini-flash-lite-latest"
	cfgCascade.AIReplyPrimaryKey = "dummy-gemini-key"
	cfgCascade.AIReplyFallbackEnabled = false

	res, err := GenerateAIReply(context.Background(), cfgCascade, AIReplyRequest{
		ContactName:    "测试客户",
		MatchedKeyword: "关键词A",
		Messages:       []ChatMessageContext{{Role: "customer", Sender: "测试客户", Text: "在吗"}},
		MemoryArchive:  "测试档案内容",
		SplitSegments:  true,
	})
	if err != nil {
		t.Fatalf("Gemini cascade failed: %v", err)
	}
	if res.UsedChannel != "primary" || res.UsedModel != "gemini-3.5-flash-lite" || len(res.Segments) != 2 {
		t.Fatalf("unexpected Gemini cascade result: %+v", res)
	}

	// 3. Primary 429 -> Cross-channel Fallback OpenAI 200
	primary429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded"}}`))
	}))
	defer primary429.Close()

	fallbackOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"should_reply\":true,\"matched_profile\":\"备胎档\",\"intent_summary\":\"查状态\",\"segments\":[\"稍等一下哦\",\"我这边帮你看看\"],\"reason\":\"备胎成功\"}"}}]}`))
	}))
	defer fallbackOK.Close()

	cfgFailover := DefaultConfig()
	cfgFailover.AIReplyPrimaryProto = "openai"
	cfgFailover.AIReplyPrimaryURL = primary429.URL
	cfgFailover.AIReplyPrimaryModel = "primary-model"
	cfgFailover.AIReplyPrimaryKey = "dummy-primary-key"
	cfgFailover.AIReplyFallbackEnabled = true
	cfgFailover.AIReplyFallbackProto = "openai"
	cfgFailover.AIReplyFallbackURL = fallbackOK.URL
	cfgFailover.AIReplyFallbackModel = "fallback-glm"
	cfgFailover.AIReplyFallbackKey = "dummy-fallback-key"

	res2, err := GenerateAIReply(context.Background(), cfgFailover, AIReplyRequest{
		ContactName:    "测试客户2",
		MatchedKeyword: "关键词B",
		Messages:       []ChatMessageContext{{Role: "customer", Sender: "测试客户2", Text: "好了没"}},
		MemoryArchive:  "测试档案内容",
		SplitSegments:  true,
	})
	if err != nil {
		t.Fatalf("Primary->Fallback failover failed: %v", err)
	}
	if res2.UsedChannel != "fallback" || res2.UsedModel != "fallback-glm" || len(res2.Segments) != 2 {
		t.Fatalf("unexpected failover result: %+v", res2)
	}
}

func TestAutoReplyAndBatchBotMutualExclusion(t *testing.T) {
	tmpDir := t.TempDir()
	bot := NewBot(tmpDir, false)
	defer bot.CloseBrowser()

	// Simulate AI watcher running -> batch bot Start must be blocked
	bot.AutoReply.mu.Lock()
	bot.AutoReply.running = true
	bot.AutoReply.mu.Unlock()

	cfg := DefaultConfig()
	cfg.AccountsText = "u1 p1"
	cfg.GroupID = "12345"
	if err := bot.Start(cfg); err == nil || !strings.Contains(err.Error(), "AI 客服") {
		t.Fatalf("expected mutual exclusion error when starting batch bot while AI watcher is running, got: %v", err)
	}

	bot.AutoReply.mu.Lock()
	bot.AutoReply.running = false
	bot.AutoReply.mu.Unlock()

	// Simulate batch bot running -> AI watcher Start must be blocked
	bot.mu.Lock()
	bot.status.State = "running"
	bot.mu.Unlock()

	aiCfg := DefaultConfig()
	aiCfg.AIReplyKeywords = "测试词"
	aiCfg.AIReplyPrimaryKey = "dummy-key"
	if err := bot.AutoReply.Start(aiCfg); err == nil || !strings.Contains(err.Error(), "批量切号") {
		t.Fatalf("expected mutual exclusion error when starting AI watcher while batch bot is running, got: %v", err)
	}
}

func TestSyncZipStripsAIKeysAndIncludesMemoryArchive(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()

	if _, _, err := SaveMemoryArchive(srcDir, "# 私有测试记忆档案\n仅用于单元测试。", "local_edit", ""); err != nil {
		t.Fatalf("SaveMemoryArchive failed: %v", err)
	}
	AppendContactNote(srcDir, "c_1", "测试联系人", ContactNoteEntry{
		CustomerMsg:   "你好",
		IntentSummary: "打招呼",
		ReplySummary:  "已回应",
	})

	srcCfg := DefaultConfig()
	srcCfg.AIReplyAccount = "cs_demo_acct"
	srcCfg.AIReplyPassword = "SECRET_CS_PASSWORD_NEVER_EXPORT"
	srcCfg.AIReplyKeywords = "自定义词1, 自定义词2"
	srcCfg.AIReplyPrimaryKey = "SECRET_PRIMARY_KEY_NEVER_EXPORT"
	srcCfg.AIReplyFallbackKey = "SECRET_FALLBACK_KEY_NEVER_EXPORT"
	srcCfg.SyncToken = "SECRET_SYNC_TOKEN"

	var buf bytes.Buffer
	if err := ExportSyncZip(&buf, srcDir, srcCfg); err != nil {
		t.Fatalf("ExportSyncZip failed: %v", err)
	}
	rawZip := buf.Bytes()
	if bytes.Contains(rawZip, []byte("SECRET_PRIMARY_KEY_NEVER_EXPORT")) ||
		bytes.Contains(rawZip, []byte("SECRET_FALLBACK_KEY_NEVER_EXPORT")) ||
		bytes.Contains(rawZip, []byte("SECRET_CS_PASSWORD_NEVER_EXPORT")) ||
		bytes.Contains(rawZip, []byte("SECRET_SYNC_TOKEN")) {
		t.Fatalf("ExportSyncZip leaked secret keys or password into zip archive!")
	}

	// Import into dstDir which already has its own local primary key & CS password -> must be preserved!
	dstCur := DefaultConfig()
	dstCur.AIReplyPrimaryKey = "LOCAL_EXISTING_KEY"
	dstCur.AIReplyPassword = "LOCAL_EXISTING_CS_PASS"
	restoredCfg, _, err := ImportSyncData(dstDir, rawZip, dstCur)
	if err != nil {
		t.Fatalf("ImportSyncData failed: %v", err)
	}
	if restoredCfg.AIReplyPrimaryKey != "LOCAL_EXISTING_KEY" {
		t.Fatalf("expected local AI key to be preserved, got %q", restoredCfg.AIReplyPrimaryKey)
	}
	if restoredCfg.AIReplyPassword != "LOCAL_EXISTING_CS_PASS" {
		t.Fatalf("expected local AI CS password to be preserved, got %q", restoredCfg.AIReplyPassword)
	}
	if restoredCfg.AIReplyAccount != "cs_demo_acct" {
		t.Fatalf("expected AI account restored, got %q", restoredCfg.AIReplyAccount)
	}
	if restoredCfg.AIReplyKeywords != "自定义词1, 自定义词2" {
		t.Fatalf("expected AI keywords restored, got %q", restoredCfg.AIReplyKeywords)
	}
	memText, memMeta := LoadMemoryArchive(dstDir)
	if !memMeta.HasContent || !strings.Contains(memText, "私有测试记忆档案") {
		t.Fatalf("expected memory_archive.md restored from zip, got meta=%+v text=%q", memMeta, memText)
	}
	notes := GetContactNotes(dstDir, "c_1")
	if len(notes) != 1 {
		t.Fatalf("expected contact notes restored from zip, got %d", len(notes))
	}
}

func TestAutoReplyScannerMockTioIMEndToEnd(t *testing.T) {
	if env := InspectBrowserEnv(t.TempDir(), ""); !env.Ready {
		t.Skip("no Chromium browser installed in test environment")
	}

	// Mock Tio-IM Vue SPA page with 25 chats (penetrating beyond 20-row virtual list),
	// including private text match, group chat same keyword (must ignore),
	// ct=8 mixed image+text (must flag needs_human), and sensitive keyword (must break auto mode).
	const mockIMHTML = `<!DOCTYPE html>
<html>
<head><meta charset="utf-8"><title>Mock Tio-IM</title></head>
<body>
<div id="app">
  <div class="navbar"></div>
  <div id="tioim-chat-list"></div>
  <div class="chat-header"><span id="activeTitle"></span></div>
  <ul id="msgcontainer"></ul>
  <div id="chat-editor" contenteditable="true" style="width:300px;height:60px;border:1px solid #ccc;"></div>
  <div class="chat-send-bot"><button class="primarybtn" id="sendBtn" type="button">发送</button></div>
</div>
<script>
window.__sentLog = [];
const messagesByChat = {
  "chat_22": [
    { mid: "m22_1", type: 2, ct: 1, uid: "u22", nick: "关键词A-保红点客户", c: "请问今天安排在几点呀", t: "10:01" }
  ],
  "chat_23": [
    { mid: "m23_1", type: 1, uid: "me_999", ct: 1, nick: "我", c: "昨天发你的资料收到了吗", t: "09:50" },
    { mid: "m23_2", type: 2, uid: "u23", ct: 1, nick: "第23行长备注-关键词A-测试用户", c: "收到了，我想问下今天怎么操作", t: "10:02" }
  ],
  "chat_24": [
    { mid: "m24_1", type: 2, uid: "u24", ct: 8, nick: "关键词A-图文客户", c: "{\"fileList\":[{\"url\":\"pic.jpg\"}]}", html: "你看下这张截图对不对", t: "10:03" }
  ],
  "chat_25": [
    { mid: "m25_1", type: 2, uid: "u25", ct: 1, nick: "关键词B-高风险测试", c: "再不解决我就要报警退款了", t: "10:04" }
  ],
  "group_1": [
    { mid: "g1_1", type: 2, uid: "ug1", ct: 1, nick: "群成员", c: "群里发消息", t: "10:05" }
  ]
};

const chatList = [];
for (let i = 1; i <= 21; i++) {
  chatList.push({ id: "filler_" + i, name: "普通联系人" + i, chatmode: 1, notreadcount: 0, msgfreeflag: 2, lastmsgid: "mf_" + i, lastmsguid: "uf_" + i, msgresume: "hi" });
}
chatList.push({ id: "group_1", name: "关键词A-内部交流群", chatmode: 2, notreadcount: 5, msgfreeflag: 2, lastmsgid: "g1_1", lastmsguid: "ug1", msgresume: "群里发消息" });
chatList.push({ id: "chat_22", name: "关键词A-保红点客户", chatmode: 1, notreadcount: 1, msgfreeflag: 2, lastmsgid: "m22_1", lastmsguid: "u22", msgresume: "请问今天安排在几点呀" });
chatList.push({ id: "chat_23", name: "第23行长备注-关键词A-测试用户", chatmode: 1, notreadcount: 2, msgfreeflag: 2, lastmsgid: "m23_2", lastmsguid: "u23", msgresume: "收到了，我想问下今天怎么操作" });
chatList.push({ id: "chat_24", name: "关键词A-图文客户", chatmode: 1, notreadcount: 1, msgfreeflag: 2, lastmsgid: "m24_1", lastmsguid: "u24", msgresume: "[图片]" });
chatList.push({ id: "chat_25", name: "关键词B-高风险测试", chatmode: 1, notreadcount: 1, msgfreeflag: 2, lastmsgid: "m25_1", lastmsguid: "u25", msgresume: "再不解决我就要报警退款了" });

const store = {
  state: {
    User: { currUid: "me_999" },
    Ws: {
      chatList: chatList,
      chatOn: "",
      MessageList: []
    }
  }
};

function renderMsgs() {
  const ul = document.getElementById("msgcontainer");
  ul.innerHTML = "";
  for (const m of store.state.Ws.MessageList) {
    const li = document.createElement("li");
    li.className = "msg-col " + (m.type === 1 ? "msg-right-col" : "msg-left-col");
    li.textContent = m.c || "";
    ul.appendChild(li);
  }
}

const chatListComp = {
  chatList: chatList,
  chatColClick: function(item) {
    store.state.Ws.chatOn = item.id;
    item.notreadcount = 0;
    store.state.Ws.MessageList = (messagesByChat[item.id] || []).slice();
    document.getElementById("activeTitle").textContent = item.name;
    renderMsgs();
  }
};

document.getElementById("app").__vue__ = {
  $store: store,
  $children: [chatListComp]
};

document.getElementById("sendBtn").addEventListener("click", () => {
  const ed = document.getElementById("chat-editor");
  const txt = (ed.innerText || "").trim();
  if (!txt) return;
  window.__sentLog.push({ chat_id: store.state.Ws.chatOn, text: txt });
  ed.innerText = "";
});
</script>
</body>
</html>`

	imSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(mockIMHTML))
	}))
	defer imSrv.Close()

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"should_reply\":true,\"matched_profile\":\"测试客户档\",\"intent_summary\":\"询问操作流程\",\"segments\":[\"嗯嗯收到啦\",\"我这边先帮你核对一下流程哈\"],\"reason\":\"按档案温和安抚并分2句回复\"}"}}]}`))
	}))
	defer llmSrv.Close()

	tmpDir := t.TempDir()
	if _, _, err := SaveMemoryArchive(tmpDir, "# 单元测试话术档案\n温和沟通、短句分段回复。", "local_edit", ""); err != nil {
		t.Fatalf("SaveMemoryArchive failed: %v", err)
	}

	bot := NewBot(tmpDir, false)
	defer bot.CloseBrowser()

	cfg := DefaultConfig()
	cfg.URL = imSrv.URL
	cfg.AIReplyMode = "draft"
	cfg.AIReplyKeywords = "关键词A, 关键词B"
	cfg.AIReplyPrivateOnly = true
	cfg.AIReplyAlertOnMedia = true
	cfg.AIReplyAutoOpenInDraft = false // First verify preserve-red-dot mode!
	cfg.AIReplySplitSegments = true
	cfg.AIReplyPrimaryProto = "openai"
	cfg.AIReplyPrimaryURL = llmSrv.URL
	cfg.AIReplyPrimaryModel = "mock-llm"
	cfg.AIReplyPrimaryKey = "mock-key"

	browserCtx, _, err := bot.ensureBrowser(cfg, false)
	if err != nil {
		t.Fatalf("ensureBrowser failed: %v", err)
	}
	navCtx, cancel := context.WithTimeout(browserCtx, 10*time.Second)
	defer cancel()
	if _, err := chromedp.Run(navCtx, chromedp.Navigate(imSrv.URL)); err != nil {
		t.Fatalf("navigate mock IM failed: %v", err)
	}
	if _, err := chromedp.Run(navCtx, chromedp.WaitReady("#tioim-chat-list")); err != nil {
		t.Fatalf("wait mock IM chat list failed: %v", err)
	}

	// Step A: Preserve-red-dot mode (AIReplyAutoOpenInDraft = false)
	snap, err := bot.AutoReply.ScanNow(context.Background(), cfg)
	if err != nil {
		t.Fatalf("ScanNow preserve-red-dot failed: %v", err)
	}
	if snap.Status.TotalChatsSeen != 26 {
		t.Fatalf("expected Vuex scan to penetrate all 26 chats, got %d", snap.Status.TotalChatsSeen)
	}
	// Group chat MUST NOT appear; 4 private unread chats (chat_22, chat_23, chat_24, chat_25) MUST appear as unread_pending
	for _, d := range snap.Drafts {
		if d.ChatID == "group_1" {
			t.Fatalf("group chat should have been ignored when AIReplyPrivateOnly=true")
		}
	}
	findDraft := func(list []ReplyDraftItem, chatID string) *ReplyDraftItem {
		for i := range list {
			if list[i].ChatID == chatID {
				return &list[i]
			}
		}
		return nil
	}
	d22 := findDraft(snap.Drafts, "chat_22")
	if d22 == nil || d22.Status != "unread_pending" {
		t.Fatalf("expected chat_22 as unread_pending in preserve-red-dot mode, got %+v", d22)
	}
	// Verify chat_22 red dot was NOT cleared yet in Mock Vuex!
	unread22, _ := chromedp.Run(browserCtx, chromedp.Evaluate[int](`document.querySelector('#app').__vue__.$store.state.Ws.chatList.find(c=>c.id==='chat_22').notreadcount`))
	if unread22 != 1 {
		t.Fatalf("expected chat_22 red dot preserved (=1), got %d", unread22)
	}

	// Manually fetch draft for chat_22 -> now opens chat and generates AI draft
	fetched22, err := bot.AutoReply.FetchUnreadDraft(context.Background(), cfg, d22.ID)
	if err != nil {
		t.Fatalf("FetchUnreadDraft chat_22 failed: %v", err)
	}
	if fetched22.Status != "needs_review" || len(fetched22.Segments) != 2 {
		t.Fatalf("expected chat_22 draft needs_review with 2 segments, got %+v", fetched22)
	}

	// Step B: ConfirmSendDraft on chat_22 -> sends 2 segments, persists note, marks sent
	sent22, err := bot.AutoReply.ConfirmSendDraft(context.Background(), cfg, fetched22.ID, "")
	if err != nil {
		t.Fatalf("ConfirmSendDraft chat_22 failed: %v", err)
	}
	if sent22.Status != "sent" {
		t.Fatalf("expected chat_22 status=sent, got %q", sent22.Status)
	}
	sentLog, _ := chromedp.Run(browserCtx, chromedp.Evaluate[[]map[string]string](`window.__sentLog`))
	if len(sentLog) != 2 || sentLog[0]["chat_id"] != "chat_22" {
		t.Fatalf("expected 2 segments sent to chat_22, got %+v", sentLog)
	}
	if notes := GetContactNotes(tmpDir, "chat_22"); len(notes) != 1 {
		t.Fatalf("expected 1 persisted contact note for chat_22, got %d", len(notes))
	}

	// Step C: Switch to Full-Auto mode with auto-open to test ct=8 media guard + sensitive circuit breaker!
	// Clear remaining unread_pending drafts for chat_23, chat_24 & chat_25 so scan re-evaluates them cleanly in auto mode
	for _, cid := range []string{"chat_23", "chat_24", "chat_25"} {
		if dd := findDraft(bot.AutoReply.Snapshot().Drafts, cid); dd != nil {
			_ = bot.AutoReply.DismissDraft(dd.ID)
		}
	}
	bot.AutoReply.ClearCompletedDrafts()
	// Reset seen map so chat_23, chat_24 & chat_25 get evaluated under auto mode
	bot.AutoReply.mu.Lock()
	bot.AutoReply.seen = make(map[string]int64)
	bot.AutoReply.mu.Unlock()

	cfgAuto := cfg
	cfgAuto.AIReplyMode = "auto"
	cfgAuto.AIReplyAutoOpenInDraft = true
	cfgAuto.AIReplyExitChatAfterReply = false
	snapAuto, err := bot.AutoReply.ScanNow(context.Background(), cfgAuto)
	if err != nil {
		t.Fatalf("ScanNow auto mode failed: %v", err)
	}

	// chat_24 (ct=8 mixed image+text) MUST be needs_human and NEVER auto-sent!
	d24 := findDraft(snapAuto.Drafts, "chat_24")
	if d24 == nil || d24.Status != "needs_human" || !d24.MediaAlert {
		t.Fatalf("expected chat_24 (ct=8 mixed) to be needs_human with MediaAlert, got %+v", d24)
	}

	// chat_25 (contains sensitive word "报警"/"退款") MUST trigger circuit breaker -> needs_review, RiskAlert=true, NEVER auto-sent!
	d25 := findDraft(snapAuto.Drafts, "chat_25")
	if d25 == nil || d25.Status != "needs_review" || !d25.RiskAlert || d25.RiskKeyword == "" {
		t.Fatalf("expected chat_25 sensitive circuit breaker needs_review+RiskAlert, got %+v", d25)
	}

	// Verify chat_23 (normal private text) WAS auto-sent, while chat_24 & chat_25 have 0 sent messages!
	sentLogAfter, _ := chromedp.Run(browserCtx, chromedp.Evaluate[[]map[string]string](`window.__sentLog`))
	sentByChat := map[string]int{}
	for _, entry := range sentLogAfter {
		sentByChat[entry["chat_id"]]++
	}
	if sentByChat["chat_23"] != 2 {
		t.Fatalf("expected chat_23 auto-sent 2 segments, got %d (%+v)", sentByChat["chat_23"], sentLogAfter)
	}
	if sentByChat["chat_24"] != 0 {
		t.Fatalf("SECURITY VIOLATION: ct=8 media chat_24 was auto-sent %d times!", sentByChat["chat_24"])
	}
	if sentByChat["chat_25"] != 0 {
		t.Fatalf("SECURITY VIOLATION: sensitive keyword chat_25 was auto-sent %d times!", sentByChat["chat_25"])
	}
	if _, err := os.Stat(filepath.Join(tmpDir, autoReplyDraftsFileName)); err != nil {
		t.Fatalf("expected persisted %s on disk: %v", autoReplyDraftsFileName, err)
	}
}

func TestNeedsHumanZeroReplyEscalationAndPromptStyle(t *testing.T) {
	// 1. Verify universal 1-on-1 warm/concise/high-empathy & zero-blind-reply prompt guardrails
	sysPrompt, _ := buildReplyPrompts(AIReplyRequest{
		ContactName:    "测试客户",
		MatchedKeyword: "关键词A",
		Messages:       []ChatMessageContext{{Role: "customer", Sender: "测试客户", Text: "今天干活累死了"}},
		MemoryArchive:  "# 基础档案\n温和接地气回复。",
		SplitSegments:  true,
	})
	for _, mustContain := range []string{"接地气", "温和", "共情", "绝不长篇大论", "纯共情", "needs_human"} {
		if !strings.Contains(sysPrompt, mustContain) {
			t.Fatalf("expected system prompt to enforce %q", mustContain)
		}
	}

	// 2. Verify ParseAIReplyOutput enforces zero-reply + empty segments on needs_human=true / should_reply=false
	esc := ParseAIReplyOutput(`{"should_reply":false,"needs_human":true,"matched_profile":"测试档","intent_summary":"查具体提现进度并申请加仓","segments":["不应输出任何内容"],"reason":"涉及具体查账与加仓特批，需人工核实手写"}`, true)
	if esc.ShouldReply || !esc.NeedsHuman || len(esc.Segments) != 0 {
		t.Fatalf("expected zero-reply NeedsHuman escalation with empty segments, got: %+v", esc)
	}

	// 3. Verify cleanReplySegments enforces max 3 segments
	segs := cleanReplySegments([]string{"句一", "句二", "句三", "句四", "句五"}, true)
	if len(segs) != 3 {
		t.Fatalf("expected max 3 segments, got %d: %v", len(segs), segs)
	}
}

func TestManualReplyLearningApprovalAndCloudUpload(t *testing.T) {
	tmpDir := t.TempDir()
	bot := NewBot(tmpDir, false)
	defer bot.CloseBrowser()

	// Seed base V3 memory archive
	if _, _, err := SaveMemoryArchive(tmpDir, "# 主记忆档案\n## 1. 基础规范\n温和、接地气、短句。", "local_edit", ""); err != nil {
		t.Fatalf("SaveMemoryArchive failed: %v", err)
	}

	// Mock LLM server returning structured learning digest JSON
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"heading\":\"人工回复学习归档（2026-12-01 20:00）\",\"summary\":\"沉淀了 2 条温暖极简安抚话术\",\"markdown\":\"- **客户进展**：客户反馈工作忙，已用暖心短句安抚\\n- **实战话术**：先去吃口热饭歇会儿，忙完再说\"}"}}]}`))
	}))
	defer llmSrv.Close()

	// Mock bidirectional Google Apps Script Web App (handles GET read + POST append)
	var cloudPostCount atomic.Int32
	var lastCloudToken, lastCloudMarkdown string
	appsScriptSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"ok":true,"text":"# 主记忆档案（云端只读拉取版）\n## 1. 基础规范\n温和、接地气、短句。"}`))
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		lastCloudToken, _ = req["token"].(string)
		lastCloudMarkdown, _ = req["markdown"].(string)
		if lastCloudToken != "secret_tok_99" {
			_, _ = w.Write([]byte(`{"ok":false,"error":"Forbidden"}`))
			return
		}
		cloudPostCount.Add(1)
		_, _ = w.Write([]byte(`{"ok":true,"chars":999}`))
	}))
	defer appsScriptSrv.Close()

	cfg := DefaultConfig()
	cfg.AIReplyLearnEnabled = true
	cfg.AIReplyLearnAutoPublish = false // Explicitly test manual-approval gate when auto-publish is disabled
	cfg.AIReplyLearnIntervalMin = 60
	cfg.AIReplyPrimaryProto = "openai"
	cfg.AIReplyPrimaryURL = llmSrv.URL
	cfg.AIReplyPrimaryModel = "mock-llm"
	cfg.AIReplyPrimaryKey = "mock-key"
	cfg.AIReplyMemoryUploadURL = appsScriptSrv.URL + "?token=secret_tok_99"

	ls := bot.AutoReply.Learning

	// 1. Capture manual replies across channels + verify deduplication
	ok1 := ls.RecordManualSample(ManualReplySample{
		ChatID:         "c_101",
		ContactName:    "客户甲",
		Source:         "draft_edited",
		CustomerText:   "刚干完活累死了",
		AIOriginalText: "辛苦了，记得每天下午1点跟单哦",
		HumanReplyText: "快去吃口热饭歇会儿，忙完再说",
	})
	okDup := ls.RecordManualSample(ManualReplySample{
		ChatID:         "c_101",
		ContactName:    "客户甲",
		Source:         "draft_edited",
		CustomerText:   "刚干完活累死了",
		AIOriginalText: "辛苦了，记得每天下午1点跟单哦",
		HumanReplyText: "快去吃口热饭歇会儿，忙完再说",
	})
	ok2 := ls.RecordManualSample(ManualReplySample{
		ChatID:         "c_102",
		ContactName:    "客户乙",
		Source:         "manual_left_im",
		CustomerText:   "上午提现到了没",
		HumanReplyText: "刚帮你看了已经在处理中，到了跟你说哈",
		LastSelfMid:    "mid_self_88",
	})
	if !ok1 || okDup || !ok2 {
		t.Fatalf("unexpected dedup record results: ok1=%v okDup=%v ok2=%v", ok1, okDup, ok2)
	}
	if snap := ls.Snapshot(); snap.PendingSamples != 2 {
		t.Fatalf("expected 2 pending samples, got %d", snap.PendingSamples)
	}

	// 2. Run hourly digest -> MUST create pending_approval proposal WITHOUT writing to archive or cloud yet!
	prop, err := ls.DigestPendingSamplesNow(context.Background(), cfg)
	if err != nil {
		t.Fatalf("DigestPendingSamplesNow failed: %v", err)
	}
	if prop.Status != "pending_approval" || prop.SampleCount != 2 {
		t.Fatalf("unexpected proposal: %+v", prop)
	}
	if learned := LoadLearnedMemory(tmpDir); learned != "" {
		t.Fatalf("SECURITY VIOLATION: memory_learned.md was modified before human approval: %q", learned)
	}
	if cloudPostCount.Load() != 0 {
		t.Fatalf("SECURITY VIOLATION: remote cloud doc was written before human approval!")
	}

	// 3. Human reviews, edits, and clicks Approve -> MUST commit locally AND POST to cloud Apps Script!
	edited := prop.Markdown + "\n- **人工补充**：纯日常绝不硬拐业务"
	approved, meta, err := ls.ApproveProposal(context.Background(), cfg, prop.ID, edited)
	if err != nil {
		t.Fatalf("ApproveProposal failed: %v", err)
	}
	if approved.Status != "uploaded_cloud" {
		t.Fatalf("expected status=uploaded_cloud, got %q (err=%q)", approved.Status, approved.UploadError)
	}
	if cloudPostCount.Load() != 1 || lastCloudToken != "secret_tok_99" || !strings.Contains(lastCloudMarkdown, "纯日常绝不硬拐业务") {
		t.Fatalf("unexpected cloud upload state: count=%d token=%q md=%q", cloudPostCount.Load(), lastCloudToken, lastCloudMarkdown)
	}
	if meta.LearnedCharCount == 0 {
		t.Fatalf("expected non-zero LearnedCharCount after approval, got %+v", meta)
	}

	// 4. Subsequent read-only SyncMemoryFromURL MUST NOT overwrite locally learned addenda!
	if _, _, err := SyncMemoryFromURL(context.Background(), tmpDir, appsScriptSrv.URL); err != nil {
		t.Fatalf("SyncMemoryFromURL failed: %v", err)
	}
	combined, _ := LoadCombinedMemoryArchive(tmpDir)
	if !strings.Contains(combined, "纯日常绝不硬拐业务") || !strings.Contains(combined, "云端只读拉取版") {
		t.Fatalf("combined memory lost either base sync or approved learned addendum: %q", combined)
	}
}

func TestAIReplyDesignatedAccountAutoLoginSwitchReloginAndVerifyIsolation(t *testing.T) {
	if env := InspectBrowserEnv(t.TempDir(), ""); !env.Ready {
		t.Skip("no Chromium browser installed in test environment")
	}

	var loginHits atomic.Int32
	var requireVerifyOnce atomic.Bool

	const mockAuthHTML = `<!DOCTYPE html>
<html>
<head><meta charset="utf-8"><title>Mock Tio-IM Auth</title></head>
<body>
<div id="app"></div>
<script>
const appEl = document.getElementById('app');
function renderLogin() {
  appEl.__vue__ = null;
  appEl.innerHTML = ''
    + '<ul id="tab"><li class="form-tab-active">密码登录</li><li>验证码登录</li></ul>'
    + '<div class="user-form">'
    + '  <input type="text" id="accInp" placeholder="请输入手机号或账号" />'
    + '  <input type="password" id="pwInp" placeholder="请输入登录密码" />'
    + '  <label class="el-checkbox" id="remBox">记住登录状态</label>'
    + '  <button class="primarybtn bigbtn" id="loginBtn" type="button">登录</button>'
    + '  <div class="bot-group"><span id="errSpan"></span></div>'
    + '</div>'
    + '<div class="verifybox" id="verifyBox" style="display:none;width:200px;height:100px;background:#fff;">安全验证</div>';

  document.getElementById('remBox').addEventListener('click', function() {
    this.classList.toggle('is-checked');
  });
  document.getElementById('loginBtn').addEventListener('click', async function() {
    const acc = (document.getElementById('accInp').value || '').trim();
    const pw = document.getElementById('pwInp').value || '';
    const errSpan = document.getElementById('errSpan');
    errSpan.innerText = '';
    const resp = await fetch('/mock/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ account: acc, password: pw })
    });
    const data = await resp.json();
    if (!data.ok) {
      errSpan.innerText = data.error || '账号或密码错误';
      return;
    }
    if (data.verify_delay_ms && data.verify_delay_ms > 0) {
      const vb = document.getElementById('verifyBox');
      vb.style.display = 'block';
      setTimeout(() => {
        vb.style.display = 'none';
        localStorage.setItem('mock_user', JSON.stringify(data.user));
        renderHome(data.user);
      }, data.verify_delay_ms);
      return;
    }
    localStorage.setItem('mock_user', JSON.stringify(data.user));
    renderHome(data.user);
  });
}

function renderHome(user) {
  appEl.innerHTML = ''
    + '<div class="navbar">在线: ' + user.nick + '</div>'
    + '<div id="tioim-chat-list">'
    + '  <div class="chat-col" data-chat-id="c_1" data-chatmode="1"><span class="chat-name">普通联系人</span></div>'
    + '</div>';
  appEl.__vue__ = {
    $store: {
      state: {
        User: { currUid: user.id, currUser: user },
        Ws: {
          chatOn: '',
          chatList: [
            { id: 'c_1', name: '普通联系人', chatmode: 1, notreadcount: 0, msgfreeflag: 2, lastmsgid: 'm1', lastmsguid: 'u1', msgresume: 'hello' }
          ],
          MessageList: []
        }
      }
    }
  };
}

try {
  const saved = localStorage.getItem('mock_user');
  if (saved) renderHome(JSON.parse(saved));
  else renderLogin();
} catch (e) {
  renderLogin();
}
</script>
</body>
</html>`

	validUsers := map[string]map[string]string{
		"cs_agent_1": {"pw": "pass_cs_1", "id": "u_cs_1", "nick": "客服小美"},
		"other_acct": {"pw": "pass_other", "id": "u_other", "nick": "批量号A"},
	}

	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mock/login":
			loginHits.Add(1)
			var req struct {
				Account  string `json:"account"`
				Password string `json:"password"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			u, ok := validUsers[req.Account]
			if !ok || u["pw"] != req.Password {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "账号或密码错误"})
				return
			}
			delay := 0
			if requireVerifyOnce.CompareAndSwap(true, false) {
				delay = 900
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":              true,
				"verify_delay_ms": delay,
				"user": map[string]any{
					"id":        u["id"],
					"loginname": req.Account,
					"nick":      u["nick"],
				},
			})
		case "/mytio/user/curr.tio_x":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":false}`))
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(mockAuthHTML))
		}
	}))
	defer mockSrv.Close()

	appDir := t.TempDir()
	bot := NewBot(appDir, false)
	defer bot.CloseBrowser()
	bot.AutoReply.reloginCooldown = 80 * time.Millisecond
	bot.AutoReply.maxReloginFailures = 3

	cfg := DefaultConfig()
	cfg.URL = mockSrv.URL + "/home"
	cfg.AIReplyAccount = "cs_agent_1"
	cfg.AIReplyPassword = "pass_cs_1"
	cfg.AIReplyAutoRelogin = true
	cfg.AIReplyKeywords = "关键词A"
	cfg.AIReplyPrimaryKey = "dummy_key"

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// 1. Unlogged -> LoginDesignatedAccount with verify popup isolation check!
	requireVerifyOnce.Store(true)
	snap, err := bot.AutoReply.LoginDesignatedAccount(ctx, cfg)
	if err != nil {
		t.Fatalf("1) LoginDesignatedAccount failed: %v", err)
	}
	if loginHits.Load() != 1 {
		t.Fatalf("expected 1 login attempt, got %d", loginHits.Load())
	}
	if snap.Status.LoggedInAccount != "cs_agent_1" || snap.Status.LoggedInNick != "客服小美" {
		t.Fatalf("unexpected online identity after login: %+v", snap.Status)
	}
	// Batch bot status MUST NEVER have been polluted to "waiting_verify" during AI verify popup!
	bot.mu.Lock()
	batchState := bot.status.State
	bot.mu.Unlock()
	if batchState == "waiting_verify" {
		t.Fatalf("BUG: AI verify popup polluted batch bot status to waiting_verify!")
	}

	// 2. Already logged into exact designated account -> zero-interruption reuse (loginHits stays 1)
	snap2, err := bot.AutoReply.LoginDesignatedAccount(ctx, cfg)
	if err != nil {
		t.Fatalf("2) same-account LoginDesignatedAccount failed: %v", err)
	}
	if loginHits.Load() != 1 {
		t.Fatalf("expected zero redundant relogin on same account, got loginHits=%d", loginHits.Load())
	}
	if snap2.Status.LoggedInAccount != "cs_agent_1" {
		t.Fatalf("expected LoggedInAccount=cs_agent_1, got %+v", snap2.Status)
	}

	// 3. Switch to other_acct, then verify ScanNow does NOT kick/switch away from other_acct!
	otherCfg := cfg
	otherCfg.AIReplyAccount = "other_acct"
	otherCfg.AIReplyPassword = "pass_other"
	if _, err := bot.AutoReply.LoginDesignatedAccount(ctx, otherCfg); err != nil {
		t.Fatalf("3a) switch to other_acct failed: %v", err)
	}
	hitsAfterOther := loginHits.Load()
	if hitsAfterOther != 2 {
		t.Fatalf("expected 2 login hits after switching to other_acct, got %d", hitsAfterOther)
	}

	// Now cfg points to cs_agent_1, but ScanNow while logged into other_acct MUST NOT switch!
	if _, err := bot.AutoReply.ScanNow(ctx, cfg); err != nil {
		t.Fatalf("3b) ScanNow on other_acct failed: %v", err)
	}
	if loginHits.Load() != hitsAfterOther {
		t.Fatalf("ScanNow unexpectedly switched accounts while already logged in (hits %d -> %d)", hitsAfterOther, loginHits.Load())
	}

	// 4. Switch back from other_acct -> cs_agent_1 via LoginDesignatedAccount -> MUST reset baseline!
	bot.AutoReply.mu.Lock()
	bot.AutoReply.baselineCaptured = true
	bot.AutoReply.knownSelfMid["c_old"] = "mid_old"
	bot.AutoReply.mu.Unlock()

	if _, err := bot.AutoReply.LoginDesignatedAccount(ctx, cfg); err != nil {
		t.Fatalf("4) switch back to cs_agent_1 failed: %v", err)
	}
	bot.AutoReply.mu.Lock()
	baseFlag := bot.AutoReply.baselineCaptured
	knownLen := len(bot.AutoReply.knownSelfMid)
	bot.AutoReply.mu.Unlock()
	if baseFlag || knownLen != 0 {
		t.Fatalf("expected account switch to reset baselineCaptured & knownSelfMid, got base=%v len=%d", baseFlag, knownLen)
	}

	// 5. Simulate unexpected disconnect/kick-off back to login screen -> 24x7 auto-relogin recovers!
	browserCtx, _, err := bot.ensureBrowser(cfg, false)
	if err != nil {
		t.Fatalf("ensureBrowser failed: %v", err)
	}
	if err := bot.clearTargetSessionAndNavigate(ctx, browserCtx, cfg.URL); err != nil {
		t.Fatalf("simulate disconnect failed: %v", err)
	}
	hitsBeforeRelogin := loginHits.Load()
	if err := bot.AutoReply.runScanCycle(ctx, cfg, false); err != nil {
		t.Fatalf("5) 24x7 auto-relogin on disconnect failed: %v", err)
	}
	if loginHits.Load() != hitsBeforeRelogin+1 {
		t.Fatalf("expected exactly +1 auto-relogin hit, got %d -> %d", hitsBeforeRelogin, loginHits.Load())
	}

	// 6. Simulate disconnect + wrong password -> 3-strike circuit breaker stops infinite retries!
	if err := bot.clearTargetSessionAndNavigate(ctx, browserCtx, cfg.URL); err != nil {
		t.Fatalf("simulate 2nd disconnect failed: %v", err)
	}
	badCfg := cfg
	badCfg.AIReplyPassword = "wrong_password_xyz"
	hitsBeforeBad := loginHits.Load()
	for attempt := 1; attempt <= 3; attempt++ {
		time.Sleep(95 * time.Millisecond)
		if err := bot.AutoReply.runScanCycle(ctx, badCfg, false); err == nil {
			t.Fatalf("attempt %d expected error with wrong password, got nil", attempt)
		}
	}
	hitsAfter3 := loginHits.Load()
	if hitsAfter3 != hitsBeforeBad+3 {
		t.Fatalf("expected 3 failed login hits before breaker, got %d", hitsAfter3-hitsBeforeBad)
	}
	// 4th cycle MUST be blocked by 3-strike breaker without hitting /mock/login!
	time.Sleep(95 * time.Millisecond)
	err4 := bot.AutoReply.runScanCycle(ctx, badCfg, false)
	if err4 == nil || !strings.Contains(err4.Error(), "已连续失败 3 次") {
		t.Fatalf("expected 3-strike circuit breaker error on 4th cycle, got: %v", err4)
	}
	if loginHits.Load() != hitsAfter3 {
		t.Fatalf("3-strike circuit breaker failed to stop login hits: %d -> %d", hitsAfter3, loginHits.Load())
	}
}

func TestAIReplyContinuousConversationActiveChatAndAutoExit(t *testing.T) {
	if env := InspectBrowserEnv(t.TempDir(), ""); !env.Ready {
		t.Skip("no Chromium browser installed in test environment")
	}

	var pageLoads atomic.Int32
	var sentCount atomic.Int32
	var llmCalls atomic.Int32

	// Mock LLM server returning single concise auto-reply segment
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := llmCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		replyJSON := `{"should_reply":true,"needs_human":false,"matched_profile":"连续测试","intent_summary":"多轮追问","segments":["收到第` + string(rune('0'+n)) + `轮消息啦，没问题"],"reason":"ok"}`
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": replyJSON}},
			},
		})
	}))
	defer llmSrv.Close()

	// Stateful Mock Tio-IM: first load starts WITH chat_A ALREADY OPEN & READ (m_old from customer),
	// whereas subsequent reloads (from exitActiveChatWindowLocked) start in clean idle state (chatOn='')!
	const mockHTML = `<!DOCTYPE html>
<html>
<head><meta charset="utf-8"><title>Mock MultiTurn IM</title></head>
<body>
<div id="app">
  <div class="navbar">在线: 客服测试</div>
  <div id="tioim-chat-list"></div>
  <div class="chat-header"><span id="activeTitle"></span></div>
  <ul id="msgcontainer"></ul>
  <div id="chat-editor" contenteditable="true" style="display:none;width:300px;height:60px;border:1px solid #ccc;"></div>
  <div class="chat-send-bot"><button class="primarybtn" id="sendBtn" type="button">发送</button></div>
</div>
<script>
const bootOpen = __BOOT_OPEN__;
const chatMessages = {
  "chat_A": [
    { mid: "m_old", type: 2, ct: 1, uid: "cust_1", nick: "关键词A-连续客户", c: "昨天已读的老消息", t: "09:00" }
  ]
};
const chatList = [
  { id: "chat_A", name: "关键词A-连续客户", chatmode: 1, notreadcount: 0, msgfreeflag: 2, lastmsgid: "m_old", lastmsguid: "cust_1", msgresume: "昨天已读的老消息" }
];
const store = {
  state: {
    User: { currUid: "me_1", currUser: { id: "me_1", loginname: "cs_1", nick: "客服测试" } },
    Ws: { chatOn: "", chatList: chatList, MessageList: [] }
  }
};
function renderChatList() {
  const ul = document.getElementById('tioim-chat-list');
  ul.innerHTML = '';
  for (const c of chatList) {
    const div = document.createElement('div');
    div.className = 'chat-col';
    div.dataset.chatId = c.id;
    div.innerHTML = '<span class="chat-name">' + c.name + '</span>' + (c.notreadcount > 0 ? '<span class="chat-notread">' + c.notreadcount + '</span>' : '');
    div.onclick = () => openChat(c);
    ul.appendChild(div);
  }
}
function renderMessages(cid) {
  const ul = document.getElementById('msgcontainer');
  ul.innerHTML = '';
  const list = chatMessages[cid] || [];
  store.state.Ws.MessageList = list;
  for (const m of list) {
    const li = document.createElement('li');
    li.className = 'msg-col ' + (m.type === 1 ? 'msg-right-col' : 'msg-left-col');
    li.dataset.mid = m.mid;
    li.innerText = m.c;
    ul.appendChild(li);
  }
}
function openChat(c) {
  store.state.Ws.chatOn = c.id;
  c.notreadcount = 0;
  document.getElementById('activeTitle').innerText = c.name;
  document.getElementById('chat-editor').style.display = 'block';
  renderChatList();
  renderMessages(c.id);
}
window.__pushCustomerMsg = function(mid, text, unreadIfClosed) {
  const c = chatList[0];
  const m = { mid, type: 2, ct: 1, uid: "cust_1", nick: c.name, c: text, t: "10:00" };
  chatMessages.chat_A.push(m);
  c.lastmsgid = mid;
  c.lastmsguid = "cust_1";
  c.msgresume = text;
  // Mirrors real Tio-IM: if chat_A is currently open, server suppresses red dot (notreadcount stays 0)!
  if (store.state.Ws.chatOn === "chat_A") {
    c.notreadcount = 0;
    renderMessages("chat_A");
  } else {
    c.notreadcount = unreadIfClosed ? 1 : 0;
  }
  renderChatList();
};
let selfSeq = 0;
document.getElementById('sendBtn').addEventListener('click', () => {
  const ed = document.getElementById('chat-editor');
  const txt = (ed.innerText || ed.textContent || '').trim();
  if (!txt || !store.state.Ws.chatOn) return;
  selfSeq++;
  const mid = 'self_' + selfSeq;
  const c = chatList[0];
  chatMessages.chat_A.push({ mid, type: 1, ct: 1, uid: 'me_1', nick: '我', c: txt, t: '10:01' });
  c.lastmsgid = mid;
  c.lastmsguid = 'me_1';
  c.msgresume = txt;
  ed.innerText = '';
  renderMessages(c.id);
  renderChatList();
  fetch('/mock/sent', { method: 'POST', body: txt });
});
document.getElementById('app').__vue__ = {
  $store: store,
  $children: [{ chatList: chatList, chatColClick: (item) => openChat(item) }]
};
renderChatList();
if (bootOpen) {
  openChat(chatList[0]);
}
</script>
</body>
</html>`

	imSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mock/sent":
			sentCount.Add(1)
			w.WriteHeader(http.StatusOK)
		case "/favicon.ico":
			w.WriteHeader(http.StatusNoContent)
		case "/home":
			n := pageLoads.Add(1)
			bootOpen := "false"
			if n == 1 {
				bootOpen = "true"
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(strings.ReplaceAll(mockHTML, "__BOOT_OPEN__", bootOpen)))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer imSrv.Close()

	appDir := t.TempDir()
	bot := NewBot(appDir, false)
	defer bot.CloseBrowser()

	cfg := DefaultConfig()
	cfg.URL = imSrv.URL + "/home"
	cfg.AIReplyMode = "auto"
	cfg.AIReplyKeywords = "关键词A"
	cfg.AIReplyExitChatAfterReply = false // Phase 1: test staying inside open zero-red-dot window!
	cfg.AIReplyDebounceSec = 2
	cfg.AIReplyCooldownSec = 2
	cfg.AIReplyPrimaryProto = "openai"
	cfg.AIReplyPrimaryURL = llmSrv.URL
	cfg.AIReplyPrimaryModel = "mock-model"
	cfg.AIReplyPrimaryKey = "mock-key"
	cfg.Normalize()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	browserCtx, _, err := bot.ensureBrowser(cfg, false)
	if err != nil {
		t.Fatalf("ensureBrowser: %v", err)
	}
	if err := chromedp.Do(browserCtx, chromedp.Navigate(cfg.URL)); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	if _, err := bot.waitPageState(ctx, browserCtx, 10*time.Second); err != nil {
		t.Fatalf("waitPageState: %v", err)
	}

	// 1. Baseline scan: chat_A is ALREADY open with read old message m_old -> MUST NOT auto-reply!
	if err := bot.AutoReply.runScanCycle(ctx, cfg, false); err != nil {
		t.Fatalf("baseline scan: %v", err)
	}
	if sentCount.Load() != 0 {
		t.Fatalf("BASELINE BUG: replied to ancient already-read open chat message! sent=%d", sentCount.Load())
	}

	// 2. Layer 2: Customer sends m_turn1 while chat_A is STILL OPEN (notreadcount == 0, NO red dot!)
	if err := chromedp.Do(browserCtx, chromedp.Evaluate[chromedp.Void](`window.__pushCustomerMsg("m_turn1", "第一句新追问", true)`)); err != nil {
		t.Fatalf("push m_turn1: %v", err)
	}
	// First scan registers debounce; wait debounce (2.1s) then scan -> MUST auto-reply!
	if err := bot.AutoReply.runScanCycle(ctx, cfg, false); err != nil {
		t.Fatalf("turn1 debounce scan: %v", err)
	}
	time.Sleep(2150 * time.Millisecond)
	if err := bot.AutoReply.runScanCycle(ctx, cfg, false); err != nil {
		t.Fatalf("turn1 send scan: %v", err)
	}
	if sentCount.Load() != 1 {
		t.Fatalf("Layer 2 FAILED: expected 1 auto-reply inside open zero-red-dot window, got %d", sentCount.Load())
	}

	// 3. Layer 3: Customer IMMEDIATELY sends m_turn2 inside the 2s cooldown window (still open, notreadcount == 0!)
	if err := chromedp.Do(browserCtx, chromedp.Evaluate[chromedp.Void](`window.__pushCustomerMsg("m_turn2", "紧接着第二句追问", true)`)); err != nil {
		t.Fatalf("push m_turn2: %v", err)
	}
	// Scan DURING cooldown -> MUST defer (sent stays 1, NO needs_review downgrade!)
	if err := bot.AutoReply.runScanCycle(ctx, cfg, false); err != nil {
		t.Fatalf("turn2 in-cooldown scan: %v", err)
	}
	if sentCount.Load() != 1 {
		t.Fatalf("expected cooldown deferral, got sentCount=%d", sentCount.Load())
	}
	snapCD := bot.AutoReply.Snapshot()
	if snapCD.Status.PendingReview != 0 {
		t.Fatalf("Layer 3 BUG: quick follow-up in cooldown was downgraded to draft review! pending=%d", snapCD.Status.PendingReview)
	}
	// Wait until cooldown + debounce elapse -> next scan MUST auto-reply m_turn2!
	time.Sleep(2200 * time.Millisecond)
	if err := bot.AutoReply.runScanCycle(ctx, cfg, false); err != nil {
		t.Fatalf("turn2 post-cooldown scan: %v", err)
	}
	if sentCount.Load() != 2 {
		t.Fatalf("Layer 3 FAILED: expected 2nd auto-reply after cooldown elapsed, got %d", sentCount.Load())
	}

	// 4. Layer 1: Enable AIReplyExitChatAfterReply=true -> after replying m_turn3, MUST auto-reload back to idle (chatOn=='')!
	cfgExit := cfg
	cfgExit.AIReplyExitChatAfterReply = true
	cfgExit.AIReplyCooldownSec = 0
	loadsBefore := pageLoads.Load()
	if err := chromedp.Do(browserCtx, chromedp.Evaluate[chromedp.Void](`window.__pushCustomerMsg("m_turn3", "第三句测试自动退窗", true)`)); err != nil {
		t.Fatalf("push m_turn3: %v", err)
	}
	if err := bot.AutoReply.runScanCycle(ctx, cfgExit, true); err != nil {
		t.Fatalf("turn3 auto-exit scan: %v", err)
	}
	if sentCount.Load() != 3 {
		t.Fatalf("expected 3rd auto-reply, got %d", sentCount.Load())
	}
	if pageLoads.Load() != loadsBefore+1 {
		t.Fatalf("Layer 1 FAILED: expected page reload to exit active chat window (loads %d -> %d)", loadsBefore, pageLoads.Load())
	}
	chatOnAfter, _ := chromedp.Run(browserCtx, chromedp.Evaluate[string](`String(document.getElementById('app').__vue__.$store.state.Ws.chatOn || '')`))
	if chatOnAfter != "" {
		t.Fatalf("Layer 1 FAILED: expected clean idle state (chatOn=='') after auto-exit reload, got %q", chatOnAfter)
	}
}

func TestMemoryArchiveScenarioRetrievalAndAntiStallingPrompt(t *testing.T) {
	// Build a realistic >12,000-rune generic Markdown archive with lengthy historical update logs
	// and multiple unrelated customer profiles placed AHEAD of core playbook methods at the end.
	var sb strings.Builder
	sb.WriteString("# 团队沟通与业务记忆档案\n\n")
	sb.WriteString("## 1. 重点跟进客户档案\n\n")
	sb.WriteString("- **对象：陈小姐-华东区**：上班族，平时白天带娃较忙，习惯晚上九点后沟通，关注稳健起步方式。\n")
	for i := 1; i <= 16; i++ {
		sb.WriteString(fmt.Sprintf("- **对象：示例客户%d号**：平时聊天喜欢聊做饭和旅游，暂时处于观望阶段，不要硬推市场方法，保持轻柔问候即可。\n", i))
	}
	sb.WriteString("\n## 2. 协作与更新记录\n\n")
	for i := 1; i <= 95; i++ {
		sb.WriteString(fmt.Sprintf("- **2026-10-%02d 更新记录第 %d 条**：整理了市场拓展和团队报销的文档排版顺序，微调了几个标点与群聊开会记录归档位置，后续继续补充各类场景沟通素材与日常跟进笔记，方便同事协作查阅历史修改轨迹。\n", (i%28)+1, i))
	}
	sb.WriteString("\n## 3. 核心奖励与费用支持规则\n\n")
	sb.WriteString("| 支持项目 | 报销与补贴标准 | 申请说明 |\n")
	sb.WriteString("| --- | --- | --- |\n")
	sb.WriteString("| 团队聚餐与请客吃饭 | 每次邀约核心朋友吃饭聚餐或小型团建，可按活动人数申请餐补报销 | 留存小票发主管核销 |\n")
	sb.WriteString("| 开车跑市场路费油费 | 跨城开车跑市场拜访客户，油费过路费及差旅路费实报实销 | 提前报备行程即可 |\n\n")

	sb.WriteString("## 4. 群聊分享风格与高频实战话术库\n\n")
	sb.WriteString("### 高频实战话术库\n\n")
	sb.WriteString("- **市场拓展方法**：起步做市场就抓三件事：第一张开嘴，约身边信任度高的老朋友吃饭喝茶轻松聊，团建聚餐费用团队都能报销；第二迈开腿，开车多跑周边市场面对面沟通，油费路费也能报销；第三坚持滚动发圈，每天固定四个黄金时段（7:30、11:50、17:50、21:30）发新删旧，保持朋友圈干净清爽又有真实生活感。\n")
	sb.WriteString("- **常见质疑反驳**：遇到身边朋友怀疑是不是骗人、靠不靠谱时，千万别跟人抬杠争辩，先顺着对方承认现在网上项目鱼龙混杂、谨慎一点完全正常，再拿出真实落地案例与透明风控保障机制，邀请对方先小步体验看实效。\n")
	sb.WriteString("- **新成员起步支持**：新手刚开始没经验、怕被拒绝很正常，前三次邀约都可以由老带新一起三方沟通，先旁听积累信心，不用一个人硬扛。\n")

	archive := sb.String()
	if len([]rune(archive)) < 10000 {
		t.Fatalf("expected test archive > 10,000 runes, got %d", len([]rune(archive)))
	}

	// Case 1: Market expansion question MUST hit "市场拓展方法" at #1 despite 95 historical update log entries ahead of it!
	hitsMarket := RetrieveRelevantMemoryChunks(archive, "测试客户", []ChatMessageContext{
		{Role: "customer", Text: "我下定决心跟着做市场了，具体怎么拓展比较好"},
	}, 6)
	if len(hitsMarket) == 0 {
		t.Fatalf("expected non-empty retrieval hits for market expansion query")
	}
	if !strings.Contains(hitsMarket[0].Chunk.Title, "市场拓展方法") {
		t.Fatalf("expected Top-1 hit to be 市场拓展方法, got #%d=%q (kind=%s score=%.1f)", 1, hitsMarket[0].Chunk.SectionPath, hitsMarket[0].Chunk.Kind, hitsMarket[0].Score)
	}
	if !strings.Contains(hitsMarket[0].Chunk.Content, "7:30") || !strings.Contains(hitsMarket[0].Chunk.Content, "张开嘴") {
		t.Fatalf("Top-1 hit missing concrete steps: %s", hitsMarket[0].Chunk.Content)
	}

	// Case 2: Scam/skepticism objection MUST hit "常见质疑反驳" at #1
	hitsObj := RetrieveRelevantMemoryChunks(archive, "测试客户", []ChatMessageContext{
		{Role: "customer", Text: "我身边朋友说这东西是不是骗人的，靠不靠谱呀"},
	}, 6)
	if len(hitsObj) == 0 || !strings.Contains(hitsObj[0].Chunk.Title, "常见质疑反驳") {
		t.Fatalf("expected Top-1 hit to be 常见质疑反驳, got: %+v", RetrievedChunkLabels(hitsObj))
	}

	// Case 3: Dinner / travel reimbursement MUST retrieve the reimbursement table chunk
	hitsReimb := RetrieveRelevantMemoryChunks(archive, "测试客户", []ChatMessageContext{
		{Role: "customer", Text: "请朋友吃饭和开车跑市场的路费油费怎么报销呀"},
	}, 6)
	foundReimb := false
	for _, h := range hitsReimb {
		if strings.Contains(h.Chunk.Content, "餐补报销") || strings.Contains(h.Chunk.Content, "实报实销") {
			foundReimb = true
			break
		}
	}
	if !foundReimb {
		t.Fatalf("expected reimbursement rule table to be retrieved, got: %+v", RetrievedChunkLabels(hitsReimb))
	}

	// Case 4: Contact profile match pulls ONLY matching contact and suppresses other 16 unrelated profiles
	hitsProfile := RetrieveRelevantMemoryChunks(archive, "陈小姐-华东区", []ChatMessageContext{
		{Role: "customer", Text: "刚把孩子哄睡着，今晚有空聊聊"},
	}, 6)
	if len(hitsProfile) == 0 || !strings.Contains(hitsProfile[0].Chunk.Title, "陈小姐") {
		t.Fatalf("expected Top-1 hit to be 陈小姐 profile, got: %+v", RetrievedChunkLabels(hitsProfile))
	}
	for _, h := range hitsProfile {
		if strings.Contains(h.Chunk.Title, "示例客户") {
			t.Fatalf("unrelated customer profile leaked into retrieval hits: %s", h.Chunk.SectionPath)
		}
	}

	// Case 5: Pure casual exhaustion should NOT inject market-expansion / objection playbooks
	hitsCasual := RetrieveRelevantMemoryChunks(archive, "陌生新客", []ChatMessageContext{
		{Role: "customer", Text: "今天外面下大雨堵车两小时，刚到家好累啊"},
	}, 6)
	for _, h := range hitsCasual {
		if strings.Contains(h.Chunk.Title, "市场拓展") || strings.Contains(h.Chunk.Title, "质疑反驳") {
			t.Fatalf("casual empathy chat should not pull sales playbook %q (score=%.1f)", h.Chunk.SectionPath, h.Score)
		}
	}

	// Case 6: Verify buildReplyPromptsWithRetrieval injects retrieved scenario block + anti-stalling & 2-3 bubble rules
	sysPrompt, userPrompt, matchedLabels := buildReplyPromptsWithRetrieval(AIReplyRequest{
		ContactName:   "陈小姐-华东区",
		MemoryArchive: archive,
		SplitSegments: true,
		Messages: []ChatMessageContext{
			{Role: "customer", Text: "我下定决心跟着做市场了，具体怎么拓展比较好"},
		},
	})
	if len(matchedLabels) == 0 {
		t.Fatalf("expected non-empty matchedLabels")
	}
	if !strings.Contains(userPrompt, "🎯 【本次对话精准命中的档案情景原条") || !strings.Contains(userPrompt, "7:30") {
		t.Fatalf("userPrompt missing highlighted retrieved scenario block")
	}
	if !strings.Contains(sysPrompt, "严禁任何形式的推迟与画饼拖延") || !strings.Contains(sysPrompt, "2~3 条短气泡连发") {
		t.Fatalf("sysPrompt missing anti-stalling or 2-3 bubble guidance")
	}
}

func TestAntiStallingSelfCheckAndEmojiIntentCarryover(t *testing.T) {
	archive := "# 团队沟通档案\n\n### 高频实战话术库\n\n" +
		"- **市场拓展方法**：起步做市场就抓三件事：第一张开嘴，请身边信任的朋友吃饭喝茶轻松聊，团建聚餐提前报备可报销；第二迈开腿，开车跑周边市场面对面沟通，路费也能报销；第三坚持滚动发圈，每天锁定 7:30、11:50、17:50、21:30 四个时段发新删旧。\n"

	// 1) Cross-emoji intent carryover: customer asked "怎么发展市场" earlier, then sent "[微笑]"
	msgs := []ChatMessageContext{
		{Role: "customer", Text: "我想跟着好好干，具体怎么发展市场呢"},
		{Role: "self", Text: "有想法很好，身体先注意休息"},
		{Role: "customer", Text: "[微笑]"},
	}
	primaryQ, carried := ExtractPrimaryCustomerQuestion(msgs)
	if !carried || !strings.Contains(primaryQ, "怎么发展市场") {
		t.Fatalf("expected carried primary question containing 怎么发展市场, got (%q, %v)", primaryQ, carried)
	}
	hits := RetrieveRelevantMemoryChunks(archive, "测试客户", msgs, 6)
	if len(hits) == 0 || !strings.Contains(hits[0].Chunk.Title, "市场拓展方法") {
		t.Fatalf("expected Top-1 hit to be 市场拓展方法 across trailing emoji, got: %+v", RetrievedChunkLabels(hits))
	}

	// 2) Guard A: Must catch disguised time-deferral stalling ("等明天精神了，我直接把张开嘴迈开腿还有发圈的实招教你")
	stallingDraft := AIReplyResult{
		ShouldReply: true,
		Segments: []string{
			"看到你笑眯眯的，看来这劲头已经拿出来了呀。",
			"今天先把身子骨养好，等明天精神了，我直接把张开嘴迈开腿还有发圈的实招教你，保准你上手顺溜。",
		},
	}
	if issue, need := detectStallingOrHollowReply(stallingDraft, hits, msgs); !need || issue == "" {
		t.Fatalf("expected detectStallingOrHollowReply to catch disguised tomorrow-stalling draft")
	}

	// 3) Guard B: Must catch hollow short teaser missing all concrete details
	hollowDraft := AIReplyResult{
		ShouldReply: true,
		Segments:    []string{"做市场其实就是张开嘴、迈开腿、多发圈，咱们一起加油干就行。"},
	}
	if issue, need := detectStallingOrHollowReply(hollowDraft, hits, msgs); !need || issue == "" {
		t.Fatalf("expected detectStallingOrHollowReply to catch hollow heading-only teaser")
	}

	// 4) Concrete direct-delivery reply MUST PASS without rewrite
	goodDraft := AIReplyResult{
		ShouldReply: true,
		Segments: []string{
			"起步做市场其实就三招：先约身边信得过的朋友吃饭喝茶聊，团建聚餐提前报备公司给报销；想跑周边市场开车去，路费也能报销。",
			"线上就坚持每天 7:30、11:50、17:50、21:30 四个时段滚动发圈，发新删旧保持朋友圈清爽真实。",
		},
	}
	if issue, need := detectStallingOrHollowReply(goodDraft, hits, msgs); need {
		t.Fatalf("concrete direct-delivery reply should NOT trigger rewrite, got issue=%q", issue)
	}

	// 5) Pure casual chat with no high-score actionable chunk MUST NOT trigger rewrite
	if issue, need := detectStallingOrHollowReply(stallingDraft, nil, []ChatMessageContext{{Role: "customer", Text: "今天好累刚到家"}}); need {
		t.Fatalf("casual chat with no matched playbook should NOT trigger rewrite, got issue=%q", issue)
	}

	// 6) End-to-end 1-shot automatic corrective rewrite via mock OpenAI server
	var calls atomic.Int32
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var content string
		if n == 1 {
			// Simulate lightweight LLM slipping into disguised stalling on attempt #1
			content = `{"should_reply":true,"needs_human":false,"matched_profile":"测试","intent_summary":"问发展市场","segments":["今天先养好身子骨，等明天精神了再把张开嘴迈开腿发圈实招教你"],"reason":"测试"}`
		} else {
			// Verify corrective rewrite prompt was sent on attempt #2
			bodyBytes, _ := readAllLimit(r.Body, 256*1024)
			if !strings.Contains(string(bodyBytes), "自动质检拦截") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			content = `{"should_reply":true,"needs_human":false,"matched_profile":"测试","intent_summary":"问发展市场","segments":["做市场直接抓三件事：先约信得过的朋友吃饭喝茶聊，团建聚餐提前报备都能报销；开车跑周边市场路费也给报销。","平时坚持每天 7:30、11:50、17:50、21:30 四个时段滚动发圈，发新删旧保持真实感。"],"reason":"纠偏重写直给干货"}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": content}}},
		})
	}))
	defer mockSrv.Close()

	cfg := DefaultConfig()
	cfg.AIReplyPrimaryProto = "openai"
	cfg.AIReplyPrimaryURL = mockSrv.URL
	cfg.AIReplyPrimaryModel = "mock-fast"
	cfg.AIReplyPrimaryKey = "sk-test"
	cfg.AIReplySplitSegments = true

	res, err := GenerateAIReply(context.Background(), cfg, AIReplyRequest{
		ContactName:   "测试客户",
		MemoryArchive: archive,
		ExtraPrompt:   "通常 1~2 句短消息（每句 8~30 字）",
		SplitSegments: true,
		Messages:      msgs,
	})
	if err != nil {
		t.Fatalf("GenerateAIReply failed: %v", err)
	}
	if calls.Load() != 2 || !res.GuardRewritten {
		t.Fatalf("expected 1-shot guard rewrite (calls=2, GuardRewritten=true), got calls=%d GuardRewritten=%v", calls.Load(), res.GuardRewritten)
	}
	joined := strings.Join(res.Segments, " ")
	if !strings.Contains(joined, "7:30") || !strings.Contains(joined, "报销") || strings.Contains(joined, "明天") {
		t.Fatalf("rewritten reply did not deliver concrete methods cleanly: %s", joined)
	}
}

func readAllLimit(r interface{ Read([]byte) (int, error) }, max int64) ([]byte, error) {
	var buf bytes.Buffer
	tmp := make([]byte, 4096)
	for int64(buf.Len()) < max {
		n, err := r.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
		}
		if err != nil {
			break
		}
	}
	return buf.Bytes(), nil
}

func TestJSONLeak5LayerFirewallAndBrokenJSONRescue(t *testing.T) {
	// 1) Exact incident reproduction: trailing garbage `"-1}` after reason closing quote
	brokenTrailing := `{"should_reply":true,"needs_human":false,"matched_profile":"业务制度答疑","intent_summary":"客户追问全部奖励明细","segments":["哈哈，这回账给你盘得明明白白了吧？","直推 5 位伙伴的推广补助加上餐补一共 1 万块，再加 600 元晋升支持金和 3000 元阶梯成长奖，到手直接 13600 块！","还不算每月 1 号、11 号、21 号发三次的长期绩效奖，还有啥不清楚的尽管问！"],"reason":"把全部奖励明细当场算清楚。"-1}`
	res1 := ParseAIReplyOutput(brokenTrailing, true)
	if res1.ParseError || !res1.ShouldReply || len(res1.Segments) != 3 {
		t.Fatalf("expected broken `-1}` JSON to rescue all 3 clean bubbles, got: %+v", res1)
	}
	for _, seg := range res1.Segments {
		if looksLikeRawAIProtocolOrJSON(seg) || strings.Contains(seg, "should_reply") || strings.Contains(seg, "-1}") {
			t.Fatalf("rescued segment leaked raw JSON: %q", seg)
		}
	}

	// 2) Truncated JSON cut off mid-"reason" with intact "segments":[...] array
	truncated := `{"should_reply":true,"needs_human":false,"matched_profile":"答疑","segments":["第一句：请朋友吃饭提前报备公司给报销。","第二句：每天 7:30、11:50、17:50、21:30 滚动发圈发新删旧。"],"reason":"正准备写依据但被截断`
	res2 := ParseAIReplyOutput(truncated, true)
	if res2.ParseError || !res2.ShouldReply || len(res2.Segments) != 2 {
		t.Fatalf("expected truncated JSON to rescue 2 clean bubbles, got: %+v", res2)
	}

	// 3) Unrecoverably garbled JSON blob MUST NEVER fall back to plain-text sending!
	garbled := `{"should_reply":true,"needs_human":false,"matched_profile":"测试档","intent_summary":"问规则","segments":["未闭合的字符串`
	res3 := ParseAIReplyOutput(garbled, true)
	if !res3.ParseError || res3.ShouldReply || !res3.NeedsHuman || len(res3.Segments) != 0 {
		t.Fatalf("Layer 3 FAILED: unrecoverable JSON must set ParseError=true & empty segments, got: %+v", res3)
	}

	// 4) Layer 4: GenerateAIReply auto-retries once on ParseError, and hard-errors if retry still garbled
	var retryCalls atomic.Int32
	mockRetrySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := retryCalls.Add(1)
		content := garbled
		if n == 2 {
			content = `{"should_reply":true,"needs_human":false,"matched_profile":"测试","intent_summary":"问候","segments":["好的没问题，随时沟通！"],"reason":"重试恢复"}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": content}}},
		})
	}))
	defer mockRetrySrv.Close()

	cfg := DefaultConfig()
	cfg.AIReplyPrimaryProto = "openai"
	cfg.AIReplyPrimaryURL = mockRetrySrv.URL
	cfg.AIReplyPrimaryModel = "mock-json"
	cfg.AIReplyPrimaryKey = "sk-test"
	resRetry, err := GenerateAIReply(context.Background(), cfg, AIReplyRequest{
		ContactName:   "测试客户",
		SplitSegments: true,
		Messages:      []ChatMessageContext{{Role: "customer", Text: "在吗"}},
	})
	if err != nil || retryCalls.Load() != 2 || len(resRetry.Segments) != 1 || resRetry.Segments[0] != "好的没问题，随时沟通！" {
		t.Fatalf("Layer 4 retry recovery failed: err=%v calls=%d res=%+v", err, retryCalls.Load(), resRetry)
	}

	// Always-garbled LLM must return a hard error and NEVER produce sendable segments
	alwaysBadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": garbled}}},
		})
	}))
	defer alwaysBadSrv.Close()
	cfgBad := cfg
	cfgBad.AIReplyPrimaryURL = alwaysBadSrv.URL
	if resBad, berr := GenerateAIReply(context.Background(), cfgBad, AIReplyRequest{
		ContactName: "测试客户",
		Messages:    []ChatMessageContext{{Role: "customer", Text: "在吗"}},
	}); berr == nil || len(resBad.Segments) > 0 {
		t.Fatalf("Layer 4 FAILED: always-garbled JSON must return hard error & zero segments, got err=%v res=%+v", berr, resBad)
	}

	// 5) Layer 5 Physical Outbound Firewall blocks raw JSON & AI self-leaks before typing into IM
	svc := NewAutoReplyService(NewBot(t.TempDir(), false), t.TempDir())
	for _, evil := range []string{
		brokenTrailing,
		`{"should_reply":true,"segments":["hello"]}`,
		`根据记忆档案，我作为AI建议您这样做`,
		"```json\n{\"reply\":\"hi\"}\n```",
	} {
		if err := svc.sendSegmentsToChatLocked(context.Background(), nil, "c1", "测试客户", []string{evil}); err == nil {
			t.Fatalf("Layer 5 FAILED: outbound firewall did NOT block raw protocol payload: %q", evil)
		}
	}
	// Legitimate natural Chinese chat with numbers, colons, quotes must NOT be falsely blocked
	for _, okMsg := range []string{
		"每天 7:30、11:50、17:50、21:30 四个时段滚动发圈，发新删旧。",
		"哈哈，按规矩提前报备就行，有啥不懂随时问我！",
		"直推 5 个人到手 13600 元，每月 1 号、11 号、21 号发绩效。",
	} {
		if err := validateOutboundChatSegments([]string{okMsg}); err != nil {
			t.Fatalf("Layer 5 false positive on clean human chat %q: %v", okMsg, err)
		}
	}

	// 6) Verify Gemini native JSON mode sends responseMimeType: application/json
	var sawJSONMode atomic.Bool
	mockGemSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := readAllLimit(r.Body, 256*1024)
		if strings.Contains(string(b), `"responseMimeType":"application/json"`) {
			sawJSONMode.Store(true)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{
				{"content": map[string]any{"parts": []map[string]string{{"text": `{"should_reply":true,"needs_human":false,"matched_profile":"测试","intent_summary":"问候","segments":["在的，你说！"],"reason":"正常"}`}}}},
			},
		})
	}))
	defer mockGemSrv.Close()
	cfgGem := DefaultConfig()
	cfgGem.AIReplyPrimaryProto = "gemini"
	cfgGem.AIReplyPrimaryURL = mockGemSrv.URL
	cfgGem.AIReplyPrimaryModel = "gemini-flash-lite-latest"
	cfgGem.AIReplyPrimaryKey = "test-key"
	if _, err := GenerateAIReply(context.Background(), cfgGem, AIReplyRequest{
		ContactName: "测试客户",
		Messages:    []ChatMessageContext{{Role: "customer", Text: "在吗"}},
	}); err != nil {
		t.Fatalf("Gemini JSON mode mock failed: %v", err)
	}
	if !sawJSONMode.Load() {
		t.Fatalf("Layer 1 FAILED: Gemini GenerateAIReply did not send responseMimeType=application/json")
	}
}

func TestV157ConciseToneBoundaryAddressingLocationAndJSONHardening(t *testing.T) {
	// 1) Guard 1.5: Personal / physical / offline boundary requests MUST trigger 0-token yellow alert,
	// while legitimate business queries MUST NOT false-positive.
	mustCatch := []string{
		"发张你的照片看看",
		"能看看你长啥样吗",
		"方便打个视频聊聊吗",
		"加你微信号聊吧",
		"你们工作室具体在哪呀",
		"抽空线下见个面吧",
	}
	for _, q := range mustCatch {
		if cat, hit, ok := detectPersonalOrOfflineBoundaryRequest(q); !ok || cat == "" || hit == "" {
			t.Fatalf("expected Guard 1.5 to catch personal/offline request %q", q)
		}
	}
	mustExempt := []string{
		"朋友圈怎么发照片效果好",
		"团建聚餐照片报销需要哪些凭证",
		"微信群里平时怎么跟大家互动",
		"申请工作室费用支持需要什么条件",
		"怎么发展市场比较快",
		"发一下公司官网链接",
	}
	for _, q := range mustExempt {
		if cat, hit, ok := detectPersonalOrOfflineBoundaryRequest(q); ok {
			t.Fatalf("Guard 1.5 false positive on business query %q: cat=%q hit=%q", q, cat, hit)
		}
	}

	// 2) Age / seniority addressing policy (explicit age >= 38 MUST override "小X" nickname!)
	archive := "# 团队沟通档案\n\n## 客户档案\n\n" +
		"- **对象一：小梅（区组-01-小梅-13800001111-阿超哥-13900002222，55岁女，服装厂上班）**\n  - 平时工厂加班辛苦。\n\n" +
		"- **对象二：老周（区组-02-老周-13800003333，退休在家，配合度高）**\n  - 喜欢在办公室喝茶聊天。\n\n" +
		"- **对象三：小晨（区组-03-小晨-13800004444，26岁女，机构英语老师）**\n  - 年轻文静，喜欢看书。\n\n" +
		"- **对象四：静姨（区组-04-静姨-13800005555-阿超哥-13900002222，60岁女）**\n  - 照顾老人。\n"

	// 55yo woman whose nickname starts with "小" + recommender name ends with "哥" -> MUST be senior + "姐"
	hitsMei := RetrieveRelevantMemoryChunks(archive, "区组-01-小梅-13800001111-阿超哥-13900002222", []ChatMessageContext{{Role: "customer", Text: "刚下班好累"}}, 6)
	polMei := inferCustomerAddressingPolicy("区组-01-小梅-13800001111-阿超哥-13900002222", hitsMei, []ChatMessageContext{{Role: "customer", Text: "刚下班好累"}})
	if polMei.Tier != "senior" || polMei.TargetHonorific != "姐" {
		t.Fatalf("expected 55yo female with 小-nickname to be senior/姐, got: %+v", polMei)
	}

	// Retired senior male -> senior / 哥
	hitsZhou := RetrieveRelevantMemoryChunks(archive, "老周哥", []ChatMessageContext{{Role: "customer", Text: "今天休息"}}, 6)
	polZhou := inferCustomerAddressingPolicy("老周哥", hitsZhou, []ChatMessageContext{{Role: "customer", Text: "今天休息"}})
	if polZhou.Tier != "senior" || polZhou.TargetHonorific != "哥" {
		t.Fatalf("expected retired senior male to be senior/哥, got: %+v", polZhou)
	}

	// 26yo young customer -> junior
	hitsChen := RetrieveRelevantMemoryChunks(archive, "小晨", []ChatMessageContext{{Role: "customer", Text: "刚下课"}}, 6)
	polChen := inferCustomerAddressingPolicy("小晨", hitsChen, []ChatMessageContext{{Role: "customer", Text: "刚下课"}})
	if polChen.Tier != "junior" {
		t.Fatalf("expected 26yo customer to be junior, got: %+v", polChen)
	}

	// Unknown-age newcomer -> unknown (must only self-refer as "我")
	polUnknown := inferCustomerAddressingPolicy("客户A", nil, []ChatMessageContext{{Role: "customer", Text: "在吗"}})
	if polUnknown.Tier != "unknown" {
		t.Fatalf("expected unknown-age customer to be unknown, got: %+v", polUnknown)
	}

	// 3) 4-in-1 quality sentinel: de-AI-ifying/concise + improper self-title + denied/fabricated studio
	extraPrompt := "平时自称“我”，对明确年纪小的客户熟络时偶尔自称“明哥”；我目前在海滨城，不在江南工作室。"
	selfTitles := extractConfiguredSeniorSelfTitles(extraPrompt, "", "老周哥")
	if len(selfTitles) != 1 || selfTitles[0] != "明哥" {
		t.Fatalf("expected dynamic self-title [明哥], got: %v", selfTitles)
	}
	selfLocs, deniedLocs := extractLocationConstraints(extraPrompt, "")
	if len(selfLocs) != 1 || selfLocs[0] != "海滨城" || len(deniedLocs) != 1 || deniedLocs[0] != "江南工作室" {
		t.Fatalf("expected selfLocs=[海滨城] deniedLocs=[江南工作室], got self=%v denied=%v", selfLocs, deniedLocs)
	}

	// 3a) Cringe dialect + bloated URL manual reply MUST be caught
	bloatedURLReply := AIReplyResult{
		ShouldReply: true,
		Segments: []string{
			"公司官网地址一直都在这摆着的，网址是 https://example.com/#profile ，你直接复制发给朋友就行。",
			"上面各种板块和介绍清清楚楚的，你让朋友自己点进去看，有啥不懂的随时叫我，搞快点把人带起来整安逸！",
		},
	}
	urlMsgs := []ChatMessageContext{{Role: "customer", Text: "发一下公司官网"}}
	if iss, hit := detectAIToneOrBloat(bloatedURLReply, urlMsgs); !hit || iss == "" {
		t.Fatalf("expected detectAIToneOrBloat to catch bloated cringe-dialect URL reply")
	}

	// 3b) Clean ultra-concise human URL reply MUST PASS with zero rewrite
	cleanURLReply := AIReplyResult{
		ShouldReply: true,
		Segments:    []string{"https://example.com", "直接发朋友看就行，不懂随时问我"},
	}
	if iss, hit := detectAIToneOrBloat(cleanURLReply, urlMsgs); hit {
		t.Fatalf("clean concise URL reply should NOT trigger bloat guard, got: %q", iss)
	}

	// 3c) Senior or unknown-age customer using configured self-title "明哥" MUST be caught;
	// addressing senior customer "老周哥" MUST NOT be caught; junior customer using "明哥" MUST PASS.
	if _, hit := detectImproperSelfTitle(AIReplyResult{ShouldReply: true, Segments: []string{"有空来找明哥喝茶"}}, polMei, selfTitles); !hit {
		t.Fatalf("expected senior customer reply with self-title 明哥 to be flagged")
	}
	if _, hit := detectImproperSelfTitle(AIReplyResult{ShouldReply: true, Segments: []string{"明哥发给你了"}}, polUnknown, selfTitles); !hit {
		t.Fatalf("expected unknown-age customer reply with self-title 明哥 to be flagged")
	}
	if iss, hit := detectImproperSelfTitle(AIReplyResult{ShouldReply: true, Segments: []string{"老周哥注意保暖，我这边随时都在"}}, polZhou, selfTitles); hit {
		t.Fatalf("addressing senior customer by their own 哥-name must NOT trigger self-title guard: %q", iss)
	}
	if iss, hit := detectImproperSelfTitle(AIReplyResult{ShouldReply: true, Segments: []string{"没问题，明哥回头帮你看看"}}, polChen, selfTitles); hit {
		t.Fatalf("junior customer reply with self-title 明哥 must be allowed: %q", iss)
	}

	// 3d) Denied or fabricated cross-customer studio invitation MUST be caught,
	// while an accurate clarification ("我不在江南工作室，目前在海滨城") MUST NOT be falsely flagged.
	if _, hit := detectHallucinatedStudioOrLocation(AIReplyResult{ShouldReply: true, Segments: []string{"等你拿奖来江南工作室，当面请你喝茶"}}, selfLocs, deniedLocs, urlMsgs); !hit {
		t.Fatalf("expected denied studio 江南工作室 to be flagged")
	}
	if _, hit := detectHallucinatedStudioOrLocation(AIReplyResult{ShouldReply: true, Segments: []string{"有空来北城工作室，当面请你吃大餐"}}, selfLocs, deniedLocs, urlMsgs); !hit {
		t.Fatalf("expected fabricated non-self studio 北城工作室 invitation to be flagged")
	}
	if iss, hit := detectHallucinatedStudioOrLocation(AIReplyResult{ShouldReply: true, Segments: []string{"我不在江南工作室，我目前在海滨城。"}}, selfLocs, deniedLocs, urlMsgs); hit {
		t.Fatalf("honest negation of denied location must NOT trigger location guard: %q", iss)
	}

	// 4) OpenAI-compatible native JSON mode (response_format: json_object) + HTTP 400 graceful downgrade
	var sawRespFmt atomic.Bool
	var oaCalls atomic.Int32
	mockOASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := oaCalls.Add(1)
		b, _ := readAllLimit(r.Body, 256*1024)
		bodyStr := string(b)
		if strings.Contains(bodyStr, `"response_format":{"type":"json_object"}`) {
			sawRespFmt.Store(true)
			if n == 1 {
				// Simulate a proxy returning HTTP 400 rejecting response_format -> must auto-downgrade!
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"response_format json_object is unsupported by this model"}}`))
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": `{"should_reply":true,"needs_human":false,"matched_profile":"官网查询","intent_summary":"要官网链接","segments":["https://example.com","发朋友看就行，不懂随时问我"],"reason":"极简直给"}`}},
			},
		})
	}))
	defer mockOASrv.Close()
	cfgOA := DefaultConfig()
	cfgOA.AIReplyPrimaryProto = "openai"
	cfgOA.AIReplyPrimaryURL = mockOASrv.URL
	cfgOA.AIReplyPrimaryModel = "mock-compat"
	cfgOA.AIReplyPrimaryKey = "sk-test"
	resOA, err := GenerateAIReply(context.Background(), cfgOA, AIReplyRequest{
		ContactName:   "测试客户",
		SplitSegments: true,
		Messages:      urlMsgs,
	})
	if err != nil || !sawRespFmt.Load() || oaCalls.Load() != 2 || len(resOA.Segments) != 2 {
		t.Fatalf("OpenAI JSON mode + 400 downgrade failed: err=%v sawRespFmt=%v calls=%d res=%+v", err, sawRespFmt.Load(), oaCalls.Load(), resOA)
	}

	// 5) Stricter JSON line firewall catches standalone braces & arbitrary key:value lines with 0 false positives
	for _, bad := range []string{
		`{`,
		`}`,
		`],`,
		`"should_reply": true,`,
		`"needs_human": false,`,
		`"reply": "你好",`,
		`"custom_flag": true,`,
		`json`,
	} {
		if !looksLikeRawAIProtocolOrJSON(bad) {
			t.Fatalf("stricter JSON firewall FAILED to block %q", bad)
		}
	}
	for _, okLine := range []string{
		`https://example.com`,
		`每天 7:30、11:50、17:50、21:30 滚动发圈`,
		`发朋友看就行，不懂随时问我`,
		`说明：提前报备即可`,
	} {
		if looksLikeRawAIProtocolOrJSON(okLine) {
			t.Fatalf("stricter JSON firewall false positive on clean chat %q", okLine)
		}
	}
}

func TestV158HardRedlinesConfigRetrievalAndPolicyContradictionSentinel(t *testing.T) {
	// 1) Config.AIReplyHardRedlines round-trip normalization
	cfg := DefaultConfig()
	cfg.AIReplyHardRedlines = "1. 没充值不能进群，必须完成充值成为正式成员后才能进群\r\n2. 平时保留底仓有锁仓，严禁说“不搞锁仓/无锁仓”，想退随时可申请退出、推荐人奖励收回\r\n3. 严禁再说“11月30日”"
	cfg.Normalize()
	if strings.Contains(cfg.AIReplyHardRedlines, "\r\n") {
		t.Fatalf("expected Normalize to convert CRLF to LF in AIReplyHardRedlines")
	}
	items := parseHardRedlineItems(cfg.AIReplyHardRedlines)
	if len(items) != 3 {
		t.Fatalf("expected 3 parsed redline items, got %d: %v", len(items), items)
	}

	// 2) Hybrid RAG retrieval hits both group-entry threshold and base-position lockup/exit rules
	archive := "# 团队沟通档案\n\n### 报销与业务底线\n\n" +
		"- **进群硬规矩**：没充值/未充值一律不能进群，必须先完成充值成为正式成员后才能进群；未充值前可发官网、看真实提现记录或约吃饭喝茶聊了解。\n\n" +
		"- **锁仓底仓与退出**：平时账户有锁仓/保留底仓，除底仓外盈利满 800 随时提现；不想做了随时可以申请退出结算本金，推荐人对应的推荐奖励按规收回。\n"

	hitsGroup := RetrieveRelevantMemoryChunks(archive, "测试客户", []ChatMessageContext{{Role: "customer", Text: "朋友还没充值，能先拉他进大群旁听看看吗"}}, 4)
	if len(hitsGroup) == 0 || !strings.Contains(hitsGroup[0].Chunk.Title, "进群") {
		t.Fatalf("expected Top-1 hit for unpaid group-entry query to be 进群 rule, got: %+v", RetrievedChunkLabels(hitsGroup))
	}
	hitsLock := RetrieveRelevantMemoryChunks(archive, "测试客户", []ChatMessageContext{{Role: "customer", Text: "平时有没有锁仓呀，不想做了怎么退出"}}, 4)
	if len(hitsLock) == 0 || !strings.Contains(hitsLock[0].Chunk.Title, "锁仓") {
		t.Fatalf("expected Top-1 hit for lockup/exit query to be 锁仓 rule, got: %+v", RetrievedChunkLabels(hitsLock))
	}

	// 3) Prompt injects top-pinned hard redlines + real current date
	req := AIReplyRequest{
		ContactName:   "测试客户",
		MemoryArchive: archive,
		HardRedlines:  cfg.AIReplyHardRedlines,
		SplitSegments: true,
		Messages:      []ChatMessageContext{{Role: "customer", Text: "平时有锁仓吗"}},
	}
	_, usrPrompt := buildReplyPrompts(req)
	for _, must := range []string{"【硬性业务红线（最高优先级", "【今日真实日期】：", "没充值/未充值一律不能进群", "平时账户有锁仓/保留底仓机制"} {
		if !strings.Contains(usrPrompt, must) {
			t.Fatalf("expected userPrompt to contain %q", must)
		}
	}

	// 4) Policy contradiction sentinel: unpaid group entry, lockup denial, and dynamic custom bans
	// 4a) Unpaid group entry violations MUST be caught
	for _, bad := range []string{
		"可以先拉你朋友进群看看氛围",
		"让你朋友先进大群旁听了解下",
		"没充值也可以进群先感受一下",
	} {
		if issues, hit := detectPolicyContradiction(AIReplyResult{ShouldReply: true, Segments: []string{bad}}, req); !hit || len(issues) == 0 {
			t.Fatalf("expected unpaid group-entry violation to be caught: %q", bad)
		}
	}
	// Compliant refusal MUST NOT trigger false positive
	if issues, hit := detectPolicyContradiction(AIReplyResult{ShouldReply: true, Segments: []string{"没充值是不能进群的，必须先充值成为正式成员才能进，未充值前发官网或看你自己真实提现记录就行"}}, req); hit {
		t.Fatalf("compliant unpaid group-entry refusal must NOT be flagged: %v", issues)
	}

	// 4b) Lockup / base-position denials MUST be caught (exact screenshot phrasing!)
	for _, bad := range []string{
		"而且提现随时自由，不搞那些虚头巴脑的锁仓套路。",
		"放心吧我们没有锁仓，随时进出。",
		"我们这边是零锁仓，不用留底仓。",
	} {
		if issues, hit := detectPolicyContradiction(AIReplyResult{ShouldReply: true, Segments: []string{bad}}, req); !hit || len(issues) == 0 {
			t.Fatalf("expected lockup denial to be caught: %q", bad)
		}
	}
	// Compliant lockup/exit explanation MUST NOT trigger false positive
	if issues, hit := detectPolicyContradiction(AIReplyResult{ShouldReply: true, Segments: []string{"平时是需要保留底仓有锁仓的，除底仓外盈利满800随时提现，不想做了随时可以申请退出结算本金，推荐人奖励按规收回"}}, req); hit {
		t.Fatalf("compliant lockup/exit explanation must NOT be flagged: %v", issues)
	}

	// 4c) Dynamic custom forbidden phrase ("严禁再说“11月30日”") MUST be caught
	if issues, hit := detectPolicyContradiction(AIReplyResult{ShouldReply: true, Segments: []string{"本月提款补贴日是11月30日，记得提前申请"}}, req); !hit || len(issues) == 0 {
		t.Fatalf("expected dynamic forbidden phrase 11月30日 to be caught")
	}

	// 5) End-to-end 1-shot silent corrective rewrite when LLM violates lockup redline on attempt #1
	var calls atomic.Int32
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		content := `{"should_reply":true,"needs_human":false,"matched_profile":"答疑","intent_summary":"问锁仓","segments":["直接把我们的底牌亮出来给他看：提现随时自由，不搞那些虚头巴脑的锁仓套路。"],"reason":"初稿"}`
		if n >= 2 {
			content = `{"should_reply":true,"needs_human":false,"matched_profile":"答疑","intent_summary":"问锁仓","segments":["平时是需要保留底仓有锁仓的，除底仓外盈利满800随时提现","如果后面不想做了，随时可以申请退出结算本金，推荐人对应的奖励按规收回就行"],"reason":"纠偏合规"}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": content}},
			},
		})
	}))
	defer mockSrv.Close()
	cfgOA := DefaultConfig()
	cfgOA.AIReplyPrimaryProto = "openai"
	cfgOA.AIReplyPrimaryURL = mockSrv.URL
	cfgOA.AIReplyPrimaryModel = "mock-policy"
	cfgOA.AIReplyPrimaryKey = "sk-test"
	resRW, err := GenerateAIReply(context.Background(), cfgOA, req)
	if err != nil || calls.Load() != 2 || !resRW.GuardRewritten {
		t.Fatalf("expected 1-shot policy contradiction rewrite (calls=2, GuardRewritten=true), got err=%v calls=%d res=%+v", err, calls.Load(), resRW)
	}
	joined := strings.Join(resRW.Segments, " ")
	if strings.Contains(joined, "不搞") || !strings.Contains(joined, "保留底仓") || !strings.Contains(joined, "收回") {
		t.Fatalf("rewritten reply did not adhere to lockup/exit redline: %s", joined)
	}
}

func TestV159QuickQASyncRetrievalAndMultimodalVisionDraftGuard(t *testing.T) {
	// 1) Config.Normalize cleans blank Quick Q&As, assigns deterministic unique IDs, and survives JSON round-trip
	cfg := DefaultConfig()
	cfg.AIReplyQuickQAs = []QuickQAItem{
		{ID: "", Question: "  留了13000现在显示资金不足怎么回事  ", Answer: "增值单参与后资金已流入市场，需等20点10分跟单结算结束后再申请提现"},
		{ID: "", Question: "  ", Answer: "空问题应被剔除"},
		{ID: "dup_id", Question: "最低提现多少", Answer: "最低提现800元"},
		{ID: "dup_id", Question: "提现手续费多少", Answer: "按页面提示规则扣除"},
	}
	cfg.Normalize()
	if len(cfg.AIReplyQuickQAs) != 3 {
		t.Fatalf("expected 3 normalized QuickQAs, got %d: %+v", len(cfg.AIReplyQuickQAs), cfg.AIReplyQuickQAs)
	}
	if cfg.AIReplyQuickQAs[0].ID == "" || cfg.AIReplyQuickQAs[1].ID == cfg.AIReplyQuickQAs[2].ID {
		t.Fatalf("expected unique non-empty QuickQA IDs, got %+v", cfg.AIReplyQuickQAs)
	}

	// 2) FormatQuickQAsMarkdown keeps Q+A atomic in a single quick_qa chunk and ranks Top-1 ahead of base archive
	baseArchive := `# 业务档案
## 常规制度
### 提现说明
- 最低申请提款金额800元，工作日按规审核到账。`
	merged := MergeMemoryWithQuickQAs(baseArchive, cfg.AIReplyQuickQAs)
	chunks := SplitMemoryArchiveChunks(merged)
	foundAtomicQA := false
	for _, ch := range chunks {
		if ch.Kind == "quick_qa" && strings.Contains(ch.Content, "资金不足") && strings.Contains(ch.Content, "20点10分") {
			foundAtomicQA = true
		}
	}
	if !foundAtomicQA {
		t.Fatalf("expected atomic quick_qa chunk containing both question and answer, chunks=%+v", chunks)
	}

	for _, q := range []string{
		"我留了13000的，现在显示资金不足，不懂了",
		"提现弹窗提示可提现金额不足，操作失败",
	} {
		hits := RetrieveRelevantMemoryChunks(merged, "张哥", []ChatMessageContext{{Role: "customer", Text: q}}, 4)
		if len(hits) == 0 || hits[0].Chunk.Kind != "quick_qa" || !strings.Contains(hits[0].Chunk.Content, "20点10分") {
			t.Fatalf("expected Top-1 quick_qa hit for %q, got %+v", q, hits)
		}
	}

	// 3) Media handling policy: up to 4 images per burst; images -> vision_explain when AIReplyAutoVisionReply=true (or draft/dry-run), yellow_only when disabled; non-image -> ALWAYS yellow_only
	imgBurst := []ChatMessageContext{
		{Role: "customer", ContentType: 6, Text: "[图片消息]", ImageURLs: []string{"https://img.example.com/1.jpg", "https://img.example.com/2.jpg", "https://img.example.com/3.jpg", "https://img.example.com/4.jpg", "https://img.example.com/5.jpg"}},
	}
	hasImg, hasNonImg, urls := classifyMediaBurst(imgBurst)
	if !hasImg || hasNonImg || len(urls) != 4 || urls[0] != "https://img.example.com/2.jpg" || urls[3] != "https://img.example.com/5.jpg" {
		t.Fatalf("expected latest 4 image URLs, got hasImg=%v hasNonImg=%v urls=%v", hasImg, hasNonImg, urls)
	}

	draftCfg := DefaultConfig()
	draftCfg.AIReplyMode = "draft"
	draftCfg.AIReplyAlertOnMedia = true
	autoCfg := DefaultConfig()
	autoCfg.AIReplyMode = "auto"
	autoCfg.AIReplyAlertOnMedia = true
	autoCfg.AIReplyAutoVisionReply = true
	autoNoVisionCfg := autoCfg
	autoNoVisionCfg.AIReplyAutoVisionReply = false

	if pol := decideMediaHandlingPolicy(draftCfg, false, []string{"图片"}, true, false); pol != "vision_explain" {
		t.Fatalf("draft mode image should use vision_explain, got %q", pol)
	}
	if pol := decideMediaHandlingPolicy(autoCfg, false, []string{"图片"}, true, false); pol != "vision_explain" {
		t.Fatalf("full-auto mode image with AIReplyAutoVisionReply=true should use vision_explain, got %q", pol)
	}
	if pol := decideMediaHandlingPolicy(autoNoVisionCfg, false, []string{"图片"}, true, false); pol != "yellow_only" {
		t.Fatalf("full-auto mode image with AIReplyAutoVisionReply=false MUST stay yellow_only, got %q", pol)
	}
	if pol := decideMediaHandlingPolicy(draftCfg, false, []string{"语音"}, false, true); pol != "yellow_only" {
		t.Fatalf("voice message in draft mode MUST stay yellow_only, got %q", pol)
	}
	if pol := decideMediaHandlingPolicy(draftCfg, false, []string{"图片", "语音"}, true, true); pol != "yellow_only" {
		t.Fatalf("mixed image+voice burst MUST stay yellow_only, got %q", pol)
	}
	if pol := decideMediaHandlingPolicy(autoNoVisionCfg, true, []string{"图片"}, true, false); pol != "vision_explain" {
		t.Fatalf("dry-run preview on image should allow vision_explain (never sends), got %q", pol)
	}

	// 4) captureChatImagesAsBase64 handles inline data URI + Go HTTP fallback and rejects non-image HTML
	// Minimal valid 1x1 PNG bytes
	tinyPNG := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xDE, 0x00, 0x00, 0x00, 0x0C, 0x49, 0x44, 0x41,
		0x54, 0x08, 0xD7, 0x63, 0xF8, 0xCF, 0xC0, 0x00,
		0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xDD, 0x8D,
		0xB0, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4E,
		0x44, 0xAE, 0x42, 0x60, 0x82,
	}
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok.png" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(tinyPNG)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>not an image</html>"))
	}))
	defer imgSrv.Close()

	captured := captureChatImagesAsBase64(nil, []string{imgSrv.URL + "/ok.png", imgSrv.URL + "/bad.html"}, 2)
	if len(captured) != 1 || captured[0].MimeType != "image/png" || captured[0].DataBase64 == "" {
		t.Fatalf("expected 1 valid PNG captured via HTTP fallback, got %+v", captured)
	}

	// 5) Gemini multimodal payload sends inline_data alongside responseMimeType=application/json + image-only QuickQA cross-reference
	var geminiSawInlineData bool
	var geminiSawQuickQACrossRef bool
	gemSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Contents []struct {
				Parts []struct {
					Text       string `json:"text"`
					InlineData *struct {
						MimeType string `json:"mime_type"`
						Data     string `json:"data"`
					} `json:"inline_data"`
				} `json:"parts"`
			} `json:"contents"`
			GenerationConfig map[string]any `json:"generationConfig"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.GenerationConfig["responseMimeType"] != "application/json" {
			t.Errorf("expected Gemini responseMimeType=application/json")
		}
		if len(body.Contents) > 0 {
			for _, p := range body.Contents[0].Parts {
				if p.InlineData != nil && p.InlineData.MimeType == "image/png" && p.InlineData.Data == captured[0].DataBase64 {
					geminiSawInlineData = true
				}
				if strings.Contains(p.Text, "快捷标准 Q&A 对照参考") && strings.Contains(p.Text, "20点10分") {
					geminiSawQuickQACrossRef = true
				}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{
				{
					"content": map[string]any{
						"parts": []map[string]string{
							{"text": `{"should_reply":true,"needs_human":false,"matched_profile":"快捷标准 Q&A","intent_summary":"截图提示可提现金额不足","segments":["增值单参与后资金流入市场了，要等20点10分跟单结算结束再去申请提现"],"reason":"识图命中快捷Q&A"}`},
						},
					},
				},
			},
		})
	}))
	defer gemSrv.Close()

	cfgGem := DefaultConfig()
	cfgGem.AIReplyPrimaryProto = "gemini"
	cfgGem.AIReplyPrimaryURL = gemSrv.URL
	cfgGem.AIReplyPrimaryModel = "gemini-flash-lite-latest"
	cfgGem.AIReplyPrimaryKey = "test-gem-key"
	resGem, err := GenerateAIReply(context.Background(), cfgGem, AIReplyRequest{
		ContactName:   "张哥",
		Messages:      []ChatMessageContext{{Role: "customer", ContentType: 6, Text: "[图片消息]"}},
		Images:        captured,
		MemoryArchive: baseArchive,
		QuickQAs:      cfg.AIReplyQuickQAs,
		SplitSegments: true,
	})
	if err != nil {
		t.Fatalf("Gemini multimodal GenerateAIReply failed: %v", err)
	}
	if !geminiSawInlineData || !geminiSawQuickQACrossRef {
		t.Fatalf("expected Gemini inline_data=%v and QuickQA image-only cross-ref=%v", geminiSawInlineData, geminiSawQuickQACrossRef)
	}
	if !resGem.ShouldReply || resGem.NeedsHuman || len(resGem.Segments) == 0 || !strings.Contains(resGem.Segments[0], "20点10分") {
		t.Fatalf("unexpected Gemini multimodal result: %+v", resGem)
	}

	// 6) OpenAI-compatible vision payload + HTTP 400 text-only graceful downgrade
	var oaCalls atomic.Int32
	var oaSawImageURL bool
	var oaSawTextDowngrade bool
	oaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oaCalls.Add(1)
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		hasImgArr := false
		for _, m := range body.Messages {
			if m.Role != "user" {
				continue
			}
			switch v := m.Content.(type) {
			case []any:
				oaSawImageURL = true
				hasImgArr = true
			case string:
				if strings.Contains(v, "资金不足") {
					oaSawTextDowngrade = true
				}
			}
		}
		if hasImgArr {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"This model does not support image_url multimodal content"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": `{"should_reply":true,"needs_human":false,"matched_profile":"快捷标准 Q&A","intent_summary":"提现显示资金不足","segments":["增值单参与后资金已流入市场，20点10分结算结束后再申请提现就行"],"reason":"降级纯文本命中Q&A"}`}},
			},
		})
	}))
	defer oaSrv.Close()

	cfgOA := DefaultConfig()
	cfgOA.AIReplyPrimaryProto = "openai"
	cfgOA.AIReplyPrimaryURL = oaSrv.URL
	cfgOA.AIReplyPrimaryModel = "text-only-mock"
	cfgOA.AIReplyPrimaryKey = "sk-test"
	resOA, err := GenerateAIReply(context.Background(), cfgOA, AIReplyRequest{
		ContactName:   "张哥",
		Messages:      []ChatMessageContext{{Role: "customer", ContentType: 8, Text: "我留了13000现在显示资金不足"}},
		Images:        captured,
		MemoryArchive: baseArchive,
		QuickQAs:      cfg.AIReplyQuickQAs,
		SplitSegments: true,
	})
	if err != nil {
		t.Fatalf("OpenAI multimodal HTTP 400 downgrade failed: %v", err)
	}
	if !oaSawImageURL || !oaSawTextDowngrade || oaCalls.Load() < 2 {
		t.Fatalf("expected OpenAI vision attempt + text-only HTTP 400 downgrade (calls=%d, img=%v, text=%v)", oaCalls.Load(), oaSawImageURL, oaSawTextDowngrade)
	}
	if len(resOA.Segments) == 0 || !strings.Contains(resOA.Segments[0], "20点10分") {
		t.Fatalf("unexpected OpenAI downgraded reply: %+v", resOA)
	}
	if resOA.VisionUsed || !resOA.VisionDowngraded {
		t.Fatalf("text-only HTTP 400 fallback MUST honestly report VisionUsed=false, VisionDowngraded=true; got %+v", resOA)
	}
}

func TestV1510TioIMResServerVisionExtractionAndSmartRouting(t *testing.T) {
	// 1) Smart same-key vision model routing
	if m := resolveVisionModelForChannel(LLMChannelConfig{Proto: "openai", BaseURL: "https://open.bigmodel.cn/api/paas/v4", Model: "glm-4-flash"}); m != "glm-4v-flash" {
		t.Fatalf("expected Zhipu glm-4-flash -> glm-4v-flash, got %q", m)
	}
	if m := resolveVisionModelForChannel(LLMChannelConfig{Proto: "openai", BaseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1", Model: "qwen-plus"}); m != "qwen-vl-plus" {
		t.Fatalf("expected DashScope qwen-plus -> qwen-vl-plus, got %q", m)
	}
	if m := resolveVisionModelForChannel(LLMChannelConfig{Proto: "openai", BaseURL: "https://api.siliconflow.cn/v1", Model: "Qwen/Qwen2.5-7B-Instruct"}); m != "Qwen/Qwen2.5-VL-7B-Instruct" {
		t.Fatalf("expected SiliconFlow Qwen2.5-7B -> Qwen2.5-VL-7B, got %q", m)
	}
	if m := resolveVisionModelForChannel(LLMChannelConfig{Proto: "openai", BaseURL: "https://open.bigmodel.cn/api/paas/v4", Model: "glm-4-flash", VisionModel: "custom-vl-pro"}); m != "custom-vl-pro" {
		t.Fatalf("expected explicit VisionModel override to win, got %q", m)
	}

	// 2) HTTP 400 retry order: vision model rejecting response_format=json_object MUST drop forceJSON FIRST while KEEPING images!
	var reqCount atomic.Int32
	var secondKeptImage bool
	var secondDroppedRespFmt bool
	visionJSONErrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		_, hasRespFmt := payload["response_format"]
		hasImagePart := false
		if msgs, ok := payload["messages"].([]any); ok {
			for _, rawM := range msgs {
				if m, ok := rawM.(map[string]any); ok && m["role"] == "user" {
					if arr, ok := m["content"].([]any); ok {
						for _, p := range arr {
							if pm, ok := p.(map[string]any); ok && pm["type"] == "image_url" {
								hasImagePart = true
							}
						}
					}
				}
			}
		}
		if n == 1 {
			if !hasRespFmt || !hasImagePart {
				t.Errorf("attempt 1 expected response_format + image_url, got respFmt=%v img=%v", hasRespFmt, hasImagePart)
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"response_format json_object is unsupported with image_url"}}`))
			return
		}
		secondKeptImage = hasImagePart
		secondDroppedRespFmt = !hasRespFmt
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{"content": `{"should_reply":true,"needs_human":false,"matched_profile":"识图","intent_summary":"截图报错","segments":["截图看到了，等20点10分跟单结算完就能提现"],"reason":"视觉模型保留图片重试成功"}`}},
			},
		})
	}))
	defer visionJSONErrSrv.Close()

	cfgVis := DefaultConfig()
	cfgVis.AIReplyPrimaryProto = "openai"
	cfgVis.AIReplyPrimaryURL = visionJSONErrSrv.URL
	cfgVis.AIReplyPrimaryModel = "glm-4v-flash"
	cfgVis.AIReplyPrimaryKey = "sk-vision-test"
	resVis, err := GenerateAIReply(context.Background(), cfgVis, AIReplyRequest{
		ContactName:   "张哥",
		Messages:      []ChatMessageContext{{Role: "customer", ContentType: 6, Text: "[图片消息]"}},
		Images:        []AIImageAttachment{{MimeType: "image/png", DataBase64: "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR42mP8z8AAAAMBAQAY3Y2wAAAAAElFTkSuQmCC"}},
		SplitSegments: true,
	})
	if err != nil {
		t.Fatalf("expected vision model to succeed after dropping forceJSON while keeping image, err=%v", err)
	}
	if !secondKeptImage || !secondDroppedRespFmt || !resVis.VisionUsed || resVis.VisionDowngraded {
		t.Fatalf("expected attempt 2 to keep image & drop response_format (keptImg=%v droppedFmt=%v VisionUsed=%v Downgraded=%v)",
			secondKeptImage, secondDroppedRespFmt, resVis.VisionUsed, resVis.VisionDowngraded)
	}

	// 3) Real headless Chrome reproduction of exact Tio-IM res_server + ws.imgList + m.bodyData + ct=8 fileList + ct=15 + v-lazy placeholder trap
	var pngBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 180, 120))
	for y := 0; y < 120; y++ {
		for x := 0; x < 180; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 200, A: 255})
		}
	}
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("encode test png failed: %v", err)
	}
	pngBytes := pngBuf.Bytes()

	// Cross-origin res_server CDN (wildcard ACAO without Allow-Credentials -> credentials:'include' fails CORS, credentials:'omit' / Go Referer succeeds!)
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	}))
	defer cdnSrv.Close()

	imHTML := fmt.Sprintf(`<!doctype html><html><body>
<div id="app"></div>
<div id="tioim-chat-list"><div class="chat-col active" data-id="chat_vis_1"><span class="chat-name">张哥-测试</span></div></div>
<ul id="msgcontainer">
  <li class="msg-col msg-left-col" mid="m_img6" data-ct="6">
    <div class="msg-bot"><div class="imgcol"><img id="copyImgm_img6" lazy="loading" src="data:image/png;base64,iVBORw0KGgo=" /></div></div>
  </li>
  <li class="msg-col msg-left-col" mid="m_mix8" data-ct="8">
    <div class="msg-bot"><div class="imgcol"><img lazy="loading" src="/static/img/placeholder.png" /></div><div class="text">帮看下报错</div></div>
  </li>
  <li class="msg-col msg-left-col" mid="m_img15" data-ct="15">
    <div class="msg-bot"><div class="imgcol"><img lazy="loading" src="/static/img/loading.gif" /></div></div>
  </li>
</ul>
<script>
sessionStorage.setItem('tiocomconfig', JSON.stringify({ res_server: %q }));
document.getElementById('app').__vue__ = {
  $store: {
    state: {
      User: { currUid: 'self_1' },
      Ws: {
        chatOn: 'chat_vis_1',
        chatInfo: { name: '张哥-测试' },
        imgList: [
          { mid: 'm_img6', imgsrc: %q }
        ],
        MessageList: [
          {
            mid: 'm_img6', type: 2, uid: 'cust_1', ct: 6,
            c: JSON.stringify({ url: '/wx/upload/hd_err.png', coverurl: '/wx/upload/thumb_small.png' }),
            bodyData: { url: '/wx/upload/hd_err.png', coverurl: %q },
            t: '19:30'
          },
          {
            mid: 'm_mix8', type: 2, uid: 'cust_1', ct: 8,
            c: JSON.stringify({ text: '帮看下报错', fileList: [{ fps: 30, url: '/wx/upload/clip.mp4' }, { url: '/wx/upload/mixed_img.png' }] }),
            bodyData: {
              text: '帮看下报错',
              fileList: [
                { fps: 30, url: %q, coverurl: %q },
                { url: %q, imgsrc: %q, coverurl: %q }
              ]
            },
            t: '19:31'
          },
          {
            mid: 'm_img15', type: 2, uid: 'cust_1', ct: 15,
            c: JSON.stringify({ url: '/wx/upload/ct15_img.png' }),
            bodyData: { url: '/wx/upload/ct15_img.png' },
            t: '19:32'
          }
        ]
      }
    }
  }
};
</script>
</body></html>`,
		cdnSrv.URL,
		cdnSrv.URL+"/wx/upload/hd_err.png",
		cdnSrv.URL+"/wx/upload/thumb_small.png",
		cdnSrv.URL+"/wx/upload/clip.mp4",
		cdnSrv.URL+"/wx/upload/clip_cover.png",
		cdnSrv.URL+"/wx/upload/mixed_img.png",
		cdnSrv.URL+"/wx/upload/mixed_img.png",
		cdnSrv.URL+"/wx/upload/mixed_thumb.png",
	)
	imSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(imHTML))
	}))
	defer imSrv.Close()

	appDir := t.TempDir()
	bot := NewBot(appDir, false)
	defer bot.CloseBrowser()
	cfgB := DefaultConfig()
	cfgB.URL = imSrv.URL
	browserCtx, _, err := bot.ensureBrowser(cfgB, false)
	if err != nil {
		t.Fatalf("ensureBrowser failed: %v", err)
	}
	navCtx, cancel := context.WithTimeout(browserCtx, 10*time.Second)
	defer cancel()
	if _, err := chromedp.Run(navCtx, chromedp.Navigate(imSrv.URL)); err != nil {
		t.Fatalf("navigate failed: %v", err)
	}
	if _, err := chromedp.Run(navCtx, chromedp.WaitReady("#msgcontainer")); err != nil {
		t.Fatalf("wait msgcontainer failed: %v", err)
	}

	scraped, err := scrapeActiveChatMessages(browserCtx, 20)
	if err != nil {
		t.Fatalf("scrapeActiveChatMessages failed: %v", err)
	}
	if len(scraped.Messages) != 3 {
		t.Fatalf("expected 3 scraped messages, got %d: %+v", len(scraped.Messages), scraped.Messages)
	}
	// Verify ct=6 picked HD ws.imgList URL (NOT placeholder data-URI, NOT thumb_small!)
	if len(scraped.Messages[0].ImageURLs) != 1 || scraped.Messages[0].ImageURLs[0] != cdnSrv.URL+"/wx/upload/hd_err.png" {
		t.Fatalf("ct=6 expected HD ws.imgList URL %s, got %+v", cdnSrv.URL+"/wx/upload/hd_err.png", scraped.Messages[0].ImageURLs)
	}
	// Verify ct=8 picked fileList image (skipping fps video!) and extracted bodyData.text
	if len(scraped.Messages[1].ImageURLs) != 1 || scraped.Messages[1].ImageURLs[0] != cdnSrv.URL+"/wx/upload/mixed_img.png" || !strings.Contains(scraped.Messages[1].Text, "帮看下报错") {
		t.Fatalf("ct=8 expected fileList image + caption text, got msg=%+v", scraped.Messages[1])
	}
	// Verify ct=15 resolved relative /wx/upload/ct15_img.png via tiocomconfig.res_server (NOT imSrv.URL 404!)
	if len(scraped.Messages[2].ImageURLs) != 1 || scraped.Messages[2].ImageURLs[0] != cdnSrv.URL+"/wx/upload/ct15_img.png" {
		t.Fatalf("ct=15 expected res_server URL %s, got %+v", cdnSrv.URL+"/wx/upload/ct15_img.png", scraped.Messages[2].ImageURLs)
	}

	// Capture all 3 images via 4-tier zero-CORS pipeline inside live Chrome (v1.7.0 cap=4)
	burst, _, mediaTypes := extractLatestCustomerBurst(scraped.Messages)
	hasImg, hasNonImg, urls := classifyMediaBurst(burst)
	if !hasImg || hasNonImg || len(urls) != 3 || len(mediaTypes) < 2 {
		t.Fatalf("unexpected burst classification: hasImg=%v hasNonImg=%v urls=%v mediaTypes=%v", hasImg, hasNonImg, urls, mediaTypes)
	}
	atts := captureChatImagesWithMids(browserCtx, urls, extractBurstImageMids(burst), imSrv.URL, 4)
	if len(atts) != 3 {
		t.Fatalf("expected 3 real captured images from cross-origin res_server CDN, got %d: %+v", len(atts), atts)
	}
	for i, a := range atts {
		if a.DataBase64 == "" || a.Width != 180 || a.Height != 120 {
			t.Fatalf("captured image #%d invalid dimensions/data: w=%d h=%d method=%s", i, a.Width, a.Height, a.CaptureMethod)
		}
	}
}

func TestV160ProactiveFollowUpRadarLedgerAndPacing(t *testing.T) {
	// 1. Active window & normalization checks
	if got := normalizeFollowUpWindow("9:30～21:30"); got != "09:30-21:30" {
		t.Fatalf("expected normalized 09:30-21:30, got %q", got)
	}
	if got := normalizeFollowUpWindow("bad-window"); got != "09:30-21:30" {
		t.Fatalf("expected fallback 09:30-21:30, got %q", got)
	}
	loc := chinaLocation()
	if isWithinActiveWindow("09:30-21:30", time.Date(2026, 12, 2, 3, 0, 0, 0, loc)) {
		t.Fatal("03:00 should be blocked by 09:30-21:30 window")
	}
	if isWithinActiveWindow("09:30-21:30", time.Date(2026, 12, 2, 22, 0, 0, 0, loc)) {
		t.Fatal("22:00 should be blocked by 09:30-21:30 window")
	}
	if !isWithinActiveWindow("09:30-21:30", time.Date(2026, 12, 2, 14, 30, 0, 0, loc)) {
		t.Fatal("14:30 should be allowed by 09:30-21:30 window")
	}

	// 2. Candidate filtering, anti-harassment ledger, cooldown, consecutive cap & customer reply reset
	appDir := t.TempDir()
	store := NewFollowUpStore(appDir)
	now := time.Date(2026, 12, 2, 14, 30, 0, 0, loc)

	// Mark chat_cooldown as sent 2 days ago (within 5d cooldown)
	store.RecordFollowUpSent("chat_cooldown", "VIP-冷却客户", now.Add(-48*time.Hour))
	// Mark chat_stopped as sent 2 times (6d and 12d ago -> outside cooldown, but consecutive_unanswered==2 -> auto-stopped!)
	store.RecordFollowUpSent("chat_stopped", "VIP-停追客户", now.Add(-12*24*time.Hour))
	store.RecordFollowUpSent("chat_stopped", "VIP-停追客户", now.Add(-6*24*time.Hour))
	// Mark chat_dnd as permanent DND
	store.SetDoNotDisturb("chat_dnd", "VIP-免打扰客户", true)

	archive := "## 客户档案\n### 林梅（年长退休姐姐）\n沟通偏好：温和有礼，爱聊养生。\n"
	cfg := DefaultConfig()
	cfg.AIReplyKeywords = "VIP"
	cfg.AIReplyFollowUpSilenceDays = 3
	cfg.AIReplyFollowUpCooldownDays = 5
	cfg.AIReplyFollowUpMaxConsecutive = 2
	cfg.Normalize()

	scanRes := chatListScanResult{
		CurrUID: "self_uid",
		Items: []UnreadChatItem{
			// Eligible #1: customer spoke last 4.5d ago + matches VIP archive -> Top-1
			{ID: "chat_vip", Name: "VIP-林梅姐", ChatMode: 1, NotReadCount: 0, LastMsgID: "m1", LastMsgUID: "u_vip", MsgResume: "下周复查完再跟你说", SendTime: now.Add(-108 * time.Hour).Format("2006-01-02 15:04:05")},
			// Eligible #2: self spoke last 3.5d ago, peer read (toreadflag=1)
			{ID: "chat_read", Name: "VIP-陈先生", ChatMode: 1, NotReadCount: 0, LastMsgID: "m2", LastMsgUID: "self_uid", MsgResume: "好勒有空再聊", SendTime: now.Add(-84 * time.Hour).Format("2006-01-02 15:04:05"), ToReadFlag: 1},
			// Skip: only silent 1.2d (< 3d)
			{ID: "chat_fresh", Name: "VIP-刚聊完", ChatMode: 1, NotReadCount: 0, LastMsgID: "m3", LastMsgUID: "u_fresh", MsgResume: "好的", SendTime: now.Add(-28 * time.Hour).Format("2006-01-02 15:04:05")},
			// Skip: has active red dot (NotReadCount > 0)
			{ID: "chat_reddot", Name: "VIP-有红点", ChatMode: 1, NotReadCount: 2, LastMsgID: "m4", LastMsgUID: "u_rd", MsgResume: "在吗", SendTime: now.Add(-96 * time.Hour).Format("2006-01-02 15:04:05")},
			// Skip: inside 5d cooldown
			{ID: "chat_cooldown", Name: "VIP-冷却客户", ChatMode: 1, NotReadCount: 0, LastMsgID: "m5", LastMsgUID: "self_uid", MsgResume: "嗯", SendTime: now.Add(-96 * time.Hour).Format("2006-01-02 15:04:05")},
			// Skip: consecutive unanswered == 2
			{ID: "chat_stopped", Name: "VIP-停追客户", ChatMode: 1, NotReadCount: 0, LastMsgID: "m6", LastMsgUID: "self_uid", MsgResume: "嗯", SendTime: now.Add(-144 * time.Hour).Format("2006-01-02 15:04:05")},
			// Skip: permanent DND
			{ID: "chat_dnd", Name: "VIP-免打扰客户", ChatMode: 1, NotReadCount: 0, LastMsgID: "m7", LastMsgUID: "u_dnd", MsgResume: "好", SendTime: now.Add(-120 * time.Hour).Format("2006-01-02 15:04:05")},
			// Skip: already has active draft in queue
			{ID: "chat_active_draft", Name: "VIP-已有草稿", ChatMode: 1, NotReadCount: 0, LastMsgID: "m8", LastMsgUID: "u_ad", MsgResume: "好", SendTime: now.Add(-120 * time.Hour).Format("2006-01-02 15:04:05")},
		},
	}

	cands := BuildFollowUpCandidates(scanRes, cfg, store, archive, map[string]bool{"chat_active_draft": true}, now)
	if len(cands) != 2 {
		t.Fatalf("expected exactly 2 eligible follow-up candidates, got %d: %+v", len(cands), cands)
	}
	if cands[0].ChatID != "chat_vip" || !cands[0].ArchiveMatched || cands[0].LastSpeaker != "customer" {
		t.Fatalf("expected chat_vip ranked #1 with archive match, got %+v", cands[0])
	}
	if cands[1].ChatID != "chat_read" || cands[1].PeerReadFlag != 1 {
		t.Fatalf("expected chat_read ranked #2 with PeerReadFlag=1, got %+v", cands[1])
	}

	// Verify customer reply resets consecutive unanswered counter back to 0!
	if !store.RecordCustomerActivity("chat_stopped", "VIP-停追客户", "m_new_reply") {
		t.Fatal("expected RecordCustomerActivity to reset stopped contact")
	}
	stAfter, _ := store.GetContact("chat_stopped")
	if stAfter.ConsecutiveUnanswered != 0 {
		t.Fatalf("expected ConsecutiveUnanswered=0 after customer reply, got %d", stAfter.ConsecutiveUnanswered)
	}
	candsAfterReset := BuildFollowUpCandidates(scanRes, cfg, store, archive, map[string]bool{"chat_active_draft": true}, now)
	if len(candsAfterReset) != 3 {
		t.Fatalf("expected 3 eligible candidates after chat_stopped replied & reset, got %d", len(candsAfterReset))
	}

	// Verify daily counter rolls over cleanly on next day
	todayCnt := store.DailySentCount(now)
	store.RecordFollowUpSent("chat_vip", "VIP-林梅姐", now)
	if store.DailySentCount(now) != todayCnt+1 {
		t.Fatalf("expected daily count increment to %d, got %d", todayCnt+1, store.DailySentCount(now))
	}
	if store.DailySentCount(now.Add(24*time.Hour)) != 0 {
		t.Fatalf("expected daily count rollover to 0 on next day, got %d", store.DailySentCount(now.Add(24*time.Hour)))
	}

	// Verify ExportSyncZip + ImportSyncData round-trip preserves autoreply_followup_state.json
	var zipBuf bytes.Buffer
	if err := ExportSyncZip(&zipBuf, appDir, cfg); err != nil {
		t.Fatalf("ExportSyncZip failed: %v", err)
	}
	restoredDir := t.TempDir()
	if _, _, err := ImportSyncData(restoredDir, zipBuf.Bytes(), DefaultConfig()); err != nil {
		t.Fatalf("ImportSyncData failed: %v", err)
	}
	restoredStore := NewFollowUpStore(restoredDir)
	if dndSt, ok := restoredStore.GetContact("chat_dnd"); !ok || !dndSt.DoNotDisturb {
		t.Fatalf("expected DND contact preserved after sync zip round-trip, got ok=%v st=%+v", ok, dndSt)
	}

	// 3. Follow-Up Prompt & Quality Sentinel checks
	fuReq := AIReplyRequest{
		ContactName:        "VIP-林梅姐",
		Messages:           []ChatMessageContext{{Role: "customer", Text: "下周复查完再跟你说"}},
		MemoryArchive:      archive,
		IsFollowUp:         true,
		FollowUpSilentDays: 4.5,
		FollowUpHook:       "顺口关心复查进展",
		SplitSegments:      true,
	}
	_, usrPrompt, _, ret := buildReplyPromptsDetailed(fuReq)
	if !strings.Contains(usrPrompt, "主动回访静默客户") || !strings.Contains(usrPrompt, "顺口关心复查进展") {
		t.Fatalf("expected proactive follow-up prompt directives & hook, got: %s", usrPrompt)
	}
	policy := inferCustomerAddressingPolicy(fuReq.ContactName, ret, fuReq.Messages)
	badFU := AIReplyResult{ShouldReply: true, Segments: []string{"好久不见最近怎么样，赶紧充值吧！"}}
	if issues, hit := detectReplyQualityIssues(badFU, fuReq, ret, policy); !hit || len(issues) == 0 {
		t.Fatal("expected quality sentinel to catch spam opener & pushy recharge in follow-up")
	}
	goodFU := AIReplyResult{ShouldReply: true, Segments: []string{"林姐，上次说去复查，这几天都顺利吧？"}}
	if issues, hit := detectReplyQualityIssues(goodFU, fuReq, ret, policy); hit {
		t.Fatalf("expected crisp warm follow-up to pass quality sentinel, got issues: %v", issues)
	}

	// 4. Real headless Chrome E2E: scanChatListFromBrowser(sendtime/toreadflag) -> GenerateFollowUpDrafts -> ConfirmSendDraft -> ledger persisted
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"should_reply\":true,\"needs_human\":false,\"matched_profile\":\"林梅\",\"intent_summary\":\"关心复查近况\",\"segments\":[\"林姐，上次说去复查，这几天都挺顺利吧？\"],\"reason\":\"自然接上次话茬轻关怀\"}"}}]}`))
	}))
	defer llmSrv.Close()

	silentTS := followUpNow().Add(-96 * time.Hour).Format("2006-01-02 15:04:05")
	imSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><body>
<div id="app"></div>
<div id="tioim-chat-list">
  <div class="chat-col" data-chat-id="c_fu_1" data-chatmode="1" data-sendtime="%s" data-toreadflag="1">
    <span class="chat-name">VIP-林梅姐</span>
    <span class="chat-last-msg">下周复查完再跟你说</span>
  </div>
</div>
<div id="msgcontainer">
  <li class="msg-col msg-left-col" data-mid="m100">下周复查完再跟你说</li>
</div>
<div id="chat-editor" contenteditable="true" style="width:200px;height:40px;border:1px solid #ccc;"></div>
<div class="chat-send-bot"><button class="primarybtn" id="sendBtn" onclick="window.__sentMsgs.push(document.getElementById('chat-editor').innerText.trim()); document.getElementById('chat-editor').innerText='';">发送</button></div>
<script>
window.__sentMsgs = [];
const wsState = {
  chatOn: '',
  chatList: [{
    id: 'c_fu_1', name: 'VIP-林梅姐', chatmode: 1, notreadcount: 0,
    lastmsgid: 'm100', lastmsguid: 'u_cust', msgresume: '下周复查完再跟你说',
    sendtime: %q, toreadflag: 1
  }],
  MessageList: [{
    mid: 'm100', uid: 'u_cust', type: 2, ct: 1, c: '下周复查完再跟你说', t: %q
  }]
};
document.querySelector('#app').__vue__ = {
  $store: { state: { User: { currUid: 'self_uid' }, Ws: wsState } },
  $children: [{
    chatList: wsState.chatList,
    chatColClick(item) { wsState.chatOn = item.id; }
  }]
};
</script></body></html>`, silentTS, silentTS, silentTS)
	}))
	defer imSrv.Close()

	e2eDir := t.TempDir()
	e2eBot := NewBot(e2eDir, false)
	defer e2eBot.CloseBrowser()

	e2eCfg := DefaultConfig()
	e2eCfg.URL = imSrv.URL
	e2eCfg.AIReplyKeywords = "VIP"
	e2eCfg.AIReplyExitChatAfterReply = false
	e2eCfg.AIReplyPrimaryProto = "openai"
	e2eCfg.AIReplyPrimaryURL = llmSrv.URL
	e2eCfg.AIReplyPrimaryModel = "mock-fu-model"
	e2eCfg.AIReplyPrimaryKey = "sk-test-fu"
	e2eCfg.Normalize()

	browserCtx, _, err := e2eBot.ensureBrowser(e2eCfg, false)
	if err != nil {
		t.Skipf("skipping live Chrome follow-up E2E (Chrome unavailable): %v", err)
	}
	navCtx, cancel := context.WithTimeout(browserCtx, 10*time.Second)
	defer cancel()
	if _, err := chromedp.Run(navCtx, chromedp.Navigate(imSrv.URL)); err != nil {
		t.Fatalf("navigate failed: %v", err)
	}
	if _, err := chromedp.Run(navCtx, chromedp.WaitReady("#tioim-chat-list")); err != nil {
		t.Fatalf("wait chat list failed: %v", err)
	}

	fuSnap, err := e2eBot.AutoReply.ScanFollowUpCandidates(context.Background(), e2eCfg)
	if err != nil {
		t.Fatalf("ScanFollowUpCandidates failed: %v", err)
	}
	if len(fuSnap.Candidates) != 1 || fuSnap.Candidates[0].ChatID != "c_fu_1" || fuSnap.Candidates[0].PeerReadFlag != 1 {
		t.Fatalf("expected 1 silent candidate c_fu_1 with PeerReadFlag=1, got %+v", fuSnap.Candidates)
	}

	drafts, _, err := e2eBot.AutoReply.GenerateFollowUpDrafts(context.Background(), e2eCfg, []string{"c_fu_1"}, "")
	if err != nil || len(drafts) != 1 {
		t.Fatalf("GenerateFollowUpDrafts failed: err=%v drafts=%+v", err, drafts)
	}
	if !drafts[0].IsFollowUp || drafts[0].Status != "needs_review" || len(drafts[0].Segments) == 0 {
		t.Fatalf("unexpected follow-up draft: %+v", drafts[0])
	}

	sentItem, err := e2eBot.AutoReply.ConfirmSendDraft(context.Background(), e2eCfg, drafts[0].ID, "")
	if err != nil || sentItem.Status != "sent" {
		t.Fatalf("ConfirmSendDraft failed: err=%v item=%+v", err, sentItem)
	}
	// Verify message actually sent in browser & ledger persisted on disk!
	chkCtx, chkCancel := context.WithTimeout(browserCtx, 5*time.Second)
	sentInDOM, _ := chromedp.Run(chkCtx, chromedp.Evaluate[[]string](`window.__sentMsgs`))
	chkCancel()
	if len(sentInDOM) != 1 || !strings.Contains(sentInDOM[0], "林姐") {
		t.Fatalf("expected follow-up message sent into IM DOM, got %+v", sentInDOM)
	}
	persistedStore := NewFollowUpStore(e2eDir)
	stSaved, ok := persistedStore.GetContact("c_fu_1")
	if !ok || stSaved.ConsecutiveUnanswered != 1 || persistedStore.DailySentCount(followUpNow()) != 1 {
		t.Fatalf("expected persisted follow-up state (unanswered=1, daily=1), got ok=%v st=%+v daily=%d",
			ok, stSaved, persistedStore.DailySentCount(followUpNow()))
	}
}

func makeTestPNGBytes(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8((x * 3) % 255), G: uint8((y * 5) % 255), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func TestV170AutoVisionExplainFullAutoAndMultiImage(t *testing.T) {
	// 1. ParseAIReplyOutput: image_category + vision_summary & hard financial_verify escalation
	okParsed := ParseAIReplyOutput(`{"should_reply":true,"needs_human":false,"image_category":"explain","vision_summary":"修改登录密码三步教程：我的->安全中心->输入密码确认","matched_profile":"未匹配","intent_summary":"咨询如何改密码","segments":["按图上 3 步来就行：点首页右下角我的，进安全中心点修改登录密码","依次填当前密码、新密码和确认密码点确认就好"],"reason":"读取教程图步骤"}`, true)
	if !okParsed.ShouldReply || okParsed.NeedsHuman || okParsed.ImageCategory != "explain" || !strings.Contains(okParsed.VisionSummary, "修改登录密码") {
		t.Fatalf("unexpected explain parse result: %+v", okParsed)
	}
	finParsed := ParseAIReplyOutput(`{"should_reply":true,"needs_human":false,"image_category":"financial_verify","vision_summary":"银行转账回执 5000 元","segments":["已收到"],"reason":"需核账"}`, true)
	if finParsed.ShouldReply || !finParsed.NeedsHuman || len(finParsed.Segments) != 0 || finParsed.ImageCategory != "financial_verify" || !strings.Contains(finParsed.VisionSummary, "5000") {
		t.Fatalf("financial_verify MUST force needs_human=true & empty segments, got %+v", finParsed)
	}

	// 2. Relaxed bloat sentinel for image explanations (105 chars allowed when hasImages=true, >160 blocked)
	imgReply105 := AIReplyResult{ShouldReply: true, Segments: []string{
		"这张图教的是修改登录密码的步骤：先点首页右下角的我的，进到更多功能里点安全中心",
		"然后打开修改登录密码，依次把当前密码、新密码和确认密码填好，最后点蓝色的确认按钮就能改好了",
	}}
	if iss, hit := detectAIToneOrBloatWithOptions(imgReply105, []ChatMessageContext{{Role: "customer", Text: "[图片消息]"}}, true); hit {
		t.Fatalf("expected 105-char multi-step image explanation to pass sentinel, got issue=%q", iss)
	}
	imgReplyTooLong := AIReplyResult{ShouldReply: true, Segments: []string{strings.Repeat("步骤说明详情内容", 25)}}
	if _, hit := detectAIToneOrBloatWithOptions(imgReplyTooLong, []ChatMessageContext{{Role: "customer", Text: "[图片消息]"}}, true); !hit {
		t.Fatal("expected >160-char image explanation to be caught by sentinel")
	}

	// 3. Password modification synonym cluster retrieval Top-1
	qas := []QuickQAItem{
		{ID: "qa_pw", Question: "怎么修改登录密码 / 登录密码在哪改", Answer: "首页右下角点我的 -> 更多功能点安全中心 -> 修改登录密码，输入当前密码、新密码、确认密码点确认即可。"},
	}
	mem := MergeMemoryWithQuickQAs("## 其他\n普通说明内容", qas)
	hits := RetrieveRelevantMemoryChunks(mem, "客户", []ChatMessageContext{{Role: "customer", Text: "你好，请问密码怎么改啊"}}, 3)
	if len(hits) == 0 || hits[0].Chunk.Kind != "quick_qa" || !strings.Contains(hits[0].Chunk.Content, "安全中心") {
		t.Fatalf("expected password Q&A top-1 hit via synonym cluster, got %+v", hits)
	}

	// 4. Gemini 400 geo-block triggers friendly Chinese message AND seamless failover to fallback vision channel!
	geoErr := &llmHTTPError{StatusCode: 400, Body: `{"error":{"code":400,"message":"User location is not supported for the API use."}}`, Model: "gemini-flash-lite-latest"}
	if !geoErr.isFallbackable() || !strings.Contains(geoErr.Error(), "glm-4v-flash") {
		t.Fatalf("expected geo-block error to be fallbackable with Chinese hint, got fallbackable=%v msg=%s", geoErr.isFallbackable(), geoErr.Error())
	}
	geoBlockedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"User location is not supported for the API use."}}`))
	}))
	defer geoBlockedSrv.Close()

	var fbReceivedImages int
	fbVisionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content any `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, m := range body.Messages {
			if arr, ok := m.Content.([]any); ok {
				for _, p := range arr {
					if mp, ok := p.(map[string]any); ok && mp["type"] == "image_url" {
						fbReceivedImages++
					}
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"should_reply\":true,\"needs_human\":false,\"image_category\":\"explain\",\"vision_summary\":\"修改密码教程图\",\"segments\":[\"按图上步骤点右下角我的进安全中心改密码就行\"],\"reason\":\"备用识图成功\"}"}}]}`))
	}))
	defer fbVisionSrv.Close()

	failoverCfg := DefaultConfig()
	failoverCfg.AIReplyPrimaryProto = "gemini"
	failoverCfg.AIReplyPrimaryURL = geoBlockedSrv.URL
	failoverCfg.AIReplyPrimaryModel = "gemini-flash-lite-latest"
	failoverCfg.AIReplyPrimaryKey = "gem-key"
	failoverCfg.AIReplyFallbackEnabled = true
	failoverCfg.AIReplyFallbackProto = "openai"
	failoverCfg.AIReplyFallbackURL = fbVisionSrv.URL
	failoverCfg.AIReplyFallbackModel = "glm-4v-flash"
	failoverCfg.AIReplyFallbackKey = "fb-key"
	failoverCfg.Normalize()

	fbRes, err := GenerateAIReply(context.Background(), failoverCfg, AIReplyRequest{
		ContactName: "测试客户",
		Messages:    []ChatMessageContext{{Role: "customer", ContentType: 6, Text: "[图片消息]"}},
		Images:      []AIImageAttachment{{MimeType: "image/png", DataBase64: base64.StdEncoding.EncodeToString(makeTestPNGBytes(120, 90))}},
	})
	if err != nil || !fbRes.VisionUsed || fbRes.UsedChannel != "fallback" || fbReceivedImages != 1 || fbRes.ImageCategory != "explain" {
		t.Fatalf("expected geo-blocked Gemini to seamlessly fail over to fallback vision channel, got err=%v res=%+v imgs=%d", err, fbRes, fbReceivedImages)
	}

	// 5. Real Headless Chrome Full-Auto Multimodal E2E:
	//    - Safe 3-image burst (explain) -> captures ALL 3 images and AUTO-SENDS reply into IM DOM!
	//    - Financial receipt burst (financial_verify) -> captures image, populates VisionSummary, and BLOCKS auto-send (needs_human)!
	pngRaw := makeTestPNGBytes(160, 120)
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngRaw)
	}))
	defer cdnSrv.Close()

	var llmImgCounts []int
	var llmMode string
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content any `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		cnt := 0
		for _, m := range body.Messages {
			if arr, ok := m.Content.([]any); ok {
				for _, p := range arr {
					if mp, ok := p.(map[string]any); ok && mp["type"] == "image_url" {
						cnt++
					}
				}
			}
		}
		llmImgCounts = append(llmImgCounts, cnt)
		w.Header().Set("Content-Type", "application/json")
		if llmMode == "financial" {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"should_reply\":false,\"needs_human\":true,\"image_category\":\"financial_verify\",\"vision_summary\":\"银行转账 5000 元电子回执\",\"segments\":[],\"reason\":\"转账回执需人工核对入账\"}"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"should_reply\":true,\"needs_human\":false,\"image_category\":\"explain\",\"vision_summary\":\"3张修改密码步骤截图：我的->安全中心->输入密码点确认\",\"segments\":[\"按这3张图一步步点就行：先点首页右下角我的，进安全中心点修改登录密码\",\"填当前密码、新密码和确认密码点确认就好\"],\"reason\":\"3图教程清晰直接解答\"}"}}]}`))
	}))
	defer llmSrv.Close()

	imSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><body>
<div id="app"></div>
<div id="tioim-chat-list">
  <div class="chat-col" data-chat-id="c_vis_ok" data-chatmode="1"><span class="chat-name">VIP-图解测试</span></div>
  <div class="chat-col" data-chat-id="c_vis_fin" data-chatmode="1"><span class="chat-name">VIP-回执测试</span></div>
</div>
<div id="msgcontainer"></div>
<div id="chat-editor" contenteditable="true" style="width:200px;height:40px;border:1px solid #ccc;"></div>
<div class="chat-send-bot"><button class="primarybtn" onclick="window.__sentMsgs.push(document.getElementById('chat-editor').innerText.trim()); document.getElementById('chat-editor').innerText='';">发送</button></div>
<script>
window.__sentMsgs = [];
sessionStorage.setItem('tiocomconfig', JSON.stringify({ res_server: %q }));
const chats = {
  c_vis_ok: [
    { mid: 'img1', uid: 'u1', type: 2, ct: 6, bodyData: { url: '/step1.png' } },
    { mid: 'img2', uid: 'u1', type: 2, ct: 6, bodyData: { url: '/step2.png' } },
    { mid: 'img3', uid: 'u1', type: 2, ct: 6, bodyData: { url: '/step3.png' } }
  ],
  c_vis_fin: [
    { mid: 'fin1', uid: 'u2', type: 2, ct: 6, bodyData: { url: '/receipt.png' } }
  ]
};
const wsState = {
  chatOn: '',
  chatList: [
    { id: 'c_vis_ok', name: 'VIP-图解测试', chatmode: 1, notreadcount: 3, lastmsgid: 'img3', lastmsguid: 'u1', msgresume: '[图片]' },
    { id: 'c_vis_fin', name: 'VIP-回执测试', chatmode: 1, notreadcount: 1, lastmsgid: 'fin1', lastmsguid: 'u2', msgresume: '[图片]' }
  ],
  MessageList: [],
  imgList: []
};
document.querySelector('#app').__vue__ = {
  $store: { state: { User: { currUid: 'self_uid' }, Ws: wsState } },
  $children: [{
    chatList: wsState.chatList,
    chatColClick(item) {
      wsState.chatOn = item.id;
      wsState.MessageList = chats[item.id] || [];
    }
  }]
};
</script></body></html>`, cdnSrv.URL)
	}))
	defer imSrv.Close()

	e2eDir := t.TempDir()
	e2eBot := NewBot(e2eDir, false)
	defer e2eBot.CloseBrowser()

	e2eCfg := DefaultConfig()
	e2eCfg.URL = imSrv.URL
	e2eCfg.AIReplyMode = "auto"
	e2eCfg.AIReplyAutoVisionReply = true
	e2eCfg.AIReplyAlertOnMedia = true
	e2eCfg.AIReplyExitChatAfterReply = false
	e2eCfg.AIReplyKeywords = "VIP"
	e2eCfg.AIReplyPrimaryProto = "openai"
	e2eCfg.AIReplyPrimaryURL = llmSrv.URL
	e2eCfg.AIReplyPrimaryModel = "gpt-4o-mini"
	e2eCfg.AIReplyPrimaryKey = "sk-vis-e2e"
	e2eCfg.Normalize()

	browserCtx, _, err := e2eBot.ensureBrowser(e2eCfg, false)
	if err != nil {
		t.Skipf("skipping live Chrome auto-vision E2E (Chrome unavailable): %v", err)
	}
	navCtx, cancel := context.WithTimeout(browserCtx, 10*time.Second)
	defer cancel()
	if _, err := chromedp.Run(navCtx, chromedp.Navigate(imSrv.URL)); err != nil {
		t.Fatalf("navigate failed: %v", err)
	}
	if _, err := chromedp.Run(navCtx, chromedp.WaitReady("#tioim-chat-list")); err != nil {
		t.Fatalf("wait chat list failed: %v", err)
	}

	// Sub-case A: 3 step images -> full-auto vision explains and AUTO-SENDS!
	llmMode = "explain"
	e2eBot.AutoReply.opMu.Lock()
	resOK := e2eBot.AutoReply.processMatchedChatLocked(context.Background(), browserCtx, e2eCfg, UnreadChatItem{
		ID: "c_vis_ok", Name: "VIP-图解测试", ChatMode: 1, NotReadCount: 3, LastMsgID: "img3", LastMsgUID: "u1",
	}, "VIP", false, "")
	e2eBot.AutoReply.opMu.Unlock()
	if resOK.Status != "sent" || !resOK.VisionAnalyzed || resOK.VisionImageCount != 3 || resOK.ImageCategory != "explain" || resOK.VisionSummary == "" {
		t.Fatalf("expected full-auto 3-image explain to auto-send, got %+v", resOK)
	}
	if len(llmImgCounts) < 1 || llmImgCounts[0] != 3 {
		t.Fatalf("expected LLM to receive all 3 images in burst, got counts=%v", llmImgCounts)
	}
	chkCtx, chkCancel := context.WithTimeout(browserCtx, 5*time.Second)
	sentMsgs, _ := chromedp.Run(chkCtx, chromedp.Evaluate[[]string](`window.__sentMsgs`))
	chkCancel()
	if len(sentMsgs) != 2 || !strings.Contains(sentMsgs[0], "安全中心") {
		t.Fatalf("expected 2 auto-sent explanation bubbles in IM DOM, got %+v", sentMsgs)
	}

	// Sub-case B: financial_verify receipt -> full-auto MUST block auto-send and mark needs_human with VisionSummary!
	llmMode = "financial"
	e2eBot.AutoReply.opMu.Lock()
	resFin := e2eBot.AutoReply.processMatchedChatLocked(context.Background(), browserCtx, e2eCfg, UnreadChatItem{
		ID: "c_vis_fin", Name: "VIP-回执测试", ChatMode: 1, NotReadCount: 1, LastMsgID: "fin1", LastMsgUID: "u2",
	}, "VIP", false, "")
	e2eBot.AutoReply.opMu.Unlock()
	if resFin.Status != "needs_human" || resFin.ImageCategory != "financial_verify" || !strings.Contains(resFin.VisionSummary, "5000") || len(resFin.Segments) != 0 {
		t.Fatalf("expected financial_verify receipt to escalate to needs_human with summary, got %+v", resFin)
	}
	chkCtx2, chkCancel2 := context.WithTimeout(browserCtx, 5*time.Second)
	sentMsgsAfter, _ := chromedp.Run(chkCtx2, chromedp.Evaluate[[]string](`window.__sentMsgs`))
	chkCancel2()
	if len(sentMsgsAfter) != 2 {
		t.Fatalf("expected zero additional messages sent on financial_verify receipt, got %+v", sentMsgsAfter)
	}
}

func TestV180DailyBriefingsFocusedMemoryAndDateRecall(t *testing.T) {
	// Freeze Beijing clock at 2026-12-03 10:00 so "昨天"=2026-12-02 and "前天"=2026-12-01 deterministically.
	origNow := memoryNowFunc
	memoryNowFunc = func() time.Time {
		return time.Date(2026, 12, 3, 10, 0, 0, 0, chinaFixedLoc)
	}
	defer func() { memoryNowFunc = origNow }()

	// 1. 2-space indented global rules appended right after a customer profile MUST escape profile scope!
	docWithIndentedTail := strings.Join([]string{
		"# 示例业务与沟通记忆档案",
		"## 1. 角色与沟通目标",
		"- **我方设定**：温和踏实、短句直答、严禁长篇大论。",
		"## 2. 当前跟进对象档案",
		"- **对象一：甲客户（北京，测试档位一）**",
		"  - **背景与进展**：" + strings.Repeat("甲客户个人生活细节与历史跟进内容，", 45),
		"  - **应对要点**：保持简洁沟通。",
		"- **对象二：乙客户（上海，测试档位二）**",
		"  - **背景与进展**：" + strings.Repeat("乙客户个人生活细节与历史跟进内容，", 45),
		"  - **应对要点**：温和鼓励为主。",
		"- **对象三：丙客户（广州，测试档位三）**",
		"  - **背景与进展**：" + strings.Repeat("丙客户个人生活细节与历史跟进内容，", 45),
		"  - **应对要点**：多听少催。",
		"## 3. 核心业务规则（速查）",
		"- **标准报销与合规规则**：聚餐与路费提前报备按规报销，严禁违规套取福利。",
		"## 4. 协作与更新记录",
		"  - **甲客户建档与记录归档（2026-12-01）**：完成甲客户初次建档流水记录。",
		"  - **19:00 大群演讲语气与硬性底线吸收（2026-12-02）**：当天订单亏损必须当天申请补偿，过时不候；虚假报餐与开小号直接冻结。",
		"## 5. 高频话术与近期补充",
		"- **对象四：丁客户（成都，测试档位四）**",
		"  - **背景与进展**：" + strings.Repeat("丁客户本地门店经营细节与个人家庭背景，", 45),
		"  - **应对要点**：顺着节奏聊。",
		"  - **丁客户建档记录（2026-12-02）**：录入丁客户初始建档流水。",
		"  - **跟单/增值单期间提现限制规则入档（2026-12-02）**：参与增值单期间资金流入市场，需等 20:10 结算后才可提现。",
	}, "\n")

	chunks := SplitMemoryArchiveChunks(docWithIndentedTail)
	foundEscapedSpeech := false
	foundEscapedWithdraw := false
	for _, ch := range chunks {
		if strings.Contains(ch.Title, "19:00 大群演讲") {
			foundEscapedSpeech = true
			if ch.Kind != "briefing" {
				t.Fatalf("expected 19:00 speech bullet to be promoted to kind=briefing (not log/profile), got kind=%q path=%q", ch.Kind, ch.SectionPath)
			}
		}
		if strings.Contains(ch.Title, "提现限制规则入档") {
			foundEscapedWithdraw = true
			if ch.Kind != "rule" {
				t.Fatalf("expected 2-space indented withdraw rule after profile to escape into kind=rule (not profile), got kind=%q path=%q", ch.Kind, ch.SectionPath)
			}
		}
	}
	if !foundEscapedSpeech || !foundEscapedWithdraw {
		t.Fatalf("expected both 2-space indented global items to be split cleanly: speech=%v withdraw=%v", foundEscapedSpeech, foundEscapedWithdraw)
	}

	// 2. BuildFocusedMemoryPromptDetailed MUST filter unrelated profiles & routine logs while keeping 100% of core rules & matched customer!
	focused, rawChars, focusedChars, skippedProfiles, skippedLogs := BuildFocusedMemoryPromptDetailed(docWithIndentedTail, "VIP-乙客户", 48000)
	if skippedProfiles != 3 || skippedLogs < 2 {
		t.Fatalf("expected 3 unrelated profiles and >=2 routine logs filtered, got skippedProfiles=%d skippedLogs=%d", skippedProfiles, skippedLogs)
	}
	if focusedChars >= rawChars {
		t.Fatalf("expected focused memory to shrink noise significantly: raw=%d focused=%d", rawChars, focusedChars)
	}
	if !strings.Contains(focused, "乙客户个人生活细节") {
		t.Fatalf("expected matched customer's profile to be preserved 100%%")
	}
	if strings.Contains(focused, "甲客户个人生活细节") || strings.Contains(focused, "丁客户本地门店经营细节") {
		t.Fatalf("expected unrelated customer profiles to be stripped from focused memory")
	}
	if !strings.Contains(focused, "20:10 结算后才可提现") || !strings.Contains(focused, "过时不候") {
		t.Fatalf("expected escaped global rules and speech updates to be preserved 100%% in focused memory")
	}

	// 3. IngestDailyBriefingTranscript: cleans speaker/timestamps/system kick messages/duplicate lines & infers exact dates offline!
	rawDec2 := strings.Join([]string{
		"区域负责人-张总",
		"昨天 19:00",
		"今天讲点比较基础的",
		"区域负责人-张总",
		"昨天 19:01",
		"我们是实盘交易，有亏有赚是常态，不承诺单期收益，看月回报率，投12000每月实际回报在2500-4000浮动，复利赚得更多",
		"区域负责人-张总",
		"昨天 19:02",
		"静态收益就是这么多，不能随便加仓，加仓有要求，做的好的团队长可以复利升仓",
		"区域负责人-张总",
		"昨天 19:05",
		"当天订单亏损第一时间联系客服登记兜底，补偿只能当天申请，过时不候，隔天来找公司不负责",
		"区域负责人-张总",
		"昨天 19:09",
		"蛮横吵闹为难客服的退本清退，虚假报餐和开小号套取福利发现直接冻结处理",
		"区域负责人-张总",
		"昨天 19:15",
		"https://example.com/",
		"公司官网有更新，大家可以去看一下，未来也在规划其他新板块",
	}, "\n")

	rawDec1 := strings.Join([]string{
		"区域负责人-张总",
		"12-01 19:14",
		"有人问是不是传销，传销限制人身自由画大饼，我们不限自由、随时退本、提现到账；就像平安保险口口相传和抖音网红带货，每个行业都需要流量",
		"12-01 19:19",
		`"客服-小助手"将"违规号A、违规号B"移除了群聊`,
		"区域负责人-张总",
		"12-01 19:21",
		"有人问是不是资金盘，我们加仓需申请不让乱充、提现从不限制还催大家必须提款，贵金属实盘进出自由",
		"有人问是不是资金盘，我们加仓需申请不让乱充、提现从不限制还催大家必须提款，贵金属实盘进出自由",
		"区域负责人-张总",
		"12-01 19:23",
		"实盘交易有亏有赚，公司收取提款手续费赚到钱，才有实力给大家亏损兜底包赔",
		"区域负责人-张总",
		"12-01 19:25",
		"投资理念是交易为辅、团队为主、合作共赢、良性发展，贯行无本投资，不强制分享也不会开除，不合适随时退出",
	}, "\n")

	brDec2, mode2, err := IngestDailyBriefingTranscript(context.Background(), DefaultConfig(), rawDec2, "", "", "", false)
	if err != nil || brDec2.Date != "2026-12-02" || len(brDec2.KeyPoints) < 4 || mode2 != "local_deterministic" {
		t.Fatalf("unexpected Dec2 ingest: err=%v mode=%q item=%+v", err, mode2, brDec2)
	}
	brDec1, _, err := IngestDailyBriefingTranscript(context.Background(), DefaultConfig(), rawDec1, "", "", "", false)
	if err != nil || brDec1.Date != "2026-12-01" || len(brDec1.KeyPoints) < 4 {
		t.Fatalf("unexpected Dec1 ingest: err=%v item=%+v", err, brDec1)
	}
	if strings.Contains(brDec1.RawText, "移除了群聊") {
		t.Fatalf("system kick notice should have been stripped from cleaned RawText")
	}
	if strings.Count(brDec1.RawText, "贵金属实盘进出自由") != 1 {
		t.Fatalf("consecutive duplicate line should have been deduplicated, got RawText=%q", brDec1.RawText)
	}

	// 4. Dual-indexed retrieval MUST hit Top-1 accurately for date queries, relative-day queries, AND single-topic queries!
	combined := MergeMemoryWithBriefings(docWithIndentedTail, []DailyBriefingItem{brDec2, brDec1})
	cases := []struct {
		query    string
		wantSub  string
		wantKind string
	}{
		{"12月2日讲了什么", "2026-12-02", "briefing"},
		{"昨天群里开会说了啥重点", "2026-12-02", "briefing"},
		{"12月1日讲了什么", "2026-12-01", "briefing"},
		{"为什么提款手续费这么高", "手续费", "briefing"},
		{"我不爱拉人不想分享，会被开除吗", "不强制分享", "briefing"},
		{"朋友问我们这是不是传销怎么办", "传销", "briefing"},
		{"昨天订单亏了我忘了登记，今天还能找客服补吗", "过时不候", "briefing"},
		{"如果有人虚假报餐或者开小号会怎么样", "冻结", "briefing"},
	}
	for _, tc := range cases {
		hits := RetrieveRelevantMemoryChunks(combined, "普通客户", []ChatMessageContext{{Role: "customer", Text: tc.query}}, 5)
		if len(hits) == 0 {
			t.Fatalf("query %q returned 0 hits", tc.query)
		}
		top := hits[0]
		if top.Chunk.Kind != tc.wantKind || (!strings.Contains(top.Chunk.Title+" "+top.Chunk.SectionPath+" "+top.Chunk.Content, tc.wantSub)) {
			t.Fatalf("query %q Top-1 mismatch: got kind=%q title=%q score=%.1f content=%q, want kind=%q sub=%q",
				tc.query, top.Chunk.Kind, top.Chunk.Title, top.Score, truncateRunes(top.Chunk.Content, 100), tc.wantKind, tc.wantSub)
		}
	}

	// 5. buildReplyPromptsDetailed MUST inject always-on recent briefings with relative day tags & flexible short-reply rule!
	sysP, usrP, _, _ := buildReplyPromptsDetailed(AIReplyRequest{
		ContactName:    "VIP-乙客户",
		Messages:       []ChatMessageContext{{Role: "customer", Text: "为什么提款手续费这么高？"}},
		MemoryArchive:  docWithIndentedTail,
		DailyBriefings: []DailyBriefingItem{brDec2, brDec1},
		SplitSegments:  true,
	})
	if !strings.Contains(usrP, "近期每日讲话") || !strings.Contains(usrP, "昨天") || !strings.Contains(usrP, "前天") || !strings.Contains(usrP, "灵活抽取对应的 1~2 条核心知识点") {
		t.Fatalf("expected always-on recent briefings with relative-day labels & flexible short-reply instruction in userPrompt, got:\n%s", truncateRunes(usrP, 600))
	}
	if strings.Contains(sysP, "甲客户个人生活细节") || !strings.Contains(sysP, "乙客户个人生活细节") {
		t.Fatalf("expected systemPrompt to apply focused denoised memory (keep current contact, drop unrelated profiles)")
	}
}

func TestV190PrecisionMemoryThoughtChainDeAIToneAndSyncPull(t *testing.T) {
	// 1. Long 120-char customer profile headers + blank-line sub-fields + group-meeting rhetoric isolation
	doc := `# 通用业务与沟通记忆档案

## 1. 核心业务规则
- **上线学习与降层制度**：平时必须本人正常上线进官方群学习和自主确认订单，不支持代操作或私下转发；不发展市场不会被开除，但长期不上进不学习、态度不端正的成员会降层至 4 层仓买入。
- **核心投资理念**：交易为辅、团队为主、合作共赢、良性发展。

## 2. 大群开会风格库
### A. 核心人设与节奏特征
大群演讲开场必须铿锵有力，先用反问点燃全场情绪，再用排比句拉高格局。

### B. 语言风格与修辞公式
大群修辞公式：先抛痛点，再讲格局，最后全场一起加油冲刺。

## 5. 实战话术拆解与新增跟进对象
- **对象九：测试甲（区组-09-测试甲-13800138009-推荐人丙-13900139000，46岁，制造业技术员，2026-11-28 通过邀请码完成注册建联并积极学习规则，属于高度配合的潜力伙伴）**

  - **背景与进展**：测试甲私人生活进展详情，目前刚完成首轮实操体验，对规则认可度高。

  - **应对要点**：温和跟进测试甲学习进度即可。

- **对象十：测试乙（区组-10-测试乙-13800138010-推荐人丙-13900139000，52岁，个体建材店主，2026-11-29 通过邀请码注册建联待激活，平时店里较忙但愿意了解）**

  - **背景与进展**：测试乙私人家庭与店铺背景，儿子在省城读书，近期在看资金安排。

  - **应对要点**：平时给测试乙少发长文，多用简短生活化口吻交流。

- **孤立无对象头建联记录**
  - 该伙伴手机号 13800138099 通过邀请码完成注册建联，属于待激活个人跟进线索。
`

	chunks := SplitMemoryArchiveChunks(doc)
	profileChunks := 0
	styleGroupChunks := 0
	for _, ch := range chunks {
		if ch.Kind == "profile" {
			profileChunks++
		}
		if ch.Kind == "style_group" {
			styleGroupChunks++
		}
		if strings.Contains(ch.Content, "测试甲私人生活") || strings.Contains(ch.Content, "测试乙私人家庭") || strings.Contains(ch.Content, "13800138099") {
			if ch.Kind != "profile" {
				t.Fatalf("stranger profile/sub-field leaked into kind=%q (path=%q title=%q)", ch.Kind, ch.SectionPath, ch.Title)
			}
		}
		if strings.Contains(ch.Content, "大群演讲开场") || strings.Contains(ch.Content, "大群修辞公式") {
			if ch.Kind != "style_group" {
				t.Fatalf("group-meeting rhetoric must be classified as style_group, got kind=%q path=%q", ch.Kind, ch.SectionPath)
			}
		}
	}
	if profileChunks < 3 || styleGroupChunks < 2 {
		t.Fatalf("expected >=3 profile chunks and >=2 style_group chunks, got profile=%d style_group=%d", profileChunks, styleGroupChunks)
	}

	// Focused memory for 测试甲 MUST keep 测试甲 ONLY, drop 测试乙 (even with shared prefix 区组 & recommender 推荐人丙!),
	// drop orphan phone profile, and drop all style_group group-meeting rhetoric!
	focused, _, _, skippedProfiles, skippedLogs := BuildFocusedMemoryPromptDetailed(doc, "区组-09-测试甲-13800138009-推荐人丙-13900139000", 10000)
	if skippedProfiles < 2 || skippedLogs < 2 {
		t.Fatalf("expected >=2 stranger profiles and >=2 style_group chunks skipped, got skippedProfiles=%d skippedLogs=%d", skippedProfiles, skippedLogs)
	}
	if !strings.Contains(focused, "测试甲私人生活进展详情") {
		t.Fatalf("expected matched customer 测试甲 profile to be preserved in focused memory")
	}
	if strings.Contains(focused, "测试乙私人家庭") || strings.Contains(focused, "13800138099") {
		t.Fatalf("stranger profiles leaked into focused memory despite shared team prefix/recommender")
	}
	if strings.Contains(focused, "大群演讲开场") || strings.Contains(focused, "大群修辞公式") {
		t.Fatalf("style_group rhetoric leaked into 1-on-1 focused memory")
	}

	// Retrieval MUST skip style_group and NEVER let stranger profiles masquerade as playbooks
	hits := RetrieveRelevantMemoryChunks(doc, "新客户丁", []ChatMessageContext{{Role: "customer", Text: "我平时忙能不能不上线让朋友帮我操作？不发展市场会不会被降层？"}}, 8)
	for _, h := range hits {
		if h.Chunk.Kind == "style_group" {
			t.Fatalf("style_group chunk leaked into 1-on-1 retrieval: %+v", h.Chunk)
		}
		if strings.Contains(h.Chunk.Content, "测试乙私人家庭") || strings.Contains(h.Chunk.Content, "测试甲私人生活") {
			t.Fatalf("stranger profile leaked into unrelated customer retrieval: %+v", h.Chunk)
		}
	}
	if len(hits) == 0 || !strings.Contains(hits[0].Chunk.Content, "4 层仓") {
		t.Fatalf("expected Top-1 retrieval hit to be online learning & 4-tier downgrade rule, got: %+v", hits)
	}

	// 2. Pre-reply thought chain parsing + 5-layer leak firewall
	parsed := ParseAIReplyOutput(`{"thought":"内部审题：对方问上线与降层，核对红线后用微信大白话短答","should_reply":true,"needs_human":false,"matched_profile":"未匹配","intent_summary":"询问上线与降层制度","segments":["平时得自己上线看群确认，不支持代操作","不发展市场不会被开除，但长期不学习会降到4层仓"],"reason":"命中制度原条"}`, true)
	if parsed.ParseError || !parsed.ShouldReply || len(parsed.Segments) != 2 {
		t.Fatalf("expected clean parsed thought-chain reply, got: %+v", parsed)
	}
	if !strings.Contains(parsed.Thought, "对方问上线与降层") {
		t.Fatalf("expected Thought field to be preserved, got %q", parsed.Thought)
	}
	for _, leaked := range []string{
		`"thought": "内部审题：核对红线"`,
		`内部审题(绝不发给客户)：对方问啥`,
		`{"thought":"abc","segments":["hi"]}`,
	} {
		if !looksLikeRawAIProtocolOrJSON(leaked) {
			t.Fatalf("expected 5-layer firewall to block leaked thought string: %q", leaked)
		}
		if err := validateOutboundChatSegments([]string{leaked}); err == nil {
			t.Fatalf("expected validateOutboundChatSegments to reject leaked thought: %q", leaked)
		}
	}

	// 3. Check D (online learning / 4-tier downgrade) & Check E (team-first philosophy order)
	policyReq := AIReplyRequest{
		ContactName: "测试客户",
		HardRedlines: "7. 必须本人正常上线进官方群学习与自主确认订单，不支持代操作或私下转发；不发展市场不会被开除，但长期不上进不学习、态度不端正会降至 4 层仓买入。\n" +
			"8. 投资理念固定是「交易为辅、团队为主、合作共赢、良性发展」，严禁说反。",
		SplitSegments: true,
		Messages:      []ChatMessageContext{{Role: "customer", Text: "不发展市场会被开除或者降层吗？可以不上群吗？"}},
	}

	// Exact Screenshot 1 error MUST be caught by Check D
	if issues, hit := detectPolicyContradiction(AIReplyResult{
		ShouldReply: true,
		Segments:    []string{"可以的，没硬性要求你天天在群里聊天。"},
	}, policyReq); !hit || len(issues) == 0 {
		t.Fatalf("expected Check D to catch Screenshot 1 violation")
	}
	// Proxy operation violation MUST be caught by Check D
	if issues, hit := detectPolicyContradiction(AIReplyResult{
		ShouldReply: true,
		Segments:    []string{"平时忙的话可以让朋友帮你代操作一下。"},
	}, policyReq); !hit || len(issues) == 0 {
		t.Fatalf("expected Check D to catch proxy operation violation")
	}
	// Exact Screenshot 2 error MUST trigger BOTH Check D (false no-downgrade) AND Check E (inverted philosophy)
	ss2Issues, ss2Hit := detectPolicyContradiction(AIReplyResult{
		ShouldReply: true,
		Segments:    []string{"放心吧，公司不会因为你不发展市场就开除你或者降层的，平台本身就是交易为主、团队为辅。"},
	}, policyReq)
	if !ss2Hit || len(ss2Issues) < 2 {
		t.Fatalf("expected Screenshot 2 error to trigger both Check D and Check E, got hit=%v issues=%v", ss2Hit, ss2Issues)
	}
	// Accurate human reply MUST pass with 0 policy issues!
	if issues, hit := detectPolicyContradiction(AIReplyResult{
		ShouldReply: true,
		Segments:    []string{"不发展市场不会被开除，但平时得自己上线看群学习和确认订单，不支持代操作，长期不上进不学习会降层到4层仓。", "咱们理念一直都是交易为辅、团队为主。"},
	}, policyReq); hit {
		t.Fatalf("valid policy reply falsely flagged: %v", issues)
	}

	// 4. Expanded AI cringe-tone blacklist MUST catch real-world AI customer-service tics & translation artifacts
	for _, aiTic := range []string{
		"按照公司规定，当天亏损必须当天申请，过时不候的哦",
		"团队做得好的长官可以选择复利升仓",
		"手续费是为了让公司积蓄实力，有真金白银的底气兜底",
		"非常理解您的辛苦，不用有任何压力，随时问我哦",
	} {
		if _, hit := detectAIToneOrBloat(AIReplyResult{ShouldReply: true, Segments: []string{aiTic}}, policyReq.Messages); !hit {
			t.Fatalf("expected expanded aiCringeToneRe to catch AI tic: %q", aiTic)
		}
	}
	if reason, hit := detectAIToneOrBloat(AIReplyResult{
		ShouldReply: true,
		Segments:    []string{"昨天没来得及登记的话今天确实补不了了", "兜底只认当天找客服登记，下次发现亏了马上报一下"},
	}, []ChatMessageContext{{Role: "customer", Text: "昨天单子亏了我忘了登记今天还能补吗"}}); hit {
		t.Fatalf("clean human WeChat reply falsely flagged: %s", reason)
	}

	// 5. Slow-think human pacing config defaults & normalization
	def := DefaultConfig()
	if def.AIReplyDebounceSec != 10 || def.AIReplyThinkDelayMin != 4 || def.AIReplyThinkDelayMax != 9 {
		t.Fatalf("unexpected v1.9.0 pacing defaults: debounce=%d think=%d~%d", def.AIReplyDebounceSec, def.AIReplyThinkDelayMin, def.AIReplyThinkDelayMax)
	}
	cfgCustom := DefaultConfig()
	cfgCustom.AIReplyDebounceSec = 45
	cfgCustom.AIReplyThinkDelayMin = 12
	cfgCustom.AIReplyThinkDelayMax = 6
	cfgCustom.Normalize()
	if cfgCustom.AIReplyDebounceSec != 45 || cfgCustom.AIReplyThinkDelayMin != 6 || cfgCustom.AIReplyThinkDelayMax != 12 {
		t.Fatalf("Normalize failed for custom debounce/think bounds: debounce=%d think=%d~%d", cfgCustom.AIReplyDebounceSec, cfgCustom.AIReplyThinkDelayMin, cfgCustom.AIReplyThinkDelayMax)
	}
	cfgZero := DefaultConfig()
	cfgZero.AIReplyThinkDelayMin = 0
	cfgZero.AIReplyThinkDelayMax = 0
	cfgZero.Normalize()
	if cfgZero.AIReplyThinkDelayMin != 0 || cfgZero.AIReplyThinkDelayMax != 0 {
		t.Fatalf("Normalize must preserve explicit 0~0 (disabled think delay), got %d~%d", cfgZero.AIReplyThinkDelayMin, cfgZero.AIReplyThinkDelayMax)
	}

	// 6. PullDataFromRemoteServer MUST also download and persist remote /api/ai/memory archive
	const remoteArchive = "# 云端主记忆档案\n\n## 核心制度\n- 交易时间周一至周五 13:00 与 19:00。\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sync/manifest":
			rc := DefaultConfig()
			rc.AIReplyDebounceSec = 10
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"manifest": SyncManifest{
					Version: "1.9.0",
					Config:  rc,
				},
			})
		case "/api/ai/memory":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":      true,
				"content": remoteArchive,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pullDir := t.TempDir()
	_, pullStats, pullErr := PullDataFromRemoteServer(context.Background(), pullDir, srv.URL, "test-tok", DefaultConfig(), nil)
	if pullErr != nil {
		t.Fatalf("PullDataFromRemoteServer failed: %v", pullErr)
	}
	if !pullStats.MemorySynced || pullStats.MemoryChars == 0 {
		t.Fatalf("expected PullDataFromRemoteServer to sync remote memory_archive.md, got stats=%+v", pullStats)
	}
	loadedArchive, loadedMeta := LoadMemoryArchive(pullDir)
	if !strings.Contains(loadedArchive, "13:00 与 19:00") || loadedMeta.Source != "remote_pull" {
		t.Fatalf("expected persisted remote archive locally, got source=%q text=%q", loadedMeta.Source, loadedArchive)
	}
}

func makeSyntheticTestGIF(t *testing.T, w, h int, frameColors []color.RGBA, blankFirstFrame bool) []byte {
	t.Helper()
	palette := color.Palette{
		color.RGBA{R: 0, G: 0, B: 0, A: 0},       // idx 0: transparent
		color.RGBA{R: 220, G: 40, B: 40, A: 255}, // idx 1: red
		color.RGBA{R: 30, G: 170, B: 60, A: 255}, // idx 2: green
		color.RGBA{R: 35, G: 90, B: 225, A: 255}, // idx 3: blue
		color.RGBA{R: 245, G: 180, B: 20, A: 255}, // idx 4: yellow
	}
	makeFrame := func(palIdx uint8, blank bool) *image.Paletted {
		pm := image.NewPaletted(image.Rect(0, 0, w, h), palette)
		if !blank {
			for y := h / 4; y < h*3/4; y++ {
				for x := w / 4; x < w*3/4; x++ {
					pm.SetColorIndex(x, y, palIdx)
				}
			}
		}
		return pm
	}
	g := &gif.GIF{
		Config: image.Config{ColorModel: palette, Width: w, Height: h},
	}
	if blankFirstFrame {
		g.Image = append(g.Image, makeFrame(0, true))
		g.Delay = append(g.Delay, 8)
		g.Disposal = append(g.Disposal, gif.DisposalBackground)
	}
	for i := range frameColors {
		palIdx := uint8(1 + (i % 4))
		g.Image = append(g.Image, makeFrame(palIdx, false))
		g.Delay = append(g.Delay, 10)
		g.Disposal = append(g.Disposal, gif.DisposalBackground)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, g); err != nil {
		t.Fatalf("gif.EncodeAll failed: %v", err)
	}
	return buf.Bytes()
}

func TestV191GeminiTopFreeModelsAndGIFMultiFrameVision(t *testing.T) {
	// 1. Default Gemini model upgraded to gemini-3-flash-preview + top 3 free presets + cascade ordering
	def := DefaultConfig()
	if def.AIReplyPrimaryModel != "gemini-3-flash-preview" {
		t.Fatalf("expected DefaultConfig primary model gemini-3-flash-preview, got %q", def.AIReplyPrimaryModel)
	}
	presets := AIProviderPresets()
	if len(presets) < 3 || presets[0].ID != "gemini_free" || presets[0].Model != "gemini-3-flash-preview" ||
		presets[1].ID != "gemini_4_hydrogen_free" || presets[1].Model != "gemini-4-hydrogen" ||
		presets[2].ID != "gemini_lite_free" || presets[2].Model != "gemini-flash-lite-latest" {
		t.Fatalf("unexpected top 3 free Gemini presets: %+v", presets[:min(3, len(presets))])
	}
	c3 := geminiCascadeModelsForRequest("gemini-3-flash-preview", false)
	if len(c3) < 5 || c3[0] != "gemini-3-flash-preview" || c3[1] != "gemini-3.8-flash" || c3[2] != "gemini-4-hydrogen" {
		t.Fatalf("unexpected gemini-3-flash-preview cascade: %v", c3)
	}
	c4 := geminiCascadeModelsForRequest("gemini-4-hydrogen", false)
	if len(c4) < 5 || c4[0] != "gemini-4-hydrogen" || c4[1] != "gemini-3.8-flash" || c4[2] != "gemini-3-flash-preview" {
		t.Fatalf("unexpected gemini-4-hydrogen cascade: %v", c4)
	}
	cLiteText := geminiCascadeModelsForRequest("gemini-flash-lite-latest", false)
	if len(cLiteText) < 3 || cLiteText[0] != "gemini-flash-lite-latest" || cLiteText[1] != "gemini-3.5-flash-lite" {
		t.Fatalf("explicit flash-lite text cascade must preserve 3.5-flash-lite 2nd slot: %v", cLiteText)
	}
	if visPromoted := resolveVisionModelForChannel(LLMChannelConfig{Proto: "gemini", Model: "gemini-flash-lite-latest"}); visPromoted != "gemini-3-flash-preview" {
		t.Fatalf("expected gemini flash-lite auto-promotion to gemini-3-flash-preview on images, got %q", visPromoted)
	}

	// 2. Gemini 3+/4 thinkingConfig injection + thought:true part skipping + HTTP 400 thinkingConfig fallback
	var sawThinkingCfg atomic.Bool
	var sawMax4096 atomic.Bool
	var thinkingHits atomic.Int32
	geminiThinkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gc, _ := body["generationConfig"].(map[string]any)
		if tc, ok := gc["thinkingConfig"].(map[string]any); ok && tc["thinkingLevel"] == "LOW" {
			sawThinkingCfg.Store(true)
		}
		if mt, ok := gc["maxOutputTokens"].(float64); ok && int(mt) == 4096 {
			sawMax4096.Store(true)
		}
		if thinkingHits.Add(1) == 1 && strings.Contains(r.URL.Path, "gemini-4-hydrogen") {
			// Simulate an endpoint rejecting thinkingConfig with HTTP 400 -> callGeminiOnce must strip & retry!
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Invalid JSON payload received. Unknown name \"thinkingConfig\""}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"thought":true,"text":"INTERNAL THOUGHT MUST BE IGNORED"},{"text":"{\"thought\":\"内部审题\",\"should_reply\":true,\"needs_human\":false,\"image_category\":\"casual\",\"vision_summary\":\"红蓝绿三格动图\",\"segments\":[\"这动图表情太有戏了\"],\"reason\":\"自然互动\"}"}]}}]}`))
	}))
	defer geminiThinkSrv.Close()

	cfgThink := DefaultConfig()
	cfgThink.AIReplyPrimaryProto = "gemini"
	cfgThink.AIReplyPrimaryURL = geminiThinkSrv.URL
	cfgThink.AIReplyPrimaryModel = "gemini-4-hydrogen"
	cfgThink.AIReplyPrimaryKey = "dummy-key"
	resThink, err := GenerateAIReply(context.Background(), cfgThink, AIReplyRequest{
		ContactName:   "测试客户",
		Messages:      []ChatMessageContext{{Role: "customer", ContentType: 15, Text: "[GIF表情包]"}},
		MemoryArchive: "常规档案",
		SplitSegments: true,
	})
	if err != nil {
		t.Fatalf("Gemini 4 thinking model call failed: %v", err)
	}
	if !sawThinkingCfg.Load() || !sawMax4096.Load() {
		t.Fatalf("expected thinkingConfig=LOW and maxOutputTokens=4096 for gemini-4-hydrogen")
	}
	if thinkingHits.Load() != 2 || len(resThink.Segments) != 1 || resThink.Segments[0] != "这动图表情太有戏了" {
		t.Fatalf("expected HTTP 400 thinkingConfig retry + thought part skip, hits=%d res=%+v", thinkingHits.Load(), resThink)
	}

	// 3. Pure-Go multi-frame animated GIF with transparent bg + blank frame 0 -> 3-panel white-bg JPEG storyboard
	animGIF := makeSyntheticTestGIF(t, 80, 80, []color.RGBA{{R: 220}, {G: 170}, {B: 225}}, true)
	normMime, normBytes, gw, gh, isAnim, frames := normalizeImageBytesForVisionDetailed(animGIF, "image/gif")
	if normMime != "image/jpeg" || !isAnim || frames != 4 || gw != 80*3+8 || gh != 80 {
		t.Fatalf("expected 3-panel JPEG storyboard 248x80 (4 frames), got mime=%q anim=%v frames=%d %dx%d", normMime, isAnim, frames, gw, gh)
	}
	decodedBoard, err := jpeg.Decode(bytes.NewReader(normBytes))
	if err != nil {
		t.Fatalf("storyboard JPEG decode failed: %v", err)
	}
	// Transparent top-left corner MUST be composited onto white (#FFFFFF), NOT black!
	r0, g0, b0, _ := decodedBoard.At(2, 2).RGBA()
	if (r0>>8) < 240 || (g0>>8) < 240 || (b0>>8) < 240 {
		t.Fatalf("expected white background on transparent GIF corner, got RGB=(%d,%d,%d)", r0>>8, g0>>8, b0>>8)
	}

	// 4. Static 1-frame transparent GIF -> single white-bg JPEG (NEVER image/gif)
	staticGIF := makeSyntheticTestGIF(t, 60, 60, []color.RGBA{{R: 220}}, false)
	sMime, sBytes, sw, sh, sAnim, sFrames := normalizeImageBytesForVisionDetailed(staticGIF, "image/gif")
	if sMime != "image/jpeg" || sAnim || sFrames != 1 || sw != 60 || sh != 60 {
		t.Fatalf("expected single 60x60 JPEG for 1-frame GIF, got mime=%q anim=%v frames=%d %dx%d", sMime, sAnim, sFrames, sw, sh)
	}
	if _, err := jpeg.Decode(bytes.NewReader(sBytes)); err != nil {
		t.Fatalf("static GIF JPEG decode failed: %v", err)
	}

	// 5. Live Chrome Tio-IM ct=15 GIF sticker scraping (/emoji/ & /bq/ not filtered + HTML-200 broken primary -> coverurl fallback + storyboard!)
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		switch r.URL.Path {
		case "/emoji/sticker_anim.gif":
			w.Header().Set("Content-Type", "image/gif")
			_, _ = w.Write(animGIF)
		case "/bq/broken_primary.gif":
			// Simulate a sneaky 200 OK HTML error page at a .gif URL -> Tier 1 MUST reject HTML and fall back to coverurl!
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<!doctype html><html><body>" + strings.Repeat("not found fallback ", 30) + "</body></html>"))
		case "/bq/cover_sticker.gif":
			w.Header().Set("Content-Type", "image/gif")
			_, _ = w.Write(animGIF)
		default:
			http.NotFound(w, r)
		}
	}))
	defer cdnSrv.Close()

	imHTML := fmt.Sprintf(`<!doctype html><html><body>
<div id="app"></div>
<ul id="msgcontainer">
  <li class="msg-col msg-left-col" mid="m_gif_1" data-ct="15"><div class="msg-bot"><img id="copyImgm_gif_1" src="%s/emoji/sticker_anim.gif" width="48" height="48" /></div></li>
  <li class="msg-col msg-left-col" mid="m_gif_2" data-ct="15"><div class="msg-bot"><img id="copyImgm_gif_2" src="%s/bq/cover_sticker.gif" width="48" height="48" /></div></li>
</ul>
<script>
sessionStorage.setItem('tiocomconfig', JSON.stringify({ res_server: %q }));
document.getElementById('app').__vue__ = {
  $store: {
    state: {
      User: { currUid: 'self_uid' },
      Ws: {
        chatOn: 'chat_gif_1',
        chatInfo: { name: '测试萌娃表情客户' },
        imgList: [
          { mid: 'm_gif_1', imgsrc: '/emoji/sticker_anim.gif' },
          { mid: 'm_gif_2', imgsrc: '/bq/broken_primary.gif' }
        ],
        MessageList: [
          {
            mid: 'm_gif_1', type: 2, uid: 'cust_1', ct: 15,
            c: JSON.stringify({ url: '/emoji/sticker_anim.gif' }),
            bodyData: { url: '/emoji/sticker_anim.gif' },
            t: '20:01'
          },
          {
            mid: 'm_gif_2', type: 2, uid: 'cust_1', ct: 15,
            c: JSON.stringify({ url: '/bq/broken_primary.gif', coverurl: '/bq/cover_sticker.gif' }),
            bodyData: { url: '/bq/broken_primary.gif', coverurl: '/bq/cover_sticker.gif' },
            t: '20:02'
          }
        ]
      }
    }
  }
};
</script>
</body></html>`, cdnSrv.URL, cdnSrv.URL, cdnSrv.URL)
	imSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(imHTML))
	}))
	defer imSrv.Close()

	appDir := t.TempDir()
	bot := NewBot(appDir, false)
	defer bot.CloseBrowser()
	cfgB := DefaultConfig()
	cfgB.URL = imSrv.URL
	browserCtx, _, err := bot.ensureBrowser(cfgB, false)
	if err != nil {
		t.Fatalf("ensureBrowser failed: %v", err)
	}
	navCtx, cancel := context.WithTimeout(browserCtx, 10*time.Second)
	defer cancel()
	if _, err := chromedp.Run(navCtx, chromedp.Navigate(imSrv.URL)); err != nil {
		t.Fatalf("navigate failed: %v", err)
	}
	if _, err := chromedp.Run(navCtx, chromedp.WaitReady("#msgcontainer")); err != nil {
		t.Fatalf("wait msgcontainer failed: %v", err)
	}

	scraped, err := scrapeActiveChatMessages(browserCtx, 20)
	if err != nil {
		t.Fatalf("scrapeActiveChatMessages failed: %v", err)
	}
	if len(scraped.Messages) != 2 {
		t.Fatalf("expected 2 ct=15 messages, got %d: %+v", len(scraped.Messages), scraped.Messages)
	}
	if scraped.Messages[0].Text != "[GIF表情包]" || len(scraped.Messages[0].ImageURLs) != 1 || !strings.HasSuffix(scraped.Messages[0].ImageURLs[0], "/emoji/sticker_anim.gif") {
		t.Fatalf("ct=15 /emoji/ GIF must not be filtered and should label [GIF表情包]: %+v", scraped.Messages[0])
	}
	if len(scraped.Messages[1].FallbackImageURLs) == 0 || !strings.HasSuffix(scraped.Messages[1].FallbackImageURLs[0], "/bq/cover_sticker.gif") {
		t.Fatalf("expected coverurl preserved in FallbackImageURLs: %+v", scraped.Messages[1])
	}
	burst, _, _ := extractLatestCustomerBurst(scraped.Messages)
	if hasSubstantiveCustomerText(burst) {
		t.Fatalf("[GIF表情包] placeholder must NOT be treated as substantive text")
	}
	_, _, urls := classifyMediaBurst(burst)
	atts := captureChatImagesWithFallbacks(browserCtx, urls, extractBurstImageFallbacks(burst), extractBurstImageMids(burst), imSrv.URL, 4)
	if len(atts) != 2 {
		t.Fatalf("expected 2 captured GIF storyboards (including coverurl fallback), got %d: %+v", len(atts), atts)
	}
	for i, a := range atts {
		if a.MimeType != "image/jpeg" || !a.IsAnimatedGIF || a.FrameCount != 4 || a.Width != 248 {
			t.Fatalf("GIF #%d must convert to 3-panel JPEG storyboard, got %+v", i+1, a)
		}
	}
	if !strings.Contains(atts[1].CaptureMethod, "+cover") {
		t.Fatalf("expected 2nd GIF to recover via +cover fallback, got method=%q", atts[1].CaptureMethod)
	}
	diag := formatCapturedImagesDiag(atts)
	if !strings.Contains(diag, "GIF(4帧→3格分镜)") {
		t.Fatalf("expected GIF storyboard tag in diag, got %q", diag)
	}

	// 6. Multi-turn visual follow-up carryover & strengthened VisionDowngraded guard
	multiTurnMsgs := []ChatMessageContext{
		{Mid: "m1", Role: "customer", ContentType: 15, Text: "[GIF表情包]", ImageURLs: []string{cdnSrv.URL + "/emoji/sticker_anim.gif"}},
		{Mid: "m2", Role: "self", ContentType: 1, Text: "哈哈这小表情真逗"},
		{Mid: "m3", Role: "customer", ContentType: 1, Text: "你知道这个表情包里面是什么内容吗？"},
	}
	fuBurst, fuText, _ := extractLatestCustomerBurst(multiTurnMsgs)
	if !visualFollowUpCueRe.MatchString(fuText) {
		t.Fatalf("expected visualFollowUpCueRe to match %q", fuText)
	}
	if visualFollowUpCueRe.MatchString("明天几点开始交易") {
		t.Fatalf("visualFollowUpCueRe must NOT match unrelated business question")
	}
	fuURLs, _, fuMids, carried := extractRecentVisualFollowUp(multiTurnMsgs, fuBurst)
	if !carried || len(fuURLs) != 1 || len(fuMids) != 1 || fuMids[0] != "m1" {
		t.Fatalf("expected multi-turn visual carryover of m1, got carried=%v urls=%v mids=%v", carried, fuURLs, fuMids)
	}
	if !shouldBlockDowngradedVisionReply(AIReplyResult{VisionDowngraded: true}, fuBurst, fuText, true) {
		t.Fatalf("VisionDowngraded MUST block blind reply on visual follow-up")
	}
	if !shouldBlockDowngradedVisionReply(AIReplyResult{VisionDowngraded: true}, []ChatMessageContext{{ContentType: 15, Text: "[GIF表情包] 看看"}}, "看看", false) {
		t.Fatalf("VisionDowngraded MUST block blind reply on ct=15 GIF even with short caption")
	}

	// 7. GIF storyboard prompt injection & anti-bluff quality guard
	_, usrPrompt := buildReplyPrompts(AIReplyRequest{
		ContactName: "测试客户",
		Messages:    multiTurnMsgs,
		Images:      atts[:1],
	})
	if !strings.Contains(usrPrompt, "动图分镜说明") || !strings.Contains(usrPrompt, "严禁装傻敷衍") {
		t.Fatalf("expected GIF storyboard & anti-bluff guidance in prompt")
	}
	if _, hit := detectAIToneOrBloatWithOptions(AIReplyResult{ShouldReply: true, Segments: []string{"被你逗乐了，快跟我说说是个啥新鲜玩意儿"}}, multiTurnMsgs, true); !hit {
		t.Fatalf("expected visionBluffRe to catch playing-dumb reply when images are attached")
	}
	if _, hit := detectAIToneOrBloatWithOptions(AIReplyResult{ShouldReply: true, Segments: []string{"姐，这还真把我难住了，要不你给揭秘一下里面到底藏了个啥"}}, multiTurnMsgs, true); !hit {
		t.Fatalf("expected visionBluffRe to catch 揭秘一下/里面到底藏了个啥 bluff reply")
	}
}

func TestV200SilentLearnLockVaultThreeTierWaterfallAndGraduation(t *testing.T) {
	// 1. Default Config & Repo Slug Normalization
	def := DefaultConfig()
	if def.AIReplyMode != "draft" || !def.AIReplyAutoStartMonitor || !def.AIReplySilentLearnEnabled || !def.AIReplySilentGroupEnabled ||
		!def.AIReplyVaultAutoUpload || !def.AIReplyPlaybookFirstEnabled || !def.AIReplyProbAutoEnabled ||
		def.AIReplyProbAutoMinSamples != 5 || def.AIReplyProbOptionMinPicks != 1 || def.AIReplyProbAutoMinScore < 0.70 {
		t.Fatalf("unexpected v2.1.0 DefaultConfig values: %+v", def)
	}
	if slug := normalizeGitHubRepoSlug("https://github.com/demo-org/private-vault.git"); slug != "demo-org/private-vault" {
		t.Fatalf("expected normalized repo slug demo-org/private-vault, got %q", slug)
	}

	// 2. Mock GitHub REST API for Private Repo Guard, 409 Conflict Merge Retry, and Full Auto-Upload
	var ghMu sync.Mutex
	ghFiles := map[string]struct {
		SHA     string
		Content []byte
	}{}
	var ghPutCount atomic.Int32
	var force409Once atomic.Bool
	force409Once.Store(true)

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-vault-pat-123" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/demo-org/public-repo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"full_name": "demo-org/public-repo",
				"private":   false,
			})
			return
		case r.Method == http.MethodGet && r.URL.Path == "/repos/demo-org/private-vault":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"full_name": "demo-org/private-vault",
				"private":   true,
			})
			return
		case strings.HasPrefix(r.URL.Path, "/repos/demo-org/private-vault/contents/"):
			rel := strings.TrimPrefix(r.URL.Path, "/repos/demo-org/private-vault/contents/")
			if r.Method == http.MethodGet {
				ghMu.Lock()
				f, ok := ghFiles[rel]
				ghMu.Unlock()
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"Not Found"}`))
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"sha":      f.SHA,
					"encoding": "base64",
					"content":  base64.StdEncoding.EncodeToString(f.Content),
				})
				return
			}
			if r.Method == http.MethodPut {
				ghPutCount.Add(1)
				var req struct {
					Message string `json:"message"`
					Content string `json:"content"`
					SHA     string `json:"sha"`
					Branch  string `json:"branch"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				raw, _ := base64.StdEncoding.DecodeString(req.Content)
				if strings.HasPrefix(rel, "raw_chats/private/conflict_test") && force409Once.CompareAndSwap(true, false) {
					// Simulate concurrent remote push with another message!
					ghMu.Lock()
					ghFiles[rel] = struct {
						SHA     string
						Content []byte
					}{
						SHA:     "sha_remote_concurrent",
						Content: []byte("# 私聊冲突合并测试\n\n- [09:00] 客户：远端已有的一条消息 <!-- mid:m_remote_0 -->\n"),
					}
					ghMu.Unlock()
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"message":"conflict sha mismatch"}`))
					return
				}
				ghMu.Lock()
				cur, exists := ghFiles[rel]
				if exists && req.SHA != cur.SHA {
					ghMu.Unlock()
					w.WriteHeader(http.StatusConflict)
					_, _ = w.Write([]byte(`{"message":"sha mismatch"}`))
					return
				}
				newSHA := fmt.Sprintf("sha_%d", ghPutCount.Load())
				ghFiles[rel] = struct {
					SHA     string
					Content []byte
				}{SHA: newSHA, Content: raw}
				ghMu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"content": map[string]any{"sha": newSHA}})
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer ghSrv.Close()

	vaultDir := t.TempDir()
	vs := NewVaultService(nil, vaultDir)
	vs.apiBase = ghSrv.URL

	// Public repo MUST be strictly rejected!
	pubCfg := DefaultConfig()
	pubCfg.AIReplyVaultRepo = "demo-org/public-repo"
	pubCfg.AIReplyVaultToken = "test-vault-pat-123"
	if okPriv, _, err := vs.VerifyPrivateRepo(context.Background(), pubCfg, true); err == nil || okPriv {
		t.Fatalf("expected VerifyPrivateRepo to REJECT public repo, got okPriv=%v err=%v", okPriv, err)
	}
	if ghPutCount.Load() != 0 {
		t.Fatalf("expected 0 PUT calls to public repo, got %d", ghPutCount.Load())
	}

	// Private repo MUST pass & resolve HTTP 409 via lossless MergeRawChatMarkdown!
	privCfg := DefaultConfig()
	privCfg.AIReplyVaultRepo = "demo-org/private-vault"
	privCfg.AIReplyVaultToken = "test-vault-pat-123"
	if okPriv, full, err := vs.VerifyPrivateRepo(context.Background(), privCfg, true); err != nil || !okPriv || full != "demo-org/private-vault" {
		t.Fatalf("expected VerifyPrivateRepo to accept private repo, got okPriv=%v full=%q err=%v", okPriv, full, err)
	}
	localConflict := []byte("# 私聊冲突合并测试\n\n- [09:05] 人工(我方)：本地新增的一条消息 <!-- mid:m_local_1 -->\n")
	if _, err := vs.UpsertVaultFile(context.Background(), privCfg, "raw_chats/private/conflict_test.md", localConflict, "test 409 merge", MergeRawChatMarkdown); err != nil {
		t.Fatalf("expected HTTP 409 conflict auto-merge retry to succeed, got err=%v", err)
	}
	ghMu.Lock()
	mergedRemote := string(ghFiles["raw_chats/private/conflict_test.md"].Content)
	ghMu.Unlock()
	if !strings.Contains(mergedRemote, "m_remote_0") || !strings.Contains(mergedRemote, "m_local_1") {
		t.Fatalf("expected lossless 409 merge containing both remote and local mids, got:\n%s", mergedRemote)
	}

	// ExportSyncZip MUST strip AIReplyVaultToken AND include memory_learned.md + silent watermarks + playbook scenes.json!
	zipSrcDir := t.TempDir()
	_, _ = AppendLearnedMemoryWithID(zipSrcDir, "prop_zip_1", "测试学习增量", "- 保持短句口语")
	_ = os.WriteFile(filepath.Join(zipSrcDir, autoReplySilentWatermarksFileName), []byte(`{"chat_x":{"chat_id":"chat_x","last_observed_mid":"m1"}}`), 0600)
	pbSrc := NewPlaybookBanditStore(nil, zipSrcDir, NewVaultService(nil, zipSrcDir))
	pbSrc.RecordObservedHumanTurn("提现提示余额不足怎么回事", []string{"有在途订单占用余额，结算后就能提"}, "chat_x:m1")
	zipCfg := DefaultConfig()
	zipCfg.AIReplyVaultRepo = "demo-org/private-vault"
	zipCfg.AIReplyVaultToken = "SECRET_VAULT_PAT_MUST_STRIP"
	var zipBuf bytes.Buffer
	if err := ExportSyncZip(&zipBuf, zipSrcDir, zipCfg); err != nil {
		t.Fatalf("ExportSyncZip failed: %v", err)
	}
	if bytes.Contains(zipBuf.Bytes(), []byte("SECRET_VAULT_PAT_MUST_STRIP")) {
		t.Fatalf("ExportSyncZip leaked AIReplyVaultToken into zip!")
	}
	zipDstDir := t.TempDir()
	dstCurCfg := DefaultConfig()
	dstCurCfg.AIReplyVaultToken = "LOCAL_EXISTING_VAULT_PAT"
	restoredCfg, _, err := ImportSyncData(zipDstDir, zipBuf.Bytes(), dstCurCfg)
	if err != nil {
		t.Fatalf("ImportSyncData failed: %v", err)
	}
	if restoredCfg.AIReplyVaultToken != "LOCAL_EXISTING_VAULT_PAT" {
		t.Fatalf("expected ImportSyncData to preserve local AIReplyVaultToken, got %q", restoredCfg.AIReplyVaultToken)
	}
	if !strings.Contains(LoadLearnedMemory(zipDstDir), "保持短句口语") {
		t.Fatalf("expected memory_learned.md restored from zip")
	}
	pbDst := NewPlaybookBanditStore(nil, zipDstDir, NewVaultService(nil, zipDstDir))
	if pbDst.Snapshot(restoredCfg).TotalScenes == 0 {
		t.Fatalf("expected playbook_bank/scenes.json restored from zip")
	}

	// 3. Live Chrome Silent-Scan Learning Mode + Physical Hard Send Lock + Auto-Upload + Strict 3-Tier Waterfall
	if env := InspectBrowserEnv(t.TempDir(), ""); env.Ready {
		const mockV200IMHTML = `<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>Mock Tio-IM v2.0.0</title></head>
<body>
<div id="app">
  <div class="navbar"></div>
  <div id="tioim-chat-list"></div>
  <div class="chat-header"><span id="activeTitle"></span></div>
  <ul id="msgcontainer"></ul>
  <div id="chat-editor" contenteditable="true" style="width:300px;height:60px;border:1px solid #ccc;"></div>
  <div class="chat-send-bot"><button class="primarybtn" id="sendBtn" type="button">发送</button></div>
</div>
<script>
window.__sentLog = [];
window.__openedChats = [];
const messagesByChat = {
  "chat_unread_reddot": [
    { mid: "mr_1", type: 2, ct: 1, uid: "u_red", nick: "VIP-未读红点测试", c: "请问现在能办理吗", t: "10:01" }
  ],
  "chat_read_private": [
    { mid: "mp_1", type: 2, ct: 1, uid: "u_priv", nick: "VIP-已读私聊样本", c: "提现提示余额不足怎么回事呀", t: "09:10" },
    { mid: "mp_2", type: 1, ct: 1, uid: "me_999", nick: "我", c: "有在途订单占用了余额，等这笔结算完就能正常提现", t: "09:11" }
  ],
  "chat_muted_group": [
    { mid: "mg_1", type: 2, ct: 1, uid: "u_grp", nick: "群管理员", c: "今天晚上19点照常在官方群发布通知，请大家准时上线看群", t: "09:30" }
  ],
  "chat_tier3_unknown": [
    { mid: "mt3_1", type: 2, ct: 1, uid: "u_t3", nick: "VIP-无答案测试", c: "火星基地明年门票多少钱一张", t: "10:10" }
  ],
  "chat_tier2_doc": [
    { mid: "mt2_1", type: 2, ct: 1, uid: "u_t2", nick: "VIP-文档命中测试", c: "怎么修改登录密码呀", t: "10:12" }
  ],
  "chat_tier1_grad": [
    { mid: "mt1_1", type: 2, ct: 1, uid: "u_t1", nick: "VIP-已毕业自发测试", c: "提现提示余额不足怎么回事", t: "10:15" }
  ],
  "chat_tier1_risk": [
    { mid: "mrisk_1", type: 2, ct: 1, uid: "u_rk", nick: "VIP-高敏拦截测试", c: "提现提示余额不足我要申请退款", t: "10:18" }
  ]
};
const chatList = [
  { id: "chat_unread_reddot", name: "VIP-未读红点测试", chatmode: 1, notreadcount: 3, msgfreeflag: 2, lastmsgid: "mr_1", lastmsguid: "u_red", msgresume: "请问现在能办理吗", sendtime: "10:01" },
  { id: "chat_read_private", name: "VIP-已读私聊样本", chatmode: 1, notreadcount: 0, msgfreeflag: 2, lastmsgid: "mp_2", lastmsguid: "me_999", msgresume: "有在途订单占用了余额", sendtime: "09:11" },
  { id: "chat_muted_group", name: "官方通知群", chatmode: 2, notreadcount: 5, msgfreeflag: 1, lastmsgid: "mg_1", lastmsguid: "u_grp", msgresume: "今天晚上19点照常通知", sendtime: "09:30" },
  { id: "chat_tier3_unknown", name: "VIP-无答案测试", chatmode: 1, notreadcount: 1, msgfreeflag: 2, lastmsgid: "mt3_1", lastmsguid: "u_t3", msgresume: "火星基地明年门票多少钱一张", sendtime: "10:10" },
  { id: "chat_tier2_doc", name: "VIP-文档命中测试", chatmode: 1, notreadcount: 1, msgfreeflag: 2, lastmsgid: "mt2_1", lastmsguid: "u_t2", msgresume: "怎么修改登录密码呀", sendtime: "10:12" },
  { id: "chat_tier1_grad", name: "VIP-已毕业自发测试", chatmode: 1, notreadcount: 1, msgfreeflag: 2, lastmsgid: "mt1_1", lastmsguid: "u_t1", msgresume: "提现提示余额不足怎么回事", sendtime: "10:15" },
  { id: "chat_tier1_risk", name: "VIP-高敏拦截测试", chatmode: 1, notreadcount: 1, msgfreeflag: 2, lastmsgid: "mrisk_1", lastmsguid: "u_rk", msgresume: "提现提示余额不足我要申请退款", sendtime: "10:18" }
];
const store = {
  state: {
    User: { currUid: "me_999" },
    Ws: { chatList: chatList, chatOn: "", MessageList: [] }
  }
};
function renderMsgs() {
  const ul = document.getElementById("msgcontainer");
  ul.innerHTML = "";
  for (const m of store.state.Ws.MessageList) {
    const li = document.createElement("li");
    li.className = "msg-col " + (m.type === 1 ? "msg-right-col" : "msg-left-col");
    li.setAttribute("mid", m.mid || "");
    li.textContent = m.c || "";
    ul.appendChild(li);
  }
}
const chatListComp = {
  chatList: chatList,
  chatColClick: function(item) {
    window.__openedChats.push(item.id);
    store.state.Ws.chatOn = item.id;
    item.notreadcount = 0;
    store.state.Ws.MessageList = (messagesByChat[item.id] || []).slice();
    document.getElementById("activeTitle").textContent = item.name;
    renderMsgs();
  }
};
document.getElementById("app").__vue__ = { $store: store, $children: [chatListComp] };
document.getElementById("sendBtn").addEventListener("click", () => {
  const ed = document.getElementById("chat-editor");
  const txt = (ed.innerText || "").trim();
  if (!txt) return;
  window.__sentLog.push({ chat_id: store.state.Ws.chatOn, text: txt });
  ed.innerText = "";
});
</script>
</body></html>`

		imSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(mockV200IMHTML))
		}))
		defer imSrv.Close()

		llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			rawReq, _ := json.Marshal(body)
			reqStr := string(rawReq)
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(reqStr, "火星基地") {
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"thought\":\"文档中没有火星基地门票相关信息\",\"answer_found_in_docs\":false,\"should_reply\":false,\"needs_human\":true,\"segments\":[],\"reason\":\"文档无此答案\"}"}}]}`))
				return
			}
			if strings.Contains(reqStr, "修改登录密码") {
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"thought\":\"命中快捷Q&A修改密码条目\",\"answer_found_in_docs\":true,\"doc_evidence\":\"快捷Q&A：修改登录密码\",\"should_reply\":true,\"needs_human\":false,\"intent_summary\":\"询问修改登录密码步骤\",\"segments\":[\"点右下角我的，进设置里的账号安全就能改登录密码\"],\"reason\":\"文档有明确依据\"}"}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"thought\":\"参考回复\",\"answer_found_in_docs\":true,\"doc_evidence\":\"测试档案\",\"should_reply\":true,\"needs_human\":false,\"intent_summary\":\"常规咨询\",\"segments\":[\"稍等我帮你看下\"],\"reason\":\"常规\"}"}}]}`))
		}))
		defer llmSrv.Close()

		appDir := t.TempDir()
		bot := NewBot(appDir, false)
		defer bot.CloseBrowser()
		svc := bot.AutoReply
		svc.Vault.apiBase = ghSrv.URL

		cfg := DefaultConfig()
		cfg.URL = imSrv.URL
		cfg.AIReplyMode = "graduated_auto"
		cfg.AIReplyKeywords = "VIP"
		cfg.AIReplySilentLearnEnabled = true
		cfg.AIReplySilentLearnIntervalMin = 2
		cfg.AIReplySilentGroupEnabled = true
		cfg.AIReplySilentAllowMutedGroupUnread = true // legacy v2.0.0 opt-in path
		cfg.AIReplySilentHotCooldownSec = 0           // deterministic regardless of wall clock
		cfg.AIReplySilentGroupKeywords = "官方通知群"
		cfg.AIReplyVaultAutoUpload = true
		cfg.AIReplyVaultRepo = "demo-org/private-vault"
		cfg.AIReplyVaultToken = "test-vault-pat-123"
		cfg.AIReplyExitChatAfterReply = false
		cfg.AIReplyThinkDelayMin = 0
		cfg.AIReplyThinkDelayMax = 0
		cfg.AIReplyPrimaryProto = "openai"
		cfg.AIReplyPrimaryURL = llmSrv.URL
		cfg.AIReplyPrimaryModel = "mock-llm"
		cfg.AIReplyPrimaryKey = "dummy-key"
		cfg.AIReplyQuickQAs = []QuickQAItem{{
			ID:       "qa_pwd",
			Question: "怎么修改登录密码",
			Answer:   "点右下角我的，进设置里的账号安全就能改登录密码",
		}}
		cfg.Normalize()

		browserCtx, _, err := bot.ensureBrowser(cfg, false)
		if err != nil {
			t.Fatalf("ensureBrowser failed: %v", err)
		}
		navCtx, navCancel := context.WithTimeout(browserCtx, 10*time.Second)
		_, navErr := chromedp.Run(navCtx, chromedp.Navigate(imSrv.URL))
		navCancel()
		if navErr != nil {
			t.Fatalf("navigate failed: %v", navErr)
		}

		// Engage Silent-Scan Learning Mode (HARD SEND LOCK!)
		svc.mu.Lock()
		svc.running = true
		svc.silentLearnOnly = true
		svc.status.Running = true
		svc.status.SilentLearnOnly = true
		svc.status.Mode = "silent_learn"
		svc.mu.Unlock()

		// Direct forced send attempt MUST be physically blocked!
		svc.opMu.Lock()
		lockErr := svc.sendSegmentsToChatLocked(context.Background(), browserCtx, "chat_unread_reddot", "VIP-未读红点测试", []string{"绝不能发送"})
		svc.opMu.Unlock()
		if lockErr == nil || !strings.Contains(lockErr.Error(), "静默") {
			t.Fatalf("expected physical send lock to block outbound message in silent learning mode, got err=%v", lockErr)
		}

		// Run silent-only scan cycle twice (1st harvests, 2nd verifies idempotent zero double-counting)
		svc.runScanCycle(context.Background(), cfg, true)
		svc.mu.Lock()
		svc.lastSilentScanAt = time.Time{} // allow immediate 2nd silent pass
		svc.mu.Unlock()
		svc.runScanCycle(context.Background(), cfg, true)

		opened, _ := chromedp.Run(browserCtx, chromedp.Evaluate[[]string](`window.__openedChats`))
		sentLog, _ := chromedp.Run(browserCtx, chromedp.Evaluate[[]map[string]string](`window.__sentLog`))
		if len(sentLog) != 0 {
			t.Fatalf("SILENT LEARN VIOLATION: expected 0 outbound messages, got %+v", sentLog)
		}
		for _, cid := range opened {
			if cid == "chat_unread_reddot" {
				t.Fatalf("SILENT LEARN VIOLATION: unread red-dot private chat was opened!")
			}
		}

		// Flush auto-queued vault uploads to Mock Private GitHub Vault!
		uploadedCnt, flushErr := svc.Vault.FlushPendingNow(context.Background(), cfg, svc.Playbook)
		if flushErr != nil || uploadedCnt == 0 {
			t.Fatalf("expected vault auto-upload to push harvested chats & playbook, uploaded=%d err=%v", uploadedCnt, flushErr)
		}
		ghMu.Lock()
		var hasPrivUpload, hasGrpUpload, hasPlaybookUpload bool
		for k, v := range ghFiles {
			if strings.HasPrefix(k, "raw_chats/private/") && strings.Contains(string(v.Content), "mp_2") {
				hasPrivUpload = true
				if strings.Count(string(v.Content), "<!-- mid:mp_2 -->") != 1 {
					ghMu.Unlock()
					t.Fatalf("expected mp_2 deduplicated to exactly 1 occurrence in vault transcript:\n%s", string(v.Content))
				}
			}
			if strings.HasPrefix(k, "raw_chats/groups/") && strings.Contains(string(v.Content), "mg_1") {
				hasGrpUpload = true
			}
			if k == playbookScenesRelPath {
				hasPlaybookUpload = true
			}
		}
		ghMu.Unlock()
		if !hasPrivUpload || !hasGrpUpload || !hasPlaybookUpload {
			t.Fatalf("expected private chat, muted group chat, and playbook uploaded to private vault: priv=%v grp=%v pb=%v", hasPrivUpload, hasGrpUpload, hasPlaybookUpload)
		}

		// Verify silent human Q&A turn counted EXACTLY ONCE in ObservedTotal (NEVER auto-graduating TotalSelections!)
		scWithdraw, scoreW, _ := svc.Playbook.MatchScene("提现提示余额不足怎么回事")
		if scWithdraw == nil || scoreW < 0.72 || scWithdraw.ObservedTotal != 1 || scWithdraw.TotalSelections != 0 {
			t.Fatalf("expected silent human Q&A turn recorded once in ObservedTotal (obs=1, picks=0), got scene=%+v score=%.2f", scWithdraw, scoreW)
		}

		// Disengage Silent-Scan Learning Mode -> test strict 3-Tier Lookup Waterfall in graduated_auto mode!
		svc.mu.Lock()
		svc.silentLearnOnly = false
		svc.running = false
		svc.status.SilentLearnOnly = false
		svc.status.Running = false
		svc.status.Mode = "graduated_auto"
		svc.mu.Unlock()

		// TIER 3: Vault miss + Docs miss -> needs_human blank alert (NEVER fabricates!)
		svc.opMu.Lock()
		dTier3 := svc.processMatchedChatLocked(context.Background(), browserCtx, cfg, UnreadChatItem{
			ID: "chat_tier3_unknown", Name: "VIP-无答案测试", ChatMode: 1, NotReadCount: 1, LastMsgID: "mt3_1",
		}, "VIP", false, "")
		svc.opMu.Unlock()
		if dTier3.LookupTier != "no_answer_human" || dTier3.Status != "needs_human" || len(dTier3.Segments) != 0 {
			t.Fatalf("Tier 3 MUST escalate to blank needs_human, got tier=%q status=%q segs=%v", dTier3.LookupTier, dTier3.Status, dTier3.Segments)
		}

		// TIER 2: Vault miss + Docs hit -> doc_grounded needs_review (NEVER auto-sends in graduated_auto!)
		svc.opMu.Lock()
		dTier2 := svc.processMatchedChatLocked(context.Background(), browserCtx, cfg, UnreadChatItem{
			ID: "chat_tier2_doc", Name: "VIP-文档命中测试", ChatMode: 1, NotReadCount: 1, LastMsgID: "mt2_1",
		}, "VIP", false, "")
		svc.opMu.Unlock()
		if dTier2.LookupTier != "doc_grounded" || dTier2.Status != "needs_review" || len(dTier2.CandidateOptions) == 0 {
			t.Fatalf("Tier 2 MUST surface needs_review doc_grounded option (NEVER auto-send), got tier=%q status=%q opts=%d", dTier2.LookupTier, dTier2.Status, len(dTier2.CandidateOptions))
		}
		// Human confirms sending Tier 2 draft -> records 1/5 into Playbook!
		if _, err := svc.ConfirmSendDraftWithOption(context.Background(), cfg, dTier2.ID, dTier2.Segments[0], dTier2.CandidateOptions[0].OptionID); err != nil {
			t.Fatalf("ConfirmSendDraftWithOption on Tier 2 failed: %v", err)
		}
		if scPwd, _, _ := svc.Playbook.MatchScene("怎么修改登录密码"); scPwd == nil || scPwd.TotalSelections != 1 {
			t.Fatalf("expected human confirmation of Tier 2 draft to record 1/5 in Playbook, got %+v", scPwd)
		}

		// TIER 1 UNGRADUATED (0/5 picks, 1 observed < 5): MUST stay needs_review with clickable options, NEVER auto-send!
		svc.opMu.Lock()
		dTier1Pre := svc.processMatchedChatLocked(context.Background(), browserCtx, cfg, UnreadChatItem{
			ID: "chat_tier1_grad", Name: "VIP-已毕业自发测试", ChatMode: 1, NotReadCount: 1, LastMsgID: "mt1_pre",
		}, "VIP", false, "")
		svc.opMu.Unlock()
		if dTier1Pre.LookupTier != "vault_review" || dTier1Pre.Status != "needs_review" || len(dTier1Pre.CandidateOptions) == 0 {
			t.Fatalf("Tier 1 ungraduated (0/5 picks) MUST surface vault_review options, got tier=%q status=%q", dTier1Pre.LookupTier, dTier1Pre.Status)
		}

		// Train scene up to 5 explicit human selections: Option A = 4 picks (80%), Option B = 1 pick (20%), plus unpicked AI Option C (0 picks)
		for i := 0; i < 4; i++ {
			svc.Playbook.RecordCardSelection(scWithdraw.ID, scWithdraw.Options[0].ID, "提现提示余额不足怎么回事", scWithdraw.Title, scWithdraw.Options[0].Segments, "card_picked")
		}
		svc.Playbook.RecordCardSelection(scWithdraw.ID, "", "提现提示余额不足怎么回事", scWithdraw.Title, []string{"正在跟单期间余额会被临时占用，结算出来就能提"}, "card_edited")
		// Inject a 0-pick unverified AI option C to prove 0-pick sentences are NEVER sampled!
		svc.Playbook.mu.Lock()
		for i := range svc.Playbook.bank.Scenes {
			if svc.Playbook.bank.Scenes[i].ID == scWithdraw.ID {
				svc.Playbook.bank.Scenes[i].Options = append(svc.Playbook.bank.Scenes[i].Options, PlaybookOption{
					ID:        "opt_unpicked_zero",
					Segments:  []string{"未经过人工点选的0次句绝不该自动发"},
					Source:    "ai_contextual",
					PickCount: 0,
				})
				recomputeSceneProbabilities(&svc.Playbook.bank.Scenes[i])
			}
		}
		svc.Playbook.mu.Unlock()

		// 1,000-Trial Monte Carlo Empirical Probability Verification (80% ± 4% / 20% ± 4% / 0% strictly!)
		scGrad, scoreGrad, _ := svc.Playbook.MatchScene("提现提示余额不足怎么回事")
		if scGrad == nil || scGrad.TotalSelections != 5 {
			t.Fatalf("expected graduated scene with 5 picks, got %+v", scGrad)
		}
		rng := rand.New(rand.NewSource(42))
		var hitsA, hitsB, hitsZero int
		for i := 0; i < 1000; i++ {
			res := svc.Playbook.EvaluateGraduationAndSample(cfg, scGrad, scoreGrad, nil, rng)
			if !res.Allowed {
				t.Fatalf("expected graduated scene allowed on trial %d, blocked=%q", i, res.BlockReason)
			}
			switch res.SelectedOption.ID {
			case scGrad.Options[0].ID:
				hitsA++
			case "opt_unpicked_zero":
				hitsZero++
			default:
				hitsB++
			}
		}
		if hitsZero != 0 {
			t.Fatalf("0-pick unverified option MUST NEVER be sampled, got %d hits", hitsZero)
		}
		rateA := float64(hitsA) / 1000.0
		rateB := float64(hitsB) / 1000.0
		if rateA < 0.76 || rateA > 0.84 || rateB < 0.16 || rateB > 0.24 {
			t.Fatalf("Monte Carlo empirical probability out of bounds: A=%.3f (want 0.80±0.04) B=%.3f (want 0.20±0.04)", rateA, rateB)
		}

		// Live Redline Override on Graduated Scene: if a new HardRedlines rule forbids the graduated phrasing, MUST block!
		cfgRedline := cfg
		cfgRedline.AIReplyHardRedlines = `严禁说“有在途订单”和“正在跟单期间”`
		redlineCheck := func(segs []string) (string, bool) {
			if issues, violated := CheckTextAgainstHardRedlines(cfgRedline, segs); violated && len(issues) > 0 {
				return issues[0], true
			}
			return "", false
		}
		if blocked := svc.Playbook.EvaluateGraduationAndSample(cfgRedline, scGrad, scoreGrad, redlineCheck, rand.New(rand.NewSource(7))); blocked.Allowed {
			t.Fatalf("expected live HardRedlines override to block outdated graduated phrasing!")
		}

		// Sensitive keyword ("退款") MUST block graduated auto-send in live processMatchedChatLocked!
		svc.opMu.Lock()
		dRisk := svc.processMatchedChatLocked(context.Background(), browserCtx, cfg, UnreadChatItem{
			ID: "chat_tier1_risk", Name: "VIP-高敏拦截测试", ChatMode: 1, NotReadCount: 1, LastMsgID: "mrisk_1",
		}, "VIP", false, "")
		svc.opMu.Unlock()
		if !dRisk.RiskAlert || dRisk.Status != "needs_review" || dRisk.ProbAutoRolled {
			t.Fatalf("sensitive keyword MUST block graduated auto-send, got risk=%v status=%q rolled=%v", dRisk.RiskAlert, dRisk.Status, dRisk.ProbAutoRolled)
		}

		// Graduated Scene Live Auto-Send in graduated_auto mode!
		svc.opMu.Lock()
		dGradAuto := svc.processMatchedChatLocked(context.Background(), browserCtx, cfg, UnreadChatItem{
			ID: "chat_tier1_grad", Name: "VIP-已毕业自发测试", ChatMode: 1, NotReadCount: 1, LastMsgID: "mt1_1",
		}, "VIP", false, "")
		svc.opMu.Unlock()
		if dGradAuto.LookupTier != "vault_graduated" || dGradAuto.Status != "sent" || !dGradAuto.ProbAutoRolled {
			t.Fatalf("expected graduated scene to auto-send probabilistically, got tier=%q status=%q rolled=%v err=%q",
				dGradAuto.LookupTier, dGradAuto.Status, dGradAuto.ProbAutoRolled, dGradAuto.ErrorMsg)
		}
	}

	// 4. Single-Customer Learned Progress Zero-Leak + Conflict-Safe ApproveAll + Revert + Compaction .bak + Bidirectional Cloud Sync
	evoDir := t.TempDir()
	_, err = AppendLearnedMemoryWithID(evoDir, "prop_clean_1", "进化增量测试1",
		"### 客户进展更新\n- **客户甲进展**：测试甲独自私人进度仅归甲\n\n### AI 自我进化优化准则\n- 回答简洁直奔主题，不绕弯子")
	if err != nil {
		t.Fatalf("AppendLearnedMemoryWithID failed: %v", err)
	}
	learnedDoc := LoadLearnedMemory(evoDir)
	chunks := SplitMemoryArchiveChunks(learnedDoc)
	foundProfileChunk := false
	for _, ch := range chunks {
		if strings.Contains(ch.Content, "测试甲独自私人进度") {
			if ch.Kind != "profile" {
				t.Fatalf("single-customer learned progress MUST be classified as kind=\"profile\" to prevent cross-customer leak, got kind=%q title=%q", ch.Kind, ch.Title)
			}
			foundProfileChunk = true
		}
	}
	if !foundProfileChunk {
		t.Fatalf("expected single-customer learned progress chunk in SplitMemoryArchiveChunks")
	}
	focusedOther, _, _, _, _ := BuildFocusedMemoryPromptDetailed(learnedDoc, "客户乙", 4000)
	if strings.Contains(focusedOther, "测试甲独自私人进度") {
		t.Fatalf("LEAK: 客户甲's learned progress leaked into 客户乙's focused prompt!\n%s", focusedOther)
	}
	if !strings.Contains(focusedOther, "回答简洁直奔主题") {
		t.Fatalf("expected global AI self-evolution style rule preserved in focused prompt:\n%s", focusedOther)
	}

	// ApproveAllPending skips conflicted proposals + RevertProposal cleanly strips anchor block!
	lsDir := t.TempDir()
	ls := NewLearningService(nil, lsDir)
	ls.mu.Lock()
	ls.proposals = []LearningProposal{
		{
			ID:        "prop_ok_1",
			Status:    "pending_approval",
			Heading:   "无冲突安全提案",
			Markdown:  "### 新增常见问题解答\n- **测试问**：安全无冲突答复内容XYZ",
			CreatedAt: "2026-12-03 10:00:00",
		},
		{
			ID:               "prop_bad_2",
			Status:           "pending_approval",
			Heading:          "带红线冲突警示提案",
			Markdown:         "### 话术参考\n- 不合规草稿内容",
			ConflictWarnings: []string{"触犯硬性业务红线"},
			CreatedAt:        "2026-12-03 10:01:00",
		},
	}
	ls.mu.Unlock()
	approvedCnt, skippedCnt, err := ls.ApproveAllPending(context.Background(), DefaultConfig())
	if err != nil || approvedCnt != 1 || skippedCnt != 1 {
		t.Fatalf("expected ApproveAllPending(approved=1, skipped=1), got approved=%d skipped=%d err=%v", approvedCnt, skippedCnt, err)
	}
	if !strings.Contains(LoadLearnedMemory(lsDir), "安全无冲突答复内容XYZ") {
		t.Fatalf("expected clean proposal written into memory_learned.md")
	}
	if _, _, err := ls.RevertProposal(context.Background(), DefaultConfig(), "prop_ok_1"); err != nil {
		t.Fatalf("RevertProposal failed: %v", err)
	}
	if strings.Contains(LoadLearnedMemory(lsDir), "安全无冲突答复内容XYZ") {
		t.Fatalf("expected RevertProposal to cleanly remove prop_ok_1 block from memory_learned.md")
	}

	// SaveLearnedMemoryRaw compaction creates .bak backup
	_, _ = AppendLearnedMemoryWithID(lsDir, "prop_compact_a", "旧内容", "- 旧内容1")
	if _, err := SaveLearnedMemoryRaw(lsDir, "## 瘦身整合后\n- 精简新规则"); err != nil {
		t.Fatalf("SaveLearnedMemoryRaw failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(lsDir, memoryLearnedFileName+".bak")); err != nil {
		t.Fatalf("expected memory_learned.md.bak created on compaction save: %v", err)
	}

	// Bidirectional Cloud Sync of /api/ai/memory/learned and /api/ai/playbook/scenes/sync
	var cloudMu sync.Mutex
	cloudLearned := "## 云端已有进化记忆\n- 云端规则A"
	cloudPB := PlaybookBank{
		Version: 1,
		Scenes: []PlaybookScene{{
			ID:              "sc_cloud_only",
			Title:           "云端独有场景",
			Keywords:        []string{"云端", "测试"},
			TotalSelections: 2,
			AutoEnabled:     true,
			Options: []PlaybookOption{{
				ID:          "opt_c1",
				Segments:    []string{"云端独有话术"},
				PickCount:   2,
				Probability: 1.0,
			}},
		}},
	}
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sync/import":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "stats": SyncImportStats{ConfigRestored: true}})
		case "/api/sync/manifest":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "manifest": SyncManifest{Version: "2.0.0", Config: DefaultConfig()}})
		case "/api/ai/memory":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "content": "# 云端主档案\n- 规则1"})
		case "/api/ai/memory/learned":
			cloudMu.Lock()
			defer cloudMu.Unlock()
			if r.Method == http.MethodPost {
				var req struct {
					Content string `json:"content"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				cloudLearned = req.Content
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "content": cloudLearned})
		case "/api/ai/playbook/scenes/sync":
			cloudMu.Lock()
			defer cloudMu.Unlock()
			var incoming PlaybookBank
			_ = json.NewDecoder(r.Body).Decode(&incoming)
			cloudPB = mergePlaybookBanks(cloudPB, incoming)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "bank": cloudPB})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cloudSrv.Close()

	syncLocalDir := t.TempDir()
	_, _ = SaveLearnedMemoryRaw(syncLocalDir, "## 本机进化记忆\n- 本机规则B")
	localPB := NewPlaybookBanditStore(nil, syncLocalDir, NewVaultService(nil, syncLocalDir))
	localPB.RecordObservedHumanTurn("本地提现手续费怎么处理", []string{"提现按正常规则扣除手续费，到账后会明细显示"}, "loc:m1")
	if _, err := PushDataToRemoteServer(context.Background(), syncLocalDir, cloudSrv.URL, "tok", DefaultConfig(), nil); err != nil {
		t.Fatalf("PushDataToRemoteServer failed: %v", err)
	}
	cloudMu.Lock()
	pushedLearned := cloudLearned
	pushedScenes := len(cloudPB.Scenes)
	cloudMu.Unlock()
	if !strings.Contains(pushedLearned, "本机规则B") || pushedScenes < 2 {
		t.Fatalf("expected bidirectional push of learned memory + merged playbook scenes (got %d scenes, learned=%q)", pushedScenes, pushedLearned)
	}

	pullDstDir := t.TempDir()
	_, pullStats, err := PullDataFromRemoteServer(context.Background(), pullDstDir, cloudSrv.URL, "tok", DefaultConfig(), nil)
	if err != nil {
		t.Fatalf("PullDataFromRemoteServer failed: %v", err)
	}
	if !pullStats.LearnedSynced || pullStats.PlaybookScenesSynced < 2 {
		t.Fatalf("expected PullDataFromRemoteServer to sync learned memory and playbook, got stats=%+v", pullStats)
	}
	pulledPB := NewPlaybookBanditStore(nil, pullDstDir, NewVaultService(nil, pullDstDir))
	if pulledPB.Snapshot(DefaultConfig()).TotalScenes < 2 {
		t.Fatalf("expected pulled playbook to contain merged cloud+local scenes, got %d", pulledPB.Snapshot(DefaultConfig()).TotalScenes)
	}
}

func TestV201ZeroTokenCloudRelayBackfillAndSSHPrivateGuard(t *testing.T) {
	// 1. Path traversal & whitelist guard + .vault_ssh_key MUST NEVER be exported in ZIP
	for _, bad := range []string{
		"", "../etc/passwd", "/etc/passwd", "raw_chats/private/../../evil.md",
		".vault_ssh_key", "config.json", "raw_chats/private/sub/deep.md", "raw_chats/private/a.exe",
	} {
		if _, ok := isValidVaultRelPath(bad); ok {
			t.Fatalf("isValidVaultRelPath MUST reject unsafe path %q", bad)
		}
	}
	for _, good := range []string{
		"raw_chats/private/chat_1.md",
		"raw_chats/private/2026-12/chat_1.md",
		"raw_chats/groups/grp_1.md",
		"raw_chats/groups/2026-12/grp_1.md",
		"playbook_bank/scenes.json",
		"knowledge/learned_memory.md",
	} {
		if _, ok := isValidVaultRelPath(good); !ok {
			t.Fatalf("isValidVaultRelPath should accept valid path %q", good)
		}
	}

	sshLeakDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(sshLeakDir, vaultSSHKeyFileName), []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nTOP_SECRET_SSH_KEY_NEVER_EXPORT\n-----END OPENSSH PRIVATE KEY-----\n"), 0600)
	var zipBuf bytes.Buffer
	if err := ExportSyncZip(&zipBuf, sshLeakDir, DefaultConfig()); err != nil {
		t.Fatalf("ExportSyncZip failed: %v", err)
	}
	if bytes.Contains(zipBuf.Bytes(), []byte("TOP_SECRET_SSH_KEY_NEVER_EXPORT")) {
		t.Fatalf("ExportSyncZip leaked .vault_ssh_key into backup archive!")
	}

	// 2. Cloud Server with passwordless SSH Deploy Key + Real Bare Git Repo + Anonymous Non-Public Guard
	anonGHSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/demo-org/public-repo":
			_ = json.NewEncoder(w).Encode(map[string]any{"full_name": "demo-org/public-repo", "private": false})
		case "/repos/demo-org/private-vault":
			// GitHub hides private repositories behind HTTP 404 for anonymous requests!
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer anonGHSrv.Close()

	bareRepoDir := filepath.Join(t.TempDir(), "remote_private_vault.git")
	if out, err := exec.Command("git", "init", "--bare", bareRepoDir).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare failed: %s (%v)", string(out), err)
	}

	cloudDir := t.TempDir()
	cloudVault := NewVaultService(nil, cloudDir)
	cloudVault.apiBase = anonGHSrv.URL
	cloudVault.gitRemoteOverride = bareRepoDir
	cloudPB := NewPlaybookBanditStore(nil, cloudDir, cloudVault)

	// Public repo MUST be strictly blocked even under git_ssh mode!
	pubCloudCfg := DefaultConfig()
	pubCloudCfg.AIReplyVaultRepo = "demo-org/public-repo"
	pubCloudCfg.AIReplyVaultBranch = "main"
	if cloudVault.ResolveTransportMode(pubCloudCfg) != "git_ssh" {
		t.Fatalf("expected git_ssh transport mode on cloud server, got %q", cloudVault.ResolveTransportMode(pubCloudCfg))
	}
	if _, _, err := cloudVault.SyncAllWithGitHub(context.Background(), pubCloudCfg, cloudPB); err == nil || !strings.Contains(err.Error(), "公开") {
		t.Fatalf("expected git_ssh mode to BLOCK public repository push, got err=%v", err)
	}

	cloudCfg := DefaultConfig()
	cloudCfg.AIReplyVaultRepo = "demo-org/private-vault"
	cloudCfg.AIReplyVaultBranch = "main"
	cloudCfg.AIReplyVaultAutoUpload = true

	// Spin up live mock AutoChat Cloud Server exposing /api/ai/vault/{manifest,relay-push,relay-pull}
	const wantSyncTok = "cloud-sync-pass-xyz"
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(authTokenHeader) != wantSyncTok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error":"unauthorized"}`))
			return
		}
		switch r.URL.Path {
		case "/api/ai/vault/manifest":
			_ = json.NewEncoder(w).Encode(VaultManifestResponse{
				Ok:    true,
				Files: cloudVault.BuildLocalVaultManifest(),
				Vault: cloudVault.Snapshot(cloudCfg),
			})
		case "/api/ai/vault/relay-push":
			var req struct {
				Files []VaultRelayFile `json:"files"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			acc, vSnap, pbSnap, err := cloudVault.ReceiveRelayPush(r.Context(), cloudCfg, cloudPB, req.Files)
			if err != nil {
				_ = json.NewEncoder(w).Encode(VaultRelayPushResponse{Ok: false, Error: err.Error()})
				return
			}
			_ = json.NewEncoder(w).Encode(VaultRelayPushResponse{Ok: true, Accepted: acc, Vault: vSnap, Playbook: pbSnap})
		case "/api/ai/vault/relay-pull":
			var req struct {
				Hashes map[string]string `json:"hashes"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(VaultRelayPullResponse{
				Ok:    true,
				Files: cloudVault.BuildRelayPullFiles(req.Hashes),
				Vault: cloudVault.Snapshot(cloudCfg),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cloudSrv.Close()

	// 3. Desktop PC #1: ZERO GitHub Token! Has 5 pre-existing offline chats (simulating 51 accumulated chats!) + 1 playbook scene
	desktop1Dir := t.TempDir()
	desktop1Vault := NewVaultService(nil, desktop1Dir)
	desktop1PB := NewPlaybookBanditStore(nil, desktop1Dir, desktop1Vault)
	for i := 1; i <= 5; i++ {
		_, _, err := desktop1Vault.AppendRawChatTranscript("private", fmt.Sprintf("c_%d", i), fmt.Sprintf("离线客户%d", i), []ChatMessageContext{
			{Mid: fmt.Sprintf("m_%d_1", i), Role: "customer", Text: "请问提现怎么操作", Time: "10:00"},
			{Mid: fmt.Sprintf("m_%d_2", i), Role: "self", Text: "满800在余额页点提现即可", Time: "10:01"},
		})
		if err != nil {
			t.Fatalf("AppendRawChatTranscript %d failed: %v", i, err)
		}
	}
	desktop1PB.RecordObservedHumanTurn("请问提现怎么操作", []string{"满800在余额页点提现即可"}, "c_1:m_1_2")
	// Clear in-memory pendingPaths to simulate app restart after offline collection (just like user's 51 chats!)
	desktop1Vault.mu.Lock()
	desktop1Vault.pendingPaths = make(map[string]string)
	desktop1Vault.mu.Unlock()

	desktop1Cfg := DefaultConfig()
	desktop1Cfg.SyncServerURL = cloudSrv.URL
	desktop1Cfg.SyncToken = wantSyncTok
	desktop1Cfg.AIReplyVaultToken = "" // ZERO GitHub Token!
	desktop1Cfg.AIReplyVaultRepo = ""  // ZERO GitHub Repo required on desktop!
	if mode := desktop1Vault.ResolveTransportMode(desktop1Cfg); mode != "cloud_relay" {
		t.Fatalf("expected desktop zero-token mode cloud_relay, got %q", mode)
	}
	if !desktop1Vault.IsConfigured(desktop1Cfg) {
		t.Fatalf("expected desktop VaultService.IsConfigured == true under cloud_relay")
	}

	// FlushPendingNow with empty pendingPaths MUST automatically backfill all 5 pre-existing offline chats + playbook!
	uploaded, err := desktop1Vault.FlushPendingNow(context.Background(), desktop1Cfg, desktop1PB)
	if err != nil || uploaded < 6 {
		t.Fatalf("expected automatic zero-token backfill of 5 chats + playbook (>=6 files), got uploaded=%d err=%v", uploaded, err)
	}
	cloudStats := cloudVault.Snapshot(cloudCfg)
	if cloudStats.ArchivedPrivateChats != 5 || cloudStats.ArchivedMessages != 10 {
		t.Fatalf("expected cloud server to receive all 5 private chats (10 msgs), got %+v", cloudStats)
	}
	if cloudPB.Snapshot(cloudCfg).TotalScenes == 0 {
		t.Fatalf("expected cloud PlaybookBanditStore to merge desktop scene")
	}

	// Re-sync immediately MUST be a no-op (0 redundant uploads!)
	rePush, _, err := desktop1Vault.SyncAllWithGitHub(context.Background(), desktop1Cfg, desktop1PB)
	if err != nil || rePush != 0 {
		t.Fatalf("expected idempotent 0-push on unchanged re-sync, got rePush=%d err=%v", rePush, err)
	}

	// 4. Cloud Server automatically pushes all received files via passwordless git_ssh to bare Git repo!
	gitPushed, _, err := cloudVault.SyncAllWithGitHub(context.Background(), cloudCfg, cloudPB)
	if err != nil || gitPushed < 6 {
		t.Fatalf("expected cloud git_ssh push of >=6 files to bare private repo, got pushed=%d err=%v", gitPushed, err)
	}
	// Verify remote bare repo actually received commits and chat content!
	checkClone := filepath.Join(t.TempDir(), "verify_clone")
	if out, err := exec.Command("git", "clone", "-b", "main", bareRepoDir, checkClone).CombinedOutput(); err != nil {
		t.Fatalf("verify git clone from bare repo failed: %s (%v)", string(out), err)
	}
	var privRelPaths []string
	_ = filepath.WalkDir(filepath.Join(checkClone, "raw_chats", "private"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}
		if rel, rerr := filepath.Rel(checkClone, p); rerr == nil {
			privRelPaths = append(privRelPaths, filepath.ToSlash(rel))
		}
		return nil
	})
	if len(privRelPaths) != 5 {
		t.Fatalf("expected 5 private chat markdown files committed in bare Git repo, got %d (%v)", len(privRelPaths), privRelPaths)
	}

	// Simulate concurrent remote commit on bare repo + new local cloud message -> lossless git_ssh merge!
	sampleRel := privRelPaths[0]
	remFilePath := filepath.Join(checkClone, filepath.FromSlash(sampleRel))
	origBytes, _ := os.ReadFile(remFilePath)
	_ = os.WriteFile(remFilePath, append(origBytes, []byte("- [10:05] **客户**：远端并行写入消息 <!-- mid:m_remote_git -->\n")...), 0600)
	_, _ = exec.Command("git", "-C", checkClone, "config", "user.name", "Other").CombinedOutput()
	_, _ = exec.Command("git", "-C", checkClone, "config", "user.email", "other@local").CombinedOutput()
	_, _ = exec.Command("git", "-C", checkClone, "add", "-A").CombinedOutput()
	_, _ = exec.Command("git", "-C", checkClone, "commit", "-m", "remote concurrent update").CombinedOutput()
	if out, err := exec.Command("git", "-C", checkClone, "push", "origin", "main").CombinedOutput(); err != nil {
		t.Fatalf("simulate remote push failed: %s (%v)", string(out), err)
	}
	locCloudFile := cloudVault.LocalPath(sampleRel)
	locOrig, _ := os.ReadFile(locCloudFile)
	_ = os.WriteFile(locCloudFile, append(locOrig, []byte("- [10:06] **人工(我方)**：本地并行写入消息 <!-- mid:m_local_git -->\n")...), 0600)

	if _, _, err := cloudVault.SyncAllWithGitHub(context.Background(), cloudCfg, cloudPB); err != nil {
		t.Fatalf("expected git_ssh concurrent merge push to succeed, got err=%v", err)
	}
	mergedLocal, _ := os.ReadFile(locCloudFile)
	if !strings.Contains(string(mergedLocal), "m_remote_git") || !strings.Contains(string(mergedLocal), "m_local_git") {
		t.Fatalf("expected lossless git_ssh merge retaining both remote and local mids, got:\n%s", string(mergedLocal))
	}

	// 5. Brand-new Desktop PC #2 (ZERO GitHub Token!) pulls all 5 private chats & playbook cleanly from Cloud!
	desktop2Dir := t.TempDir()
	desktop2Vault := NewVaultService(nil, desktop2Dir)
	desktop2PB := NewPlaybookBanditStore(nil, desktop2Dir, desktop2Vault)
	_, pulled2, err := desktop2Vault.SyncAllWithGitHub(context.Background(), desktop1Cfg, desktop2PB)
	if err != nil || pulled2 < 6 {
		t.Fatalf("expected new PC #2 zero-token relay pull to restore >=6 files, got pulled=%d err=%v", pulled2, err)
	}
	d2Snap := desktop2Vault.Snapshot(desktop1Cfg)
	if d2Snap.ArchivedPrivateChats != 5 || !d2Snap.RemoteGitHubMirror || d2Snap.RemoteGitHubRepo != "demo-org/private-vault" {
		t.Fatalf("expected desktop #2 to have 5 chats & reflect cloud GitHub mirror status, got %+v", d2Snap)
	}
}

func TestV202RemoteSyncTriggersVaultBackfillAndBroadcast(t *testing.T) {
	cloudDir := t.TempDir()
	cloudVault := NewVaultService(nil, cloudDir)
	cloudPB := NewPlaybookBanditStore(nil, cloudDir, cloudVault)
	cloudCfg := DefaultConfig()
	cloudCfg.AIReplyVaultAutoUpload = false
	const syncTok = "demo-v202-sync-pass"

	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(authTokenHeader) != syncTok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error":"unauthorized"}`))
			return
		}
		switch r.URL.Path {
		case "/api/ai/vault/manifest":
			_ = json.NewEncoder(w).Encode(VaultManifestResponse{
				Ok:    true,
				Files: cloudVault.BuildLocalVaultManifest(),
				Vault: cloudVault.Snapshot(cloudCfg),
			})
		case "/api/ai/vault/relay-push":
			var req struct {
				Files []VaultRelayFile `json:"files"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			acc, vSnap, pbSnap, err := cloudVault.ReceiveRelayPush(r.Context(), cloudCfg, cloudPB, req.Files)
			if err != nil {
				_ = json.NewEncoder(w).Encode(VaultRelayPushResponse{Ok: false, Error: err.Error()})
				return
			}
			_ = json.NewEncoder(w).Encode(VaultRelayPushResponse{Ok: true, Accepted: acc, Vault: vSnap, Playbook: pbSnap})
		default:
			http.NotFound(w, r)
		}
	}))
	defer cloudSrv.Close()

	// Desktop begins in local_only with 3 pre-accumulated private chats and initialBackfillDone already true
	deskDir := t.TempDir()
	deskVault := NewVaultService(nil, deskDir)
	deskPB := NewPlaybookBanditStore(nil, deskDir, deskVault)
	for i := 1; i <= 3; i++ {
		if _, _, err := deskVault.AppendRawChatTranscript("private", fmt.Sprintf("local_%d", i), fmt.Sprintf("待补传客户%d", i), []ChatMessageContext{
			{Mid: fmt.Sprintf("lm_%d_1", i), Role: "customer", Text: "请问周末可以下单吗", Time: "11:00"},
			{Mid: fmt.Sprintf("lm_%d_2", i), Role: "self", Text: "周末休市，工作日正常交易", Time: "11:01"},
		}); err != nil {
			t.Fatalf("AppendRawChatTranscript %d failed: %v", i, err)
		}
	}
	deskVault.mu.Lock()
	deskVault.pendingPaths = make(map[string]string)
	deskVault.initialBackfillDone = true
	deskVault.lastError = "此前未连接云端"
	deskVault.mu.Unlock()

	localCfg := DefaultConfig()
	if mode := deskVault.ResolveTransportMode(localCfg); mode != "local_only" {
		t.Fatalf("expected initial desktop mode local_only, got %q", mode)
	}

	// Simulate user binding cloud server via inline quick-bind or /api/sync/remote-push|pull
	boundCfg := localCfg
	boundCfg.SyncServerURL = cloudSrv.URL
	boundCfg.SyncToken = syncTok
	deskVault.NotifyTransportChanged()

	deskVault.mu.Lock()
	backfillReset := !deskVault.initialBackfillDone
	errCleared := deskVault.lastError == ""
	deskVault.mu.Unlock()
	if !backfillReset || !errCleared {
		t.Fatalf("expected NotifyTransportChanged to reset backfill gate and clear lastError, got reset=%v errCleared=%v", backfillReset, errCleared)
	}
	select {
	case <-deskVault.flushNotify:
	default:
		t.Fatalf("expected NotifyTransportChanged to signal flushNotify channel")
	}

	pushed, err := deskVault.FlushPendingNow(context.Background(), boundCfg, deskPB)
	if err != nil || pushed < 3 {
		t.Fatalf("expected NotifyTransportChanged + FlushPendingNow to backfill 3 offline chats, got pushed=%d err=%v", pushed, err)
	}
	if snap := cloudVault.Snapshot(cloudCfg); snap.ArchivedPrivateChats != 3 || snap.ArchivedMessages != 6 {
		t.Fatalf("expected cloud to receive all 3 private chats (6 msgs), got %+v", snap)
	}
	if dSnap := deskVault.Snapshot(boundCfg); dSnap.TransportMode != "cloud_relay" || !dSnap.Configured || !dSnap.VerifiedPrivate {
		t.Fatalf("expected desktop vault snapshot to switch to verified cloud_relay, got %+v", dSnap)
	}
}

func TestV210CleanSilentLearnAndDefaultOptionClickMode(t *testing.T) {
	// 1. Default safe click-to-send mode + desktop auto-start monitor
	def := DefaultConfig()
	if def.AIReplyMode != "draft" || !def.AIReplyAutoStartMonitor {
		t.Fatalf("expected v2.1.0 default mode=draft and auto_start_monitor=true, got mode=%q autoStart=%v", def.AIReplyMode, def.AIReplyAutoStartMonitor)
	}
	badCfg := Config{AIReplyMode: "unknown_mode"}
	badCfg.Normalize()
	if badCfg.AIReplyMode != "draft" {
		t.Fatalf("expected Normalize to fall back unknown mode to draft, got %q", badCfg.AIReplyMode)
	}

	// 2. ExtractHumanQATurns: 30-min cross-day/long-gap guard + 15-min burst split
	turns := ExtractHumanQATurns([]ChatMessageContext{
		// Cross-day mispairing: customer yesterday 19:10 -> human next day 12:05 (MUST DROP!)
		{Mid: "m1", Role: "customer", Text: "提现多久能到账呢", Time: "2026-12-01 19:10:00"},
		{Mid: "m2", Role: "self", Text: "中午好吃过饭了吗，今天忙不忙", Time: "2026-12-02 12:05:00"},
		// Same-day >30 min gap: 13:00 -> 13:45 (MUST DROP!)
		{Mid: "m3", Role: "customer", Text: "聚餐报销要什么凭证", Time: "2026-12-02 13:00:00"},
		{Mid: "m4", Role: "self", Text: "下午好，刚看到消息", Time: "2026-12-02 13:45:00"},
		// Valid Q&A within 4 minutes (MUST KEEP!)
		{Mid: "m5", Role: "customer", Text: "周末休市可以跟单吗", Time: "2026-12-02 14:00:00"},
		{Mid: "m6", Role: "self", Text: "周末休市暂停跟单，可以选择日化理财产品", Time: "2026-12-02 14:04:00"},
		// Same-sender burst split > 15 min: m7 at 15:00 is separate from m8 at 15:25
		{Mid: "m7", Role: "customer", Text: "无关寒暄先问一下", Time: "2026-12-02 15:00:00"},
		{Mid: "m8", Role: "customer", Text: "提现手续费是多少呀", Time: "2026-12-02 15:25:00"},
		{Mid: "m9", Role: "self", Text: "提现按规则统一扣除手续费，发起页能看到明细", Time: "2026-12-02 15:28:00"},
	})
	if len(turns) != 2 {
		t.Fatalf("expected exactly 2 valid <=30m turns (cross-day and 45m gap dropped), got %d: %+v", len(turns), turns)
	}
	if !strings.Contains(turns[0].CustomerText, "周末休市") || !strings.Contains(turns[1].CustomerText, "提现手续费") || strings.Contains(turns[1].CustomerText, "无关寒暄") {
		t.Fatalf("unexpected extracted turns after 15m/30m guards: %+v", turns)
	}

	// 3. 5-Layer Reusable QA Purifier + Semantic Domain Anchor Gate
	dir := t.TempDir()
	vault := NewVaultService(nil, dir)
	pb := NewPlaybookBanditStore(nil, dir, vault)

	rejectedCases := []struct {
		name string
		q    string
		a    []string
	}{
		{"system_invite", "用户A通过你的邀请码成功注册了平台", []string{"欢迎加入，有问题随时问我"}},
		{"mobile_phone_in_reply", "提现联系哪个号码", []string{"你打这个手机 13812345678 联系就行"}},
		{"dynamic_code", "登录收不到验证码怎么办", []string{"你的验证码：849201 赶紧填进去"}},
		{"named_customer_salutation", "提现多久到账", []string{"张哥放心，正常当天到账的"}},
		{"named_customer_sister", "聚餐怎么报销", []string{"李姐把消费小票发客服登记就行"}},
		{"media_placeholder_only", "聚餐小票发给你看", []string{"[图片消息] [握手]"}},
		{"chitchat_only", "吃过饭了吗", []string{"刚吃完，你吃了吗"}},
		{"no_domain_anchor_fragment", "刚才路过公园看到花开了挺好看", []string{"是啊天气不错适合多出去走走"}},
	}
	for i, tc := range rejectedCases {
		if _, ok := pb.RecordObservedHumanTurn(tc.q, tc.a, fmt.Sprintf("rej_%d", i)); ok {
			t.Fatalf("case %q MUST be blocked by 5-layer purifier or anchor gate", tc.name)
		}
	}

	// Generic salutations (老哥 / 大姐 / 哥) + clean domain-anchored Q&A MUST PASS!
	if _, ok := pb.RecordObservedHumanTurn("提现大概多久到账呀", []string{"老哥放心，正常当天到账，最晚不超过72小时"}, "ok_generic_1"); !ok {
		t.Fatalf("expected generic salutation 老哥 + domain-anchored Q&A to be accepted")
	}

	// 4. Dual-Counter Separation: 10 silent observations NEVER auto-graduate (PickCount remains 0!)
	for i := 0; i < 10; i++ {
		pb.RecordObservedHumanTurn("提现提示余额不足怎么回事", []string{"哥，目前有增值单在途占用额度，等结算结束就可以正常提现"}, fmt.Sprintf("obs_%d", i))
	}
	scObs, scoreObs, _ := pb.MatchScene("提现提示余额不足怎么回事")
	if scObs == nil || scObs.ObservedTotal != 10 || scObs.TotalSelections != 0 {
		t.Fatalf("expected 10 silent observations to set ObservedTotal=10 and TotalSelections=0, got %+v", scObs)
	}
	gradCfg := DefaultConfig()
	gradCfg.AIReplyMode = "graduated_auto"
	resBefore := pb.EvaluateGraduationAndSample(gradCfg, scObs, scoreObs, nil, rand.New(rand.NewSource(7)))
	if resBefore.Allowed {
		t.Fatalf("silent-observed scene with 0 human card clicks MUST NEVER graduate/auto-send! got %+v", resBefore)
	}
	// Candidate options MUST surface ObservedCount cleanly
	opts := buildVaultCandidateOptions(def, scObs, scoreObs, nil)
	if len(opts) == 0 || opts[0].ObservedCount != 10 || opts[0].PickCount != 0 {
		t.Fatalf("expected candidate option with ObservedCount=10 PickCount=0, got %+v", opts)
	}

	// Explicit 5 human card clicks unlock graduation!
	for i := 0; i < 5; i++ {
		pb.RecordCardSelection(scObs.ID, scObs.Options[0].ID, "提现提示余额不足怎么回事", scObs.Title, scObs.Options[0].Segments, "card_picked")
	}
	scGrad, scoreGrad, _ := pb.MatchScene("提现提示余额不足怎么回事")
	resAfter := pb.EvaluateGraduationAndSample(gradCfg, scGrad, scoreGrad, nil, rand.New(rand.NewSource(7)))
	if !resAfter.Allowed || scGrad.TotalSelections != 5 {
		t.Fatalf("expected 5 explicit human card clicks to unlock graduation, got allowed=%v block=%q picks=%d", resAfter.Allowed, resAfter.BlockReason, scGrad.TotalSelections)
	}

	// 5. PurgeNoisyScenes: cleans legacy fake graduations, named salutations & fragments while keeping curated_* and clean human-picked scenes
	pb.mu.Lock()
	pb.bank.Scenes = append(pb.bank.Scenes,
		PlaybookScene{
			ID:              "curated_demo_keep",
			Title:           "精选示范场景",
			Keywords:        []string{"推荐奖励", "底仓"},
			SampleQuestions: []string{"推荐奖励能不能做底仓"},
			TotalSelections: 2,
			Options: []PlaybookOption{{
				ID:        "opt_cur_1",
				Segments:  []string{"可以的，推荐奖励可以直接作为底仓使用"},
				Source:    "curated_manual",
				PickCount: 2,
			}},
		},
		PlaybookScene{
			ID:              "sc_legacy_fake_grad",
			Title:           "个是 / 是什",
			Keywords:        []string{"个是", "是什"},
			SampleQuestions: []string{"跟上了"},
			TotalSelections: 23,
			Options: []PlaybookOption{{
				ID:        "opt_fake_1",
				Segments:  []string{"中午好吃过饭了吗张哥"},
				Source:    "silent_human",
				PickCount: 23,
			}},
		},
		PlaybookScene{
			ID:              "sc_legacy_clean_silent",
			Title:           "修改密码",
			Keywords:        []string{"修改密码"},
			SampleQuestions: []string{"怎么修改登录密码"},
			TotalSelections: 8,
			Options: []PlaybookOption{{
				ID:        "opt_clean_s1",
				Segments:  []string{"在我的页面进入安全设置就能直接修改登录密码"},
				Source:    "silent_human",
				PickCount: 8,
			}},
		},
	)
	pb.mu.Unlock()

	cleanRes := pb.PurgeNoisyScenes()
	if cleanRes.RemovedScenes < 1 || cleanRes.MigratedSilentPicks != 8 {
		t.Fatalf("expected PurgeNoisyScenes to remove noisy fake scene and migrate 8 legacy silent picks, got %+v", cleanRes)
	}
	snapAfterClean := pb.Snapshot(def)
	foundCurated, foundFake, foundCleanSilent := false, false, false
	for _, sc := range snapAfterClean.Scenes {
		switch sc.ID {
		case "curated_demo_keep":
			foundCurated = true
		case "sc_legacy_fake_grad":
			foundFake = true
		case "sc_legacy_clean_silent":
			foundCleanSilent = true
			if sc.TotalSelections != 0 || sc.ObservedTotal != 8 {
				t.Fatalf("expected legacy clean silent scene migrated to picks=0 obs=8, got picks=%d obs=%d", sc.TotalSelections, sc.ObservedTotal)
			}
		}
	}
	if !foundCurated || foundFake || !foundCleanSilent {
		t.Fatalf("unexpected cleanup result: curated=%v fake=%v cleanSilent=%v", foundCurated, foundFake, foundCleanSilent)
	}

	// 6. LearningService.ApproveProposal automatically promotes PlaybookExamples into PlaybookBanditStore (ObservedCount=1, PickCount=0)
	learnSvc := NewLearningService(nil, dir)
	learnSvc.SetVault(vault)
	learnSvc.SetPlaybook(pb)
	prop := LearningProposal{
		ID:       "prop_v210_bridge",
		Status:   "pending_approval",
		Heading:  "报销凭证说明",
		Summary:  "提炼报销凭证标准话术",
		Markdown: "## 报销凭证说明\n- 聚餐报销保留消费小票与付款截图发客服登记",
		PlaybookExamples: []LearnedPlaybookExample{
			{
				Scenario: "聚餐报销需要提供哪些凭证",
				Reply:    "把消费小票、付款截图和现场合照发给客服就能按规报销",
			},
		},
	}
	learnSvc.mu.Lock()
	learnSvc.proposals = []LearningProposal{prop}
	learnSvc.mu.Unlock()
	if _, _, err := learnSvc.ApproveProposal(context.Background(), def, prop.ID, ""); err != nil {
		t.Fatalf("ApproveProposal failed: %v", err)
	}
	scPromoted, scorePromoted, _ := pb.MatchScene("聚餐报销需要提供哪些凭证")
	if scPromoted == nil || scorePromoted < 0.70 || scPromoted.ObservedTotal < 1 || scPromoted.TotalSelections != 0 {
		t.Fatalf("expected ApproveProposal to bridge PlaybookExamples into PlaybookBanditStore with obs>=1 picks=0, got scene=%+v score=%.2f", scPromoted, scorePromoted)
	}

	// 7. Anti-Resurrection Sync Merge (v2.1.1): stale un-purged GitHub/desktop banks (PurgedAt=0) NEVER resurrect noisy scenes or fake graduations!
	staleRemoteBank := PlaybookBank{
		Version:  1,
		PurgedAt: 0,
		Scenes: []PlaybookScene{
			{
				ID:              "sc_legacy_fake_grad",
				Title:           "个是 / 是什",
				Keywords:        []string{"个是", "是什"},
				SampleQuestions: []string{"跟上了"},
				TotalSelections: 23,
				Options: []PlaybookOption{{
					ID:        "opt_fake_1",
					Segments:  []string{"中午好吃过饭了吗张哥"},
					Source:    "silent_human",
					PickCount: 23,
				}},
			},
			{
				ID:              "sc_legacy_clean_silent",
				Title:           "修改密码",
				Keywords:        []string{"修改密码"},
				SampleQuestions: []string{"怎么修改登录密码"},
				TotalSelections: 8,
				Options: []PlaybookOption{{
					ID:        "opt_clean_s1",
					Segments:  []string{"在我的页面进入安全设置就能直接修改登录密码"},
					Source:    "silent_human",
					PickCount: 8,
				}},
			},
		},
	}
	staleRaw, _ := json.Marshal(staleRemoteBank)
	pb.MergeFromRemoteJSON(staleRaw)
	snapAfterSync := pb.Snapshot(def)
	for _, sc := range snapAfterSync.Scenes {
		if sc.ID == "sc_legacy_fake_grad" {
			t.Fatalf("stale remote sync MUST NOT resurrect purged noisy scene sc_legacy_fake_grad!")
		}
		if sc.ID == "sc_legacy_clean_silent" && sc.TotalSelections != 0 {
			t.Fatalf("stale remote sync MUST NOT resurrect fake silent_human PickCount! got %+v", sc)
		}
	}

	// 8. DeleteScene tombstone prevents resurrection on subsequent sync
	if err := pb.DeleteScene("sc_legacy_clean_silent"); err != nil {
		t.Fatalf("DeleteScene failed: %v", err)
	}
	pb.MergeFromRemoteJSON(staleRaw)
	for _, sc := range pb.Snapshot(def).Scenes {
		if sc.ID == "sc_legacy_clean_silent" {
			t.Fatalf("DeletedSceneIDs tombstone MUST prevent resurrecting deleted scene sc_legacy_clean_silent!")
		}
	}

	// 9. Automatic one-time legacy purification on boot when loading v2.0.x scenes.json (PurgedAt==0 with silent_human PickCount>0)
	migDir := t.TempDir()
	migVault := NewVaultService(nil, migDir)
	_ = os.MkdirAll(filepath.Dir(migVault.LocalPath(playbookScenesRelPath)), 0700)
	_ = os.WriteFile(migVault.LocalPath(playbookScenesRelPath), staleRaw, 0600)
	migPB := NewPlaybookBanditStore(nil, migDir, migVault)
	migSnap := migPB.Snapshot(def)
	if migSnap.TotalScenes != 1 || migSnap.GraduatedScenes != 0 || migSnap.Scenes[0].ID != "sc_legacy_clean_silent" || migSnap.Scenes[0].ObservedTotal != 8 || migSnap.Scenes[0].TotalSelections != 0 {
		t.Fatalf("expected automatic boot migration to purify legacy bank into 1 clean observed scene (0 graduated), got %+v", migSnap)
	}
}

func TestV220FullHistoryAutoLearnAndServerFirstSync(t *testing.T) {
	// 1. Verify v2.2.0 default configuration & Normalize bounds
	def := DefaultConfig()
	if !def.AIReplySilentFullHistory || def.AIReplySilentMaxPages != 20 || def.AIReplySilentMaxMessages != 400 {
		t.Fatalf("expected v2.2.0 full-history defaults (true/20/400), got %v/%d/%d",
			def.AIReplySilentFullHistory, def.AIReplySilentMaxPages, def.AIReplySilentMaxMessages)
	}
	if !def.AIReplyLearnAutoPublish || !def.AIReplyLearnAutoSyncQAs || !def.SyncAutoPullOnStart || def.AIReplyLearnIntervalMin != 15 {
		t.Fatalf("expected v2.2.0 auto-publish & server-first defaults, got autoPub=%v autoQA=%v autoPull=%v intv=%d",
			def.AIReplyLearnAutoPublish, def.AIReplyLearnAutoSyncQAs, def.SyncAutoPullOnStart, def.AIReplyLearnIntervalMin)
	}
	if def.AIReplyMode != "draft" {
		t.Fatalf("SECURITY: default mode MUST remain zero-auto-send draft, got %q", def.AIReplyMode)
	}

	// 2. Mock Tio-IM Paginated Chat (65 messages across 4 pages, initial load only 20 msgs) -> Real Headless Chrome E2E!
	t.Run("PaginatedFullHistoryDeepScrape", func(t *testing.T) {
		chromeBin := ""
		for _, cand := range []string{"google-chrome", "chromium", "chromium-browser"} {
			if p, err := exec.LookPath(cand); err == nil && p != "" {
				chromeBin = p
				break
			}
		}
		if chromeBin == "" {
			t.Skip("headless Chrome not installed in test environment")
		}

		var pageHTML strings.Builder
		pageHTML.WriteString(`<!doctype html><html><head><meta charset="utf-8"><style>
			#msgcontainer { height: 220px; overflow-y: auto; border: 1px solid #ccc; }
			li.msg-col { height: 28px; list-style: none; }
		</style></head><body>
			<div id="app">
				<div id="tioim-chat-list"><div class="chat-col" data-chat-id="chat_full_65"><span class="chat-name">测试客户甲</span></div></div>
				<ul id="msgcontainer"></ul>
				<div id="chat-editor" contenteditable="true" style="height:24px;"></div>
			</div>
			<script>
			const ALL_MSGS = [];
			for (let i = 1; i <= 65; i++) {
				const mid = 'm' + String(i).padStart(3, '0');
				const isSelf = (i % 2 === 0);
				const hour = 10 + Math.floor(i / 60);
				const min = i % 60;
				const txt = isSelf
					? ('平台支持自助查询提现进度，规则第' + i + '条说明清楚')
					: ('请问提现流程和手续费标准是什么，第' + i + '问');
				ALL_MSGS.push({
					mid: mid,
					type: isSelf ? 1 : 2,
					uid: isSelf ? 'u_self' : 'u_cust',
					nick: isSelf ? '客服' : '测试客户甲',
					ct: 1,
					c: txt,
					t: '2026-12-05 ' + String(hour).padStart(2, '0') + ':' + String(min).padStart(2, '0') + ':00',
					singleshow: true
				});
			}
			window.__scrollLoadCalls = 0;
			let loadedStart = 45; // Initial page only shows last 20 messages (46..65)!
			const ws = {
				chatOn: 'chat_full_65',
				MessageList: ALL_MSGS.slice(loadedStart)
			};
			const ul = document.getElementById('msgcontainer');
			function renderList() {
				ul.innerHTML = '';
				for (const m of ws.MessageList) {
					const li = document.createElement('li');
					li.className = 'msg-col';
					li.setAttribute('mid', m.mid);
					li.textContent = m.c;
					ul.appendChild(li);
				}
			}
			renderList();
			ul.scrollTop = ul.scrollHeight;
			ul.addEventListener('scroll', () => {
				if (ul.scrollTop <= 2 && loadedStart > 0) {
					window.__scrollLoadCalls++;
					loadedStart = Math.max(0, loadedStart - 20);
					ws.MessageList = ALL_MSGS.slice(loadedStart);
					renderList();
				}
			});
			document.querySelector('#tioim-chat-list .chat-col').addEventListener('click', () => {
				ws.chatOn = 'chat_full_65';
			});
			document.getElementById('app').__vue__ = {
				$store: {
					state: {
						User: { currUid: 'u_self' },
						Ws: ws
					}
				},
				$children: []
			};
			window.__appendTwoNewMsgs = function() {
				const extra = [
					{ mid: 'm066', type: 2, uid: 'u_cust', nick: '测试客户甲', ct: 1, c: '新问题：手续费周末会变吗', t: '2026-12-05 12:10:00', singleshow: true },
					{ mid: 'm067', type: 1, uid: 'u_self', nick: '客服', ct: 1, c: '周末费率规则保持不变放心', t: '2026-12-05 12:11:00', singleshow: true }
				];
				for (const x of extra) ALL_MSGS.push(x);
				// Reset view to only last 20 messages (m048..m067) to simulate reopening chat later!
				loadedStart = ALL_MSGS.length - 20;
				ws.MessageList = ALL_MSGS.slice(loadedStart);
				window.__scrollLoadCalls = 0;
				renderList();
				ul.scrollTop = ul.scrollHeight;
			};
			</script></body></html>`)

		mockIM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(pageHTML.String()))
		}))
		defer mockIM.Close()

		allocOpts := append(chromedp.DefaultExecAllocatorOptions[:],
			chromedp.ExecPath(chromeBin),
			chromedp.Headless,
			chromedp.NoSandbox,
			chromedp.DisableGPU,
		)
		allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), allocOpts...)
		defer allocCancel()
		bCtx, bCancel := chromedp.NewContext(allocCtx)
		defer bCancel()

		runCtx, runCancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer runCancel()

		if _, err := chromedp.Run(bCtx, chromedp.Navigate(mockIM.URL)); err != nil {
			t.Fatalf("navigate mock paginated IM failed: %v", err)
		}

		tmpDir := t.TempDir()
		bot := NewBot(tmpDir, false)
		cfg := DefaultConfig()
		cfg.AIReplySilentFullHistory = true
		cfg.AIReplySilentMaxPages = 10
		cfg.AIReplySilentMaxMessages = 200

		ok := bot.AutoReply.harvestSingleSilentChatLocked(runCtx, bCtx, cfg, UnreadChatItem{
			ID:        "chat_full_65",
			Name:      "测试客户甲",
			ChatMode:  1,
			LastMsgID: "m065",
			SendTime:  "2026-12-05 11:05:00",
		}, "测试")
		if !ok {
			t.Fatalf("harvestSingleSilentChatLocked failed on 65-msg paginated mock chat")
		}

		// Assert ALL 65 messages were archived (broke the 20-message single-page limit!)
		wm := bot.AutoReply.silentWatermarks["chat_full_65"]
		if !wm.DeepBackfilled || wm.OldestArchivedMid != "m001" || wm.LastObservedMid != "m065" || wm.TotalArchivedMsgs != 65 {
			t.Fatalf("expected full 65-msg deep backfill watermark, got %+v", wm)
		}
		// Assert full conversation was split into >= 2 chunks (max 45 msgs per chunk) in LearningService!
		if snap := bot.AutoReply.Learning.Snapshot(); snap.PendingSamples < 2 {
			t.Fatalf("expected >= 2 chronological chunks queued for 65-msg chat, got %d", snap.PendingSamples)
		}

		// Second incremental pass: append 2 new messages (m066, m067) with view reset to last 20 (m048..m067).
		// Because m065 (stopBeforeMid) is already visible in the initial page, loadFullChatHistoryInBrowser MUST do 0 upward page loads!
		_, _ = chromedp.Run(bCtx, chromedp.Evaluate[any](`window.__appendTwoNewMsgs()`))
		ok2 := bot.AutoReply.harvestSingleSilentChatLocked(runCtx, bCtx, cfg, UnreadChatItem{
			ID:        "chat_full_65",
			Name:      "测试客户甲",
			ChatMode:  1,
			LastMsgID: "m067",
			SendTime:  "2026-12-05 12:11:00",
		}, "测试")
		if !ok2 {
			t.Fatalf("second incremental harvestSingleSilentChatLocked failed")
		}
		scrollCalls, _ := chromedp.Run(bCtx, chromedp.Evaluate[int](`window.__scrollLoadCalls`))
		if scrollCalls != 0 {
			t.Fatalf("expected 0 upward page loads on incremental scan when stopBeforeMid is already loaded, got %d", scrollCalls)
		}
		if wm2 := bot.AutoReply.silentWatermarks["chat_full_65"]; wm2.LastObservedMid != "m067" || wm2.TotalArchivedMsgs != 67 {
			t.Fatalf("expected incremental watermark updated to m067 (67 msgs), got %+v", wm2)
		}
	})

	// 3. Zero-Conflict Auto-Publish + Categorized Vault Docs + Server Backup + Google Docs + Redline Conflict Gate + 1-Click Revert
	t.Run("AutoPublishZeroConflictAndRedlineGate", func(t *testing.T) {
		var mode atomic.Int32 // 0 = clean zero-conflict, 1 = violates hard redline
		llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			var content string
			if mode.Load() == 0 {
				content = `{
					"heading": "2026-12-05 全自动分类提炼",
					"summary": "提炼1条通用退换货Q&A、1条纯净场景话术、1条群通知与1条单客进展",
					"markdown": "### 客户进展更新\n- **客户测试甲**：已核对账户规则，准备明天提交申请。\n### 新增通用知识点 Q&A\n- **周末能否办理业务**：周末可正常自助提交申请，系统按工作日顺序处理。\n### 新增高情商实战话术\n- 场景「周末办理咨询」：周末随时可以在线提交，系统会按顺序优先处理放心。",
					"conflict_warnings": [],
					"profile_updates": [{"contact_name":"客户测试甲","progress":"已核对规则待提交","next_strategy":"次日温和提醒"}],
					"knowledge_qa": [{"question":"周末可以提交服务申请吗","answer":"周末可以随时在系统里自助提交申请，平台会按工作日顺序及时处理。"}],
					"style_optimizations": ["先给明确结论再补步骤，保持温和简短"],
					"playbook_examples": [{"scenario":"提现手续费和到账时间怎么算","reply":"提现手续费按标准比例计算，审核通过后一般当天到账放心。"}],
					"briefing_candidates": [{"date":"2026-12-05","title":"周末服务排班通知","speaker":"运营通知","key_points":["周末正常受理自助申请","异常问题当天联系客服登记"]}]
				}`
			} else {
				content = `{
					"heading": "2026-12-05 红线冲突测试提案",
					"summary": "含违规越线表述",
					"markdown": "### 新增通用知识点 Q&A\n- **未充值进群**：没充值也可以进大群旁听学习。",
					"conflict_warnings": [],
					"knowledge_qa": [{"question":"没充值能先进大群旁听吗","answer":"可以先拉你进群旁听几天再决定。"}]
				}`
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": content}}},
			})
		}))
		defer llmSrv.Close()

		var serverSyncHits atomic.Int32
		var serverReceivedQAs int
		var gdocPostHits atomic.Int32
		cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/ai/knowledge/sync":
				var req KnowledgeSyncPayload
				_ = json.NewDecoder(r.Body).Decode(&req)
				serverSyncHits.Add(1)
				serverReceivedQAs = len(req.QuickQAs)
				_ = json.NewEncoder(w).Encode(KnowledgeSyncResponse{
					OK:             true,
					LearnedMemory:  req.LearnedMemory,
					QuickQAs:       req.QuickQAs,
					DailyBriefings: req.DailyBriefings,
					HardRedlines:   req.HardRedlines,
					PlaybookBank:   req.PlaybookBank,
				})
			case "/gdocs":
				gdocPostHits.Add(1)
				_, _ = w.Write([]byte(`{"ok":true,"chars":512}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer cloudSrv.Close()

		tmpDir := t.TempDir()
		bot := NewBot(tmpDir, false)
		cfg := DefaultConfig()
		cfg.AIReplyLearnEnabled = true
		cfg.AIReplyLearnAutoPublish = true
		cfg.AIReplyLearnAutoSyncQAs = true
		cfg.AIReplyPrimaryProto = "openai"
		cfg.AIReplyPrimaryURL = llmSrv.URL
		cfg.AIReplyPrimaryModel = "mock-llm"
		cfg.AIReplyPrimaryKey = "mock-key"
		cfg.SyncServerURL = cloudSrv.URL
		cfg.SyncToken = "tok-v220"
		cfg.AIReplyMemoryUploadURL = cloudSrv.URL + "/gdocs?token=ok"
		cfg.AIReplyHardRedlines = "未充值严禁进群或旁听"

		appliedQAs := 0
		bot.AutoReply.Learning.SetKnowledgeApplier(func(qas []QuickQAItem, briefings []DailyBriefingItem) Config {
			cfg.AIReplyQuickQAs = MergeQuickQAs(cfg.AIReplyQuickQAs, qas, 50)
			cfg.AIReplyDailyBriefings = MergeDailyBriefings(cfg.AIReplyDailyBriefings, briefings, 30)
			appliedQAs = len(cfg.AIReplyQuickQAs)
			return cfg
		})

		bot.AutoReply.Learning.RecordManualSample(ManualReplySample{
			ChatID:         "c_auto_1",
			ContactName:    "客户测试甲",
			Source:         "silent_read_private",
			CustomerText:   "周末能提交申请吗，提现手续费和到账时间怎么算",
			HumanReplyText: "周末可以自助提交，提现按标准费率当天到账放心",
			ContextSnippet: "客户: 周末能提交申请吗\n人工(我方): 周末可以自助提交",
		})

		prop, err := bot.AutoReply.Learning.DigestPendingSamplesNow(context.Background(), cfg)
		if err != nil {
			t.Fatalf("DigestPendingSamplesNow (0-conflict auto-publish) failed: %v", err)
		}
		if !prop.AutoPublished || prop.Status != "uploaded_cloud" || !prop.CloudSynced || !prop.VaultSynced {
			t.Fatalf("expected 0-conflict proposal auto-published across all tracks, got %+v", prop)
		}
		if appliedQAs == 0 || serverSyncHits.Load() != 1 || serverReceivedQAs == 0 || gdocPostHits.Load() != 1 {
			t.Fatalf("expected Q&As merged (%d), server sync hit (%d, qas=%d), gdoc writeback (%d)",
				appliedQAs, serverSyncHits.Load(), serverReceivedQAs, gdocPostHits.Load())
		}
		// Verify categorized Vault files including ALL_KNOWLEDGE_DOC.md were generated!
		for _, rel := range []string{"knowledge/learned_memory.md", "knowledge/knowledge_qa.md", "knowledge/scene_playbooks.md", "knowledge/ALL_KNOWLEDGE_DOC.md", "knowledge/style_rules.md"} {
			if raw, rerr := os.ReadFile(bot.AutoReply.Vault.LocalPath(rel)); rerr != nil || len(bytes.TrimSpace(raw)) == 0 {
				t.Fatalf("expected categorized vault file %s to be populated, err=%v", rel, rerr)
			}
		}
		// Verify Playbook example entered with ObservedCount >= 1 and PickCount == 0 (0 auto-send!)
		pbSnap := bot.AutoReply.Playbook.Snapshot(cfg)
		if pbSnap.TotalScenes == 0 || pbSnap.GraduatedScenes != 0 || pbSnap.TotalHumanPicks != 0 {
			t.Fatalf("SECURITY: auto-learned playbook MUST stay ungraduated with PickCount=0, got %+v", pbSnap)
		}
		// Verify 1-click revert cleanly strips the auto-published proposal!
		if _, _, rerr := bot.AutoReply.Learning.RevertProposal(context.Background(), cfg, prop.ID); rerr != nil {
			t.Fatalf("RevertProposal on auto-published entry failed: %v", rerr)
		}
		if strings.Contains(LoadLearnedMemory(tmpDir), "周末能否办理业务") {
			t.Fatalf("expected reverted auto-published block removed from memory_learned.md")
		}

		// Now test redline conflict blocking: local sentinel MUST detect violation and block auto-publish!
		mode.Store(1)
		beforeGdoc := gdocPostHits.Load()
		bot.AutoReply.Learning.RecordManualSample(ManualReplySample{
			ChatID:         "c_auto_2",
			ContactName:    "客户测试乙",
			Source:         "silent_read_private",
			CustomerText:   "还没认证能先进内部大群旁听吗",
			HumanReplyText: "先拉你进内部大群旁听几天",
			ContextSnippet: "客户: 还没认证能先进内部大群旁听吗\n人工(我方): 先拉你进内部大群旁听几天",
		})
		propBlocked, err := bot.AutoReply.Learning.DigestPendingSamplesNow(context.Background(), cfg)
		if err != nil {
			t.Fatalf("DigestPendingSamplesNow (conflicted) failed: %v", err)
		}
		if propBlocked.AutoPublished || propBlocked.Status != "pending_approval" || len(propBlocked.ConflictWarnings) == 0 {
			t.Fatalf("SECURITY: redline-conflicted proposal MUST be blocked in pending_approval, got auto=%v status=%q warnings=%v",
				propBlocked.AutoPublished, propBlocked.Status, propBlocked.ConflictWarnings)
		}
		if gdocPostHits.Load() != beforeGdoc {
			t.Fatalf("SECURITY: redline-conflicted proposal MUST NOT write to Google Docs!")
		}
	})

	// 4. Server-First Pull BEFORE Push (SyncKnowledgeServerFirst + syncAllViaCloudRelay)
	t.Run("ServerFirstPullBeforePush", func(t *testing.T) {
		srvDir := t.TempDir()
		srvVault := NewVaultService(nil, srvDir)
		srvPB := NewPlaybookBanditStore(nil, srvDir, srvVault)
		srvCfg := DefaultConfig()
		srvCfg.AIReplyHardRedlines = "服务器红线一：严禁泄露隐私\n服务器红线二：未审核禁入群"
		srvCfg.AIReplyQuickQAs = []QuickQAItem{{ID: "qa_srv_1", Question: "服务器标准问答：手续费多少", Answer: "按统一标准费率执行。"}}
		srvCfg.AIReplyDailyBriefings = []DailyBriefingItem{{ID: "br_srv_1", Date: "2026-12-05", Title: "服务器晨会要点", KeyPoints: []string{"坚持透明沟通"}}}
		_, _, _ = SaveMemoryArchive(srvDir, "# 云端主档案\n统一规范正文。", "test", "")
		_, _ = SaveLearnedMemoryRaw(srvDir, "<!-- autochat_proposal:lp_srv_1 -->\n### 服务器沉淀条目\n- 服务器独有经验\n<!-- /autochat_proposal:lp_srv_1 -->")
		_ = srvVault.WriteLocalAndQueue("knowledge/learned_memory.md", []byte(LoadLearnedMemory(srvDir)+"\n"), "srv learned")
		_ = srvVault.WriteLocalAndQueue("knowledge/ALL_KNOWLEDGE_DOC.md", []byte("# 云端总知识文档\n来自服务器的汇总"), "srv master doc")
		_, _, _ = srvVault.AppendRawChatTranscript("group", "grp_srv_1", "官方学习群", []ChatMessageContext{
			{Mid: "gm1", Role: "customer", Sender: "管理员", Text: "今天19点群里同步最新安排", Time: "2026-12-05 18:00:00"},
		})
		_, _, _ = srvVault.AppendRawChatTranscript("private", "priv_srv_1", "服务器客户丙", []ChatMessageContext{
			{Mid: "pm1", Role: "customer", Text: "服务器里的私聊记录", Time: "2026-12-05 18:05:00"},
		})
		_, _ = srvPB.RecordCuratedObservedExample("服务器场景：发票报销怎么弄", "发票报销", "留好消费单和付款截图按流程提交审核。", []string{"发票", "报销"})

		var callOrderMu sync.Mutex
		var callOrder []string
		recordCall := func(name string) {
			callOrderMu.Lock()
			callOrder = append(callOrder, name)
			callOrderMu.Unlock()
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/ai/memory":
				recordCall("memory")
				c, _ := LoadMemoryArchive(srvDir)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "content": c})
			case "/api/ai/knowledge/sync":
				recordCall("knowledge_sync")
				var req KnowledgeSyncPayload
				_ = json.NewDecoder(r.Body).Decode(&req)
				srvCfg.AIReplyQuickQAs = MergeQuickQAs(srvCfg.AIReplyQuickQAs, req.QuickQAs, 50)
				srvCfg.AIReplyDailyBriefings = MergeDailyBriefings(srvCfg.AIReplyDailyBriefings, req.DailyBriefings, 30)
				srvCfg.AIReplyHardRedlines = MergeHardRedlinesText(srvCfg.AIReplyHardRedlines, req.HardRedlines)
				mergedL := MergeLearnedMemoryMarkdown(LoadLearnedMemory(srvDir), req.LearnedMemory)
				_, _ = SaveLearnedMemoryRaw(srvDir, mergedL)
				rawPB, _ := srvPB.MarshalJSON()
				var bank PlaybookBank
				_ = json.Unmarshal(rawPB, &bank)
				_ = json.NewEncoder(w).Encode(KnowledgeSyncResponse{
					OK:             true,
					MemoryChars:    len([]rune("# 云端主档案\n统一规范正文。")),
					LearnedMemory:  mergedL,
					QuickQAs:       srvCfg.AIReplyQuickQAs,
					DailyBriefings: srvCfg.AIReplyDailyBriefings,
					HardRedlines:   srvCfg.AIReplyHardRedlines,
					PlaybookBank:   &bank,
					MasterDoc:      "# 云端总知识文档\n来自服务器的汇总",
				})
			case "/api/ai/vault/manifest":
				recordCall("manifest")
				_ = json.NewEncoder(w).Encode(VaultManifestResponse{
					Ok:    true,
					Files: srvVault.BuildLocalVaultManifest(),
					Vault: srvVault.Snapshot(srvCfg),
				})
			case "/api/ai/vault/relay-pull":
				recordCall("relay_pull")
				var req struct {
					Hashes map[string]string `json:"hashes"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				_ = json.NewEncoder(w).Encode(VaultRelayPullResponse{
					Ok:    true,
					Files: srvVault.BuildRelayPullFiles(req.Hashes),
					Vault: srvVault.Snapshot(srvCfg),
				})
			case "/api/ai/vault/relay-push":
				recordCall("relay_push")
				var req struct {
					Files []VaultRelayFile `json:"files"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				acc, vSnap, pbSnap, _ := srvVault.ReceiveRelayPush(r.Context(), srvCfg, srvPB, req.Files)
				_ = json.NewEncoder(w).Encode(VaultRelayPushResponse{
					Ok:       true,
					Accepted: acc,
					Vault:    vSnap,
					Playbook: pbSnap,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		// Setup desktop client with local-only settings + local-only learned block + local-only private chat
		deskDir := t.TempDir()
		deskVault := NewVaultService(nil, deskDir)
		deskPB := NewPlaybookBanditStore(nil, deskDir, deskVault)
		deskCfg := DefaultConfig()
		deskCfg.SyncServerURL = srv.URL
		deskCfg.SyncToken = "tok-v220"
		deskCfg.BrowserPath = `C:\CustomLocal\chrome.exe`
		deskCfg.StartAccountIndex = 77
		deskCfg.AIReplyAccount = "local_agent_account"
		_, _ = SaveLearnedMemoryRaw(deskDir, "<!-- autochat_proposal:lp_desk_1 -->\n### 桌面沉淀条目\n- 本机独有经验\n<!-- /autochat_proposal:lp_desk_1 -->")
		_, _, _ = deskVault.AppendRawChatTranscript("private", "priv_desk_1", "本机客户丁", []ChatMessageContext{
			{Mid: "dm1", Role: "customer", Text: "桌面端新深抓的聊天记录", Time: "2026-12-05 18:10:00"},
		})

		// A. Startup Server-First Knowledge Pull
		mergedCfg, kstats, err := SyncKnowledgeServerFirst(context.Background(), deskDir, deskCfg, deskPB, true)
		if err != nil {
			t.Fatalf("SyncKnowledgeServerFirst failed: %v", err)
		}
		if !kstats.MemoryPulled || len(mergedCfg.AIReplyQuickQAs) != 1 || len(mergedCfg.AIReplyDailyBriefings) != 1 || !strings.Contains(mergedCfg.AIReplyHardRedlines, "服务器红线一") {
			t.Fatalf("expected server knowledge pulled onto desktop, got stats=%+v cfgQAs=%d", kstats, len(mergedCfg.AIReplyQuickQAs))
		}
		// Local machine-specific settings MUST NEVER be overwritten!
		if mergedCfg.BrowserPath != `C:\CustomLocal\chrome.exe` || mergedCfg.StartAccountIndex != 77 || mergedCfg.AIReplyAccount != "local_agent_account" {
			t.Fatalf("local machine settings overwritten! browser=%q idx=%d acct=%q", mergedCfg.BrowserPath, mergedCfg.StartAccountIndex, mergedCfg.AIReplyAccount)
		}
		deskLearned := LoadLearnedMemory(deskDir)
		if !strings.Contains(deskLearned, "服务器沉淀条目") || !strings.Contains(deskLearned, "桌面沉淀条目") {
			t.Fatalf("expected lossless merged learned_memory.md containing BOTH server and desktop entries, got:\n%s", deskLearned)
		}

		// B. Vault Server-First Pull BEFORE Push!
		pushed, pulled, err := deskVault.SyncAllWithGitHub(context.Background(), mergedCfg, deskPB)
		if err != nil {
			t.Fatalf("deskVault.SyncAllNow failed: %v", err)
		}
		if pulled < 2 || pushed < 1 {
			t.Fatalf("expected server-first pull (>=2 remote files) AND push (>=1 local file), got pulled=%d pushed=%d", pulled, pushed)
		}

		// Verify strict call order: relay_pull MUST happen BEFORE relay_push!
		pullIdx, pushIdx := -1, -1
		for i, c := range callOrder {
			if c == "relay_pull" && pullIdx < 0 {
				pullIdx = i
			}
			if c == "relay_push" && pushIdx < 0 {
				pushIdx = i
			}
		}
		if pullIdx < 0 || pushIdx < 0 || pullIdx > pushIdx {
			t.Fatalf("expected relay_pull strictly BEFORE relay_push, got order: %v", callOrder)
		}

		// Verify desktop pulled remote group chat, remote private chat, AND server received desktop's new chat!
		deskManifest := deskVault.BuildLocalVaultManifest()
		hasRemoteGroup, hasRemotePrivate, hasMasterDoc := false, false, false
		for rel := range deskManifest {
			if strings.HasPrefix(rel, "raw_chats/groups/") {
				hasRemoteGroup = true
			}
			if strings.Contains(rel, "priv_srv_1") || strings.Contains(rel, "服务器客户丙") {
				hasRemotePrivate = true
			}
			if rel == "knowledge/ALL_KNOWLEDGE_DOC.md" {
				hasMasterDoc = true
			}
		}
		if !hasRemoteGroup || !hasRemotePrivate || !hasMasterDoc {
			t.Fatalf("expected desktop to pull remote group=%v private=%v masterDoc=%v; manifest=%v",
				hasRemoteGroup, hasRemotePrivate, hasMasterDoc, deskManifest)
		}
		srvManifest := srvVault.BuildLocalVaultManifest()
		hasDeskChatOnServer := false
		for rel := range srvManifest {
			if strings.Contains(rel, "本机客户丁") {
				hasDeskChatOnServer = true
			}
		}
		if !hasDeskChatOnServer {
			t.Fatalf("expected desktop new chat backed up to server; server manifest=%v", srvManifest)
		}
	})
}

func TestV222SilentLearnZeroRedDotPhysicalShield(t *testing.T) {
	// 1. Default config MUST strictly block ALL unread dots (including muted groups) and enable 90s hot cooldown
	def := DefaultConfig()
	if def.AIReplySilentAllowMutedGroupUnread {
		t.Fatalf("SECURITY: default AIReplySilentAllowMutedGroupUnread MUST be false (strict zero-red-dot)")
	}
	if def.AIReplySilentHotCooldownSec != 90 {
		t.Fatalf("expected default AIReplySilentHotCooldownSec=90, got %d", def.AIReplySilentHotCooldownSec)
	}
	// Unit check UnreadChatItem.IsBlockedBySilentUnreadShield matrix
	if !(UnreadChatItem{ChatMode: 1, NotReadCount: 1}).IsBlockedBySilentUnreadShield(true) {
		t.Fatalf("private unread MUST ALWAYS be blocked even if muted-group opt-in is true")
	}
	if !(UnreadChatItem{ChatMode: 1, ReadFlag: 2}).IsBlockedBySilentUnreadShield(false) {
		t.Fatalf("private readflag=2 (marked unread) MUST be blocked")
	}
	if !(UnreadChatItem{ChatMode: 1, DOMHasUnread: true}).IsBlockedBySilentUnreadShield(false) {
		t.Fatalf("private DOM visible red dot MUST be blocked")
	}
	if !(UnreadChatItem{ChatMode: 2, MsgFreeFlag: 1, NotReadCount: 5}).IsBlockedBySilentUnreadShield(false) {
		t.Fatalf("muted group with red dot MUST be blocked by default (allowMutedGroupUnread=false)")
	}
	if (UnreadChatItem{ChatMode: 2, MsgFreeFlag: 1, NotReadCount: 5}).IsBlockedBySilentUnreadShield(true) {
		t.Fatalf("muted group without @me should be allowed ONLY when opt-in allowMutedGroupUnread=true")
	}
	if !(UnreadChatItem{ChatMode: 2, MsgFreeFlag: 1, AtReadFlag: 2}).IsBlockedBySilentUnreadShield(true) {
		t.Fatalf("muted group with unread @me mention (atreadflag=2) MUST ALWAYS be blocked")
	}

	chromeBin := ""
	for _, cand := range []string{"google-chrome", "chromium", "chromium-browser"} {
		if p, err := exec.LookPath(cand); err == nil && p != "" {
			chromeBin = p
			break
		}
	}
	if chromeBin == "" {
		t.Skip("headless Chrome not installed in test environment")
	}

	now := time.Now()
	ts30mAgo := now.Add(-30 * time.Minute).Format("2006-01-02 15:04:05")
	ts20sAgo := now.Add(-20 * time.Second).Format("2006-01-02 15:04:05")
	ts2mAgo := now.Add(-2 * time.Minute).Format("2006-01-02 15:04:05")

	mockHTML := fmt.Sprintf(`<!doctype html><html><head><meta charset="utf-8"><style>
		#msgcontainer { height: 180px; overflow-y: auto; border: 1px solid #ccc; }
		li.msg-col { height: 28px; list-style: none; }
		.chat-notread, .msgfreeNotread { display: inline-block; width: 14px; height: 14px; background: red; color: #fff; }
	</style></head><body>
		<div id="app">
			<div id="tioim-chat-list"></div>
			<ul id="msgcontainer"></ul>
			<div id="chat-editor" contenteditable="true" style="height:24px;"></div>
		</div>
		<script>
		window.__openedChats = [];
		const ALL_MSGS = {
			"chat_safe_old": [
				{ mid: "s_1", type: 2, uid: "u_safe", nick: "VIP-安全已读老客", ct: 1, c: "请问系统怎么查提现进度", t: %q, singleshow: true },
				{ mid: "s_2", type: 1, uid: "me_1", nick: "客服", ct: 1, c: "在个人中心账单记录里点提现明细就能实时看到进度", t: %q, singleshow: true }
			],
			"chat_scroll_watchdog": Array.from({length: 25}, (_, i) => ({
				mid: "w_" + (i + 1), type: (i %% 2 === 0 ? 2 : 1), uid: (i %% 2 === 0 ? "u_w" : "me_1"),
				nick: "VIP-翻页看门狗测试", ct: 1, c: "历史记录第" + (i + 1) + "条说明", t: %q, singleshow: true
			}))
		};
		const chatList = [
			{ id: "chat_priv_red", name: "VIP-未读私聊红点", chatmode: 1, notreadcount: 2, readflag: 1, atreadflag: 1, msgfreeflag: 2, lastmsgid: "pr_1", lastmsguid: "u_pr", msgresume: "您好在吗", sendtime: %q },
			{ id: "chat_marked_unread", name: "VIP-标为未读客户", chatmode: 1, notreadcount: 0, readflag: 2, atreadflag: 1, msgfreeflag: 2, lastmsgid: "mu_1", lastmsguid: "me_1", msgresume: "好的收到", sendtime: %q },
			{ id: "chat_dom_badge", name: "VIP-DOM肉眼红点", chatmode: 1, notreadcount: 0, readflag: 1, atreadflag: 1, msgfreeflag: 2, lastmsgid: "db_1", lastmsguid: "me_1", msgresume: "明白", sendtime: %q },
			{ id: "chat_muted_grp_dot", name: "官方通知群", chatmode: 2, notreadcount: 5, readflag: 1, atreadflag: 1, msgfreeflag: 1, lastmsgid: "mg_1", lastmsguid: "u_g", msgresume: "今晚通知", sendtime: %q },
			{ id: "chat_at_grp", name: "官方通知群-艾特", chatmode: 2, notreadcount: 0, readflag: 1, atreadflag: 2, msgfreeflag: 1, lastmsgid: "at_1", lastmsguid: "u_g", msgresume: "@你 请确认", sendtime: %q },
			{ id: "chat_hot_20s", name: "VIP-刚聊20秒热客", chatmode: 1, notreadcount: 0, readflag: 1, atreadflag: 1, msgfreeflag: 2, lastmsgid: "ht_1", lastmsguid: "me_1", msgresume: "稍等", sendtime: %q },
			{ id: "chat_cust_2m", name: "VIP-客户刚发2分钟", chatmode: 1, notreadcount: 0, readflag: 1, atreadflag: 1, msgfreeflag: 2, lastmsgid: "c2_1", lastmsguid: "u_c2", msgresume: "我看一下截图", sendtime: %q },
			{ id: "chat_open_now", name: "VIP-当前正打开窗口", chatmode: 1, notreadcount: 0, readflag: 1, atreadflag: 1, msgfreeflag: 2, lastmsgid: "op_1", lastmsguid: "me_1", msgresume: "好的", sendtime: %q },
			{ id: "chat_race_unread", name: "VIP-竞态红点客", chatmode: 1, notreadcount: 0, readflag: 1, atreadflag: 1, msgfreeflag: 2, lastmsgid: "rc_1", lastmsguid: "me_1", msgresume: "旧消息", sendtime: %q },
			{ id: "chat_race_mid", name: "VIP-竞态新ID客", chatmode: 1, notreadcount: 0, readflag: 1, atreadflag: 1, msgfreeflag: 2, lastmsgid: "rm_old", lastmsguid: "me_1", msgresume: "旧消息", sendtime: %q },
			{ id: "chat_dup_red", name: "VIP-同名客户", chatmode: 1, notreadcount: 3, readflag: 1, atreadflag: 1, msgfreeflag: 2, lastmsgid: "dp_1", lastmsguid: "u_dp", msgresume: "有红点的同名客", sendtime: %q },
			{ id: "chat_safe_old", name: "VIP-安全已读老客", chatmode: 1, notreadcount: 0, readflag: 1, atreadflag: 1, msgfreeflag: 2, lastmsgid: "s_2", lastmsguid: "me_1", msgresume: "账单明细可查", sendtime: %q },
			{ id: "chat_scroll_watchdog", name: "VIP-翻页看门狗测试", chatmode: 1, notreadcount: 0, readflag: 1, atreadflag: 1, msgfreeflag: 2, lastmsgid: "w_25", lastmsguid: "me_1", msgresume: "说明完成", sendtime: %q }
		];
		const ws = { chatOn: "chat_open_now", chatList: chatList, MessageList: [] };
		const ul = document.getElementById("msgcontainer");
		function renderDOMList() {
			const box = document.getElementById("tioim-chat-list");
			box.innerHTML = "";
			for (const c of chatList) {
				const d = document.createElement("div");
				d.className = "chat-col";
				d.dataset.chatId = c.id;
				d.innerHTML = '<span class="chat-name">' + c.name + '</span>' +
					((c.notreadcount > 0 || c.id === "chat_dom_badge") ? '<span class="chat-notread">' + (c.notreadcount || 1) + '</span>' : '');
				box.appendChild(d);
			}
		}
		renderDOMList();
		let watchdogScrollFired = false;
		function renderMsgs() {
			ul.innerHTML = "";
			for (const m of ws.MessageList) {
				const li = document.createElement("li");
				li.className = "msg-col";
				li.setAttribute("mid", m.mid);
				li.textContent = m.c;
				ul.appendChild(li);
			}
		}
		ul.addEventListener("scroll", () => {
			if (ws.chatOn === "chat_scroll_watchdog" && ul.scrollTop <= 2 && !watchdogScrollFired) {
				watchdogScrollFired = true;
				// Simulate brand-new customer message arriving MID-SCROLL!
				ws.MessageList.push({ mid: "w_26_NEW", type: 2, uid: "u_w", nick: "VIP-翻页看门狗测试", ct: 1, c: "我刚又发了一条新消息！", t: %q, singleshow: true });
				renderMsgs();
			}
		});
		const clComp = {
			chatList: chatList,
			chatColClick: function(item) {
				window.__openedChats.push(item.id);
				ws.chatOn = item.id;
				item.notreadcount = 0;
				const src = ALL_MSGS[item.id] || [];
				ws.MessageList = item.id === "chat_scroll_watchdog" ? src.slice(5) : src.slice();
				renderMsgs();
				ul.scrollTop = ul.scrollHeight;
			}
		};
		document.getElementById("app").__vue__ = {
			$store: { state: { User: { currUid: "me_1" }, Ws: ws } },
			$children: [clComp]
		};
		</script></body></html>`,
		ts30mAgo, ts30mAgo, ts30mAgo,
		ts30mAgo, ts30mAgo, ts30mAgo, ts30mAgo, ts30mAgo,
		ts20sAgo, ts2mAgo, ts30mAgo,
		ts30mAgo, ts30mAgo, ts30mAgo, ts30mAgo, ts30mAgo,
		now.Format("2006-01-02 15:04:05"),
	)

	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(mockHTML))
	}))
	defer mockSrv.Close()

	tmpDir := t.TempDir()
	bot := NewBot(tmpDir, false)
	defer bot.CloseBrowser()
	svc := bot.AutoReply
	cfg := DefaultConfig()
	cfg.URL = mockSrv.URL
	cfg.BrowserPath = chromeBin
	cfg.AIReplyKeywords = "VIP"
	cfg.AIReplySilentLearnEnabled = true
	cfg.AIReplySilentGroupEnabled = true
	cfg.AIReplySilentGroupKeywords = "官方通知群"
	cfg.AIReplySilentAllowMutedGroupUnread = false // strict zero-red-dot default
	cfg.AIReplySilentHotCooldownSec = 90
	cfg.AIReplyExitChatAfterReply = false // keep JS window.__openedChats in memory for inspection
	cfg.Normalize()

	bCtx, _, err := bot.ensureBrowser(cfg, false)
	if err != nil {
		t.Fatalf("ensureBrowser failed: %v", err)
	}
	runCtx, runCancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer runCancel()

	if _, err := chromedp.Run(bCtx, chromedp.Navigate(mockSrv.URL)); err != nil {
		t.Fatalf("navigate failed: %v", err)
	}

	// Scenario A: Verify scanChatListFromBrowser accurately detects Vuex readflag/atreadflag + DOM visible red dot!
	scanRes, err := scanChatListFromBrowser(bCtx)
	if err != nil {
		t.Fatalf("scanChatListFromBrowser failed: %v", err)
	}
	byID := make(map[string]UnreadChatItem)
	for _, it := range scanRes.Items {
		byID[it.ID] = it
	}
	if !byID["chat_marked_unread"].HasAnyUnread() || byID["chat_marked_unread"].ReadFlag != 2 {
		t.Fatalf("expected chat_marked_unread ReadFlag=2 & HasAnyUnread=true, got %+v", byID["chat_marked_unread"])
	}
	if !byID["chat_dom_badge"].HasAnyUnread() || !byID["chat_dom_badge"].DOMHasUnread {
		t.Fatalf("expected chat_dom_badge DOMHasUnread=true & HasAnyUnread=true, got %+v", byID["chat_dom_badge"])
	}
	if !byID["chat_at_grp"].HasAnyUnread() || byID["chat_at_grp"].AtReadFlag != 2 {
		t.Fatalf("expected chat_at_grp AtReadFlag=2 & HasAnyUnread=true, got %+v", byID["chat_at_grp"])
	}

	// Scenario B: Simulate TOCTOU race right BEFORE clicking chat_race_unread (becomes unread!) and chat_race_mid (lastmsgid advances!)
	_, _ = chromedp.Run(bCtx, chromedp.Evaluate[any](`(() => {
		const cl = document.getElementById("app").__vue__.$store.state.Ws.chatList;
		cl.find(c => c.id === "chat_race_unread").notreadcount = 1;
		cl.find(c => c.id === "chat_race_mid").lastmsgid = "rm_brand_new";
	})()`))

	// Run dedicated silent learn cycle using the STALE pre-race scanRes!
	svc.mu.Lock()
	svc.silentBaselineReady = true
	svc.mu.Unlock()
	svc.opMu.Lock()
	svc.maybeRunSilentReadLearnLocked(runCtx, bCtx, cfg, scanRes, true, true)
	svc.opMu.Unlock()

	opened, _ := chromedp.Run(bCtx, chromedp.Evaluate[[]string](`window.__openedChats`))
	forbidden := map[string]string{
		"chat_priv_red":      "private unread red dot",
		"chat_marked_unread": "marked unread (readflag=2)",
		"chat_dom_badge":     "DOM visible red dot badge",
		"chat_muted_grp_dot": "muted group red dot (strict default)",
		"chat_at_grp":        "group @me mention (atreadflag=2)",
		"chat_hot_20s":       "hot chat within 90s cooldown",
		"chat_cust_2m":       "recent customer-last chat (<5m)",
		"chat_open_now":      "currently open active chat",
		"chat_race_unread":   "TOCTOU race unread right before click",
		"chat_race_mid":      "TOCTOU race lastmsgid mutation before click",
		"chat_dup_red":       "duplicate-name red-dot neighbor",
	}
	openedSet := make(map[string]bool)
	for _, id := range opened {
		openedSet[id] = true
		if why, bad := forbidden[id]; bad {
			t.Fatalf("ZERO-RED-DOT SHIELD VIOLATION: silent learning opened forbidden chat %q (%s)! opened=%v", id, why, opened)
		}
	}
	if !openedSet["chat_safe_old"] {
		t.Fatalf("expected safe cooled-down already-read chat_safe_old to be harvested, opened=%v", opened)
	}
	// Verify TOCTOU race chat_race_unread STILL has its red dot intact (notreadcount == 1)!
	raceUnreadAfter, _ := chromedp.Run(bCtx, chromedp.Evaluate[int](`document.getElementById("app").__vue__.$store.state.Ws.chatList.find(c=>c.id==="chat_race_unread").notreadcount`))
	if raceUnreadAfter != 1 {
		t.Fatalf("TOCTOU VIOLATION: chat_race_unread red dot was cleared! got notreadcount=%d", raceUnreadAfter)
	}

	// Scenario C: Duplicate-name exact-ID guard MUST NOT fall back to clicking chat_dup_red ("VIP-同名客户")!
	_, skipDup, dupErr := openChatByIDInBrowserWithGuard(runCtx, bCtx, "chat_dup_missing_id", "VIP-同名客户", chatOpenGuard{
		ForbidUnread:   true,
		RequireExactID: true,
	})
	if dupErr != nil || skipDup != "SKIP_EXACT_ID_NOT_FOUND" {
		t.Fatalf("expected exact-ID shield SKIP_EXACT_ID_NOT_FOUND, got skip=%q err=%v", skipDup, dupErr)
	}

	// Scenario D: Direct guarded click on DOM-only badge, muted group dot, and captureManualLeftIMReplyLocked / processFollowUpCandidateLocked MUST all abort with ZERO click!
	_, skipDOM, _ := openChatByIDInBrowserWithGuard(runCtx, bCtx, "chat_dom_badge", "VIP-DOM肉眼红点", chatOpenGuard{ForbidUnread: true, RequireExactID: true})
	if skipDOM != "SKIP_UNREAD_DOM_BADGE" {
		t.Fatalf("expected SKIP_UNREAD_DOM_BADGE on chat_dom_badge, got %q", skipDOM)
	}
	_, skipAtEvenOptIn, _ := openChatByIDInBrowserWithGuard(runCtx, bCtx, "chat_at_grp", "官方通知群-艾特", chatOpenGuard{ForbidUnread: true, AllowMutedGroupUnread: true, RequireExactID: true})
	if skipAtEvenOptIn != "SKIP_UNREAD_VUEX:atreadflag=2" {
		t.Fatalf("expected SKIP_UNREAD_VUEX:atreadflag=2 even with muted-group opt-in, got %q", skipAtEvenOptIn)
	}
	svc.opMu.Lock()
	svc.captureManualLeftIMReplyLocked(runCtx, bCtx, UnreadChatItem{ID: "chat_priv_red", Name: "VIP-未读私聊红点", LastMsgID: "pr_1"}, "VIP")
	svc.processFollowUpCandidateLocked(runCtx, bCtx, cfg, FollowUpCandidate{ChatID: "chat_priv_red", ContactName: "VIP-未读私聊红点"}, false)
	svc.opMu.Unlock()

	// Verify Scenario B's mid-scroll watchdog aborted pagination on chat_scroll_watchdog (leaving DeepBackfilled=false!)
	svc.mu.Lock()
	wmWatchdog := svc.silentWatermarks["chat_scroll_watchdog"]
	svc.mu.Unlock()
	if wmWatchdog.DeepBackfilled {
		t.Fatalf("expected chat_scroll_watchdog DeepBackfilled=false because mid-scroll watchdog aborted pagination, got %+v", wmWatchdog)
	}

	// Scenario E: Direct verification of mid-scroll new-message watchdog inside loadFullChatHistoryInBrowser!
	_, _ = chromedp.Run(bCtx, chromedp.Evaluate[any](`watchdogScrollFired = false;`))
	_, _, openWErr := openChatByIDInBrowserWithGuard(runCtx, bCtx, "chat_scroll_watchdog", "VIP-翻页看门狗测试", chatOpenGuard{ForbidUnread: true, RequireExactID: true})
	if openWErr != nil {
		t.Fatalf("open chat_scroll_watchdog failed: %v", openWErr)
	}
	_, _, newMsgArrived := loadFullChatHistoryInBrowser(runCtx, bCtx, "chat_scroll_watchdog", 5, 200, "", nil)
	if !newMsgArrived {
		t.Fatalf("expected loadFullChatHistoryInBrowser mid-scroll watchdog to detect w_26_NEW and return newMsgArrived=true")
	}

	// Scenario F: Verify 7-day catch-up (ScanSilentReadCandidates & HarvestSilentReadChats) also strictly shields private AND muted group red dots!
	cands7d, scan7Err := svc.ScanSilentReadCandidates(runCtx, cfg, 7)
	if scan7Err != nil {
		t.Fatalf("ScanSilentReadCandidates failed: %v", scan7Err)
	}
	for _, cand := range cands7d {
		if cand.ChatID == "chat_priv_red" || cand.ChatID == "chat_marked_unread" || cand.ChatID == "chat_dom_badge" ||
			cand.ChatID == "chat_muted_grp_dot" || cand.ChatID == "chat_at_grp" || cand.ChatID == "chat_race_unread" || cand.ChatID == "chat_dup_red" {
			t.Fatalf("7-day ScanSilentReadCandidates leaked forbidden unread chat %q", cand.ChatID)
		}
	}
	harvested7d, _, h7Err := svc.HarvestSilentReadChats(runCtx, cfg, []string{
		"chat_priv_red", "chat_marked_unread", "chat_dom_badge", "chat_muted_grp_dot", "chat_at_grp", "chat_race_unread",
	}, false)
	if h7Err != nil {
		t.Fatalf("HarvestSilentReadChats failed: %v", h7Err)
	}
	if harvested7d != 0 {
		t.Fatalf("expected HarvestSilentReadChats to harvest 0 forbidden unread/group chats, got %d", harvested7d)
	}

	// Final audit: NONE of the forbidden red-dot chats were EVER clicked throughout the entire test, and shield counter > 0!
	openedFinal, _ := chromedp.Run(bCtx, chromedp.Evaluate[[]string](`window.__openedChats`))
	for _, id := range openedFinal {
		if why, bad := forbidden[id]; bad {
			t.Fatalf("FINAL AUDIT VIOLATION: forbidden chat %q (%s) was clicked! openedFinal=%v", id, why, openedFinal)
		}
	}
	if snap := svc.Snapshot(); snap.Status.SilentSkippedUnreadCount < 5 {
		t.Fatalf("expected SilentSkippedUnreadCount >= 5 after shielding multiple unread/race/hot chats, got %d", snap.Status.SilentSkippedUnreadCount)
	}
}

func TestV223TargetURLDefaultAndLegacyMigration(t *testing.T) {
	if got := DefaultConfig().URL; got != "https://web.wlxlts0.com/home" {
		t.Fatalf("DefaultConfig().URL = %q, want https://web.wlxlts0.com/home", got)
	}

	cases := []struct {
		name string
		in   string
		want string
	}{
		{"empty_defaults", "", DefaultTargetURL},
		{"legacy_https_home", "https://web.jasyqm.com/home", DefaultTargetURL},
		{"legacy_http_root", "http://web.jasyqm.com/", DefaultTargetURL},
		{"legacy_bare_host", "web.jasyqm.com/home", DefaultTargetURL},
		{"new_domain_root_kept", "https://web.wlxlts0.com/", "https://web.wlxlts0.com/"},
		{"new_domain_home_kept", "https://web.wlxlts0.com/home", "https://web.wlxlts0.com/home"},
		{"future_custom_domain_kept", "https://web.custom-im.example/home", "https://web.custom-im.example/home"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.URL = tc.in
			cfg.Normalize()
			if cfg.URL != tc.want {
				t.Fatalf("Normalize(%q) = %q, want %q", tc.in, cfg.URL, tc.want)
			}
		})
	}

	// Verify legacy on-disk config.json transparently migrates via LoadConfig
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"url":"https://web.jasyqm.com/home","target_chat":"我的收藏"}`), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if loaded.URL != DefaultTargetURL {
		t.Fatalf("LoadConfig legacy migration URL = %q, want %q", loaded.URL, DefaultTargetURL)
	}
}
