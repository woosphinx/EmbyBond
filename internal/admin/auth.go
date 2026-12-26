package admin

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	adminCookieName   = "embybond_admin"
	adminSessionTTL   = 12 * time.Hour
	adminMaxBodyBytes = 64 << 10
	loginMaxFails     = 5
	loginWindow       = 5 * time.Minute
	loginLockout      = 5 * time.Minute
	pbkdf2Iterations  = 100000
	pbkdf2KeyLen      = 32
	minAdminPassword  = 8
)

type adminAuthFile struct {
	Algo       string `json:"algo"`
	Iterations int    `json:"iterations"`
	Salt       string `json:"salt"`
	Hash       string `json:"hash"`
}

type adminSession struct {
	Token     string
	CSRF      string
	IP        string
	ExpiresAt time.Time
}

type loginFailState struct {
	WindowStart time.Time
	Count       int
	BlockedTill time.Time
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	if iter < 1 {
		iter = 1
	}
	blocks := (keyLen + sha256.Size - 1) / sha256.Size
	out := make([]byte, 0, blocks*sha256.Size)
	for block := 1; block <= blocks; block++ {
		var counter [4]byte
		binary.BigEndian.PutUint32(counter[:], uint32(block))
		mac := hmac.New(sha256.New, password)
		mac.Write(salt)
		mac.Write(counter[:])
		u := mac.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 1; i < iter; i++ {
			mac.Reset()
			mac.Write(u)
			u = mac.Sum(u[:0])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}

// SetAdminPassword writes a salted PBKDF2-HMAC-SHA256 verifier. The plaintext
// password is never stored. Used by the --set-admin-password CLI from a trusted
// SSH/local session.
func SetAdminPassword(path, password string) error {
	if len(password) < minAdminPassword {
		return fmt.Errorf("管理员密码至少需要 %d 个字符", minAdminPassword)
	}
	if len(password) > 256 {
		return fmt.Errorf("管理员密码过长")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	hash := pbkdf2SHA256([]byte(password), salt, pbkdf2Iterations, pbkdf2KeyLen)
	f := adminAuthFile{
		Algo: "pbkdf2-sha256", Iterations: pbkdf2Iterations,
		Salt: base64.RawStdEncoding.EncodeToString(salt),
		Hash: base64.RawStdEncoding.EncodeToString(hash),
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return writeFileAtomic(path, b, 0600)
}

func (a *Admin) authConfigured() (bool, error) {
	_, err := os.Stat(a.d.AdminAuthPath)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

func (a *Admin) verifyPassword(password string) (bool, error) {
	b, err := os.ReadFile(a.d.AdminAuthPath)
	if err != nil {
		return false, err
	}
	var f adminAuthFile
	if err := json.Unmarshal(b, &f); err != nil {
		return false, errors.New("admin auth file invalid")
	}
	if f.Algo != "pbkdf2-sha256" || f.Iterations < 10000 || f.Iterations > 2000000 {
		return false, errors.New("admin auth parameters invalid")
	}
	salt, err := base64.RawStdEncoding.DecodeString(f.Salt)
	if err != nil {
		return false, errors.New("admin auth salt invalid")
	}
	want, err := base64.RawStdEncoding.DecodeString(f.Hash)
	if err != nil || len(want) == 0 {
		return false, errors.New("admin auth hash invalid")
	}
	got := pbkdf2SHA256([]byte(password), salt, f.Iterations, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

func (a *Admin) now() time.Time {
	if a.d.Now != nil {
		return a.d.Now()
	}
	return time.Now()
}

func (a *Admin) createSession(ip string) (*adminSession, error) {
	tok, err := randomToken(32)
	if err != nil {
		return nil, err
	}
	csrf, err := randomToken(24)
	if err != nil {
		return nil, err
	}
	sess := &adminSession{Token: tok, CSRF: csrf, IP: ip, ExpiresAt: a.now().Add(adminSessionTTL)}
	a.authMu.Lock()
	if a.sessions == nil {
		a.sessions = map[string]*adminSession{}
	}
	// opportunistic cleanup
	now := a.now()
	for t, s := range a.sessions {
		if now.After(s.ExpiresAt) {
			delete(a.sessions, t)
		}
	}
	a.sessions[tok] = sess
	a.authMu.Unlock()
	return sess, nil
}

func (a *Admin) lookupSession(r *http.Request) *adminSession {
	c, err := r.Cookie(adminCookieName)
	if err != nil || c.Value == "" {
		return nil
	}
	a.authMu.Lock()
	defer a.authMu.Unlock()
	s := a.sessions[c.Value]
	if s == nil {
		return nil
	}
	if a.now().After(s.ExpiresAt) {
		delete(a.sessions, c.Value)
		return nil
	}
	return s
}

func (a *Admin) deleteSession(token string) {
	a.authMu.Lock()
	delete(a.sessions, token)
	a.authMu.Unlock()
}

func setSessionCookie(w http.ResponseWriter, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: adminCookieName, Value: token, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		MaxAge: maxAge, Secure: false, // management UI is served over LAN HTTP
	})
}

func remoteIPAdmin(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func isLoopbackRequest(r *http.Request) bool {
	ip := net.ParseIP(remoteIPAdmin(r))
	return ip != nil && ip.IsLoopback()
}

// validAdminHost blocks DNS-rebinding style requests whose Host is neither the
// configured LAN address, loopback, nor the configured admin listen host.
func (a *Admin) validAdminHost(r *http.Request) bool {
	host := strings.ToLower(r.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else if strings.Count(host, ":") == 1 {
		host = strings.SplitN(host, ":", 2)[0]
	}
	host = strings.Trim(host, "[]")
	allowed := map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}
	if a.d.LANIP != "" {
		allowed[strings.ToLower(a.d.LANIP)] = true
	}
	if h, _, err := net.SplitHostPort(a.d.AdminListen); err == nil && h != "" && h != "0.0.0.0" && h != "::" {
		allowed[strings.ToLower(strings.Trim(h, "[]"))] = true
	}
	return allowed[host]
}

func sameOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

func contentTypeJSON(r *http.Request) bool {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	return ct == "application/json"
}

func (a *Admin) loginBlocked(ip string) (bool, time.Duration) {
	a.authMu.Lock()
	defer a.authMu.Unlock()
	st := a.loginFails[ip]
	if st == nil {
		return false, 0
	}
	now := a.now()
	if now.Before(st.BlockedTill) {
		return true, st.BlockedTill.Sub(now)
	}
	if now.Sub(st.WindowStart) > loginWindow {
		delete(a.loginFails, ip)
		return false, 0
	}
	return false, 0
}

func (a *Admin) recordLoginResult(ip string, ok bool) {
	a.authMu.Lock()
	defer a.authMu.Unlock()
	if a.loginFails == nil {
		a.loginFails = map[string]*loginFailState{}
	}
	now := a.now()
	if ok {
		delete(a.loginFails, ip)
		return
	}
	st := a.loginFails[ip]
	if st == nil || now.Sub(st.WindowStart) > loginWindow {
		st = &loginFailState{WindowStart: now}
		a.loginFails[ip] = st
	}
	st.Count++
	if st.Count >= loginMaxFails {
		st.BlockedTill = now.Add(loginLockout)
	}
}

func (a *Admin) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	configured, err := a.authConfigured()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "管理员认证文件无法读取"})
		return
	}
	s := a.lookupSession(r)
	resp := map[string]any{"ok": true, "authenticated": s != nil, "configured": configured}
	if s != nil {
		resp["csrf"] = s.CSRF
	}
	if !configured {
		resp["needs_setup"] = true
		resp["can_setup"] = isLoopbackRequest(r)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *Admin) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if !contentTypeJSON(r) {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"ok": false, "error": "仅支持 application/json"})
		return
	}
	ip := remoteIPAdmin(r)
	if blocked, wait := a.loginBlocked(ip); blocked {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "error": fmt.Sprintf("登录失败次数过多，请 %.0f 秒后再试", wait.Seconds())})
		return
	}
	configured, err := a.authConfigured()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "管理员认证文件无法读取"})
		return
	}
	if !configured {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "needs_setup": true, "error": "尚未设置管理员密码"})
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if !decodeJSONBody(w, r, &req, adminMaxBodyBytes) {
		return
	}
	ok, err := a.verifyPassword(req.Password)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "管理员认证文件损坏"})
		return
	}
	if !ok {
		a.recordLoginResult(ip, false)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "管理员密码不正确"})
		return
	}
	a.recordLoginResult(ip, true)
	sess, err := a.createSession(ip)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "无法创建会话"})
		return
	}
	setSessionCookie(w, sess.Token, int(adminSessionTTL.Seconds()))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "csrf": sess.CSRF})
}

func (a *Admin) handleSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if !isLoopbackRequest(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "首次设置管理员密码必须在路由器本机完成：SSH 登录后执行 embybond --set-admin-password"})
		return
	}
	if !contentTypeJSON(r) {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"ok": false, "error": "仅支持 application/json"})
		return
	}
	configured, err := a.authConfigured()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "管理员认证文件无法读取"})
		return
	}
	if configured {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "管理员密码已设置"})
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if !decodeJSONBody(w, r, &req, 4096) {
		return
	}
	if err := SetAdminPassword(a.d.AdminAuthPath, req.Password); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	sess, err := a.createSession(remoteIPAdmin(r))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "无法创建会话"})
		return
	}
	setSessionCookie(w, sess.Token, int(adminSessionTTL.Seconds()))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "csrf": sess.CSRF})
}

func (a *Admin) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if s := a.lookupSession(r); s != nil {
		// Logout is a state-changing request: require the session CSRF token so a
		// cross-site page cannot force a logout with SameSite cookie edge cases.
		if !contentTypeJSON(r) {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"ok": false, "error": "仅支持 application/json"})
			return
		}
		csrf := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
		if csrf == "" || subtle.ConstantTimeCompare([]byte(csrf), []byte(s.CSRF)) != 1 {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "CSRF 校验失败，请刷新页面后重试"})
			return
		}
	}
	if c, err := r.Cookie(adminCookieName); err == nil && c.Value != "" {
		a.deleteSession(c.Value)
	}
	setSessionCookie(w, "", -1)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// requireAdmin enforces session auth, CSRF (for writes), Host/Origin checks and
// JSON content type on all sensitive management APIs.
func (a *Admin) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.validAdminHost(r) || !sameOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "非法的主机或来源"})
			return
		}
		sess := a.lookupSession(r)
		if sess == nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "请先登录管理员账号"})
			return
		}
		if r.Method == http.MethodPost {
			if !contentTypeJSON(r) {
				writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"ok": false, "error": "仅支持 application/json"})
				return
			}
			csrf := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
			if csrf == "" || subtle.ConstantTimeCompare([]byte(csrf), []byte(sess.CSRF)) != 1 {
				writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "CSRF 校验失败，请刷新页面后重试"})
				return
			}
		} else if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
			return
		}
		next(w, r)
	}
}

// decodeJSONBody enforces an exact body limit before decoding and disallows
// unknown trailing JSON. Reading the whole body first prevents an oversized
// payload from hiding behind trailing whitespace after the first JSON value.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": "请求体过大"})
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "读取请求失败"})
		}
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(dst); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式不正确"})
		return false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求包含多余内容"})
		return false
	}
	return true
}
