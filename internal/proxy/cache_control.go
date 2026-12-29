package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------------------------------------------------------------------------
// EBCache feedback client (v0.5.19 / desktop v1.2.0)
// ---------------------------------------------------------------------------

// CacheFeedback mirrors EBCache's /__ebcache/feedback payload. EBCache only
// reports measured state; all bandwidth target and line scheduling decisions
// remain in EmbyBond's adaptive scheduler.
type CacheFeedback struct {
	// ProtocolVersion/DeviceID/Seq are populated by the cross-device v1
	// endpoint. The loopback EBCache poller leaves them at zero/empty.
	ProtocolVersion int    `json:"protocol_version,omitempty"`
	DeviceID        string `json:"device_id,omitempty"`
	SessionID       string `json:"session_id"`
	MediaSessionID  string `json:"media_session_id"`
	Seq             int64  `json:"seq,omitempty"`

	ContiguousForwardBytes    int64    `json:"contiguous_forward_bytes"`
	CacheCapacityBytes        int64    `json:"cache_capacity_bytes"`
	ForwardHighWatermarkBytes int64    `json:"forward_high_watermark_bytes"`
	ForwardLowWatermarkBytes  int64    `json:"forward_low_watermark_bytes"`
	StarvationCount           int64    `json:"starvation_count"`
	StarvationDurationMS      *int64   `json:"starvation_duration_ms,omitempty"`
	ReconnectCount            int64    `json:"reconnect_count"`
	EstimatedBitrateMbps      *float64 `json:"estimated_bitrate_mbps"`
	PlaybackActive            bool     `json:"playback_active"`
	Paused                    *bool    `json:"paused,omitempty"`
	PlaybackRate              *float64 `json:"playback_rate,omitempty"`
	CacheState                string   `json:"cache_state,omitempty"`
	UpdatedAt                 int64    `json:"updated_at"`
}

type cacheFeedbackStore struct {
	mu        sync.Mutex
	last      CacheFeedback
	received  time.Time
	has       bool
	lastError string
}

func (c *cacheFeedbackStore) set(fb CacheFeedback) {
	c.mu.Lock()
	c.last = fb
	c.received = time.Now()
	c.has = true
	c.lastError = ""
	c.mu.Unlock()
}

func (c *cacheFeedbackStore) setError(err string) {
	c.mu.Lock()
	c.lastError = err
	c.mu.Unlock()
}

// snapshotFor returns valid feedback for the current EmbyBond media mapping.
// Missing, stale or mismatched feedback is rejected so the scheduler can fall
// back to its independent target logic.
func (c *cacheFeedbackStore) snapshotFor(mediaID string, now time.Time) (CacheFeedback, bool, string) {
	if c == nil {
		return CacheFeedback{}, false, "cache_feedback_not_configured"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.has {
		if c.lastError != "" {
			return CacheFeedback{}, false, "cache_feedback_unavailable:" + c.lastError
		}
		return CacheFeedback{}, false, "cache_feedback_missing"
	}
	if now.Sub(c.received) > 3*time.Second {
		// Expiry is based on the router's local monotonic receive timestamp.
		// UpdatedAt is diagnostic metadata only; TV/router wall clocks may differ.
		return CacheFeedback{}, false, "cache_feedback_stale"
	}
	if mediaID == "" || c.last.MediaSessionID == "" || c.last.MediaSessionID != mediaID {
		return CacheFeedback{}, false, "cache_feedback_session_mismatch"
	}
	if c.last.CacheCapacityBytes <= 0 && c.last.ContiguousForwardBytes < 0 {
		return CacheFeedback{}, false, "cache_feedback_invalid"
	}
	return c.last, true, ""
}

func (s *Server) startCacheFeedbackPoller() {
	url := strings.TrimSpace(s.cfg.CacheFeedbackURL)
	if url == "" {
		return
	}
	interval := time.Duration(s.cfg.CacheFeedbackIntervalMS) * time.Millisecond
	if interval < 200*time.Millisecond {
		interval = time.Second
	}
	// Dedicated loopback-only client: never inherits system proxy settings, and
	// the single sequential loop prevents overlapping polls.
	tr := &http.Transport{Proxy: nil, MaxIdleConns: 2, MaxIdleConnsPerHost: 2, IdleConnTimeout: 60 * time.Second}
	client := &http.Client{Transport: tr, Timeout: 500 * time.Millisecond}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		defer tr.CloseIdleConnections()
		fetch := func() {
			req, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil {
				s.cacheFB.setError("invalid_url")
				return
			}
			resp, err := client.Do(req)
			if err != nil {
				s.cacheFB.setError("request_failed")
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
				s.cacheFB.setError("http_status")
				return
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			if err != nil {
				s.cacheFB.setError("read_failed")
				return
			}
			var fb CacheFeedback
			if err := json.Unmarshal(body, &fb); err != nil {
				s.cacheFB.setError("decode_failed")
				return
			}
			s.cacheFB.set(fb)
		}
		fetch()
		for {
			select {
			case <-s.statsStop:
				return
			case <-t.C:
				fetch()
			}
		}
	}()
}

// ---------------------------------------------------------------------------
// Short-lived media consistency verification cache (v0.5.19)
// ---------------------------------------------------------------------------

const (
	verifyCacheTTL      = 5 * time.Minute
	verifyMismatchTTL   = 60 * time.Second
	verifySamplesTTL    = 5 * time.Minute
	verifyCacheMaxItems = 256
	verifySamplesMax    = 128
)

type verifyCacheEntry struct {
	out verifyOutcome
	at  time.Time
}

type verifySamplesEntry struct {
	samples [][32]byte
	at      time.Time
}

type verifyWait struct {
	done chan struct{}
}

type verifyResultCache struct {
	mu      sync.Mutex
	entries map[string]verifyCacheEntry
	order   []string
	flights map[string]*verifyWait
	samples map[string]verifySamplesEntry
	sOrder  []string
}

func newVerifyResultCache() *verifyResultCache {
	return &verifyResultCache{
		entries: map[string]verifyCacheEntry{},
		flights: map[string]*verifyWait{},
		samples: map[string]verifySamplesEntry{},
	}
}

func (c *verifyResultCache) get(key string, now time.Time) (verifyOutcome, bool) {
	if c == nil || key == "" {
		return verifyOutcome{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return verifyOutcome{}, false
	}
	ttl := verifyCacheTTL
	if e.out.mismatch {
		ttl = verifyMismatchTTL
	}
	if now.Sub(e.at) > ttl {
		delete(c.entries, key)
		return verifyOutcome{}, false
	}
	out := e.out
	out.at = e.at
	out.cached = true
	return out, true
}

func (c *verifyResultCache) put(key string, out verifyOutcome, now time.Time) {
	if c == nil || key == "" || out.canceled {
		return
	}
	// Only conclusive results are reusable; transient probe/sample failures
	// must retry immediately.
	if !out.ok && !out.mismatch {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists {
		c.order = append(c.order, key)
	}
	c.entries[key] = verifyCacheEntry{out: out, at: now}
	for len(c.order) > verifyCacheMaxItems && len(c.order) > 0 {
		old := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, old)
	}
}

// begin registers the caller as leader for key, or returns a wait channel for
// an already running identical verification.
func (c *verifyResultCache) begin(key string) (leader bool, wait *verifyWait) {
	if c == nil || key == "" {
		return true, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if w, ok := c.flights[key]; ok {
		return false, w
	}
	w := &verifyWait{done: make(chan struct{})}
	c.flights[key] = w
	return true, w
}

func (c *verifyResultCache) finish(key string, w *verifyWait) {
	if c == nil || key == "" || w == nil {
		return
	}
	c.mu.Lock()
	if cur, ok := c.flights[key]; ok && cur == w {
		delete(c.flights, key)
	}
	close(w.done)
	c.mu.Unlock()
}

func (c *verifyResultCache) getSamples(key string, now time.Time) ([][32]byte, bool) {
	if c == nil || key == "" {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.samples[key]
	if !ok {
		return nil, false
	}
	if now.Sub(e.at) > verifySamplesTTL {
		delete(c.samples, key)
		return nil, false
	}
	cp := make([][32]byte, len(e.samples))
	copy(cp, e.samples)
	return cp, true
}

func (c *verifyResultCache) putSamples(key string, samples [][32]byte, now time.Time) {
	if c == nil || key == "" || len(samples) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.samples[key]; !exists {
		c.sOrder = append(c.sOrder, key)
	}
	cp := make([][32]byte, len(samples))
	copy(cp, samples)
	c.samples[key] = verifySamplesEntry{samples: cp, at: now}
	for len(c.sOrder) > verifySamplesMax && len(c.sOrder) > 0 {
		old := c.sOrder[0]
		c.sOrder = c.sOrder[1:]
		delete(c.samples, old)
	}
}

func (c *verifyResultCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries = map[string]verifyCacheEntry{}
	c.order = nil
	c.samples = map[string]verifySamplesEntry{}
	c.sOrder = nil
	c.mu.Unlock()
}

func formatInt64(v int64) string { return strconv.FormatInt(v, 10) }

func hashShort(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func verifyEntityCore(m *mapping, total int64) string {
	if m == nil {
		return ""
	}
	u := m.baseURLSnapshot()
	if u == nil || u.Path == "" || total <= 0 {
		return ""
	}
	// Include the normalized origin identity (scheme + lowercase host + port)
	// and the exact case-sensitive media path (no query strings, which may
	// contain rotating tokens) plus the verified total length.
	host := strings.ToLower(u.Hostname())
	if p := u.Port(); p != "" {
		host += ":" + p
	}
	path := u.EscapedPath()
	if path == "" {
		path = u.Path
	}
	return hashShort("entity", strings.ToLower(u.Scheme), host, path, formatInt64(total))
}

func isStrongValidatorETag(etag string) bool {
	t := strings.TrimSpace(etag)
	if t == "" {
		return false
	}
	if len(t) >= 2 && strings.EqualFold(t[:2], "W/") {
		return false
	}
	return true
}

func samplesHash(samples [][32]byte) string {
	if len(samples) == 0 {
		return ""
	}
	h := sha256.New()
	for _, s := range samples {
		h.Write(s[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func verifyExitIdentity(e *Exit) string {
	if e == nil {
		return ""
	}
	return e.ID + "|" + e.Name + "|" + e.Socks
}

func verifyFeatureKey(meta *mediaMeta, entityCore string) string {
	if meta == nil || entityCore == "" {
		return ""
	}
	// Only a strong ETag counts as reliable validator evidence. Weak ETags
	// (W/"...") and Last-Modified alone are not sufficient for reuse; without a
	// strong ETag the sampled content hash is required.
	if isStrongValidatorETag(meta.etag) {
		return hashShort("features", entityCore, "strong-etag", strings.TrimSpace(meta.etag), formatInt64(meta.total))
	}
	if len(meta.baseSamples) > 0 {
		return hashShort("features", entityCore, "samples", samplesHash(meta.baseSamples), formatInt64(meta.total))
	}
	return ""
}

// verifySamplesKeyFor returns the cross-mapping content-sample cache key. It
// requires a strong ETag as reliable entity continuity evidence; weak ETags or
// path+length alone must not reuse sampled hashes across mappings.
func verifySamplesKeyFor(m *mapping, meta *mediaMeta) string {
	if m == nil || meta == nil || !isStrongValidatorETag(meta.etag) {
		return ""
	}
	entityCore := verifyEntityCore(m, meta.total)
	if entityCore == "" {
		return ""
	}
	return hashShort("samples", entityCore, "strong-etag", strings.TrimSpace(meta.etag), formatInt64(meta.total))
}

func (s *Server) verifyCacheKeyFor(m *mapping, meta *mediaMeta, e *Exit) string {
	if m == nil || meta == nil || e == nil {
		return ""
	}
	entityCore := verifyEntityCore(m, meta.total)
	if entityCore == "" {
		return ""
	}
	features := verifyFeatureKey(meta, entityCore)
	if features == "" {
		return ""
	}
	gen := uint64(0)
	if s != nil {
		gen = s.currentVerificationGeneration.Load()
	}
	return hashShort("verify", features, verifyExitIdentity(e), strconv.FormatUint(gen, 10))
}

// markExitVerifiedLocked is the shared bookkeeping when a cached or fresh
// verification succeeds: it records the mapping-level timestamp and makes the
// exit eligible for aggregation.
func (s *Server) markExitVerified(m *mapping, e *Exit, at time.Time, msg string) {
	s.markExitVerifiedGen(m, e, at, msg, 0, "")
}

func (s *Server) markExitVerifiedGen(m *mapping, e *Exit, at time.Time, msg string, gen uint64, featureKey string) {
	if m == nil || e == nil {
		return
	}
	current := s.currentVerificationGeneration.Load()
	if gen != 0 && current != gen {
		return
	}
	if gen == 0 {
		gen = current
	}
	m.verifyMu.Lock()
	if m.verifiedExits == nil {
		m.verifiedExits = map[string]time.Time{}
	}
	if m.verifyFeatures == nil && featureKey != "" {
		m.verifyFeatures = map[string]string{}
	}
	m.verifiedExits[e.Name] = at
	if featureKey != "" {
		m.verifyFeatures[e.Name] = featureKey
	}
	if m.verifyResults != nil {
		m.verifyResults[e.Name] = verifyOutcome{ok: true, at: at, featureKey: featureKey, generation: gen}
	}
	m.verifyMu.Unlock()
	m.probeMu.Lock()
	found := false
	for _, a := range m.active {
		if a == e {
			found = true
			break
		}
	}
	if !found {
		m.active = append(m.active, e)
	}
	m.probeMu.Unlock()
	if msg != "" {
		s.events.add(Event{Kind: "probe", Exit: e.Name, Status: http.StatusPartialContent, Msg: msg, Bytes: 1})
	}
}

// invalidateVerifications drops all short-term verification evidence and
// mapping-level verified sets. Called when Clash node bindings actually change.
func (s *Server) invalidateVerifications() {
	// Advance the binding generation FIRST so any in-flight verification that
	// finishes later cannot write back results into the new generation.
	s.currentVerificationGeneration.Add(1)
	if s.verifyCache != nil {
		s.verifyCache.clear()
	}
	s.mapMu.Lock()
	maps := make([]*mapping, 0, len(s.mappings))
	for _, m := range s.mappings {
		maps = append(maps, m)
	}
	s.mapMu.Unlock()
	for _, m := range maps {
		m.verifyMu.Lock()
		m.verifiedExits = map[string]time.Time{}
		m.verifyFeatures = map[string]string{}
		m.verifyResults = map[string]verifyOutcome{}
		m.verifyMu.Unlock()
		m.probeMu.Lock()
		if len(m.active) > 1 {
			m.active = m.active[:1]
		}
		m.probeMu.Unlock()
	}
}

// ---------------------------------------------------------------------------
// Local control endpoint: Clash P1 pause guard + verification invalidation
// ---------------------------------------------------------------------------

type controlState struct {
	clashPaused atomic.Bool
	reason      atomic.Value // string
}

func (s *Server) handleControl(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isLocalRemote(r.RemoteAddr) {
		http.Error(w, "local management endpoint is loopback-only", http.StatusForbidden)
		return
	}
	var req struct {
		ClashPaused            *bool  `json:"clash_paused"`
		Reason                 string `json:"reason"`
		InvalidateVerification bool   `json:"invalidate_verification"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.ClashPaused != nil {
		s.control.clashPaused.Store(*req.ClashPaused)
		if req.Reason != "" {
			s.control.reason.Store(req.Reason)
		} else if !*req.ClashPaused {
			s.control.reason.Store("")
		}
	}
	if req.InvalidateVerification {
		s.invalidateVerifications()
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":                 true,
		"clash_paused":       s.control.clashPaused.Load(),
		"verification_clear": req.InvalidateVerification,
	})
}

func (s *Server) clashPauseBlocked() (bool, string) {
	if s.control == nil || !s.control.clashPaused.Load() {
		return false, ""
	}
	reason, _ := s.control.reason.Load().(string)
	if reason == "" {
		reason = "Clash 出口暂不可用，已阻止新聚合会话"
	}
	return true, reason
}

func (s *Server) activeSessionCount() int {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	return len(s.active)
}

var errClashPaused = errors.New("clash exit paused; new sessions blocked")
