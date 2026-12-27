package proxy

import (
	"testing"
	"time"

	"embybond/internal/config"
)

// v0.5.3 real-device regression: a player reading sequentially at playback rate
// keeps ResponseWriter.Write blocked most of the time even when the proxy has
// no surplus buffer. That is ongoing demand, not client backpressure.
func TestV053SlowSequentialWriterWithoutFullWindowIsDemandAndUpgrades(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
		c.SafetyFactor = 1.5
	})
	setProfile(sc, &MediaProfile{BitrateBps: 20_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	base := sc.started
	tt := base.Add(1100 * time.Millisecond)
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	setEffective(sc, "A", 15, tt)
	setOrdered(sess, 15, tt)
	sess.writerBusyNano.Store(time.Now().Add(-2 * time.Second).UnixNano())
	rep := sc.evaluate(tt)
	if rep.DemandState != "demand" {
		t.Fatalf("slow writer with empty proxy window must remain demand, got %s: %+v", rep.DemandState, rep)
	}
	tt = tt.Add(sc.observationWindowFor(sc.order[0], 15) + adaptiveEvalInterval)
	setEffective(sc, "A", 15, tt)
	setOrdered(sess, 15, tt)
	rep = sc.evaluate(tt)
	if !exitActive(rep, "B") {
		t.Fatalf("P2 should fill the sustained 30 Mbps target gap: %+v", rep.Exits)
	}
	sess.writerBusyNano.Store(0)
}

// v0.5.3 real-device regression: a full proxy window + writer backpressure is
// not sufficient reason to strip all lower-priority lines. Lines may only leave
// after higher-priority lines are proven sufficient.
func TestV053BackpressureDoesNotReleaseNeededLowerPriorityLines(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
		c.SafetyFactor = 1.5
		c.CooldownMS = 5000
		c.RecoveryObserveMS = 10000
	})
	setProfile(sc, &MediaProfile{BitrateBps: 20_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	base := sc.started
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	tt := base.Add(1100 * time.Millisecond)
	setEffective(sc, "A", 15, tt)
	setOrdered(sess, 15, tt)
	sc.evaluate(tt)
	tt = tt.Add(sc.observationWindowFor(sc.order[0], 15) + adaptiveEvalInterval)
	setEffective(sc, "A", 15, tt)
	setOrdered(sess, 15, tt)
	rep := sc.evaluate(tt)
	if !exitActive(rep, "B") {
		t.Fatalf("P2 should be active before backpressure: %+v", rep.Exits)
	}
	// Buffer is full and the player is reading slowly; keep both lines because
	// P1 alone (15 Mbps) is far below the 1.5x target (30 Mbps).
	win := int64(sc.cfg.WindowBytes())
	sess.addBuffered(win)
	sess.writerBusyNano.Store(time.Now().Add(-2 * time.Second).UnixNano())
	for i := 1; i <= 4; i++ {
		tt = tt.Add(1000 * time.Millisecond)
		setEffective(sc, "A", 15, tt)
		setEffective(sc, "B", 10, tt)
		setOrdered(sess, 25, tt)
		rep = sc.evaluate(tt)
		if rep.DemandState != "backpressure" && rep.DemandState != "cached" {
			t.Fatalf("expected backpressure/cached with full window, got %s", rep.DemandState)
		}
		if !exitActive(rep, "A") || !exitActive(rep, "B") {
			t.Fatalf("full buffer/backpressure must not release needed P2 (step %d): %+v", i, rep.Exits)
		}
	}
	for _, ev := range sc.s.events.recent() {
		if ev.Kind == "schedule-downgrade" {
			t.Fatalf("unexpected downgrade during backpressure: %+v", ev)
		}
	}
	sess.writerBusyNano.Store(0)
	sess.addBuffered(-win)
}

// v0.5.3: drain verification must succeed while the proxy window stays full
// and fed by higher-priority lines, even though steady ordered throughput is
// below the 1.5x safety target.
func TestV053DrainSucceedsWhenHigherLinesKeepBufferFull(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.StartWindowMS = 1000
		c.SafetyFactor = 1.5
		c.RecoveryObserveMS = 10000
	})
	setProfile(sc, &MediaProfile{BitrateBps: 20_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	base := sc.started
	win := int64(sc.cfg.WindowBytes())
	sess.addBuffered(win)
	tt := base.Add(20 * time.Second)
	// P1 and P2 were active; drain probe targets P2.
	sc.mu.Lock()
	sc.order[0].active = true
	sc.order[0].enabledAt = base
	sc.order[1].active = true
	sc.order[1].enabledAt = base
	if sc.order[1].gate != nil {
		sc.order[1].gate.resetForGap(tt, false, 0)
	}
	sc.drain = drainState{active: true, target: sc.order[1], started: tt.Add(-11 * time.Second)}
	sc.mu.Unlock()
	setEffective(sc, "A", 15, tt)
	setEffective(sc, "B", 10, tt)
	setOrdered(sess, 20, tt)
	rep := sc.evaluate(tt)
	if rep.DemandState != "cached" {
		t.Fatalf("expected cached full-window state, got %s: %+v", rep.DemandState, rep)
	}
	if exitActive(rep, "B") || !exitActive(rep, "A") {
		t.Fatalf("drain should release only P2 when P1 keeps window full: %+v", rep.Exits)
	}
	ok := false
	for _, ev := range sc.s.events.recent() {
		if ev.Kind == "schedule-downgrade" {
			ok = true
		}
	}
	if !ok {
		t.Fatalf("drain release event missing: %+v", sc.s.events.recent())
	}
	sess.addBuffered(-win)
}
