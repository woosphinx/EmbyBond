package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"embybond/internal/config"
)

func TestV052UnknownStartupNoProgressControlledUpgrade(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.StartWindowMS = 10000 // keep state in startup buffer longer than UpgradeWait
		c.UpgradeWaitMS = 1000
		c.FallbackBitrateMbps = 60
	})
	base := sc.started
	// No learned/known bitrate; no progress reports at all.
	setEffective(sc, "A", 10, base.Add(100*time.Millisecond))
	setOrdered(sess, 10, base.Add(100*time.Millisecond))
	sc.evaluate(base.Add(100 * time.Millisecond))
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	setSchedInflight(sc, "B", sc.cfg.ExitConcurrency)
	setEffective(sc, "A", 10, base.Add(1200*time.Millisecond))
	setEffective(sc, "B", 10, base.Add(1200*time.Millisecond))
	setOrdered(sess, 20, base.Add(1200*time.Millisecond))
	advanceHeadWait(sess, sc, base.Add(1200*time.Millisecond), 900*time.Millisecond, 1500*time.Millisecond)
	setEffective(sc, "A", 10, base.Add(2700*time.Millisecond))
	setEffective(sc, "B", 10, base.Add(2700*time.Millisecond))
	setOrdered(sess, 20, base.Add(2700*time.Millisecond))
	rep := advanceHeadWait(sess, sc, base.Add(2700*time.Millisecond), 900*time.Millisecond, 1500*time.Millisecond)
	if !exitActive(rep, "B") {
		t.Fatalf("P1+P2 baseline should be active from the start: %+v", rep.Exits)
	}
	if !exitActive(rep, "C") {
		t.Fatalf("startup with sustained HOL wait and real delivery should allow controlled upgrade above P1+P2: %+v detail=%s demand=%s progress=%s adv=%v wait=%.2f reason=%s", rep.Exits, rep.DemandDetail, rep.DemandState, rep.ProgressState, rep.ProgressAdvancing, rep.HeadWaitRatio, rep.Reason)
	}
	if rep.DemandDetail != "startup_buffer" && rep.DemandDetail != "no_progress" {
		t.Fatalf("demand detail = %q", rep.DemandDetail)
	}
	if exitActive(rep, "D") {
		t.Fatalf("only one controlled optional validation line should be added above P1+P2: %+v", rep.Exits)
	}
}

func TestV052UnknownNoProgressWithoutSupplyGapDoesNotUpgrade(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
		c.FallbackBitrateMbps = 60
	})
	base := sc.started
	for i := 1; i <= 5; i++ {
		tt := base.Add(time.Duration(i) * 1200 * time.Millisecond)
		setEffective(sc, "A", 20, tt)
		setOrdered(sess, 20, tt)
		rep := advanceHeadWait(sess, sc, tt, 400*time.Millisecond, 1200*time.Millisecond)
		if exitActive(rep, "C") {
			t.Fatalf("no progress and no upstream supply gap must not add an optional tier (step %d): %+v", i, rep.Exits)
		}
		if !exitActive(rep, "A") || !exitActive(rep, "B") {
			t.Fatalf("P1+P2 baseline must remain active (step %d): %+v", i, rep.Exits)
		}
	}
}

func TestV052PerExitNoBenefitCooldownThenP3TakesOver(t *testing.T) {
	sc, srv, sess := newAdaptiveTestScheduler(t, 4, func(c *config.Config) {
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
		c.CooldownMS = 5000
	})
	base := sc.started
	setProfile(sc, &MediaProfile{BitrateBps: 70_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	tt := base.Add(1100 * time.Millisecond)
	setEffective(sc, "A", 15, tt)
	setEffective(sc, "B", 5, tt)
	setOrdered(sess, 20, tt)
	advanceProgress(sc, srv, 1)
	rep := advanceHeadWait(sess, sc, tt, 400*time.Millisecond, 1000*time.Millisecond)
	// P1+P2 are the baseline pair; allow the first upgrade window to open P3
	// validation as the first optional tier.
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	setSchedInflight(sc, "B", sc.cfg.ExitConcurrency)
	for i := 0; i < 10 && !exitActive(rep, "C"); i++ {
		tt = tt.Add(350 * time.Millisecond)
		setEffective(sc, "A", 15, tt)
		setEffective(sc, "B", 5, tt)
		setOrdered(sess, 20, tt)
		rep = advanceHeadWait(sess, sc, tt, 400*time.Millisecond, 350*time.Millisecond)
	}
	if !exitActive(rep, "C") {
		t.Fatalf("P3 should enter validation above P1+P2: %+v", rep.Exits)
	}
	p3 := schedExitByName(sc, "C")
	p3.e.markCooldown(0)
	// P3 is healthy but adds only 1 Mbps: ordered delivery does not improve.
	for i := 0; i < 8 && exitState(rep, "C") == "working"; i++ {
		tt = tt.Add(400 * time.Millisecond)
		setEffective(sc, "A", 15, tt)
		setEffective(sc, "B", 5, tt)
		setEffective(sc, "C", 1, tt)
		setOrdered(sess, 21, tt)
		rep = advanceHeadWait(sess, sc, tt, 400*time.Millisecond, 400*time.Millisecond)
	}
	if exitActive(rep, "C") {
		t.Fatalf("P3 should be rolled back after no-benefit validation: %+v", rep.Exits)
	}
	if p3.validationResult != "no_benefit" || p3.noBenefitCount < 1 || p3.noBenefitUntil.IsZero() {
		t.Fatalf("P3 per-exit state = %+v", p3)
	}
	// P4 has real capacity: next healthy optional tier should be validated and
	// take over while P3 remains in its own no-benefit cooldown.
	p4 := schedExitByName(sc, "D")
	p4.e.markCooldown(0)
	for i := 0; i < 10 && !exitActive(rep, "D"); i++ {
		tt = tt.Add(400 * time.Millisecond)
		setEffective(sc, "A", 15, tt)
		setEffective(sc, "B", 5, tt)
		setEffective(sc, "C", 0, tt)
		setOrdered(sess, 30, tt)
		rep = advanceHeadWait(sess, sc, tt, 400*time.Millisecond, 400*time.Millisecond)
	}
	if !exitActive(rep, "D") || exitActive(rep, "C") {
		t.Fatalf("P4 should take over while P3 is skipped in cooldown: %+v", rep.Exits)
	}
	if !exitActive(rep, "A") || !exitActive(rep, "B") {
		t.Fatalf("P1+P2 baseline must remain active: %+v", rep.Exits)
	}
	if exitState(rep, "C") != "cooldown" {
		t.Fatalf("P3 state = %q want cooldown: %+v", exitState(rep, "C"), rep.Exits)
	}
	if p3.e.Priority != 3 || p4.e.Priority != 4 {
		t.Fatalf("priority altered: P3=%d P4=%d", p3.e.Priority, p4.e.Priority)
	}
}

func TestV052AuthIsolationSameIPMultipleAccounts(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Mode = "smart" })
	now := time.Now()
	env.server.authMu.Lock()
	if env.server.authCache == nil {
		env.server.authCache = map[string]embyClientAuth{}
	}
	env.server.authMu.Unlock()
	a := reqInfo{clientIP: "10.0.0.9", origin: "http://tv.local", deviceID: "dev-1", userID: "u1", authToken: "tok-user1"}
	b := reqInfo{clientIP: "10.0.0.9", origin: "http://tv.local", deviceID: "dev-2", userID: "u2", authToken: "tok-user2"}
	env.server.rememberEmbyAuth(a)
	env.server.rememberEmbyAuth(b)
	keyA := embyAuthKey(a.clientIP, a.origin, a.deviceID, a.authToken, "")
	keyB := embyAuthKey(b.clientIP, b.origin, b.deviceID, b.authToken, "")
	gotA, okA := env.server.getEmbyAuth(a.clientIP, keyA, "")
	gotB, okB := env.server.getEmbyAuth(b.clientIP, keyB, "")
	if !okA || !okB || gotA.UserID != "u1" || gotA.Token != "tok-user1" || gotB.UserID != "u2" || gotB.Token != "tok-user2" {
		t.Fatalf("bound auth lookup mixed accounts: A=%+v/%v B=%+v/%v", gotA, okA, gotB, okB)
	}
	if _, ok := env.server.getEmbyAuth(a.clientIP, keyA, "u2"); ok {
		t.Fatal("user mismatch must reject credential binding")
	}
	if _, ok := env.server.getEmbyAuth(a.clientIP, "", ""); ok {
		t.Fatal("ambiguous same-IP auth must not fall back to another account")
	}
	env.server.authMu.Lock()
	env.server.authCache[keyA] = embyClientAuth{Key: keyA, ClientIP: a.clientIP, UserID: "u1", Token: "tok-user1", UpdatedAt: now.Add(-embyAuthTTL - time.Minute)}
	env.server.authMu.Unlock()
	if _, ok := env.server.getEmbyAuth(a.clientIP, keyA, ""); ok {
		t.Fatal("expired credential must be rejected")
	}
	raw, _ := json.Marshal(env.server.mediaDiagnostics())
	for _, secret := range []string{"tok-user1", "tok-user2"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("diagnostics leaked raw token: %s", raw)
		}
	}
}

func TestV052AmbiguousAuthSkipsAPIAndKeepsContainerPath(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Mode = "smart" })
	env.server.rememberEmbyAuth(reqInfo{clientIP: "127.0.0.1", origin: "http://a", deviceID: "d1", userID: "u1", authToken: "tok-a"})
	env.server.rememberEmbyAuth(reqInfo{clientIP: "127.0.0.1", origin: "http://a", deviceID: "d2", userID: "u2", authToken: "tok-b"})
	hint := MediaHint{ItemID: "item1", MediaSourceID: "ms1"}
	env.server.maybeLookupDuration(nil, hint, "127.0.0.1", 1000) // below container probe threshold
	waitForCondition(t, 2*time.Second, func() bool {
		return env.server.mediaDiagnostics().DurationLookupSeen == 1
	})
	env.originSt.mu.Lock()
	reqs := env.originSt.durationLookupReqs
	env.originSt.mu.Unlock()
	if reqs != 0 {
		t.Fatalf("ambiguous same-IP auth must not issue authenticated API lookup, got %d requests", reqs)
	}
}

func TestV052STRMRealResourceLengthRules(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.Mode = "smart"
		c.TargetMode = "balanced"
		c.SafetyFactor = 1.5
		c.MaxTargetMbps = 80
		c.FallbackBitrateMbps = 60
	})
	s := env.server
	ticks := int64(8057 * 10_000_000)
	// .strm pointer size + duration, no real length -> must stay unknown.
	p := &MediaProfile{MediaSourceID: "ms1", ItemID: "item1", IsStrm: true, SizeBytes: 1234, RunTimeTicks: ticks}
	tg := s.resolveTargetWithTotal("127.0.0.1", MediaHint{ItemID: "item1", MediaSourceID: "ms1", Profile: p}, 0, 1)
	if tg.Mandatory || tg.BitrateMbps != 0 {
		t.Fatalf("STRM pointer size must not yield bitrate: %+v", tg)
	}
	// Real Content-Range total + API duration for STRM is usable.
	const realTotal = int64(10878000000)
	tg = s.resolveTargetWithTotal("127.0.0.1", MediaHint{ItemID: "item1", MediaSourceID: "ms1", Profile: p}, realTotal, 1)
	if !tg.Mandatory || tg.BitrateSource != BitrateSourceHTTPRange || tg.ResourceLengthSource != "http-content-range" {
		t.Fatalf("STRM with real range total should resolve: %+v", tg)
	}
	if tg.BitrateMbps < 10.79 || tg.BitrateMbps > 10.81 {
		t.Fatalf("STRM range bitrate = %.3f", tg.BitrateMbps)
	}
	// API size alone cannot be used for STRM; if it exactly equals real
	// Content-Range it is independently confirmed and file-size formula applies.
	p.SizeBytes = realTotal
	tg = s.resolveTargetWithTotal("127.0.0.1", MediaHint{ItemID: "item1", MediaSourceID: "ms1", Profile: p}, realTotal, 1)
	if tg.BitrateSource != BitrateSourceFileSize || tg.ResourceLengthSource != "http-content-range" {
		t.Fatalf("verified STRM API size should match real range: %+v", tg)
	}
}

func TestV052DynamicHeadroomBoundedAndDecays(t *testing.T) {
	sc, srv, sess := newAdaptiveTestScheduler(t, 1, func(c *config.Config) {
		c.TargetMode = "custom"
		c.SafetyFactor = 1.0
		c.FallbackBitrateMbps = 60
		c.MaxTargetMbps = 80
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
	})
	setProfile(sc, &MediaProfile{BitrateBps: 60_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	base := sc.started
	var rep AdaptiveReport
	tt := base
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	for i := 0; i < 16; i++ {
		tt = tt.Add(1000 * time.Millisecond)
		setEffective(sc, "A", 40, tt)
		setOrdered(sess, 40, tt)
		advanceProgress(sc, srv, float64(i))
		rep = sc.evaluate(tt)
		if sc.dynamicHeadroomMbps > 60*0.5+0.01 {
			t.Fatalf("headroom exceeded 50%% cap: %.2f", sc.dynamicHeadroomMbps)
		}
		if sc.gateTargetMbps > 80.01 {
			t.Fatalf("gate target exceeded MaxTargetMbps: %.2f", sc.gateTargetMbps)
		}
	}
	if rep.DynamicHeadroomMbps <= 0 {
		t.Fatalf("sustained credible pressure should grow bounded headroom: %+v", rep)
	}
	// Stable playback with target met decays back to base and never oscillates up.
	startHead := sc.dynamicHeadroomMbps
	for i := 0; i < 20; i++ {
		tt = tt.Add(5 * time.Second)
		setEffective(sc, "A", 70, tt)
		setOrdered(sess, 70, tt)
		advanceProgress(sc, srv, float64(20+i))
		rep = sc.evaluate(tt)
	}
	if sc.dynamicHeadroomMbps >= startHead || rep.DynamicHeadroomMbps != 0 {
		t.Fatalf("headroom should decay to zero when stable: start=%.2f now=%.2f rep=%.2f", startHead, sc.dynamicHeadroomMbps, rep.DynamicHeadroomMbps)
	}
}

func TestV052TrafficCategoriesSeparated(t *testing.T) {
	tr := newTrafficStore("")
	tr.add("e1", 1000)
	tr.addCategory("e1", "probe", 1, 0)
	tr.addCategory("e1", "validation", 131072, 0)
	tr.addCategory("e1", "container_probe", 65536, 0)
	tr.addCategory("e1", "failed", 500, 1)
	tr.addCategory("e1", "failed_retry", 0, 1)
	tr.addCategory("e1", "hedge", 400, 0)
	snap := tr.snapshot()
	if len(snap.Exits) != 1 {
		t.Fatalf("snap=%+v", snap)
	}
	e := snap.Exits[0]
	if e.EffectiveDeliveredBytes != 1000 || e.ProbeBytes != 1 || e.ValidationBytes != 131072 ||
		e.ContainerProbeBytes != 65536 || e.FailedRetryBytes != 500 || e.FailedAttempts != 1 ||
		e.FailedRetries != 1 || e.HedgeUnusedBytes != 400 {
		t.Fatalf("categories wrong: %+v", e)
	}
	wantUp := int64(1000 + 1 + 131072 + 65536 + 500 + 400)
	if e.UpstreamReadBytes != wantUp {
		t.Fatalf("upstream read = %d want %d", e.UpstreamReadBytes, wantUp)
	}
}

func TestV052LookupUsesSessionContextAndCancels(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Mode = "smart" })
	hint := MediaHint{ItemID: "item1", MediaSourceID: "ms1", AuthKey: "hash-bound"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sc := &adaptiveScheduler{ctx: ctx, s: env.server}
	env.server.maybeLookupDurationWithMedia(sc, hint, "127.0.0.1", 1000, nil, nil, nil)
	waitForCondition(t, 2*time.Second, func() bool {
		return env.server.mediaDiagnostics().DurationLookupSeen == 1
	})
	env.originSt.mu.Lock()
	reqs := env.originSt.durationLookupReqs
	env.originSt.mu.Unlock()
	if reqs != 0 {
		t.Fatalf("canceled session context should skip upstream lookup, got %d requests", reqs)
	}
}

func TestV052SmartLazyOnlyBaseProbedWhenEnough(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.Mode = "smart"
		c.TargetMode = "balanced"
		c.StartWindowMS = 1000
		c.ChunkSizeKB = 64
		c.WindowMB = 1
	})
	client := &http.Client{Timeout: 5 * time.Second}
	_, mediaPath := env.loginAndGetMapping(t, client)
	req, _ := http.NewRequest("GET", env.httpSrv.URL+mediaPath, nil)
	req.Header.Set("Range", "bytes=0-65535")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("media: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		for _, s := range env.server.Status().RecentSessions {
			if s.DeliveredBytes >= 65536 {
				return true
			}
		}
		return false
	})
	time.Sleep(150 * time.Millisecond)
	probeB := 0
	for _, ev := range env.server.events.recent() {
		if ev.Kind == "probe" && (ev.Exit == "B" || ev.Exit == "C" || ev.Exit == "D") {
			probeB++
		}
	}
	if probeB != 0 {
		t.Fatalf("standby exits must not be probed when P1 alone is enough; probe events=%d", probeB)
	}
	traf := env.server.traffic.snapshot()
	for _, e := range traf.Exits {
		if e.ID != "A" && (e.ProbeBytes > 0 || e.ValidationBytes > 0) {
			t.Fatalf("standby %s saw probe traffic: %+v", e.ID, e)
		}
	}
}

func TestV052ChooseExitStrictPriorityAndGapFilling(t *testing.T) {
	sc, _, _ := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.ExitConcurrency = 2
	})
	sc.mu.Lock()
	p1 := sc.order[0]
	p2 := sc.order[1]
	p1.active = true
	p1.limited = false
	p1.inflight = 0
	p1.reason = "initial highest-priority exit"
	p2.active = true
	p2.limited = true
	p2.inflight = 0
	if p2.gate == nil {
		p2.gate = &rateGate{}
	}
	sc.mu.Unlock()
	// Give P2 plenty of gap tokens: it must still not steal workers while P1
	// has a free concurrency slot.
	p2.gate.mu.Lock()
	p2.gate.unlimited = false
	p2.gate.burst = 1 << 30
	p2.gate.tokens = 1 << 30
	p2.gate.rate = 1 << 30
	p2.gate.last = time.Now()
	p2.gate.mu.Unlock()

	taken := make([]*Exit, 0, 3)
	for i := 0; i < 2; i++ {
		got, err := sc.chooseExit(context.Background(), 1024)
		if err != nil || got == nil {
			t.Fatalf("chooseExit #%d: exit=%v err=%v", i+1, got, err)
		}
		if got.Name != "A" {
			t.Fatalf("chooseExit #%d picked %s, want highest-priority A", i+1, got.Name)
		}
		taken = append(taken, got)
	}
	got, err := sc.chooseExit(context.Background(), 1024)
	if err != nil || got == nil {
		t.Fatalf("chooseExit gap fill: exit=%v err=%v", got, err)
	}
	if got.Name != "B" {
		t.Fatalf("after P1 reached concurrency cap, chooseExit picked %s, want gap-filling B", got.Name)
	}
	taken = append(taken, got)
	for _, e := range taken {
		sc.doneExit(e)
	}
}

func TestV052AggregateWorkerCountCoversLazyPool(t *testing.T) {
	cases := []struct {
		pool, conc, slots, want int
	}{
		{4, 4, 16, 16}, // lazy-verify 4-exit pool must be able to run P1 + lower lines
		{1, 4, 16, 4},
		{4, 4, 8, 8},
		{2, 4, 16, 8},
		{0, 4, 16, 1},
	}
	for _, tc := range cases {
		if got := aggregateWorkerCount(tc.pool, tc.conc, tc.slots); got != tc.want {
			t.Fatalf("aggregateWorkerCount(%d,%d,%d)=%d want %d", tc.pool, tc.conc, tc.slots, got, tc.want)
		}
	}
}

func TestV052ResumeDemandClearsKeptReason(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 2, nil)
	base := sc.started
	sc.mu.Lock()
	sc.order[0].reason = "kept during paused"
	sc.lastPaused = false
	sc.mu.Unlock()
	setOrdered(sess, 10, base.Add(2*time.Second))
	rep := sc.evaluate(base.Add(2 * time.Second))
	if rep.DemandState != "demand" {
		t.Fatalf("demand state=%q want demand", rep.DemandState)
	}
	for _, e := range rep.Exits {
		if e.Name == "A" && strings.HasPrefix(e.Reason, "kept during ") {
			t.Fatalf("stale non-demand reason not cleared after demand resumed: %q", e.Reason)
		}
	}
}
