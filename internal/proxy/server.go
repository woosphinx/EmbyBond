package proxy

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"embybond/internal/config"
)

const Version = "0.1.0"

type ctxKey int

const ctxReqInfo ctxKey = 1

type reqInfo struct {
	localAuth string
	clientIP  string
	start     time.Time
	method    string
	path      string
	rangeReq  string
}

type mediaMeta struct {
	total        int64
	contentType  string
	acceptRanges string
	etag         string
	lastModified string
	encoding     string
	probedAt     time.Time
}

type mapping struct {
	id        string
	createdAt time.Time
	expiresAt time.Time
	clientIP  string

	urlMu  sync.Mutex
	baseURL *url.URL
	curURL  *url.URL

	probeMu sync.Mutex
	meta    *mediaMeta
	active  []*Exit
}

func (m *mapping) currentURL() *url.URL {
	m.urlMu.Lock()
	defer m.urlMu.Unlock()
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

	apiTransport *http.Transport
	apiClient    *http.Client
	rp           *httputil.ReverseProxy

	events *eventRing

	mapMu        sync.Mutex
	mappings     map[string]*mapping
	mappingOrder []string

	sessMu sync.Mutex
	active map[string]*sessionRun
	recent []SessionSummary

	bufPool sync.Pool
}

func NewServer(cfg *config.Config) (*Server, error) {
	cfg.Finalize()
	s := &Server{
		cfg:      cfg,
		started:  time.Now(),
		mappings: map[string]*mapping{},
		active:   map[string]*sessionRun{},
		events:   newEventRing(200, true),
	}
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
			case "probe", "media-route", "media-abort", "media-complete", "media-passthrough", "media-guard":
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
		s.exits = append(s.exits, NewExit(ec, cfg.TLSInsecureSkipVerify))
	}
	apiDial := socks5DialContext(cfg.APIExit, 8*time.Second)
	s.apiTransport = newHTTPTransport(apiDial, cfg.TLSInsecureSkipVerify)
	s.apiClient = &http.Client{
		Transport: s.apiTransport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	s.rp = s.buildAPIProxy()
	return s, nil
}

func (s *Server) Close() {
	for _, e := range s.exits {
		e.CloseIdle()
	}
	s.apiTransport.CloseIdleConnections()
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
		}
		origDirector(out)
		out.Host = target.Host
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
		out.Header.Del("X-Forwarded-Host")
		out.Header.Del("X-Forwarded-For")
		out.Header.Del("X-Real-IP")
		*out = *out.WithContext(context.WithValue(out.Context(), ctxReqInfo, info))
	}
	rp.Transport = s.apiTransport
	rp.FlushInterval = 100 * time.Millisecond
	rp.ModifyResponse = func(resp *http.Response) error {
		info, _ := resp.Request.Context().Value(ctxReqInfo).(reqInfo)
		ev := Event{
			Kind: "api", Method: info.method, Category: category(info.path),
			Status: resp.StatusCode, ContentRange: resp.Header.Get("Content-Range"),
			MS: time.Since(info.start).Milliseconds(),
		}
		if info.rangeReq != "" {
			ev.Range = compactRange(info.rangeReq)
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
					id := s.createMapping(lu, info.clientIP)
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
	case r.URL.Path == "/__embybond/healthz":
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	case strings.HasPrefix(r.URL.Path, "/__embybond/media/"):
		s.handleMedia(w, r)
	default:
		s.rp.ServeHTTP(w, r)
	}
}

func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.handle) }

func (s *Server) createMapping(loc *url.URL, clientIP string) string {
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
	m := &mapping{id: id, createdAt: now, expiresAt: exp, clientIP: clientIP, baseURL: &u, curURL: &u}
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
}

type StatusResponse struct {
	Service        string           `json:"service"`
	Version        string           `json:"version"`
	Time           string           `json:"time"`
	Mode           string           `json:"mode"`
	Aggregate      bool             `json:"aggregate"`
	Listen         string           `json:"listen"`
	OriginHost     string           `json:"origin_host"`
	ChunkSizeKB    int              `json:"chunk_size_kb"`
	WindowMB       int              `json:"window_mb"`
	ExitConcurrency int             `json:"exit_concurrency"`
	Mappings       int              `json:"mappings"`
	Exits          []ExitSnapshot   `json:"exits"`
	ActiveSessions []SessionSummary `json:"active_sessions"`
	RecentSessions []SessionSummary `json:"recent_sessions"`
	RecentEvents   []Event          `json:"recent_events"`
	Runtime        RuntimeStats     `json:"runtime"`
	Errors         []string         `json:"errors,omitempty"`
}

func (s *Server) Status() StatusResponse {
	mode := "passthrough"
	if s.cfg.Aggregate && len(s.exits) >= 2 {
		mode = "aggregate"
	}
	st := StatusResponse{
		Service: "embybond", Version: Version, Time: time.Now().UTC().Format(time.RFC3339Nano),
		Mode: mode, Aggregate: s.cfg.Aggregate, Listen: s.cfg.Listen,
		OriginHost: s.cfg.OriginURL.Hostname(), ChunkSizeKB: s.cfg.ChunkSizeKB,
		WindowMB: s.cfg.WindowMB, ExitConcurrency: s.cfg.ExitConcurrency,
		Mappings: len(s.mappings), ActiveSessions: []SessionSummary{},
		RecentSessions: []SessionSummary{}, RecentEvents: s.events.recent(),
		Runtime: readRuntimeStats(s.started),
	}
	for _, e := range s.exits {
		st.Exits = append(st.Exits, e.Snapshot())
	}
	s.sessMu.Lock()
	for _, a := range s.active {
		st.ActiveSessions = append(st.ActiveSessions, a.snapshot())
	}
	st.RecentSessions = append(st.RecentSessions, s.recent...)
	s.sessMu.Unlock()
	return st
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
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

// isMappingExpiredError classifies an error value for guard checks.
var errMappingExpired = errors.New("mapping expired")
