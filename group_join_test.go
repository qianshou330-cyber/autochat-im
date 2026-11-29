package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// Faithful mock of TioIM's search + addfriend + addreview + chat-editor DOM extracted from web.jasyqm.com.
const mockTioIMHTML = `<!doctype html>
<html lang="zh-CN">
<head><meta charset="utf-8"><title>Mock TioIM</title></head>
<body>
  <div class="search-in">
    <i class="iconfont iconIMweb_add addicon" id="plusBtn"></i>
    <ul class="more-oper" id="moreOper" style="display:none;">
      <li class="more-item" id="addFriendMenu"><i class="iconIMweb_addfriends"></i>加好友/群</li>
    </ul>
  </div>

  <div id="tioim-chat-list">
    <div class="chat-col active" data-name="我的收藏"><span class="chat-name">我的收藏</span></div>
  </div>

  <div class="chat-top"><span class="chat-name" id="activeChatTitle">我的收藏</span></div>
  <div id="chat-editor" contenteditable="true" style="width:400px;height:60px;border:1px solid #ccc;"></div>
  <div class="chat-send-bot"><button class="primarybtn" id="sendBtn">发送</button></div>
  <div id="sentLog"></div>

  <div id="modalHost"></div>
  <div id="reviewHost"></div>
  <div id="toastHost"></div>

  <script>
    window.__sentMessages = [];
    window.__addFriendClosedAfterJoin = false;

    function showToast(msg) {
      const host = document.getElementById('toastHost');
      host.innerHTML = '<div class="vl-notify-msg">' + msg + '</div>';
    }

    function switchChat(name) {
      const list = document.getElementById('tioim-chat-list');
      list.querySelectorAll('.chat-col').forEach(el => el.classList.remove('active'));
      let col = Array.from(list.querySelectorAll('.chat-col')).find(el => el.dataset.name === name);
      if (!col) {
        col = document.createElement('div');
        col.className = 'chat-col';
        col.dataset.name = name;
        col.innerHTML = '<span class="chat-name">' + name + '</span>';
        list.appendChild(col);
      }
      col.classList.add('active');
      document.getElementById('activeChatTitle').textContent = name;
    }

    document.getElementById('sendBtn').addEventListener('click', () => {
      const ed = document.getElementById('chat-editor');
      const active = document.getElementById('activeChatTitle').textContent;
      window.__sentMessages.push({ chat: active, html: ed.innerHTML, text: ed.innerText });
      ed.innerHTML = '';
    });

    document.getElementById('plusBtn').addEventListener('click', () => {
      document.getElementById('moreOper').style.display = 'block';
    });

    document.getElementById('addFriendMenu').addEventListener('click', () => {
      document.getElementById('moreOper').style.display = 'none';
      const host = document.getElementById('modalHost');
      host.innerHTML =
        '<div class="modelbody addfriend">' +
          '<i class="iconfont iconIMweb_cancel_cancel" id="closeAddFriend"></i>' +
          '<div class="user-search">' +
            '<div class="search-input"><input type="text" placeholder="请输入手机号、账号、群号" id="groupSearchInput" /></div>' +
            '<button class="primarybtn" id="doSearchBtn">查找</button>' +
          '</div>' +
          '<ul id="searchUserList"></ul>' +
        '</div>';

      document.getElementById('closeAddFriend').addEventListener('click', () => {
        host.innerHTML = '';
      });

      document.getElementById('doSearchBtn').addEventListener('click', () => {
        const val = document.getElementById('groupSearchInput').value.trim();
        const ul = document.getElementById('searchUserList');
        setTimeout(() => {
          if (val === '111111') {
            ul.innerHTML =
              '<li class="search-row"><div class="search-center"><p class="search-nick">老成员群</p></div>' +
              '<span class="apply-add" id="rowBtn">查看</span></li>';
            document.getElementById('rowBtn').addEventListener('click', () => {
              host.innerHTML = '';
              setTimeout(() => switchChat('老成员群'), 150);
            });
          } else if (val === '222222') {
            ul.innerHTML =
              '<li class="search-row"><div class="search-center"><p class="search-nick">新加目标群</p></div>' +
              '<span class="apply-add" id="rowBtn">加群</span></li>';
            document.getElementById('rowBtn').addEventListener('click', () => openReviewModal('新加目标群', 'direct'));
          } else if (val === '333333') {
            ul.innerHTML =
              '<li class="search-row"><div class="search-center"><p class="search-nick">审核群</p></div>' +
              '<span class="apply-add" id="rowBtn">加群</span></li>';
            document.getElementById('rowBtn').addEventListener('click', () => openReviewModal('审核群', 'review'));
          } else if (val === '444444') {
            ul.innerHTML =
              '<li class="search-row"><div class="search-center"><p class="search-nick">满员群</p></div>' +
              '<span class="apply-add" id="rowBtn">加群</span></li>';
            document.getElementById('rowBtn').addEventListener('click', () => openReviewModal('满员群', 'full'));
          } else {
            ul.innerHTML = '<div class="search-nouser">无数据</div>';
          }
        }, 120);
      });
    });

    function openReviewModal(groupName, mode) {
      const rhost = document.getElementById('reviewHost');
      rhost.innerHTML =
        '<div class="modelbody">' +
          '<div class="maintitle"> 加群申请 </div>' +
          '<div class="content"><input placeholder="请输入进群理由" /></div>' +
          '<div class="button-group">' +
            '<button class="primarybtn default" id="cancelReview"> 取消 </button>' +
            '<button class="primarybtn" id="confirmReview">确定申请</button>' +
          '</div>' +
        '</div>';
      document.getElementById('cancelReview').addEventListener('click', () => { rhost.innerHTML = ''; });
      document.getElementById('confirmReview').addEventListener('click', () => {
        setTimeout(() => {
          rhost.innerHTML = '';
          if (mode === 'direct') {
            // Replicates exact TioIM behavior: toast "加入成功", async searchLiClick,
            // while .modelbody.addfriend remains open until closed by caller!
            showToast('加入成功');
            setTimeout(() => switchChat(groupName), 180);
          } else if (mode === 'review') {
            showToast('申请成功');
          } else if (mode === 'full') {
            showToast('群人数已满，加入失败');
          }
        }, 120);
      });
    }
  </script>
</body>
</html>`

func TestOpenGroupByIDAutoJoinFlow(t *testing.T) {
	if _, err := FindBrowser(""); err != nil {
		t.Skipf("no Chrome/Edge installed in test environment: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(mockTioIMHTML))
	}))
	defer srv.Close()

	bot := NewBot(t.TempDir(), true)
	defer bot.CloseBrowser()

	cfg := DefaultConfig()
	cfg.URL = srv.URL
	browserCtx, _, err := bot.ensureBrowser(cfg, true)
	if err != nil {
		t.Fatalf("ensureBrowser: %v", err)
	}

	reloadMock := func(t *testing.T) {
		t.Helper()
		ctx, cancel := context.WithTimeout(browserCtx, 10*time.Second)
		defer cancel()
		if err := chromedp.Do(ctx, chromedp.Navigate(srv.URL)); err != nil {
			t.Fatalf("navigate mock: %v", err)
		}
	}

	t.Run("AlreadyInGroup_ClickView", func(t *testing.T) {
		reloadMock(t)
		active, err := bot.openGroupByID(context.Background(), browserCtx, "111111")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if active != "老成员群" {
			t.Fatalf("got active chat %q, want 老成员群", active)
		}
	})

	t.Run("NotInGroup_AutoJoinAndSend", func(t *testing.T) {
		reloadMock(t)
		active, err := bot.openGroupByID(context.Background(), browserCtx, "222222")
		if err != nil {
			t.Fatalf("unexpected auto-join error: %v", err)
		}
		if active != "新加目标群" {
			t.Fatalf("got active chat %q, want 新加目标群", active)
		}

		// Verify leftover .modelbody.addfriend dialog was closed cleanly
		ctx, cancel := context.WithTimeout(browserCtx, 3*time.Second)
		addFriendStillOpen, _ := chromedp.Run(ctx, chromedp.Evaluate[bool](`!!document.querySelector('.modelbody.addfriend')`))
		cancel()
		if addFriendStillOpen {
			t.Fatal("expected leftover .modelbody.addfriend modal to be closed after auto-join")
		}

		// Send a real message right into the newly joined group
		msg := RenderMessageTemplate("👤 推荐人：鱼\n👤 新伙伴：杜", "acc1", "小明", "12:00:00", 1, true)
		if err := bot.sendSingleMessage(context.Background(), browserCtx, msg); err != nil {
			t.Fatalf("sendSingleMessage after auto-join: %v", err)
		}

		type sentItem struct {
			Chat string `json:"chat"`
			Text string `json:"text"`
		}
		ctx2, cancel2 := context.WithTimeout(browserCtx, 3*time.Second)
		sent, err := chromedp.Run(ctx2, chromedp.Evaluate[[]sentItem](`window.__sentMessages`))
		cancel2()
		if err != nil || len(sent) != 1 {
			t.Fatalf("expected 1 sent message, got %+v (err=%v)", sent, err)
		}
		if sent[0].Chat != "新加目标群" || !strings.Contains(sent[0].Text, "推荐人：小明") {
			t.Fatalf("unexpected sent payload: %+v", sent[0])
		}
	})

	t.Run("NotInGroup_NeedsAdminReview", func(t *testing.T) {
		reloadMock(t)
		_, err := bot.openGroupByID(context.Background(), browserCtx, "333333")
		if err == nil || !strings.Contains(err.Error(), "入群审核") {
			t.Fatalf("expected admin review error, got: %v", err)
		}
	})

	t.Run("NotInGroup_JoinRejected", func(t *testing.T) {
		reloadMock(t)
		_, err := bot.openGroupByID(context.Background(), browserCtx, "444444")
		if err == nil || !strings.Contains(err.Error(), "群人数已满") {
			t.Fatalf("expected join rejected error, got: %v", err)
		}
	})
}
