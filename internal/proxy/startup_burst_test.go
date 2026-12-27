package proxy

import (
	"testing"
	"time"

	"embybond/internal/config"
)

func TestStartupBurstStartsAllLinesThenDrainsLowestFirst(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 4, func(c *config.Config) {
		c.CooldownMS = 1000
		c.RecoveryObserveMS = 10000
		c.UpgradeWaitMS = 1000
		c.StartWindowMS = 1000
	})
	setProfile(sc, &MediaProfile{BitrateBps: 20_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	base := sc.started
	sc.activateStartupBurst(sc.order[0].e)

	// Burst must immediately activate all healthy configured exits with
	// unlimited gates so P1-P4 actually pull the first window in parallel.
	rep := sc.evaluate(base.Add(200 * time.Millisecond))
	if !rep.StartupBurst || rep.UpgradeState != "startup_burst" {
		t.Fatalf("expected startup burst report, got %+v", rep)
	}
	for _, ex := range rep.Exits {
		if !ex.Active {
			t.Fatalf("exit %s must be active during startup burst: %+v", ex.Name, rep.Exits)
		}
		if ex.GateState != "unlimited" {
			t.Fatalf("exit %s gate=%s, want unlimited during burst", ex.Name, ex.GateState)
		}
	}

	// Sustained target delivery for 1.2s ends the burst.
	for i := 1; i <= 8; i++ {
		tt := base.Add(time.Duration(i) * 300 * time.Millisecond)
		for _, name := range []string{"A", "B", "C", "D"} {
			setEffective(sc, name, 8, tt)
		}
		setEffective(sc, "A", 25, tt)
		setOrdered(sess, 25, tt)
		rep = sc.evaluate(tt)
	}
	if rep.StartupBurst {
		t.Fatalf("startup burst should finish after sustained target delivery: %+v", rep)
	}

	// After the burst, P1 alone covers the 20 Mbps target (P1 effective 25).
	// The scheduler must test and release P4, then P3, then P2 in that order.
	var drainOrder []string
	lastDrain := ""
	start := base.Add(8 * 300 * time.Millisecond)
	for i := 0; i < 120; i++ {
		tt := start.Add(time.Duration(i) * 500 * time.Millisecond)
		setEffective(sc, "A", 25, tt)
		for _, name := range []string{"B", "C", "D"} {
			setEffective(sc, name, 0, tt)
		}
		setOrdered(sess, 25, tt)
		rep = sc.evaluate(tt)
		if exitActive(rep, "D") || exitActive(rep, "C") || exitActive(rep, "B") {
			for _, ex := range rep.Exits {
				if ex.GateState == "draining" && ex.Name != lastDrain {
					drainOrder = append(drainOrder, ex.Name)
					lastDrain = ex.Name
				}
			}
		}
		if !exitActive(rep, "B") && !exitActive(rep, "C") && !exitActive(rep, "D") {
			break
		}
	}
	if exitActive(rep, "B") || exitActive(rep, "C") || exitActive(rep, "D") || !exitActive(rep, "A") {
		t.Fatalf("excess lines did not drain to P1-only: %+v", rep.Exits)
	}
	want := []string{"D", "C", "B"}
	if len(drainOrder) != len(want) {
		t.Fatalf("drain order=%v, want %v", drainOrder, want)
	}
	for i := range want {
		if drainOrder[i] != want[i] {
			t.Fatalf("drain order=%v, want %v", drainOrder, want)
		}
	}
	kinds := map[string]int{}
	for _, ev := range sc.s.events.recent() {
		kinds[ev.Kind]++
	}
	if kinds["schedule-burst-start"] != 1 || kinds["schedule-burst-end"] != 1 || kinds["schedule-downgrade"] != 3 {
		t.Fatalf("unexpected burst/downgrade events: %+v", kinds)
	}
}

func TestStartupBurstKeepsAllLinesWhileTargetShort(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 4, func(c *config.Config) {
		c.CooldownMS = 1000
		c.RecoveryObserveMS = 10000
	})
	setProfile(sc, &MediaProfile{BitrateBps: 80_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	base := sc.started
	sc.activateStartupBurst(sc.order[0].e)
	for i := 1; i <= 10; i++ {
		tt := base.Add(time.Duration(i) * 300 * time.Millisecond)
		for _, name := range []string{"A", "B", "C", "D"} {
			setEffective(sc, name, 15, tt)
		}
		setOrdered(sess, 40, tt) // below the 80 Mbps target
		rep := sc.evaluate(tt)
		if !rep.StartupBurst || !exitActive(rep, "D") {
			t.Fatalf("burst must stay aggressive while target is short at tick %d: %+v", i, rep)
		}
	}
}
