package proxy

import (
	"testing"
	"time"

	"embybond/internal/config"
)

// v0.5.5: a full session window must not suppress the hedge attempt. The slow
// primary chunk is exactly what holds the head of the window and can otherwise
// freeze ordered delivery for seconds.
func TestV055HedgeBufferUsesGlobalSlackWhenWindowFull(t *testing.T) {
	sc, srv, sess := newAdaptiveTestScheduler(t, 2, nil)
	win := int64(sc.cfg.WindowBytes())
	chunk := int64(sc.cfg.ChunkSize())
	sess.setBufferCap(win)
	sess.addBuffered(win)
	defer sess.addBuffered(-win)

	if mb := srv.tryAcquireBuffer(chunk, sess); mb != nil {
		mb.release()
		t.Fatal("normal buffer reservation must stay within the session window cap")
	}
	mb := srv.tryAcquireHedgeBuffer(chunk, sess)
	if mb == nil {
		t.Fatal("hedge must be able to reserve one chunk from global slack while the session window is full")
	}
	if got := sess.bufferedBytes(); got != win+chunk {
		t.Fatalf("buffered bytes = %d, want %d", got, win+chunk)
	}
	mb.release()
	if got := sess.bufferedBytes(); got != win {
		t.Fatalf("after hedge release buffered bytes = %d, want %d", got, win)
	}
}

func setSchedInflight(sc *adaptiveScheduler, name string, n int) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, se := range sc.order {
		if se.e.Name == name {
			se.inflight = n
		}
	}
}

// v0.5.5 real-device regression: with the proxy window full and the head chunk
// stalled (HOL wait), ordered delivery is momentarily zero. If even the highest
// priority line is idle (blocked by the slow head chunk), that is not evidence
// that P1/P2 are short of a lower-priority line. P3 must stay inactive.
func TestV055FullWindowHeadWaitDoesNotActivateLowerPriority(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 4, func(c *config.Config) {
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
		c.SafetyFactor = 1.5
		c.WindowMB = 2
		c.GlobalBufferMB = 4
	})
	setProfile(sc, &MediaProfile{BitrateBps: 20_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	conc := sc.cfg.ExitConcurrency
	base := sc.started
	tt := base.Add(1100 * time.Millisecond)
	setSchedInflight(sc, "A", conc)
	setEffective(sc, "A", 10, tt)
	setOrdered(sess, 10, tt)
	sess.addHeadWait(1100 * time.Millisecond)
	sc.evaluate(tt)

	// Bring up P2 after a full UpgradeWait of saturated P1 and let its
	// validation pass with a genuine delivery gain.
	tt = tt.Add(1100 * time.Millisecond)
	setSchedInflight(sc, "A", conc)
	setEffective(sc, "A", 10, tt)
	setOrdered(sess, 10, tt)
	sess.addHeadWait(1100 * time.Millisecond)
	sc.evaluate(tt)
	tt = tt.Add(1100 * time.Millisecond)
	setSchedInflight(sc, "A", conc)
	setEffective(sc, "A", 10, tt)
	setOrdered(sess, 10, tt)
	sess.addHeadWait(1100 * time.Millisecond)
	rep := sc.evaluate(tt)
	if !exitActive(rep, "B") {
		t.Fatalf("P2 should be active after sustained shortage: %+v", rep.Exits)
	}
	tt = tt.Add(2200 * time.Millisecond)
	setSchedInflight(sc, "A", conc)
	setSchedInflight(sc, "B", conc)
	setEffective(sc, "A", 10, tt)
	setEffective(sc, "B", 10, tt)
	setOrdered(sess, 20, tt)
	rep = sc.evaluate(tt)
	if rep.Exits[1].ValidationResult != "passed" {
		t.Fatalf("P2 validation should pass with real gain: %+v", rep.Exits)
	}

	// Now a slow head chunk fills the window while P1 and P2 are both blocked
	// (0 in-flight): ordered delivery is 0 and HOL wait is 100%, but P3/P4 must
	// not be activated.
	win := int64(sc.cfg.WindowBytes())
	sess.addBuffered(win)
	defer sess.addBuffered(-win)
	for i := 0; i < 5; i++ {
		tt = tt.Add(1100 * time.Millisecond)
		setEffective(sc, "A", 5, tt)
		setEffective(sc, "B", 5, tt)
		setSchedInflight(sc, "A", 0)
		setSchedInflight(sc, "B", 0)
		setOrdered(sess, 0, tt)
		sess.addHeadWait(1100 * time.Millisecond)
		rep = sc.evaluate(tt)
		if exitActive(rep, "C") || exitActive(rep, "D") {
			t.Fatalf("full-window HOL wait must not activate P3/P4 (step %d): %+v", i, rep.Exits)
		}
	}
}

// v0.5.5: when the highest-priority line really is using all its concurrency
// slots (P1 saturated) and the full window still waits on a slow head chunk,
// the next priority line must be allowed to join after the normal upgrade wait.
func TestV055FullWindowHeadWaitWithSaturatedTopUpgrades(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
		c.SafetyFactor = 1.5
		c.ExitConcurrency = 2
	})
	setProfile(sc, &MediaProfile{BitrateBps: 20_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	conc := sc.cfg.ExitConcurrency
	base := sc.started
	win := int64(sc.cfg.WindowBytes())
	sess.addBuffered(win)
	defer sess.addBuffered(-win)
	setSchedInflight(sc, "A", conc)
	defer setSchedInflight(sc, "A", 0)
	tt := base.Add(1100 * time.Millisecond)
	var rep AdaptiveReport
	for i := 0; i < 3; i++ {
		setEffective(sc, "A", 15, tt)
		setOrdered(sess, 10, tt)
		sess.addHeadWait(1100 * time.Millisecond)
		rep = sc.evaluate(tt)
		if i < 2 && exitActive(rep, "B") {
			t.Fatalf("P2 activated before UpgradeWait elapsed (step %d): %+v", i, rep.Exits)
		}
		tt = tt.Add(sc.observationWindowFor(sc.order[0], 15) + adaptiveEvalInterval)
	}
	if !exitActive(rep, "B") {
		t.Fatalf("P2 must join when saturated P1 is still below target on a full-window HOL wait: %+v", rep.Exits)
	}
}

// v0.5.5: once active lines deliver the target capacity, ordered jitter below
// the 1.5x safety target must not pull in the next lower-priority line.
func TestV055CapacitySatisfiedDoesNotActivateLowerPriority(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 4, func(c *config.Config) {
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
		c.SafetyFactor = 1.5
	})
	setProfile(sc, &MediaProfile{BitrateBps: 20_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	conc := sc.cfg.ExitConcurrency
	base := sc.started
	tt := base.Add(1100 * time.Millisecond)
	var rep AdaptiveReport
	for i := 0; i < 3; i++ {
		setSchedInflight(sc, "A", conc)
		setEffective(sc, "A", 10, tt)
		setOrdered(sess, 10, tt)
		rep = sc.evaluate(tt)
		tt = tt.Add(1100 * time.Millisecond)
	}
	if !exitActive(rep, "B") {
		t.Fatalf("P2 should be active after sustained shortage: %+v", rep.Exits)
	}
	tt = tt.Add(1100 * time.Millisecond)
	setSchedInflight(sc, "A", conc)
	setSchedInflight(sc, "B", conc)
	setEffective(sc, "A", 15, tt)
	setEffective(sc, "B", 15, tt)
	setOrdered(sess, 20, tt)
	rep = sc.evaluate(tt)
	if rep.Exits[1].ValidationResult != "passed" {
		t.Fatalf("P2 validation should pass with real gain: %+v", rep.Exits)
	}
	// P1+P2 = 30 Mbps = 1.5x target. Ordered delivery dips to 20 Mbps for a
	// couple of evaluations, but active capacity already meets target: don't
	// add P3.
	for i := 0; i < 2; i++ {
		tt = tt.Add(1100 * time.Millisecond)
		setSchedInflight(sc, "A", conc)
		setSchedInflight(sc, "B", conc)
		setEffective(sc, "A", 15, tt)
		setEffective(sc, "B", 15, tt)
		setOrdered(sess, 20, tt)
		rep = sc.evaluate(tt)
		if exitActive(rep, "C") {
			t.Fatalf("P3 must not activate while P1+P2 already deliver target capacity (step %d): %+v", i, rep.Exits)
		}
	}
	setSchedInflight(sc, "A", 0)
	setSchedInflight(sc, "B", 0)
}
