package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"embybond/internal/config"
)

func httpClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func doRequest(t *testing.T, c *http.Client, method, url string, hdr map[string]string) (*http.Response, []byte, error) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	b, rerr := io.ReadAll(resp.Body)
	return resp, b, rerr
}

func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	ha, hb := sha256.Sum256(a), sha256.Sum256(b)
	return ha == hb
}

func TestAPIProxyAndDualExitAggregation(t *testing.T) {
	env := newTestEnv(t, nil)
	c := httpClient(30 * time.Second)

	// 1) public info
	resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+"/System/Info/Public", nil)
	if err != nil || resp.StatusCode != 200 || !strings.Contains(string(body), "TestEmby") {
		t.Fatalf("system info: %v %d %s", err, resp.StatusCode, body)
	}

	// 2) Origin/Referer rewritten to upstream origin; Host set to origin host
	resp, body, err = doRequest(t, c, "GET", env.httpSrv.URL+"/echo-origin", map[string]string{
		"Origin": env.httpSrv.URL, "Referer": env.httpSrv.URL + "/web/index.html",
	})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("echo-origin: %v %d", err, resp.StatusCode)
	}
	var echo map[string]string
	_ = json.Unmarshal(body, &echo)
	if echo["origin"] != env.origin.URL || echo["ref"] != env.origin.URL+"/web/index.html" {
		t.Errorf("origin/referer rewrite wrong: %+v (origin=%s)", echo, env.origin.URL)
	}
	if echo["host"] != strings.TrimPrefix(env.origin.URL, "https://") {
		t.Errorf("upstream Host = %q want origin host", echo["host"])
	}

	// 3) same-origin redirect rewritten to local authority
	resp, _, _ = doRequest(t, c, "GET", env.httpSrv.URL+"/web/index.html", nil)
	if resp.StatusCode != 302 || resp.Header.Get("Location") != env.httpSrv.URL+"/web/index.html?login=true" {
		t.Errorf("same-origin redirect: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	// 4) non-allowlisted external redirect passed through untouched
	resp, _, _ = doRequest(t, c, "GET", env.httpSrv.URL+"/Videos/evil/stream", nil)
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "https://evil.example/secret" {
		t.Errorf("evil redirect must pass through unchanged: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 5) login via proxy, media 302 rewritten to opaque mapping, then aggregated GET
	_, mediaPath := env.loginAndGetMapping(t, c)
	if env.originSt.streamCalls != 1 {
		t.Errorf("stream calls on origin = %d", env.originSt.streamCalls)
	}
	// clear probe/API-side media records before the measured request
	env.stateA.mu.Lock()
	env.stateA.records = nil
	env.stateA.mu.Unlock()
	env.stateB.mu.Lock()
	env.stateB.records = nil
	env.stateB.mu.Unlock()

	const n = 1024 * 1024
	hdr := map[string]string{
		"Range":           "bytes=0-" + fmt.Sprint(n-1),
		"User-Agent":      "TestPlayer/1.0",
		"X-Emby-Token":    "tok-abc", // must NOT be forwarded to media host
		"Cookie":          "session=leakme",
		"Accept-Encoding": "gzip", // must be forced to identity upstream
	}
	resp, body, err = doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, hdr)
	if err != nil {
		t.Fatalf("media get: %v", err)
	}
	if resp.StatusCode != 206 {
		t.Fatalf("media status = %d want 206", resp.StatusCode)
	}
	if len(body) != n || !equalBytes(body, env.data[:n]) {
		t.Fatalf("media body mismatch len=%d want=%d", len(body), n)
	}
	if cr := resp.Header.Get("Content-Range"); cr != fmt.Sprintf("bytes 0-%d/%d", n-1, len(env.data)) {
		t.Errorf("Content-Range = %q", cr)
	}
	if cl := resp.Header.Get("Content-Length"); cl != fmt.Sprint(n) {
		t.Errorf("Content-Length = %q", cl)
	}
	if resp.Header.Get("Set-Cookie") != "" {
		t.Errorf("media response must not carry Set-Cookie")
	}
	if resp.Header.Get("ETag") != `"v1"` {
		t.Errorf("ETag = %q", resp.Header.Get("ETag"))
	}

	// inspect what each exit's media server actually received
	checkMedia := func(name string, ms *mediaState) []string {
		recs := ms.snapshotRecords()
		var chunks []string
		for _, r := range recs {
			if len(r.Leak) > 0 {
				t.Errorf("%s media request leaked credentials: %v", name, r.Leak)
			}
			if r.Range == "bytes=0-0" {
				continue // metadata probe
			}
			if sp := ParseRangeHeader(r.Range); sp.IsRange && !sp.Multi && !sp.HasSuffix && sp.End-sp.Start+1 == 64*1024 {
				continue // content sample verification probe (64 KiB windows)
			}
			if r.Range == "" {
				t.Errorf("%s media request had no Range header", name)
				continue
			}
			chunks = append(chunks, r.Range)
		}
		return chunks
	}
	chunksA := checkMedia("A", env.stateA)
	chunksB := checkMedia("B", env.stateB)
	if len(chunksA) == 0 || len(chunksB) == 0 {
		t.Fatalf("both exits must serve chunks: A=%v B=%v", chunksA, chunksB)
	}
	all := append(append([]string{}, chunksA...), chunksB...)
	const cs = 256 * 1024
	wantChunks := map[string]bool{}
	for off := 0; off < n; off += cs {
		wantChunks[fmt.Sprintf("bytes=%d-%d", off, off+cs-1)] = true
	}
	if len(all) != len(wantChunks) {
		t.Errorf("total chunk requests = %d want %d: A=%v B=%v", len(all), len(wantChunks), chunksA, chunksB)
	}
	for _, rng := range all {
		if !wantChunks[rng] {
			t.Errorf("unexpected chunk range %q", rng)
		}
		delete(wantChunks, rng) // duplicates leave the key in wantChunks? delete twice hides duplicates, so check len first
	}

	// status snapshot evidence
	st := env.server.Status()
	if len(st.RecentSessions) == 0 {
		t.Fatalf("no recent sessions recorded")
	}
	last := st.RecentSessions[len(st.RecentSessions)-1]
	if last.Mode != "aggregate" || last.Status != "ok" {
		t.Errorf("last session mode/status = %s/%s want aggregate/ok", last.Mode, last.Status)
	}
	if last.DeliveredBytes != n || last.ChunksTotal != 4 || last.ChunksOK != 4 {
		t.Errorf("session counters wrong: %+v", last)
	}
	if last.OverlapMS <= 0 {
		t.Errorf("expected concurrent overlap > 0, got %d", last.OverlapMS)
	}
	if len(last.ChunkLog) != 4 {
		t.Errorf("chunk log len = %d want 4", len(last.ChunkLog))
	}
	var deliveredA, deliveredB int64
	seenExit := map[string]bool{}
	for _, e := range last.ChunkLog {
		if e.Exit == "A" {
			deliveredA += e.End - e.Start + 1
			seenExit["A"] = true
		} else if e.Exit == "B" {
			deliveredB += e.End - e.Start + 1
			seenExit["B"] = true
		}
	}
	if !seenExit["A"] || !seenExit["B"] || deliveredA+deliveredB != n {
		t.Errorf("chunk log exits wrong: A=%d B=%d seen=%v", deliveredA, deliveredB, seenExit)
	}
	if last.Exits["A"] == nil || last.Exits["B"] == nil {
		t.Errorf("missing exit traces: %+v", last.Exits)
	} else {
		if last.Exits["A"].DeliveredBytes != deliveredA || last.Exits["B"].DeliveredBytes != deliveredB {
			t.Errorf("exit delivered bytes mismatch: %+v", last.Exits)
		}
	}
}

func TestRangeSemantics(t *testing.T) {
	env := newTestEnv(t, nil)
	c := httpClient(30 * time.Second)
	_, mediaPath := env.loginAndGetMapping(t, c)
	url := env.httpSrv.URL + mediaPath
	total := len(env.data)

	// suffix
	resp, body, err := doRequest(t, c, "GET", url, map[string]string{"Range": "bytes=-65536"})
	if err != nil || resp.StatusCode != 206 || len(body) != 65536 || !equalBytes(body, env.data[total-65536:]) {
		t.Fatalf("suffix: err=%v status=%d len=%d cr=%s", err, resp.StatusCode, len(body), resp.Header.Get("Content-Range"))
	}
	if got, want := resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-%d/%d", total-65536, total-1, total); got != want {
		t.Errorf("suffix Content-Range = %q want %q", got, want)
	}
	// open ended
	resp, body, err = doRequest(t, c, "GET", url, map[string]string{"Range": fmt.Sprintf("bytes=%d-", total-65536)})
	if err != nil || resp.StatusCode != 206 || len(body) != 65536 || !equalBytes(body, env.data[total-65536:]) {
		t.Fatalf("open-ended: err=%v status=%d len=%d", err, resp.StatusCode, len(body))
	}
	// end beyond EOF gets clamped
	resp, body, err = doRequest(t, c, "GET", url, map[string]string{"Range": fmt.Sprintf("bytes=100-%d", total+1000)})
	if err != nil || resp.StatusCode != 206 || len(body) != total-100 || !equalBytes(body, env.data[100:]) {
		t.Fatalf("clamped end: err=%v status=%d len=%d", err, resp.StatusCode, len(body))
	}
	// HEAD
	resp, body, err = doRequest(t, c, "HEAD", url, map[string]string{"Range": "bytes=100-1099"})
	if err != nil || resp.StatusCode != 206 || len(body) != 0 || resp.Header.Get("Content-Length") != "1000" || resp.Header.Get("Content-Range") != fmt.Sprintf("bytes 100-1099/%d", total) {
		t.Fatalf("HEAD: err=%v status=%d len=%d cl=%s cr=%s", err, resp.StatusCode, len(body), resp.Header.Get("Content-Length"), resp.Header.Get("Content-Range"))
	}
	// 416
	resp, body, err = doRequest(t, c, "GET", url, map[string]string{"Range": fmt.Sprintf("bytes=%d-", total+5)})
	if err != nil || resp.StatusCode != 416 || resp.Header.Get("Content-Range") != fmt.Sprintf("bytes */%d", total) {
		t.Fatalf("416: err=%v status=%d cr=%s", err, resp.StatusCode, resp.Header.Get("Content-Range"))
	}
	// invalid order -> 416
	resp, _, _ = doRequest(t, c, "GET", url, map[string]string{"Range": "bytes=500-100"})
	if resp.StatusCode != 416 {
		t.Errorf("reversed range status = %d want 416", resp.StatusCode)
	}
	// multi-range -> single-route passthrough (fake origin returns 501)
	before := len(env.server.Status().RecentSessions)
	resp, _, _ = doRequest(t, c, "GET", url, map[string]string{"Range": "bytes=0-99,200-299"})
	if resp.StatusCode != 501 {
		t.Errorf("multi-range passthrough status = %d want origin 501", resp.StatusCode)
	}
	st := env.server.Status()
	if len(st.RecentSessions) != before+1 || st.RecentSessions[len(st.RecentSessions)-1].Mode != "passthrough" {
		t.Errorf("multi-range should be recorded as passthrough")
	}
	// multi-range with origin that accepts it? At minimum the proxy must not crash/aggregate it.
}

func TestFaultInjectionAndFallback(t *testing.T) {
	c := httpClient(30 * time.Second)

	t.Run("B_ignores_range_excluded_at_probe", func(t *testing.T) {
		env := newTestEnv(t, nil)
		env.stateB.setMode("ignore-range")
		_, mediaPath := env.loginAndGetMapping(t, c)
		resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": "bytes=0-524287"})
		if err != nil || resp.StatusCode != 206 || len(body) != 512*1024 || !equalBytes(body, env.data[:512*1024]) {
			t.Fatalf("B ignore-range fallback: err=%v status=%d len=%d", err, resp.StatusCode, len(body))
		}
		last := env.server.Status().RecentSessions
		if len(last) == 0 || last[len(last)-1].Mode != "passthrough" || last[len(last)-1].Status != "ok" {
			t.Errorf("expected passthrough single-exit degradation, got %+v", last)
		}
	})

	t.Run("B_chunk_failures_retried_on_A", func(t *testing.T) {
		env := newTestEnv(t, nil)
		_, mediaPath := env.loginAndGetMapping(t, c)
		// trigger and cache the probe via HEAD
		resp, _, _ := doRequest(t, c, "HEAD", env.httpSrv.URL+mediaPath, map[string]string{"Range": "bytes=0-262143"})
		if resp.StatusCode != 206 {
			t.Fatalf("probe HEAD failed: %d", resp.StatusCode)
		}
		env.stateB.setMode("500")
		const n = 1024 * 1024
		resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n-1)})
		if err != nil || resp.StatusCode != 206 || len(body) != n || !equalBytes(body, env.data[:n]) {
			t.Fatalf("failover: err=%v status=%d len=%d", err, resp.StatusCode, len(body))
		}
		ss := env.server.Status().RecentSessions
		last := ss[len(ss)-1]
		if last.Mode != "aggregate" || last.Status != "ok" {
			t.Fatalf("session = %s/%s", last.Mode, last.Status)
		}
		if last.ChunksFailed < 1 || last.Retries < 1 {
			t.Errorf("expected retries recorded, failed=%d retries=%d", last.ChunksFailed, last.Retries)
		}
		if last.Exits["B"] == nil || last.Exits["B"].ChunksFailed < 1 {
			t.Errorf("B failure trace missing: %+v", last.Exits["B"])
		}
		if last.DeliveredBytes != n {
			t.Errorf("delivered = %d want %d", last.DeliveredBytes, n)
		}
	})

	t.Run("B_etag_mismatch_retried_on_A", func(t *testing.T) {
		env := newTestEnv(t, nil)
		_, mediaPath := env.loginAndGetMapping(t, c)
		resp, _, _ := doRequest(t, c, "HEAD", env.httpSrv.URL+mediaPath, map[string]string{"Range": "bytes=0-262143"})
		if resp.StatusCode != 206 {
			t.Fatalf("probe HEAD failed: %d", resp.StatusCode)
		}
		env.stateB.setMode("etag-v2")
		const n = 1024 * 1024
		resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n-1)})
		if err != nil || resp.StatusCode != 206 || len(body) != n || !equalBytes(body, env.data[:n]) {
			t.Fatalf("etag failover: err=%v status=%d len=%d", err, resp.StatusCode, len(body))
		}
		last := env.server.Status().RecentSessions
		ss := last[len(last)-1]
		if ss.Mode != "aggregate" || ss.Status != "ok" || ss.ChunksFailed < 1 {
			t.Errorf("expected aggregate with retries, got %+v", ss)
		}
	})

	t.Run("entity_changed_before_first_chunk_falls_back_passthrough", func(t *testing.T) {
		env := newTestEnv(t, nil)
		_, mediaPath := env.loginAndGetMapping(t, c)
		resp, _, _ := doRequest(t, c, "HEAD", env.httpSrv.URL+mediaPath, map[string]string{"Range": "bytes=0-262143"})
		if resp.StatusCode != 206 {
			t.Fatalf("probe HEAD failed: %d", resp.StatusCode)
		}
		env.stateA.setMode("etag-v2")
		env.stateB.setMode("etag-v2")
		const n = 512 * 1024
		resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n-1)})
		if err != nil {
			t.Fatalf("fallback failed: %v", err)
		}
		if resp.StatusCode != 206 || len(body) != n || !equalBytes(body, env.data[:n]) {
			t.Fatalf("fallback failed: status=%d len=%d", resp.StatusCode, len(body))
		}
		ss := env.server.Status().RecentSessions
		if len(ss) < 2 {
			t.Fatalf("expected failed aggregate + passthrough sessions, got %d", len(ss))
		}
		agg := ss[len(ss)-2]
		pass := ss[len(ss)-1]
		if agg.Mode != "aggregate" || agg.Status != "error" || agg.DeliveredBytes != 0 {
			t.Errorf("first session should be failed aggregate before bytes: %+v", agg)
		}
		if pass.Mode != "passthrough" || pass.Status != "ok" {
			t.Errorf("second session should be passthrough: %+v", pass)
		}
	})

	t.Run("mid_stream_entity_change_aborts_not_corrupts", func(t *testing.T) {
		env := newTestEnv(t, nil)
		env.socksA.throttleBPS.Store(128 * 1024)
		env.socksB.throttleBPS.Store(128 * 1024)
		_, mediaPath := env.loginAndGetMapping(t, c)
		const n = 2 * 1024 * 1024 // 8 chunks of 256KiB
		req, _ := http.NewRequest("GET", env.httpSrv.URL+mediaPath, nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", n-1))
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		req = req.WithContext(ctx)
		type res struct {
			data []byte
			err  error
			st   int
		}
		ch := make(chan res, 1)
		go func() {
			r, err := c.Do(req)
			if err != nil {
				ch <- res{err: err}
				return
			}
			defer r.Body.Close()
			b, rerr := io.ReadAll(r.Body)
			ch <- res{data: b, err: rerr, st: r.StatusCode}
		}()
		// wait until the first chunk was actually written to the client
		deadline := time.Now().Add(10 * time.Second)
		for {
			var active []SessionSummary
			env.server.sessMu.Lock()
			for _, a := range env.server.active {
				active = append(active, a.snapshot())
			}
			env.server.sessMu.Unlock()
			if len(active) > 0 && active[0].DeliveredBytes >= 262144 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("first chunk was not delivered in time")
			}
			time.Sleep(10 * time.Millisecond)
		}
		env.stateA.setMode("etag-v2")
		env.stateB.setMode("etag-v2")
		out := <-ch
		if out.err == nil {
			t.Fatalf("expected truncated/aborted response, got clean response of %d bytes", len(out.data))
		}
		if len(out.data) >= n {
			t.Fatalf("aborted stream delivered full %d bytes", len(out.data))
		}
		if len(out.data) > 0 && !equalBytes(out.data, env.data[:len(out.data)]) {
			t.Fatalf("delivered prefix corrupted")
		}
		// allow async finishSession to settle
		var last SessionSummary
		for i := 0; i < 100; i++ {
			ss := env.server.Status().RecentSessions
			if len(ss) > 0 {
				last = ss[len(ss)-1]
				if last.Status != "running" {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		if last.Mode != "aggregate" || last.Status != "aborted" {
			t.Errorf("session status = %s/%s want aggregate/aborted", last.Mode, last.Status)
		}
	})

	t.Run("client_cancel_releases_session", func(t *testing.T) {
		env := newTestEnv(t, nil)
		_, mediaPath := env.loginAndGetMapping(t, c)
		env.socksA.throttleBPS.Store(128 * 1024)
		env.socksB.throttleBPS.Store(128 * 1024)
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequest("GET", env.httpSrv.URL+mediaPath, nil)
		req.Header.Set("Range", "bytes=0-1048575")
		req = req.WithContext(ctx)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		buf := make([]byte, 64*1024)
		_, _ = io.ReadFull(resp.Body, buf)
		cancel()
		resp.Body.Close()
		var finished bool
		for i := 0; i < 150; i++ {
			time.Sleep(20 * time.Millisecond)
			st := env.server.Status()
			if len(st.ActiveSessions) == 0 && len(st.RecentSessions) > 0 {
				last := st.RecentSessions[len(st.RecentSessions)-1]
				if last.Status == "client_canceled" {
					finished = true
					if last.DeliveredBytes >= 1048576 {
						t.Errorf("canceled session delivered full bytes")
					}
					break
				}
			}
		}
		if !finished {
			st := env.server.Status()
			t.Fatalf("session not released after cancel: active=%d recent=%+v", len(st.ActiveSessions), st.RecentSessions)
		}
		// service remains usable afterwards
		env.socksA.throttleBPS.Store(0)
		env.socksB.throttleBPS.Store(0)
		resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": "bytes=0-262143"})
		if err != nil || resp.StatusCode != 206 || len(body) != 262144 || !equalBytes(body, env.data[:262144]) {
			t.Fatalf("post-cancel request failed: %v %d %d", err, resp.StatusCode, len(body))
		}
	})
}

func TestAggregateDisabledPassthrough(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Aggregate = false })
	c := httpClient(30 * time.Second)
	_, mediaPath := env.loginAndGetMapping(t, c)
	resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": "bytes=0-524287"})
	if err != nil || resp.StatusCode != 206 || len(body) != 524288 || !equalBytes(body, env.data[:524288]) {
		t.Fatalf("passthrough mode: err=%v status=%d len=%d", err, resp.StatusCode, len(body))
	}
	// B must not be touched at all in this mode; B SOCKS is redirected to mediaB
	if len(env.stateB.snapshotRecords()) != 0 {
		t.Errorf("exit B should not be used when aggregation disabled")
	}
	if env.socksB.accepts.Load() != 0 {
		t.Errorf("exit B socks accepts = %d want 0", env.socksB.accepts.Load())
	}
	last := env.server.Status().RecentSessions
	if last[len(last)-1].Mode != "passthrough" {
		t.Errorf("mode = %s", last[len(last)-1].Mode)
	}
}

func TestMappingSecurity(t *testing.T) {
	env := newTestEnv(t, nil)
	c := httpClient(30 * time.Second)
	_, mediaPath := env.loginAndGetMapping(t, c)
	id := mediaPath[strings.LastIndex(mediaPath, "/")+1:]

	// binding to client IP
	req := httptest.NewRequest("GET", mediaPath, nil)
	req.RemoteAddr = "10.9.9.9:12345"
	req.Header.Set("Range", "bytes=0-9")
	rec := httptest.NewRecorder()
	env.server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("different client IP status = %d want 403", rec.Code)
	}
	req = httptest.NewRequest("HEAD", mediaPath, nil)
	req.RemoteAddr = "127.0.0.1:5555"
	req.Header.Set("Range", "bytes=0-9")
	rec = httptest.NewRecorder()
	env.server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Errorf("same client IP status = %d want 206", rec.Code)
	}

	// unknown id
	resp, _, _ := doRequest(t, c, "GET", env.httpSrv.URL+"/__embybond/media/unknownid", map[string]string{"Range": "bytes=0-9"})
	if resp.StatusCode != 404 {
		t.Errorf("unknown mapping status = %d want 404", resp.StatusCode)
	}
	// expired mapping
	m := env.server.getMapping(id)
	if m == nil {
		t.Fatalf("mapping missing")
	}
	m.expiresAt = time.Now().Add(-time.Second)
	resp, _, _ = doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": "bytes=0-9"})
	if resp.StatusCode != 404 {
		t.Errorf("expired mapping status = %d want 404", resp.StatusCode)
	}
}

func TestSlowExitStillAggregates(t *testing.T) {
	env := newTestEnv(t, nil)
	c := httpClient(20 * time.Second)
	_, mediaPath := env.loginAndGetMapping(t, c)
	resp, _, _ := doRequest(t, c, "HEAD", env.httpSrv.URL+mediaPath, map[string]string{"Range": "bytes=0-262143"})
	if resp.StatusCode != 206 {
		t.Fatalf("probe failed %d", resp.StatusCode)
	}
	env.socksA.throttleBPS.Store(200 * 1024) // A is slow (256KiB chunk ≈ 1.3s)
	const n = 1024 * 1024
	start := time.Now()
	resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n-1)})
	elapsed := time.Since(start)
	if err != nil || resp.StatusCode != 206 || len(body) != n || !equalBytes(body, env.data[:n]) {
		t.Fatalf("slow exit aggregate failed: %v %d %d", err, resp.StatusCode, len(body))
	}
	last := env.server.Status().RecentSessions
	ss := last[len(last)-1]
	if ss.Mode != "aggregate" || ss.Exits["A"].ChunksOK < 1 || ss.Exits["B"].ChunksOK < 1 {
		t.Errorf("both exits should contribute: %+v", ss)
	}
	if elapsed > 3*time.Second {
		t.Errorf("slow exit blocked completion too long: %v", elapsed)
	}
	fmt.Printf("slow-exit test: elapsed=%v A_ok=%d B_ok=%d overlap=%dms\n", elapsed, ss.Exits["A"].ChunksOK, ss.Exits["B"].ChunksOK, ss.OverlapMS)
}

func TestHedgeEliminatesSlowExitStall(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.HedgeDelayMS = 100
		c.ExitConcurrency = 2
		c.WindowMB = 2
	})
	c := httpClient(20 * time.Second)
	_, mediaPath := env.loginAndGetMapping(t, c)
	resp, _, _ := doRequest(t, c, "HEAD", env.httpSrv.URL+mediaPath, map[string]string{"Range": "bytes=0-262143"})
	if resp.StatusCode != 206 {
		t.Fatalf("probe failed %d", resp.StatusCode)
	}
	// B collapses to 10 KiB/s (a 256 KiB chunk would take ~25 s); hedging should
	// shift the work to A without waiting for the chunk timeout.
	env.socksB.throttleBPS.Store(10 * 1024)
	const n = 1024 * 1024
	start := time.Now()
	resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n-1)})
	elapsed := time.Since(start)
	if err != nil || resp.StatusCode != 206 || len(body) != n || !equalBytes(body, env.data[:n]) {
		t.Fatalf("hedged aggregate failed: %v %d %d", err, resp.StatusCode, len(body))
	}
	// Key-chunk rescue now starts from a bounded dynamic threshold (initial
	// reference 1.5s, adapting down with recent healthy chunk times).
	if elapsed > 2800*time.Millisecond {
		t.Errorf("slow exit stalled hedged aggregate too long: %v", elapsed)
	}
	last := env.server.Status().RecentSessions
	ss := last[len(last)-1]
	if ss.Status != "ok" || ss.Mode != "aggregate" {
		t.Errorf("session not ok: %+v", ss)
	}
	if ss.Exits["A"].DeliveredBytes != n {
		t.Errorf("A should deliver all bytes via hedges, got %d", ss.Exits["A"].DeliveredBytes)
	}
	if ss.ChunksFailed != 0 || ss.Retries != 0 {
		t.Errorf("hedge cancellations must not count as failures/retries: failed=%d retries=%d", ss.ChunksFailed, ss.Retries)
	}
	fmt.Printf("hedge test: elapsed=%v A_bytes=%d B_bytes=%d failed=%d retries=%d\n",
		elapsed, ss.Exits["A"].DeliveredBytes, ss.Exits["B"].DeliveredBytes, ss.ChunksFailed, ss.Retries)
}

func TestConcurrentSessionsIndependent(t *testing.T) {
	env := newTestEnv(t, nil)
	c := httpClient(30 * time.Second)
	_, mediaPath := env.loginAndGetMapping(t, c)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i, rng := range []string{"bytes=0-524287", "bytes=1048576-1572863"} {
		wg.Add(1)
		go func(i int, rng string) {
			defer wg.Done()
			resp, body, err := doRequest(t, c, "GET", env.httpSrv.URL+mediaPath, map[string]string{"Range": rng})
			if err != nil {
				errs <- fmt.Errorf("req%d: %v", i, err)
				return
			}
			if resp.StatusCode != 206 || len(body) != 524288 {
				errs <- fmt.Errorf("req%d status=%d len=%d", i, resp.StatusCode, len(body))
				return
			}
			var start int
			fmt.Sscanf(rng, "bytes=%d-", &start)
			if !equalBytes(body, env.data[start:start+524288]) {
				errs <- fmt.Errorf("req%d data mismatch", i)
				return
			}
		}(i, rng)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}
