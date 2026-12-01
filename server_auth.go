package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	authCookieName    = "autochat_session"
	authTokenHeader   = "X-AutoChat-Token"
	authSessionTTL    = 7 * 24 * time.Hour
	authMaxFails      = 5
	authLockDuration  = 60 * time.Second
)

type authFailRecord struct {
	count        int
	blockedUntil time.Time
}

// ServerAuth protects the web console, API, SSE, and WebSocket endpoints when running in public server mode.
// When password is empty (default local desktop mode), it acts as a zero-overhead pass-through.
type ServerAuth struct {
	password string
	secret   []byte

	mu    sync.Mutex
	fails map[string]*authFailRecord
}

func NewServerAuth(password string) *ServerAuth {
	password = strings.TrimSpace(password)
	var secret []byte
	if password != "" {
		// Deterministic key derived from the configured password so valid 7-day browser sessions
		// stay logged in smoothly across online self-updates and systemd restarts.
		sum := sha256.Sum256([]byte("autochat-session-hmac-v1:" + password))
		secret = sum[:]
	}
	return &ServerAuth{
		password: password,
		secret:   secret,
		fails:    make(map[string]*authFailRecord),
	}
}

func (a *ServerAuth) Enabled() bool {
	return a != nil && a.password != ""
}

func (a *ServerAuth) verifyPassword(candidate string) bool {
	if !a.Enabled() {
		return true
	}
	if len(candidate) != len(a.password) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(a.password)) == 1
}

func (a *ServerAuth) signSession(expUnix int64) string {
	payload := strconv.FormatInt(expUnix, 10)
	mac := hmac.New(sha256.New, a.secret)
	mac.Write([]byte(payload))
	sig := hex.EncodeToString(mac.Sum(nil))
	return payload + "." + sig
}

func (a *ServerAuth) verifySessionCookie(val string, now time.Time) bool {
	if !a.Enabled() {
		return true
	}
	parts := strings.Split(strings.TrimSpace(val), ".")
	if len(parts) != 2 {
		return false
	}
	expUnix, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || now.Unix() > expUnix {
		return false
	}
	expected := a.signSession(expUnix)
	if len(val) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(val), []byte(expected)) == 1
}

func (a *ServerAuth) isAuthorizedRequest(r *http.Request) bool {
	if !a.Enabled() {
		return true
	}
	if tok := strings.TrimSpace(r.Header.Get(authTokenHeader)); tok != "" {
		if a.verifyPassword(tok) {
			return true
		}
	}
	if c, err := r.Cookie(authCookieName); err == nil && c != nil {
		if a.verifySessionCookie(c.Value, time.Now()) {
			return true
		}
	}
	return false
}

func clientIPKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func (a *ServerAuth) checkRateLimit(ip string, now time.Time) (bool, int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	rec := a.fails[ip]
	if rec == nil {
		return false, 0
	}
	if now.Before(rec.blockedUntil) {
		remain := int(rec.blockedUntil.Sub(now).Seconds()) + 1
		return true, remain
	}
	if !rec.blockedUntil.IsZero() && now.After(rec.blockedUntil) {
		delete(a.fails, ip)
	}
	return false, 0
}

func (a *ServerAuth) recordFailure(ip string, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	rec := a.fails[ip]
	if rec == nil {
		rec = &authFailRecord{}
		a.fails[ip] = rec
	}
	rec.count++
	if rec.count >= authMaxFails {
		rec.blockedUntil = now.Add(authLockDuration)
		rec.count = 0
	}
}

func (a *ServerAuth) clearFailure(ip string) {
	a.mu.Lock()
	delete(a.fails, ip)
	a.mu.Unlock()
}

// Wrap protects next with cookie/header authentication when ServerAuth is enabled.
func (a *ServerAuth) Wrap(next http.Handler) http.Handler {
	if !a.Enabled() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path

		// Public auth routes and brand icon
		if path == "/avatar.png" {
			next.ServeHTTP(w, r)
			return
		}
		if path == "/login" {
			if a.isAuthorizedRequest(r) {
				http.Redirect(w, r, "/", http.StatusFound)
				return
			}
			a.serveLoginPage(w, r)
			return
		}
		if path == "/api/login" {
			a.handleLogin(w, r)
			return
		}
		if path == "/api/logout" {
			a.handleLogout(w, r)
			return
		}

		if a.isAuthorizedRequest(r) {
			next.ServeHTTP(w, r)
			return
		}

		if strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/ws/") {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":            false,
				"auth_required": true,
				"error":         "未登录或访问密码无效，请先登录控制台",
			})
			return
		}
		http.Redirect(w, r, "/login", http.StatusFound)
	})
}

func (a *ServerAuth) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	now := time.Now()
	ip := clientIPKey(r)
	if blocked, remain := a.checkRateLimit(ip, now); blocked {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("错误次数过多，请 %d 秒后重试", remain),
		})
		return
	}

	var req struct {
		Password string `json:"password"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if !a.verifyPassword(strings.TrimSpace(req.Password)) {
		a.recordFailure(ip, now)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":    false,
			"error": "访问密码错误，请重新输入",
		})
		return
	}

	a.clearFailure(ip)
	exp := now.Add(authSessionTTL)
	http.SetCookie(w, &http.Cookie{
		Name:     authCookieName,
		Value:    a.signSession(exp.Unix()),
		Path:     "/",
		Expires:  exp,
		MaxAge:   int(authSessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   r.TLS != nil,
	})
	writeJSON(w, map[string]any{"ok": true})
}

func (a *ServerAuth) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     authCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, map[string]any{"ok": true})
}

func (a *ServerAuth) serveLoginPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html>
<html lang="zh-CN">
<head>
  <meta charset="UTF-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1.0" />
  <title>算力IM 助手 · 云端控制台登录</title>
  <link rel="icon" type="image/png" href="/avatar.png" />
  <style>
    * { box-sizing: border-box; margin: 0; padding: 0; }
    body {
      min-height: 100vh;
      display: flex;
      align-items: center;
      justify-content: center;
      padding: 20px;
      background: linear-gradient(135deg, #0f172a 0%%, #1e293b 55%%, #1d4ed8 100%%);
      font-family: "Microsoft YaHei", "PingFang SC", -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
      color: #0f172a;
    }
    .card {
      width: 100%%;
      max-width: 380px;
      background: #ffffff;
      border-radius: 16px;
      padding: 28px 26px 24px;
      box-shadow: 0 24px 60px rgba(0, 0, 0, 0.35);
    }
    .brand {
      display: flex;
      align-items: center;
      gap: 12px;
      margin-bottom: 18px;
    }
    .brand img {
      width: 44px;
      height: 44px;
      border-radius: 50%%;
      border: 2px solid #bfdbfe;
      object-fit: cover;
    }
    .brand h1 { font-size: 17px; font-weight: 700; color: #0f172a; }
    .brand p { font-size: 12px; color: #64748b; margin-top: 2px; }
    .badge {
      display: inline-block;
      font-size: 11px;
      font-weight: 700;
      padding: 2px 8px;
      border-radius: 999px;
      background: #eff6ff;
      color: #1d4ed8;
      border: 1px solid #bfdbfe;
      margin-bottom: 16px;
    }
    label {
      display: block;
      font-size: 12px;
      font-weight: 600;
      color: #334155;
      margin-bottom: 6px;
    }
    input[type="password"] {
      width: 100%%;
      padding: 10px 12px;
      border: 1.5px solid #cbd5e1;
      border-radius: 10px;
      font-size: 14px;
      font-family: inherit;
      outline: none;
      transition: border-color 0.15s, box-shadow 0.15s;
    }
    input[type="password"]:focus {
      border-color: #2563eb;
      box-shadow: 0 0 0 3px rgba(37, 99, 235, 0.16);
    }
    .err {
      min-height: 18px;
      margin: 8px 0 12px;
      font-size: 12px;
      color: #dc2626;
      font-weight: 600;
    }
    button {
      width: 100%%;
      padding: 10px 14px;
      border: none;
      border-radius: 10px;
      background: #2563eb;
      color: #ffffff;
      font-size: 14px;
      font-weight: 700;
      font-family: inherit;
      cursor: pointer;
      transition: background 0.15s;
    }
    button:hover:not(:disabled) { background: #1d4ed8; }
    button:disabled { opacity: 0.6; cursor: not-allowed; }
    .foot {
      margin-top: 14px;
      font-size: 11.5px;
      color: #64748b;
      text-align: center;
      line-height: 1.5;
    }
  </style>
</head>
<body>
  <div class="card">
    <div class="brand">
      <img src="/avatar.png" alt="AutoChat" />
      <div>
        <h1>算力IM 助手 · 云端控制台</h1>
        <p>v%s · 作者：%s · 24×7 托管运行</p>
      </div>
    </div>
    <span class="badge">公网安全门禁已启用</span>
    <form id="loginForm">
      <label for="pw">控制台访问密码</label>
      <input id="pw" type="password" autocomplete="current-password" placeholder="请输入云端控制台访问密码" autofocus required />
      <div id="errBox" class="err"></div>
      <button id="submitBtn" type="submit">登录进入控制台</button>
    </form>
    <div class="foot">登录状态将保持 7 天，关闭网页不会影响服务器后台 24×7 运行。</div>
  </div>
  <script>
    const form = document.getElementById('loginForm');
    const pw = document.getElementById('pw');
    const errBox = document.getElementById('errBox');
    const btn = document.getElementById('submitBtn');
    form.addEventListener('submit', async (e) => {
      e.preventDefault();
      errBox.textContent = '';
      btn.disabled = true;
      btn.textContent = '验证中...';
      try {
        const res = await fetch('/api/login', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ password: pw.value })
        });
        const data = await res.json();
        if (data.ok) {
          location.replace('/');
          return;
        }
        errBox.textContent = data.error || '访问密码错误';
        pw.select();
      } catch (err) {
        errBox.textContent = '连接服务器失败：' + err.message;
      } finally {
        btn.disabled = false;
        btn.textContent = '登录进入控制台';
      }
    });
  </script>
</body>
</html>`, AppVersion, AppAuthor)
}
