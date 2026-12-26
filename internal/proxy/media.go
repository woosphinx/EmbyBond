package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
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

// mediaRoundTrip performs one GET against the signed media URL through a fixed
// exit, following only explicitly allow-listed HTTPS redirects.
func (s *Server) mediaRoundTrip(ctx context.Context, e *Exit, m *mapping, hdr http.Header) (*http.Response, error) {
	cur := m.currentURL()
	for hop := 0; hop <= 3; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cur.String(), nil)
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
			if err != nil || lu.Scheme != "https" || lu.User != nil || !s.cfg.IsMediaRedirectHost(lu.Hostname()) {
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

type probeOutcome struct {
	exit   *Exit
	status int
	meta   *mediaMeta
	err    error
}

func (s *Server) probeOne(ctx context.Context, e *Exit, m *mapping, hdr http.Header) probeOutcome {
	resp, err := s.mediaRoundTrip(ctx, e, m, hdr)
	if err != nil {
		return probeOutcome{exit: e, err: err}
	}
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

func metaConsistent(base, other *mediaMeta) bool {
	if base.total != other.total || base.encoding != other.encoding {
		return false
	}
	if base.etag != other.etag || base.lastModified != other.lastModified {
		return false
	}
	return true
}

// probeMetadata probes every configured exit concurrently with a 1-byte range
// and returns the exits whose response confirms the same entity/version.
func (s *Server) probeMetadata(ctx context.Context, m *mapping, clientHdr http.Header) (*mediaMeta, []*Exit, error) {
	m.probeMu.Lock()
	defer m.probeMu.Unlock()
	if m.meta != nil && len(m.active) > 0 {
		return m.meta, m.active, nil
	}
	pctx, cancel := context.WithTimeout(ctx, s.cfg.ProbeTimeout())
	defer cancel()
	hdr := externalHeaders(clientHdr, "bytes=0-0")
	outs := make([]probeOutcome, len(s.exits))
	// In addition to validating the entity, open ExitConcurrency connections per
	// exit during the probe so the first chunked request can start on already
	// handshaked keep-alive TLS connections instead of paying extra Reality
	// handshakes at first-byte time.
	warm := s.cfg.ExitConcurrency
	if warm < 1 {
		warm = 1
	}
	if warm > 8 {
		warm = 8
	}
	var wg sync.WaitGroup
	for i, e := range s.exits {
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
	meta := base.meta
	active := []*Exit{base.exit}
	for i := range outs {
		if i == baseIdx {
			continue
		}
		o := &outs[i]
		switch {
		case o.err == nil && o.meta != nil && metaConsistent(meta, o.meta):
			active = append(active, o.exit)
		case o.err == nil && o.meta != nil:
			s.events.add(Event{Kind: "probe", Exit: o.exit.Name, Status: o.status, Error: "entity mismatch; exit excluded"})
		case o.err != nil:
			s.events.add(Event{Kind: "probe", Exit: o.exit.Name, Status: o.status, Error: sanitizeErr(o.err) + "; exit excluded"})
		default:
			s.events.add(Event{Kind: "probe", Exit: o.exit.Name, Status: o.status, Error: "non-206 probe; exit excluded"})
		}
	}
	m.meta = meta
	m.active = active
	s.events.add(Event{
		Kind: "probe", Status: http.StatusPartialContent,
		Exit: strings.Join(exitNames(active), "+"), ContentRange: FormatContentRange(0, 0, meta.total),
		Msg: "entity verified", Bytes: int64(len(active)),
	})
	return meta, active, nil
}

func (s *Server) serveMappedMedia(w http.ResponseWriter, r *http.Request, m *mapping) {
	started := time.Now()
	sid := newSessionID()
	rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
	spec := ParseRangeHeader(rangeHdr)

	fallback := func(reason string) {
		s.events.add(Event{Kind: "media-route", Session: sid, Method: r.Method, Range: compactRange(rangeHdr), Msg: "passthrough: " + reason})
		s.passThrough(w, r, m, sid, started, "passthrough", rangeHdr)
	}

	// Only a single explicit byte range is aggregated. Everything else is
	// transparently passed through on one fixed exit.
	if !s.cfg.Aggregate || len(s.exits) < 2 {
		fallback("aggregation disabled")
		return
	}
	if r.Header.Get("If-Range") != "" {
		fallback("if-range header")
		return
	}
	if !spec.IsRange || !spec.SyntaxOK || spec.Multi {
		fallback("non-single-range")
		return
	}
	meta, active, err := s.probeMetadata(r.Context(), m, r.Header)
	if err != nil || meta == nil || len(active) < 2 {
		fallback("metadata probe failed or single exit")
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
	wroteAny, err := s.aggregate(w, r, m, meta, active, sid, started, rangeHdr, rangeStart, rangeEnd)
	if err != nil && !wroteAny {
		s.events.add(Event{Kind: "media-route", Session: sid, Error: sanitizeErr(err), Msg: "aggregate failed before first byte; passthrough"})
		s.passThrough(w, r, m, sid, started, "passthrough", rangeHdr)
	}
}

type chunkResult struct {
	idx          int
	start, end   int64
	data         []byte
	owner        string
	exitName     string
	attempts     int
	err          error
	firstStarted time.Time
	ended        time.Time
}

type chunkTry struct {
	e             *Exit
	ok            bool
	buf           *[]byte
	data          []byte
	upBytes       int64
	started       time.Time
	ended         time.Time
	err           error
	status        int
}

// tryChunk performs one ranged attempt against a single exit without updating
// session/exit statistics; callers record only the attempts they keep.
func (s *Server) tryChunk(ctx context.Context, m *mapping, meta *mediaMeta, e *Exit,
	cStart, cEnd int64, expected int, clientHdr http.Header) *chunkTry {

	tr := &chunkTry{e: e, started: time.Now()}
	bufPtr := s.getBufFor()
	buf := (*bufPtr)[:expected]
	actx, cancel := context.WithTimeout(ctx, s.cfg.ChunkTimeout())
	hdr := externalHeaders(clientHdr, fmt.Sprintf("bytes=%d-%d", cStart, cEnd))
	resp, err := s.mediaRoundTrip(actx, e, m, hdr)
	var failErr error
	if err != nil {
		failErr = err
	} else {
		tr.status = resp.StatusCode
		ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
		crs, cre, tot, okCR := ParseContentRange(resp.Header.Get("Content-Range"))
		switch {
		case resp.StatusCode != http.StatusPartialContent:
			failErr = fmt.Errorf("unexpected status %d", resp.StatusCode)
			_, _ = io.CopyN(io.Discard, resp.Body, 512)
		case !okCR || crs != cStart || cre != cEnd || tot != meta.total:
			failErr = errors.New("content-range mismatch")
		case ce != "" && ce != "identity":
			failErr = fmt.Errorf("content-encoding %s", ce)
		case meta.etag != "" && resp.Header.Get("ETag") != meta.etag:
			failErr = errors.New("etag mismatch")
		case meta.lastModified != "" && resp.Header.Get("Last-Modified") != meta.lastModified:
			failErr = errors.New("last-modified mismatch")
		case resp.ContentLength >= 0 && resp.ContentLength != int64(expected):
			failErr = fmt.Errorf("content-length mismatch %d!=%d", resp.ContentLength, expected)
		}
		if failErr == nil {
			n, rerr := io.ReadFull(resp.Body, buf)
			tr.upBytes = int64(n)
			if rerr != nil {
				failErr = fmt.Errorf("short read %d/%d", n, expected)
			} else {
				var extra [1]byte
				en, _ := resp.Body.Read(extra[:])
				if en > 0 {
					tr.upBytes++
					failErr = errors.New("extra bytes beyond range")
				} else {
					tr.ok = true
				}
			}
		}
		resp.Body.Close()
	}
	cancel()
	tr.ended = time.Now()
	if tr.ok {
		tr.buf = bufPtr
		tr.data = buf
	} else {
		tr.err = failErr
		s.putBuf(bufPtr)
	}
	return tr
}

func (s *Server) recordChunkFailure(tr *chunkTry, sess *sessionRun, sid string, cStart, cEnd int64, attempt int) {
	elapsed := tr.ended.Sub(tr.started)
	sess.recordAttempt(tr.e.Name, tr.started, tr.ended, tr.upBytes, false)
	tr.e.recordAttempt(tr.upBytes, elapsed, false)
	s.events.add(Event{Kind: "chunk", Session: sid, Exit: tr.e.Name, Status: tr.status, Range: fmt.Sprintf("%d-%d", cStart, cEnd), Attempt: attempt, MS: elapsed.Milliseconds(), Error: sanitizeErr(tr.err)})
}

// raceFirstAttempt runs the owner attempt and, once hedgeDelay elapses without
// completion, starts a speculative attempt on another healthy exit. The first
// success wins; the losing request is canceled and its buffer released without
// being counted as an upstream failure. This prevents one degraded exit from
// stalling ordered delivery (head-of-line blocking).
func (s *Server) raceFirstAttempt(ctx context.Context, m *mapping, meta *mediaMeta, active []*Exit, owner *Exit,
	cStart, cEnd int64, expected int, clientHdr http.Header, sess *sessionRun, delay time.Duration) (winner *chunkTry, failed []*chunkTry) {

	raceCtx, raceCancel := context.WithCancel(ctx)
	defer raceCancel()

	primCh := make(chan *chunkTry, 1)
	sess.addBuffered(int64(expected))
	go func() {
		tr := s.tryChunk(raceCtx, m, meta, owner, cStart, cEnd, expected, clientHdr)
		if !tr.ok {
			sess.addBuffered(-int64(expected))
		}
		primCh <- tr
	}()

	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case tr := <-primCh:
		if tr.ok || ctx.Err() == nil {
			return tr, nil
		}
		return nil, nil
	case <-timer.C:
		// primary is slow; launch a hedged attempt on another exit
	case <-ctx.Done():
		raceCancel()
		<-primCh
		return nil, nil
	}

	var backup *Exit
	for _, cand := range active {
		if cand != owner {
			backup = cand
			break
		}
	}
	backupCh := make(chan *chunkTry, 1)
	sess.addBuffered(int64(expected))
	go func() {
		tr := s.tryChunk(raceCtx, m, meta, backup, cStart, cEnd, expected, clientHdr)
		if !tr.ok {
			sess.addBuffered(-int64(expected))
		}
		backupCh <- tr
	}()

	pendingPrim, pendingBackup := true, true
	for pendingPrim || pendingBackup {
		if winner != nil && raceCtx.Err() == nil {
			raceCancel()
		}
		select {
		case tr := <-primCh:
			pendingPrim = false
			if winner == nil {
				if tr.ok {
					winner = tr
					traceCancel()
				} else if ctx.Err() == nil && !errors.Is(tr.err, context.Canceled) {
					failed = append(failed, tr)
				}
			}
		case tr := <-backupCh:
			pendingBackup = false
			if winner == nil {
				if tr.ok {
					winner = tr
					raceCancel()
				} else if ctx.Err() == nil && !errors.Is(tr.err, context.Canceled) {
					failed = append(failed, tr)
				}
			}
		case <-ctx.Done():
			traceCancel()
			if pendingPrim {
				pendingPrim = false
				<-primCh
			}
			if pendingBackup {
				pendingBackup = false
				<-backupCh
			}
			return nil, failed
		}
	}
	if winner != nil {
		return winner, failed
	}
	if len(failed) > 0 {
		return failed[len(failed)-1], failed[:len(failed)-1]
	}
	return nil, nil
}

// fetchChunk downloads and validates one chunk, preferring owner and retrying
// on the other healthy exit when the preferred one fails.
func (s *Server) fetchChunk(ctx context.Context, m *mapping, meta *mediaMeta, active []*Exit, owner *Exit,
	idx int, cStart, cEnd int64, expected int, sess *sessionRun, clientHdr http.Header, sid string) *chunkResult {

	res := &chunkResult{idx: idx, start: cStart, end: cEnd, owner: owner.Name, firstStarted: time.Now()}
	const maxAttempts = 4
	hedgeDelay := s.cfg.HedgeDelay()
	choose := func(attempt int) *Exit {
		if attempt%2 == 1 {
			return owner
		}
		for _, cand := range active {
			if cand != owner {
				return cand
			}
		}
		return owner
	}
	for attempt := 1; attempt <= maxAttempts; {
		if ctx.Err() != nil {
			res.err = ctx.Err()
			return res
		}
		var tr *chunkTry
		var extraFailed []*chunkTry
		if attempt == 1 && hedgeDelay > 0 && len(active) >= 2 {
			tr, extraFailed = s.raceFirstAttempt(ctx, m, meta, active, owner, cStart, cEnd, expected, clientHdr, sess, hedgeDelay)
		} else {
			e := choose(attempt)
			sess.addBuffered(int64(expected))
			tr = s.tryChunk(ctx, m, meta, e, cStart, cEnd, expected, clientHdr)
			if !tr.ok {
				sess.addBuffered(-int64(expected))
			}
		}
		res.attempts = attempt + len(extraFailed)
		for i, ft := range extraFailed {
			s.recordChunkFailure(ft, sess, sid, cStart, cEnd, attempt+i)
		}
		if ctx.Err() != nil {
			res.err = ctx.Err()
			return res
		}
		if tr == nil {
			res.err = errors.New("chunk canceled")
			if ctx.Err() != nil {
				res.err = ctx.Err()
			}
			return res
		}
		elapsed := tr.ended.Sub(tr.started)
		sess.recordAttempt(tr.e.Name, tr.started, tr.ended, tr.upBytes, tr.ok)
		tr.e.recordAttempt(tr.upBytes, elapsed, tr.ok)
		if tr.ok {
			res.data = tr.data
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
		errText := sanitizeErr(failErr)
		if ctx.Err() != nil {
			errText = "canceled"
			failErr = ctx.Err()
		}
		s.events.add(Event{Kind: "chunk", Session: sid, Exit: tr.e.Name, Status: tr.status, Range: fmt.Sprintf("%d-%d", cStart, cEnd), Attempt: res.attempts, MS: elapsed.Milliseconds(), Error: errText})
		if ctx.Err() != nil {
			res.err = ctx.Err()
			return res
		}
		if res.attempts < maxAttempts {
			sess.addRetry()
			select {
			case <-time.After(time.Duration(res.attempts*100) * time.Millisecond):
			case <-ctx.Done():
				res.err = ctx.Err()
				return res
			}
			attempt = res.attempts + 1
		} else {
			res.err = failErr
			return res
		}
	}
	return res
}


// aggregate streams [rangeStart, rangeEnd] as one ordered HTTP 206 response,
// downloading disjoint chunks in parallel through the healthy exits.
// It returns wroteAny=true once any response byte has been committed.
func (s *Server) aggregate(w http.ResponseWriter, r *http.Request, m *mapping, meta *mediaMeta, active []*Exit,
	sid string, started time.Time, rangeHdr string, rangeStart, rangeEnd int64) (wroteAny bool, retErr error) {

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	chunkSize := s.cfg.ChunkSize()
	totalLen := rangeEnd - rangeStart + 1
	totalChunks := int((totalLen + chunkSize - 1) / chunkSize)
	if totalChunks <= 0 {
		return false, errors.New("empty range")
	}
	maxSlots := int(s.cfg.WindowBytes() / chunkSize)
	if maxSlots < len(active)*s.cfg.ExitConcurrency {
		maxSlots = len(active) * s.cfg.ExitConcurrency
	}
	if maxSlots > 32 {
		maxSlots = 32
	}
	slots := make(chan struct{}, maxSlots)
	chs := make([]chan *chunkResult, totalChunks)
	for i := range chs {
		chs[i] = make(chan *chunkResult, 1)
	}

	clientHdr := externalHeaders(r.Header, "")
	sess := newSessionRun(sid, "aggregate", compactRange(rangeHdr), started, exitNames(active), chunkSize, true)
	sess.setMeta(meta.total, totalLen)
	sess.setTotalChunks(totalChunks)
	s.registerSession(sess)
	finished := false
	defer func() {
		if !finished {
			sess.finish("aborted")
			s.finishSession(sess)
		}
	}()

	var nextIdx atomic.Int64
	nextIdx.Store(-1)
	var wg sync.WaitGroup
	for _, e := range active {
		for c := 0; c < s.cfg.ExitConcurrency; c++ {
			wg.Add(1)
			go func(owner *Exit) {
				defer wg.Done()
				for {
					select {
					case slots <- struct{}{}:
					case <-ctx.Done():
						return
					}
					idx := int(nextIdx.Add(1))
					if idx >= totalChunks {
						<-slots
						return
					}
					cStart := rangeStart + int64(idx)*chunkSize
					cEnd := cStart + chunkSize - 1
					if cEnd > rangeEnd {
						cEnd = rangeEnd
					}
					expected := int(cEnd - cStart + 1)
					res := s.fetchChunk(ctx, m, meta, active, owner, idx, cStart, cEnd, expected, sess, clientHdr, sid)
					chs[idx] <- res
				}
			}(e)
		}
	}

	headerSent := false
	nextWrite := 0
	for ; nextWrite < totalChunks; nextWrite++ {
		select {
		case res := <-chs[nextWrite]:
			if res.err != nil {
				cancel()
				wg.Wait()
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
			n, werr := w.Write(res.data)
			if n > 0 {
				rec := ChunkRecord{
					Idx: res.idx, Start: res.start, End: res.end, Exit: res.exitName,
					Attempts: res.attempts,
					StartMS:  res.firstStarted.Sub(started).Milliseconds(),
					EndMS:    res.ended.Sub(started).Milliseconds(),
				}
				sess.recordDeliveredChunk(res.exitName, int64(n), rec)
			}
			sess.addBuffered(-int64(len(res.data)))
			s.putBuf(&res.data)
			<-slots
			if werr != nil {
				cancel()
				wg.Wait()
				sess.finish("client_canceled")
				finished = true
				s.finishSession(sess)
				return true, werr
			}
		case <-ctx.Done():
			cancel()
			wg.Wait()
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
	wg.Wait()
	sess.mu.Lock()
	sess.deliveredRange = FormatContentRange(rangeStart, rangeEnd, meta.total)
	sess.mu.Unlock()
	sess.finish("ok")
	finished = true
	s.finishSession(sess)
	// final summary event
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
// It is the safe fallback for disabled aggregation, non-single-range requests,
// metadata failures, single-exit degradation and any pre-first-byte failure.
func (s *Server) passThrough(w http.ResponseWriter, r *http.Request, m *mapping, sid string, started time.Time, mode, rangeHdr string) {
	clientIP := remoteIP(r.RemoteAddr)
	_ = clientIP
	var lastErr error
	for _, e := range s.exits {
		if r.Context().Err() != nil {
			break
		}
		actx, cancel := context.WithCancel(r.Context())
		hdr := externalHeaders(r.Header, rangeHdr)
		resp, err := s.mediaRoundTrip(actx, e, m, hdr)
		if err != nil {
			cancel()
			lastErr = err
			s.events.add(Event{Kind: "media-passthrough", Session: sid, Method: r.Method, Range: compactRange(rangeHdr), Exit: e.Name, Error: sanitizeErr(err)})
			continue
		}
		sess := newSessionRun(sid, "passthrough", compactRange(rangeHdr), started, []string{e.Name}, 0, false)
		if crs, cre, tot, ok := ParseContentRange(resp.Header.Get("Content-Range")); ok && crs >= 0 {
			sess.setMeta(tot, cre-crs+1)
			sess.mu.Lock()
			sess.deliveredRange = FormatContentRange(crs, cre, tot)
			sess.mu.Unlock()
		} else if resp.ContentLength >= 0 {
			sess.setMeta(resp.ContentLength, resp.ContentLength)
		}
		s.registerSession(sess)
		copyMediaHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		var written int64
		ttfbSet := false
		status := "ok"
		if r.Method != http.MethodHead {
			buf := make([]byte, 64*1024)
			for {
				n, rerr := resp.Body.Read(buf)
				if n > 0 {
					if !ttfbSet {
						sess.setFirstByte(time.Since(started))
						ttfbSet = true
					}
					wn, werr := w.Write(buf[:n])
					if wn > 0 {
						written += int64(wn)
						sess.addDelivered(int64(wn))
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
		sess.recordPassThrough(e.Name, written, started, time.Now())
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
