package proxy

import (
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"embybond/internal/config"
)

// ---------- fake SOCKS5 proxy ----------

type fakeSocks struct {
	ln             net.Listener
	redirectAddr   atomic.Value // string: if set, every CONNECT dials this address
	throttleBPS    atomic.Int64 // download throttle bytes/sec per connection (0 = unlimited)
	failAfterBytes atomic.Int64 // close connection after N bytes downloaded (0 = unlimited)
	accepts        atomic.Int64
	activeConns    atomic.Int64
	// stall pauses download reads for jitter/slow-chunk tests without changing
	// the configured per-connection throttle.
	stall atomic.Bool
}

func startFakeSocks(t *testing.T) *fakeSocks {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSocks{ln: ln}
	go f.serve()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeSocks) Addr() string { return f.ln.Addr().String() }

func (f *fakeSocks) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.accepts.Add(1)
		go f.handle(c)
	}
}

func (f *fakeSocks) handle(c net.Conn) {
	defer c.Close()
	f.activeConns.Add(1)
	defer f.activeConns.Add(-1)
	var head [2]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return
	}
	methods := make([]byte, int(head[1]))
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return
	}
	var req [4]byte
	if _, err := io.ReadFull(c, req[:]); err != nil {
		return
	}
	if req[0] != 5 || req[1] != 1 {
		return
	}
	var host string
	switch req[3] {
	case 1:
		var ip [4]byte
		if _, err := io.ReadFull(c, ip[:]); err != nil {
			return
		}
		host = net.IP(ip[:]).String()
	case 4:
		var ip [16]byte
		if _, err := io.ReadFull(c, ip[:]); err != nil {
			return
		}
		host = net.IP(ip[:]).String()
	case 3:
		var l [1]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return
		}
		hb := make([]byte, int(l[0]))
		if _, err := io.ReadFull(c, hb); err != nil {
			return
		}
		host = string(hb)
	default:
		return
	}
	var pb [2]byte
	if _, err := io.ReadFull(c, pb[:]); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(pb[:])
	target := net.JoinHostPort(host, strconv.Itoa(int(port)))
	if v := f.redirectAddr.Load(); v != nil && v.(string) != "" {
		target = v.(string)
	}
	remote, err := net.DialTimeout("tcp", target, 3*time.Second)
	if err != nil {
		_, _ = c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer remote.Close()
	if _, err := c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); f.pipe(remote, c, false) }() // upload
	go func() { defer wg.Done(); f.pipe(c, remote, true) }()  // download (throttled)
	wg.Wait()
}

func (f *fakeSocks) pipe(dst io.Writer, src io.Reader, download bool) {
	buf := make([]byte, 16*1024)
	var total int64
	for {
		if download {
			for f.stall.Load() {
				time.Sleep(20 * time.Millisecond)
			}
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			failAfter := f.failAfterBytes.Load()
			if failAfter > 0 && total >= failAfter {
				return
			}
			toWrite := n
			if failAfter > 0 && total+int64(toWrite) > failAfter {
				toWrite = int(failAfter - total)
				if toWrite <= 0 {
					return
				}
			}
			if _, werr := dst.Write(buf[:toWrite]); werr != nil {
				return
			}
			total += int64(toWrite)
			if download {
				if bps := f.throttleBPS.Load(); bps > 0 {
					// Throttle each read independently. The old cumulative
					// total/elapsed formula accumulated idle credit on reused
					// keep-alive connections and let the first chunk burst at
					// memory speed, corrupting capacity samples.
					time.Sleep(time.Duration(float64(toWrite) / float64(bps) * float64(time.Second)))
				}
			}
		}
		if rerr != nil {
			return
		}
	}
}

// ---------- deterministic file + fake media origin ----------

func makeTestFile(n int) []byte {
	b := make([]byte, n)
	var x uint32 = 0x12345678
	for i := range b {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		b[i] = byte(x)
	}
	return b
}

type mediaRecord struct {
	Range   string
	UA      string
	Method  string
	IfRange string
	Leak    []string
}

type mediaState struct {
	mu        sync.Mutex
	data      []byte
	etag      string
	mode      string // "ok", "ignore-range", "500", "etag-v2"
	records   []mediaRecord
	served206 atomic.Int64
	lastRange atomic.Value
}

func newMediaState(data []byte) *mediaState {
	return &mediaState{data: data, etag: `"v1"`, mode: "ok"}
}

func (ms *mediaState) setMode(m string) {
	ms.mu.Lock()
	ms.mode = m
	if m == "etag-v2" {
		ms.etag = `"v2"`
	} else if m == "ok" {
		ms.etag = `"v1"`
	}
	ms.mu.Unlock()
}

func (ms *mediaState) record(r *http.Request) {
	rec := mediaRecord{Range: r.Header.Get("Range"), UA: r.Header.Get("User-Agent"), Method: r.Method, IfRange: r.Header.Get("If-Range")}
	for k, vv := range r.Header {
		lk := strings.ToLower(k)
		if lk == "x-emby-token" || lk == "authorization" || lk == "cookie" {
			rec.Leak = append(rec.Leak, k+"="+strings.Join(vv, ","))
		}
	}
	ms.mu.Lock()
	ms.records = append(ms.records, rec)
	ms.mu.Unlock()
}

func (ms *mediaState) snapshotRecords() []mediaRecord {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return append([]mediaRecord(nil), ms.records...)
}

func (ms *mediaState) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ms.record(r)
	ms.mu.Lock()
	mode := ms.mode
	etag := ms.etag
	data := ms.data
	ms.mu.Unlock()
	if mode == "500" {
		http.Error(w, "upstream error", http.StatusInternalServerError)
		return
	}
	if mode == "404" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if mode == "403" {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(strings.Repeat("X", 506)))
		return
	}
	if mode == "429" {
		w.Header().Set("Retry-After", "7")
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	w.Header().Set("Content-Type", "video/x-matroska")
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", etag)
	if mode == "ignore-range" {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	rh := r.Header.Get("Range")
	if rh == "" {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	spec := ParseRangeHeader(rh)
	if !spec.SyntaxOK || spec.Multi || spec.HasSuffix {
		// mimic the real origin: suffix and multi-range are rejected with 501
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = w.Write([]byte("range not supported"))
		return
	}
	start, end, ok := spec.Resolve(int64(len(data)))
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(data)))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	slice := data[start : end+1]
	w.Header().Set("Content-Range", FormatContentRange(start, end, int64(len(data))))
	w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
	w.WriteHeader(http.StatusPartialContent)
	ms.served206.Add(1)
	ms.lastRange.Store(rh)
	_, _ = w.Write(slice)
}

// ---------- fake Emby origin ----------

type originState struct {
	mu          sync.Mutex
	mediaURL    string
	lastOrigin  string
	lastHost    string
	lastCookie  string
	lastCSRF    string
	apiTokens   []string
	streamCalls int
	// Optional compressed JSON API responses for media-capture tests.
	playbackInfoGzip []byte
	itemDetailGzip   []byte
	playbackInfoReqs int
	// Optional response for the targeted late-duration lookup.
	durationLookupJSON   []byte
	durationLookupStatus int // 0/200 = OK; other = HTTP error
	durationLookupDelay  time.Duration
	durationLookupReqs   int
	durationLookupAuth   string
}

func (os *originState) setMediaURL(u string) {
	os.mu.Lock()
	os.mediaURL = u
	os.mu.Unlock()
}

func (os *originState) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	os.mu.Lock()
	os.lastOrigin = r.Header.Get("Origin")
	os.lastHost = r.Host
	os.lastCookie = r.Header.Get("Cookie")
	os.lastCSRF = r.Header.Get("X-CSRF-Token")
	mediaURL := os.mediaURL
	os.mu.Unlock()
	switch {
	case r.URL.Path == "/System/Info/Public":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ServerName":"TestEmby","Version":"4.9.3.0","Id":"srv1"}`))
	case r.URL.Path == "/Users/AuthenticateByName" && r.Method == http.MethodPost:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"AccessToken":"tok-abc","ServerId":"srv1","User":{"Id":"u1","Name":"tester"}}`))
	case r.URL.Path == "/Users/u1/Items":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Items":[{"Id":"item1","Name":"Test Movie","Type":"Movie"}]}`))
	case strings.HasSuffix(r.URL.Path, "/PlaybackInfo") && (r.Method == http.MethodPost || r.Method == http.MethodGet):
		os.mu.Lock()
		body := append([]byte(nil), os.playbackInfoGzip...)
		os.playbackInfoReqs++
		os.mu.Unlock()
		if len(body) == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(body)
	case r.URL.Path == "/Users/u1/Items/item1" && r.Method == http.MethodGet && r.URL.Query().Get("Fields") != "":
		os.mu.Lock()
		body := append([]byte(nil), os.durationLookupJSON...)
		status := os.durationLookupStatus
		delay := os.durationLookupDelay
		os.durationLookupReqs++
		os.durationLookupAuth = r.Header.Get("X-Emby-Token")
		os.mu.Unlock()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if status != 0 && status != http.StatusOK {
			http.Error(w, "lookup failed", status)
			return
		}
		if len(body) == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	case r.URL.Path == "/Users/u1/Items/item1" && r.Method == http.MethodGet:
		os.mu.Lock()
		body := append([]byte(nil), os.itemDetailGzip...)
		os.mu.Unlock()
		if len(body) == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(body)
	case strings.HasPrefix(r.URL.Path, "/Users/u1/Sessions/Playing"):
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/Videos/item1/stream":
		os.mu.Lock()
		os.streamCalls++
		os.apiTokens = append(os.apiTokens, r.Header.Get("X-Emby-Token"))
		os.mu.Unlock()
		loc := mediaURL + "?auth=topsecret&expires=" + strconv.FormatInt(time.Now().Add(2*time.Hour).Unix(), 10)
		http.Redirect(w, r, loc, http.StatusFound)
	case r.URL.Path == "/Videos/evil/stream":
		http.Redirect(w, r, "https://evil.example/secret", http.StatusFound)
	case r.URL.Path == "/web/index.html":
		http.Redirect(w, r, "/web/index.html?login=true", http.StatusFound)
	case r.URL.Path == "/echo-origin":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"origin": r.Header.Get("Origin"), "host": r.Host, "ref": r.Header.Get("Referer")})
	case r.URL.Path == "/ws" && strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijacker", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		key := r.Header.Get("Sec-WebSocket-Key")
		sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		accept := base64.StdEncoding.EncodeToString(sum[:])
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
		_ = rw.Flush()
		go func() {
			defer conn.Close()
			buf := make([]byte, 4096)
			for {
				n, err := conn.Read(buf)
				if n > 0 {
					if _, werr := conn.Write(buf[:n]); werr != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()
	default:
		http.NotFound(w, r)
	}
}

// ---------- test environment ----------

type testEnv struct {
	cfg      *config.Config
	server   *Server
	httpSrv  *httptest.Server
	origin   *httptest.Server
	originSt *originState
	mediaA   *httptest.Server
	mediaB   *httptest.Server
	stateA   *mediaState
	stateB   *mediaState
	socksA   *fakeSocks
	socksB   *fakeSocks
	data     []byte
	mediaURL string
	cleanup  func()
}

func newTestEnv(t *testing.T, tweak func(c *config.Config)) *testEnv {
	t.Helper()
	data := makeTestFile(6 * 1024 * 1024) // 6 MiB
	stateA := newMediaState(data)
	stateB := newMediaState(data)

	tsA := httptest.NewUnstartedServer(stateA)
	tsA.StartTLS()
	cert := tsA.TLS.Certificates[0]
	tsB := httptest.NewUnstartedServer(stateB)
	tsB.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	tsB.StartTLS()

	socksA := startFakeSocks(t)
	socksB := startFakeSocks(t)
	// B always tunnels media connections to the separate B media server.
	hostB := strings.TrimPrefix(tsB.URL, "https://")
	socksB.redirectAddr.Store(hostB)

	originSt := &originState{mediaURL: tsA.URL + "/media/movie.mkv"}
	originTS := httptest.NewTLSServer(originSt)

	cfg := config.Default()
	cfg.Listen = "127.0.0.1:0"
	cfg.Origin = originTS.URL
	cfg.APIExit = socksA.Addr()
	cfg.Exits = []config.ExitConfig{{Name: "A", Socks: socksA.Addr()}, {Name: "B", Socks: socksB.Addr()}}
	cfg.MediaHosts = []string{"127.0.0.1"}
	cfg.TLSInsecureSkipVerify = true
	cfg.ChunkSizeKB = 256
	cfg.WindowMB = 2
	cfg.ExitConcurrency = 1
	cfg.ChunkTimeoutSec = 10
	cfg.ProbeTimeoutSec = 8
	cfg.MappingTTLSec = 3600
	if tweak != nil {
		tweak(cfg)
	}
	if err := cfg.Finalize(); err != nil {
		t.Fatalf("finalize config: %v", err)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	httpSrv := httptest.NewServer(srv.Handler())
	env := &testEnv{
		cfg: cfg, server: srv, httpSrv: httpSrv, origin: originTS, originSt: originSt,
		mediaA: tsA, mediaB: tsB, stateA: stateA, stateB: stateB,
		socksA: socksA, socksB: socksB, data: data, mediaURL: tsA.URL + "/media/movie.mkv",
	}
	env.cleanup = func() {
		httpSrv.Close()
		originTS.Close()
		tsA.Close()
		tsB.Close()
		srv.Close()
	}
	t.Cleanup(env.cleanup)
	return env
}

// loginAndGetMapping performs the real Emby login flow through the proxy and
// follows the rewritten 302 to get the local media path.
func (e *testEnv) loginAndGetMapping(t *testing.T, client *http.Client) (token, mediaPath string) {
	t.Helper()
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	auth := `MediaBrowser Client="TestClient", Device="TestDevice", DeviceId="test-1", Version="1.0"`
	req, _ := http.NewRequest("POST", e.httpSrv.URL+"/Users/AuthenticateByName", strings.NewReader(`{"Username":"tester","Pw":"secret"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Authorization", auth)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "tok-abc") {
		t.Fatalf("login unexpected: %d %s", resp.StatusCode, body)
	}
	req, _ = http.NewRequest("GET", e.httpSrv.URL+"/Videos/item1/stream?static=true&MediaSourceId=ms1&DeviceId=test-1", nil)
	req.Header.Set("X-Emby-Token", "tok-abc")
	req.Header.Set("Range", "bytes=0-1023")
	noFollow := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err = noFollow.Do(req)
	if err != nil {
		t.Fatalf("stream req: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 302 {
		t.Fatalf("stream expected 302 got %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	prefix := e.httpSrv.URL + "/__embybond/media/"
	if !strings.HasPrefix(loc, prefix) {
		t.Fatalf("location not rewritten to local media: %q", loc)
	}
	return "tok-abc", strings.TrimPrefix(loc, e.httpSrv.URL)
}
