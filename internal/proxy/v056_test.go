package proxy

import (
	"testing"
	"time"

	"embybond/internal/config"
)

// v0.5.6/0.5.13: default allocation is supplement. P1+P2 are the mandatory core
// and stay unlimited; P3/P4 are capped only to the remaining gap after core capacity.
func TestV056SupplementIsDefaultAndCapsOnlyLowerGaps(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.SafetyFactor = 1.5
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
	})
	if sc.cfg.AllocationMode != "supplement" {
		t.Fatalf("default allocation_mode = %q, want supplement", sc.cfg.AllocationMode)
	}
	setProfile(sc, &MediaProfile{BitrateBps: 40_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	base := sc.started
	sc.mu.Lock()
	sc.order[1].active = true
	sc.order[1].enabledAt = base
	sc.order[2].active = true
	sc.order[2].enabledAt = base
	sc.mu.Unlock()
	tt := base.Add(1100 * time.Millisecond)
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	setSchedInflight(sc, "B", sc.cfg.ExitConcurrency)
	setSchedInflight(sc, "C", sc.cfg.ExitConcurrency)
	setEffective(sc, "A", 15, tt)
	setEffective(sc, "B", 14, tt)
	setEffective(sc, "C", 20, tt)
	// This fixture represents known line capacities, not quota-limited observations.
	setCapacity(sc, "A", 15, 1, tt)
	setCapacity(sc, "B", 14, 1, tt)
	setCapacity(sc, "C", 20, 1, tt)
	setOrdered(sess, 49, tt)
	rep := sc.evaluate(tt)
	if rep.AllocationMode != "supplement" {
		t.Fatalf("report allocation_mode = %q", rep.AllocationMode)
	}
	if rep.GateTargetMbps < 59.9 || rep.GateTargetMbps > 60.1 {
		t.Fatalf("gate target = %.2f, want 60", rep.GateTargetMbps)
	}
	// P1+P2 are the baseline aggregation pair: both stay unlimited. P3 gets
	// min(remaining gap after P1/P2 60-15-14=31, its capacity 20) = 20.
	if g := rep.Exits[0].GateMbps; g != 0 || rep.Exits[0].GateState != "unlimited" {
		t.Fatalf("P1 gate = %.1f state=%s, want unlimited", g, rep.Exits[0].GateState)
	}
	if g := rep.Exits[1].GateMbps; g != 0 || rep.Exits[1].GateState != "unlimited" {
		t.Fatalf("P2 core gate = %.1f state=%s, want unlimited", g, rep.Exits[1].GateState)
	}
	if g := rep.Exits[2].GateMbps; !almost(g, 20, 0.6) {
		t.Fatalf("P3 supplement gate = %.1f, want 20", g)
	}
}

// v0.5.6: balanced mode splits the target equally among active lines.
func TestV056BalancedSplitsTargetEquallyAmongActiveLines(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.AllocationMode = "balanced"
		c.SafetyFactor = 1.5
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
	})
	setProfile(sc, &MediaProfile{BitrateBps: 40_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	base := sc.started
	sc.mu.Lock()
	sc.order[1].active = true
	sc.order[1].enabledAt = base
	sc.order[2].active = true
	sc.order[2].enabledAt = base
	sc.mu.Unlock()
	tt := base.Add(1100 * time.Millisecond)
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	setSchedInflight(sc, "B", sc.cfg.ExitConcurrency)
	setSchedInflight(sc, "C", sc.cfg.ExitConcurrency)
	setEffective(sc, "A", 15, tt)
	setEffective(sc, "B", 14, tt)
	setEffective(sc, "C", 20, tt)
	setOrdered(sess, 49, tt)
	rep := sc.evaluate(tt)
	if rep.AllocationMode != "balanced" {
		t.Fatalf("report allocation_mode = %q", rep.AllocationMode)
	}
	// Capacity-constrained water filling caps each line at its capability:
	// P1=15, P2=14, P3=20 (total 49 < target 60).
	want := []float64{15, 14, 20}
	for i := 0; i < 3; i++ {
		if g := rep.Exits[i].GateMbps; !almost(g, want[i], 0.6) {
			t.Fatalf("P%d balanced gate = %.1f, want %.1f: %+v", i+1, g, want[i], rep.Exits)
		}
	}
}

// v0.5.6: balanced mode still adds the next priority tier when every active
// line is maxed out under its equal share (P1 gated at its 30 Mbps share with
// zero in-flight slots still counts as maxed; P2 at its upstream cap).
func TestV056BalancedAddsNextTierWhenAllActiveLinesAreMaxed(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.AllocationMode = "balanced"
		c.SafetyFactor = 1.5
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
	})
	setProfile(sc, &MediaProfile{BitrateBps: 40_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	base := sc.started
	sc.mu.Lock()
	sc.order[1].active = true
	sc.order[1].enabledAt = base
	sc.mu.Unlock()
	tt := base.Add(1100 * time.Millisecond)
	// P1 is limited by its 30 Mbps equal share (0 in-flight is expected while
	// waiting for tokens); P2 is upstream-capped at 5 Mbps with full slots.
	setEffective(sc, "A", 30, tt)
	setSchedInflight(sc, "A", 0)
	setEffective(sc, "B", 5, tt)
	setSchedInflight(sc, "B", sc.cfg.ExitConcurrency)
	setOrdered(sess, 35, tt)
	sess.addHeadWait(1100 * time.Millisecond)
	sc.evaluate(tt)
	tt = tt.Add(1100 * time.Millisecond)
	setEffective(sc, "A", 30, tt)
	setSchedInflight(sc, "A", 0)
	setEffective(sc, "B", 5, tt)
	setSchedInflight(sc, "B", sc.cfg.ExitConcurrency)
	setOrdered(sess, 35, tt)
	sess.addHeadWait(1100 * time.Millisecond)
	rep := sc.evaluate(tt)
	if !exitActive(rep, "C") {
		t.Fatalf("balanced mode should add P3 when P1/P2 are maxed under their shares and total is short: %+v", rep.Exits)
	}
}

// v0.5.6: balanced mode must not jump to P3 while an active line is below its
// share and not using its concurrency slots (idle/head-blocked line).
func TestV056BalancedDoesNotAddNextTierWhileActiveLineIsIdleBelowShare(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.AllocationMode = "balanced"
		c.SafetyFactor = 1.5
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
	})
	setProfile(sc, &MediaProfile{BitrateBps: 40_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	base := sc.started
	sc.mu.Lock()
	sc.order[1].active = true
	sc.order[1].enabledAt = base
	sc.mu.Unlock()
	win := int64(sc.cfg.WindowBytes())
	sess.addBuffered(win)
	defer sess.addBuffered(-win)
	tt := base.Add(1100 * time.Millisecond)
	for i := 0; i < 5; i++ {
		tt = tt.Add(1100 * time.Millisecond)
		setCapacity(sc, "A", 60, 1, tt)
		setCapacity(sc, "B", 60, 1, tt)
		setEffective(sc, "A", 5, tt)
		setSchedInflight(sc, "A", 0)
		setEffective(sc, "B", 5, tt)
		setSchedInflight(sc, "B", 0)
		setOrdered(sess, 0, tt)
		sess.addHeadWait(1100 * time.Millisecond)
		rep := sc.evaluate(tt)
		if exitActive(rep, "C") {
			t.Fatalf("balanced mode must not add P3 while P1/P2 are idle below share (step %d): %+v", i, rep.Exits)
		}
	}
}
