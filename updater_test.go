package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCompareVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"v1.0.1", "1.0.0", 1},
		{"1.0.0", "v1.0.1", -1},
		{"1.2.10", "1.2.2", 1},
		{"2.0.0", "1.9.9", 1},
		{"1.0.1-beta", "1.0.0", 1},
	}
	for _, tc := range cases {
		if got := CompareVersion(tc.a, tc.b); got != tc.want {
			t.Fatalf("CompareVersion(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestCheckUpdateCustomManifest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version":      "1.2.0",
			"notes":        "优化群号查找速度",
			"download_url": "https://example.com/AutoChat.exe",
			"sha256":       "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		})
	}))
	defer srv.Close()

	bot := NewBot(t.TempDir(), true)
	upd := NewUpdater(bot)
	info := upd.CheckUpdate(context.Background(), srv.URL)
	if info.Error != "" {
		t.Fatalf("unexpected error: %s", info.Error)
	}
	if !info.HasUpdate || info.LatestVersion != "1.2.0" {
		t.Fatalf("expected HasUpdate=true v1.2.0, got %+v", info)
	}
}

func TestCheckUpdateGitHubRelease(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v1.3.5",
			"body":     "更新说明\nSHA256: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			"assets": []map[string]string{
				{"name": "AutoChat.exe", "browser_download_url": "https://example.com/AutoChat.exe"},
				{"name": "autochat-linux", "browser_download_url": "https://example.com/autochat-linux"},
			},
		})
	}))
	defer srv.Close()

	bot := NewBot(t.TempDir(), true)
	upd := NewUpdater(bot)
	info := upd.CheckUpdate(context.Background(), srv.URL)
	if info.Error != "" {
		t.Fatalf("unexpected error: %s", info.Error)
	}
	if !info.HasUpdate || info.LatestVersion != "1.3.5" || info.DownloadURL == "" {
		t.Fatalf("unexpected info: %+v", info)
	}
	if info.SHA256 != "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
		t.Fatalf("sha256 not extracted from release body: %q", info.SHA256)
	}
}

func TestParseAccounts(t *testing.T) {
	raw := `
# comment line
user1 pass1
user2	pass2
user3----pass3
user4:pass4
user5：pass5
user6,pass6
user7|pass7
账号:user8 密码:pass8
`
	got := ParseAccounts(raw)
	if len(got) != 8 {
		t.Fatalf("expected 8 accounts, got %d: %+v", len(got), got)
	}
	for i := 0; i < 8; i++ {
		wantAcc := "user" + string(rune('1'+i))
		wantPwd := "pass" + string(rune('1'+i))
		if got[i].Account != wantAcc || got[i].Password != wantPwd {
			t.Fatalf("idx %d: got %+v, want %s/%s", i, got[i], wantAcc, wantPwd)
		}
	}
}

func TestRenderMessageTemplate(t *testing.T) {
	raw := "👤 推荐人：鱼\n👤 新伙伴：杜"
	got := RenderMessageTemplate(raw, "user001", "小明", "12:00:00", 1, true)
	want := "👤 推荐人：小明\n👤 新伙伴：杜"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Test ASCII colon, spaces, and $ in nickname (must not break regex replacement)
	got2 := RenderMessageTemplate("推荐人: oldname\n大家好我是{nick}({昵称})", "acc2", "阿强$1", "12:00:00", 2, true)
	want2 := "推荐人: 阿强$1\n大家好我是阿强$1(阿强$1)"
	if got2 != want2 {
		t.Fatalf("got %q, want %q", got2, want2)
	}

	// When disabled, 推荐人 line is unchanged while explicit {nick} still works
	got3 := RenderMessageTemplate("👤 推荐人：鱼\n欢迎 {nick}", "acc3", "小红", "12:00:00", 3, false)
	want3 := "👤 推荐人：鱼\n欢迎 小红"
	if got3 != want3 {
		t.Fatalf("got %q, want %q", got3, want3)
	}
}
