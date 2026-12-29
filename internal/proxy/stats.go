package proxy

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Event is a privacy-sanitized log record. It never contains full URLs, tokens,
// cookies, query strings or account names.
type Event struct {
	Time         string `json:"time"`
	Kind         string `json:"kind"`
	Session      string `json:"session,omitempty"`
	Method       string `json:"method,omitempty"`
	Category     string `json:"category,omitempty"`
	Status       int    `json:"status,omitempty"`
	Range        string `json:"range,omitempty"`
	ContentRange string `json:"content_range,omitempty"`
	RedirectHost string `json:"redirect_host,omitempty"`
	RedirectMode string `json:"redirect_mode,omitempty"`
	Exit         string `json:"exit,omitempty"`
	Attempt      int    `json:"attempt,omitempty"`
	Bytes        int64  `json:"bytes,omitempty"`
	Error        string `json:"error,omitempty"`
	MS           int64  `json:"ms,omitempty"`
	Msg          string `json:"msg,omitempty"`
}

type eventRing struct {
	mu          sync.Mutex
	items       []Event
	max         int
	out         io.Writer
	outMu       sync.Mutex
	write       bool
	writeFilter func(Event) bool
}

func newEventRing(max int, write bool) *eventRing {
	return &eventRing{max: max, out: os.Stdout, write: write}
}

func (r *eventRing) add(ev Event) {
	if ev.Time == "" {
		ev.Time = time.Now().UTC().Format(time.RFC3339Nano)
	}
	r.mu.Lock()
	r.items = append(r.items, ev)
	if len(r.items) > r.max {
		r.items = r.items[len(r.items)-r.max:]
	}
	r.mu.Unlock()
	if r.write && (r.writeFilter == nil || r.writeFilter(ev)) {
		b, _ := json.Marshal(ev)
		r.outMu.Lock()
		r.out.Write(append(b, '\n'))
		r.outMu.Unlock()
	}
}

func (r *eventRing) recent() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Event, len(r.items))
	copy(out, r.items)
	return out
}

// interval is a [start,end) wall-clock span during which an exit was actively
// downloading part of a session.
type interval struct {
	Start time.Time
	End   time.Time
}

type exitTrace struct {
	ChunksOK       int        `json:"chunks_ok"`
	ChunksFailed   int        `json:"chunks_failed"`
	DeliveredBytes int64      `json:"delivered_bytes"`
	UpstreamBytes  int64      `json:"upstream_bytes"`
	HedgeBytes     int64      `json:"hedge_bytes,omitempty"`
	HedgeAttempts  int        `json:"hedge_attempts,omitempty"`
	ErrorBytes     int64      `json:"error_bytes,omitempty"`
	Retries        int        `json:"retries"`
	ActiveMS       int64      `json:"active_ms"`
	Intervals      []interval `json:"-"`
}

// SessionSummary is the public, sanitized snapshot of one media request.
type SessionSummary struct {
	ID             string `json:"id"`
	MediaSessionID string `json:"media_session_id,omitempty"`
	ItemID         string `json:"item_id,omitempty"`
	MediaKey       string `json:"-"`
	StartedAt      string `json:"started_at"`
	DurationMS     int64  `json:"duration_ms"`
	Active         bool   `json:"active,omitempty"`
	Status         string `json:"status,omitempty"`
	Mode           string `json:"mode"`
	Range          string `json:"range"`
	DeliveredRange string `json:"delivered_range,omitempty"`
	Total          int64  `json:"total,omitempty"`
	RequestedBytes int64  `json:"requested_bytes,omitempty"`
	DeliveredBytes int64  `json:"delivered_bytes"`
	// DeliveredMbps is a legacy cumulative average (delivered bytes / session
	// wall duration). It is NOT used for adaptive decisions.
	DeliveredMbps float64 `json:"delivered_mbps"`
	// DeliveredRecentMbps is the actual ordered client delivery rate over the
	// recent 5-second window (includes client backpressure pauses).
	DeliveredRecentMbps float64               `json:"delivered_recent_mbps"`
	UpstreamBytes       int64                 `json:"upstream_bytes,omitempty"`
	RedundantBytes      int64                 `json:"redundant_bytes,omitempty"`
	HedgeBytes          int64                 `json:"hedge_bytes,omitempty"`
	ErrorBytes          int64                 `json:"error_bytes,omitempty"`
	ConfiguredAggregate bool                  `json:"configured_aggregate"`
	ActualAggregate     bool                  `json:"actual_aggregate"`
	DualExitDelivered   bool                  `json:"dual_exit_delivered"`
	ParallelDelivered   bool                  `json:"parallel_delivered"`
	TTFBMS              int64                 `json:"ttfb_ms"`
	ExitNames           []string              `json:"exit_names,omitempty"`
	Exits               map[string]*exitTrace `json:"exits,omitempty"`
	ChunksTotal         int                   `json:"chunks_total,omitempty"`
	ChunksOK            int                   `json:"chunks_ok,omitempty"`
	ChunksFailed        int                   `json:"chunks_failed,omitempty"`
	Retries             int                   `json:"retries,omitempty"`
	OverlapMS           int64                 `json:"overlap_ms,omitempty"`
	OverlapRatio        float64               `json:"overlap_ratio,omitempty"`
	ChunkSizeKB         int                   `json:"chunk_size_kb,omitempty"`
	PeakBufferedBytes   int64                 `json:"peak_buffered_bytes,omitempty"`
	RescueCount         int64                 `json:"rescue_count,omitempty"`
	ChunkLog            []ChunkRecord         `json:"chunk_log,omitempty"`
	Adaptive            *AdaptiveReport       `json:"adaptive,omitempty"`
}

// ChunkRecord is a compact audit record for one successfully delivered chunk.
type ChunkRecord struct {
	Idx   int64  `json:"idx"`
	Start int64  `json:"start"`
	End   int64  `json:"end"`
	Exit  string `json:"exit"`
	OK    bool   `json:"ok,omitempty"`
	// attempts detail count only
	Attempts int   `json:"attempts,omitempty"`
	StartMS  int64 `json:"start_ms"` // relative to session start
	EndMS    int64 `json:"end_ms"`
}

type sessionRun struct {
	mu sync.Mutex

	id               string
	mediaSessionID   string
	clientIP         string
	itemID           string
	mediaKey         string
	started          time.Time
	adaptiveCtx      context.Context
	status           string
	mode             string
	rangeHdr         string
	deliveredRange   string
	total            int64
	requested        int64
	delivered        int64
	ttfb             time.Duration
	firstByteAt      time.Time
	exits            map[string]*exitTrace
	exitNames        []string
	chunksTotal      int
	chunksOK         int
	chunksFailed     int
	retries          int
	chunkSize        int64
	peakBuffered     int64
	buffered         int64
	errorBytes       int64
	upstreamExtra    int64
	chunkLog         []ChunkRecord
	recordChunks     bool
	adaptive         *AdaptiveReport
	onDelivered      func(exitName string, n int64)
	deliveredSamples []deliveredSample
	// bufferCap bounds this session's buffered bytes to window_mb when >0.
	bufferCap int64

	// writerBusyNano is non-zero while the downstream ResponseWriter.Write is
	// blocked/in progress; a long duration is client backpressure, not upstream
	// bandwidth shortage.
	writerBusyNano      atomic.Int64
	writeBusyTotalNanos atomic.Int64
	// headWaitNanos accumulates ordered-delivery wait for the next chunk after
	// response headers/first chunk were sent (excludes startup).
	headWaitNanos atomic.Int64
	// headWaitStart is the UnixNano timestamp of an in-progress ordered wait.
	headWaitStart atomic.Int64
	// rescueCount counts successful key-chunk rescue starts.
	rescueCount atomic.Int64
}

type deliveredSample struct {
	at    time.Time
	bytes int64
}

func newSessionRun(id, mode, rangeHdr string, started time.Time, exits []string, chunkSize int64, recordChunks bool) *sessionRun {
	s := &sessionRun{
		id: id, started: started, mode: mode, rangeHdr: rangeHdr,
		status: "running", exits: map[string]*exitTrace{},
		exitNames: exits, chunkSize: chunkSize, recordChunks: recordChunks,
	}
	for _, n := range exits {
		s.exits[n] = &exitTrace{}
	}
	return s
}

func (s *sessionRun) ensureExit(name string) *exitTrace {
	t, ok := s.exits[name]
	if !ok {
		t = &exitTrace{}
		s.exits[name] = t
		s.exitNames = append(s.exitNames, name)
	}
	return t
}

func (s *sessionRun) addInterval(exit string, st, en time.Time) {
	s.mu.Lock()
	s.addIntervalLocked(exit, st, en)
	s.mu.Unlock()
}

func totalIntervalMS(iv []interval) int64 {
	var ms int64
	for _, i := range iv {
		if i.End.After(i.Start) {
			ms += i.End.Sub(i.Start).Milliseconds()
		}
	}
	return ms
}

// unionIntervals sorts and merges one exit's intervals so overlapping or
// duplicate connections on the same exit are counted only once.
func unionIntervals(in []interval) []interval {
	if len(in) == 0 {
		return nil
	}
	cp := make([]interval, 0, len(in))
	for _, iv := range in {
		if iv.End.After(iv.Start) {
			cp = append(cp, iv)
		}
	}
	if len(cp) == 0 {
		return nil
	}
	sort.Slice(cp, func(i, j int) bool { return cp[i].Start.Before(cp[j].Start) })
	out := []interval{cp[0]}
	for _, iv := range cp[1:] {
		last := &out[len(out)-1]
		if !iv.Start.After(last.End) {
			if iv.End.After(last.End) {
				last.End = iv.End
			}
		} else {
			out = append(out, iv)
		}
	}
	return out
}

// overlapMS computes the wall time during which at least two distinct exits
// were simultaneously active. Each exit's intervals are unioned first so
// multiple concurrent connections on one exit never masquerade as two lines.
func overlapMS(ivs [][]interval) int64 {
	type endpoint struct {
		t     time.Time
		delta int
	}
	var eps []endpoint
	for _, list := range ivs {
		for _, iv := range unionIntervals(list) {
			eps = append(eps, endpoint{iv.Start, +1}, endpoint{iv.End, -1})
		}
	}
	if len(eps) < 2 {
		return 0
	}
	sort.SliceStable(eps, func(i, j int) bool {
		if eps[i].t.Equal(eps[j].t) {
			// process end (-1) before start (+1) at the same instant
			return eps[i].delta < eps[j].delta
		}
		return eps[i].t.Before(eps[j].t)
	})
	activeExits := 0
	var total time.Duration
	var last time.Time
	for _, ep := range eps {
		if activeExits >= 2 && !last.IsZero() {
			total += ep.t.Sub(last)
		}
		activeExits += ep.delta
		last = ep.t
	}
	if total < 0 {
		return 0
	}
	ms := total.Milliseconds()
	if total > 0 && ms == 0 {
		// Preserve the fact that two exits overlapped even when their interval
		// is shorter than one millisecond on localhost.
		ms = 1
	}
	return ms
}

func (s *sessionRun) snapshot() SessionSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

func (s *sessionRun) snapshotLocked() SessionSummary {
	end := time.Now()
	if s.status != "running" && !s.firstByteAt.IsZero() && s.delivered == 0 {
		end = s.started
	}
	dur := end.Sub(s.started)
	if dur < 0 {
		dur = 0
	}
	ss := SessionSummary{
		ID: s.id, MediaSessionID: s.mediaSessionID, ItemID: s.itemID, MediaKey: s.mediaKey,
		StartedAt: s.started.UTC().Format(time.RFC3339Nano), DurationMS: dur.Milliseconds(),
		Active: s.status == "running", Status: s.status, Mode: s.mode, Range: s.rangeHdr,
		DeliveredRange: s.deliveredRange, Total: s.total, RequestedBytes: s.requested,
		DeliveredBytes: s.delivered, TTFBMS: s.ttfb.Milliseconds(), ExitNames: append([]string(nil), s.exitNames...),
		ChunksTotal: s.chunksTotal, ChunksOK: s.chunksOK, ChunksFailed: s.chunksFailed, Retries: s.retries,
		ChunkSizeKB: int(s.chunkSize / 1024), PeakBufferedBytes: s.peakBuffered,
		RescueCount:         s.rescueCount.Load(),
		ErrorBytes:          s.errorBytes,
		ConfiguredAggregate: s.mode == "aggregate" && len(s.exitNames) >= 2,
	}
	if s.delivered > 0 && dur > 0 {
		ss.DeliveredMbps = float64(s.delivered*8) / dur.Seconds() / 1e6
		ss.DeliveredRecentMbps = round1(s.recentDeliveredMbpsLocked(end, deliveredWindow))
	}
	exits := map[string]*exitTrace{}
	var lists [][]interval
	var upstreamTotal, hedgeTotal int64
	var deliveredExits int
	for _, n := range s.exitNames {
		t := s.exits[n]
		cp := *t
		cp.Intervals = append([]interval(nil), unionIntervals(t.Intervals)...)
		exits[n] = &cp
		lists = append(lists, cp.Intervals)
		upstreamTotal += cp.UpstreamBytes
		hedgeTotal += cp.HedgeBytes
		if cp.DeliveredBytes > 0 {
			deliveredExits++
		}
	}
	ss.Exits = exits
	ss.UpstreamBytes = upstreamTotal
	ss.HedgeBytes = hedgeTotal
	ss.RedundantBytes = upstreamTotal - s.delivered - s.errorBytes
	if ss.RedundantBytes < 0 {
		ss.RedundantBytes = 0
	}
	ss.ActualAggregate = ss.ConfiguredAggregate && s.delivered > 0
	ss.DualExitDelivered = deliveredExits >= 2
	ss.ParallelDelivered = ss.DualExitDelivered && ss.OverlapMS > 0
	if len(lists) >= 2 {
		ss.OverlapMS = overlapMS(lists)
		var minActive int64 = -1
		for _, l := range lists {
			ms := totalIntervalMS(l)
			if minActive < 0 || ms < minActive {
				minActive = ms
			}
		}
		if minActive > 0 {
			ss.OverlapRatio = float64(ss.OverlapMS) / float64(minActive)
		}
		ss.ParallelDelivered = ss.DualExitDelivered && ss.OverlapMS > 0
	}
	if s.recordChunks {
		ss.ChunkLog = append([]ChunkRecord(nil), s.chunkLog...)
	}
	if s.adaptive != nil {
		cp := *s.adaptive
		cp.Exits = append([]AdaptiveExitReport(nil), s.adaptive.Exits...)
		ss.Adaptive = &cp
	}
	return ss
}

type RuntimeStats struct {
	Goroutines int    `json:"goroutines"`
	HeapAlloc  uint64 `json:"heap_alloc_bytes"`
	HeapSys    uint64 `json:"heap_sys_bytes"`
	Sys        uint64 `json:"sys_bytes"`
	NumGC      uint32 `json:"num_gc"`
	RSSKB      int64  `json:"rss_kb,omitempty"`
	UptimeSec  int64  `json:"uptime_sec"`
}

func readRuntimeStats(started time.Time) RuntimeStats {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return RuntimeStats{
		Goroutines: runtime.NumGoroutine(),
		HeapAlloc:  ms.HeapAlloc,
		HeapSys:    ms.HeapSys,
		Sys:        ms.Sys,
		NumGC:      ms.NumGC,
		RSSKB:      readRSSKB(),
		UptimeSec:  int64(time.Since(started).Seconds()),
	}
}

func readRSSKB() int64 {
	// Linux: /proc/self/statm field 2 is resident pages.
	b, err := os.ReadFile("/proc/self/statm")
	if err == nil {
		f := strings.Fields(string(b))
		if len(f) >= 2 {
			if pages, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				return pages * int64(os.Getpagesize()) / 1024
			}
		}
	}
	return 0
}
