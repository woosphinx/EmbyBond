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

// addIntervalLocked inserts [st,en) into a sorted, merged per-exit union. This
// keeps interval storage proportional to active bursts rather than request
// count and makes overlap calculations exact for concurrent connections on the
// same exit.
func (s *sessionRun) addIntervalLocked(exit string, st, en time.Time) *exitTrace {
	if !en.After(st) {
		en = st.Add(time.Millisecond)
	}
	t := s.ensureExit(exit)
	if len(t.Intervals) == 0 {
		t.Intervals = []interval{{Start: st, End: en}}
	} else {
		merged := make([]interval, 0, len(t.Intervals)+1)
		inserted := false
		for _, iv := range t.Intervals {
			switch {
			case iv.End.Before(st):
				merged = append(merged, iv)
			case en.Before(iv.Start):
				if !inserted {
					merged = append(merged, interval{Start: st, End: en})
					inserted = true
				}
				merged = append(merged, iv)
			default:
				if iv.Start.Before(st) {
					st = iv.Start
				}
				if iv.End.After(en) {
					en = iv.End
				}
			}
		}
		if !inserted {
			merged = append(merged, interval{Start: st, End: en})
		}
		t.Intervals = merged
	}
	t.ActiveMS = totalIntervalMS(t.Intervals)
	return t
}

// recordAttempt adds the active interval and upstream byte accounting for one
// upstream chunk attempt (successful or failed).
func (s *sessionRun) recordAttempt(exit string, st, en time.Time, upBytes int64, ok bool) {
	s.mu.Lock()
	t := s.addIntervalLocked(exit, st, en)
	t.UpstreamBytes += upBytes
	if ok {
		t.ChunksOK++
	} else {
		t.ChunksFailed++
		s.chunksFailed++
	}
	s.mu.Unlock()
}

// recordDiscarded accounts traffic from a hedged attempt that lost the race or
// was canceled after the winner completed. It is redundant traffic, not a line
// failure, and is excluded from ChunksFailed.
func (s *sessionRun) recordDiscarded(exit string, st, en time.Time, upBytes int64) {
	s.mu.Lock()
	t := s.addIntervalLocked(exit, st, en)
	t.UpstreamBytes += upBytes
	t.HedgeBytes += upBytes
	t.HedgeAttempts++
	s.mu.Unlock()
}

func (s *sessionRun) addRetry() {
	s.mu.Lock()
	s.retries++
	s.mu.Unlock()
}

func (s *sessionRun) addErrorBytes(n int64) {
	s.mu.Lock()
	s.errorBytes += n
	s.mu.Unlock()
}

const maxChunkLogEntries = 128

// recordDeliveredChunk accounts bytes actually written to the client. The
// detailed per-chunk log is a bounded ring; cumulative counters stay exact.
func (s *sessionRun) recordDeliveredChunk(exit string, n int64, rec ChunkRecord) {
	s.mu.Lock()
	s.delivered += n
	s.chunksOK++
	t := s.ensureExit(exit)
	t.DeliveredBytes += n
	if s.recordChunks {
		if len(s.chunkLog) >= maxChunkLogEntries {
			copy(s.chunkLog, s.chunkLog[1:])
			s.chunkLog[maxChunkLogEntries-1] = rec
		} else {
			s.chunkLog = append(s.chunkLog, rec)
		}
	}
	cb := s.onDelivered
	s.mu.Unlock()
	if cb != nil {
		cb(exit, n)
	}
}

func (s *sessionRun) setAdaptive(rep *AdaptiveReport) {
	if rep == nil {
		return
	}
	s.mu.Lock()
	cp := *rep
	cp.Exits = append([]AdaptiveExitReport(nil), rep.Exits...)
	s.adaptive = &cp
	s.mu.Unlock()
}

func (s *sessionRun) snapshotDeliveredMbps(now time.Time) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.delivered <= 0 {
		return 0
	}
	d := now.Sub(s.started)
	if d < time.Second {
		d = time.Second
	}
	return float64(s.delivered*8) / d.Seconds() / 1e6
}

func (s *sessionRun) setWriterBusy(busy bool) {
	if busy {
		s.writerBusyNano.Store(time.Now().UnixNano())
	} else {
		start := s.writerBusyNano.Swap(0)
		if start != 0 {
			s.writeBusyTotalNanos.Add(time.Now().UnixNano() - start)
		}
	}
}

func (s *sessionRun) writerBusyTotalNanos() int64 {
	total := s.writeBusyTotalNanos.Load()
	if start := s.writerBusyNano.Load(); start != 0 {
		total += time.Now().UnixNano() - start
	}
	return total
}

func (s *sessionRun) writerStallDuration() time.Duration {
	v := s.writerBusyNano.Load()
	if v == 0 {
		return 0
	}
	return time.Since(time.Unix(0, v))
}

func (s *sessionRun) addDelivered(n int64) {
	s.mu.Lock()
	s.delivered += n
	s.mu.Unlock()
}

// recordPassThrough accounts one transparent pass-through response. upstream
// counts bytes actually read from the upstream (including HTTP error bodies);
// delivered counts only valid media bytes written to the client. Error bodies
// are tracked separately and never counted as delivered media.
func (s *sessionRun) recordPassThrough(exit string, upstream, delivered, errBytes int64, st, en time.Time) {
	s.mu.Lock()
	t := s.addIntervalLocked(exit, st, en)
	t.DeliveredBytes += delivered
	t.UpstreamBytes += upstream
	s.errorBytes += errBytes
	s.upstreamExtra += upstream - delivered - errBytes
	if s.upstreamExtra < 0 {
		s.upstreamExtra = 0
	}
	cb := s.onDelivered
	s.mu.Unlock()
	if cb != nil && delivered > 0 {
		cb(exit, delivered)
	}
}

func (s *sessionRun) addBuffered(delta int64) {
	s.mu.Lock()
	s.buffered += delta
	if s.buffered < 0 {
		s.buffered = 0
	}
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
