package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"embybond/internal/config"
)

func TestOverlapMSRequirements(t *testing.T) {
	base := time.Unix(1000, 0)
	iv := func(a, b int) interval {
		return interval{Start: base.Add(time.Duration(a) * time.Millisecond), End: base.Add(time.Duration(b) * time.Millisecond)}
	}
	a := []interval{iv(0, 100), iv(20, 80)}
	// Case A: only exit A active (with nested connections) -> overlap 0.
	if got := overlapMS([][]interval{a, nil}); got != 0 {
		t.Fatalf("case A overlap = %d want 0", got)
	}
	if union := unionIntervals(a); totalIntervalMS(union) != 100 {
		t.Fatalf("case A union = %d want 100", totalIntervalMS(union))
	}
	// Case B: A union 100ms, B 100ms, overlap 50ms -> ratio 0.5.
	b := []interval{iv(50, 150)}
	gotOverlap := overlapMS([][]interval{a, b})
	ua := totalIntervalMS(unionIntervals(a))
	ub := totalIntervalMS(unionIntervals(b))
	if ua != 100 || ub != 100 || gotOverlap != 50 {
		t.Fatalf("case B activeA=%d activeB=%d overlap=%d want 100/100/50", ua, ub, gotOverlap)
	}
	if ratio := float64(gotOverlap) / float64(minInt64(ua, ub)); ratio != 0.5 {
		t.Fatalf("case B ratio = %v want 0.5", ratio)
	}
	if got := overlapMS([][]interval{nil, nil}); got != 0 {
		t.Fatalf("zero denominator overlap = %d want 0", got)
	}
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func TestSanitizeErrRedactsSecrets(t *testing.T) {
	raw := `Get "https://media.example.com/secret/path?token=FIXTURE_SECRET_1&sig=abcdef": password=FIXTURE_PASS_2 token=FIXTURE_TOKEN_3 uuid=123e4567-e89b-12d3-a456-426614174000 Authorization=BearerFIXTURE_4`
	got := sanitizeErr(errors.New(raw))
	for _, secret := range []string{"FIXTURE_SECRET_1", "FIXTURE_PASS_2", "FIXTURE_TOKEN_3", "123e4567-e89b-12d3-a456-426614174000", "BearerFIXTURE_4", "/secret/path"} {
		if strings.Contains(got, secret) {
			t.Fatalf("sanitizeErr leaked %q in %q", secret, got)
		}
	}
	if !strings.Contains(got, "https://media.example.com/[redacted]") {
		t.Fatalf("expected redacted URL, got %q", got)
	}
	if len(got) > 200 {
		t.Fatalf("sanitized error too long: %d", len(got))
	}
}

func TestExternalHeadersIfRange(t *testing.T) {
	in := http.Header{}
	in.Set("Range", "bytes=0-10")
	in.Set("If-Range", `"v1"`)
	in.Set("Cookie", "x-emby-token=leak")
	in.Set("X-Emby-Token", "leak")
	h := externalHeaders(in, "bytes=0-10")
	if h.Get("If-Range") != `"v1"` || h.Get("Range") != "bytes=0-10" {
		t.Fatalf("If-Range/Range not preserved: %v", h)
	}
	if h.Get("Cookie") != "" || h.Get("X-Emby-Token") != "" {
		t.Fatalf("credential headers leaked: %v", h)
	}
}

func TestIfRangeAndHeadFallback(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Aggregate = false })
	c := httpClient(20 * time.Second)
	_, mediaPath := env.loginAndGetMapping(t, c)
	resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{
		"Range": "bytes=0-1023", "If-Range": `"v1"`,
	})
	if err != nil || resp.StatusCode != 206 || len(body) != 1024 || !equalBytes(body, env.data[:1024]) {
		t.Fatalf("If-Range passthrough failed: %v status=%d len=%d", err, resp.StatusCode, len(body))
	}
	if resp.Header.Get("ETag") != `"v1"` {
		t.Fatalf("ETag missing: %q", resp.Header.Get("ETag"))
	}
	recs := env.stateA.snapshotRecords()
	foundIfRange := false
	for _, r := range recs {
		if r.IfRange == `"v1"` && r.Range == "bytes=0-1023" {
			foundIfRange = true
		}
	}
	if !foundIfRange {
		t.Fatalf("If-Range was not forwarded upstream: %+v", recs)
	}
	ss := env.server.Status().RecentSessions
	if len(ss) == 0 || ss[len(ss)-1].Mode != "passthrough" || ss[len(ss)-1].Status != "ok" {
		t.Fatalf("If-Range session not passthrough/ok: %+v", ss)
	}

	// HEAD must remain HEAD upstream and carry no body to the client.
	resp, body, err = doRequest(t, c, "HEAD", env.httpSrv.URL+mediaPath, map[string]string{"Range": "bytes=0-1023"})
	if err != nil || resp.StatusCode != 206 || len(body) != 0 {
		t.Fatalf("HEAD fallback failed: %v status=%d len=%d", err, resp.StatusCode, len(body))
	}
	recsHead := env.stateA.snapshotRecords()
	sawHead := false
	for _, r := range recsHead {
		if r.Method == http.MethodHead {
			sawHead = true
		}
	}
	if !sawHead {
		t.Fatalf("upstream never received HEAD request")
	}
}

func TestHTTPErrorStatusesAndStats(t *testing.T) {
	cases := []struct {
		mode       string
		wantStatus int
		wantBody   int
	}{
		{"403", http.StatusForbidden, 506},
		{"429", http.StatusTooManyRequests, -1},
		{"500", http.StatusInternalServerError, -1},
	}
	for _, tc := range cases {
		t.Run("status_"+tc.mode, func(t *testing.T) {
			env := newTestEnv(t, nil)
			c := httpClient(20 * time.Second)
			_, mediaPath := env.loginAndGetMapping(t, c)
			env.stateA.setMode(tc.mode)
			env.stateB.setMode(tc.mode)
			resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": "bytes=0-1023"})
			if err != nil {
				t.Fatalf("request err: %v", err)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d want %d body=%q", resp.StatusCode, tc.wantStatus, body)
			}
			if tc.wantBody >= 0 && len(body) != tc.wantBody {
				t.Fatalf("body len = %d want %d", len(body), tc.wantBody)
			}
			if tc.mode == "429" && resp.Header.Get("Retry-After") != "7" {
				t.Fatalf("Retry-After lost: %q", resp.Header.Get("Retry-After"))
			}
			sessions := env.server.Status().RecentSessions
			if len(sessions) == 0 {
				t.Fatalf("no session recorded")
			}
			last := sessions[len(sessions)-1]
			if last.Status != "upstream_error" {
				t.Fatalf("session status = %q want upstream_error", last.Status)
			}
			if last.DeliveredBytes != 0 {
				t.Fatalf("error response counted as delivered media: %d", last.DeliveredBytes)
			}
			if last.ErrorBytes <= 0 || last.ErrorBytes != int64(len(body)) {
				t.Fatalf("error bytes stats = %d body=%d", last.ErrorBytes, len(body))
			}
			if last.ActualAggregate || last.DualExitDelivered {
				t.Fatalf("error response marked as successful aggregation: %+v", last)
			}
			// 403/429 must not trigger exit-switch retry amplification.
			if tc.mode == "403" || tc.mode == "429" {
				recA := 0
				for _, r := range env.stateA.snapshotRecords() {
					if r.Range != "" {
						recA++
					}
				}
				// 1 metadata probe + 1 passthrough response only; probe samples do not run because probe failed.
				if recA > 2 {
					t.Fatalf("status %s amplified upstream requests: %d", tc.mode, recA)
				}
			}
		})
	}
}

func TestSameLengthDifferentContentFallsBackSafely(t *testing.T) {
	env := newTestEnv(t, nil)
	env.stateB.mu.Lock()
	env.stateB.data = append([]byte(nil), env.data...)
	env.stateB.data[len(env.stateB.data)/2] ^= 0xFF
	env.stateB.mu.Unlock()
	c := httpClient(20 * time.Second)
	_, mediaPath := env.loginAndGetMapping(t, c)
	const n = 1024 * 1024
	resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n-1)})
	if err != nil || resp.StatusCode != 206 || len(body) != n {
		t.Fatalf("request failed: %v status=%d len=%d", err, resp.StatusCode, len(body))
	}
	if !equalBytes(body, env.data[:n]) {
		t.Fatalf("content corrupted: same-length different-content exits were spliced")
	}
	sessions := env.server.Status().RecentSessions
	last := sessions[len(sessions)-1]
	if last.Mode != "passthrough" || last.Status != "ok" {
		t.Fatalf("expected safe single-exit passthrough, got mode=%s status=%s", last.Mode, last.Status)
	}
	if last.Exits["B"] != nil && last.Exits["B"].DeliveredBytes > 0 {
		t.Fatalf("mismatching exit B delivered bytes: %+v", last.Exits["B"])
	}
}

func TestETaglessOriginStrictAndSampledModes(t *testing.T) {
	setNoETag := func(env *testEnv, mutateB bool) {
		env.stateA.mu.Lock()
		env.stateA.etag = ""
		env.stateA.mu.Unlock()
		env.stateB.mu.Lock()
		env.stateB.etag = ""
		env.stateB.mu.Unlock()
		if mutateB {
			env.stateB.mu.Lock()
			env.stateB.data = append([]byte(nil), env.data...)
			env.stateB.data[len(env.stateB.data)/2] ^= 0xFF
			env.stateB.mu.Unlock()
		}
	}
	const n = 1024 * 1024
	t.Run("strict_falls_back_without_etag", func(t *testing.T) {
		env := newTestEnv(t, nil) // default entity_validation=strict
		setNoETag(env, false)
		c := httpClient(20 * time.Second)
		_, mediaPath := env.loginAndGetMapping(t, c)
		resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n-1)})
		if err != nil || resp.StatusCode != 206 || !equalBytes(body, env.data[:n]) {
			t.Fatalf("strict fallback failed: err=%v status=%d len=%d", err, resp.StatusCode, len(body))
		}
		last := env.server.Status().RecentSessions
		ss := last[len(last)-1]
		if ss.Mode != "passthrough" || ss.ActualAggregate || ss.DualExitDelivered {
			t.Fatalf("strict mode without ETag must not claim aggregation: %+v", ss)
		}
	})
	t.Run("sampled_aggregates_without_etag", func(t *testing.T) {
		env := newTestEnv(t, func(c *config.Config) { c.EntityValidation = "sampled" })
		setNoETag(env, false)
		c := httpClient(20 * time.Second)
		_, mediaPath := env.loginAndGetMapping(t, c)
		resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n-1)})
		if err != nil || resp.StatusCode != 206 || !equalBytes(body, env.data[:n]) {
			t.Fatalf("sampled aggregation failed: err=%v status=%d len=%d", err, resp.StatusCode, len(body))
		}
		last := env.server.Status().RecentSessions
		ss := last[len(last)-1]
		if ss.Mode != "aggregate" || ss.Status != "ok" || !ss.ActualAggregate || !ss.DualExitDelivered {
			t.Fatalf("sampled mode did not aggregate: %+v", ss)
		}
	})
	t.Run("sampled_rejects_same_length_different_content", func(t *testing.T) {
		env := newTestEnv(t, func(c *config.Config) { c.EntityValidation = "sampled" })
		setNoETag(env, true)
		c := httpClient(20 * time.Second)
		_, mediaPath := env.loginAndGetMapping(t, c)
		resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n-1)})
		if err != nil || resp.StatusCode != 206 || !equalBytes(body, env.data[:n]) {
			t.Fatalf("sampled mismatch fallback failed: err=%v status=%d len=%d", err, resp.StatusCode, len(body))
		}
		last := env.server.Status().RecentSessions
		ss := last[len(last)-1]
		if ss.Mode != "passthrough" || ss.ActualAggregate {
			t.Fatalf("mismatching exit was not excluded: %+v", ss)
		}
		if e := ss.Exits["B"]; e != nil && e.DeliveredBytes > 0 {
			t.Fatalf("mismatching exit B delivered bytes: %+v", e)
		}
	})
}

func TestWebSocketUpgradeAndAdminCredentialIsolation(t *testing.T) {
	env := newTestEnv(t, nil)
	// 1) raw WebSocket handshake and bidirectional echo through the API proxy
	addr := env.httpSrv.Listener.Addr().String()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	key := "dGhlIHNhbXBsZSBub25jZQ=="
	reqText := "GET /ws HTTP/1.1\r\nHost: " + addr + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\nSec-WebSocket-Version: 13\r\n" +
		"Cookie: embybond_admin=FIXTURE_ADMIN_COOKIE; emby_keep=keepme\r\nX-CSRF-Token: FIXTURE_CSRF\r\n\r\n"
	if _, err := conn.Write([]byte(reqText)); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read handshake response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("websocket status = %d want 101", resp.StatusCode)
	}
	payload := []byte("ping-websocket-frame")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write ws payload: %v", err)
	}
	echo := make([]byte, len(payload))
	if _, err := io.ReadFull(br, echo); err != nil {
		t.Fatalf("read ws echo: %v", err)
	}
	if string(echo) != string(payload) {
		t.Fatalf("echo = %q want %q", echo, payload)
	}
	conn.Close()

	// 2) management cookie/CSRF header must be stripped, unrelated cookie kept
	req, _ := http.NewRequest("GET", env.httpSrv.URL+"/echo-origin", nil)
	req.Header.Set("Cookie", "embybond_admin=FIXTURE_ADMIN_COOKIE; emby_keep=keepme")
	req.Header.Set("X-CSRF-Token", "FIXTURE_CSRF")
	c := httpClient(10 * time.Second)
	resp2, _, err := doRequest(t, c, "GET", req.URL.String(), map[string]string{
		"Cookie": "embybond_admin=FIXTURE_ADMIN_COOKIE; emby_keep=keepme", "X-CSRF-Token": "FIXTURE_CSRF",
	})
	if err != nil || resp2.StatusCode != 200 {
		t.Fatalf("echo-origin failed: %v status=%d", err, resp2.StatusCode)
	}
	env.originSt.mu.Lock()
	gotCookie := env.originSt.lastCookie
	gotCSRF := env.originSt.lastCSRF
	env.originSt.mu.Unlock()
	if strings.Contains(gotCookie, "embybond_admin") || strings.Contains(gotCookie, "FIXTURE_ADMIN_COOKIE") {
		t.Fatalf("admin cookie leaked upstream: %q", gotCookie)
	}
	if !strings.Contains(gotCookie, "emby_keep=keepme") {
		t.Fatalf("unrelated cookie was stripped: %q", gotCookie)
	}
	if gotCSRF != "" {
		t.Fatalf("CSRF header leaked upstream: %q", gotCSRF)
	}
}

type stubRoundTripper struct {
	resp *http.Response
	err  error
	hits int
}

func (s *stubRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	s.hits++
	if s.err != nil {
		return nil, s.err
	}
	return s.resp, nil
}

func TestAPIFailoverTransportSafety(t *testing.T) {
	ev := newEventRing(10, false)
	pErr := &stubRoundTripper{err: errors.New("primary dial failed")}
	secResp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok"))}
	sec := &stubRoundTripper{resp: secResp}
	tr := &apiFailoverTransport{primary: pErr, secondary: sec, events: ev}
	req, _ := http.NewRequest("GET", "https://example.invalid/items", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil || resp.StatusCode != 200 || sec.hits != 1 {
		t.Fatalf("GET failover failed: err=%v resp=%v secHits=%d", err, resp, sec.hits)
	}
	// POST must never be retried automatically.
	sec.hits = 0
	post, _ := http.NewRequest("POST", "https://example.invalid/login", strings.NewReader("x"))
	if _, err := tr.RoundTrip(post); err == nil {
		t.Fatalf("POST error was swallowed")
	}
	if sec.hits != 0 {
		t.Fatalf("POST was retried on secondary exit")
	}
	// Upgrade request must not be retried either.
	sec.hits = 0
	wsReq, _ := http.NewRequest("GET", "https://example.invalid/ws", nil)
	wsReq.Header.Set("Upgrade", "websocket")
	if _, err := tr.RoundTrip(wsReq); err == nil {
		t.Fatalf("upgrade error was swallowed")
	}
	if sec.hits != 0 {
		t.Fatalf("upgrade request was retried")
	}
}

func TestStatusConcurrentMappingChurn(t *testing.T) {
	env := newTestEnv(t, nil)
	u, _ := url.Parse(env.mediaURL)
	var wg sync.WaitGroup
	const workers = 8
	const iters = 120
	wg.Add(workers)
	errCh := make(chan error, workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				m := env.server.getMapping(env.server.createMapping(u, "127.0.0.1"))
				if m != nil {
					_ = m.currentURL()
					m.expiresAt = time.Now().Add(-time.Second)
				}
				if id%2 == 0 {
					env.server.deleteMapping(m.id)
				}
				sess := newSessionRun(newSessionID(), "aggregate", "bytes=0-1", time.Now(), []string{"A", "B"}, 256*1024, true)
				env.server.registerSession(sess)
				sess.recordAttempt("A", time.Now().Add(-2*time.Millisecond), time.Now(), 10, true)
				sess.recordDiscarded("B", time.Now().Add(-time.Millisecond), time.Now(), 4)
				env.server.finishSession(sess)
				if st := env.server.Status(); st.Mappings < 0 {
					errCh <- errors.New("negative mapping count")
					return
				}
				if _, err := json.Marshal(env.server.Status()); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestBufferOwnershipDoubleRelease(t *testing.T) {
	env := newTestEnv(t, nil)
	mb, err := env.server.acquireBuffer(context.Background(), 1024, nil)
	if err != nil {
		t.Fatal(err)
	}
	mb.release()
	mb.release()
	mb.release()
	bs := env.server.bufferStats()
	if bs.UsedBytes != 0 {
		t.Fatalf("buffer used = %d after double release, want 0", bs.UsedBytes)
	}
	if bs.PeakBytes < 1024 {
		t.Fatalf("peak not tracked: %+v", bs)
	}
}

// ---------- large synthetic media tests ----------

type bigMediaState struct {
	total int64
	etag  string
}

func bigByteAt(off int64) byte {
	return byte((off*31 + 7) % 251)
}

func (b *bigMediaState) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rh := r.Header.Get("Range")
	if rh == "" {
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("ETag", b.etag)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", b.total))
		w.WriteHeader(http.StatusOK)
		return
	}
	spec := ParseRangeHeader(rh)
	if !spec.IsRange || !spec.SyntaxOK || spec.Multi || spec.HasSuffix {
		w.WriteHeader(http.StatusNotImplemented)
		return
	}
	start, end, ok := spec.Resolve(b.total)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", b.total))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	n := end - start + 1
	w.Header().Set("Content-Type", "video/x-matroska")
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", b.etag)
	w.Header().Set("Content-Range", FormatContentRange(start, end, b.total))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", n))
	w.WriteHeader(http.StatusPartialContent)
	if r.Method == http.MethodHead {
		return
	}
	buf := make([]byte, 32*1024)
	for off := start; off <= end; {
		chunk := int64(len(buf))
		if off+chunk-1 > end {
			chunk = end - off + 1
		}
		for i := int64(0); i < chunk; i++ {
			buf[i] = bigByteAt(off + i)
		}
		if _, err := w.Write(buf[:chunk]); err != nil {
			return
		}
		off += chunk
	}
}

func newBigMediaEnv(t *testing.T, total int64, tweak func(c *config.Config)) *testEnv {
	t.Helper()
	big := &bigMediaState{total: total, etag: `"big-v1"`}
	tsBig := httptest.NewUnstartedServer(big)
	tsBig.StartTLS()
	_ = tls.Certificate{}
	originSt := &originState{mediaURL: tsBig.URL + "/media/big.mkv"}
	originTS := httptest.NewTLSServer(originSt)
	socksA := startFakeSocks(t)
	socksB := startFakeSocks(t)
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:0"
	cfg.Origin = originTS.URL
	cfg.APIExit = socksA.Addr()
	cfg.Exits = []config.ExitConfig{{Name: "A", Socks: socksA.Addr()}, {Name: "B", Socks: socksB.Addr()}}
	cfg.MediaHosts = []string{"127.0.0.1"}
	cfg.TLSInsecureSkipVerify = true
	cfg.ChunkSizeKB = 512
	cfg.WindowMB = 4
	cfg.GlobalBufferMB = 4
	cfg.MaxActiveSessions = 2
	cfg.ExitConcurrency = 1
	cfg.ChunkTimeoutSec = 10
	cfg.ProbeTimeoutSec = 8
	cfg.MappingTTLSec = 3600
	if tweak != nil {
		tweak(cfg)
	}
	if err := cfg.Finalize(); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	httpSrv := httptest.NewServer(srv.Handler())
	env := &testEnv{cfg: cfg, server: srv, httpSrv: httpSrv, origin: originTS, originSt: originSt, mediaA: tsBig, socksA: socksA, socksB: socksB}
	env.cleanup = func() {
		httpSrv.Close()
		originTS.Close()
		tsBig.Close()
		srv.Close()
	}
	t.Cleanup(env.cleanup)
	return env
}

func waitBudgetZero(t *testing.T, s *Server, timeout time.Duration) BufferStats {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		bs := s.bufferStats()
		if bs.UsedBytes == 0 {
			return bs
		}
		if time.Now().After(deadline) {
			t.Fatalf("buffer budget not released: %+v", bs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func verifyBigRange(t *testing.T, body []byte, start int64) {
	t.Helper()
	for i := range body {
		if body[i] != bigByteAt(start+int64(i)) {
			t.Fatalf("content mismatch at offset %d: got %d want %d", start+int64(i), body[i], bigByteAt(start+int64(i)))
		}
	}
}

func TestSlidingWindowLargeFilesMemory(t *testing.T) {
	runtime.GC()
	var ms0 runtime.MemStats
	runtime.ReadMemStats(&ms0)
	for _, total := range []int64{10 << 30, 50 << 30, 100 << 30} {
		t.Run(fmt.Sprintf("%dGiB", total>>30), func(t *testing.T) {
			env := newBigMediaEnv(t, total, nil)
			c := httpClient(40 * time.Second)
			_, mediaPath := env.loginAndGetMapping(t, c)
			const n = 8 << 20 // 16 chunks at 512 KiB, larger than the 8-slot window
			start := time.Now()
			resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n-1)})
			if err != nil || resp.StatusCode != 206 || len(body) != n {
				t.Fatalf("large file request failed: err=%v status=%d len=%d", err, resp.StatusCode, len(body))
			}
			verifyBigRange(t, body, 0)
			bs := waitBudgetZero(t, env.server, 5*time.Second)
			if bs.PeakBytes > bs.LimitBytes {
				t.Fatalf("buffer peak %d exceeded limit %d", bs.PeakBytes, bs.LimitBytes)
			}
			if bs.PeakBytes > int64(env.cfg.WindowBytes())+int64(env.cfg.ChunkSize())*2 {
				t.Fatalf("buffer peak unexpectedly large: %+v window=%d", bs, env.cfg.WindowBytes())
			}
			sessions := env.server.Status().RecentSessions
			last := sessions[len(sessions)-1]
			if last.Mode != "aggregate" || last.Status != "ok" || !last.DualExitDelivered || !last.ParallelDelivered {
				t.Fatalf("expected verified dual-exit aggregate: %+v", last)
			}
			if len(last.ChunkLog) > maxChunkLogEntries {
				t.Fatalf("chunk log exceeds ring limit: %d", len(last.ChunkLog))
			}
			t.Logf("total=%dGiB bytes=%d elapsed=%v buffer_peak=%d limit=%d rss=%dKB",
				total>>30, n, time.Since(start), bs.PeakBytes, bs.LimitBytes, readRSSKB())
		})
	}
	runtime.GC()
	var ms1 runtime.MemStats
	runtime.ReadMemStats(&ms1)
	if ms1.HeapAlloc > ms0.HeapAlloc+64<<20 {
		t.Logf("heap after large-file simulations: before=%d after=%d", ms0.HeapAlloc, ms1.HeapAlloc)
	}
}

func TestLargeFileCancelSeekAndConcurrency(t *testing.T) {
	env := newBigMediaEnv(t, 100<<30, nil)
	c := httpClient(40 * time.Second)
	_, mediaPath := env.loginAndGetMapping(t, c)

	// Read 8 MiB then cancel on a 100 GiB resource.
	req, _ := http.NewRequest("GET", env.httpSrv.URL+mediaPath, nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", (16<<20)-1))
	resp, err := c.Do(req)
	if err != nil || resp.StatusCode != 206 {
		t.Fatalf("cancel request failed: %v %v", err, resp)
	}
	got, rerr := io.ReadFull(resp.Body, make([]byte, 8<<20))
	if rerr != nil || got != 8<<20 {
		t.Fatalf("read before cancel: n=%d err=%v", got, rerr)
	}
	resp.Body.Close()
	bs := waitBudgetZero(t, env.server, 8*time.Second)
	if bs.PeakBytes > bs.LimitBytes {
		t.Fatalf("peak > limit: %+v", bs)
	}

	// Two concurrent aggregation sessions.
	const per = 4 << 20
	var wg sync.WaitGroup
	errCh := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			off := int64(i) * per
			cl := httpClient(40 * time.Second)
			r, body, err := doRequest(t, cl, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", off, off+per-1)})
			if err != nil || r.StatusCode != 206 || len(body) != per {
				errCh <- fmt.Errorf("concurrent %d: err=%v status=%d len=%d", i, err, r.StatusCode, len(body))
				return
			}
			for j := range body {
				if body[j] != bigByteAt(off+int64(j)) {
					errCh <- fmt.Errorf("concurrent %d byte mismatch at %d", i, j)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	waitBudgetZero(t, env.server, 8*time.Second)

	// 100 sequential seeks/cancels. Probe metadata is cached after the first request.
	for i := 0; i < 100; i++ {
		start := int64((i%50)+1) * (64 << 20)
		req, _ := http.NewRequest("GET", env.httpSrv.URL+mediaPath, nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+(1<<20)-1))
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("seek %d request: %v", i, err)
		}
		if resp.StatusCode != 206 {
			resp.Body.Close()
			t.Fatalf("seek %d status %d", i, resp.StatusCode)
		}
		buf := make([]byte, 64*1024)
		if _, err := io.ReadFull(resp.Body, buf); err != nil {
			resp.Body.Close()
			t.Fatalf("seek %d read: %v", i, err)
		}
		if buf[0] != bigByteAt(start) {
			resp.Body.Close()
			t.Fatalf("seek %d byte mismatch", i)
		}
		resp.Body.Close()
	}
	bs = waitBudgetZero(t, env.server, 10*time.Second)
	if bs.UsedBytes != 0 || bs.PeakBytes > bs.LimitBytes {
		t.Fatalf("budget leak after seeks: %+v", bs)
	}
	t.Logf("100 seeks completed; peak buffer=%d limit=%d", bs.PeakBytes, bs.LimitBytes)
}

func TestSmallGlobalBudgetNoDeadlockAndChunkLogRing(t *testing.T) {
	env := newBigMediaEnv(t, 10<<30, func(c *config.Config) {
		c.ChunkSizeKB = 64
		c.GlobalBufferMB = 2 // only 32 chunks of budget
		c.WindowMB = 4       // 64 slots > budget; acquire must backpressure without deadlock
		c.MaxActiveSessions = 1
	})
	c := httpClient(40 * time.Second)
	_, mediaPath := env.loginAndGetMapping(t, c)
	const n = 10 << 20 // 160 chunks of 64 KiB -> exceeds 128-entry ring
	resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n-1)})
	if err != nil || resp.StatusCode != 206 || len(body) != n {
		t.Fatalf("request failed: err=%v status=%d len=%d", err, resp.StatusCode, len(body))
	}
	verifyBigRange(t, body, 0)
	waitBudgetZero(t, env.server, 8*time.Second)
	sessions := env.server.Status().RecentSessions
	last := sessions[len(sessions)-1]
	if last.ChunksOK != 160 {
		t.Fatalf("chunks_ok = %d want 160", last.ChunksOK)
	}
	if len(last.ChunkLog) != maxChunkLogEntries {
		t.Fatalf("chunk log len = %d want %d (ring)", len(last.ChunkLog), maxChunkLogEntries)
	}
	if last.ChunksTotal != 160 {
		t.Fatalf("chunks_total = %d want 160", last.ChunksTotal)
	}
}
func TestBudgetSmallerThanWindowDoesNotDeadlock(t *testing.T) {
	// Window allows 8 slots and ExitConcurrency*2 asks for 8 workers, but the
	// global budget only holds two 1 MiB chunks. Slots/workers must be capped to
	// the budget so the head-of-line chunk can always get a buffer.
	env := newBigMediaEnv(t, 10<<30, func(c *config.Config) {
		c.ChunkSizeKB = 1024
		c.WindowMB = 8
		c.GlobalBufferMB = 2
		c.ExitConcurrency = 4
		c.MaxActiveSessions = 1
		c.HedgeDelayMS = 0
	})
	c := httpClient(12 * time.Second)
	_, mediaPath := env.loginAndGetMapping(t, c)
	const n = 6 << 20
	for i := 0; i < 3; i++ {
		resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n-1)})
		if err != nil || resp.StatusCode != http.StatusPartialContent || len(body) != n {
			t.Fatalf("iteration %d: err=%v resp=%v len=%d", i, err, resp, len(body))
		}
		verifyBigRange(t, body, 0)
	}
	bs := waitBudgetZero(t, env.server, 8*time.Second)
	if bs.UsedBytes != 0 || bs.PeakBytes > bs.LimitBytes {
		t.Fatalf("budget leak or overrun: %+v", bs)
	}
}

func TestHTTPRangeEdgeCasesAndPassthroughSafety(t *testing.T) {
	env := newTestEnv(t, nil)
	c := httpClient(20 * time.Second)
	_, mediaPath := env.loginAndGetMapping(t, c)

	// 404 is forwarded as an upstream error, not masked as success.
	env.stateA.setMode("404")
	env.stateB.setMode("404")
	resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": "bytes=0-1023"})
	if err != nil || resp.StatusCode != 404 || len(body) == 0 {
		t.Fatalf("404 handling: err=%v status=%d len=%d", err, resp.StatusCode, len(body))
	}
	ss := env.server.Status().RecentSessions
	if last := ss[len(ss)-1]; last.Status != "upstream_error" || last.DeliveredBytes != 0 {
		t.Fatalf("404 session misrecorded: %+v", last)
	}

	env.stateA.setMode("ok")
	env.stateB.setMode("ok")
	// Out-of-bounds range -> 416 with Content-Range, never stitched as media.
	resp, body, err = doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": fmt.Sprintf("bytes=%d-", len(env.data)+100)})
	if err != nil || resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("416 handling: err=%v status=%d body=%q", err, resp.StatusCode, body)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Range"), "bytes */") {
		t.Fatalf("416 Content-Range missing: %q", resp.Header.Get("Content-Range"))
	}

	// Multi-range is not aggregated; it is passed through unchanged.
	resp, _, err = doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": "bytes=0-1,4-5"})
	if err != nil || resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("multi-range passthrough: err=%v status=%d", err, resp.StatusCode)
	}
	ss = env.server.Status().RecentSessions
	if last := ss[len(ss)-1]; last.Mode != "passthrough" {
		t.Fatalf("multi-range was aggregated? mode=%s", last.Mode)
	}
	sawMulti := false
	for _, r := range env.stateA.snapshotRecords() {
		if r.Range == "bytes=0-1,4-5" {
			sawMulti = true
		}
	}
	if !sawMulti {
		t.Fatalf("multi-range header not forwarded unchanged")
	}

	// Origin ignores Range and sends 200 full entity: proxy must return the
	// full response once, never splice it as one chunk.
	env.stateA.setMode("ignore-range")
	env.stateB.setMode("ignore-range")
	resp, body, err = doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": "bytes=0-1048575"})
	if err != nil || resp.StatusCode != http.StatusOK || len(body) != len(env.data) || !equalBytes(body, env.data) {
		t.Fatalf("ignore-range handling: err=%v status=%d len=%d want=%d", err, resp.StatusCode, len(body), len(env.data))
	}
	ss = env.server.Status().RecentSessions
	if last := ss[len(ss)-1]; last.Mode != "passthrough" || last.Status != "ok" {
		t.Fatalf("ignore-range session: mode=%s status=%s", last.Mode, last.Status)
	}
}
