package proxy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var errProbeUnavailable = errors.New("media metadata unavailable")

// externalHeaders builds the whitelist of client headers that may be forwarded
// to the external media host. Emby tokens, cookies and other credentials are
// intentionally never forwarded.
func externalHeaders(in http.Header, rangeVal string) http.Header {
	h := make(http.Header)
	for _, k := range []string{"User-Agent", "Accept", "Accept-Language"} {
		if v := in.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	// identity avoids transparent compression so byte ranges map 1:1 to entities
	h.Set("Accept-Encoding", "identity")
	if rangeVal != "" {
		h.Set("Range", rangeVal)
	}
	// If-Range is part of conditional range semantics and must be preserved for
	// pass-through/fallback requests (aggregation itself is never enabled when
	// If-Range is present).
	if v := strings.TrimSpace(in.Get("If-Range")); v != "" {
		h.Set("If-Range", v)
	}
	return h
}

func copyMediaHeaders(dst, src http.Header) {
	tmp := src.Clone()
	stripHopByHop(tmp)
	tmp.Del("Set-Cookie")
	for k, vv := range tmp {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

func exitNames(exits []*Exit) []string {
	out := make([]string, 0, len(exits))
	for _, e := range exits {
		out = append(out, e.Name)
	}
	return out
}

func (s *Server) noteTraffic(exitName string, n int64) {
	if n <= 0 {
		return
	}
	for _, e := range s.exits {
		if e.Name == exitName {
			s.traffic.add(e.ID, n)
			return
		}
	}
}

func (s *Server) getBuf(n int64) *[]byte {
	v := s.bufPool.Get()
	if v == nil {
		b := make([]byte, n)
		return &b
	}
	b := v.(*[]byte)
	if int64(cap(*b)) < n {
		nb := make([]byte, n)
		return &nb
	}
	return b
}

func (s *Server) getBufFor() *[]byte {
	return s.getBuf(s.cfg.ChunkSize())
}

func (s *Server) putBuf(b *[]byte) {
	if b != nil {
		s.bufPool.Put(b)
	}
}

// mediaBuffer carries explicit ownership of one checked-out chunk buffer. It
// must be released exactly once; release is idempotent and returns both the
// pooled memory and the global budget.
type mediaBuffer struct {
	ptr  *[]byte
	data []byte
	size int64
	once sync.Once
	srv  *Server
	sess *sessionRun
}

func (b *mediaBuffer) release() {
	if b == nil {
		return
	}
	b.once.Do(func() {
		b.srv.putBuf(b.ptr)
		b.srv.releaseBudget(b.size)
		if b.sess != nil {
			b.sess.addBuffered(-b.size)
		}
	})
}

func (s *Server) releaseBudget(n int64) {
	s.bufMu.Lock()
	s.bufUsed -= n
	if s.bufUsed < 0 {
		s.bufUsed = 0
	}
	close(s.bufWake)
	s.bufWake = make(chan struct{})
	s.bufMu.Unlock()
}

func (s *Server) takeBudgetLocked(n int64) bool {
	if s.bufUsed+n > s.bufLimit {
		return false
	}
	s.bufUsed += n
	if s.bufUsed > s.bufPeak {
		s.bufPeak = s.bufUsed
	}
	return true
}

// acquireBuffer blocks until both global budget and pooled memory are available,
// respecting the caller's context. Head-of-line progress is preserved because
// the writer releases completed buffers in order while workers wait for budget.
func (s *Server) acquireBuffer(ctx context.Context, n int64, sess *sessionRun) (*mediaBuffer, error) {
	if n <= 0 {
		n = 1
	}
	s.bufMu.Lock()
	if s.bufLimit < n {
		s.bufLimit = n
	}
	for {
		// Check both the global budget and this session's window cap atomically
		// under bufMu. Waiting workers therefore never hold an upstream exit slot
		// or an in-flight counter while the client is backpressured.
		if s.bufUsed+n <= s.bufLimit && (sess == nil || sess.tryAddBuffered(n)) {
			s.bufUsed += n
			if s.bufUsed > s.bufPeak {
				s.bufPeak = s.bufUsed
			}
			s.bufMu.Unlock()
			ptr := s.getBuf(n)
			mb := &mediaBuffer{ptr: ptr, data: (*ptr)[:n], size: n, srv: s, sess: sess}
			return mb, nil
		}
		wake := s.bufWake
		s.bufMu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		s.bufMu.Lock()
	}
}

// tryAcquireHedgeBuffer reserves one speculative chunk beyond the session's
// normal window cap while still respecting the global memory budget. A hedge
// must remain possible when the window is full and the head chunk is stalled;
// otherwise a slow primary request blocks ordered delivery and can be mistaken
// for a bandwidth shortage, causing lower-priority lines to be enabled even
// though the higher-priority lines are not saturated.
func (s *Server) tryAcquireHedgeBuffer(n int64, sess *sessionRun) *mediaBuffer {
	if n <= 0 {
		n = 1
	}
	s.bufMu.Lock()
	if s.bufLimit < n {
		s.bufLimit = n
	}
	if s.bufUsed+n > s.bufLimit {
		s.bufMu.Unlock()
		return nil
	}
	s.bufUsed += n
	if s.bufUsed > s.bufPeak {
		s.bufPeak = s.bufUsed
	}
	s.bufMu.Unlock()
	if sess != nil {
		sess.addBuffered(n)
	}
	ptr := s.getBuf(n)
	return &mediaBuffer{ptr: ptr, data: (*ptr)[:n], size: n, srv: s, sess: sess}
}

// tryAcquireBuffer is the non-blocking variant used to decide whether a hedged
// request fits inside both budgets.
func (s *Server) tryAcquireBuffer(n int64, sess *sessionRun) *mediaBuffer {
	if n <= 0 {
		n = 1
	}
	s.bufMu.Lock()
	if s.bufUsed+n > s.bufLimit || (sess != nil && !sess.tryAddBuffered(n)) {
		s.bufMu.Unlock()
		return nil
	}
	s.bufUsed += n
	if s.bufUsed > s.bufPeak {
		s.bufPeak = s.bufUsed
	}
	s.bufMu.Unlock()
	ptr := s.getBuf(n)
	mb := &mediaBuffer{ptr: ptr, data: (*ptr)[:n], size: n, srv: s, sess: sess}
	return mb
}

func (s *Server) bufferStats() BufferStats {
	s.bufMu.Lock()
	defer s.bufMu.Unlock()
	return BufferStats{LimitBytes: s.bufLimit, UsedBytes: s.bufUsed, PeakBytes: s.bufPeak}
}

// mediaRoundTrip performs one GET against the signed media URL through a fixed
// exit, following only explicitly allow-listed HTTPS redirects.
func (s *Server) mediaRoundTrip(ctx context.Context, e *Exit, m *mapping, method string, hdr http.Header) (*http.Response, error) {
	cur := m.currentURL()
	if cur == nil {
		return nil, errors.New("media mapping URL unavailable")
	}
	for hop := 0; hop <= 3; hop++ {
		if err := s.validateMediaURL(cur); err != nil {
			return nil, err
		}
		if method == "" {
			method = http.MethodGet
		}
		req, err := http.NewRequestWithContext(ctx, method, cur.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("build media request: %w", err)
		}
		for k, vv := range hdr {
			for _, v := range vv {
				req.Header.Add(k, v)
			}
		}
		resp, err := e.Client.Do(req)
		if err != nil {
			return nil, err
		}
		switch resp.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			loc := resp.Header.Get("Location")
			resp.Body.Close()
			if loc == "" {
				return nil, errors.New("redirect without location")
			}
			lu, err := cur.Parse(loc)
			if err != nil || s.validateMediaURL(lu) != nil || !s.cfg.IsMediaRedirectHost(lu.Hostname()) {
				return nil, errors.New("redirect target not allowed")
			}
			s.events.add(Event{Kind: "media-redirect", Status: resp.StatusCode, RedirectHost: lu.Hostname()})
			cur = lu
			m.setCurrent(lu)
			continue
		default:
			return resp, nil
		}
	}
	return nil, errors.New("too many redirects")
}

// validateMediaURL enforces the URL safety rules on every hop: HTTPS only,
// no userinfo, a non-empty host already on the media allow-list, and a valid
// explicit port when present. This keeps EmbyBond from becoming an open proxy.
func (s *Server) validateMediaURL(u *url.URL) error {
	if u == nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("media url must be https")
	}
	if u.User != nil {
		return errors.New("media url userinfo rejected")
	}
	host := u.Hostname()
	if host == "" || !s.cfg.IsMediaRedirectHost(host) {
		return errors.New("media host not allowed")
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return errors.New("media url port invalid")
		}
	}
	return nil
}

type probeOutcome struct {
	exit   *Exit
	status int
	meta   *mediaMeta
	err    error
}

const ctxReqVerify ctxKey = 2

func probeTrafficKind(ctx context.Context) string {
	if ctx != nil {
		if v, _ := ctx.Value(ctxReqVerify).(bool); v {
			return "validation"
		}
	}
	return "probe"
}

func (s *Server) noteProbeTraffic(ctx context.Context, e *Exit, n int64) {
	if s == nil || e == nil || n <= 0 {
		return
	}
	kind := probeTrafficKind(ctx)
	s.traffic.addCategory(e.ID, kind, n, 0)
}

func (s *Server) probeOne(ctx context.Context, e *Exit, m *mapping, hdr http.Header) probeOutcome {
	resp, err := s.mediaRoundTrip(ctx, e, m, http.MethodGet, hdr)
	if err != nil {
		return probeOutcome{exit: e, err: err}
	}
	e.recordProbe(1)
	s.noteProbeTraffic(ctx, e, 1)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		_, _ = io.CopyN(io.Discard, resp.Body, 1024)
		return probeOutcome{exit: e, status: resp.StatusCode}
	}
	ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	if ce != "" && ce != "identity" {
		return probeOutcome{exit: e, status: resp.StatusCode, err: fmt.Errorf("content-encoding %s", ce)}
	}
	crs, cre, total, ok := ParseContentRange(resp.Header.Get("Content-Range"))
	if !ok || crs != 0 || cre != 0 || total <= 0 {
		return probeOutcome{exit: e, status: resp.StatusCode, err: errors.New("invalid probe content-range")}
	}
	var one [2]byte
	n, rerr := io.ReadFull(resp.Body, one[:1])
	if rerr != nil || n != 1 {
		return probeOutcome{exit: e, status: resp.StatusCode, err: errors.New("probe body short")}
	}
	extra, _ := resp.Body.Read(one[:])
	if extra > 0 {
		return probeOutcome{exit: e, status: resp.StatusCode, err: errors.New("probe body extra")}
	}
	meta := &mediaMeta{
		total:        total,
		contentType:  resp.Header.Get("Content-Type"),
		acceptRanges: resp.Header.Get("Accept-Ranges"),
		etag:         resp.Header.Get("ETag"),
		lastModified: resp.Header.Get("Last-Modified"),
		encoding:     ce,
		probedAt:     time.Now(),
	}
	return probeOutcome{exit: e, status: resp.StatusCode, meta: meta}
}

// sampleWindows returns deterministic verification ranges (prefix, middle,
// suffix) used to compare actual bytes across exits. In strict mode a strong
// ETag is also required; in sampled mode these byte comparisons are the only
// cross-exit content evidence (so all windows must match). This catches most
// origins that reuse a length across different content without doubling the
// whole video transfer.
func sampleWindows(total int64) [][2]int64 {
	const sampleSize = 64 * 1024
	if total <= 0 {
		return nil
	}
	n := int64(sampleSize)
	if n > total {
		n = total
	}
	prefix := [2]int64{0, n - 1}
	if total <= n*2 {
		return [][2]int64{prefix}
	}
	midStart := total/2 - n/2
	if midStart < 0 {
		midStart = 0
	}
	mid := [2]int64{midStart, midStart + n - 1}
	tail := [2]int64{total - n, total - 1}
	if tail[0] <= mid[1] {
		return [][2]int64{prefix, tail}
	}
	return [][2]int64{prefix, mid, tail}
}

func (s *Server) sampleHashes(ctx context.Context, e *Exit, m *mapping, meta *mediaMeta, clientHdr http.Header) ([][32]byte, error) {
	wins := sampleWindows(meta.total)
	if len(wins) == 0 {
		return nil, errors.New("no sample windows")
	}
	// Fetch prefix/middle/suffix windows concurrently: sequential requests over
	// a high-latency proxy could take 3 RTTs and starve first-byte delivery.
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	out := make([][32]byte, len(wins))
	errs := make([]error, len(wins))
	var wg sync.WaitGroup
	for i, w := range wins {
		wg.Add(1)
		go func(i int, w [2]int64) {
			defer wg.Done()
			hdr := externalHeaders(clientHdr, fmt.Sprintf("bytes=%d-%d", w[0], w[1]))
			hdr.Del("If-Range")
			resp, err := s.mediaRoundTrip(wctx, e, m, http.MethodGet, hdr)
			if err != nil {
				errs[i] = err
				cancel()
				return
			}
			ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
			crs, cre, tot, okCR := ParseContentRange(resp.Header.Get("Content-Range"))
			expected := int(w[1] - w[0] + 1)
			if resp.StatusCode != http.StatusPartialContent || !okCR || crs != w[0] || cre != w[1] || tot != meta.total ||
				(ce != "" && ce != "identity") || resp.Header.Get("ETag") != meta.etag {
				resp.Body.Close()
				errs[i] = fmt.Errorf("sample verification failed status=%d", resp.StatusCode)
				cancel()
				return
			}
			buf := make([]byte, expected)
			n, rerr := io.ReadFull(resp.Body, buf)
			resp.Body.Close()
			if rerr != nil || n != expected {
				errs[i] = errors.New("sample short read")
				cancel()
				return
			}
			e.recordProbe(int64(n))
			s.noteProbeTraffic(ctx, e, int64(n))
			out[i] = sha256.Sum256(buf)
		}(i, w)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
	}
	return out, nil
}

func hashesEqual(a, b [][32]byte) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func isStrongETag(etag string) bool {
	etag = strings.TrimSpace(etag)
	return etag != "" && !strings.HasPrefix(etag, "W/") && strings.HasPrefix(etag, "\"")
}

func metaConsistent(base, other *mediaMeta, sampled bool) bool {
	if base.total != other.total || base.encoding != other.encoding {
		return false
	}
	// Strict mode requires a matching strong ETag. Sampled mode accepts an
	// exact match (including both empty) but still rejects conflicting ETags.
	if base.etag != other.etag {
		return false
	}
	if !isStrongETag(base.etag) && !sampled {
		return false
	}
	if base.lastModified != "" && other.lastModified != "" && base.lastModified != other.lastModified {
		return false
	}
	return true
}

// etagAcceptable validates a per-chunk response ETag against the mapping's
// probed entity. Empty+empty is only accepted in sampled mode.
func etagAcceptable(meta *mediaMeta, got string) bool {
	if got != meta.etag {
		return false
	}
	return isStrongETag(meta.etag) || meta.sampled
}

// probeMetadata probes every configured exit concurrently with a 1-byte range
// and returns the exits whose response confirms the same entity/version.
func (s *Server) probeMetadata(ctx context.Context, m *mapping, clientHdr http.Header) (*mediaMeta, []*Exit, error) {
	if (s.cfg.Mode == "smart" || s.cfg.Mode == "fixed") && s.cfg.Aggregate {
		return s.probeMetadataLazy(ctx, m, clientHdr)
	}
	m.probeMu.Lock()
	defer m.probeMu.Unlock()
	if m.meta != nil && len(m.active) > 0 && time.Since(m.meta.probedAt) < 2*time.Minute {
		return m.meta, m.active, nil
	}
	pctx, cancel := context.WithTimeout(ctx, s.cfg.ProbeTimeout())
	defer cancel()
	hdr := externalHeaders(clientHdr, "bytes=0-0")
	hdr.Del("If-Range")
	srcExits := s.enabledExits()
	if len(srcExits) == 0 {
		return nil, nil, errProbeUnavailable
	}
	outs := make([]probeOutcome, len(srcExits))
	// Probe the necessary entity metadata on each enabled exit once. Extra
	// keep-alive prewarming is intentionally not allowed to block first-byte delivery.
	warm := 1
	var wg sync.WaitGroup
	for i, e := range srcExits {
		for k := 0; k < warm; k++ {
			wg.Add(1)
			go func(i int, e *Exit, primary bool) {
				defer wg.Done()
				o := s.probeOne(pctx, e, m, hdr)
				if primary {
					outs[i] = o
				}
			}(i, e, k == 0)
		}
	}
	wg.Wait()
	var baseIdx = -1
	for i := range outs {
		if outs[i].err == nil && outs[i].meta != nil {
			baseIdx = i
			break
		}
	}
	if baseIdx < 0 {
		ev := Event{Kind: "probe", Msg: "no exit returned a valid 206"}
		for i := range outs {
			if outs[i].err != nil {
				ev.Error = sanitizeErr(outs[i].err)
			} else {
				ev.Status = outs[i].status
				ev.Error = fmt.Sprintf("status %d", outs[i].status)
			}
			ev.Exit = outs[i].exit.Name
			s.events.add(ev)
			ev = Event{Kind: "probe", Msg: "no exit returned a valid 206"}
		}
		return nil, nil, errProbeUnavailable
	}
	base := &outs[baseIdx]
	meta := *base.meta
	active := []*Exit{base.exit}
	// Validate actual bytes across exits in both modes. In strict mode this is
	// additionally gated by a strong ETag. In sampled mode it is the only
	// content check and the limitation (no mid-stream version detection when
	// the origin has neither ETag nor Last-Modified) is reported in the event.
	sampleVerify := isStrongETag(meta.etag) || s.cfg.EntityValidation == "sampled"
	if sampleVerify && !isStrongETag(meta.etag) {
		meta.sampled = true
	}
	var baseSamples [][32]byte
	var sampleErr error
	if sampleVerify {
		baseSamples, sampleErr = s.sampleHashes(pctx, base.exit, m, &meta, clientHdr)
	}
	if isStrongETag(meta.etag) || meta.sampled {
		for i := range outs {
			if i == baseIdx {
				continue
			}
			o := &outs[i]
			switch {
			case o.err == nil && o.meta != nil && metaConsistent(&meta, o.meta, meta.sampled):
				if sampleErr != nil {
					s.events.add(Event{Kind: "probe", Exit: o.exit.Name, Status: o.status, Error: "base content sample failed; exit excluded"})
					continue
				}
				candSamples, err := s.sampleHashes(pctx, o.exit, m, &meta, clientHdr)
				if err == nil && hashesEqual(baseSamples, candSamples) {
					active = append(active, o.exit)
				} else {
					s.events.add(Event{Kind: "probe", Exit: o.exit.Name, Status: o.status, Error: "same length/validator but sample bytes differ; exit excluded"})
				}
			case o.err == nil && o.meta != nil:
				s.events.add(Event{Kind: "probe", Exit: o.exit.Name, Status: o.status, Error: "entity mismatch; exit excluded"})
			case o.err != nil:
				s.events.add(Event{Kind: "probe", Exit: o.exit.Name, Status: o.status, Error: sanitizeErr(o.err) + "; exit excluded"})
			default:
				s.events.add(Event{Kind: "probe", Exit: o.exit.Name, Status: o.status, Error: "non-206 probe; exit excluded"})
			}
		}
	} else {
		s.events.add(Event{Kind: "probe", Exit: base.exit.Name, Status: base.status, Error: "no strong ETag; set entity_validation=sampled to allow sampled aggregation"})
	}
	// If sampling failed on the base exit, never aggregate: fall back to the
	// single base exit even if another exit looked compatible.
	if sampleErr != nil {
		active = []*Exit{base.exit}
		s.events.add(Event{Kind: "probe", Exit: base.exit.Name, Status: base.status, Error: "base content sample failed; aggregation disabled"})
	}
	// A single-exit pool needs no cross-exit entity comparison. For adaptive
	// one-line operation allow it even when the origin has no strong ETag; the
	// per-chunk validator checks still require ETag/Last-Modified when present.
	if len(srcExits) == 1 && !isStrongETag(meta.etag) && s.cfg.EntityValidation != "strict" {
		meta.sampled = true
	}
	if len(srcExits) == 1 && (s.cfg.Mode == "smart" || s.cfg.Mode == "fixed") && !isStrongETag(meta.etag) && s.cfg.EntityValidation == "strict" {
		meta.sampled = true
	}
	if len(active) == 1 {
		// No cross-exit comparison is needed when only one verified line is
		// available; accept identity-encoding 206 responses with validator
		// checks whenever the origin provides them.
		meta.sampled = true
	}
	m.meta = &meta
	m.active = active
	verifyMsg := "entity verified"
	if meta.sampled {
		verifyMsg = "entity verified (sampled; no strong ETag)"
	}
	s.events.add(Event{
		Kind: "probe", Status: http.StatusPartialContent,
		Exit: strings.Join(exitNames(active), "+"), ContentRange: FormatContentRange(0, 0, meta.total),
		Msg: verifyMsg, Bytes: int64(len(active)),
	})
	return &meta, active, nil
}

// probeMetadataLazy validates only the first healthy priority exit up front
// and immediately allows playback delivery from it. Other exits stay
// unverified and are never probed/sampled until the scheduler has sustained
// demand shortage and selects them as candidates. This removes idle probe
// traffic and keeps a slow low-priority exit from delaying first byte.
func (s *Server) probeMetadataLazy(ctx context.Context, m *mapping, clientHdr http.Header) (*mediaMeta, []*Exit, error) {
	m.probeMu.Lock()
	defer m.probeMu.Unlock()
	if m.meta != nil && len(m.active) > 0 && time.Since(m.meta.probedAt) < 2*time.Minute {
		return m.meta, m.active, nil
	}
	pctx, cancel := context.WithTimeout(ctx, s.cfg.ProbeTimeout())
	defer cancel()
	hdr := externalHeaders(clientHdr, "bytes=0-0")
	hdr.Del("If-Range")
	pool := s.enabledExits()
	if len(pool) == 0 {
		return nil, nil, errProbeUnavailable
	}
	sort.SliceStable(pool, func(i, j int) bool {
		if pool[i].Priority != pool[j].Priority {
			return pool[i].Priority < pool[j].Priority
		}
		return pool[i].Name < pool[j].Name
	})
	var base *probeOutcome
	var lastErr error
	for _, e := range pool {
		if !e.healthyNow() {
			lastErr = fmt.Errorf("exit %s unhealthy", e.Name)
			continue
		}
		o := s.probeOne(pctx, e, m, hdr)
		if o.err == nil && o.meta != nil {
			cp := o
			base = &cp
			break
		}
		if o.err != nil {
			lastErr = o.err
		} else {
			lastErr = fmt.Errorf("status %d", o.status)
		}
		s.events.add(Event{Kind: "probe", Exit: e.Name, Status: o.status, Error: "lazy base probe failed; trying next exit"})
	}
	if base == nil {
		s.events.add(Event{Kind: "probe", Msg: "no exit returned a valid 206", Error: sanitizeErr(lastErr)})
		return nil, nil, errProbeUnavailable
	}
	meta := *base.meta
	// Never run sampled content windows on the first-byte path: a high-latency
	// CDN can take several seconds per range, causing the player to cancel
	// before playback starts. Base samples are fetched lazily on the first
	// standby verification instead. Without a strong ETag the base exit still
	// delivers single-line; standby exits are rejected until verified.
	if !isStrongETag(meta.etag) {
		meta.sampled = true
	}
	m.meta = &meta
	m.active = []*Exit{base.exit}
	m.lazyVerify = true
	m.clientHdr = externalHeaders(clientHdr, "")
	m.verifyMu.Lock()
	if m.verifyingExits == nil {
		m.verifyingExits = map[string]bool{}
	}
	if m.verifiedExits == nil {
		m.verifiedExits = map[string]time.Time{}
	}
	m.verifiedExits[base.exit.Name] = time.Now()
	m.verifyMu.Unlock()
	s.events.add(Event{
		Kind: "probe", Status: http.StatusPartialContent, Exit: base.exit.Name,
		ContentRange: FormatContentRange(0, 0, meta.total),
		Msg:          "base exit verified; standby exits will be verified lazily on demand", Bytes: 1,
	})
	return &meta, m.active, nil
}

type verifyOutcome struct {
	ok         bool
	reason     string
	mismatch   bool
	canceled   bool
	inProgress bool
	cached     bool
	at         time.Time
	// v0.5.20: entity feature and line-binding generation that produced this
	// outcome. Results from an older generation must never be reused.
	featureKey string
	generation uint64
}

func (o verifyOutcome) terminal() bool { return o.ok || o.mismatch }

// verifyExitForMapping checks one standby candidate against the already
// verified base entity (metadata + strong ETag / sampled hashes). Concurrent
// checks for the same media+exit share one in-flight probe and reuse its
// result instead of being reported as mismatches.
func (s *Server) verifyExitForMapping(ctx context.Context, m *mapping, e *Exit) verifyOutcome {
	return s.verifyExitForMappingRefresh(ctx, m, e, false)
}

func (s *Server) verifyExitForMappingRefresh(ctx context.Context, m *mapping, e *Exit, refresh bool) verifyOutcome {
	if m == nil || e == nil {
		return verifyOutcome{reason: "missing mapping or exit", at: time.Now()}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.probeMu.Lock()
	if m.meta == nil {
		m.probeMu.Unlock()
		return verifyOutcome{reason: "no base metadata", at: time.Now()}
	}
	meta := *m.meta
	clientHdr := m.clientHdr
	m.probeMu.Unlock()
	gen := s.currentVerificationGeneration.Load()
	entityCore := verifyEntityCore(m, meta.total)
	featureKey := verifyFeatureKey(&meta, entityCore)
	// Fast path: metadata already carries reliable entity features (strong
	// validator or sampled hashes cached on this mapping). Reuse a recent
	// verification only when entity features and binding generation still match.
	if !refresh && s.verifyCache != nil && featureKey != "" && s.currentVerificationGeneration.Load() == gen {
		if ck := s.verifyCacheKeyFor(m, &meta, e); ck != "" {
			if res, ok := s.verifyCache.get(ck, time.Now()); ok && (res.generation == 0 || res.generation == gen) {
				if s.currentVerificationGeneration.Load() != gen {
					return verifyOutcome{canceled: true, reason: "verification invalidated by line binding change", at: time.Now(), generation: gen, featureKey: featureKey}
				}
				res.cached = true
				res.generation = gen
				res.featureKey = featureKey
				if res.ok {
					s.markExitVerifiedGen(m, e, res.at, "standby exit verification reused from short-term cache", gen, featureKey)
				}
				m.verifyMu.Lock()
				if m.verifyResults == nil {
					m.verifyResults = map[string]verifyOutcome{}
				}
				if m.verifyFeatures == nil {
					m.verifyFeatures = map[string]string{}
				}
				m.verifyResults[e.Name] = res
				if res.ok {
					m.verifyFeatures[e.Name] = featureKey
				}
				m.verifyMu.Unlock()
				return res
			}
		}
	}

	m.verifyMu.Lock()
	if m.verifyFlights == nil {
		m.verifyFlights = map[string]chan struct{}{}
	}
	if m.verifyResults == nil {
		m.verifyResults = map[string]verifyOutcome{}
	}
	if m.verifyFeatures == nil {
		m.verifyFeatures = map[string]string{}
	}
	if t, ok := m.verifiedExits[e.Name]; ok && !refresh && featureKey != "" && m.verifyFeatures[e.Name] == featureKey && time.Since(t) < verificationTTL {
		m.verifyMu.Unlock()
		return verifyOutcome{ok: true, at: t, featureKey: featureKey, generation: gen}
	}
	if res, ok := m.verifyResults[e.Name]; ok {
		age := time.Since(res.at)
		featureOK := featureKey != "" && res.featureKey == featureKey
		genOK := res.generation == 0 || res.generation == gen
		// A canceled verification says nothing about entity consistency. Never
		// reuse it as a cached answer; a new call must be allowed to retry
		// immediately instead of leaving a healthy higher-priority line stuck
		// on standby while lower-priority lines carry the stream.
		if featureOK && genOK && !res.canceled && ((res.mismatch && age < 5*time.Minute) || (res.ok && !refresh && age < verificationTTL) || (!res.mismatch && !res.ok && age < 3*time.Second)) {
			m.verifyMu.Unlock()
			return res
		}
	}
	if ch, ok := m.verifyFlights[e.Name]; ok {
		m.verifyMu.Unlock()
		select {
		case <-ch:
			if s.currentVerificationGeneration.Load() != gen {
				return verifyOutcome{canceled: true, reason: "verification invalidated by line binding change", at: time.Now(), generation: gen, featureKey: featureKey}
			}
			m.verifyMu.Lock()
			res, ok := m.verifyResults[e.Name]
			m.verifyMu.Unlock()
			if ok && (res.generation == 0 || res.generation == gen) {
				return res
			}
			return verifyOutcome{inProgress: true, reason: "verification already in progress", at: time.Now(), generation: gen, featureKey: featureKey}
		case <-ctx.Done():
			return verifyOutcome{canceled: true, reason: "verification canceled", at: time.Now(), generation: gen, featureKey: featureKey}
		}
	}
	ch := make(chan struct{})
	m.verifyFlights[e.Name] = ch
	if m.verifyingExits == nil {
		m.verifyingExits = map[string]bool{}
	}
	if m.verifiedExits == nil {
		m.verifiedExits = map[string]time.Time{}
	}
	m.verifyingExits[e.Name] = true
	m.verifyMu.Unlock()

	var sharedKey string
	var sharedWait *verifyWait
	finish := func(out verifyOutcome) verifyOutcome {
		out.at = time.Now()
		out.generation = gen
		if out.featureKey == "" {
			out.featureKey = featureKey
		}
		if s.currentVerificationGeneration.Load() != gen {
			// The line binding changed while this probe was in flight. Never
			// publish its result into the new verification generation.
			out = verifyOutcome{
				canceled: true, reason: "verification invalidated by line binding change",
				at: time.Now(), generation: gen, featureKey: featureKey,
			}
			if sharedWait != nil && s.verifyCache != nil && sharedKey != "" {
				s.verifyCache.finish(sharedKey, sharedWait)
				sharedWait = nil
			}
			m.verifyMu.Lock()
			delete(m.verifyingExits, e.Name)
			delete(m.verifyFlights, e.Name)
			close(ch)
			m.verifyMu.Unlock()
			return out
		}
		if sharedKey != "" && s.verifyCache != nil {
			// Cache only conclusive results (success or proven mismatch).
			s.verifyCache.put(sharedKey, out, out.at)
		}
		if sharedWait != nil && s.verifyCache != nil && sharedKey != "" {
			s.verifyCache.finish(sharedKey, sharedWait)
			sharedWait = nil
		}
		m.verifyMu.Lock()
		delete(m.verifyingExits, e.Name)
		delete(m.verifyFlights, e.Name)
		if out.ok {
			m.verifiedExits[e.Name] = out.at
			if m.verifyFeatures == nil {
				m.verifyFeatures = map[string]string{}
			}
			if featureKey != "" {
				m.verifyFeatures[e.Name] = featureKey
			}
		} else if out.mismatch {
			delete(m.verifiedExits, e.Name)
			delete(m.verifyFeatures, e.Name)
		}
		m.verifyResults[e.Name] = out
		close(ch)
		m.verifyMu.Unlock()
		return out
	}

	if ctx.Err() != nil {
		return finish(verifyOutcome{canceled: true, reason: "verification canceled"})
	}
	if !isStrongETag(meta.etag) && s.cfg.EntityValidation == "strict" {
		return finish(verifyOutcome{reason: "no strong ETag in strict mode; exit excluded", mismatch: true})
	}
	pctx, cancel := context.WithTimeout(ctx, s.cfg.ProbeTimeout())
	defer cancel()
	pctx = context.WithValue(pctx, ctxReqVerify, true)
	// Lazy base content samples: computed once on the first standby verification
	// (never on the first-byte path), then shared by all later candidates.
	if meta.sampleFailed {
		return finish(verifyOutcome{reason: "base content evidence unavailable; aggregation disabled", mismatch: true})
	}
	if len(meta.baseSamples) == 0 {
		m.baseSampleMu.Lock()
		m.probeMu.Lock()
		cur := *m.meta
		var baseExit *Exit
		if len(m.active) > 0 {
			baseExit = m.active[0]
		}
		m.probeMu.Unlock()
		if cur.sampleFailed {
			m.baseSampleMu.Unlock()
			return finish(verifyOutcome{reason: "base content evidence unavailable; aggregation disabled", mismatch: true})
		}
		if len(cur.baseSamples) == 0 {
			// Reuse content samples across mappings ONLY when the origin has a
			// strong ETag (reliable entity continuity evidence); weak ETags or
			// Last-Modified alone cannot authorize cross-mapping reuse.
			samplesKey := verifySamplesKeyFor(m, &cur)
			var cachedSamples [][32]byte
			if samplesKey != "" && s.verifyCache != nil {
				cachedSamples, _ = s.verifyCache.getSamples(samplesKey, time.Now())
			}
			if len(cachedSamples) > 0 {
				cur.baseSamples = cachedSamples
				cur.baseSamplesAt = time.Now()
				m.probeMu.Lock()
				if m.meta != nil {
					m.meta.baseSamples = cachedSamples
					m.meta.baseSamplesAt = cur.baseSamplesAt
				}
				m.probeMu.Unlock()
			} else {
				if baseExit == nil {
					m.baseSampleMu.Unlock()
					return finish(verifyOutcome{reason: "base exit unavailable"})
				}
				bs, berr := s.sampleHashes(pctx, baseExit, m, &cur, clientHdr)
				if berr != nil {
					m.baseSampleMu.Unlock()
					if ctx.Err() != nil || pctx.Err() != nil {
						return finish(verifyOutcome{canceled: true, reason: "base content sample canceled: " + sanitizeErr(berr)})
					}
					return finish(verifyOutcome{reason: "base content sample failed: " + sanitizeErr(berr)})
				}
				cur.baseSamples = bs
				cur.baseSamplesAt = time.Now()
				if samplesKey != "" && s.verifyCache != nil {
					s.verifyCache.putSamples(samplesKey, bs, cur.baseSamplesAt)
				}
				m.probeMu.Lock()
				if m.meta != nil {
					m.meta.baseSamples = bs
					m.meta.baseSamplesAt = cur.baseSamplesAt
				}
				m.probeMu.Unlock()
			}
		}
		meta = cur
		featureKey = verifyFeatureKey(&meta, entityCore)
		m.baseSampleMu.Unlock()
	}
	// Shared short-term verification cache: key contains entity identity,
	// reliable entity features (validator or sampled hash) and exit binding.
	// Identical in-flight verifications across mappings are merged.
	if !refresh && s.verifyCache != nil && featureKey != "" && s.currentVerificationGeneration.Load() == gen {
		if ck := s.verifyCacheKeyFor(m, &meta, e); ck != "" {
			if res, ok := s.verifyCache.get(ck, time.Now()); ok && (res.generation == 0 || res.generation == gen) {
				if s.currentVerificationGeneration.Load() != gen {
					return finish(verifyOutcome{canceled: true, reason: "verification invalidated by line binding change"})
				}
				res.cached = true
				res.generation = gen
				res.featureKey = featureKey
				if res.ok {
					s.markExitVerifiedGen(m, e, res.at, "standby exit verification reused from short-term cache", gen, featureKey)
				}
				return finish(res)
			}
			leader, wait := s.verifyCache.begin(ck)
			if !leader && wait != nil {
				select {
				case <-wait.done:
				case <-ctx.Done():
					return finish(verifyOutcome{canceled: true, reason: "verification canceled"})
				}
				if s.currentVerificationGeneration.Load() != gen {
					return finish(verifyOutcome{canceled: true, reason: "verification invalidated by line binding change"})
				}
				if res, ok := s.verifyCache.get(ck, time.Now()); ok && (res.generation == 0 || res.generation == gen) {
					res.cached = true
					res.generation = gen
					res.featureKey = featureKey
					if res.ok {
						s.markExitVerifiedGen(m, e, res.at, "standby exit verification merged with in-flight task", gen, featureKey)
					}
					return finish(res)
				}
				// Leader ended without a conclusive result; retry locally.
				leader, wait = s.verifyCache.begin(ck)
			}
			if leader {
				sharedKey = ck
				sharedWait = wait
			}
		}
	}
	if sharedKey == "" && s.verifyCache != nil && featureKey != "" && s.currentVerificationGeneration.Load() == gen {
		// A forced refresh bypasses the cache read, but its conclusive result
		// must still replace any older cached approval or mismatch so a later
		// ordinary verification cannot reuse stale evidence.
		sharedKey = s.verifyCacheKeyFor(m, &meta, e)
	}
	hdr := externalHeaders(clientHdr, "bytes=0-0")
	hdr.Del("If-Range")
	o := s.probeOne(pctx, e, m, hdr)
	if o.err != nil {
		if ctx.Err() != nil || errors.Is(o.err, context.Canceled) || errors.Is(o.err, context.DeadlineExceeded) {
			return finish(verifyOutcome{canceled: true, reason: "probe canceled: " + sanitizeErr(o.err)})
		}
		return finish(verifyOutcome{reason: "probe failed: " + sanitizeErr(o.err)})
	}
	if o.meta == nil || o.status != http.StatusPartialContent {
		return finish(verifyOutcome{reason: fmt.Sprintf("non-206 probe status %d", o.status)})
	}
	if !metaConsistent(&meta, o.meta, meta.sampled) {
		return finish(verifyOutcome{reason: "entity mismatch (length/validator/version differs)", mismatch: true})
	}
	candSamples, err := s.sampleHashes(pctx, e, m, &meta, clientHdr)
	if err != nil {
		if ctx.Err() != nil {
			return finish(verifyOutcome{canceled: true, reason: "content sample canceled: " + sanitizeErr(err)})
		}
		return finish(verifyOutcome{reason: "content sample failed: " + sanitizeErr(err)})
	}
	if !hashesEqual(meta.baseSamples, candSamples) {
		return finish(verifyOutcome{reason: "same length/validator but sampled bytes differ", mismatch: true})
	}
	s.markExitVerifiedGen(m, e, time.Now(), "standby exit verified on demand; aggregation allowed", gen, featureKey)
	return finish(verifyOutcome{ok: true})
}

func (sc *adaptiveScheduler) startExitVerificationLocked(se *schedExit, now time.Time, force bool) bool {
	if se == nil || sc.m == nil || se.verifyState == "verifying" || se.verifyState == "rejected" {
		return false
	}
	if sc.closed || (sc.ctx != nil && sc.ctx.Err() != nil) {
		return false
	}
	if !force && now.Before(se.verifyRetryAfter) {
		return false
	}
	if !force && se.verified && sc.canUseExitLocked(se, now) {
		return false
	}
	se.verifyState = "verifying"
	se.verifyActive = se.active
	if se.active {
		se.reason = fmt.Sprintf("refreshing: P%d active line, rechecking entity/length/content consistency", se.e.Priority)
	} else {
		se.reason = fmt.Sprintf("verifying: P%d standby candidate, checking entity/length/content consistency on demand", se.e.Priority)
	}
	sc.lastReason = fmt.Sprintf("P%d（%s）待命候选：按需验证内容一致性后才允许参与聚合", se.e.Priority, se.e.Name)
	sc.emit("schedule-verify-start", sc.lastReason)
	m, e, ctx, s := sc.m, se.e, sc.ctx, sc.s
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		out := s.verifyExitForMappingRefresh(ctx, m, e, force)
		sc.finishExitVerification(e, out)
	}()
	return true
}

func (sc *adaptiveScheduler) finishExitVerification(e *Exit, out verifyOutcome) {
	now := time.Now()
	sc.mu.Lock()
	if sc.closed || (sc.ctx != nil && sc.ctx.Err() != nil) {
		sc.mu.Unlock()
		return
	}
	var se *schedExit
	for _, x := range sc.order {
		if x.e == e {
			se = x
			break
		}
	}
	if se == nil {
		sc.mu.Unlock()
		return
	}
	if out.inProgress {
		// Another call already owns the probe; keep waiting state and let that
		// completion publish the shared result.
		sc.mu.Unlock()
		return
	}
	if out.ok && sc.s != nil {
		curGen := sc.s.currentVerificationGeneration.Load()
		if out.generation != 0 && out.generation != curGen {
			out = verifyOutcome{canceled: true, reason: "verification invalidated by line binding change", at: now, generation: out.generation}
		}
	}
	wasActive := se.active
	se.verifyState = ""
	se.verifyActive = false
	if out.ok {
		se.verified = true
		se.verifiedAt = out.at
		if se.verifiedAt.IsZero() {
			se.verifiedAt = now
		}
		if sc.s != nil {
			se.verifiedGeneration = sc.s.currentVerificationGeneration.Load()
			if out.generation != 0 {
				se.verifiedGeneration = out.generation
			}
		}
		if sc.m != nil && sc.m.meta != nil {
			se.verifiedTotal = sc.m.meta.total
			se.verifiedETag = sc.m.meta.etag
		}
		se.reason = "standby-verified: lazy entity verification passed"
		if wasActive {
			se.reason = "active-verified: periodic consistency refresh passed"
		}
		if sc.activeCountLocked() == 0 {
			se.active = true
			se.enabledAt = now
			se.reason = "failover: lazily verified exit activated"
			if se.gate != nil {
				se.gate.resetForGap(now, true, 0)
			}
		}
		sc.lastReason = fmt.Sprintf("P%d（%s）按需验证通过，允许参与聚合", se.e.Priority, se.e.Name)
		sc.emit("schedule-verify-pass", sc.lastReason)
	} else if out.canceled {
		// Cancellation is not an entity mismatch and carries no penalty. Retry
		// shortly so a transient cancellation cannot demote P2 behind P3/P4
		// for the rest of the playback session.
		se.validationResult = "canceled"
		se.verifyRetryAfter = now.Add(time.Second)
		se.reason = "verification canceled; will retry automatically"
		sc.emit("schedule-verify-cancel", fmt.Sprintf("P%d（%s）按需验证已取消，未判定内容不一致，将自动重试", se.e.Priority, se.e.Name))
	} else if out.mismatch {
		se.verifyState = "rejected"
		se.reason = "excluded: " + out.reason
		se.lastValidationTime = now
		se.validationResult = "entity_mismatch"
		cd := sc.cfg.Cooldown()
		if cd < 5*time.Minute {
			cd = 5 * time.Minute
		}
		se.noBenefitUntil = now.Add(cd)
		sc.lastReason = fmt.Sprintf("P%d（%s）按需验证未通过（%s），不参与聚合并暂时排除", se.e.Priority, se.e.Name, out.reason)
		sc.emit("schedule-verify-fail", sc.lastReason)
	} else {
		// Transient network/probe error: do not reject the exit permanently.
		se.validationResult = "verify_error"
		se.reason = "verification failed temporarily: " + out.reason
		cd := sc.cfg.Cooldown()
		if cd < 3*time.Second {
			cd = 3 * time.Second
		}
		se.noBenefitUntil = now.Add(cd)
		sc.lastReason = fmt.Sprintf("P%d（%s）按需验证暂时失败（%s），稍后重试", se.e.Priority, se.e.Name, out.reason)
		sc.emit("schedule-verify-error", sc.lastReason)
	}
	// Verification is an admission check, not a new shortage window.
	// The evaluation below still requires current demand and capacity pressure;
	// do not discard the wait already spent before starting the check.
	sc.wakeLocked()
	sc.mu.Unlock()
	sc.evaluate(now)
}

func (sc *adaptiveScheduler) setInitialActive(e *Exit) {
	if sc == nil || e == nil {
		return
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, se := range sc.order {
		if se.e == e {
			se.active = true
			se.verified = true
			se.verifiedAt = sc.started
			if sc.m != nil && sc.m.meta != nil {
				se.verifiedTotal = sc.m.meta.total
				se.verifiedETag = sc.m.meta.etag
			}
			se.enabledAt = sc.started
			se.reason = "initial base exit (lazily verified)"
			if se.gate != nil {
				se.gate.setUnlimited(true, sc.started)
			}
		} else if se.active {
			se.active = false
			se.reason = "standby-unverified: waiting for sustained shortage"
			if se.gate != nil {
				se.gate.resetForGap(sc.started, false, 0)
			}
		}
	}
}

func (s *Server) serveMappedMedia(w http.ResponseWriter, r *http.Request, m *mapping) {
	started := time.Now()
	sid := newSessionID()
	// Correlation header consumed by EBCache's lightweight feedback endpoint.
	// It contains only the opaque random mapping id, never a URL/token.
	w.Header().Set("X-EmbyBond-Media-Id", m.id)
	rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
	spec := ParseRangeHeader(rangeHdr)

	fallback := func(reason string, preferred []*Exit) {
		s.events.add(Event{Kind: "media-route", Session: sid, Method: r.Method, Range: compactRange(rangeHdr), Msg: "passthrough: " + reason})
		s.passThrough(w, r, m, sid, started, "passthrough", rangeHdr, preferred)
	}

	// Only a single explicit byte range is aggregated. Everything else is
	// transparently passed through on one fixed exit.
	enabled := s.enabledExits()
	minExits := 1
	if s.cfg.Mode == "" || s.cfg.Mode == "legacy" {
		minExits = 2
	}
	if !s.cfg.Aggregate || len(enabled) < minExits {
		fallback("aggregation disabled", nil)
		return
	}
	if r.Header.Get("If-Range") != "" {
		fallback("if-range header", nil)
		return
	}
	if !spec.IsRange || !spec.SyntaxOK || spec.Multi {
		fallback("non-single-range", nil)
		return
	}
	meta, active, err := s.probeMetadata(r.Context(), m, r.Header)
	if err != nil || meta == nil || len(active) < minExits {
		fallback("metadata probe failed or insufficient verified exits", active)
		return
	}
	rangeStart, rangeEnd, ok := spec.Resolve(meta.total)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", meta.total))
		w.Header().Set("Accept-Ranges", "bytes")
		if meta.contentType != "" {
			w.Header().Set("Content-Type", meta.contentType)
		}
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		s.events.add(Event{Kind: "media-416", Session: sid, Method: r.Method, Status: 416, Range: compactRange(rangeHdr), ContentRange: fmt.Sprintf("bytes */%d", meta.total)})
		return
	}
	if r.Method == http.MethodHead {
		h := w.Header()
		if meta.contentType != "" {
			h.Set("Content-Type", meta.contentType)
		}
		h.Set("Accept-Ranges", "bytes")
		h.Set("Content-Range", FormatContentRange(rangeStart, rangeEnd, meta.total))
		h.Set("Content-Length", strconv.FormatInt(rangeEnd-rangeStart+1, 10))
		if meta.etag != "" {
			h.Set("ETag", meta.etag)
		}
		if meta.lastModified != "" {
			h.Set("Last-Modified", meta.lastModified)
		}
		w.WriteHeader(http.StatusPartialContent)
		s.events.add(Event{Kind: "media-head", Session: sid, Method: r.Method, Status: 206, Range: compactRange(rangeHdr), ContentRange: FormatContentRange(rangeStart, rangeEnd, meta.total)})
		return
	}
	select {
	case s.sessSem <- struct{}{}:
		defer func() { <-s.sessSem }()
	default:
		fallback("max active aggregation sessions reached", active)
		return
	}
	wroteAny, err := s.aggregate(w, r, m, meta, active, m.hint, sid, started, rangeHdr, rangeStart, rangeEnd)
	if err != nil && !wroteAny {
		s.events.add(Event{Kind: "media-route", Session: sid, Error: sanitizeErr(err), Msg: "aggregate failed before first byte; passthrough"})
		s.passThrough(w, r, m, sid, started, "passthrough", rangeHdr, active)
	}
}

type chunkResult struct {
	idx          int64
	start, end   int64
	data         []byte
	buf          *mediaBuffer
	owner        string
	exitName     string
	attempts     int
	err          error
	permanent    bool
	firstStarted time.Time
	ended        time.Time
}

type chunkTry struct {
	e         *Exit
	ok        bool
	buf       *mediaBuffer
	data      []byte
	upBytes   int64
	started   time.Time
	ended     time.Time
	err       error
	status    int
	permanent bool
	kind      string // normal | retry | hedge
	emergency bool
}

func permanentUpstreamStatus(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusRequestedRangeNotSatisfiable, http.StatusTooManyRequests:
		return true
	}
	return false
}

// tryChunk performs one ranged attempt using a pre-acquired buffer. It never
// touches session/exit statistics; callers decide whether the attempt is a
// kept success, a failure, or a discarded hedge.
func (s *Server) tryChunk(ctx context.Context, m *mapping, meta *mediaMeta, e *Exit,
	cStart, cEnd int64, expected int, clientHdr http.Header, mb *mediaBuffer) *chunkTry {

	tr := &chunkTry{e: e, started: time.Now(), kind: "normal"}
	if mb == nil || mb.size < int64(expected) {
		tr.ended = time.Now()
		tr.err = errors.New("no buffer budget")
		tr.permanent = true
		return tr
	}
	tr.buf = mb
	buf := mb.data[:expected]
	actx, cancel := context.WithTimeout(ctx, s.cfg.ChunkTimeout())
	defer cancel()
	hdr := externalHeaders(clientHdr, fmt.Sprintf("bytes=%d-%d", cStart, cEnd))
	resp, err := s.mediaRoundTrip(actx, e, m, http.MethodGet, hdr)
	var failErr error
	if err != nil {
		failErr = err
	} else {
		tr.status = resp.StatusCode
		ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
		crs, cre, tot, okCR := ParseContentRange(resp.Header.Get("Content-Range"))
		switch {
		case resp.StatusCode != http.StatusPartialContent:
			tr.permanent = permanentUpstreamStatus(resp.StatusCode)
			failErr = fmt.Errorf("unexpected status %d", resp.StatusCode)
			n, _ := io.CopyN(io.Discard, resp.Body, 512)
			tr.upBytes += n
		case !okCR || crs != cStart || cre != cEnd || tot != meta.total:
			failErr = errors.New("content-range mismatch")
		case ce != "" && ce != "identity":
			failErr = fmt.Errorf("content-encoding %s", ce)
		case !etagAcceptable(meta, resp.Header.Get("ETag")):
			failErr = errors.New("etag mismatch")
		case meta.lastModified != "" && resp.Header.Get("Last-Modified") != meta.lastModified:
			failErr = errors.New("last-modified mismatch")
		case resp.ContentLength >= 0 && resp.ContentLength != int64(expected):
			failErr = fmt.Errorf("content-length mismatch %d!=%d", resp.ContentLength, expected)
		}
		if failErr == nil {
			n, rerr := io.ReadFull(resp.Body, buf)
			tr.upBytes += int64(n)
			if rerr != nil {
				failErr = fmt.Errorf("short read %d/%d", n, expected)
			} else {
				var extra [1]byte
				en, _ := resp.Body.Read(extra[:])
				if en > 0 {
					tr.upBytes += int64(en)
					failErr = errors.New("extra bytes beyond range")
				} else {
					tr.ok = true
				}
			}
		}
		resp.Body.Close()
	}
	tr.ended = time.Now()
	if tr.ok {
		tr.data = buf
	} else {
		tr.err = failErr
	}
	return tr
}

func (s *Server) recordChunkFailure(tr *chunkTry, sess *sessionRun, sid string, cStart, cEnd int64, attempt int) {
	elapsed := tr.ended.Sub(tr.started)
	tr.buf.release()
	tr.buf = nil
	sess.recordAttempt(tr.e.Name, tr.started, tr.ended, tr.upBytes, false)
	tr.e.recordAttempt(tr.upBytes, elapsed, false)
	tr.e.recordFailure(tr.err)
	s.traffic.addCategory(tr.e.ID, "failed", tr.upBytes, 1)
	if tr.kind == "retry" && tr.upBytes > 0 {
		s.traffic.addCategory(tr.e.ID, "retry", tr.upBytes, 0)
	}
	if tr.kind == "hedge" && tr.upBytes > 0 {
		s.traffic.addCategory(tr.e.ID, "hedge", tr.upBytes, 0)
	}
	if tr.emergency && tr.upBytes > 0 {
		s.traffic.addCategory(tr.e.ID, "emergency", tr.upBytes, 0)
	}
	if attempt > 1 {
		s.traffic.addCategory(tr.e.ID, "failed_retry", 0, 1)
	}
	s.events.add(Event{Kind: "chunk", Session: sid, Exit: tr.e.Name, Status: tr.status, Range: fmt.Sprintf("%d-%d", cStart, cEnd), Attempt: attempt, MS: elapsed.Milliseconds(), Error: sanitizeErr(tr.err)})
}

func (s *Server) recordDiscarded(tr *chunkTry, sess *sessionRun, cStart, cEnd int64) {
	if tr == nil {
		return
	}
	elapsed := tr.ended.Sub(tr.started)
	if elapsed <= 0 {
		elapsed = time.Millisecond
	}
	tr.buf.release()
	tr.buf = nil
	sess.recordDiscarded(tr.e.Name, tr.started, tr.ended, tr.upBytes)
	tr.e.recordDiscarded(tr.upBytes, elapsed)
	s.traffic.addCategory(tr.e.ID, "hedge", tr.upBytes, 0)
	if tr.emergency && tr.upBytes > 0 {
		s.traffic.addCategory(tr.e.ID, "emergency", tr.upBytes, 0)
	}
}

// raceFirstAttempt runs the owner attempt and, once the chunk is the current
// ordered head and rescueDelay elapses without completion, starts a single
// emergency attempt on another verified healthy exit. Non-head chunks never
// launch rescue; they just run their primary request normally. The first
// success wins; the losing request is canceled and its buffer released.
// Losing/canceled upstream bytes are still accounted as redundant traffic.
func (s *Server) raceFirstAttempt(ctx context.Context, m *mapping, meta *mediaMeta, sched *adaptiveScheduler, owner *Exit,
	cStart, cEnd int64, expected int, clientHdr http.Header, sess *sessionRun, delay time.Duration, primaryBuf *mediaBuffer, isHead func() bool) (winner *chunkTry, failed []*chunkTry, discarded []*chunkTry) {

	raceCtx, raceCancel := context.WithCancel(ctx)
	defer raceCancel()

	launch := func(e *Exit, mb *mediaBuffer, bufErr error, ch chan<- *chunkTry) {
		go func() {
			if mb == nil {
				now := time.Now()
				tr := &chunkTry{e: e, started: now, ended: now, err: bufErr}
				if tr.err == nil {
					tr.err = errors.New("no buffer budget")
				}
				ch <- tr
				return
			}
			ch <- s.tryChunk(raceCtx, m, meta, e, cStart, cEnd, expected, clientHdr, mb)
		}()
	}

	primCh := make(chan *chunkTry, 1)
	go func() {
		mb := primaryBuf
		var err error
		if mb == nil {
			mb, err = s.acquireBuffer(raceCtx, int64(expected), sess)
		}
		launch(owner, mb, err, primCh)
	}()

	// The rescue clock starts only when this chunk becomes the current ordered
	// head. Prefetched later chunks wait on their primary request without
	// spawning emergency requests.
	if delay <= 0 {
		delay = sched.rescueDelay()
	}
	var timer *time.Timer
	var timerC <-chan time.Time
	var ticker *time.Ticker
	if isHead == nil || isHead() {
		timer = time.NewTimer(delay)
		timerC = timer.C
	} else {
		ticker = time.NewTicker(50 * time.Millisecond)
	}
	stopTimers := func() {
		if timer != nil {
			timer.Stop()
		}
		if ticker != nil {
			ticker.Stop()
		}
	}
	if timerC == nil {
		for timerC == nil {
			select {
			case tr := <-primCh:
				stopTimers()
				return tr, nil, nil
			case <-ctx.Done():
				stopTimers()
				raceCancel()
				tr := <-primCh
				if tr != nil && tr.buf != nil {
					tr.ended = time.Now()
					discarded = append(discarded, tr)
				}
				return nil, nil, discarded
			case <-ticker.C:
				if isHead != nil && isHead() {
					// Recompute the rescue threshold when the chunk actually
					// becomes the ordered head: recent fast chunks completed
					// while this chunk was prefetched should shorten the wait.
					delay = sched.rescueDelay()
					timer = time.NewTimer(delay)
					timerC = timer.C
				}
			}
		}
	}
	defer stopTimers()
	select {
	case tr := <-primCh:
		// Return the failed primary attempt as the primary result so the
		// caller's normal retry/failover path handles it. Returning nil here
		// made fetchChunk abort the whole media response with "chunk canceled"
		// on the first failed ranged request.
		return tr, nil, nil
	case <-timerC:
	case <-ctx.Done():
		raceCancel()
		tr := <-primCh
		if tr != nil && tr.buf != nil {
			tr.ended = time.Now()
			discarded = append(discarded, tr)
		}
		return nil, nil, discarded
	}

	backupCtx := raceCtx
	_ = backupCtx
	var backup *Exit
	var backupCh chan *chunkTry
	if sched != nil {
		// Key-chunk rescue intentionally bypasses ordinary quota/token-bucket
		// admission, while keeping the bounded one-at-a-time emergency slot,
		// verified-exit requirement and global memory limits.
		tryHedge := func() bool {
			cand, ok := sched.tryAcquireRescue(owner, expected)
			if !ok {
				return false
			}
			emerg := true
			backup = cand
			mb := s.tryAcquireHedgeBuffer(int64(expected), sess)
			if mb == nil {
				sched.doneHedge(backup)
				backup = nil
				return false
			}
			backupCh = make(chan *chunkTry, 1)
			e, em, ch, bmb := cand, emerg, backupCh, mb
			go func() {
				tr := s.tryChunk(raceCtx, m, meta, e, cStart, cEnd, expected, clientHdr, bmb)
				tr.kind = "hedge"
				tr.emergency = em
				ch <- tr
			}()
			return true
		}
		if !tryHedge() && backupCh == nil {
			// Another fast line may be temporarily at its concurrency cap and
			// release a slot moments later. Keep trying briefly instead of
			// abandoning the hedge and waiting for the slow primary timeout.
			waitWindow := 2 * delay
			if waitWindow < 100*time.Millisecond {
				waitWindow = 100 * time.Millisecond
			}
			if waitWindow > time.Second {
				waitWindow = time.Second
			}
			deadline := time.Now().Add(waitWindow)
			for backupCh == nil && time.Now().Before(deadline) {
				t := time.NewTimer(10 * time.Millisecond)
				select {
				case tr := <-primCh:
					t.Stop()
					return tr, nil, nil
				case <-ctx.Done():
					t.Stop()
					raceCancel()
					tr := <-primCh
					if tr != nil && tr.buf != nil {
						tr.ended = time.Now()
						discarded = append(discarded, tr)
					}
					return nil, nil, discarded
				case <-t.C:
				}
				tryHedge()
			}
		}
	}
	releaseBackup := func() {
		if backup != nil && sched != nil {
			sched.doneHedge(backup)
		}
	}
	if backupCh == nil {
		// No spare budget for a hedge: wait for the primary attempt only.
		select {
		case tr := <-primCh:
			releaseBackup()
			if tr.ok {
				return tr, nil, nil
			}
			return nil, []*chunkTry{tr}, nil
		case <-ctx.Done():
			raceCancel()
			tr := <-primCh
			if tr != nil && tr.buf != nil {
				tr.ended = time.Now()
				discarded = append(discarded, tr)
			}
			releaseBackup()
			return nil, nil, discarded
		}
	}

	pendingPrim, pendingBackup := true, true
	handle := func(tr *chunkTry, isPrim bool) {
		if isPrim {
			pendingPrim = false
		} else {
			pendingBackup = false
		}
		if winner == nil && tr.ok {
			winner = tr
			raceCancel()
			return
		}
		if tr == winner {
			return
		}
		if tr.ok {
			// Both hedge legs completed around the same time; release the extra.
			discarded = append(discarded, tr)
			return
		}
		if winner != nil || errors.Is(tr.err, context.Canceled) || errors.Is(tr.err, context.DeadlineExceeded) && raceCtx.Err() != nil {
			discarded = append(discarded, tr)
			return
		}
		if raceCtx.Err() == nil && !errors.Is(tr.err, context.Canceled) {
			failed = append(failed, tr)
		} else if tr.upBytes > 0 || tr.buf != nil {
			discarded = append(discarded, tr)
		}
	}
	for pendingPrim || pendingBackup {
		if winner != nil {
			raceCancel()
		}
		select {
		case tr := <-primCh:
			handle(tr, true)
		case tr := <-backupCh:
			handle(tr, false)
		case <-ctx.Done():
			raceCancel()
			for pendingPrim || pendingBackup {
				select {
				case tr := <-primCh:
					pendingPrim = false
					if tr != nil && tr.buf != nil {
						tr.ended = time.Now()
						discarded = append(discarded, tr)
					}
				case tr := <-backupCh:
					pendingBackup = false
					if tr != nil && tr.buf != nil {
						tr.ended = time.Now()
						discarded = append(discarded, tr)
					}
				}
			}
			if winner != nil && winner.buf != nil {
				// Caller is gone; release even the would-be winner.
				discarded = append(discarded, winner)
				winner = nil
			}
			releaseBackup()
			return nil, failed, discarded
		}
	}
	releaseBackup()
	if winner != nil {
		return winner, failed, discarded
	}
	if len(failed) > 0 {
		last := failed[len(failed)-1]
		return last, failed[:len(failed)-1], discarded
	}
	return nil, nil, discarded
}

// fetchChunk downloads and validates one chunk, preferring owner and retrying
// on the other healthy exit when the preferred one fails. Ownership of the
// returned buffer transfers to the caller via chunkResult.buf.
func (s *Server) fetchChunk(ctx context.Context, m *mapping, meta *mediaMeta, sched *adaptiveScheduler, owner *Exit,
	idx int64, cStart, cEnd int64, expected int, sess *sessionRun, clientHdr http.Header, sid string, initialBuf *mediaBuffer, headIdx *atomic.Int64) *chunkResult {

	res := &chunkResult{idx: idx, start: cStart, end: cEnd, owner: owner.Name, firstStarted: time.Now()}
	const maxAttempts = 4
	rescueEnabled := s.cfg.HedgeDelay() > 0
	current := owner
	pendingBuf := initialBuf
	retryAcquired := false
	retryEmergency := false
	for attempt := 1; attempt <= maxAttempts; {
		if ctx.Err() != nil {
			if pendingBuf != nil {
				pendingBuf.release()
			}
			res.err = ctx.Err()
			return res
		}
		var tr *chunkTry
		var extraFailed, extraDiscarded []*chunkTry
		tries := 1
		activeNow := sched.activeExits()
		if attempt == 1 && rescueEnabled && len(activeNow) >= 2 {
			isHead := func() bool {
				return headIdx != nil && headIdx.Load() == idx
			}
			tr, extraFailed, extraDiscarded = s.raceFirstAttempt(ctx, m, meta, sched, current, cStart, cEnd, expected, clientHdr, sess, 0, pendingBuf, isHead)
			pendingBuf = nil
			tries += len(extraFailed) + len(extraDiscarded)
		} else {
			mb := pendingBuf
			pendingBuf = nil
			if mb == nil {
				var aerr error
				mb, aerr = s.acquireBuffer(ctx, int64(expected), sess)
				if aerr != nil {
					res.err = aerr
					return res
				}
			}
			tr = s.tryChunk(ctx, m, meta, current, cStart, cEnd, expected, clientHdr, mb)
			if attempt > 1 || tr.e != owner {
				tr.kind = "retry"
			}
			if retryEmergency {
				tr.emergency = true
			}
			if retryAcquired {
				sched.doneRetry(tr.e, retryEmergency)
				retryAcquired = false
				retryEmergency = false
			}
		}
		res.attempts += tries
		for i, ft := range extraFailed {
			s.recordChunkFailure(ft, sess, sid, cStart, cEnd, attempt+i)
		}
		for _, dt := range extraDiscarded {
			s.recordDiscarded(dt, sess, cStart, cEnd)
		}
		if ctx.Err() != nil {
			if tr != nil && tr.buf != nil {
				s.recordDiscarded(tr, sess, cStart, cEnd)
			}
			res.err = ctx.Err()
			return res
		}
		if tr == nil {
			res.err = errors.New("chunk canceled")
			return res
		}
		elapsed := tr.ended.Sub(tr.started)
		sess.recordAttempt(tr.e.Name, tr.started, tr.ended, tr.upBytes, tr.ok)
		tr.e.recordAttempt(tr.upBytes, elapsed, tr.ok)
		if tr.ok {
			sched.observeChunk(tr.e, tr.upBytes, tr.started, tr.ended, tr.emergency)
			if tr.kind == "hedge" && tr.upBytes > 0 {
				s.traffic.addCategory(tr.e.ID, "hedge_used", tr.upBytes, 0)
			}
			if tr.kind == "retry" && tr.upBytes > 0 {
				s.traffic.addCategory(tr.e.ID, "retry", tr.upBytes, 0)
			}
			if tr.emergency && tr.upBytes > 0 {
				s.traffic.addCategory(tr.e.ID, "emergency", tr.upBytes, 0)
			}
			res.data = tr.data
			res.buf = tr.buf
			tr.buf = nil
			res.exitName = tr.e.Name
			res.ended = tr.ended
			res.err = nil
			s.events.add(Event{Kind: "chunk", Session: sid, Exit: tr.e.Name, Status: 206, Range: fmt.Sprintf("%d-%d", cStart, cEnd), Bytes: int64(expected), Attempt: res.attempts, MS: elapsed.Milliseconds()})
			return res
		}
		failErr := tr.err
		if failErr == nil {
			failErr = errors.New("unknown chunk error")
		}
		if ctx.Err() != nil {
			failErr = ctx.Err()
		}
		tr.buf.release()
		tr.buf = nil
		res.permanent = tr.permanent
		tr.e.noteError(failErr)
		s.traffic.addCategory(tr.e.ID, "failed", tr.upBytes, 1)
		if tr.kind == "retry" && tr.upBytes > 0 {
			s.traffic.addCategory(tr.e.ID, "retry", tr.upBytes, 0)
		}
		if tr.kind == "hedge" && tr.upBytes > 0 {
			s.traffic.addCategory(tr.e.ID, "hedge", tr.upBytes, 0)
		}
		if tr.emergency && tr.upBytes > 0 {
			s.traffic.addCategory(tr.e.ID, "emergency", tr.upBytes, 0)
		}
		s.events.add(Event{Kind: "chunk", Session: sid, Exit: tr.e.Name, Status: tr.status, Range: fmt.Sprintf("%d-%d", cStart, cEnd), Attempt: res.attempts, MS: elapsed.Milliseconds(), Error: sanitizeErr(failErr)})
		if res.permanent {
			sched.onExitFailure(tr.e, true)
			res.err = failErr
			return res
		}
		if res.attempts >= maxAttempts {
			res.err = failErr
			return res
		}
		sess.addRetry()
		tr.e.recordRetry()
		sched.onExitFailure(tr.e, false)
		// Reserve a real slot/quota on a verified alternate exit. Retry bytes
		// are therefore subject to the same admission and emergency budgets as
		// normal and hedged requests.
		var next *Exit
		var emerg, ok bool
		waitUntil := time.Now().Add(s.cfg.ChunkTimeout())
		for {
			next, emerg, ok = sched.tryAcquireRetry(tr.e, expected)
			if ok || ctx.Err() != nil || time.Now().After(waitUntil) {
				break
			}
			select {
			case <-time.After(25 * time.Millisecond):
			case <-ctx.Done():
			}
		}
		if !ok {
			res.err = failErr
			return res
		}
		current = next
		retryAcquired = true
		retryEmergency = emerg
		select {
		case <-time.After(time.Duration(res.attempts*100) * time.Millisecond):
		case <-ctx.Done():
			sched.doneRetry(current, retryEmergency)
			retryAcquired = false
			res.err = ctx.Err()
			return res
		}
		attempt++
	}
	return res
}

// aggregateWorkerCount sizes the download worker pool for the largest possible
// active subset while never exceeding the configured memory-slot budget.
func aggregateWorkerCount(poolSize, exitConcurrency, maxSlots int) int {
	if poolSize < 1 || exitConcurrency < 1 || maxSlots < 1 {
		return 1
	}
	if poolSize > maxSlots/exitConcurrency+1 {
		return maxSlots
	}
	n := poolSize * exitConcurrency
	if n > maxSlots {
		n = maxSlots
	}
	if n < 1 {
		n = 1
	}
	return n
}

// aggregate streams [rangeStart, rangeEnd] as one ordered HTTP 206 response,
// downloading disjoint chunks in parallel through the healthy exits. Memory
// usage is bounded by the configured window instead of growing with the total
// number of chunks in the video file.
func (s *Server) aggregate(w http.ResponseWriter, r *http.Request, m *mapping, meta *mediaMeta, active []*Exit,
	hint MediaHint, sid string, started time.Time, rangeHdr string, rangeStart, rangeEnd int64) (wroteAny bool, retErr error) {

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	chunkSize := s.cfg.ChunkSize()
	if chunkSize <= 0 {
		return false, errors.New("invalid chunk size")
	}
	totalLen := rangeEnd - rangeStart + 1
	if totalLen <= 0 {
		return false, errors.New("empty range")
	}
	totalChunks := (totalLen + chunkSize - 1) / chunkSize
	if totalChunks <= 0 {
		return false, errors.New("empty range")
	}
	maxSlots := int(s.cfg.WindowBytes() / chunkSize)
	budgetSlots := int(s.cfg.GlobalBufferBytes() / chunkSize)
	if budgetSlots < 1 {
		budgetSlots = 1
	}
	if maxSlots > budgetSlots {
		maxSlots = budgetSlots
	}
	if maxSlots > 32 {
		maxSlots = 32
	}
	if maxSlots < 1 {
		maxSlots = 1
	}
	if int64(maxSlots) > totalChunks {
		maxSlots = int(totalChunks)
	}
	slotChs := make([]chan *chunkResult, maxSlots)
	for i := range slotChs {
		slotChs[i] = make(chan *chunkResult, 1)
	}
	slots := make(chan struct{}, maxSlots)

	clientHdr := externalHeaders(r.Header, "")
	sess := newSessionRun(sid, "aggregate", compactRange(rangeHdr), started, exitNames(active), chunkSize, true)
	sess.mediaSessionID = m.id
	clientIP := remoteIP(r.RemoteAddr)
	sess.clientIP = clientIP
	sess.itemID = hint.ItemID
	sess.mediaKey = playbackMediaKey(m, meta.total)
	sess.setMeta(meta.total, totalLen)
	sess.setTotalChunks(int(totalChunks))
	sess.setBufferCap(s.cfg.WindowBytes())
	sess.onDelivered = s.noteTraffic
	s.registerSession(sess)
	sess.adaptiveCtx = ctx
	pool := active
	if m.lazyVerify {
		pool = append([]*Exit(nil), s.exits...)
		kept := pool[:0]
		for _, e := range pool {
			if e != nil && e.Enabled {
				kept = append(kept, e)
			}
		}
		pool = kept
	}
	// Worker count must cover the whole possible exit pool (all enabled exits
	// in lazy-verify mode), not just the initially active base exit. Otherwise
	// P1's own concurrency cap of ExitConcurrency consumes every worker and the
	// lower-priority gap-filling exits can never run in parallel with P1.
	// maxSlots still caps total workers by the configured memory window.
	workerCount := aggregateWorkerCount(len(pool), s.cfg.ExitConcurrency, maxSlots)
	sched := newSchedulerWithContext(ctx, s, sess, m, pool, hint, clientIP)
	if len(active) > 0 {
		sched.activateStartupBurst(active[0])
	}
	sched.setRangeTotal(meta.total)
	sched.startBackground()
	var probeExit *Exit
	if len(active) > 0 {
		probeExit = active[0]
	}
	s.maybeLookupDurationWithMedia(sched, hint, clientIP, meta.total, m, probeExit, r.Header)
	finished := false
	stopAll := func() {
		sched.stop()
	}
	defer func() {
		if !finished {
			cancel()
			stopAll()
			sess.finish("aborted")
			s.finishSession(sess)
		}
	}()

	var nextIdx atomic.Int64
	nextIdx.Store(-1)
	// headIdx is the chunk index the ordered writer is currently waiting for.
	// Only that chunk may launch key-chunk rescue.
	var headIdx atomic.Int64
	headIdx.Store(0)
	var wg sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case slots <- struct{}{}:
				case <-ctx.Done():
					return
				}
				// A select can acquire a free slot even when cancellation is ready.
				// Do not dispatch another chunk after the writer has stopped.
				if ctx.Err() != nil {
					<-slots
					return
				}
				idx := nextIdx.Add(1)
				if idx >= totalChunks {
					<-slots
					return
				}
				cStart := rangeStart + idx*chunkSize
				cEnd := cStart + chunkSize - 1
				if cEnd > rangeEnd {
					cEnd = rangeEnd
				}
				expected := int(cEnd - cStart + 1)
				// Reserve buffered memory BEFORE choosing an exit. While the
				// window is full because the client is not consuming, workers
				// wait here without occupying an exit concurrency slot or
				// inflating in_flight counters.
				mb, berr := s.acquireBuffer(ctx, int64(expected), sess)
				if berr != nil {
					<-slots
					return
				}
				owner, cerr := sched.chooseExit(ctx, expected)
				if cerr != nil {
					mb.release()
					// Publish the failure for this chunk so the ordered writer
					// exits through the normal error path instead of waiting
					// forever for a result that will never arrive.
					res := &chunkResult{idx: idx, start: cStart, end: cEnd, err: cerr}
					select {
					case slotChs[idx%int64(maxSlots)] <- res:
					case <-ctx.Done():
						<-slots
						return
					}
					continue
				}
				res := s.fetchChunk(ctx, m, meta, sched, owner, idx, cStart, cEnd, expected, sess, clientHdr, sid, mb, &headIdx)
				sched.doneExit(owner)
				// The writer waits for all workers before draining result channels.
				// Never block forever publishing a result after a canceled request.
				select {
				case slotChs[idx%int64(maxSlots)] <- res:
				case <-ctx.Done():
					if res != nil && res.buf != nil {
						res.buf.release()
					}
					<-slots
					return
				}
			}
		}()
	}

	drainSlots := func() {
		for _, ch := range slotChs {
			for {
				select {
				case res := <-ch:
					if res != nil && res.buf != nil {
						res.buf.release()
					}
				default:
					goto nextCh
				}
			}
		nextCh:
		}
	}

	headerSent := false
	var nextWrite int64
	for ; nextWrite < totalChunks; nextWrite++ {
		var res *chunkResult
		// Record the in-progress ordered wait from the very first chunk too:
		// two upstream responses can arrive out of order and leave the head
		// chunk pending before response headers are sent. The scheduler's start
		// window still prevents premature upgrades on a normal fast startup.
		headIdx.Store(nextWrite)
		sess.beginHeadWait()
		for res == nil {
			select {
			case res = <-slotChs[nextWrite%int64(maxSlots)]:
				<-slots
				sess.endHeadWait(40 * time.Millisecond)
			case <-ctx.Done():
				cancel()
				wg.Wait()
				drainSlots()
				stopAll()
				st := "error"
				if r.Context().Err() != nil {
					st = "client_canceled"
				}
				sess.finish(st)
				finished = true
				s.finishSession(sess)
				if !headerSent {
					return false, ctx.Err()
				}
				return true, ctx.Err()
			}
		}
		if res.err != nil {
			if res.buf != nil {
				res.buf.release()
			}
			cancel()
			wg.Wait()
			drainSlots()
			stopAll()
			if !headerSent {
				sess.finish("error")
				finished = true
				s.finishSession(sess)
				return false, res.err
			}
			sess.finish("aborted")
			finished = true
			s.finishSession(sess)
			s.events.add(Event{Kind: "media-abort", Session: sid, Error: sanitizeErr(res.err), Msg: "response truncated; client must retry"})
			panic(http.ErrAbortHandler)
		}
		if !headerSent {
			h := w.Header()
			if meta.contentType != "" {
				h.Set("Content-Type", meta.contentType)
			}
			if meta.etag != "" {
				h.Set("ETag", meta.etag)
			}
			if meta.lastModified != "" {
				h.Set("Last-Modified", meta.lastModified)
			}
			h.Set("Accept-Ranges", "bytes")
			h.Set("Content-Range", FormatContentRange(rangeStart, rangeEnd, meta.total))
			h.Set("Content-Length", strconv.FormatInt(totalLen, 10))
			w.WriteHeader(http.StatusPartialContent)
			headerSent = true
			wroteAny = true
			sess.setFirstByte(time.Since(started))
		}
		sess.setWriterBusy(true)
		n, werr := w.Write(res.data)
		sess.setWriterBusy(false)
		if n > 0 {
			rec := ChunkRecord{
				Idx: res.idx, Start: res.start, End: res.end, Exit: res.exitName,
				Attempts: res.attempts,
				StartMS:  res.firstStarted.Sub(started).Milliseconds(),
				EndMS:    res.ended.Sub(started).Milliseconds(),
			}
			sess.recordDeliveredChunk(res.exitName, int64(n), rec)
		}
		res.buf.release()
		if werr != nil {
			cancel()
			wg.Wait()
			drainSlots()
			stopAll()
			sess.finish("client_canceled")
			finished = true
			s.finishSession(sess)
			return true, werr
		}
	}
	wg.Wait()
	drainSlots()
	sched.evaluate(time.Now())
	stopAll()
	sess.mu.Lock()
	sess.deliveredRange = FormatContentRange(rangeStart, rangeEnd, meta.total)
	sess.mu.Unlock()
	sess.finish("ok")
	finished = true
	s.finishSession(sess)
	sum := s.lastSummaryFor(sid)
	s.events.add(Event{Kind: "media-complete", Session: sid, Status: 206, Range: compactRange(rangeHdr), Bytes: sum.DeliveredBytes, MS: sum.DurationMS, Exit: strings.Join(sum.ExitNames, "+")})
	return true, nil
}

func (s *Server) lastSummaryFor(sid string) SessionSummary {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	for i := len(s.recent) - 1; i >= 0; i-- {
		if s.recent[i].ID == sid {
			return s.recent[i]
		}
	}
	return SessionSummary{}
}

// passThrough streams the media response transparently through one fixed exit.
// preferred, when non-empty, is the probe-verified healthy ordering so a failed
// first exit does not force fallback onto a dead line. HTTP error responses are
// preserved verbatim for the client but recorded as upstream_error rather than
// being counted as delivered media.
func (s *Server) passThrough(w http.ResponseWriter, r *http.Request, m *mapping, sid string, started time.Time, mode, rangeHdr string, preferred []*Exit) {
	ordered := make([]*Exit, 0, len(s.exits))
	seen := map[*Exit]bool{}
	for _, e := range preferred {
		if e != nil && e.Enabled && !seen[e] {
			seen[e] = true
			ordered = append(ordered, e)
		}
	}
	for _, e := range s.exits {
		if e.Enabled && !seen[e] {
			seen[e] = true
			ordered = append(ordered, e)
		}
	}
	method := http.MethodGet
	if r.Method == http.MethodHead {
		method = http.MethodHead
	}
	var lastErr error
	for _, e := range ordered {
		if r.Context().Err() != nil {
			break
		}
		actx, cancel := context.WithCancel(r.Context())
		hdr := externalHeaders(r.Header, rangeHdr)
		resp, err := s.mediaRoundTrip(actx, e, m, method, hdr)
		if err != nil {
			cancel()
			lastErr = err
			s.events.add(Event{Kind: "media-passthrough", Session: sid, Method: r.Method, Range: compactRange(rangeHdr), Exit: e.Name, Error: sanitizeErr(err)})
			continue
		}
		sess := newSessionRun(sid, "passthrough", compactRange(rangeHdr), started, []string{e.Name}, 0, false)
		sess.onDelivered = s.noteTraffic
		if crs, cre, tot, ok := ParseContentRange(resp.Header.Get("Content-Range")); ok && crs >= 0 {
			sess.setMeta(tot, cre-crs+1)
			sess.mu.Lock()
			sess.deliveredRange = FormatContentRange(crs, cre, tot)
			sess.mu.Unlock()
		} else if resp.ContentLength >= 0 {
			sess.setMeta(resp.ContentLength, resp.ContentLength)
		}
		sess.mediaSessionID = m.id
		sess.itemID = m.hint.ItemID
		sess.mediaKey = playbackMediaKey(m, sess.total)
		s.registerSession(sess)
		copyMediaHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		var written, upstream, errBytes int64
		ttfbSet := false
		upstreamError := resp.StatusCode >= 400
		status := "ok"
		if upstreamError {
			status = "upstream_error"
		}
		if r.Method != http.MethodHead {
			buf := make([]byte, 64*1024)
			for {
				n, rerr := resp.Body.Read(buf)
				if n > 0 {
					upstream += int64(n)
					if !ttfbSet {
						sess.setFirstByte(time.Since(started))
						ttfbSet = true
					}
					wn, werr := w.Write(buf[:n])
					if wn > 0 {
						written += int64(wn)
						if upstreamError {
							errBytes += int64(wn)
						} else {
							sess.addDelivered(int64(wn))
						}
					}
					if werr != nil {
						status = "client_canceled"
						break
					}
				}
				if rerr != nil {
					if rerr == io.EOF {
						if r.Context().Err() != nil {
							status = "client_canceled"
						} else if upstreamError {
							status = "upstream_error"
						} else {
							status = "ok"
						}
					} else if r.Context().Err() != nil {
						status = "client_canceled"
					} else {
						status = "error"
						s.events.add(Event{Kind: "media-passthrough", Session: sid, Exit: e.Name, Error: sanitizeErr(rerr)})
					}
					break
				}
			}
		}
		resp.Body.Close()
		cancel()
		sess.recordPassThrough(e.Name, upstream, written, errBytes, started, time.Now())
		sess.finish(status)
		s.finishSession(sess)
		s.events.add(Event{Kind: "media-passthrough", Session: sid, Method: r.Method, Status: resp.StatusCode, Range: compactRange(rangeHdr), ContentRange: resp.Header.Get("Content-Range"), Exit: e.Name, Bytes: written, MS: time.Since(started).Milliseconds()})
		return
	}
	if r.Context().Err() != nil {
		s.events.add(Event{Kind: "media-passthrough", Session: sid, Error: "client canceled"})
		return
	}
	msg := "Upstream media connection failed"
	if lastErr != nil {
		s.events.add(Event{Kind: "media-passthrough", Session: sid, Status: 502, Range: compactRange(rangeHdr), Error: sanitizeErr(lastErr)})
	}
	http.Error(w, msg, http.StatusBadGateway)
}
