package proxy

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"embybond/internal/config"
)

// Cache Feedback Protocol v1 constants. Core version and protocol version are
// managed independently; supported protocol range is exposed in /status.
const (
	CacheFeedbackPath         = "/__embybond/cache-feedback/v1"
	CachePairPath             = "/__embybond/cache-pair/v1"
	CacheFeedbackProtocolMin  = 1
	CacheFeedbackProtocolMax  = 1
	cacheFeedbackTTL          = 3 * time.Second
	cacheFeedbackBodyHardMax  = 128 << 10
	cacheFeedbackDefaultLimit = 8
)

// CacheFeedbackV1 is the wire format accepted from an Android TV EBCache
// instance. It reports measured cache state only; it never starts/stops exits.
type CacheFeedbackV1 struct {
	ProtocolVersion           int      `json:"protocol_version"`
	DeviceID                  string   `json:"device_id"`
	SessionID                 string   `json:"session_id"`
	MediaSessionID            string   `json:"media_session_id"`
	Seq                       int64    `json:"seq"`
	ContiguousForwardBytes    int64    `json:"contiguous_forward_bytes"`
	CacheCapacityBytes        int64    `json:"cache_capacity_bytes"`
	ForwardHighWatermarkBytes int64    `json:"forward_high_watermark_bytes"`
	ForwardLowWatermarkBytes  int64    `json:"forward_low_watermark_bytes"`
	EstimatedBitrateMbps      *float64 `json:"estimated_bitrate_mbps"`
	PlaybackRate              *float64 `json:"playback_rate"`
	PlaybackActive            bool     `json:"playback_active"`
	Paused                    *bool    `json:"paused"`
	CacheState                string   `json:"cache_state"`
	StarvationCount           int64    `json:"starvation_count"`
	StarvationDurationMS      *int64   `json:"starvation_duration_ms"`
	ReconnectCount            int64    `json:"reconnect_count"`
	UpdatedAt                 int64    `json:"updated_at"`
}

func (p *CacheFeedbackV1) toCacheFeedback() CacheFeedback {
	if p == nil {
		return CacheFeedback{}
	}
	return CacheFeedback{
		ProtocolVersion:           p.ProtocolVersion,
		DeviceID:                  p.DeviceID,
		SessionID:                 p.SessionID,
		MediaSessionID:            p.MediaSessionID,
		Seq:                       p.Seq,
		ContiguousForwardBytes:    p.ContiguousForwardBytes,
		CacheCapacityBytes:        p.CacheCapacityBytes,
		ForwardHighWatermarkBytes: p.ForwardHighWatermarkBytes,
		ForwardLowWatermarkBytes:  p.ForwardLowWatermarkBytes,
		StarvationCount:           p.StarvationCount,
		StarvationDurationMS:      p.StarvationDurationMS,
		ReconnectCount:            p.ReconnectCount,
		EstimatedBitrateMbps:      p.EstimatedBitrateMbps,
		PlaybackActive:            p.PlaybackActive,
		Paused:                    p.Paused,
		PlaybackRate:              p.PlaybackRate,
		CacheState:                p.CacheState,
		UpdatedAt:                 p.UpdatedAt,
	}
}

func validFeedbackToken(v string, max int) bool {
	if v == "" || len(v) > max {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.', r == ':':
		default:
			return false
		}
	}
	return true
}

type feedbackRequestError struct {
	status int
	code   string
	msg    string
}

func (e *feedbackRequestError) Error() string { return e.code + ": " + e.msg }

func validateCacheFeedbackV1(p *CacheFeedbackV1) *feedbackRequestError {
	if p == nil {
		return &feedbackRequestError{http.StatusBadRequest, "invalid_payload", "empty feedback"}
	}
	if p.ProtocolVersion != CacheFeedbackProtocolMin {
		return &feedbackRequestError{
			http.StatusBadRequest, "unsupported_protocol",
			fmt.Sprintf("protocol_version %d is not supported (supported %d..%d)", p.ProtocolVersion, CacheFeedbackProtocolMin, CacheFeedbackProtocolMax),
		}
	}
	if !validFeedbackToken(p.DeviceID, 128) {
		return &feedbackRequestError{http.StatusBadRequest, "invalid_device_id", "device_id is missing or invalid"}
	}
	if !validFeedbackToken(p.SessionID, 128) {
		return &feedbackRequestError{http.StatusBadRequest, "invalid_session_id", "session_id is missing or invalid"}
	}
	if !validFeedbackToken(p.MediaSessionID, 128) {
		return &feedbackRequestError{http.StatusBadRequest, "invalid_media_session_id", "media_session_id is missing or invalid"}
	}
	if p.Seq <= 0 {
		return &feedbackRequestError{http.StatusBadRequest, "invalid_seq", "seq must be a positive integer"}
	}
	if p.ContiguousForwardBytes < 0 || p.CacheCapacityBytes <= 0 ||
		p.ForwardHighWatermarkBytes <= 0 || p.ForwardLowWatermarkBytes < 0 ||
		p.ForwardLowWatermarkBytes > p.ForwardHighWatermarkBytes ||
		p.ForwardHighWatermarkBytes > p.CacheCapacityBytes {
		return &feedbackRequestError{http.StatusBadRequest, "invalid_cache_bytes", "cache byte fields are inconsistent"}
	}
	if p.StarvationCount < 0 || p.ReconnectCount < 0 {
		return &feedbackRequestError{http.StatusBadRequest, "invalid_counters", "starvation/reconnect counters must be non-negative"}
	}
	if p.StarvationDurationMS != nil && *p.StarvationDurationMS < 0 {
		return &feedbackRequestError{http.StatusBadRequest, "invalid_starvation_duration", "starvation_duration_ms must be non-negative"}
	}
	if p.EstimatedBitrateMbps != nil {
		v := *p.EstimatedBitrateMbps
		if v != v || v <= 0 || v > 100000 {
			return &feedbackRequestError{http.StatusBadRequest, "invalid_bitrate", "estimated_bitrate_mbps is out of range"}
		}
	}
	if p.PlaybackRate != nil {
		v := *p.PlaybackRate
		if v != v || v < 0.1 || v > 16 {
			return &feedbackRequestError{http.StatusBadRequest, "invalid_playback_rate", "playback_rate is out of range"}
		}
	}
	if len(p.CacheState) > 32 {
		return &feedbackRequestError{http.StatusBadRequest, "invalid_cache_state", "cache_state is too long"}
	}
	for _, r := range p.CacheState {
		if unicode.IsControl(r) {
			return &feedbackRequestError{http.StatusBadRequest, "invalid_cache_state", "cache_state contains control characters"}
		}
	}
	// updated_at is required metadata, but never used for freshness decisions.
	if p.UpdatedAt <= 0 {
		return &feedbackRequestError{http.StatusBadRequest, "invalid_updated_at", "updated_at must be a positive Unix millisecond timestamp"}
	}
	return nil
}

// CachePairV1Request is the pairing handshake implemented by EBCache
// v0.4.x. The pairing code is the router's configured pairing key; a
// successful handshake returns that key as the Bearer token used for
// subsequent feedback requests.
type CachePairV1Request struct {
	ProtocolVersion int    `json:"protocol_version"`
	DeviceID        string `json:"device_id"`
	DeviceName      string `json:"device_name,omitempty"`
	PairingCode     string `json:"pairing_code,omitempty"`
}

type CachePairV1Response struct {
	OK              bool   `json:"ok"`
	ProtocolVersion int    `json:"protocol_version"`
	Token           string `json:"token"`
	Endpoint        string `json:"endpoint"`
}

type cacheFeedbackKey struct {
	DeviceID       string
	SessionID      string
	MediaSessionID string
}

func feedbackKey(p *CacheFeedbackV1) cacheFeedbackKey {
	return cacheFeedbackKey{DeviceID: p.DeviceID, SessionID: p.SessionID, MediaSessionID: p.MediaSessionID}
}

type cacheFeedbackV1Record struct {
	key               cacheFeedbackKey
	feedback          CacheFeedbackV1
	playbackSessionID string
	received          time.Time
}

type cacheFeedbackV1Store struct {
	mu          sync.Mutex
	records     map[cacheFeedbackKey]*cacheFeedbackV1Record
	maxSessions int
	ttl         time.Duration
	now         func() time.Time
	limiter     *feedbackRateLimiter
	pairLimiter *feedbackRateLimiter

	accepted      int64
	rejected      int64
	lastError     string
	lastRejectAt  time.Time
	lastAccepted  time.Time
	lastAcceptedS int64
}

func newCacheFeedbackV1Store(cfg *config.Config) *cacheFeedbackV1Store {
	maxSessions := cacheFeedbackDefaultLimit
	rate := 10
	if cfg != nil {
		if cfg.CacheFeedbackMaxActiveSessions > 0 {
			maxSessions = cfg.CacheFeedbackMaxActiveSessions
		}
		if cfg.CacheFeedbackRateLimitPerSec > 0 {
			rate = cfg.CacheFeedbackRateLimitPerSec
		}
	}
	return &cacheFeedbackV1Store{
		records:     map[cacheFeedbackKey]*cacheFeedbackV1Record{},
		maxSessions: maxSessions,
		ttl:         cacheFeedbackTTL,
		now:         time.Now,
		limiter:     newFeedbackRateLimiter(rate),
		pairLimiter: newFeedbackRateLimiter(5),
	}
}

func (s *cacheFeedbackV1Store) nowTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *cacheFeedbackV1Store) ttlDuration() time.Duration {
	if s != nil && s.ttl > 0 {
		return s.ttl
	}
	return cacheFeedbackTTL
}

var (
	errFeedbackStaleSeq       = errors.New("stale or duplicate sequence")
	errFeedbackTooManySession = errors.New("too many active feedback sessions")
)

// binding returns the playback session currently associated with a cache
// feedback session key, if any.
func (s *cacheFeedbackV1Store) binding(key cacheFeedbackKey) (string, bool) {
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[key]
	if !ok || rec == nil || rec.playbackSessionID == "" {
		return "", false
	}
	return rec.playbackSessionID, true
}

// accept validates sequence monotonicity and session capacity, then stores the
// feedback bound to one concrete active playback session. All operations are
// short in-memory critical sections; this method never touches media I/O.
func (s *cacheFeedbackV1Store) accept(p *CacheFeedbackV1, playbackSessionID string, now time.Time) (int64, error) {
	if s == nil || p == nil || playbackSessionID == "" {
		return 0, errors.New("feedback store unavailable")
	}
	key := feedbackKey(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.records[key]; ok && old != nil {
		if p.Seq <= old.feedback.Seq {
			s.rejected++
			s.lastError = "stale_sequence"
			s.lastRejectAt = now
			return old.feedback.Seq, errFeedbackStaleSeq
		}
	} else {
		s.pruneLocked(now)
		active := 0
		for _, rec := range s.records {
			if rec != nil && now.Sub(rec.received) <= s.ttlDuration() {
				active++
			}
		}
		if active >= s.maxSessions {
			s.rejected++
			s.lastError = "too_many_active_sessions"
			s.lastRejectAt = now
			return 0, errFeedbackTooManySession
		}
	}
	s.records[key] = &cacheFeedbackV1Record{
		key:               key,
		feedback:          *p,
		playbackSessionID: playbackSessionID,
		received:          now,
	}
	s.accepted++
	s.lastAccepted = now
	s.lastAcceptedS = p.Seq
	return p.Seq, nil
}

func (s *cacheFeedbackV1Store) noteReject(code string, now time.Time) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.rejected++
	s.lastError = code
	s.lastRejectAt = now
	s.mu.Unlock()
}

// snapshotForSession returns feedback only when it is bound to this exact
// active playback session and was received within the local monotonic TTL.
func (s *cacheFeedbackV1Store) snapshotForSession(mediaID, playbackSessionID string, now time.Time) (CacheFeedback, bool, string) {
	if s == nil {
		return CacheFeedback{}, false, "cache_feedback_not_configured"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var chosen *cacheFeedbackV1Record
	expired := false
	for _, rec := range s.records {
		if rec == nil || rec.feedback.MediaSessionID != mediaID || rec.playbackSessionID != playbackSessionID {
			continue
		}
		if now.Sub(rec.received) > s.ttlDuration() {
			expired = true
			continue
		}
		if chosen == nil || rec.received.After(chosen.received) {
			chosen = rec
		}
	}
	if chosen != nil {
		fb := chosen.feedback
		return fb.toCacheFeedback(), true, ""
	}
	if expired {
		return CacheFeedback{}, false, "cache_feedback_expired"
	}
	return CacheFeedback{}, false, "cache_feedback_missing"
}

// pruneLocked keeps replay/session records bounded. A modest multiple of the
// active-session limit preserves recent sequence history for idle sessions but
// guarantees router memory cannot grow without bound.
func (s *cacheFeedbackV1Store) pruneLocked(now time.Time) {
	maxRecords := s.maxSessions * 4
	if maxRecords < 32 {
		maxRecords = 32
	}
	if len(s.records) <= maxRecords {
		return
	}
	type candidate struct {
		key cacheFeedbackKey
		at  time.Time
	}
	list := make([]candidate, 0, len(s.records))
	for k, rec := range s.records {
		if rec == nil {
			delete(s.records, k)
			continue
		}
		list = append(list, candidate{key: k, at: rec.received})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].at.Before(list[j].at) })
	for len(s.records) > maxRecords && len(list) > 0 {
		oldest := list[0]
		list = list[1:]
		if rec, ok := s.records[oldest.key]; ok {
			// Never evict a record still inside the active TTL window unless
			// there is no alternative; active count is already capped at
			// maxSessions, so at most maxSessions entries can be protected.
			if rec != nil && now.Sub(rec.received) <= s.ttlDuration() {
				continue
			}
			delete(s.records, oldest.key)
		}
	}
}

type cacheFeedbackV1Status struct {
	Enabled        bool   `json:"enabled"`
	ProtocolMin    int    `json:"protocol_min"`
	ProtocolMax    int    `json:"protocol_max"`
	ActiveSessions int    `json:"active_sessions"`
	Accepted       int64  `json:"accepted"`
	Rejected       int64  `json:"rejected"`
	LastError      string `json:"last_error,omitempty"`
	LastAcceptedAt string `json:"last_accepted_at,omitempty"`
	LastRejectAt   string `json:"last_reject_at,omitempty"`
	TTLMS          int64  `json:"ttl_ms"`
}

func (s *cacheFeedbackV1Store) snapshotStatus(now time.Time) cacheFeedbackV1Status {
	st := cacheFeedbackV1Status{ProtocolMin: CacheFeedbackProtocolMin, ProtocolMax: CacheFeedbackProtocolMax, TTLMS: int64(cacheFeedbackTTL / time.Millisecond)}
	if s == nil {
		return st
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	active := 0
	for _, rec := range s.records {
		if rec != nil && now.Sub(rec.received) <= s.ttlDuration() {
			active++
		}
	}
	st.ActiveSessions = active
	st.Accepted = s.accepted
	st.Rejected = s.rejected
	st.LastError = s.lastError
	if !s.lastAccepted.IsZero() {
		st.LastAcceptedAt = s.lastAccepted.UTC().Format(time.RFC3339Nano)
	}
	if !s.lastRejectAt.IsZero() {
		st.LastRejectAt = s.lastRejectAt.UTC().Format(time.RFC3339Nano)
	}
	return st
}

// feedbackRateLimiter is a tiny bounded per-key one-second window limiter.
// It is used for both source IP and device id keys.
type feedbackRateLimiter struct {
	mu      sync.Mutex
	limit   int
	windows map[string]feedbackWindow
}

type feedbackWindow struct {
	start time.Time
	count int
}

func newFeedbackRateLimiter(limit int) *feedbackRateLimiter {
	if limit < 1 {
		limit = 10
	}
	return &feedbackRateLimiter{limit: limit, windows: map[string]feedbackWindow{}}
}

func (l *feedbackRateLimiter) allow(key string, now time.Time) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.windows) > 256 {
		for k, w := range l.windows {
			if now.Sub(w.start) > 2*time.Second {
				delete(l.windows, k)
			}
		}
		if len(l.windows) > 512 {
			l.windows = map[string]feedbackWindow{}
		}
	}
	w := l.windows[key]
	if w.start.IsZero() || now.Sub(w.start) >= time.Second || now.Before(w.start) {
		w = feedbackWindow{start: now}
	}
	if w.count >= l.limit {
		l.windows[key] = w
		return false
	}
	w.count++
	l.windows[key] = w
	return true
}

func isLoopbackRemote(addr string) bool {
	ip := net.ParseIP(remoteIP(addr))
	return ip != nil && ip.IsLoopback()
}

func (s *Server) cacheFeedbackSourceAllowed(addr string) bool {
	ip := net.ParseIP(remoteIP(addr))
	if ip == nil {
		return false
	}
	if len(s.cfg.CacheFeedbackAllowedCIDRs) == 0 {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	for _, raw := range s.cfg.CacheFeedbackAllowedCIDRs {
		_, n, err := net.ParseCIDR(raw)
		if err == nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *Server) cachePairingKeyMatches(got string) bool {
	if s == nil || s.cfg == nil {
		return false
	}
	key := strings.TrimSpace(s.cfg.CacheFeedbackPairingKey)
	got = strings.TrimSpace(got)
	if key == "" || got == "" {
		return false
	}
	wantHash := sha256.Sum256([]byte(key))
	gotHash := sha256.Sum256([]byte(got))
	return subtle.ConstantTimeCompare(wantHash[:], gotHash[:]) == 1
}

func (s *Server) authorizeCacheFeedback(r *http.Request) bool {
	if r == nil {
		return false
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	const prefix = "Bearer "
	if len(auth) <= len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return false
	}
	return s.cachePairingKeyMatches(auth[len(prefix):])
}

// activeFeedbackSessionByID validates map membership under sessMu. Session
// identity fields are immutable after registerSession and are never read under
// the session's hot media mutex, so feedback handling cannot contend with
// chunk delivery/write accounting.
func (s *Server) activeFeedbackSessionByID(id, mediaID string) *sessionRun {
	if s == nil || id == "" {
		return nil
	}
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	for _, sess := range s.active {
		if sess != nil && sess.id == id && sess.mediaSessionID == mediaID {
			return sess
		}
	}
	return nil
}

func (s *Server) selectActiveFeedbackSession(mediaID, clientIP string) *sessionRun {
	if s == nil || mediaID == "" {
		return nil
	}
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	var best *sessionRun
	var bestStarted time.Time
	bestIPMatch := false
	for _, sess := range s.active {
		if sess == nil || sess.id == "" || sess.mediaSessionID != mediaID {
			continue
		}
		ipMatch := sess.clientIP != "" && clientIP != "" && sess.clientIP == clientIP
		better := false
		if best == nil {
			better = true
		} else if ipMatch != bestIPMatch {
			better = ipMatch
		} else if sess.started.After(bestStarted) {
			better = true
		}
		if better {
			best, bestStarted, bestIPMatch = sess, sess.started, ipMatch
		}
	}
	return best
}

func writeFeedbackJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeFeedbackError(w http.ResponseWriter, status int, code, msg string) {
	writeFeedbackJSON(w, status, map[string]any{
		"ok":               false,
		"code":             code,
		"error":            msg,
		"protocol_version": CacheFeedbackProtocolMin,
	})
}

func (s *Server) handleCacheFeedbackV1(w http.ResponseWriter, r *http.Request) {
	if s == nil || s.cfg == nil || !s.cfg.CacheFeedbackServerEnabled {
		writeFeedbackError(w, http.StatusNotFound, "cache_feedback_disabled", "cross-device cache feedback is disabled")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeFeedbackError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use POST")
		return
	}
	store := s.crossFeedback
	if store == nil {
		writeFeedbackError(w, http.StatusServiceUnavailable, "feedback_unavailable", "feedback store unavailable")
		return
	}
	now := store.nowTime()
	if !s.cacheFeedbackSourceAllowed(r.RemoteAddr) {
		store.noteReject("source_not_allowed", now)
		writeFeedbackError(w, http.StatusForbidden, "source_not_allowed", "source address is not allowed")
		return
	}
	// Authenticated secure transport is mandatory for cross-device clients.
	// Loopback is allowed for local diagnostics/tests; LAN cleartext is refused
	// unless the operator explicitly enables the EBCache Android compatibility
	// mode, which still requires source allowlisting and the Bearer key.
	if r.TLS == nil && !isLoopbackRemote(r.RemoteAddr) && !s.cfg.CacheFeedbackLanHTTPCompat {
		writeFeedbackError(w, http.StatusUpgradeRequired, "tls_required", "cache feedback requires HTTPS on the dedicated listener")
		return
	}
	clientIP := remoteIP(r.RemoteAddr)
	if !store.limiter.allow("ip:"+clientIP, now) {
		store.noteReject("rate_limited", now)
		writeFeedbackError(w, http.StatusTooManyRequests, "rate_limited", "too many feedback requests")
		return
	}
	if !s.authorizeCacheFeedback(r) {
		store.noteReject("unauthorized", now)
		writeFeedbackError(w, http.StatusUnauthorized, "unauthorized", "invalid pairing credential")
		return
	}
	limit := s.cfg.CacheFeedbackMaxBodyBytes
	if limit <= 0 || limit > cacheFeedbackBodyHardMax {
		limit = 16 << 10
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		store.noteReject("read_failed", now)
		writeFeedbackError(w, http.StatusBadRequest, "read_failed", "could not read request body")
		return
	}
	if int64(len(body)) > limit {
		store.noteReject("body_too_large", now)
		writeFeedbackError(w, http.StatusRequestEntityTooLarge, "body_too_large", "feedback body exceeds configured limit")
		return
	}
	var payload CacheFeedbackV1
	if err := json.Unmarshal(body, &payload); err != nil {
		store.noteReject("invalid_json", now)
		writeFeedbackError(w, http.StatusBadRequest, "invalid_json", "request body is not valid JSON")
		return
	}
	if verr := validateCacheFeedbackV1(&payload); verr != nil {
		store.noteReject(verr.code, now)
		writeFeedbackError(w, verr.status, verr.code, verr.msg)
		return
	}
	if !store.limiter.allow("device:"+payload.DeviceID, now) {
		store.noteReject("rate_limited", now)
		writeFeedbackError(w, http.StatusTooManyRequests, "rate_limited", "device feedback rate exceeded")
		return
	}
	key := feedbackKey(&payload)
	sess := s.activeFeedbackSessionByIDByKey(store, key, payload.MediaSessionID)
	if sess == nil {
		sess = s.selectActiveFeedbackSession(payload.MediaSessionID, clientIP)
	}
	if sess == nil {
		store.noteReject("playback_session_mismatch", now)
		writeFeedbackError(w, http.StatusConflict, "playback_session_mismatch", "feedback does not match an active playback session")
		return
	}
	sid := sess.id
	if _, err := store.accept(&payload, sid, now); err != nil {
		switch {
		case errors.Is(err, errFeedbackStaleSeq):
			writeFeedbackError(w, http.StatusConflict, "stale_sequence", "sequence number was already received for this session")
		case errors.Is(err, errFeedbackTooManySession):
			writeFeedbackError(w, http.StatusTooManyRequests, "too_many_active_sessions", "active feedback session limit reached")
		default:
			writeFeedbackError(w, http.StatusServiceUnavailable, "feedback_unavailable", "feedback could not be accepted")
		}
		return
	}
	if s.events != nil {
		s.events.add(Event{Kind: "cache-feedback", Method: http.MethodPost, Status: http.StatusOK, Session: sid, Msg: fmt.Sprintf("accepted seq=%d protocol=v%d", payload.Seq, payload.ProtocolVersion)})
	}
	writeFeedbackJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"protocol_version": CacheFeedbackProtocolMin,
		"accepted_seq":     payload.Seq,
		"ttl_ms":           int64(store.ttlDuration() / time.Millisecond),
	})
}

func (s *Server) activeFeedbackSessionByIDByKey(store *cacheFeedbackV1Store, key cacheFeedbackKey, mediaID string) *sessionRun {
	if store == nil {
		return nil
	}
	if sid, ok := store.binding(key); ok {
		return s.activeFeedbackSessionByID(sid, mediaID)
	}
	return nil
}

// handleCachePairV1 implements the optional pairing handshake expected by
// EBCache v0.4.x. It returns the configured pairing key as the Bearer token
// only after the client proves knowledge of the pairing code. The endpoint is
// subject to the same CIDR allowlist and rate limiting as feedback, and never
// logs the pairing code or returned token.
func (s *Server) handleCachePairV1(w http.ResponseWriter, r *http.Request) {
	if s == nil || s.cfg == nil || !s.cfg.CacheFeedbackServerEnabled {
		writeFeedbackError(w, http.StatusNotFound, "cache_feedback_disabled", "cross-device cache feedback is disabled")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeFeedbackError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use POST")
		return
	}
	store := s.crossFeedback
	if store == nil {
		writeFeedbackError(w, http.StatusServiceUnavailable, "feedback_unavailable", "feedback store unavailable")
		return
	}
	now := store.nowTime()
	if !s.cacheFeedbackSourceAllowed(r.RemoteAddr) {
		store.noteReject("pair_source_not_allowed", now)
		writeFeedbackError(w, http.StatusForbidden, "source_not_allowed", "source address is not allowed")
		return
	}
	if r.TLS == nil && !isLoopbackRemote(r.RemoteAddr) && !s.cfg.CacheFeedbackLanHTTPCompat {
		writeFeedbackError(w, http.StatusUpgradeRequired, "tls_required", "cache pairing requires HTTPS on the dedicated listener")
		return
	}
	clientIP := remoteIP(r.RemoteAddr)
	if store.pairLimiter != nil && !store.pairLimiter.allow("pair-ip:"+clientIP, now) {
		store.noteReject("pair_rate_limited", now)
		writeFeedbackError(w, http.StatusTooManyRequests, "rate_limited", "too many pairing attempts")
		return
	}
	limit := s.cfg.CacheFeedbackMaxBodyBytes
	if limit <= 0 || limit > cacheFeedbackBodyHardMax {
		limit = 4 << 10
	}
	if limit > 4<<10 {
		limit = 4 << 10
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		store.noteReject("pair_read_failed", now)
		writeFeedbackError(w, http.StatusBadRequest, "read_failed", "could not read request body")
		return
	}
	if int64(len(body)) > limit {
		store.noteReject("pair_body_too_large", now)
		writeFeedbackError(w, http.StatusRequestEntityTooLarge, "body_too_large", "pairing body exceeds limit")
		return
	}
	var payload CachePairV1Request
	if err := json.Unmarshal(body, &payload); err != nil {
		store.noteReject("pair_invalid_json", now)
		writeFeedbackError(w, http.StatusBadRequest, "invalid_json", "request body is not valid JSON")
		return
	}
	if payload.ProtocolVersion != CacheFeedbackProtocolMin {
		store.noteReject("pair_unsupported_protocol", now)
		writeFeedbackError(w, http.StatusBadRequest, "unsupported_protocol", "protocol_version is not supported")
		return
	}
	if !validFeedbackToken(payload.DeviceID, 128) {
		store.noteReject("pair_invalid_device_id", now)
		writeFeedbackError(w, http.StatusBadRequest, "invalid_device_id", "device_id is missing or invalid")
		return
	}
	if len(payload.DeviceName) > 128 {
		store.noteReject("pair_invalid_device_name", now)
		writeFeedbackError(w, http.StatusBadRequest, "invalid_device_name", "device_name is too long")
		return
	}
	for _, rn := range payload.DeviceName {
		if unicode.IsControl(rn) {
			store.noteReject("pair_invalid_device_name", now)
			writeFeedbackError(w, http.StatusBadRequest, "invalid_device_name", "device_name contains control characters")
			return
		}
	}
	if strings.TrimSpace(payload.PairingCode) == "" || !s.cachePairingKeyMatches(payload.PairingCode) {
		store.noteReject("pair_unauthorized", now)
		writeFeedbackError(w, http.StatusUnauthorized, "unauthorized", "invalid pairing code")
		return
	}
	if s.events != nil {
		s.events.add(Event{Kind: "cache-pair", Method: http.MethodPost, Status: http.StatusOK, Msg: fmt.Sprintf("paired EBCache device protocol=v%d", payload.ProtocolVersion)})
	}
	writeFeedbackJSON(w, http.StatusOK, CachePairV1Response{
		OK:              true,
		ProtocolVersion: CacheFeedbackProtocolMin,
		Token:           strings.TrimSpace(s.cfg.CacheFeedbackPairingKey),
		Endpoint:        CacheFeedbackPath,
	})
}
