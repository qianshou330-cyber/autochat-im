package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestWindowLifecycleEarlyLauncherExitNeverQuits(t *testing.T) {
	lc := newWindowLifecycle(0)

	// Simulate Windows Chrome/Edge --app launcher stub handing off and exiting at t=200ms
	lc.MarkUIProcessExited(200)

	// Simulate GET / arriving at t=2.5s (which triggered the fatal v1.0.3 Layer 2 premature exit)
	lc.MarkHTTPActivity(2500)

	// Even with a 10-second cold-start/Defender delay before SSE/WS connects, must NEVER quit
	for now := int64(2500); now <= 12500; now += 250 {
		if lc.ShouldQuit(now, 0) {
			t.Fatalf("premature quit at t=%dms before any stream connected", now)
		}
	}

	// Persistent SSE/WS connects at t=12600ms
	lc.MarkStreamConnected(12600)
	for now := int64(12600); now <= 30000; now += 500 {
		if lc.ShouldQuit(now, 2) {
			t.Fatalf("premature quit at t=%dms while streams active", now)
		}
	}
}

func TestWindowLifecycleNeverQuitsWhileStreamsActive(t *testing.T) {
	lc := newWindowLifecycle(0)
	lc.MarkStreamConnected(1000)
	lc.MarkUIProcessExited(1500)
	lc.MarkClosing(2000)

	// Invariant: activeStreams > 0 must NEVER trigger quit regardless of closing/exit flags
	for now := int64(2000); now <= 20000; now += 250 {
		if lc.ShouldQuit(now, 1) {
			t.Fatalf("quit triggered at t=%dms despite active stream", now)
		}
	}
}

func TestWindowLifecycleF5RefreshDoesNotQuit(t *testing.T) {
	lc := newWindowLifecycle(0)
	lc.MarkStreamConnected(1000)
	// Suppose launcher process exited late at t=2000ms while window remained open
	lc.MarkUIProcessExited(2000)
	if lc.ShouldQuit(5000, 2) {
		t.Fatal("unexpected quit while active")
	}

	// User hits F5 at t=60000ms: beforeunload sends /api/closing and streams disconnect briefly
	lc.MarkClosing(60000)
	lc.MarkStreamDisconnected(60000)
	if lc.ShouldQuit(60100, 0) {
		t.Fatal("unexpected quit 100ms into F5 refresh")
	}

	// Browser reloads GET / at +120ms, clearing closingAtMs and refreshing lastActiveMs
	lc.MarkHTTPActivity(60120)
	if lc.ShouldQuit(60250, 0) {
		t.Fatal("unexpected quit after F5 GET /")
	}

	// Streams reconnect at +260ms
	lc.MarkStreamConnected(60260)
	if lc.ShouldQuit(61500, 2) {
		t.Fatal("unexpected quit after F5 reconnect")
	}
}

func TestWindowLifecycleCloseXExitsCleanly(t *testing.T) {
	// Layer 1: /api/closing beacon + disconnect (even if uiCmd exited early at startup)
	t.Run("Layer1_ClosingBeacon", func(t *testing.T) {
		lc := newWindowLifecycle(0)
		lc.MarkUIProcessExited(150) // ignored early stub exit
		lc.MarkStreamConnected(1000)
		lc.MarkClosing(5000)
		lc.MarkStreamDisconnected(5000)

		if lc.ShouldQuit(5750, 0) {
			t.Fatal("should wait ~1s for F5 grace window")
		}
		if !lc.ShouldQuit(6000, 0) {
			t.Fatal("Layer 1 should quit at +1000ms after /api/closing and disconnect")
		}
	})

	// Layer 2: uiCmd exits after stream was running + disconnect
	t.Run("Layer2_UIProcessExited", func(t *testing.T) {
		lc := newWindowLifecycle(0)
		lc.MarkStreamConnected(1000)
		lc.MarkStreamDisconnected(5000)
		lc.MarkUIProcessExited(5050)

		if lc.ShouldQuit(5600, 0) {
			t.Fatal("should wait for disconnect grace window")
		}
		if !lc.ShouldQuit(5800, 0) {
			t.Fatal("Layer 2 should quit at +800ms after UI exit and disconnect")
		}
	})

	// Layer 3: Window force-killed (no /api/closing, no uiCmd exit)
	t.Run("Layer3_StreamsDropped", func(t *testing.T) {
		lc := newWindowLifecycle(0)
		lc.MarkUIProcessExited(150) // ignored early stub exit
		lc.MarkStreamConnected(1000)
		lc.MarkStreamDisconnected(5000)

		if lc.ShouldQuit(7250, 0) {
			t.Fatal("Layer 3 should not quit before 2.5s")
		}
		if !lc.ShouldQuit(7500, 0) {
			t.Fatal("Layer 3 should quit at +2500ms after all streams drop")
		}
	})
}

func TestViewportResizeBeforeAttachPreserved(t *testing.T) {
	bot := NewBot(t.TempDir(), true)
	vb := bot.Viewport

	vb.handleClientCommand([]byte(`{"type":"resize","width":1120,"height":820}`))
	vb.mu.Lock()
	w, h := vb.viewWidth, vb.viewHeight
	vb.mu.Unlock()
	if w != 1120 || h != 820 {
		t.Fatalf("expected pre-attach resize 1120x820 to be saved, got %dx%d", w, h)
	}
}

func TestViewportBroadcastErrorDeliveredToLateClient(t *testing.T) {
	bot := NewBot(t.TempDir(), true)
	vb := bot.Viewport

	wantMsg := "内置浏览器启动失败：未找到 Chrome"
	vb.BroadcastError(wantMsg)

	connected := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vb.ServeWS(w, r, func() {
			connected = true
		})
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read ws error msg: %v", err)
	}
	if mt != websocket.TextMessage {
		t.Fatalf("expected text message, got %d", mt)
	}
	var payload map[string]string
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload["type"] != "error" || payload["message"] != wantMsg {
		t.Fatalf("unexpected ws payload: %+v", payload)
	}
	if !connected {
		t.Fatal("expected onConnected callback to fire")
	}
}
