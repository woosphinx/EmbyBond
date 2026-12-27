package proxy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"embybond/internal/config"
)

type AdaptiveExitReport struct {
	Name          string  `json:"name"`
	ID            string  `json:"id,omitempty"`
	Priority      int     `json:"priority"`
	Active        bool    `json:"active"`
	State         string  `json:"state"` // working | standby | disabled | cooldown | fault
	InFlight      int     `json:"in_flight"`
	GateMbps      float64 `json:"gate_mbps,omitempty"`
	EffectiveMbps float64 `json:"effective_mbps"`
	Reason        string  `json:"reason,omitempty"`
}

// AdaptiveReport is the per-session, sanitized explanation of scheduling
// decisions: target derivation, demand/backpressure state, active priority
// tiers and the measured effective contribution of each exit.
type AdaptiveReport struct {
	Mode                 string               `json:"mode"`
	TargetMbps           float64              `json:"target_mbps"`
	TargetSource         string               `json:"target_source"`
	BitrateMbps          float64              `json:"bitrate_mbps,omitempty"`
	BitrateSource        string               `json:"bitrate_source"`
	MediaSourceKind      string               `json:"media_source_kind,omitempty"`
	MediaSourceID        string               `json:"media_source_id,omitempty"`
	ItemID               string               `json:"item_id,omitempty"`
	EffectiveMbps        float64              `json:"effective_mbps"`
	DeliveredMbps        float64              `json:"delivered_mbps"`
	DemandState          string               `json:"demand_state"` // demand | backpressure | paused | idle | local_resource
	TargetMet            bool                 `json:"target_met"`
	Backpressure         bool                 `json:"backpressure"`
	LocalResourceLimited bool                 `json:"local_resource_limited"`
	Reason               string               `json:"reason"`
	Exits                []AdaptiveExitReport `json:"exits"`
}

type rateGate struct {
	mu        sync.Mutex
	rate      float64 // bytes/sec
	tokens    float64
	last      time.Time
	burst     float64
	unlimited bool
}

func (g *rateGate) setUnlimited(v bool, now time.Time) {
	g.mu.Lock()
	g.unlimited = v
	g.mu.Unlock()
}

func (g *rateGate) setRate(bytesPerSec float64, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.last.IsZero() {
		g.last = now
	}
	g.refillLocked(now)
	g.rate = bytesPerSec
	if g.tokens > g.burst {
		g.tokens = g.burst
	}
}

func (g *rateGate) refillLocked(now time.Time) {
	if g.last.IsZero() {
		g.last = now
		return
	}
	dt := now.Sub(g.last).Seconds()
	if dt <= 0 {
		return
	}
	g.last = now
	if g.rate > 0 {
		g.tokens += g.rate * dt
		if g.tokens > g.burst {
			g.tokens = g.burst
		}
	}
}

// tryReserve takes n bytes of token budget without blocking. The returned
// duration is the estimated wait until enough tokens would accumulate.
func (g *rateGate) tryReserve(n float64, now time.Time) (bool, time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.unlimited {
		return true, 0
	}
	if g.rate <= 0 {
		return false, 30 * time.Millisecond
	}
	g.refillLocked(now)
	if g.tokens+0.5 >= n {
		g.tokens -= n
		return true, 0
	}
	missing := n - g.tokens
	wait := time.Duration(missing / g.rate * float64(time.Second))
	if wait < 5*time.Millisecond {
		wait = 5 * time.Millisecond
	}
	if wait > 200*time.Millisecond {
		wait = 200 * time.Millisecond
	}
	return false, wait
}

type byteSample struct {
	at    time.Time
	bytes int64
}

type schedExit struct {
	e         *Exit
	limited   bool
	gate      *rateGate // non-nil only when limited
	active    bool
	enabledAt time.Time
	inflight  int
	samples   []byteSample
	reason    string
}

type adaptiveScheduler struct {
	s  *Server
	mu sync.Mutex

	mode     string
	cfg      *config.Config
	sess     *sessionRun
	target   TargetInfo
	m        *mapping
	clientIP string
	psid     string
	msid     string

	order   []*schedExit
	notify  chan struct{}
	started time.Time

	shortageSince time.Time
	recoverySince time.Time
	lastTick      time.Time
	prevBusyNanos int64
	prevEval      time.Time
	lastReason    string
	report        AdaptiveReport
	closed        bool
}

func newScheduler(s *Server, sess *sessionRun, m *mapping, active []*Exit, hint MediaHint, clientIP string) *adaptiveScheduler {
	mode := s.cfg.Mode
	sc := &adaptiveScheduler{
		s: s, mode: mode, cfg: s.cfg, sess: sess, m: m,
		clientIP: clientIP, psid: hint.PlaySessionID, msid: hint.MediaSourceID,
		notify: make(chan struct{}), started: time.Now(),
	}
	sc.target = s.resolveTarget(clientIP, hint)
	if hint.PlaySessionID == "" && hint.Profile != nil {
		sc.psid = hint.Profile.PlaySessionID
	}
	if hint.MediaSourceID == "" && hint.Profile != nil {
		sc.msid = hint.Profile.MediaSourceID
	}
	for i, e := range active {
		se := &schedExit{e: e}
		if mode != "legacy" && i > 0 {
			se.limited = true
			se.gate = &rateGate{burst: float64(s.cfg.ChunkSize())}
		}
		sc.order = append(sc.order, se)
	}
	for _, se := range sc.order {
		sc.s.traffic.register(se.e.ID, se.e.Name)
	}
	if mode == "legacy" {
		for _, se := range sc.order {
			se.active = true
			se.enabledAt = sc.started
			se.reason = "legacy static round-robin"
		}
	} else if len(sc.order) > 0 {
		// Always begin with P1 (the highest-priority healthy configured exit).
		first := sc.order[0]
		for _, se := range sc.order {
			if se.e.healthyNow() {
				first = se
				break
			}
		}
		first.active = true
		if first.gate != nil {
			first.gate.setUnlimited(true, sc.started)
		}
		first.enabledAt = sc.started
		first.reason = "initial highest-priority exit"
		for _, se := range sc.order {
			if se != first {
				se.reason = "standby: waiting for higher-priority shortage"
			}
		}
		sc.lastReason = fmt.Sprintf("起播从 P%d（%s）开始", first.e.Priority, first.e.Name)
	}
	sc.lastTick = sc.started
	sc.updateReportLocked(sc.started, "demand")
	sc.emit("schedule-start", sc.lastReason)
	return sc
}

func (sc *adaptiveScheduler) emit(kind, msg string) {
	sc.s.events.add(Event{Kind: kind, Session: sc.sess.id, Msg: msg})
}

func (sc *adaptiveScheduler) wakeLocked() {
	if sc.notify != nil {
		close(sc.notify)
	}
	sc.notify = make(chan struct{})
}

func (sc *adaptiveScheduler) activeExits() []*Exit {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	out := make([]*Exit, 0, len(sc.order))
	for _, se := range sc.order {
		if se.active && se.e.healthyNow() {
			out = append(out, se.e)
		}
	}
	if len(out) == 0 {
		for _, se := range sc.order {
			if se.active {
				out = append(out, se.e)
			}
		}
	}
	return out
}

// chooseExit reserves one per-exit concurrency slot and, for lower-priority
// lines, a token-bucket allowance sized to the remaining bandwidth gap. The
// caller must call doneExit after the chunk finishes.
func (sc *adaptiveScheduler) chooseExit(ctx context.Context, expected int) (*Exit, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		now := time.Now()
		var minWait time.Duration
		sc.mu.Lock()
		if sc.closed {
			sc.mu.Unlock()
			return nil, context.Canceled
		}
		// First pass: give active, gap-limited lower-priority exits their token
		// allowance. Otherwise a high-priority pool could consume every worker.
		for _, se := range sc.order {
			if !se.active || !se.limited || se.gate == nil || !se.e.healthyNow() || se.inflight >= sc.cfg.ExitConcurrency {
				continue
			}
			ok, wait := se.gate.tryReserve(float64(expected), now)
			if ok {
				se.inflight++
				e := se.e
				sc.mu.Unlock()
				return e, nil
			}
			if minWait == 0 || wait < minWait {
				minWait = wait
			}
		}
		// Second pass: unlimited (highest-priority) active exits in priority order.
		for _, se := range sc.order {
			if !se.active || se.limited || !se.e.healthyNow() || se.inflight >= sc.cfg.ExitConcurrency {
				continue
			}
			se.inflight++
			e := se.e
			sc.mu.Unlock()
			return e, nil
		}
		wake := sc.notify
		sc.mu.Unlock()
		if minWait <= 0 || minWait > 50*time.Millisecond {
			minWait = 50 * time.Millisecond
		}
		t := time.NewTimer(minWait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-wake:
			t.Stop()
		case <-t.C:
		}
	}
}

func (sc *adaptiveScheduler) doneExit(e *Exit) {
	sc.mu.Lock()
	for _, se := range sc.order {
		if se.e == e && se.inflight > 0 {
			se.inflight--
		}
	}
	sc.wakeLocked()
	sc.mu.Unlock()
}

// observe records a successful, validated chunk completion. Failed, redundant
// and hedge-discarded bytes are excluded from effective capacity accounting.
func (sc *adaptiveScheduler) observe(e *Exit, upBytes int64, ended time.Time) {
	if upBytes <= 0 {
		return
	}
	sc.mu.Lock()
	for _, se := range sc.order {
		if se.e == e {
			se.samples = append(se.samples, byteSample{at: ended, bytes: upBytes})
			if len(se.samples) > 256 {
				se.samples = append([]byteSample(nil), se.samples[len(se.samples)-192:]...)
			}
			break
		}
	}
	sc.mu.Unlock()
}

// onExitFailure places a failing exit in cooldown and immediately promotes the
// next healthy lower-priority exit so a stall/start timeout can fail over fast.
func (sc *adaptiveScheduler) onExitFailure(e *Exit, permanent bool) {
	if sc.mode == "legacy" {
		e.markCooldown(sc.cfg.Cooldown())
		return
	}
	sc.mu.Lock()
	var failed *schedExit
	activeCount := 0
	for _, se := range sc.order {
		if se.e == e {
			failed = se
		}
		if se.active {
			activeCount++
		}
	}
	if failed == nil {
		sc.mu.Unlock()
		return
	}
	e.markCooldown(sc.cfg.Cooldown())
	wasActive := failed.active
	if wasActive {
		failed.active = false
		failed.reason = "fault: cooling down"
		activeCount--
		sc.lastReason = fmt.Sprintf("P%d（%s）故障，进入冷却并切换备用线路", e.Priority, e.Name)
	}
	if activeCount == 0 {
		for _, se := range sc.order {
			if se == failed || se.e.inCooldown() || !se.e.healthyNow() {
				continue
			}
			se.active = true
			se.enabledAt = time.Now()
			se.reason = "failover"
			if se.gate != nil {
				se.gate.setUnlimited(true, time.Now())
				se.gate.setRate(0, time.Now())
			}
			activeCount++
			sc.lastReason = fmt.Sprintf(" P%d（%s）立即补位", se.e.Priority, se.e.Name)
			break
		}
	}
	sc.shortageSince = time.Time{}
	sc.recoverySince = time.Time{}
	sc.wakeLocked()
	reason := sc.lastReason
	sc.mu.Unlock()
	if wasActive {
		sc.emit("schedule-failover", reason)
	}
}

func (sc *adaptiveScheduler) effectiveLocked(se *schedExit, now time.Time, window time.Duration) float64 {
	if !se.active || se.enabledAt.IsZero() {
		return 0
	}
	cutoff := now.Add(-window)
	var bytes int64
	for _, sm := range se.samples {
		if !sm.at.Before(cutoff) {
			bytes += sm.bytes
		}
	}
	denom := now.Sub(se.enabledAt)
	if denom > window {
		denom = window
	}
	if denom < time.Second {
		denom = time.Second
	}
	return float64(bytes) * 8 / denom.Seconds() / 1e6
}

// evaluate runs every 250-500 ms from the aggregate loop. It never blocks on
// I/O and does not create goroutines.
func (sc *adaptiveScheduler) evaluate(now time.Time) AdaptiveReport {
	sc.mu.Lock()
	if sc.closed {
		rep := sc.report
		sc.mu.Unlock()
		return rep
	}
	sc.lastTick = now
	if sc.mode == "legacy" {
		sc.updateReportLocked(now, "demand")
		rep := sc.report
		sc.wakeLocked()
		sc.mu.Unlock()
		return rep
	}

	// Backpressure, pause and local-resource state are explicit first-class
	// states: none of them may be misclassified as upstream bandwidth shortage.
	// Contiguous blocked write >=900ms OR spending most of the interval blocked
	// in ResponseWriter.Write indicates the downstream client is not consuming.
	bp := sc.sess.writerStallDuration() >= 900*time.Millisecond
	busyNow := sc.sess.writerBusyTotalNanos()
	if sc.prevEval.IsZero() {
		sc.prevEval = now
		sc.prevBusyNanos = busyNow
	}
	if now.Sub(sc.prevEval) >= 300*time.Millisecond {
		busyDelta := busyNow - sc.prevBusyNanos
		wall := now.Sub(sc.prevEval)
		if busyDelta > 0 && float64(busyDelta) >= 0.65*float64(wall.Nanoseconds()) {
			bp = true
		}
		sc.prevEval = now
		sc.prevBusyNanos = busyNow
	}
	paused := sc.s.profiles.isPaused(sc.clientIP, sc.psid, sc.msid)
	localLimited := false
	if st := sc.s.bufferStats(); st.LimitBytes > 0 && st.UsedBytes*100 >= st.LimitBytes*95 && !bp {
		localLimited = true
	}
	demand := "demand"
	if paused {
		demand = "paused"
	} else if bp {
		demand = "backpressure"
	} else if localLimited {
		demand = "local_resource"
	}

	// Remove failed/expired-cooldown active lines.
	activeCount := 0
	changed := false
	for _, se := range sc.order {
		if se.active && se.e.inCooldown() {
			se.active = false
			se.reason = "fault: cooling down"
			changed = true
		}
		if se.active {
			activeCount++
		}
	}
	// If nothing is active, promote the highest-priority healthy candidate.
	if activeCount == 0 {
		for _, se := range sc.order {
			if se.e.inCooldown() || !se.e.healthyNow() {
				continue
			}
			se.active = true
			se.enabledAt = now
			se.reason = "recovery replacement"
			if se.gate != nil {
				se.gate.setUnlimited(true, now)
				se.gate.setRate(0, now)
			}
			activeCount = 1
			changed = true
			break
		}
	}

	// Re-admit a recovered higher-priority line above the current lowest active
	// one in its original priority position.
	maxActivePriority := 0
	for _, se := range sc.order {
		if se.active && se.e.Priority > maxActivePriority {
			maxActivePriority = se.e.Priority
		}
	}
	for _, se := range sc.order {
		if se.active || se.e.Priority >= maxActivePriority {
			continue
		}
		if se.e.inCooldown() || !se.e.healthyNow() {
			continue
		}
		se.active = true
		se.enabledAt = now
		se.reason = "higher-priority line recovered"
		if se.gate != nil {
			se.gate.setUnlimited(true, now)
			se.gate.setRate(0, now)
		}
		activeCount++
		changed = true
		sc.lastReason = fmt.Sprintf("P%d（%s）恢复健康，按原优先级回归", se.e.Priority, se.e.Name)
		sc.emit("schedule-recover", sc.lastReason)
		sc.shortageSince = time.Time{}
		sc.recoverySince = time.Time{}
		break
	}

	if demand != "demand" {
		sc.shortageSince = time.Time{}
		sc.recoverySince = time.Time{}
		sc.updateReportLocked(now, demand)
		rep := sc.report
		if changed {
			sc.wakeLocked()
		}
		sc.mu.Unlock()
		return rep
	}

	// Compute per-exit effective capacity and total active contribution.
	window := 3 * time.Second
	eff := make(map[string]float64, len(sc.order))
	var totalEff float64
	for _, se := range sc.order {
		v := sc.effectiveLocked(se, now, window)
		eff[se.e.Name] = v
		if se.active {
			totalEff += v
		}
	}
	target := sc.target.TargetMbps
	ready := now.Sub(sc.started) >= sc.cfg.StartWindow()

	// Gap-limited token buckets: every lower-priority active line only gets the
	// remaining target after all higher-priority active lines are counted.
	topActivePriority := 0
	for _, se := range sc.order {
		if se.active && (topActivePriority == 0 || se.e.Priority < topActivePriority) {
			topActivePriority = se.e.Priority
		}
	}
	for _, se := range sc.order {
		if !se.active || se.gate == nil {
			continue
		}
		if se.e.Priority == topActivePriority {
			se.gate.setUnlimited(true, now)
			continue
		}
		se.gate.setUnlimited(false, now)
		var higher float64
		for _, hs := range sc.order {
			if hs.e.Priority < se.e.Priority && hs.active {
				higher += eff[hs.e.Name]
			}
		}
		remaining := target - higher
		if remaining < 0 {
			remaining = 0
		}
		se.gate.setRate(remaining*1e6/8.0, now)
	}

	// Upgrade one priority tier when genuine demand is short of target.
	if target > 0 && totalEff < target*0.92 {
		if sc.shortageSince.IsZero() {
			sc.shortageSince = now
		}
		if ready && now.Sub(sc.shortageSince) >= sc.cfg.UpgradeWait() {
			var candidate *schedExit
			for _, se := range sc.order {
				if se.active {
					continue
				}
				if se.e.inCooldown() || !se.e.healthyNow() {
					continue
				}
				candidate = se
				break
			}
			if candidate != nil {
				candidate.active = true
				candidate.enabledAt = now
				candidate.reason = "fills remaining capacity gap"
				if candidate.gate != nil {
					candidate.gate = &rateGate{burst: float64(sc.cfg.ChunkSize())}
					candidate.gate.setRate(0, now)
					candidate.gate.setUnlimited(false, now)
				}
				activeCount++
				changed = true
				sc.shortageSince = time.Time{}
				sc.recoverySince = time.Time{}
				sc.lastReason = fmt.Sprintf("有效吞吐 %.1f/%.1f Mbps 持续不足，启用 P%d（%s）补缺口",
					totalEff, target, candidate.e.Priority, candidate.e.Name)
				sc.emit("schedule-upgrade", sc.lastReason)
			}
		}
	} else {
		sc.shortageSince = time.Time{}
	}

	// Recovery drain: P4 -> P3 -> P2 leaves only after the higher-priority
	// active lines alone have supplied the target for the observation window.
	if activeCount > 1 && target > 0 {
		var lowest *schedExit
		for _, se := range sc.order {
			if se.active && (lowest == nil || se.e.Priority > lowest.e.Priority) {
				lowest = se
			}
		}
		if lowest != nil {
			var higher float64
			for _, se := range sc.order {
				if se.active && se != lowest {
					higher += eff[se.e.Name]
				}
			}
			if higher >= target*0.98 {
				if sc.recoverySince.IsZero() {
					sc.recoverySince = now
				}
				minWork := sc.cfg.Cooldown()
				if minWork > sc.cfg.RecoveryObserve() {
					minWork = sc.cfg.RecoveryObserve()
				}
				if now.Sub(sc.recoverySince) >= sc.cfg.RecoveryObserve() && now.Sub(lowest.enabledAt) >= minWork {
					lowest.active = false
					lowest.reason = "higher-priority capacity sufficient"
					lowest.e.markCooldown(sc.cfg.Cooldown())
					activeCount--
					changed = true
					sc.recoverySince = time.Time{}
					sc.shortageSince = time.Time{}
					sc.lastReason = fmt.Sprintf("较高优先级线路已稳定满足 %.1f Mbps，退出 P%d（%s）",
						target, lowest.e.Priority, lowest.e.Name)
					sc.emit("schedule-downgrade", sc.lastReason)
				}
			} else {
				sc.recoverySince = time.Time{}
			}
		}
	}

	sc.updateReportLocked(now, demand)
	if changed {
		sc.wakeLocked()
	}
	rep := sc.report
	sc.mu.Unlock()
	return rep
}

func (sc *adaptiveScheduler) updateReportLocked(now time.Time, demand string) {
	rep := AdaptiveReport{
		Mode: sc.mode, TargetMbps: round1(sc.target.TargetMbps), TargetSource: sc.target.TargetSource,
		BitrateMbps: round1(sc.target.BitrateMbps), BitrateSource: sc.target.BitrateSource,
		MediaSourceKind: sc.target.SourceKind, MediaSourceID: sc.msid, ItemID: sc.targetItem(),
		DemandState: demand, Backpressure: demand == "backpressure",
		LocalResourceLimited: demand == "local_resource", Reason: sc.lastReason,
	}
	var total float64
	window := 3 * time.Second
	for _, se := range sc.order {
		v := sc.effectiveLocked(se, now, window)
		st := "standby"
		if !se.e.Enabled {
			st = "disabled"
		} else if se.e.inCooldown() {
			st = "cooldown"
		} else if se.active {
			st = "working"
		}
		row := AdaptiveExitReport{
			Name: se.e.Name, ID: se.e.ID, Priority: se.e.Priority, Active: se.active,
			State: st, InFlight: se.inflight, EffectiveMbps: round1(v), Reason: se.reason,
		}
		if se.active {
			total += v
		}
		if se.gate != nil && se.active {
			row.GateMbps = round1(se.gate.currentRateMbps())
			if se.gate.isUnlimited() {
				row.GateMbps = 0
			}
		}
		rep.Exits = append(rep.Exits, row)
	}
	rep.EffectiveMbps = round1(total)
	if sum := sc.sess.snapshotDeliveredMbps(now); sum >= 0 {
		rep.DeliveredMbps = round1(sum)
	}
	if rep.TargetMbps <= 0 {
		rep.TargetMet = true
	} else {
		rep.TargetMet = total >= rep.TargetMbps*0.95
	}
	if sc.mode != "legacy" {
		if rep.BitrateSource == "unknown" {
			rep.BitrateSource = "unknown(兜底目标)"
		}
	}
	if sc.lastReason == "" {
		rep.Reason = "等待需求"
	}
	sc.report = rep
	if sc.sess != nil {
		sc.sess.setAdaptive(&rep)
	}
}

func (sc *adaptiveScheduler) targetItem() string {
	return sc.m.hint.ItemID
}

func (g *rateGate) currentRateMbps() float64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.rate * 8 / 1e6
}

func (g *rateGate) isUnlimited() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.unlimited
}

func (sc *adaptiveScheduler) stop() {
	sc.mu.Lock()
	if !sc.closed {
		sc.closed = true
		sc.wakeLocked()
	}
	rep := sc.report
	sc.mu.Unlock()
	if sc.sess != nil {
		sc.sess.setAdaptive(&rep)
	}
}

func (sc *adaptiveScheduler) targetExitPriority(name string) int {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, se := range sc.order {
		if se.e.Name == name {
			return se.e.Priority
		}
	}
	return 0
}

func (s *Server) resolveTarget(clientIP string, hint MediaHint) TargetInfo {
	cfg := s.cfg
	mode := cfg.Mode
	if mode == "" {
		mode = "legacy"
	}
	if mode == "legacy" {
		return TargetInfo{TargetSource: "legacy", BitrateSource: "unknown"}
	}
	p := hint.Profile
	if p == nil {
		p = s.profiles.lookup(clientIP, hint.ItemID, hint.MediaSourceID, hint.PlaySessionID)
	}
	info := TargetInfo{BitrateSource: "unknown", SourceKind: "unknown"}
	if p != nil {
		if p.IsStrm {
			info.SourceKind = "strm"
		} else {
			info.SourceKind = "file"
		}
		switch {
		case p.BitrateBps > 0:
			info.BitrateMbps = float64(p.BitrateBps) / 1e6
			info.BitrateSource = "api"
		case !p.IsStrm && p.RunTimeTicks > 0 && p.SizeBytes > 0:
			secs := float64(p.RunTimeTicks) / 1e7
			if secs > 0 {
				info.BitrateMbps = float64(p.SizeBytes) * 8 / secs / 1e6
				info.BitrateSource = "estimated"
			}
		case !p.IsStrm && p.StreamsBitrate > 0:
			// Conservative track-based estimate; container overhead may make
			// the real file transfer larger, so this is always labelled estimated.
			info.BitrateMbps = float64(p.StreamsBitrate) / 1e6
			info.BitrateSource = "estimated"
		}
	}
	if mode == "fixed" {
		t := cfg.FixedTargetMbps
		if t <= 0 {
			t = cfg.FallbackBitrateMbps
		}
		in := TargetInfo{
			BitrateMbps: info.BitrateMbps, BitrateSource: info.BitrateSource, SourceKind: info.SourceKind,
			TargetMbps: t, TargetSource: "fixed",
		}
		return applyTargetCap(cfg, in)
	}
	// smart mode
	in := TargetInfo{BitrateMbps: info.BitrateMbps, BitrateSource: info.BitrateSource, SourceKind: info.SourceKind}
	if info.BitrateSource == "unknown" || info.BitrateMbps <= 0 {
		in.TargetMbps = cfg.FallbackBitrateMbps
		in.TargetSource = "config-fallback"
	} else {
		in.TargetMbps = info.BitrateMbps * cfg.SafetyFactor
		in.TargetSource = "smart"
	}
	return applyTargetCap(cfg, in)
}

func applyTargetCap(cfg *config.Config, in TargetInfo) TargetInfo {
	if cfg.MaxTargetMbps > 0 && in.TargetMbps > cfg.MaxTargetMbps {
		in.TargetMbps = cfg.MaxTargetMbps
	}
	return in
}

func round1(v float64) float64 {
	return float64(int64(v*10+0.5)) / 10
}

var errNoExit = errors.New("no healthy exit available")

// selectRetryExit returns a healthy active exit other than owner, or owner if
// none is available. In adaptive modes it triggers immediate failover.
func (sc *adaptiveScheduler) selectRetryExit(owner *Exit, permanent bool) *Exit {
	sc.onExitFailure(owner, permanent)
	list := sc.activeExits()
	for _, e := range list {
		if e != owner {
			return e
		}
	}
	if len(list) > 0 {
		return list[0]
	}
	return owner
}

var _ = strings.TrimSpace
var _ = errNoExit
