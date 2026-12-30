package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"embybond/internal/config"
	"embybond/internal/version"
)

var Version = version.Version

type ctxKey int

const ctxReqInfo ctxKey = 1

type reqInfo struct {
	localAuth      string
	clientIP       string
	start          time.Time
	method         string
	path           string
	rangeReq       string
	itemID         string
	mediaSourceReq string
	playSessionReq string
	userID         string
	authToken      string
	authHeader     string
	origin         string
	deviceID       string
	authKey        string
}

type mediaMeta struct {
	total        int64
	contentType  string
	acceptRanges string
	etag         string
	lastModified string
	encoding     string
	probedAt     time.Time
	// sampled is true when the origin has no strong ETag and aggregation was
	// enabled via entity_validation=sampled after multi-window hash checks.
	sampled bool
	// baseSamples are content hashes from the verified base exit used to check
	// later standby candidates lazily before they join aggregation.
	baseSamples  [][32]byte
	sampleFailed bool
	// baseSamplesAt records when baseSamples was computed by lazy verification.
	baseSamplesAt time.Time
}

type mapping struct {
	id        string
	createdAt time.Time
	expiresAt time.Time
	clientIP  string

	urlMu   sync.Mutex
	baseURL *url.URL
	curURL  *url.URL

	probeMu      sync.Mutex
	meta         *mediaMeta
	active       []*Exit
	baseSampleMu sync.Mutex
	// Lazy standby verification state (smart/fixed): only the base exit is
	// validated at start; candidates are checked on demand and deduplicated.
	lazyVerify     bool
	verifyMu       sync.Mutex
	verifyingExits map[string]bool
	verifiedExits  map[string]time.Time
	verifyFlights  map[string]chan struct{}
	verifyResults  map[string]verifyOutcome
	verifyFeatures map[string]string
	clientHdr      http.Header

	hint MediaHint
}

func (m *mapping) currentURL() *url.URL {
	m.urlMu.Lock()
	defer m.urlMu.Unlock()
	if m.curURL == nil {
		return nil
	}
	u := *m.curURL
	return &u
}

func (m *mapping) baseURLSnapshot() *url.URL {
	m.urlMu.Lock()
	defer m.urlMu.Unlock()
	u := *m.baseURL
	return &u
}

func (m *mapping) setCurrent(u *url.URL) {
	m.urlMu.Lock()
	m.curURL = u
	m.urlMu.Unlock()
}

func (m *mapping) resetCurrent() {
	m.urlMu.Lock()
	base := *m.baseURL
	m.curURL = &base
	m.urlMu.Unlock()
}

type Server struct {
	cfg     *config.Config
	started time.Time
	exits   []*Exit

	apiTransport  *http.Transport
	apiTransportB *http.Transport
	apiClient     *http.Client
	rp            *httputil.ReverseProxy

	events *eventRing

	mapMu        sync.Mutex
	mappings     map[string]*mapping
	mappingOrder []string

	sessMu sync.Mutex
	active map[string]*sessionRun
	recent []SessionSummary

	bufPool sync.Pool

	// Global in-flight media buffer budget shared by all sessions.
	bufMu    sync.Mutex
	bufLimit int64
	bufUsed  int64
	bufPeak  int64
	bufWake  chan struct{}
	sessSem  chan struct{}

	profiles *mediaProfileStore
	diagMu   sync.Mutex
	diag     mediaDiagState
	// authMu protects a short-lived in-memory Emby client credential cache used
	// only for the targeted duration lookup. Tokens are never logged, persisted
	// or exposed in status responses.
	authMu    sync.Mutex
	authCache map[string]embyClientAuth
	// durMu deduplicates duration lookups and enforces success/failure cooldowns.
	durMu      sync.Mutex
	durLookups map[string]durationLookupEntry
	lookupSem  chan struct{}
	traffic    *trafficStore
	statsStop  chan struct{}
	closeOnce  sync.Once

	// v0.5.19: EBCache feedback, verification cache and Clash pause guard.
	cacheFB     *cacheFeedbackStore
	verifyCache *verifyResultCache
	control     *controlState

	// v0.6.0: optional cross-device Cache Feedback Protocol v1 server.
	crossFeedback       *cacheFeedbackV1Store
	feedbackMu          sync.Mutex
	feedbackSrv         *http.Server
	feedbackLn          net.Listener
	feedbackListen      string
	feedbackFingerprint string
	feedbackTLS         bool

	// v0.5.20: line-binding verification generation. Incremented whenever node
	// bindings change (Clash recovery/apply) so stale verification tasks and
	// old scheduler sessions cannot reuse invalidated results.
	currentVerificationGeneration atomic.Uint64
	// v0.5.20: bounded, sanitized playback diagnostic history.
	history *playbackHistoryStore
}

// BufferStats is exposed in the status response so operators can see how much
// of the configured application-level buffer budget is in use. It is not an RSS
// guarantee: Go runtime, TLS and proxy processes have their own overhead.
type BufferStats struct {
	LimitBytes int64 `json:"limit_bytes"`
	UsedBytes  int64 `json:"used_bytes"`
	PeakBytes  int64 `json:"peak_bytes"`
}

func NewServer(cfg *config.Config) (*Server, error) {
	cfg.Finalize()
	if err := cfg.Finalize(); err != nil {
		return nil, err
	}
	s := &Server{
		cfg:           cfg,
		started:       time.Now(),
		mappings:      map[string]*mapping{},
		active:        map[string]*sessionRun{},
		events:        newEventRing(200, true),
		bufLimit:      cfg.GlobalBufferBytes(),
		bufWake:       make(chan struct{}),
		sessSem:       make(chan struct{}, cfg.MaxActiveSessions),
		profiles:      newMediaProfileStore(),
		authCache:     map[string]embyClientAuth{},
		durLookups:    map[string]durationLookupEntry{},
		lookupSem:     make(chan struct{}, maxConcurrentDurationLookups),
		traffic:       newTrafficStore(cfg.StatsFile),
		statsStop:     make(chan struct{}),
		cacheFB:       &cacheFeedbackStore{},
		crossFeedback: newCacheFeedbackV1Store(cfg),
		verifyCache:   newVerifyResultCache(),
		control:       &controlState{},
		history:       newPlaybackHistoryStore(cfg.PlaybackHistoryFile),
	}
	s.currentVerificationGeneration.Store(1)
	s.control.reason.Store("")
	chunkSize := cfg.ChunkSize()
	s.bufPool.New = func() any {
		b := make([]byte, chunkSize)
		return &b
	}
	if strings.EqualFold(cfg.LogLevel, "warn") {
		// Quiet steady-state traffic; still keep everything in the in-memory status ring.
		s.events.writeFilter = func(ev Event) bool {
			if ev.Error != "" || ev.Status >= 400 {
				return true
			}
			switch ev.Kind {
			case "probe", "media-route", "media-abort", "media-complete", "media-passthrough", "media-guard", "profile-capture":
				return true
			}
			return false
		}
	}
	seen := map[string]bool{}
	for _, ec := range cfg.Exits {
		if seen[ec.Name] {
			return nil, fmt.Errorf("duplicate exit name %q", ec.Name)
		}
		seen[ec.Name] = true
		e := NewExit(ec, cfg.TLSInsecureSkipVerify)
		s.exits = append(s.exits, e)
		s.traffic.register(e.ID, e.Name)
	}
	if cfg.StatsFile != "" {
		go s.statsFlusher()
	}
	apiDial := socks5DialContext(cfg.APIExit, 8*time.Second)
	s.apiTransport = newHTTPTransport(apiDial, cfg.TLSInsecureSkipVerify)
	for _, ec := range cfg.Exits {
		if ec.Socks != cfg.APIExit {
			dialB := socks5DialContext(ec.Socks, 8*time.Second)
			s.apiTransportB = newHTTPTransport(dialB, cfg.TLSInsecureSkipVerify)
			break
		}
	}
	s.apiClient = &http.Client{
		Transport: s.apiTransport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	s.rp = s.buildAPIProxy()
	s.startCacheFeedbackPoller()
	return s, nil
}

func (s *Server) Close() {
	s.closeCacheFeedbackListener()
	s.closeOnce.Do(func() {
		close(s.statsStop)
		if s.traffic != nil {
			_ = s.traffic.flush(true)
		}
	})
	for _, e := range s.exits {
		e.CloseIdle()
	}
	s.apiTransport.CloseIdleConnections()
	if s.apiTransportB != nil {
		s.apiTransportB.CloseIdleConnections()
	}
}

func (s *Server) statsFlusher() {
	t := time.NewTicker(60 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.statsStop:
			return
		case <-t.C:
			_ = s.traffic.flush(false)
		}
	}
}

func (s *Server) buildAPIProxy() *httputil.ReverseProxy {
	target := s.cfg.OriginURL
	rp := httputil.NewSingleHostReverseProxy(target)
	origDirector := rp.Director
	rp.Director = func(out *http.Request) {
		info := reqInfo{
			localAuth: out.Host,
			clientIP:  remoteIP(out.RemoteAddr),
			start:     time.Now(),
			method:    out.Method,
			path:      out.URL.Path,
			rangeReq:  out.Header.Get("Range"),
			itemID:    itemIDFromPath(out.URL.Path),
			userID:    userIDFromPathOrQuery(out.URL.Path, out.URL.Query()),
		}
		info.authToken, info.authHeader = extractEmbyAuth(out.Header, out.URL.Query())
		info.origin = strings.TrimSpace(out.Header.Get("Origin"))
		info.deviceID = deviceIDFromHeaders(out.Header, info.authHeader)
		info.authKey = embyAuthKey(info.clientIP, info.origin, info.deviceID, info.authToken, info.authHeader)
		lp := strings.ToLower(out.URL.Path)
		// Learn media bitrate metadata and pause/stop state only from API
		// requests already passing through us. Small JSON bodies are restored
		// byte-for-byte before forwarding.
		if out.Body != nil && out.Body != http.NoBody &&
			(strings.Contains(lp, "playbackinfo") || strings.Contains(lp, "/sessions/playing")) {
			raw, rerr := io.ReadAll(io.LimitReader(out.Body, 1<<20))
			if rerr == nil {
				out.Body = io.NopCloser(bytes.NewReader(raw))
				out.ContentLength = int64(len(raw))
				if strings.Contains(lp, "playbackinfo") && out.Body != nil && out.Body != http.NoBody {
					if raw, rerr := io.ReadAll(io.LimitReader(out.Body, 1<<20)); rerr == nil {
						out.Body = io.NopCloser(bytes.NewReader(raw))
						out.ContentLength = int64(len(raw))
						var pr struct {
							MediaSourceID string `json:"MediaSourceId"`
							PlaySessionID string `json:"PlaySessionId"`
							UserID        string `json:"UserId"`
						}
						if json.Unmarshal(raw, &pr) == nil {
							info.mediaSourceReq = pr.MediaSourceID
							info.playSessionReq = pr.PlaySessionID
							if info.userID == "" {
								info.userID = strings.TrimSpace(pr.UserID)
							}
						}
					}
				}
				if strings.Contains(lp, "/sessions/playing") {
					raw, _ := io.ReadAll(io.LimitReader(out.Body, 1<<20))
					if raw != nil {
						out.Body = io.NopCloser(bytes.NewReader(raw))
						out.ContentLength = int64(len(raw))
					}
					u := parseProgressBody(raw)
					if u.Paused == nil && strings.Contains(lp, "stopped") {
						t := true
						u.Paused = &t
					}
					s.profiles.updateProgress(info.clientIP, u)
					if u.PlaySessionID != "" {
						s.profiles.setPlaySession(info.clientIP, u.PlaySessionID, u.MediaSourceID, u.ItemID)
					}
				}
			}
		}
		origDirector(out)
		out.Host = target.Host
		if strings.Contains(strings.ToLower(info.path), "/sessions/playing/stopped") {
			s.forgetEmbyAuth(info)
		}
		// Management credentials share the LAN IP with the Emby proxy port;
		// cookies are not port-scoped, so they must never reach upstream Emby.
		stripAdminCredentials(out.Header)
		wsUpgrade := isWebSocketUpgrade(out.Header)
		base := "http://" + info.localAuth
		originBase := target.Scheme + "://" + target.Host
		for _, k := range []string{"Origin", "Referer"} {
			if v := out.Header.Get(k); v != "" {
				if v == base || strings.HasPrefix(v, base+"/") {
					out.Header.Set(k, originBase+strings.TrimPrefix(v, base))
				}
			}
		}
		stripHopByHop(out.Header)
		if wsUpgrade {
			// Preserve only the legitimate WebSocket upgrade semantics; all
			// other hop-by-hop headers remain stripped.
			out.Header.Set("Connection", "Upgrade")
			out.Header.Set("Upgrade", "websocket")
		}
		out.Header.Del("X-Forwarded-Host")
		out.Header.Del("X-Forwarded-For")
		out.Header.Del("X-Real-IP")
		out.Header.Del("X-CSRF-Token")
		*out = *out.WithContext(context.WithValue(out.Context(), ctxReqInfo, info))
	}
	if s.apiTransportB != nil {
		rp.Transport = &apiFailoverTransport{
			primary:   s.apiTransport,
			secondary: s.apiTransportB,
			events:    s.events,
		}
	} else {
		rp.Transport = s.apiTransport
	}
	rp.FlushInterval = 100 * time.Millisecond
	rp.ModifyResponse = func(resp *http.Response) error {
		info, _ := resp.Request.Context().Value(ctxReqInfo).(reqInfo)
		// Only a successfully accepted upstream API request may contribute a
		// short-lived remembered credential.
		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			s.rememberEmbyAuth(info)
		}
		ev := Event{
			Kind: "api", Method: info.method, Category: category(info.path),
			Status: resp.StatusCode, ContentRange: resp.Header.Get("Content-Range"),
			MS: time.Since(info.start).Milliseconds(),
		}
		if info.rangeReq != "" {
			ev.Range = compactRange(info.rangeReq)
		}
		if category(info.path) == "playback-info" && (strings.EqualFold(info.method, http.MethodPost) || strings.EqualFold(info.method, http.MethodGet)) {
			if resp.StatusCode == http.StatusOK && resp.Body != nil {
				body, replacement := replaceResponseBody(resp.Body, 2<<20)
				resp.Body = replacement
				if body != nil {
					s.capturePlaybackInfoResponse(resp, info, body)
				}
			} else {
				s.diagPI(resp.StatusCode, 0, "", 0, 0, fmt.Sprintf("http %d", resp.StatusCode), false, false, false)
			}
		}
		if itemID := itemDetailID(info.path); itemID != "" && resp.StatusCode == http.StatusOK &&
			(info.method == http.MethodGet || info.method == http.MethodHead) && resp.Body != nil {
			body, replacement := replaceResponseBody(resp.Body, 4<<20)
			resp.Body = replacement
			if body != nil {
				s.captureItemDetailResponse(resp, info, itemID, body)
			}
		}
		if loc := resp.Header.Get("Location"); loc != "" {
			upURL := resp.Request.URL
			if lu, err := upURL.Parse(loc); err == nil {
				ev.RedirectHost = lu.Hostname()
				localBase := "http://" + info.localAuth
				switch {
				case lu.Scheme == target.Scheme && lu.Host == target.Host:
					resp.Header.Set("Location", localBase+lu.RequestURI())
					ev.RedirectMode = "local-origin"
				case (info.method == "GET" || info.method == "HEAD") && lu.Scheme == "https" && s.cfg.IsMediaHost(lu.Hostname()):
					q := resp.Request.URL.Query()
					hint := mediaHintFromRequest(info.clientIP, info.itemID, info.path, q)
					hint.AuthKey = info.authKey
					hint.UserID = info.userID
					if hint.ItemID == "" {
						hint.ItemID = q.Get("ItemId")
					}
					if hint.MediaSourceID == "" {
						hint.MediaSourceID = info.mediaSourceReq
					}
					if hint.PlaySessionID == "" {
						hint.PlaySessionID = info.playSessionReq
					}
					hint.Profile = s.profiles.lookup(info.clientIP, hint.ItemID, hint.MediaSourceID, hint.PlaySessionID)
					if hint.Profile != nil {
						s.diagLookup("profile-matched")
					} else if hint.MediaSourceID != "" {
						s.diagLookup("no-exact-media-source")
					} else if hint.ItemID != "" {
						s.diagLookup("no-profile-for-item")
					} else {
						s.diagLookup("no-item-id")
					}
					id := s.createMapping(lu, info.clientIP, hint)
					resp.Header.Set("Location", localBase+"/__embybond/media/"+id)
					ev.RedirectMode = "local-media"
				default:
					ev.RedirectMode = "pass-through"
				}
			}
		}
		s.events.add(ev)
		return nil
	}
	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		info, _ := r.Context().Value(ctxReqInfo).(reqInfo)
		ev := Event{Kind: "api", Method: info.method, Category: category(info.path), Status: 502, Error: sanitizeErr(err), MS: time.Since(info.start).Milliseconds()}
		if r.Context().Err() != nil {
			ev.Error = "client canceled"
			if category(info.path) == "playback-info" {
				s.diagPICanceled()
			}
		}
		s.events.add(ev)
		if r.Context().Err() == nil {
			http.Error(w, "Upstream connection failed", http.StatusBadGateway)
		}
	}
	return rp
}

var hopByHop = map[string]bool{
	"connection": true, "keep-alive": true, "proxy-authenticate": true,
	"proxy-authorization": true, "te": true, "trailer": true,
	"transfer-encoding": true, "upgrade": true, "proxy-connection": true,
}

func isWebSocketUpgrade(h http.Header) bool {
	if !strings.EqualFold(strings.TrimSpace(h.Get("Upgrade")), "websocket") {
		return false
	}
	for _, v := range h.Values("Connection") {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "upgrade") {
				return true
			}
		}
	}
	return false
}

// stripAdminCredentials removes management-panel cookies and CSRF headers
// before an API request leaves EmbyBond. Emby's own headers are preserved.
func stripAdminCredentials(h http.Header) {
	h.Del("X-CSRF-Token")
	h.Del("X-EmbyBond-CSRF")
	raw := h.Values("Cookie")
	if len(raw) == 0 {
		return
	}
	kept := make([]string, 0, len(raw))
	for _, line := range raw {
		for _, part := range strings.Split(line, ";") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			name := p
			if i := strings.IndexByte(p, '='); i >= 0 {
				name = p[:i]
			}
			name = strings.ToLower(strings.TrimSpace(name))
			if strings.HasPrefix(name, "embybond_admin") || strings.HasPrefix(name, "embybond_csrf") {
				continue
			}
			kept = append(kept, p)
		}
	}
	h.Del("Cookie")
	if len(kept) > 0 {
		h.Set("Cookie", strings.Join(kept, "; "))
	}
}

// apiFailoverTransport retries only idempotent, replay-safe requests (GET/HEAD
// without a body and without protocol upgrade) on the secondary exit when the
// primary control-plane dial/request fails before any response is committed.
type apiFailoverTransport struct {
	primary   http.RoundTripper
	secondary http.RoundTripper
	events    *eventRing
}

func (t *apiFailoverTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.primary.RoundTrip(req)
	if err == nil {
		return resp, nil
	}
	if req.Context().Err() != nil {
		return nil, err
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return nil, err
	}
	if req.Body != nil && req.Body != http.NoBody && req.ContentLength != 0 {
		return nil, err
	}
	if req.Header.Get("Upgrade") != "" {
		return nil, err
	}
	resp2, err2 := t.secondary.RoundTrip(req)
	if err2 == nil {
		t.events.add(Event{Kind: "api-failover", Status: resp2.StatusCode, Msg: "control plane failed over to secondary exit"})
		return resp2, nil
	}
	return nil, err
}

func stripHopByHop(h http.Header) {
	dynamic := map[string]bool{}
	for _, v := range h.Values("Connection") {
		for _, part := range strings.Split(v, ",") {
			if p := strings.ToLower(strings.TrimSpace(part)); p != "" {
				dynamic[p] = true
			}
		}
	}
	for k := range h {
		lk := strings.ToLower(k)
		if hopByHop[lk] || dynamic[lk] {
			h.Del(k)
		}
	}
}

func remoteIP(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

func category(p string) string {
	lp := strings.ToLower(p)
	switch {
	case strings.Contains(lp, "authenticatebyname"):
		return "login"
	case strings.Contains(lp, "playbackinfo"):
		return "playback-info"
	case strings.Contains(lp, "/videos/") || strings.Contains(lp, "/video/"):
		if strings.Contains(lp, "stream") {
			return "media"
		}
		return "video"
	case strings.Contains(lp, "/sessions/"):
		return "session"
	case strings.Contains(lp, "/system/info"):
		return "server-info"
	case strings.Contains(lp, "/items"):
		return "library"
	case strings.HasSuffix(lp, ".jpg") || strings.HasSuffix(lp, ".jpeg") || strings.HasSuffix(lp, ".png") || strings.HasSuffix(lp, ".webp") || strings.Contains(lp, "/images/"):
		return "image"
	}
	return "other"
}

func compactRange(h string) string {
	h = strings.TrimSpace(h)
	if len(h) > 64 {
		return h[:64]
	}
	return h
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/__embybond/status":
		s.handleStatus(w, r)
	case r.URL.Path == "/__embybond/stats/reset":
		s.handleStatsReset(w, r)
	case r.URL.Path == "/__embybond/healthz":
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	case r.URL.Path == "/__embybond/control":
		s.handleControl(w, r)
	case r.URL.Path == CacheFeedbackPath:
		s.handleCacheFeedbackV1(w, r)
	case r.URL.Path == CachePairPath:
		s.handleCachePairV1(w, r)
	case strings.HasPrefix(r.URL.Path, "/__embybond/media/"):
		s.handleMedia(w, r)
	default:
		s.rp.ServeHTTP(w, r)
	}
}

func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.handle) }

func (s *Server) createMapping(loc *url.URL, clientIP string, hints ...MediaHint) string {
	var hint MediaHint
	if len(hints) > 0 {
		hint = hints[0]
	}
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	id := base64.RawURLEncoding.EncodeToString(raw[:])
	now := time.Now()
	exp := now.Add(s.cfg.MappingTTL())
	if q := loc.Query(); q.Get("expires") != "" {
		if ts, err := strconv.ParseInt(q.Get("expires"), 10, 64); err == nil && ts > 0 {
			// stop using the mapping slightly before the upstream signature expires
			e := time.Unix(ts, 0).Add(-15 * time.Second)
			if e.Before(exp) {
				exp = e
			}
		}
	}
	u := *loc
	m := &mapping{id: id, createdAt: now, expiresAt: exp, clientIP: clientIP, baseURL: &u, curURL: &u, hint: hint}
	s.mapMu.Lock()
	defer s.mapMu.Unlock()
	// evict expired
	if len(s.mappings) >= s.cfg.MaxMappings {
		kept := s.mappingOrder[:0]
		for _, old := range s.mappingOrder {
			om := s.mappings[old]
			if om == nil || now.After(om.expiresAt) {
				delete(s.mappings, old)
			} else {
				kept = append(kept, old)
			}
		}
		s.mappingOrder = kept
	}
	for len(s.mappings) >= s.cfg.MaxMappings && len(s.mappingOrder) > 0 {
		old := s.mappingOrder[0]
		s.mappingOrder = s.mappingOrder[1:]
		delete(s.mappings, old)
	}
	s.mappings[id] = m
	s.mappingOrder = append(s.mappingOrder, id)
	return id
}

func (s *Server) getMapping(id string) *mapping {
	s.mapMu.Lock()
	defer s.mapMu.Unlock()
	return s.mappings[id]
}

func (s *Server) deleteMapping(id string) {
	s.mapMu.Lock()
	defer s.mapMu.Unlock()
	delete(s.mappings, id)
	for i, v := range s.mappingOrder {
		if v == id {
			s.mappingOrder = append(s.mappingOrder[:i], s.mappingOrder[i+1:]...)
			break
		}
	}
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/__embybond/media/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	m := s.getMapping(id)
	if m == nil {
		http.NotFound(w, r)
		return
	}
	clientIP := remoteIP(r.RemoteAddr)
	if m.clientIP != "" && clientIP != m.clientIP {
		s.events.add(Event{Kind: "media-guard", Method: r.Method, Status: 403, Error: "mapping client mismatch"})
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if time.Now().After(m.expiresAt) {
		s.deleteMapping(id)
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	// A paused Clash binding must not let NEW aggregation sessions route through
	// a missing/wrong P1 exit. Existing active sessions continue undisturbed.
	if blocked, reason := s.clashPauseBlocked(); blocked && s.activeSessionCount() == 0 {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": reason, "code": "clash_paused"})
		s.events.add(Event{Kind: "media-guard", Method: r.Method, Status: http.StatusServiceUnavailable, Error: "new session blocked while Clash P1 unavailable"})
		return
	}
	s.serveMappedMedia(w, r, m)
}

func (s *Server) registerSession(sess *sessionRun) {
	s.sessMu.Lock()
	s.active[sess.id] = sess
	s.sessMu.Unlock()
}

func (s *Server) finishSession(sess *sessionRun) {
	sum := sess.snapshot()
	s.sessMu.Lock()
	delete(s.active, sess.id)
	s.recent = append(s.recent, sum)
	if len(s.recent) > 20 {
		s.recent = s.recent[len(s.recent)-20:]
	}
	s.sessMu.Unlock()
	if s.history != nil {
		s.history.record(s, sum)
	}
}

type StatusResponse struct {
	Service                  string              `json:"service"`
	Version                  string              `json:"version"`
	CoreVersion              string              `json:"core_version"`
	GitCommit                string              `json:"git_commit"`
	CacheFeedbackProtocolMin int                 `json:"cache_feedback_protocol_min"`
	CacheFeedbackProtocolMax int                 `json:"cache_feedback_protocol_max"`
	CacheFeedback            CacheFeedbackStatus `json:"cache_feedback"`
	Time                     string              `json:"time"`
	Mode                     string              `json:"mode"`
	SchedulerMode            string              `json:"scheduler_mode"`
	Aggregate                bool                `json:"aggregate"`
	Listen                   string              `json:"listen"`
	OriginHost               string              `json:"origin_host"`
	ChunkSizeKB              int                 `json:"chunk_size_kb"`
	WindowMB                 int                 `json:"window_mb"`
	GlobalBufferMB           int                 `json:"global_buffer_mb"`
	MaxActiveSessions        int                 `json:"max_active_sessions"`
	ExitConcurrency          int                 `json:"exit_concurrency"`
	Buffer                   BufferStats         `json:"buffer"`
	Mappings                 int                 `json:"mappings"`
	Exits                    []ExitSnapshot      `json:"exits"`
	Traffic                  TrafficSnapshot     `json:"traffic"`
	ActiveSessions           []SessionSummary    `json:"active_sessions"`
	RecentSessions           []SessionSummary    `json:"recent_sessions"`
	RecentEvents             []Event             `json:"recent_events"`
	Runtime                  RuntimeStats        `json:"runtime"`
	MediaDiagnostics         MediaDiagnostics    `json:"media_diagnostics"`
	Errors                   []string            `json:"errors,omitempty"`
}

func (s *Server) mappingCount() int {
	s.mapMu.Lock()
	defer s.mapMu.Unlock()
	return len(s.mappings)
}

// Status builds a point-in-time snapshot without holding global locks while
// doing per-session snapshots, sorting or JSON encoding. Lock order is always
// mapMu/sessMu independently; per-session locks are only taken after global
// locks have been released.
func (s *Server) enabledExits() []*Exit {
	out := make([]*Exit, 0, len(s.exits))
	for _, e := range s.exits {
		if e.Enabled {
			out = append(out, e)
		}
	}
	return out
}

func (s *Server) Status() StatusResponse {
	enabled := s.enabledExits()
	mode := "passthrough"
	minExits := 1
	if s.cfg.Mode == "" || s.cfg.Mode == "legacy" {
		minExits = 2
	}
	if s.cfg.Aggregate && len(enabled) >= minExits {
		mode = "aggregate"
	}
	schedMode := s.cfg.Mode
	if schedMode == "" {
		schedMode = "legacy"
	}
	st := StatusResponse{
		Service: "embybond", Version: Version, Time: time.Now().UTC().Format(time.RFC3339Nano),
		CoreVersion: Version, GitCommit: version.Commit,
		CacheFeedbackProtocolMin: CacheFeedbackProtocolMin, CacheFeedbackProtocolMax: CacheFeedbackProtocolMax,
		CacheFeedback: s.cacheFeedbackStatus(),
		Mode:          mode, SchedulerMode: schedMode, Aggregate: s.cfg.Aggregate, Listen: s.cfg.Listen,
		OriginHost: s.cfg.OriginURL.Hostname(), ChunkSizeKB: s.cfg.ChunkSizeKB,
		WindowMB: s.cfg.WindowMB, GlobalBufferMB: s.cfg.GlobalBufferMB,
		MaxActiveSessions: s.cfg.MaxActiveSessions,
		ExitConcurrency:   s.cfg.ExitConcurrency,
		Buffer:            s.bufferStats(),
		Mappings:          s.mappingCount(),
		Traffic:           s.traffic.snapshot(),
		ActiveSessions:    []SessionSummary{},
		RecentSessions:    []SessionSummary{}, RecentEvents: s.events.recent(),
		Runtime:          readRuntimeStats(s.started),
		MediaDiagnostics: s.mediaDiagnostics(),
	}
	for _, e := range s.exits {
		st.Exits = append(st.Exits, e.Snapshot())
	}
	// Copy references under the lock, then snapshot each session unlocked.
	s.sessMu.Lock()
	activeRefs := make([]*sessionRun, 0, len(s.active))
	for _, a := range s.active {
		activeRefs = append(activeRefs, a)
	}
	recentCopy := append([]SessionSummary(nil), s.recent...)
	s.sessMu.Unlock()
	for _, a := range activeRefs {
		st.ActiveSessions = append(st.ActiveSessions, a.snapshot())
	}
	st.RecentSessions = append(st.RecentSessions, recentCopy...)
	return st
}

// isLocalRemote reports whether the request originated on this router/host
// (loopback or one of the local interface addresses). The detailed status
// endpoint is restricted to local callers such as the local admin process;
// LAN clients only get the minimal health endpoint.
func isLocalRemote(addr string) bool {
	ip := net.ParseIP(remoteIP(addr))
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		var local net.IP
		switch v := a.(type) {
		case *net.IPNet:
			local = v.IP
		case *net.IPAddr:
			local = v.IP
		}
		if local != nil && local.Equal(ip) {
			return true
		}
	}
	return false
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalRemote(r.RemoteAddr) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusForbidden)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"error":"detailed status is restricted to local management access"}`))
		}
		return
	}
	st := s.Status()
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		http.Error(w, "status encoding error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(b)
	}
}

func (s *Server) handleStatsReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalRemote(r.RemoteAddr) {
		http.Error(w, "stats reset is restricted to local management access", http.StatusForbidden)
		return
	}
	var req struct {
		Node  string `json:"node"`
		Scope string `json:"scope"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.Scope == "" {
		req.Scope = "session"
	}
	switch req.Scope {
	case "session", "today", "month", "lifetime", "all":
	default:
		http.Error(w, "scope must be session, today, month, lifetime or all", http.StatusBadRequest)
		return
	}
	if req.Node == "" {
		req.Node = "*"
	}
	s.traffic.reset(req.Node, req.Scope)
	_ = s.traffic.flush(true)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(s.traffic.snapshot())
}

// isMappingExpiredError classifies an error value for guard checks.
var errMappingExpired = errors.New("mapping expired")
