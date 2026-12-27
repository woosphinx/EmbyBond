package proxy

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"embybond/internal/config"
)

func setCapacity(sc *adaptiveScheduler, name string, capMbps, conf float64, now time.Time) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, se := range sc.order {
		if se.e.Name == name {
			se.capacityMbps = capMbps
			se.capacityConfidence = conf
			se.capacityUpdatedAt = now
			se.capacitySamples = 8
			return
		}
	}
}

func TestV057UnverifiedExitCannotParticipateInFailover(t *testing.T) {
	sc, _, _ := newAdaptiveTestScheduler(t, 3, nil)
	now := time.Now()
	m := &mapping{
		id: "map-p0", lazyVerify: true,
		meta:          &mediaMeta{total: 6 * 1024 * 1024, etag: `"v1"`},
		verifiedExits: map[string]time.Time{"A": now},
		verifyResults: map[string]verifyOutcome{},
	}
	sc.mu.Lock()
	sc.m = m
	for _, se := range sc.order {
		se.active = false
		se.verified = false
		se.verifyState = ""
	}
	a := sc.order[0]
	b := sc.order[1]
	c := sc.order[2]
	a.active = true
	a.verified = true
	a.verifiedAt = now
	a.verifiedTotal = m.meta.total
	a.verifiedETag = m.meta.etag
	b.verifyState = "verifying" // verification in flight, not yet approved
	c.verifyState = "rejected"
	canUseB := sc.canUseExitLocked(b, now)
	canUseC := sc.canUseExitLocked(c, now)
	canUseA := sc.canUseExitLocked(a, now)
	sc.mu.Unlock()
	if !canUseA {
		t.Fatal("verified active exit A should be usable")
	}
	if canUseB {
		t.Fatal("unverified verifier B must not be usable before verification completes")
	}
	if canUseC {
		t.Fatal("rejected exit C must not be usable")
	}

	// A fails: B must stay standby while verification is still in progress.
	sc.onExitFailure(a.e, false)
	sc.mu.Lock()
	if b.active {
		sc.mu.Unlock()
		t.Fatal("unverified exit was activated directly by failover")
	}
	sc.mu.Unlock()
	if got := sc.activeExits(); len(got) != 0 {
		t.Fatalf("activeExits returned an unverified exit: %v", got)
	}

	// With all candidates unavailable and no in-flight verification, chooseExit
	// must end safely instead of spinning forever.
	sc.mu.Lock()
	b.verifyState = "rejected"
	sc.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := sc.chooseExit(ctx, 64*1024); err != errNoExit {
		t.Fatalf("chooseExit with no verified candidates err=%v want errNoExit", err)
	}

	// Only a verified outcome may activate the zero-active fallback.
	sc.mu.Lock()
	b.verifyState = ""
	b.verified = false
	b.active = false
	sc.mu.Unlock()
	// The real verifier publishes the mapping result before notifying the scheduler.
	m.verifyMu.Lock()
	m.verifiedExits["B"] = now
	m.verifyMu.Unlock()
	sc.finishExitVerification(b.e, verifyOutcome{ok: true, at: now})
	sc.mu.Lock()
	if !b.active || !b.verified {
		sc.mu.Unlock()
		t.Fatal("verified outcome did not activate standby exit")
	}
	sc.mu.Unlock()
}

func TestV057ConcurrentVerificationSharesSingleFlight(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.Mode = "smart"
		c.EntityValidation = "strict"
	})
	_, mediaPath := env.loginAndGetMapping(t, nil)
	id := mediaPath[len("/__embybond/media/"):]
	env.server.mapMu.Lock()
	m := env.server.mappings[id]
	env.server.mapMu.Unlock()
	if m == nil {
		t.Fatal("mapping not found")
	}
	ctx := context.Background()
	hdr := http.Header{"Range": {"bytes=0-0"}}
	if _, _, err := env.server.probeMetadata(ctx, m, hdr); err != nil {
		t.Fatalf("probe metadata: %v", err)
	}
	// B is not lazy-verified yet. Two callers request verification concurrently.
	bExit := env.server.exits[1]
	before := len(env.stateB.snapshotRecords())
	var wg sync.WaitGroup
	results := make([]verifyOutcome, 2)
	start := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		results[0] = env.server.verifyExitForMapping(ctx, m, bExit)
	}()
	// Ensure the first call has published the flight before the second caller
	// joins it, making the single-flight assertion deterministic.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.verifyMu.Lock()
		running := m.verifyingExits[bExit.Name]
		m.verifyMu.Unlock()
		if running {
			break
		}
		time.Sleep(time.Millisecond)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		results[1] = env.server.verifyExitForMapping(ctx, m, bExit)
	}()
	close(start)
	wg.Wait()
	for i := 0; i < 2; i++ {
		if !results[i].ok {
			t.Fatalf("verify caller %d result=%+v", i, results[i])
		}
	}
	after := len(env.stateB.snapshotRecords())
	// One verification consists of metadata probe + sampled windows. A duplicate
	// flight would roughly double this count.
	if after-before <= 0 || after-before > 8 {
		t.Fatalf("concurrent verification issued %d upstream requests, want one shared flight", after-before)
	}
	env.server.mapMu.Lock()
	flightsLeft := len(m.verifyFlights)
	env.server.mapMu.Unlock()
	if flightsLeft != 0 {
		t.Fatalf("verification flight leaked: %d", flightsLeft)
	}
}

func TestV057QuotaLimitedThroughputDoesNotLowerCapacity(t *testing.T) {
	sc, _, _ := newAdaptiveTestScheduler(t, 1, nil)
	se := sc.order[0]
	now := time.Now()
	sc.mu.Lock()
	se.limited = true
	se.gate = &rateGate{burst: 64 * 1024}
	se.gate.setRate(5e6/8, now)
	se.inflight = sc.cfg.ExitConcurrency
	se.capacityMbps = 40
	se.capacityConfidence = 1
	se.capacityUpdatedAt = now
	se.capacitySamples = 8
	sc.sess.mu.Lock()
	sc.sess.firstByteAt = now.Add(-3 * time.Second)
	sc.sess.deliveredSamples = []deliveredSample{{at: now, bytes: int64(30e6 / 8 * 3)}}
	sc.sess.mu.Unlock()
	sc.lastDemandState = "demand"
	sc.demandDetail = "normal_playback"
	sc.updateCapacityLocked(se, 5, now)
	got := se.capacityMbps
	sc.mu.Unlock()
	if got < 39.5 {
		t.Fatalf("quota limited sample lowered capacity to %.2f, want ~40", got)
	}

	// An unlimited saturated sample may adjust downward smoothly.
	sc.mu.Lock()
	se.limited = false
	se.gate = nil
	se.capacityUpdatedAt = now
	se.samples = []byteSample{{at: now, bytes: int64(10e6 / 8 * 3)}}
	sc.updateCapacityLocked(se, 10, now)
	got = se.capacityMbps
	confidence := se.capacityConfidence
	sc.mu.Unlock()
	if got >= 39.9 || got < 30 {
		t.Fatalf("unlimited saturated sample capacity=%.2f, want EWMA downward from 40", got)
	}
	if confidence <= 0 || confidence > 1 {
		t.Fatalf("capacity confidence out of range: %.2f", confidence)
	}
}

func TestV057BalancedWaterFillingAndUnknownCapacity(t *testing.T) {
	got := balancedAllocation(30, []float64{5, 15, 25})
	want := []float64{5, 12.5, 12.5}
	for i := range want {
		if !almost(got[i], want[i], 0.01) {
			t.Fatalf("allocation[%d]=%.2f want %.2f (all=%v)", i, got[i], want[i], got)
		}
	}
	unknown := balancedAllocation(30, []float64{0, 0, 0})
	for i := range unknown {
		if !almost(unknown[i], 10, 0.01) {
			t.Fatalf("unknown capacity should get controlled learning share: %v", unknown)
		}
	}
}

func TestV057SupplementAllocatesByPriorityAndRemainingGap(t *testing.T) {
	// Example 1: target 30, P1=15, P2=14, P3=20 -> P1/P2 unlimited core, P3 gets
	// the remaining 1 Mbps gap, P4 standby.
	sc, _, sess := newAdaptiveTestScheduler(t, 4, func(c *config.Config) {
		c.AllocationMode = "supplement"
		c.SafetyFactor = 1.0
		c.ExitConcurrency = 4
	})
	setProfile(sc, &MediaProfile{BitrateBps: 30_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	now := time.Now()
	setOrdered(sess, 45, now)
	for i, n := range []string{"A", "B", "C"} {
		sc.order[i].active = true
		sc.order[i].enabledAt = sc.started.Add(-time.Minute)
		sc.order[i].limited = i > 0
		if i > 0 {
			sc.order[i].gate = &rateGate{burst: 64 * 1024}
		}
		setCapacity(sc, n, float64([]int{15, 14, 20}[i]), 1, now)
		setEffective(sc, n, float64([]int{15, 14, 20}[i]), now)
	}
	rep := sc.evaluate(now)
	if rep.Exits[0].GateMbps != 0 || rep.Exits[0].GateState != "unlimited" {
		t.Fatalf("P1 should be unlimited: %+v", rep.Exits[0])
	}
	if rep.Exits[1].GateMbps != 0 || rep.Exits[1].GateState != "unlimited" {
		t.Fatalf("P2 is part of the baseline pair and should be unlimited: %+v", rep.Exits[1])
	}
	if !almost(rep.Exits[2].GateMbps, 1, 0.3) {
		t.Fatalf("supplement gate P3 = %.2f, want 1", rep.Exits[2].GateMbps)
	}
	if rep.Exits[3].Active {
		t.Fatalf("P4 must stay standby, got %+v", rep.Exits[3])
	}

	// Example 2: target 30, P1=10, P2=25 -> both baseline lines are unlimited;
	// their combined 35 Mbps covers the target without P3/P4.
	sc2, _, sess2 := newAdaptiveTestScheduler(t, 4, func(c *config.Config) {
		c.AllocationMode = "supplement"
		c.SafetyFactor = 1.0
	})
	setProfile(sc2, &MediaProfile{BitrateBps: 30_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	now2 := time.Now()
	setOrdered(sess2, 45, now2)
	sc2.order[0].active = true
	sc2.order[0].enabledAt = sc2.started.Add(-time.Minute)
	sc2.order[1].active = true
	sc2.order[1].enabledAt = sc2.started.Add(-time.Minute)
	sc2.order[1].limited = true
	sc2.order[1].gate = &rateGate{burst: 64 * 1024}
	setCapacity(sc2, "A", 10, 1, now2)
	setCapacity(sc2, "B", 25, 1, now2)
	setEffective(sc2, "A", 10, now2)
	setEffective(sc2, "B", 25, now2)
	rep2 := sc2.evaluate(now2)
	if rep2.Exits[1].GateState != "unlimited" {
		t.Fatalf("P2 baseline gate state = %s, want unlimited", rep2.Exits[1].GateState)
	}
	if rep2.Exits[2].Active || rep2.Exits[3].Active {
		t.Fatalf("P3/P4 should stay standby: %+v %+v", rep2.Exits[2], rep2.Exits[3])
	}
}

func TestV057SupplementQuotaLimitedSampleDoesNotLockCapacity(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 4, func(c *config.Config) {
		c.AllocationMode = "supplement"
		c.SafetyFactor = 1.0
		c.ExitConcurrency = 4
	})
	setProfile(sc, &MediaProfile{BitrateBps: 30_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	now := time.Now()
	setOrdered(sess, 45, now)
	// P1=15, P2 started with a single quota-limited sample of 2.5Mbps,
	// P3=20. P2 still has room to grow, so P3 should only carry the
	// conservative gap while P2 receives a bounded learning allowance.
	sc.order[0].active = true
	sc.order[0].enabledAt = sc.started.Add(-time.Minute)
	sc.order[1].active = true
	sc.order[1].enabledAt = sc.started.Add(-time.Minute)
	sc.order[1].limited = true
	sc.order[1].gate = &rateGate{burst: 64 * 1024}
	sc.order[1].capacityMbps = 2.5
	sc.order[1].capacityConfidence = 0.35
	sc.order[1].capacityUpdatedAt = now
	sc.order[1].capacitySamples = 1
	sc.order[2].active = true
	sc.order[2].enabledAt = sc.started.Add(-time.Minute)
	sc.order[2].limited = true
	sc.order[2].gate = &rateGate{burst: 64 * 1024}
	setCapacity(sc, "A", 15, 1, now)
	setCapacity(sc, "C", 20, 1, now)
	setEffective(sc, "A", 15, now)
	setEffective(sc, "B", 2.5, now)
	setEffective(sc, "C", 15, now)
	sc.lastDemandState = "demand"
	sc.demandDetail = "normal_playback"

	rep := sc.evaluate(now)
	if rep.Exits[1].GateState != "unlimited" {
		t.Fatalf("P2 is core baseline and must stay unlimited, got %s", rep.Exits[1].GateState)
	}
	if !almost(rep.Exits[2].GateMbps, 12.5, 0.3) {
		t.Fatalf("P3 gate=%.2f, want conservative gap 12.5Mbps", rep.Exits[2].GateMbps)
	}

	// P2 proves higher throughput as a core line; its contribution reduces the
	// remaining gap, so optional P3's conservative gate must shrink.
	prevC := rep.Exits[2].GateMbps
	for _, sample := range []float64{5, 8, 10} {
		b := sc.order[1]
		sc.observeChunk(b.e, int64(sample*1e6/8), now, now.Add(time.Second), false)
		setEffective(sc, "B", sample, now.Add(time.Second))
		now = now.Add(time.Second)
		rep = sc.evaluate(now)
		if rep.Exits[1].GateState != "unlimited" {
			t.Fatalf("P2 core gate changed to %s", rep.Exits[1].GateState)
		}
		if rep.Exits[2].GateMbps >= prevC {
			t.Fatalf("P3 conservative gate did not shrink after P2 sample %.1f: %.2f -> %.2f", sample, prevC, rep.Exits[2].GateMbps)
		}
		prevC = rep.Exits[2].GateMbps
	}
}

func TestV058TopLineEffectiveThroughputReducesLowerGap(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.AllocationMode = "supplement"
		c.SafetyFactor = 1.0
		c.ExitConcurrency = 4
	})
	setProfile(sc, &MediaProfile{BitrateBps: 30_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	now := time.Now()
	setOrdered(sess, 45, now)
	for i := 0; i < 3; i++ {
		sc.order[i].active = true
		sc.order[i].enabledAt = sc.started.Add(-time.Minute)
	}
	sc.order[1].limited = true
	sc.order[1].gate = &rateGate{burst: 64 * 1024}
	sc.order[2].limited = true
	sc.order[2].gate = &rateGate{burst: 64 * 1024}
	// Production snapshot: P1 cap estimate is still converging at 8.7 but
	// effective is 22; P2 cap 3.8; P3 cap 21.5. At a 30Mbps target P3 should
	// cover ~4.2Mbps (after P1's real 22 + P2 3.8) rather than ~9Mbps.
	setCapacity(sc, "A", 8.7, 0.469, now)
	setCapacity(sc, "B", 3.8, 0.35, now)
	setCapacity(sc, "C", 21.5, 0.35, now)
	sc.order[1].capacitySamples = 1
	setEffective(sc, "A", 22, now)
	setEffective(sc, "B", 3.8, now)
	setEffective(sc, "C", 0, now)
	sc.lastDemandState = "demand"
	sc.demandDetail = "normal_playback"
	rep := sc.evaluate(now)
	if rep.Exits[2].GateMbps > 4.5 || rep.Exits[2].GateMbps < 3.5 {
		t.Fatalf("P3 gate=%.2f, want ~4.2Mbps (remaining gap after P1's actual 22Mbps + P2 3.8)", rep.Exits[2].GateMbps)
	}
	if rep.Exits[0].GateState != "unlimited" {
		t.Fatalf("P1 top line should remain unlimited, got gate_state=%q gate=%.2f", rep.Exits[0].GateState, rep.Exits[0].GateMbps)
	}
}

func TestV058ActiveLineRefreshesVerificationWithoutDrop(t *testing.T) {
	sc, _, _ := newAdaptiveTestScheduler(t, 1, nil)
	now := time.Now()
	m := &mapping{
		id: "map-refresh", lazyVerify: true,
		meta:          &mediaMeta{total: 100, etag: `"v1"`},
		verifiedExits: map[string]time.Time{"A": now},
		verifyResults: map[string]verifyOutcome{},
	}
	sc.mu.Lock()
	sc.m = m
	a := sc.order[0]
	a.active = true
	a.verified = true
	a.verifiedAt = now
	a.verifiedTotal = 100
	a.verifiedETag = `"v1"`
	fresh := sc.needsActiveVerificationRefreshLocked(a, now)
	staleAt := now.Add(verificationTTL)
	stale := sc.needsActiveVerificationRefreshLocked(a, staleAt)
	// Simulate a stale active line whose background refresh is in flight.
	a.verifiedAt = now.Add(-verificationTTL - 5*time.Second)
	m.verifiedExits["A"] = a.verifiedAt
	a.verifyState = "verifying"
	a.verifyActive = true
	usableDuringRefresh := sc.canUseExitLocked(a, now)
	a.verifyActive = false
	usableAfterDrop := sc.canUseExitLocked(a, now)
	sc.mu.Unlock()
	if fresh {
		t.Fatal("fresh active line should not request a refresh")
	}
	if !stale {
		t.Fatal("active line approaching verification TTL should request a refresh")
	}
	if !usableDuringRefresh {
		t.Fatal("active line should keep serving while its background consistency refresh is in flight")
	}
	if usableAfterDrop {
		t.Fatal("expired unrefreshed active line must not remain usable")
	}
}

func TestV057BalancedReallocatesSlowExitWithoutPrematureP4(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 4, func(c *config.Config) {
		c.AllocationMode = "balanced"
		c.SafetyFactor = 1.0
	})
	setProfile(sc, &MediaProfile{BitrateBps: 30_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	now := time.Now()
	setOrdered(sess, 40, now)
	for i, n := range []string{"A", "B", "C"} {
		sc.order[i].active = true
		sc.order[i].enabledAt = sc.started.Add(-time.Minute)
		sc.order[i].limited = true
		sc.order[i].gate = &rateGate{burst: 64 * 1024}
		setCapacity(sc, n, float64([]int{5, 15, 25}[i]), 1, now)
		setEffective(sc, n, float64([]int{5, 15, 25}[i]), now)
	}
	rep := sc.evaluate(now)
	if !almost(rep.Exits[0].GateMbps, 5, 0.3) || !almost(rep.Exits[1].GateMbps, 12.5, 0.3) || !almost(rep.Exits[2].GateMbps, 12.5, 0.3) {
		t.Fatalf("water filling gates = %.2f/%.2f/%.2f, want 5/12.5/12.5",
			rep.Exits[0].GateMbps, rep.Exits[1].GateMbps, rep.Exits[2].GateMbps)
	}
	if rep.Exits[3].Active {
		t.Fatal("P4 activated even though active exits cover the 30Mbps target")
	}
}

func TestV057BalancedDrainCanExitRecoveredLowerPriority(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.AllocationMode = "balanced"
		c.SafetyFactor = 1.0
		c.RecoveryObserveMS = 10000
		c.CooldownMS = 1000
	})
	setProfile(sc, &MediaProfile{BitrateBps: 30_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	base := time.Now()
	sc.mu.Lock()
	a := sc.order[0]
	b := sc.order[1]
	cc := sc.order[2]
	for _, se := range []*schedExit{a, b, cc} {
		se.active = true
		se.enabledAt = base.Add(-time.Minute)
		se.limited = true
		se.gate = &rateGate{burst: 64 * 1024}
	}
	setOrdered(sess, 35, base)
	// P1+P2 are the permanent core; C is the optional third line that can be
	// drained once the balanced plan shows the core covers demand.
	a.capacityMbps, a.capacityConfidence, a.capacityUpdatedAt = 40, 1, base
	b.capacityMbps, b.capacityConfidence, b.capacityUpdatedAt = 20, 1, base
	cc.capacityMbps, cc.capacityConfidence, cc.capacityUpdatedAt = 15, 1, base
	sc.mu.Unlock()

	tt := base
	draining := false
	for i := 0; i < 16; i++ {
		tt = tt.Add(time.Second)
		setOrdered(sess, 35, tt)
		setEffective(sc, "A", 20, tt)
		setEffective(sc, "B", 15, tt)
		setEffective(sc, "C", 0, tt)
		sc.evaluate(tt)
		sc.mu.Lock()
		if sc.drain.active && sc.drain.target == cc {
			draining = true
		}
		sc.mu.Unlock()
		if draining {
			break
		}
	}
	if !draining {
		t.Fatal("balanced mode never started controlled drain probe for optional P3")
	}
	for i := 0; i < 14; i++ {
		tt = tt.Add(time.Second)
		setOrdered(sess, 35, tt)
		setEffective(sc, "A", 20, tt)
		setEffective(sc, "B", 15, tt)
		setEffective(sc, "C", 0, tt)
		sc.evaluate(tt)
		sc.mu.Lock()
		inactive := !cc.active
		sc.mu.Unlock()
		if inactive {
			sc.mu.Lock()
			coreOK := a.active && b.active
			sc.mu.Unlock()
			if !coreOK {
				t.Fatal("P1+P2 baseline must remain active after draining optional P3")
			}
			return
		}
	}
	t.Fatal("optional lower-priority exit did not exit after P1+P2 sustained target")
}

func TestV057HedgeAndRetryRespectConcurrencyAndBudget(t *testing.T) {
	sc, _, _ := newAdaptiveTestScheduler(t, 2, func(c *config.Config) {
		c.ChunkSizeKB = 64
		c.ExitConcurrency = 1
	})
	now := time.Now()
	sc.mu.Lock()
	a := sc.order[0]
	b := sc.order[1]
	for _, se := range sc.order {
		se.active = true
		se.verified = true
		se.verifyState = ""
		se.verifiedAt = now
		se.enabledAt = now.Add(-time.Minute)
		se.samples = []byteSample{{at: now, bytes: int64(10e6 / 8 * 3)}}
	}
	a.inflight = 1 // owner busy downloading the slow chunk
	b.limited = true
	b.gate = &rateGate{burst: 64 * 1024}
	b.gate.setRate(0, now)
	sc.hedgeInflight = 0
	sc.retryInflight = 0
	sc.emergencyCap = 4 * 64 * 1024
	sc.emergencyTokens = sc.emergencyCap
	sc.emergencyLast = now
	sc.mu.Unlock()

	e, emergency, ok := sc.tryAcquireHedge(a.e, 64*1024)
	if !ok || e == nil || !emergency {
		t.Fatalf("first emergency hedge not allowed: ok=%v e=%v emergency=%v", ok, e, emergency)
	}
	if _, _, ok2 := sc.tryAcquireHedge(a.e, 64*1024); ok2 {
		t.Fatal("second concurrent hedge must be rejected by hedgeInflight limit")
	}
	sc.doneHedge(e)

	// Retry in emergency mode only allows one concurrent retry and consumes the
	// bounded emergency byte budget.
	re, remOk, rok := sc.tryAcquireRetry(a.e, 64*1024)
	if !rok || !remOk {
		t.Fatalf("first emergency retry not allowed: ok=%v emergency=%v", rok, remOk)
	}
	if _, _, rok2 := sc.tryAcquireRetry(a.e, 64*1024); rok2 {
		t.Fatal("second concurrent emergency retry must be rejected")
	}
	sc.doneRetry(re, remOk)
	for i := 0; i < 6; i++ {
		r2, em2, ok := sc.tryAcquireRetry(a.e, 64*1024)
		if !ok {
			break
		}
		sc.doneRetry(r2, em2)
	}
	sc.mu.Lock()
	rem := sc.emergencyTokens
	sc.hedgeInflight = 0
	sc.retryInflight = 0
	sc.emergencyTokens = 0
	sc.emergencyLast = now
	sc.mu.Unlock()
	if rem > 1024 {
		t.Fatalf("emergency budget was not consumed: remaining=%v", rem)
	}
	if _, _, ok := sc.tryAcquireHedge(a.e, 64*1024); ok {
		t.Fatal("hedge allowed with zero gate quota and empty emergency budget")
	}
}

func TestV057GateStateDistinguishesZeroFromUnlimited(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 4, func(c *config.Config) {
		c.AllocationMode = "supplement"
		c.SafetyFactor = 1.0
	})
	setProfile(sc, &MediaProfile{BitrateBps: 30_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	now := time.Now()
	setOrdered(sess, 40, now)
	sc.mu.Lock()
	a, b, cc := sc.order[0], sc.order[1], sc.order[2]
	a.active = true
	a.enabledAt = sc.started.Add(-time.Minute)
	b.active = true
	b.enabledAt = sc.started.Add(-time.Minute)
	cc.active = true
	// Keep the optional line inside its dwell window so this test exercises
	// gate-state reporting (zero vs unlimited) rather than the drain probe.
	cc.enabledAt = sc.started
	b.limited = true
	b.gate = &rateGate{burst: 64 * 1024}
	cc.limited = true
	cc.gate = &rateGate{burst: 64 * 1024}
	a.capacityMbps, a.capacityConfidence, a.capacityUpdatedAt = 30, 1, now
	b.capacityMbps, b.capacityConfidence, b.capacityUpdatedAt = 0, 0, now
	cc.gate.resetForGap(now, false, 0)
	sc.mu.Unlock()
	rep := sc.evaluate(now)
	if rep.Exits[0].GateState != "unlimited" {
		t.Fatalf("P1 state=%s want unlimited", rep.Exits[0].GateState)
	}
	if rep.Exits[1].GateState != "unlimited" {
		t.Fatalf("P2 core baseline state=%s want unlimited", rep.Exits[1].GateState)
	}
	if rep.Exits[2].GateState != "zero" {
		t.Fatalf("optional P3 assigned 0 should report zero, got %s (gate=%.2f)", rep.Exits[2].GateState, rep.Exits[2].GateMbps)
	}
	if rep.Exits[3].GateState != "standby" {
		t.Fatalf("inactive P4 state=%s want standby", rep.Exits[3].GateState)
	}
}

// TestV057ThrottledHTTPRangeIntegration drives real HTTP Range downloads
// through two throttled SOCKS exits and verifies byte shares come from actual
// media transmission rather than manually seeded throughput numbers.
func TestV057ThrottledHTTPRangeIntegration(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.Mode = "smart"
		c.AllocationMode = "supplement"
		c.EntityValidation = "strict"
		c.SafetyFactor = 1.0
		c.ChunkSizeKB = 64
		c.WindowMB = 2
		c.ExitConcurrency = 1
		c.TargetMode = "custom"
		c.FallbackBitrateMbps = 12
		c.HedgeDelayMS = 0
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
		c.RecoveryObserveMS = 10000
		c.CooldownMS = 1000
		c.MaxTargetMbps = 0
	})
	// Use a longer stream than the default tiny fixture so the post-burst
	// steady quota phase is long enough to measure meaningful byte shares.
	larger := makeTestFile(12 * 1024 * 1024)
	env.data = larger
	env.stateA.mu.Lock()
	env.stateA.data = larger
	env.stateA.mu.Unlock()
	env.stateB.mu.Lock()
	env.stateB.data = larger
	env.stateB.mu.Unlock()
	// Per-exit network caps: P1 4Mbps (500kB/s), P2 20Mbps (2.5MB/s).
	env.socksA.throttleBPS.Store(500 * 1000)
	env.socksB.throttleBPS.Store(2500 * 1000)
	_, mediaPath := env.loginAndGetMapping(t, nil)
	id := mediaPath[len("/__embybond/media/"):]
	env.server.mapMu.Lock()
	m := env.server.mappings[id]
	env.server.mapMu.Unlock()
	if m == nil {
		t.Fatal("mapping missing")
	}
	m.hint.Profile = &MediaProfile{BitrateBps: 12_000_000}

	wantBytes := len(env.data)
	req, _ := http.NewRequest("GET", env.httpSrv.URL+mediaPath, nil)
	req.Header.Set("Range", "bytes=0-"+strconv.Itoa(wantBytes-1))
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("range GET: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range GET status=%d err=%v", resp.StatusCode, err)
	}
	if len(body) != wantBytes || string(body) != string(env.data) {
		t.Fatalf("media bytes mismatch: len=%d want=%d", len(body), wantBytes)
	}

	// Read the session summary from the server's recent session list.
	env.server.sessMu.Lock()
	var summary *SessionSummary
	if len(env.server.recent) > 0 {
		s := env.server.recent[len(env.server.recent)-1]
		summary = &s
	}
	env.server.sessMu.Unlock()
	if summary == nil {
		t.Fatal("no session summary recorded")
	}
	var aBytes, bBytes int64
	if ex := summary.Exits["A"]; ex != nil {
		aBytes = ex.UpstreamBytes
	}
	if ex := summary.Exits["B"]; ex != nil {
		bBytes = ex.UpstreamBytes
	}
	if aBytes <= 0 || bBytes <= 0 {
		t.Fatalf("both exits should contribute actual media bytes: A=%d B=%d", aBytes, bBytes)
	}
	total := aBytes + bBytes
	ratioA := float64(aBytes) / float64(total)
	if ratioA <= 0 || ratioA >= 1 {
		t.Fatalf("invalid actual byte share A=%.3f (A=%d B=%d)", ratioA, aBytes, bBytes)
	}

	// Startup P1-only traffic is expected to bias the lifetime share. Verify
	// the steady-state ordered share after P2 actually entered the aggregate.
	var firstBMS int64 = -1
	for _, rec := range summary.ChunkLog {
		if rec.Exit == "B" {
			firstBMS = rec.StartMS
			break
		}
	}
	if firstBMS < 0 {
		t.Fatal("chunk log has no P2 entry")
	}
	// Skip the 1.2s startup burst plus a short quota stabilization margin before
	// measuring the actual byte-share ratio.
	steadyFrom := firstBMS + 1600
	var steadyA, steadyB int64
	for _, rec := range summary.ChunkLog {
		if rec.StartMS < steadyFrom {
			continue
		}
		n := rec.End - rec.Start + 1
		switch rec.Exit {
		case "A":
			steadyA += n
		case "B":
			steadyB += n
		}
	}
	if steadyA <= 0 || steadyB <= 0 {
		t.Fatalf("steady overlap missing chunks: A=%d B=%d", steadyA, steadyB)
	}
	steadyRatio := float64(steadyA) / float64(steadyA+steadyB)
	// P1 and P2 are the permanent baseline pair and both run unlimited; with
	// network caps 4Mbps and 20Mbps the steady byte share should reflect their
	// natural 1:5 capacity ratio (~0.167 for P1), not an artificial P2 quota.
	if steadyRatio < 0.10 || steadyRatio > 0.23 {
		t.Fatalf("steady actual byte share A=%.3f (A=%d B=%d), want ~0.17 from P1 4Mbps / P2 20Mbps", steadyRatio, steadyA, steadyB)
	}
}

func TestV057AllExitsUnavailableEndsSafely(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.Mode = "smart"
		c.EntityValidation = "strict"
		c.ExitConcurrency = 1
	})
	_, mediaPath := env.loginAndGetMapping(t, nil)
	id := mediaPath[len("/__embybond/media/"):]
	env.server.mapMu.Lock()
	m := env.server.mappings[id]
	env.server.mapMu.Unlock()
	if m == nil {
		t.Fatal("mapping missing")
	}
	if _, _, err := env.server.probeMetadata(context.Background(), m, http.Header{"Range": {"bytes=0-0"}}); err != nil {
		t.Fatalf("base probe: %v", err)
	}
	// Put every exit into cooldown: no active line can remain usable and there
	// is no standby candidate to verify.
	for _, e := range env.server.exits {
		e.mu.Lock()
		e.cooldownUntil = time.Now().Add(time.Minute)
		e.mu.Unlock()
	}
	req, _ := http.NewRequest("GET", env.httpSrv.URL+mediaPath, nil)
	req.Header.Set("Range", "bytes=0-65535")
	client := &http.Client{Timeout: 5 * time.Second}
	done := make(chan error, 1)
	go func() {
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		done <- err
	}()
	select {
	case <-done:
		// Either an immediate HTTP error or a clean connection failure is fine;
		// the essential property is that the request cannot hang indefinitely.
	case <-time.After(4 * time.Second):
		t.Fatal("aggregate request hung with all exits unavailable")
	}
}

func TestV057VerifiedUpgradeCandidateActivatesWithoutSecondWait(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		name := "persistent shortage"
		if recovered {
			name = "demand already satisfied"
		}
		t.Run(name, func(t *testing.T) {
			sc, _, sess := newAdaptiveTestScheduler(t, 3, nil)
			setProfile(sc, &MediaProfile{BitrateBps: 80_000_000, MediaSourceID: "ms1", ItemID: "item1"})
			now := time.Now()
			sc.mu.Lock()
			sc.started = now.Add(-3 * time.Second)
			sc.m.lazyVerify = true
			sc.m.meta = &mediaMeta{total: 6 * 1024 * 1024, etag: "v1"}
			sc.m.verifiedExits = map[string]time.Time{"A": now, "C": now}
			a, b, c := sc.order[0], sc.order[1], sc.order[2]
			for _, se := range []*schedExit{a, c} {
				se.verified = true
				se.verifiedAt = now
				se.verifiedTotal = sc.m.meta.total
				se.verifiedETag = sc.m.meta.etag
			}
			a.enabledAt = sc.started
			a.inflight = sc.cfg.ExitConcurrency
			// v0.5.10 requires a continuous saturation observation window;
			// this test starts from an already-observed saturated P1.
			a.saturationSince = now.Add(-sc.saturationWindow())
			a.saturationEff = 10
			b.verifyState = "verifying"
			sc.shortageSince = now.Add(-2 * sc.cfg.UpgradeWait())
			sc.mu.Unlock()

			setEffective(sc, "A", 10, now)
			setOrdered(sess, 10, now)
			rep := sc.evaluate(now)
			if exitActive(rep, "B") {
				t.Fatalf("unverified B must not join before verification: %+v", rep.Exits)
			}
			// P1+P2 is the baseline, but while B is still verifying the next
			// usable verified line C takes the second core slot as a fallback.
			if !exitActive(rep, "A") || !exitActive(rep, "C") {
				t.Fatalf("fallback core P1+P3 should stay active while P2 verifies: %+v", rep.Exits)
			}

			if recovered {
				setEffective(sc, "A", 80, now)
				setOrdered(sess, 80, now)
			}
			sc.m.verifyMu.Lock()
			sc.m.verifiedExits["B"] = now
			sc.m.verifyMu.Unlock()
			sc.finishExitVerification(b.e, verifyOutcome{ok: true, at: now})
			sc.mu.Lock()
			active, validating, lower := b.active, sc.validation.active && sc.validation.candidate == b, c.active
			sc.mu.Unlock()
			if recovered {
				// New baseline policy: P2 joins the permanent core even when
				// P1 alone already covers demand; P3 is optional and can stay
				// until its controlled drain window, so don't require it gone
				// immediately here.
				if !active || validating {
					t.Fatalf("verified P2 must join the P1+P2 baseline after demand satisfied: active=%v validating=%v lower=%v", active, validating, lower)
				}
				if !active && !validating {
					t.Fatalf("verified P2 must join the P1+P2 baseline without another wait; active=%v validating=%v lower=%v", active, validating, lower)
				}
			}
		})
	}
}

func TestV059ForcedVerificationBypassesFreshCache(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.Mode = "smart"
		c.EntityValidation = "strict"
	})
	_, mediaPath := env.loginAndGetMapping(t, nil)
	id := mediaPath[len("/__embybond/media/"):]
	env.server.mapMu.Lock()
	m := env.server.mappings[id]
	env.server.mapMu.Unlock()
	if m == nil {
		t.Fatal("mapping not found")
	}
	ctx := context.Background()
	if _, _, err := env.server.probeMetadata(ctx, m, http.Header{"Range": {"bytes=0-0"}}); err != nil {
		t.Fatal(err)
	}
	b := env.server.exits[1]
	if out := env.server.verifyExitForMapping(ctx, m, b); !out.ok {
		t.Fatalf("initial verification: %+v", out)
	}
	before := len(env.stateB.snapshotRecords())
	if out := env.server.verifyExitForMapping(ctx, m, b); !out.ok {
		t.Fatalf("cached verification: %+v", out)
	}
	if len(env.stateB.snapshotRecords()) != before {
		t.Fatal("ordinary verification should reuse the fresh cache")
	}
	if out := env.server.verifyExitForMappingRefresh(ctx, m, b, true); !out.ok {
		t.Fatalf("forced refresh: %+v", out)
	}
	if len(env.stateB.snapshotRecords()) <= before {
		t.Fatal("periodic refresh must perform real upstream checks")
	}
	env.stateB.setMode("etag-v2")
	if out := env.server.verifyExitForMappingRefresh(ctx, m, b, true); !out.mismatch {
		t.Fatalf("changed entity must fail refresh: %+v", out)
	}
	m.verifyMu.Lock()
	_, stillVerified := m.verifiedExits[b.Name]
	m.verifyMu.Unlock()
	if stillVerified {
		t.Fatal("entity mismatch must revoke cached approval")
	}
	if out := env.server.verifyExitForMapping(ctx, m, b); !out.mismatch {
		t.Fatalf("subsequent verification must not reuse old approval: %+v", out)
	}
}

// A canceled verification probe says nothing about entity consistency and
// must never be cached as the answer for a later attempt. Otherwise a healthy
// higher-priority line can stay on standby while lower-priority lines serve.
func TestCanceledVerificationCacheDoesNotBlockRetry(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.Mode = "smart"
		c.EntityValidation = "strict"
	})
	_, mediaPath := env.loginAndGetMapping(t, nil)
	id := mediaPath[len("/__embybond/media/"):]
	env.server.mapMu.Lock()
	m := env.server.mappings[id]
	env.server.mapMu.Unlock()
	if m == nil {
		t.Fatal("mapping not found")
	}
	ctx := context.Background()
	if _, _, err := env.server.probeMetadata(ctx, m, http.Header{"Range": {"bytes=0-0"}}); err != nil {
		t.Fatal(err)
	}
	b := env.server.exits[1]
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if out := env.server.verifyExitForMapping(canceledCtx, m, b); !out.canceled {
		t.Fatalf("first verification should be canceled, got %+v", out)
	}
	if out := env.server.verifyExitForMapping(ctx, m, b); !out.ok {
		t.Fatalf("canceled result blocked retry: %+v", out)
	}
}
