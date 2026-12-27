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

// v0.5.5/0.5.15: fast key-chunk/HOL stall rescue must not require every active
// line's concurrency slots to be occupied. When the head chunk blocks and the
// active lines are genuinely short of target, P4 may join quickly.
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
	setSchedInflight(sc, "B", conc)
	setEffective(sc, "A", 10, tt)
	setEffective(sc, "B", 5, tt)
	setOrdered(sess, 10, tt)
	sess.addHeadWait(1100 * time.Millisecond)
	rep := sc.evaluate(tt)

	// Bring up optional P3 after sustained P1+P2 shortage and let its
	// validation pass with a genuine delivery gain.
	for i := 0; i < 8 && !exitActive(rep, "C"); i++ {
		tt = tt.Add(400 * time.Millisecond)
		setSchedInflight(sc, "A", conc)
		setSchedInflight(sc, "B", conc)
		setEffective(sc, "A", 10, tt)
		setEffective(sc, "B", 5, tt)
		setOrdered(sess, 10, tt)
		sess.addHeadWait(400 * time.Millisecond)
		rep = sc.evaluate(tt)
	}
	if !exitActive(rep, "C") {
		t.Fatalf("P3 should be active after sustained P1+P2 shortage: %+v", rep.Exits)
	}
	setSchedInflight(sc, "C", conc)
	for i := 0; i < 8 && exitState(rep, "C") == "working"; i++ {
		tt = tt.Add(500 * time.Millisecond)
		setSchedInflight(sc, "A", conc)
		setSchedInflight(sc, "B", conc)
		setSchedInflight(sc, "C", conc)
		setEffective(sc, "A", 10, tt)
		setEffective(sc, "B", 10, tt)
		setEffective(sc, "C", 10, tt)
		setOrdered(sess, 30, tt)
		rep = sc.evaluate(tt)
	}
	if rep.Exits[2].ValidationResult != "passed" {
		t.Fatalf("P3 validation should pass with real gain: %+v", rep.Exits)
	}

	// Now a slow head chunk fills the window while P1, P2 and P3 are all blocked
	// (0 in-flight): ordered delivery is 0 and HOL wait is full. Under the fast
	// rescue policy the scheduler may add P4 without requiring all concurrency
	// slots to be occupied first.
	p4Activated := false
	win := int64(sc.cfg.WindowBytes())
	sess.addBuffered(win)
	defer sess.addBuffered(-win)
	for i := 0; i < 5; i++ {
		tt = tt.Add(1100 * time.Millisecond)
		setEffective(sc, "A", 5, tt)
		setEffective(sc, "B", 5, tt)
		setEffective(sc, "C", 5, tt)
		setSchedInflight(sc, "A", 0)
		setSchedInflight(sc, "B", 0)
		setSchedInflight(sc, "C", 0)
		setOrdered(sess, 0, tt)
		sess.addHeadWait(1100 * time.Millisecond)
		rep = sc.evaluate(tt)
		if exitActive(rep, "D") {
			p4Activated = true
			break
		}
	}
	if !p4Activated {
		t.Fatalf("fast HOL rescue should activate P4 without requiring all slots occupied: %+v", rep.Exits)
	}
}

// v0.5.5: when the two baseline lines really are using all their concurrency
// slots and the full window still waits on a slow head chunk, the next
// priority line (P3) must be allowed to join after the normal upgrade wait.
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
	setSchedInflight(sc, "B", conc)
	defer setSchedInflight(sc, "A", 0)
	defer setSchedInflight(sc, "B", 0)
	ttEnd := base.Add(2400 * time.Millisecond)
	var rep AdaptiveReport
	activatedAt := time.Duration(-1)
	for tick := base.Add(adaptiveEvalInterval); !tick.After(ttEnd); tick = tick.Add(adaptiveEvalInterval) {
		setEffective(sc, "A", 15, tick)
		setEffective(sc, "B", 5, tick)
		setOrdered(sess, 10, tick)
		sess.addHeadWait(adaptiveEvalInterval)
		rep = sc.evaluate(tick)
		if exitActive(rep, "C") {
			activatedAt = tick.Sub(base)
			break
		}
	}
	// P1+P2 together deliver 20 Mbps against a 30 Mbps target. Head wait is
	// evidenced once the 500ms wait history fills (~800ms); P3 must then respect
	// both the 800ms saturation observation and the 1000ms UpgradeWait grace.
	if activatedAt < 0 {
		t.Fatalf("P3 must join when saturated P1+P2 are still below target on a full-window HOL wait: exits=%+v reason=%s demand=%s/%s progress=%s/%v wait=%.2f supply=%s upgrade=%s target=%.1f gate=%.1f",
			rep.Exits, rep.Reason, rep.DemandState, rep.DemandDetail, rep.ProgressState, rep.ProgressAdvancing, rep.HeadWaitRatio, rep.SupplyState, rep.UpgradeState, rep.TargetMbps, rep.GateTargetMbps)
	}
	if activatedAt < 800*time.Millisecond || activatedAt > 2200*time.Millisecond {
		t.Fatalf("P3 joined at %v, want fast rescue after short HOL observation (800-2200ms)", activatedAt)
	}
	if !exitActive(rep, "A") || !exitActive(rep, "B") {
		t.Fatalf("P1+P2 baseline must stay active when P3 joins: %+v", rep.Exits)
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
	// P1+P2 = 30 Mbps = 1.5x target. Ordered delivery dips to 20 Mbps for a
	// couple of evaluations, but active capacity already meets target: don't
	// add P3. Both P1 and P2 are the mandatory baseline pair.
	for i := 0; i < 3; i++ {
		setSchedInflight(sc, "A", conc)
		setSchedInflight(sc, "B", conc)
		setEffective(sc, "A", 15, tt)
		setEffective(sc, "B", 15, tt)
		setOrdered(sess, 20, tt)
		rep = sc.evaluate(tt)
		if exitActive(rep, "C") {
			t.Fatalf("P3 must not activate while P1+P2 already deliver target capacity (step %d): %+v", i, rep.Exits)
		}
		if !exitActive(rep, "A") || !exitActive(rep, "B") {
			t.Fatalf("P1+P2 baseline must remain active (step %d): %+v", i, rep.Exits)
		}
		tt = tt.Add(1100 * time.Millisecond)
	}
	setSchedInflight(sc, "A", 0)
	setSchedInflight(sc, "B", 0)
}
