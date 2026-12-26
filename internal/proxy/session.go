package proxy

import (
	"crypto/rand"
	"time"
)

func newSessionID() string {
	const hexdigits = "0123456789abcdef"
	var b [6]byte
	_, _ = rand.Read(b[:])
	out := make([]byte, 12)
	for i, v := range b {
		out[i*2] = hexdigits[v>>4]
		out[i*2+1] = hexdigits[v&0xf]
	}
	return string(out)
}

func (s *sessionRun) setMeta(total, requested int64) {
	s.mu.Lock()
	s.total = total
	s.requested = requested
	s.mu.Unlock()
}

func (s *sessionRun) setTotalChunks(n int) {
	s.mu.Lock()
	s.chunksTotal = n
	s.mu.Unlock()
}

func (s *sessionRun) setFirstByte(d time.Duration) {
	s.mu.Lock()
	if s.firstByteAt.IsZero() {
		s.firstByteAt = time.Now()
		s.ttfb = d
	}
	s.mu.Unlock()
}

// recordAttempt adds the active interval and upstream byte accounting for one
// upstream chunk attempt (successful or not).
func (s *sessionRun) recordAttempt(exit string, st, en time.Time, upBytes int64, ok bool) {
	s.mu.Lock()
	t := s.ensureExit(exit)
	t.UpstreamBytes += upBytes
	if ok {
		t.ChunksOK++
	} else {
		t.ChunksFailed++
		s.chunksFailed++
	}
	if !en.After(st) {
		en = st.Add(time.Millisecond)
	}
	t.Intervals = append(t.Intervals, interval{Start: st, End: en})
	t.ActiveMS = totalIntervalMS(t.Intervals)
	s.mu.Unlock()
}

func (s *sessionRun) addRetry() {
	s.mu.Lock()
	s.retries++
	s.mu.Unlock()
}

// recordDeliveredChunk accounts bytes actually written to the client.
func (s *sessionRun) recordDeliveredChunk(exit string, n int64, rec ChunkRecord) {
	s.mu.Lock()
	s.delivered += n
	s.chunksOK++
	t := s.ensureExit(exit)
	t.DeliveredBytes += n
	if s.recordChunks && len(s.chunkLog) < 20000 {
		s.chunkLog = append(s.chunkLog, rec)
	}
	s.mu.Unlock()
}

func (s *sessionRun) addDelivered(n int64) {
	s.mu.Lock()
	s.delivered += n
	s.mu.Unlock()
}

func (s *sessionRun) recordPassThrough(exit string, bytes int64, st, en time.Time) {
	s.mu.Lock()
	t := s.ensureExit(exit)
	t.DeliveredBytes = bytes
	t.UpstreamBytes = bytes
	if !en.After(st) {
		en = st.Add(time.Millisecond)
	}
	t.Intervals = append(t.Intervals, interval{Start: st, End: en})
	t.ActiveMS = totalIntervalMS(t.Intervals)
	s.mu.Unlock()
}

func (s *sessionRun) addBuffered(delta int64) {
	s.mu.Lock()
	s.buffered += delta
	if s.buffered > s.peakBuffered {
		s.peakBuffered = s.buffered
	}
	s.mu.Unlock()
}

func (s *sessionRun) finish(status string) {
	s.mu.Lock()
	if s.status == "running" {
		s.status = status
	}
	s.mu.Unlock()
}

