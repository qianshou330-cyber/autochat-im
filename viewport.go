package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/gorilla/websocket"
)

type wsClient struct {
	frameCh chan []byte
	metaCh  chan []byte
}

// ViewportBridge streams live JPEG frames from Chrome via CDP Page.startScreencast
// over a local WebSocket and forwards mouse, wheel, keyboard, and resize events back to Chrome.
type ViewportBridge struct {
	mu               sync.Mutex
	clients          map[*wsClient]struct{}
	lastFrame        []byte
	lastError        string
	currentURL       string
	viewWidth        int64
	viewHeight       int64
	streaming        bool
	idleMode         bool
	lastUserInteract time.Time
	snapshotInterval time.Duration
	browserCtx       context.Context
	ackNotify        chan struct{}
	pendingAckID     int64
	hasPendingAck    bool
	ackStop          chan struct{}
	ackSender        func(ctx context.Context, sid int64) // optional test hook
	bot              *Bot
}

func NewViewportBridge(bot *Bot) *ViewportBridge {
	return &ViewportBridge{
		clients:          make(map[*wsClient]struct{}),
		viewWidth:        960,
		viewHeight:       740,
		snapshotInterval: 2500 * time.Millisecond,
		bot:              bot,
	}
}

func (v *ViewportBridge) ActiveClients() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.clients)
}

func (v *ViewportBridge) ClearError() {
	v.mu.Lock()
	v.lastError = ""
	v.mu.Unlock()
}

func (v *ViewportBridge) BroadcastError(msg string) {
	v.mu.Lock()
	v.lastError = msg
	v.mu.Unlock()
	v.broadcastMeta(map[string]any{"type": "error", "message": msg})
}

// SetIdleMode toggles smart low-power mode during long account-switch countdowns:
// when idle is true (and user is not actively interacting with the left Chrome pane),
// high-frequency Screencast pauses and refreshes every ~2.5s via lightweight snapshots;
// when idle becomes false (or user interacts), smooth live Screencast resumes immediately.
func (v *ViewportBridge) SetIdleMode(idle bool) {
	v.mu.Lock()
	v.idleMode = idle
	bctx := v.browserCtx
	hasClients := len(v.clients) > 0
	streaming := v.streaming
	recentInteract := !v.lastUserInteract.IsZero() && time.Since(v.lastUserInteract) < 8*time.Second
	w, h := v.viewWidth, v.viewHeight
	v.mu.Unlock()

	if bctx == nil || !hasClients {
		return
	}
	if idle {
		if streaming && !recentInteract {
			go func() {
				v.PushSnapshotFrame(bctx)
				v.stopScreencast(bctx)
			}()
		}
	} else {
		if !streaming {
			go func() {
				v.startScreencast(bctx, w, h)
				v.PushSnapshotFrame(bctx)
			}()
		}
	}
}

func (v *ViewportBridge) touchUserActivity() {
	v.mu.Lock()
	v.lastUserInteract = time.Now()
	bctx := v.browserCtx
	needWake := v.idleMode && !v.streaming && bctx != nil && len(v.clients) > 0
	w, h := v.viewWidth, v.viewHeight
	v.mu.Unlock()

	if needWake {
		go v.startScreencast(bctx, w, h)
	}
}

// IsUserRecentlyActive reports whether the user interacted with the left Chrome pane within the given window.
func (v *ViewportBridge) IsUserRecentlyActive(within time.Duration) bool {
	if v == nil || within <= 0 {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.lastUserInteract.IsZero() {
		return false
	}
	return time.Since(v.lastUserInteract) < within
}

// AttachBrowser binds a freshly launched Chrome context to the live viewport bridge.
func (v *ViewportBridge) AttachBrowser(browserCtx context.Context) {
	v.mu.Lock()
	if v.ackStop != nil {
		close(v.ackStop)
	}
	ackNotify := make(chan struct{}, 1)
	ackStop := make(chan struct{})
	v.browserCtx = browserCtx
	v.ackNotify = ackNotify
	v.pendingAckID = 0
	v.hasPendingAck = false
	v.ackStop = ackStop
	v.streaming = false
	v.lastError = ""
	w, h := v.viewWidth, v.viewHeight
	snapEvery := v.snapshotInterval
	if snapEvery <= 0 {
		snapEvery = 2500 * time.Millisecond
	}
	v.mu.Unlock()

	// Dedicated goroutine to send Page.screencastFrameAck using a latest-SessionID overwrite slot
	// so heavy frame bursts NEVER drop the latest Ack and deadlock Chrome's Screencast pipeline.
	go func() {
		for {
			select {
			case <-ackStop:
				return
			case <-browserCtx.Done():
				return
			case <-ackNotify:
				for {
					v.mu.Lock()
					if !v.hasPendingAck {
						v.mu.Unlock()
						break
					}
					sid := v.pendingAckID
					v.hasPendingAck = false
					sender := v.ackSender
					v.mu.Unlock()

					if sender != nil {
						sender(browserCtx, sid)
					} else {
						ctx, cancel := context.WithTimeout(browserCtx, 2*time.Second)
						_ = chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
							_, err := cdp.Call(ctx, t, page.ScreencastFrameAck, page.ScreencastFrameAckParams{
								SessionID: sid,
							})
							return err
						}))
						cancel()
					}
				}
			}
		}
	}()

	// Adaptive idle refresh goroutine: pushes a lightweight snapshot every ~2.5s while in switch countdown
	// so incoming group messages remain visible at a fraction of full Screencast CPU/RAM usage.
	go func() {
		ticker := time.NewTicker(snapEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ackStop:
				return
			case <-browserCtx.Done():
				return
			case <-ticker.C:
				v.mu.Lock()
				sameCtx := v.browserCtx == browserCtx
				idle := v.idleMode
				hasClients := len(v.clients) > 0
				streaming := v.streaming
				recentInteract := !v.lastUserInteract.IsZero() && time.Since(v.lastUserInteract) < 8*time.Second
				v.mu.Unlock()
				if !sameCtx || !idle || !hasClients {
					continue
				}
				if recentInteract {
					continue
				}
				if streaming {
					v.stopScreencast(browserCtx)
				}
				v.PushSnapshotFrame(browserCtx)
			}
		}
	}()

	// Apply initial viewport size and start screencast if clients are already watching
	go func() {
		v.applyViewportSize(browserCtx, w, h)
		v.mu.Lock()
		hasClients := len(v.clients) > 0
		curW, curH := v.viewWidth, v.viewHeight
		idle := v.idleMode
		v.mu.Unlock()
		if curW != w || curH != h {
			v.applyViewportSize(browserCtx, curW, curH)
		}
		if hasClients {
			if idle {
				v.PushSnapshotFrame(browserCtx)
			} else {
				v.startScreencast(browserCtx, curW, curH)
			}
		}
	}()
}

func (v *ViewportBridge) DetachBrowser() {
	v.mu.Lock()
	if v.ackStop != nil {
		close(v.ackStop)
		v.ackStop = nil
	}
	v.browserCtx = nil
	v.ackNotify = nil
	v.hasPendingAck = false
	v.streaming = false
	v.mu.Unlock()
}

func (v *ViewportBridge) deliverFrame(data []byte) {
	if len(data) == 0 {
		return
	}
	frameCopy := make([]byte, len(data))
	copy(frameCopy, data)

	v.mu.Lock()
	v.lastFrame = frameCopy
	v.lastError = ""
	clients := make([]*wsClient, 0, len(v.clients))
	for c := range v.clients {
		clients = append(clients, c)
	}
	v.mu.Unlock()

	for _, c := range clients {
		// Drop stale frame if client hasn't flushed previous one yet so latency stays minimal
		select {
		case c.frameCh <- frameCopy:
		default:
			select {
			case <-c.frameCh:
			default:
			}
			select {
			case c.frameCh <- frameCopy:
			default:
			}
		}
	}
}

// HandleCDPEvent must be fast and non-blocking (called directly from chromedp.WithListener).
func (v *ViewportBridge) HandleCDPEvent(ev any) {
	switch e := ev.(type) {
	case *page.EventScreencastFrame:
		if len(e.Data) == 0 {
			return
		}
		v.mu.Lock()
		v.pendingAckID = e.SessionID
		v.hasPendingAck = true
		notify := v.ackNotify
		v.mu.Unlock()

		if notify != nil {
			select {
			case notify <- struct{}{}:
			default:
			}
		}
		v.deliverFrame(e.Data)

	case *page.EventFrameNavigated:
		if e.Frame != nil && e.Frame.ParentID == "" && e.Frame.URL != "" {
			v.SetCurrentURL(e.Frame.URL)
		}
	}
}

// PushSnapshotFrame captures an immediate JPEG frame via Page.captureScreenshot and
// broadcasts it so static pages display right away without waiting for the next compositor repaint.
func (v *ViewportBridge) PushSnapshotFrame(browserCtx context.Context) {
	if browserCtx == nil {
		return
	}
	q := int64(78)
	fast := true
	ctx, cancel := context.WithTimeout(browserCtx, 5*time.Second)
	defer cancel()
	var data []byte
	err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		res, err := cdp.Call(ctx, t, page.CaptureScreenshot, page.CaptureScreenshotParams{
			Format:           page.CaptureScreenshotFormatJpeg,
			Quality:          &q,
			OptimizeForSpeed: &fast,
		})
		if err != nil {
			return err
		}
		data = res.Data
		return nil
	}))
	if err == nil && len(data) > 0 {
		v.deliverFrame(data)
	}
}

func (v *ViewportBridge) SetCurrentURL(u string) {
	if u == "" || u == "about:blank" {
		return
	}
	v.mu.Lock()
	if v.currentURL == u {
		v.mu.Unlock()
		return
	}
	v.currentURL = u
	v.mu.Unlock()
	v.broadcastMeta(map[string]any{"type": "url", "url": u})
}

func (v *ViewportBridge) broadcastMeta(payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	v.mu.Lock()
	clients := make([]*wsClient, 0, len(v.clients))
	for c := range v.clients {
		clients = append(clients, c)
	}
	v.mu.Unlock()
	for _, c := range clients {
		select {
		case c.metaCh <- raw:
		default:
		}
	}
}

func (v *ViewportBridge) applyViewportSize(browserCtx context.Context, w, h int64) {
	if browserCtx == nil || w <= 0 || h <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(browserCtx, 4*time.Second)
	defer cancel()
	_ = chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := cdp.Call(ctx, t, emulation.SetDeviceMetricsOverride, emulation.SetDeviceMetricsOverrideParams{
			Width:             w,
			Height:            h,
			DeviceScaleFactor: 1,
			Mobile:            false,
		})
		return err
	}))
}

func (v *ViewportBridge) startScreencast(browserCtx context.Context, w, h int64) {
	if browserCtx == nil {
		return
	}
	v.mu.Lock()
	if v.browserCtx != browserCtx {
		v.mu.Unlock()
		return
	}
	v.streaming = true
	v.mu.Unlock()

	q := int64(78)
	sendLast := true
	ctx, cancel := context.WithTimeout(browserCtx, 4*time.Second)
	defer cancel()
	_ = chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, _ = cdp.Call(ctx, t, page.StopScreencast, cdp.Empty{})
		_, err := cdp.Call(ctx, t, page.StartScreencast, page.StartScreencastParams{
			Format:        page.StartScreencastFormatJpeg,
			Quality:       &q,
			MaxWidth:      w,
			MaxHeight:     h,
			EveryNthFrame: 2,
			SendLastFrame: &sendLast,
		})
		return err
	}))
}

func (v *ViewportBridge) stopScreencast(browserCtx context.Context) {
	if browserCtx == nil {
		return
	}
	v.mu.Lock()
	v.streaming = false
	v.mu.Unlock()
	ctx, cancel := context.WithTimeout(browserCtx, 2*time.Second)
	defer cancel()
	_ = chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		_, err := cdp.Call(ctx, t, page.StopScreencast, cdp.Empty{})
		return err
	}))
}

var wsUpgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 256 * 1024,
	CheckOrigin:     func(r *http.Request) bool { return true },
}

func (v *ViewportBridge) ServeWS(w http.ResponseWriter, r *http.Request, onConnected func()) bool {
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return false
	}
	defer conn.Close()

	client := &wsClient{
		frameCh: make(chan []byte, 2),
		metaCh:  make(chan []byte, 16),
	}

	v.mu.Lock()
	v.clients[client] = struct{}{}
	bctx := v.browserCtx
	lastFrame := v.lastFrame
	lastErr := v.lastError
	curURL := v.currentURL
	idle := v.idleMode
	needStart := !v.streaming && !idle && bctx != nil
	vw, vh := v.viewWidth, v.viewHeight
	v.mu.Unlock()

	if onConnected != nil {
		onConnected()
	}

	defer func() {
		v.mu.Lock()
		delete(v.clients, client)
		remaining := len(v.clients)
		bctxNow := v.browserCtx
		v.mu.Unlock()
		if remaining == 0 && bctxNow != nil {
			go v.stopScreencast(bctxNow)
		}
	}()

	if curURL != "" {
		if raw, err := json.Marshal(map[string]any{"type": "url", "url": curURL}); err == nil {
			client.metaCh <- raw
		}
	}
	if len(lastFrame) > 0 {
		client.frameCh <- lastFrame
	} else if lastErr != "" {
		if raw, err := json.Marshal(map[string]any{"type": "error", "message": lastErr}); err == nil {
			client.metaCh <- raw
		}
	}
	if needStart {
		go func() {
			v.startScreencast(bctx, vw, vh)
			if len(lastFrame) == 0 {
				v.PushSnapshotFrame(bctx)
			}
		}()
	} else if idle && bctx != nil && len(lastFrame) == 0 {
		go v.PushSnapshotFrame(bctx)
	}

	done := make(chan struct{})
	// Writer goroutine (sole writer to conn)
	go func() {
		ping := time.NewTicker(20 * time.Second)
		defer ping.Stop()
		for {
			select {
			case <-done:
				return
			case raw := <-client.metaCh:
				_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if err := conn.WriteMessage(websocket.TextMessage, raw); err != nil {
					return
				}
			case frame := <-client.frameCh:
				_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
					return
				}
			case <-ping.C:
				_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
					return
				}
			}
		}
	}()

	// Reader loop: forward interactive mouse, wheel, keyboard, resize & navigation to Chrome
	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if msgType != websocket.TextMessage {
			continue
		}
		v.handleClientCommand(data)
	}
	close(done)
	return true
}

func (v *ViewportBridge) handleClientCommand(data []byte) {
	var msg struct {
		Type       string  `json:"type"`
		Action     string  `json:"action"`
		X          float64 `json:"x"`
		Y          float64 `json:"y"`
		Button     string  `json:"button"`
		Buttons    int64   `json:"buttons"`
		ClickCount int64   `json:"clickCount"`
		DeltaX     float64 `json:"deltaX"`
		DeltaY     float64 `json:"deltaY"`
		Modifiers  int64   `json:"modifiers"`
		Key        string  `json:"key"`
		Code       string  `json:"code"`
		KeyCode    int64   `json:"keyCode"`
		Text       string  `json:"text"`
		Width      int64   `json:"width"`
		Height     int64   `json:"height"`
		URL        string  `json:"url"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}

	// Preserve resize dimensions even before BootEmbeddedBrowser finishes attaching browserCtx.
	if msg.Type == "resize" {
		w, h := msg.Width, msg.Height
		if w < 420 {
			w = 420
		}
		if w > 2200 {
			w = 2200
		}
		if h < 360 {
			h = 360
		}
		if h > 1400 {
			h = 1400
		}
		v.mu.Lock()
		changed := v.viewWidth != w || v.viewHeight != h
		v.viewWidth, v.viewHeight = w, h
		bctx := v.browserCtx
		idle := v.idleMode
		v.mu.Unlock()
		if changed && bctx != nil {
			go func() {
				v.applyViewportSize(bctx, w, h)
				if !idle {
					v.startScreencast(bctx, w, h)
				}
				v.PushSnapshotFrame(bctx)
			}()
		}
		return
	}

	v.mu.Lock()
	bctx := v.browserCtx
	v.mu.Unlock()
	if bctx == nil {
		return
	}

	// Any user interaction in the left Chrome pane wakes up smooth real-time streaming immediately.
	v.touchUserActivity()

	switch msg.Type {

	case "mouse":
		btn := input.MouseButtonNone
		switch msg.Button {
		case "left":
			btn = input.MouseButtonLeft
		case "right":
			btn = input.MouseButtonRight
		case "middle":
			btn = input.MouseButtonMiddle
		}
		evType := input.DispatchMouseEventType(msg.Action)
		go func() {
			ctx, cancel := context.WithTimeout(bctx, 2*time.Second)
			defer cancel()
			_ = chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
				_, err := cdp.Call(ctx, t, input.DispatchMouseEvent, input.DispatchMouseEventParams{
					Type:       evType,
					X:          msg.X,
					Y:          msg.Y,
					Button:     btn,
					Buttons:    msg.Buttons,
					ClickCount: msg.ClickCount,
					DeltaX:     msg.DeltaX,
					DeltaY:     msg.DeltaY,
					Modifiers:  msg.Modifiers,
				})
				return err
			}))
		}()

	case "key":
		evType := input.DispatchKeyEventType(msg.Action)
		go func() {
			ctx, cancel := context.WithTimeout(bctx, 2*time.Second)
			defer cancel()
			_ = chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
				_, err := cdp.Call(ctx, t, input.DispatchKeyEvent, input.DispatchKeyEventParams{
					Type:                  evType,
					Key:                   msg.Key,
					Code:                  msg.Code,
					Text:                  msg.Text,
					UnmodifiedText:        msg.Text,
					WindowsVirtualKeyCode: msg.KeyCode,
					NativeVirtualKeyCode:  msg.KeyCode,
					Modifiers:             msg.Modifiers,
				})
				return err
			}))
		}()

	case "insert_text":
		if msg.Text == "" {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(bctx, 2*time.Second)
			defer cancel()
			_ = chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
				_, err := cdp.Call(ctx, t, input.InsertText, input.InsertTextParams{Text: msg.Text})
				return err
			}))
		}()

	case "navigate":
		targetURL := strings.TrimSpace(msg.URL)
		if targetURL == "" {
			return
		}
		if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
			targetURL = "https://" + targetURL
		}
		go func() {
			ctx, cancel := context.WithTimeout(bctx, 25*time.Second)
			defer cancel()
			_ = chromedp.Do(ctx, chromedp.Navigate(targetURL))
			v.SetCurrentURL(targetURL)
		}()

	case "reload":
		go func() {
			ctx, cancel := context.WithTimeout(bctx, 20*time.Second)
			defer cancel()
			_ = chromedp.Do(ctx, chromedp.Reload())
		}()

	case "back":
		go func() {
			ctx, cancel := context.WithTimeout(bctx, 5*time.Second)
			defer cancel()
			_ = chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](`window.history.back()`))
		}()
	}
}
