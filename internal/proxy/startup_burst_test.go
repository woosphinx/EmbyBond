package proxy

import (
	"net"
	"net/url"
	"strings"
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

	// After the burst, P1+P2 are the mandatory aggregation floor even when P1
	// alone covers the 20 Mbps target. Only excess tiers P4 and P3 are released,
	// in P4 -> P3 order; P2 is never drained to standby.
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
		for _, ex := range rep.Exits {
			if ex.GateState == "draining" && ex.Name != lastDrain {
				drainOrder = append(drainOrder, ex.Name)
				lastDrain = ex.Name
			}
		}
		if !exitActive(rep, "C") && !exitActive(rep, "D") {
			break
		}
	}
	if !exitActive(rep, "A") || !exitActive(rep, "B") || exitActive(rep, "C") || exitActive(rep, "D") {
		t.Fatalf("drain must stop at P1+P2 baseline, got: %+v", rep.Exits)
	}
	want := []string{"D", "C"}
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
	if kinds["schedule-burst-start"] != 1 || kinds["schedule-burst-end"] != 1 || kinds["schedule-downgrade"] != 2 {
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

// A healthy P2 whose first lazy verification was canceled must keep retrying
// and be re-admitted above already-active P3/P4. This preserves the stop order
// P4 -> P3 -> P2 instead of leaving P2 on standby while P3/P4 keep serving.
func TestHigherPriorityStandbyRetriesVerificationAboveLowerActiveLines(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:10902")
	if err != nil {
		t.Skipf("cannot bind B socks stub port: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				var b [256]byte
				_, _ = conn.Read(b[:])
				// Hold the SOCKS handshake open so the verification remains
				// in flight while we inspect the scheduler state.
			}(c)
		}
	}()
	sc, _, sess := newAdaptiveTestScheduler(t, 4, func(c *config.Config) {
		c.MediaRedirectHosts = []string{"media.example.com"}
	})
	now := time.Now()
	setProfile(sc, &MediaProfile{BitrateBps: 20_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	mediaURL, _ := url.Parse("https://media.example.com/movie")
	sc.m.urlMu.Lock()
	sc.m.curURL = mediaURL
	sc.m.baseURL = mediaURL
	sc.m.urlMu.Unlock()
	sc.mu.Lock()
	sc.started = now.Add(-2 * time.Second)
	sc.m.lazyVerify = true
	sc.m.meta = &mediaMeta{total: 6 * 1024 * 1024, etag: `"v1"`, baseSamples: [][32]byte{{1}}}
	sc.m.verifiedExits = map[string]time.Time{"A": now, "C": now, "D": now}
	for _, se := range sc.order {
		se.enabledAt = now.Add(-3 * time.Second)
		se.verifiedTotal = sc.m.meta.total
		se.verifiedETag = sc.m.meta.etag
		switch se.e.Name {
		case "A", "C", "D":
			se.active = true
			se.verified = true
			se.verifiedAt = now
			se.reason = "active-verified"
		case "B":
			se.active = false
			se.verified = false
			se.reason = "verification canceled; will retry automatically"
		}
	}
	sc.mu.Unlock()
	a := sc.order[0]
	b := sc.order[1]
	c := sc.order[2]
	setEffective(sc, "A", 10, now)
	setEffective(sc, "B", 0, now)
	setEffective(sc, "C", 10, now)
	setEffective(sc, "D", 0, now)
	setOrdered(sess, 20, now)
	rep := sc.evaluate(now)
	if exitActive(rep, "B") {
		t.Fatalf("B must not become active before verification passes: %+v", rep.Exits)
	}
	sc.mu.Lock()
	state := b.verifyState
	reason := b.reason
	sc.mu.Unlock()
	if state != "verifying" {
		t.Fatalf("healthy higher-priority P2 did not restart verification (state=%q reason=%q); P3/P4 would stay active ahead of P2: %+v", state, reason, rep.Exits)
	}
	if a == nil || c == nil {
		t.Fatal("setup error")
	}
	// Once verification passes, P2 must be re-admitted. Excess lower-priority
	// lines are then reclaimed in P4 -> P3 order, never by stopping P2.
	sc.m.verifyMu.Lock()
	sc.m.verifiedExits["B"] = now
	sc.m.verifyMu.Unlock()
	sc.finishExitVerification(b.e, verifyOutcome{ok: true, at: now})
	sc.mu.Lock()
	activeB := b.active
	sc.mu.Unlock()
	if !activeB {
		t.Fatal("verified P2 should be re-admitted above active P3/P4")
	}
	base := time.Now()
	for i := 0; i < 80; i++ {
		tt := base.Add(time.Duration(i) * 500 * time.Millisecond)
		setEffective(sc, "A", 10, tt)
		setEffective(sc, "B", 10, tt)
		setEffective(sc, "C", 0, tt)
		setEffective(sc, "D", 0, tt)
		setOrdered(sess, 20, tt)
		rep = sc.evaluate(tt)
		if !exitActive(rep, "C") && !exitActive(rep, "D") {
			break
		}
	}
	if !exitActive(rep, "A") || !exitActive(rep, "B") || exitActive(rep, "C") || exitActive(rep, "D") {
		t.Fatalf("after verification P1+P2 should remain with P4/P3 stopped: %+v", rep.Exits)
	}
	var drainOrder []string
	for _, ev := range sc.s.events.recent() {
		if ev.Kind == "schedule-downgrade" && (strings.Contains(ev.Msg, "P4") || strings.Contains(ev.Msg, "P3") || strings.Contains(ev.Msg, "P2")) {
			switch {
			case strings.Contains(ev.Msg, "P4"):
				drainOrder = append(drainOrder, "P4")
			case strings.Contains(ev.Msg, "P3"):
				drainOrder = append(drainOrder, "P3")
			case strings.Contains(ev.Msg, "P2"):
				drainOrder = append(drainOrder, "P2")
			}
		}
	}
	if len(drainOrder) < 2 || drainOrder[0] != "P4" || drainOrder[1] != "P3" {
		t.Fatalf("lower-priority drain order = %v, want P4 then P3", drainOrder)
	}
	_ = c
}
