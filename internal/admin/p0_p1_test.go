package admin

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"embybond/internal/passwall"
	"embybond/internal/version"
)

func writeTestConfig(t *testing.T, path string, port int) {
	t.Helper()
	cfg := `{
  "listen": "192.168.3.1:` + itoa(port) + `",
  "origin": "https://old.example.com",
  "api_exit": "127.0.0.1:10901",
  "exits": [{"name":"A","socks":"127.0.0.1:10901"},{"name":"B","socks":"127.0.0.1:10902"}],
  "media_hosts": ["old-media.example.com"],
  "aggregate": true,
  "chunk_size_kb": 512,
  "window_mb": 8,
  "exit_concurrency": 4,
  "chunk_timeout_sec": 45,
  "probe_timeout_sec": 25,
  "mapping_ttl_sec": 10800,
  "max_mappings": 512,
  "log_level": "info"
}`
	if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

const testUCI = `passwall.node1=nodes
passwall.node1.remarks='Node A'
passwall.node1.type='Xray'
passwall.node1.protocol='vless'
passwall.node1.reality='1'
passwall.node1.address='198.51.100.10'
passwall.node1.port='443'
passwall.node1.uuid='123e4567-e89b-12d3-a456-426614174000'
passwall.node1.flow='xtls-rprx-vision'
passwall.node1.tls_serverName='www.example.com'
passwall.node1.reality_publicKey='AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA'
passwall.node1.reality_shortId='abcd1234'
passwall.node1.fingerprint='chrome'
passwall.node2=nodes
passwall.node2.remarks='Node B'
passwall.node2.type='Xray'
passwall.node2.protocol='vless'
passwall.node2.reality='1'
passwall.node2.address='203.0.113.20'
passwall.node2.port='443'
passwall.node2.uuid='123e4567-e89b-12d3-a456-426614174001'
passwall.node2.flow='xtls-rprx-vision'
passwall.node2.tls_serverName='www.example.com'
passwall.node2.reality_publicKey='BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB'
passwall.node2.reality_shortId='beef5678'
passwall.node2.fingerprint='chrome'
`

type adminTestEnv struct {
	t     *testing.T
	dir   string
	deps  Deps
	admin *Admin
	h     http.Handler
	now   time.Time
	nowMu sync.Mutex
	pw    string
	nowFn func() time.Time
	files map[string][]byte
}

func newAdminTestEnv(t *testing.T, withPassword bool) *adminTestEnv {
	t.Helper()
	dir := t.TempDir()
	env := &adminTestEnv{t: t, dir: dir, now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC), pw: "CorrectHorse#2026"}
	env.deps = Deps{
		ConfigPath:        filepath.Join(dir, "embybond.json"),
		ExitMetaPath:      filepath.Join(dir, "exits.json"),
		ExitEnginePath:    filepath.Join(dir, "exit-engine"),
		XrayConfigPath:    filepath.Join(dir, "xray.json"),
		SingboxConfigPath: filepath.Join(dir, "singbox.json"),
		AdminListen:       "0.0.0.0:8099",
		AdminAuthPath:     filepath.Join(dir, "admin-auth.json"),
		LANIP:             "192.168.3.1",
		TempDir:           dir,
		UCIOutput:         func() ([]byte, error) { return []byte(testUCI), nil },
		RunCommand:        func(name string, args ...string) error { return nil },
		Output:            func(name string, args ...string) ([]byte, error) { return nil, os.ErrNotExist },
		CheckConfig:       func(engine string, cfg []byte) error { return nil },
		ServicePath:       func(name string) string { return filepath.Join(dir, "init-"+name) },
		Now:               func() time.Time { env.nowMu.Lock(); defer env.nowMu.Unlock(); return env.now },
	}
	writeTestConfig(t, env.deps.ConfigPath, 8098)
	if withPassword {
		if err := SetAdminPassword(env.deps.AdminAuthPath, env.pw); err != nil {
			t.Fatal(err)
		}
	}
	env.admin = New(env.deps)
	env.h = env.admin.Handler()
	env.snapshot()
	return env
}

func (e *adminTestEnv) snapshot() {
	files := map[string][]byte{}
	for _, p := range []string{e.deps.ConfigPath, e.deps.ExitMetaPath, e.deps.ExitEnginePath, e.deps.XrayConfigPath, e.deps.SingboxConfigPath, e.deps.AdminAuthPath} {
		b, err := os.ReadFile(p)
		if err == nil {
			files[p] = append([]byte(nil), b...)
		}
	}
	e.files = files
}

func (e *adminTestEnv) assertFilesUnchanged() {
	for p, want := range e.files {
		got, err := os.ReadFile(p)
		if err != nil {
			if !strings.Contains(err.Error(), "no such file") {
				e.t.Fatalf("read %s: %v", p, err)
			}
			// If the snapshot had the file but now doesn't, that's a change.
			e.t.Fatalf("file %s disappeared", filepath.Base(p))
		}
		if !bytes.Equal(got, want) {
			e.t.Fatalf("file %s modified by an unauthorized request", filepath.Base(p))
		}
	}
	// Also make sure no new auth/config files appeared.
	for _, p := range []string{e.deps.AdminAuthPath, e.deps.ConfigPath} {
		if _, want := e.files[p]; !want {
			if _, err := os.Stat(p); err == nil {
				e.t.Fatalf("new file %s created by unauthorized request", filepath.Base(p))
			}
		}
	}
}

func (e *adminTestEnv) do(method, path, body string, hdr map[string]string, remote string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://127.0.0.1:8099"+path, strings.NewReader(body))
	req.Host = "127.0.0.1:8099"
	if remote != "" {
		req.RemoteAddr = remote
	} else {
		req.RemoteAddr = "127.0.0.1:44444"
	}
	for k, v := range hdr {
		if strings.EqualFold(k, "Host") {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *adminTestEnv) login() (cookie, csrf string) {
	rec := e.do("POST", "/api/login", `{"password":"`+e.pw+`"}`, map[string]string{"Content-Type": "application/json"}, "")
	if rec.Code != 200 {
		e.t.Fatalf("login status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK   bool   `json:"ok"`
		CSRF string `json:"csrf"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	for _, sc := range rec.Header().Values("Set-Cookie") {
		parts := strings.Split(sc, ";")
		k, v, ok := strings.Cut(strings.TrimSpace(parts[0]), "=")
		if ok && k == adminCookieName && v != "" {
			cookie = v
		}
	}
	if !out.OK || out.CSRF == "" || cookie == "" {
		e.t.Fatalf("login response incomplete: body=%s headers=%v", rec.Body.String(), rec.Header())
	}
	return cookie, out.CSRF
}

func TestAdminAnonymousCannotReadOrMutate(t *testing.T) {
	env := newAdminTestEnv(t, true)
	// Public login page and session endpoint remain anonymous.
	if rec := env.do("GET", "/", "", nil, ""); rec.Code != 200 {
		t.Fatalf("index status = %d", rec.Code)
	}
	if rec := env.do("GET", "/api/session", "", nil, ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"authenticated":false`) {
		t.Fatalf("anonymous session status=%d body=%s", rec.Code, rec.Body.String())
	}
	applyBody := `{"listen_port":18098,"server_host":"new.example.com","server_port":443,"server_path":"","node_a":"node1","node_b":"node2","media_hosts":["new-media.example.com"]}`
	cases := []struct{ method, path, body string }{
		{"GET", "/api/state", ""},
		{"POST", "/api/check-port", `{"port":18098}`},
		{"POST", "/api/apply", applyBody},
		{"POST", "/api/test", `{"server_host":"new.example.com","server_port":443,"server_path":"","username":"u","password":"FIXTURE_EMBY_PASS","node_a":"node1","node_b":"node_b"}`},
	}
	for _, tc := range cases {
		rec := env.do(tc.method, tc.path, tc.body, map[string]string{"Content-Type": "application/json"}, "")
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s anonymous status = %d want 401/403 body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
	env.assertFilesUnchanged()
}

func parseSessionCookie(t *testing.T, rec *httptest.ResponseRecorder, wantName string) string {
	t.Helper()
	for _, sc := range rec.Header().Values("Set-Cookie") {
		parts := strings.Split(sc, ";")
		k, v, ok := strings.Cut(strings.TrimSpace(parts[0]), "=")
		if ok && k == wantName && v != "" {
			return v
		}
	}
	return ""
}

func TestAdminSetupAndRecovery(t *testing.T) {
	env := newAdminTestEnv(t, false)
	jsonHdr := map[string]string{"Content-Type": "application/json"}
	// LAN client (non-loopback) can now perform first setup directly in the panel.
	// Password AND recovery question/answer are required.
	rec := env.do("POST", "/api/setup", `{"password":"Another#Password9"}`, jsonHdr, "192.168.3.77:5555")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("setup without recovery status = %d want 400 body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(env.deps.AdminAuthPath); err == nil {
		t.Fatalf("invalid setup created auth file")
	}
	rec = env.do("POST", "/api/setup", `{"password":"Another#Password9","question":"第一只宠物叫什么？","answer":"Biscuit"}`, jsonHdr, "192.168.3.77:5555")
	if rec.Code != http.StatusOK {
		t.Fatalf("LAN setup status=%d body=%s", rec.Code, rec.Body.String())
	}
	raw, err := os.ReadFile(env.deps.AdminAuthPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"Another#Password9", "Biscuit", "biscuit"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("plaintext secret %q stored in auth file", secret)
		}
	}
	var f adminAuthFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if f.Algo != "pbkdf2-sha256" || f.Iterations != pbkdf2Iterations || f.Salt == "" || f.Hash == "" {
		t.Fatalf("unexpected auth file structure: %+v", f)
	}
	if f.RecoveryQuestion != "第一只宠物叫什么？" || f.RecoverySalt == "" || f.RecoveryHash == "" || f.RecoveryIterations != pbkdf2Iterations {
		t.Fatalf("recovery fields missing or malformed: %+v", f)
	}
	// Second setup must be rejected.
	if rec := env.do("POST", "/api/setup", `{"password":"Third#Password9","question":"q?","answer":"a"}`, jsonHdr, "192.168.3.77:5555"); rec.Code != http.StatusConflict {
		t.Fatalf("second setup status = %d want 409", rec.Code)
	}

	// Session advertises recovery availability to the login UI.
	rec = env.do("GET", "/api/session", "", nil, "192.168.3.77:5555")
	var sessOut struct {
		Configured        bool `json:"configured"`
		RecoveryAvailable bool `json:"recovery_available"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &sessOut)
	if rec.Code != 200 || !sessOut.Configured || !sessOut.RecoveryAvailable {
		t.Fatalf("session recovery flag wrong: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Forgot-password question endpoint returns only the question.
	rec = env.do("GET", "/api/forgot/question", "", nil, "192.168.3.77:5555")
	var qOut struct {
		OK       bool   `json:"ok"`
		Question string `json:"question"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &qOut)
	if rec.Code != 200 || !qOut.OK || qOut.Question != "第一只宠物叫什么？" {
		t.Fatalf("recovery question response wrong: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "Biscuit") {
		t.Fatalf("recovery question leaked answer")
	}

	// Wrong answer is rate-limited and returns 401.
	wrongHdr := map[string]string{"Content-Type": "application/json"}
	rec = env.do("POST", "/api/forgot/reset", `{"answer":"wrong","new_password":"NewPassword#2026"}`, wrongHdr, "192.168.3.88:5555")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong recovery answer status = %d want 401 body=%s", rec.Code, rec.Body.String())
	}

	// Correct answer (case-insensitive, trimmed) resets the password and logs in.
	rec = env.do("POST", "/api/forgot/reset", `{"answer":"  biscuit ","new_password":"NewPassword#2026"}`, wrongHdr, "192.168.3.88:5555")
	if rec.Code != http.StatusOK {
		t.Fatalf("recovery reset status=%d body=%s", rec.Code, rec.Body.String())
	}
	resetCookie := parseSessionCookie(t, rec, adminCookieName)
	if resetCookie == "" {
		t.Fatalf("recovery reset did not set session cookie")
	}

	// Old password no longer works; new password does.
	if rec := env.do("POST", "/api/login", `{"password":"Another#Password9"}`, jsonHdr, "192.168.3.99:5555"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old password still accepted: status=%d", rec.Code)
	}
	if rec := env.do("POST", "/api/login", `{"password":"NewPassword#2026"}`, jsonHdr, "192.168.3.100:5555"); rec.Code != http.StatusOK {
		t.Fatalf("new password login failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Recovery question is preserved after password reset and after CLI SetAdminPassword.
	if err := SetAdminPassword(env.deps.AdminAuthPath, "CliPassword#2026"); err != nil {
		t.Fatalf("SetAdminPassword preserving recovery: %v", err)
	}
	rec = env.do("GET", "/api/forgot/question", "", nil, "192.168.3.77:5555")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "第一只宠物叫什么？") {
		t.Fatalf("recovery question lost after password update: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// CLI reset removes the auth file; existing sessions become unusable and the
	// panel returns to first-time setup.
	if err := ResetAdminAuth(env.deps.AdminAuthPath); err != nil {
		t.Fatal(err)
	}
	if rec := env.do("GET", "/api/state", "", map[string]string{"Cookie": adminCookieName + "=" + resetCookie}, "192.168.3.88:5555"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("session still valid after CLI reset: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.do("GET", "/api/session", "", nil, "192.168.3.88:5555")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"needs_setup":true`) {
		t.Fatalf("session after CLI reset should need setup: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.do("POST", "/api/setup", `{"password":"Fresh#Password9","question":"新问题？","answer":"新答案"}`, jsonHdr, "192.168.3.88:5555"); rec.Code != 200 {
		t.Fatalf("setup after CLI reset failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.do("GET", "/api/state", "", map[string]string{"Cookie": adminCookieName + "=" + resetCookie}, "192.168.3.88:5555"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old session survived re-setup: status=%d", rec.Code)
	}

	// SetAdminPassword rejects short password and empty path dir.
	if err := SetAdminPassword(filepath.Join(env.dir, "x.json"), "short"); err == nil {
		t.Fatalf("short password accepted")
	}
}

func TestAdminRecoveryLockoutAndNoRecoveryFallback(t *testing.T) {
	env := newAdminTestEnv(t, true) // password only, no recovery question
	jsonHdr := map[string]string{"Content-Type": "application/json"}
	if rec := env.do("GET", "/api/forgot/question", "", nil, ""); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "--reset-admin-password") {
		t.Fatalf("no-recovery question status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.do("POST", "/api/forgot/reset", `{"answer":"x","new_password":"NewPassword#2026"}`, jsonHdr, ""); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "--reset-admin-password") {
		t.Fatalf("no-recovery reset status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Setup a recovery question directly on the file, then verify answer guessing
	// shares the login IP lockout.
	if err := SetAdminPasswordWithRecovery(env.deps.AdminAuthPath, env.pw, "问题？", "answer"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < loginMaxFails; i++ {
		rec := env.do("POST", "/api/forgot/reset", `{"answer":"wrong","new_password":"NewPassword#2026"}`, jsonHdr, "10.9.9.50:1111")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("wrong answer %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := env.do("POST", "/api/forgot/reset", `{"answer":"answer","new_password":"NewPassword#2026"}`, jsonHdr, "10.9.9.50:1111"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("recovery lockout status=%d want 429 body=%s", rec.Code, rec.Body.String())
	}
	// Recovery with a short new password is rejected without consuming the answer.
	if rec := env.do("POST", "/api/forgot/reset", `{"answer":"answer","new_password":"short"}`, jsonHdr, "10.9.9.51:1111"); rec.Code != http.StatusBadRequest {
		t.Fatalf("short new password status=%d want 400 body=%s", rec.Code, rec.Body.String())
	}
}

func TestAdminLoginSessionCSRFAndGuards(t *testing.T) {
	env := newAdminTestEnv(t, true)
	// Wrong password fails; after 5 failures the IP is locked out.
	for i := 0; i < loginMaxFails; i++ {
		rec := env.do("POST", "/api/login", `{"password":"wrong-password"}`, map[string]string{"Content-Type": "application/json"}, "10.9.9.9:1111")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("fail %d status = %d", i, rec.Code)
		}
	}
	rec := env.do("POST", "/api/login", `{"password":"`+env.pw+`"}`, map[string]string{"Content-Type": "application/json"}, "10.9.9.9:1111")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("lockout status = %d want 429", rec.Code)
	}
	// Non-JSON content type rejected.
	if rec := env.do("POST", "/api/login", `{"password":"`+env.pw+`"}`, map[string]string{"Content-Type": "text/plain"}, ""); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain login status = %d want 415", rec.Code)
	}
	// Valid login.
	rec = env.do("POST", "/api/login", `{"password":"`+env.pw+`"}`, map[string]string{"Content-Type": "application/json"}, "")
	if rec.Code != 200 {
		t.Fatalf("login failed: %d %s", rec.Code, rec.Body.String())
	}
	var cookieVal, csrf string
	for _, c := range rec.Result().Cookies() {
		if c.Name == adminCookieName {
			cookieVal = c.Value
			if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
				t.Fatalf("cookie flags weak: %+v", c)
			}
			if strings.Contains(c.Value, env.pw) || strings.Contains(c.Value, "pbkdf2") {
				t.Fatalf("cookie leaks password material")
			}
		}
	}
	var loginOut struct {
		CSRF string `json:"csrf"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &loginOut)
	csrf = loginOut.CSRF
	if cookieVal == "" || csrf == "" {
		t.Fatalf("missing cookie or csrf")
	}
	cookieHdr := map[string]string{"Cookie": adminCookieName + "=" + cookieVal}

	// GET state with session.
	req := httptest.NewRequest("GET", "http://127.0.0.1:8099/api/state", nil)
	req.Host = "127.0.0.1:8099"
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("Cookie", adminCookieName+"="+cookieVal)
	rec2 := httptest.NewRecorder()
	env.h.ServeHTTP(rec2, req)
	if rec2.Code != 200 {
		t.Fatalf("authorized state status = %d body=%s", rec2.Code, rec2.Body.String())
	}

	// Write operations undergo CSRF / Origin / Host / Content-Type checks and must not touch files.
	env.snapshot()
	writeCases := []struct {
		name   string
		path   string
		body   string
		hdrs   map[string]string
		status int
	}{
		{"missing_csrf", "/api/check-port", `{"port":18098}`, map[string]string{"Content-Type": "application/json", "Cookie": adminCookieName + "=" + cookieVal}, 403},
		{"wrong_csrf_apply", "/api/apply", `{"listen_port":18098,"server_host":"new.example.com","server_port":443,"media_hosts":["new-media.example.com"]}`, map[string]string{"Content-Type": "application/json", "Cookie": adminCookieName + "=" + cookieVal, "X-CSRF-Token": "wrong"}, 403},
		{"bad_host", "/api/check-port", `{"port":18098}`, map[string]string{"Content-Type": "application/json", "Cookie": adminCookieName + "=" + cookieVal, "X-CSRF-Token": csrf, "Host": "evil.example.com"}, 403},
		{"cross_origin", "/api/check-port", `{"port":18098}`, map[string]string{"Content-Type": "application/json", "Cookie": adminCookieName + "=" + cookieVal, "X-CSRF-Token": csrf, "Origin": "http://evil.example.com"}, 403},
		{"wrong_content_type", "/api/check-port", `{"port":18098}`, map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Cookie": adminCookieName + "=" + cookieVal, "X-CSRF-Token": csrf}, 415},
		{"malformed_json", "/api/check-port", `{"port":`, map[string]string{"Content-Type": "application/json", "Cookie": adminCookieName + "=" + cookieVal, "X-CSRF-Token": csrf}, 400},
		{"trailing_json", "/api/check-port", `{"port":18098} {"x":1}`, map[string]string{"Content-Type": "application/json", "Cookie": adminCookieName + "=" + cookieVal, "X-CSRF-Token": csrf}, 400},
		{"oversized_body", "/api/check-port", `{"port":18098}` + strings.Repeat(" ", adminMaxBodyBytes+1024), map[string]string{"Content-Type": "application/json", "Cookie": adminCookieName + "=" + cookieVal, "X-CSRF-Token": csrf}, 413},
	}
	for _, tc := range writeCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "http://127.0.0.1:8099"+tc.path, strings.NewReader(tc.body))
			req.Host = "127.0.0.1:8099"
			req.RemoteAddr = "127.0.0.1:1"
			for k, v := range tc.hdrs {
				if k == "Host" {
					req.Host = v
				} else {
					req.Header.Set(k, v)
				}
			}
			rec := httptest.NewRecorder()
			env.h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d want %d body=%s", rec.Code, tc.status, rec.Body.String())
			}
		})
	}
	env.assertFilesUnchanged()

	// Valid CSRF check-port works.
	goodHdr := map[string]string{"Content-Type": "application/json", "Cookie": adminCookieName + "=" + cookieVal, "X-CSRF-Token": csrf}
	if rec := env.do("POST", "/api/check-port", `{"port":18098}`, goodHdr, ""); rec.Code != 200 {
		t.Fatalf("valid check-port status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Busy: while another apply/test holds the mutex, write API returns 409.
	env.admin.mu.Lock()
	rec = env.do("POST", "/api/apply", `{"listen_port":18098,"server_host":"new.example.com","server_port":443,"media_hosts":["new-media.example.com"]}`, goodHdr, "")
	env.admin.mu.Unlock()
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"busy":true`) {
		t.Fatalf("busy apply status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Session expiry.
	env.nowMu.Lock()
	env.now = env.now.Add(adminSessionTTL + time.Second)
	env.nowMu.Unlock()
	if rec := env.do("GET", "/api/state", "", cookieHdr, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired session status = %d want 401", rec.Code)
	}

	// Fresh login then logout invalidates session immediately.
	cookie2, csrf2 := env.login()
	if rec := env.do("GET", "/api/state", "", map[string]string{"Cookie": adminCookieName + "=" + cookie2}, ""); rec.Code != 200 {
		t.Fatalf("fresh session rejected: %d", rec.Code)
	}
	if rec := env.do("POST", "/api/logout", "{}", map[string]string{"Content-Type": "application/json", "Cookie": adminCookieName + "=" + cookie2}, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("logout without CSRF status = %d want 403", rec.Code)
	}
	if rec := env.do("POST", "/api/logout", "{}", map[string]string{"Content-Type": "application/json", "Cookie": adminCookieName + "=" + cookie2, "X-CSRF-Token": csrf2}, ""); rec.Code != 200 {
		t.Fatalf("logout status = %d", rec.Code)
	}
	if rec := env.do("GET", "/api/state", "", map[string]string{"Cookie": adminCookieName + "=" + cookie2}, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("session still valid after logout: %d", rec.Code)
	}
}

func TestAdminRollbackFailureIsReportedAndRestoresConfig(t *testing.T) {
	env := newAdminTestEnv(t, true)
	origCfg, _ := os.ReadFile(env.deps.ConfigPath)
	// No init scripts exist in temp dir: restartExits/restartProxy will fail, so
	// Apply must restore old files and explicitly report that rollback failed.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	freePort := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	res := env.admin.Apply(ApplyRequest{
		ListenPort: freePort,
		ServerHost: "new.example.com",
		ServerPort: 443,
		ServerPath: "",
		NodeA:      "node1",
		NodeB:      "node2",
		MediaHosts: []string{"new-media.example.com"},
	})
	if res.OK {
		t.Fatalf("Apply unexpectedly succeeded without services")
	}
	if !strings.Contains(res.Error, "回滚失败") {
		t.Fatalf("rollback failure not clearly reported: error=%q steps=%v", res.Error, res.Steps)
	}
	joined := strings.Join(res.Steps, "\n")
	if !strings.Contains(joined, "回滚旧线路服务失败") || !strings.Contains(joined, "回滚旧代理服务失败") {
		t.Fatalf("steps do not explain rollback failure: %v", res.Steps)
	}
	afterCfg, err := os.ReadFile(env.deps.ConfigPath)
	if err != nil || !bytes.Equal(afterCfg, origCfg) {
		t.Fatalf("old config not restored after failed rollback: err=%v equal=%v", err, bytes.Equal(afterCfg, origCfg))
	}
	// Ensure no stray temp auth/configs with wrong content remain.
	if _, err := os.Stat(env.deps.ExitMetaPath); err == nil {
		t.Fatalf("exit meta was left behind after rollback")
	}
	if _, err := os.Stat(env.deps.XrayConfigPath); err == nil {
		t.Fatalf("xray config was left behind after rollback")
	}
}

func TestAdminBackupAndRestoreFileErrors(t *testing.T) {
	env := newAdminTestEnv(t, true)
	// backup of a directory path fails instead of silently skipping.
	bs, err := env.admin.backupFiles(env.deps.ConfigPath, env.dir)
	if err == nil || bs != nil {
		t.Fatalf("backup of directory should fail: bs=%v err=%v", bs, err)
	}
	// restoreFiles reports write failures (target is a non-empty directory).
	bad := []fileBackup{{path: env.dir, existed: true, data: []byte("x"), mode: 0600}}
	if err := env.admin.restoreFiles(bad); err == nil {
		t.Fatalf("restoreFiles into a directory should fail")
	}
	// missing files are tolerated.
	bs2, err := env.admin.backupFiles(filepath.Join(env.dir, "does-after-start.json"))
	if err != nil || len(bs2) != 1 || bs2[0].existed {
		t.Fatalf("missing file backup should be recorded as non-existing: %+v err=%v", bs2, err)
	}
	if err := env.admin.restoreFiles(bs2); err != nil {
		t.Fatalf("restoring absent file should be a no-op: %v", err)
	}
}

func TestAdminVersionMatchesUnifiedVersion(t *testing.T) {
	if Version != version.Version {
		t.Fatalf("admin version %q does not match unified version %q", Version, version.Version)
	}
}

func TestAdminLogSanitization(t *testing.T) {
	raw := "xray failed: {\"uuid\":\"123e4567-e89b-12d3-a456-426614174000\",\"password\":\"FIXTURE_HY2_PASSWORD\"} " +
		"Get \"https://media.example.com/signed/video.mkv?token=FIXTURE_SIGNED_TOKEN&sig=abcdef123\": " +
		"Authorization: Bearer FIXTURE_BEARER_TOKEN password=FIXTURE_EMBY_PASS cookie=embybond_admin=FIXTURE_COOKIE\r\nFAKE_LOG_LINE"
	got := redactAdminLog(raw)
	for _, secret := range []string{
		"123e4567-e89b-12d3-a456-426614174000", "FIXTURE_HY2_PASSWORD", "FIXTURE_SIGNED_TOKEN",
		"abcdef123", "FIXTURE_BEARER_TOKEN", "FIXTURE_EMBY_PASS", "FIXTURE_COOKIE", "/signed/", "\n",
	} {
		if strings.Contains(got, secret) {
			t.Fatalf("admin log leaked %q: %s", secret, got)
		}
	}
	if !strings.Contains(got, "https://media.example.com/[redacted]") {
		t.Fatalf("host not preserved in sanitized URL: %s", got)
	}
	got2 := stripSecrets("dial failed for uuid 123e4567-e89b-12d3-a456-426614174099 at 198.51.100.10 with FIXTURE_REALITY_KEY_ABCDEFGHIJKLMNOPQRSTUVWXYZ",
		passwallPlanFixture())
	if strings.Contains(got2, "198.51.100.10") || strings.Contains(got2, "123e4567-e89b-12d3-a456-426614174099") || strings.Contains(got2, "FIXTURE_REALITY_KEY") {
		t.Fatalf("stripSecrets leaked node details: %s", got2)
	}
	if strings.Contains(tailText("line1\r\nline2\x1b[31mFIXTURE_TOKEN", 300), "\n") {
		t.Fatalf("tailText did not flatten control chars")
	}
}

var _ = io.Discard

func passwallPlanFixture() passwall.PairPlan {
	var p passwall.PairPlan
	p.Nodes[0] = passwall.Node{Address: "198.51.100.10", UUID: "123e4567-e89b-12d3-a456-426614174000", PublicKey: "FIXTURE_REALITY_KEY_ABCDEFGHIJKLMNOPQRSTUVWXYZ", ShortID: "abcd1234"}
	return p
}
