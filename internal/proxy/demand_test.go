package proxy

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"embybond/internal/config"
)

func gzipJSON(t *testing.T, s string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDecodeJSONBodyGzipAndLimits(t *testing.T) {
	plain := `{"MediaSources":[{"Id":"ms1","Bitrate":12000000}]}`
	gz := gzipJSON(t, plain)
	out, err := decodeJSONBody(gz, "gzip")
	if err != nil || string(out) != plain {
		t.Fatalf("gzip decode = %q, %v", out, err)
	}
	// Gzip magic without a Content-Encoding header is still recognized.
	out, err = decodeJSONBody(gz, "")
	if err != nil || string(out) != plain {
		t.Fatalf("sniffed gzip decode = %q, %v", out, err)
	}
	out, err = decodeJSONBody([]byte("  "+plain+" \n"), "identity")
	if err != nil || string(out) != plain {
		t.Fatalf("identity decode = %q, %v", out, err)
	}
	if _, err := decodeJSONBody(gz[:len(gz)/2], "gzip"); err == nil {
		t.Fatal("truncated gzip must fail safely")
	}
	if _, err := decodeJSONBody([]byte("abc"), "br"); err == nil {
		t.Fatal("unsupported encoding must fail safely")
	}
}

func TestItemDetailIDPreservesCaseAndExcludesCollections(t *testing.T) {
	cases := map[string]string{
		"/Users/U1/Items/AbC123":           "AbC123",
		"/Items/MixedCaseId/":              "MixedCaseId",
		"/emby/Users/u1/Items/214962":      "214962",
		"/Users/u1/Items":                  "",
		"/Users/u1/Items/AbC/PlaybackInfo": "",
		"/Videos/AbC/stream":               "",
		"/Users/u1/Items/AbC/Similar":      "",
		"/Items/AbC/Images/Primary":        "",
	}
	for in, want := range cases {
		if got := itemDetailID(in); got != want {
			t.Errorf("itemDetailID(%q) = %q want %q", in, got, want)
		}
	}
}

func TestConsumptionEstimatorRateSeekPauseAndBufferGuard(t *testing.T) {
	sess := newSessionRun("learn", "aggregate", "bytes=0-", time.Now().Add(-20*time.Second), []string{"A"}, 1<<20, false)
	est := newConsumptionEstimator(sess, sess.startTime())
	now := time.Now()
	posSec := 100.0
	rate2 := 2.0
	const sourceMbps = 20.0
	progress := playbackState{PlaySessionID: "ps1", MediaSourceID: "ms1", PlaybackRate: rate2, HasPosition: true, PositionTicks: int64(posSec * 1e7), UpdatedAt: now}
	// Establish baseline.
	est.observe(now, progress, true, false)
	// Five 10s-wall intervals at 2x playback: position advances 20s per interval,
	// delivered bytes equal a 20 Mbps source consumed at 2x.
	for i := 1; i <= 5; i++ {
		now = now.Add(10 * time.Second)
		posSec += 20
		bytesThisInterval := int64(sourceMbps*1e6/8*20) + 10_000 // +10KB cache drift
		sess.recordDeliveredChunk("A", bytesThisInterval, ChunkRecord{})
		sess.addBuffered(10_000)
		progress.UpdatedAt = now
		progress.PositionTicks = int64(posSec * 1e7)
		got := est.observe(now, progress, true, false)
		if i == 5 {
			if got.Mbps < 19.5 || got.Mbps > 20.5 {
				t.Logf("last progress=%+v baseline=%+v delivered=%d buffered=%d samples=%+v", progress, est.baselinePosSec, sess.deliveredTotal(), sess.bufferedBytes(), est.samples)
				t.Fatalf("2x learned bitrate = %.2f Mbps want ~20 (got %+v)", got.Mbps, got)
			}
			if got.Level != "medium" || got.Confidence < 0.6 || got.Samples != 5 {
				t.Fatalf("learning confidence after 100 media sec = %+v", got)
			}
		}
	}
	// Backward seek resets the learning window.
	now = now.Add(10 * time.Second)
	posSec -= 30
	progress.UpdatedAt = now
	progress.PositionTicks = int64(posSec * 1e7)
	got := est.observe(now, progress, true, false)
	if got.Samples != 0 || got.Mbps != 0 {
		t.Fatalf("seek should reset learning: %+v", got)
	}
	// Rebuild one sample, then pause clears it.
	now = now.Add(10 * time.Second)
	posSec += 20
	sess.recordDeliveredChunk("A", int64(sourceMbps*1e6/8*20), ChunkRecord{})
	progress.UpdatedAt = now
	progress.PositionTicks = int64(posSec * 1e7)
	if got = est.observe(now, progress, true, false); got.Samples != 1 {
		t.Fatalf("expected one post-seek sample: %+v", got)
	}
	got = est.observe(now.Add(time.Second), progress, true, true)
	if got.Samples != 0 || got.Mbps != 0 {
		t.Fatalf("pause should reset learning: %+v", got)
	}
	// Missing/stale progress keeps bitrate unknown.
	got = est.observe(now.Add(2*time.Second), playbackState{}, false, false)
	if got.Mbps != 0 {
		t.Fatalf("missing progress must yield unknown: %+v", got)
	}
}

func advanceHeadWait(sess *sessionRun, sc *adaptiveScheduler, at time.Time, wait, wall time.Duration) AdaptiveReport {
	sess.addHeadWait(wait)
	return sc.evaluate(at)
}

// advanceProgress simulates a real client reporting a forward-moving playback
// position. Unknown-bitrate upgrades require this evidence plus delivery/HOL.
func advanceProgress(sc *adaptiveScheduler, srv *Server, posSec float64) {
	// Ensure the test's real-time progress timestamp advances even on Windows
	// where time.Now has sub-millisecond resolution.
	time.Sleep(2 * time.Millisecond)
	srv.profiles.updateProgress(sc.clientIP, ProgressUpdate{
		ItemID: "item1", MediaSourceID: "ms1", PlaySessionID: "ps1",
		PositionTicks: int64(posSec * 1e7), HasPosition: true,
		PlaybackRate: 1, HasPlaybackRate: true,
	})
}

func TestAdaptiveUnknownBitrateValidationNoBenefitBacksOff(t *testing.T) {
	sc, srv, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
		c.CooldownMS = 8000
	})
	// No MediaProfile: unknown bitrate, fallback reference only.
	base := sc.started
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	advanceProgress(sc, srv, 10)
	sc.evaluate(base)
	t1 := base.Add(1200 * time.Millisecond)
	advanceProgress(sc, srv, 11)
	setEffective(sc, "A", 10, t1)
	setOrdered(sess, 10, t1)
	rep := advanceHeadWait(sess, sc, t1, 600*time.Millisecond, 1200*time.Millisecond)
	if rep.TargetMandatory || rep.TargetSource != "adaptive-reference" {
		t.Fatalf("unknown bitrate should be non-mandatory reference: %+v", rep)
	}
	if exitActive(rep, "B") {
		t.Fatalf("P2 joined before UpgradeWait: %+v", rep.Exits)
	}
	t2 := t1.Add(sc.observationWindowFor(sc.order[0], 10) + adaptiveEvalInterval)
	advanceProgress(sc, srv, 12)
	setEffective(sc, "A", 10, t2)
	setOrdered(sess, 10, t2)
	rep = advanceHeadWait(sess, sc, t2, 750*time.Millisecond, 1500*time.Millisecond)
	if !exitActive(rep, "B") || rep.UpgradeState != "validating" {
		t.Fatalf("P2 should enter validation after sustained HOL wait: %+v", rep)
	}
	// Validation ends after 2s with zero improvement: P2 is rolled back.
	t3 := t2.Add(2200 * time.Millisecond)
	advanceProgress(sc, srv, 13)
	setEffective(sc, "A", 10, t3)
	setEffective(sc, "B", 0.3, t3) // actual trial, no ordered-delivery benefit
	setOrdered(sess, 10, t3)
	rep = advanceHeadWait(sess, sc, t3, 700*time.Millisecond, 2200*time.Millisecond)
	if exitActive(rep, "B") {
		t.Fatalf("P2 must roll back when validation shows no benefit: %+v", rep.Exits)
	}
	// v0.5.2: only P2 is skipped in cooldown; the next healthy priority tier
	// (P3) is immediately selected for bounded validation instead of waiting out
	// a global scheduler cooldown.
	if !exitActive(rep, "C") {
		t.Fatalf("P3 should be tried after P2 showed no benefit: %+v", rep.Exits)
	}
	p2 := schedExitByName(sc, "B")
	if p2 == nil || p2.noBenefitCount != 1 || p2.validationResult != "no_benefit" || p2.noBenefitUntil.IsZero() {
		t.Fatalf("P2 per-exit validation state missing: %+v", p2)
	}
	if exitState(rep, "B") != "cooldown" {
		t.Fatalf("P2 state = %q want cooldown: %+v", exitState(rep, "B"), rep.Exits)
	}
	// Even if P3 also shows no benefit, the common-bottleneck cooldown keeps
	// the scheduler from repeatedly adding lines; P2/P3 stay out temporarily.
	t4 := t3.Add(2200 * time.Millisecond)
	advanceProgress(sc, srv, 14)
	setEffective(sc, "A", 10, t4)
	setEffective(sc, "C", 0.3, t4) // actual trial, no ordered-delivery benefit
	setOrdered(sess, 10, t4)
	rep = advanceHeadWait(sess, sc, t4, 500*time.Millisecond, 2200*time.Millisecond)
	if exitActive(rep, "B") || exitActive(rep, "C") {
		t.Fatalf("failed candidates must stay out during cooldown: %+v", rep.Exits)
	}
	kinds := map[string]int{}
	for _, ev := range sc.s.events.recent() {
		kinds[ev.Kind]++
	}
	if kinds["schedule-validate-fail"] < 1 || kinds["schedule-upgrade"] < 2 {
		t.Fatalf("events = %+v, want validation failure and at least two upgrades", kinds)
	}
}

// A candidate exit that takes a few chunks during a high-HOL-wait window is
// not beneficial when total throughput and ordered delivery regress. This is
// the real-device failure mode where P2 validation passed with a negative
// ordered-delivery gain and pulled unnecessary lower-priority traffic.
func TestAdaptiveValidationRejectsCandidateWhenDeliveryRegresses(t *testing.T) {
	sc, srv, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
		c.CooldownMS = 8000
		c.FallbackBitrateMbps = 20
	})
	base := sc.started
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	advanceProgress(sc, srv, 10)
	sc.evaluate(base)
	t1 := base.Add(1200 * time.Millisecond)
	advanceProgress(sc, srv, 11)
	setEffective(sc, "A", 5, t1)
	setOrdered(sess, 5, t1)
	rep := advanceHeadWait(sess, sc, t1, 900*time.Millisecond, 1200*time.Millisecond)
	if exitActive(rep, "B") {
		t.Fatalf("P2 joined before sustained shortage: %+v", rep.Exits)
	}
	t2 := t1.Add(sc.observationWindowFor(sc.order[0], 5) + adaptiveEvalInterval)
	advanceProgress(sc, srv, 12)
	setEffective(sc, "A", 5, t2)
	setOrdered(sess, 5, t2)
	rep = advanceHeadWait(sess, sc, t2, 750*time.Millisecond, 1500*time.Millisecond)
	if !exitActive(rep, "B") || rep.UpgradeState != "validating" {
		t.Fatalf("P2 should enter validation after sustained HOL wait: %+v", rep.Exits)
	}
	// Trial window: P1 drops to 2 Mbps, P2 delivers 3 Mbps, but ordered
	// delivery drops from 5 to 2 Mbps and HOL wait rises further. P2 took
	// real traffic yet made end-to-end delivery worse.
	t3 := t2.Add(2200 * time.Millisecond)
	advanceProgress(sc, srv, 13)
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	setSchedInflight(sc, "B", sc.cfg.ExitConcurrency)
	setEffective(sc, "A", 2, t3)
	setEffective(sc, "B", 3, t3)
	setOrdered(sess, 2, t3)
	rep = advanceHeadWait(sess, sc, t3, 2000*time.Millisecond, 2200*time.Millisecond)
	if exitActive(rep, "B") {
		t.Fatalf("P2 must roll back when ordered delivery regresses: %+v", rep.Exits)
	}
	p2 := schedExitByName(sc, "B")
	if p2 == nil || p2.validationResult != "no_benefit" || p2.noBenefitCount != 1 || p2.lastValidationGain >= 0 {
		t.Fatalf("P2 validation state = %+v, want no_benefit with negative gain", p2)
	}
}

func TestAdaptiveUnknownReferenceGrowsGateWhenStillShort(t *testing.T) {
	sc, srv, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.FallbackBitrateMbps = 60
		c.CooldownMS = 1000
	})
	setProfile(sc, &MediaProfile{}) // explicitly no bitrate/size/duration => adaptive-reference
	base := sc.started
	advanceProgress(sc, srv, 10)
	// Simulate P1+P2 active after validation, both at 30 Mbps, reaching the
	// 60 Mbps fallback, yet HOL waits continue: the next tier must receive a
	// non-zero allowance instead of being capped at zero.
	setEffective(sc, "A", 30, base.Add(2*time.Second))
	setOrdered(sess, 30, base.Add(2*time.Second))
	sc.evaluate(base.Add(2 * time.Second))
	// Manually activate P2/P3 through normal shortage path first.
	t0 := base.Add(3 * time.Second)
	advanceProgress(sc, srv, 11)
	setEffective(sc, "A", 30, t0)
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	setOrdered(sess, 30, t0)
	advanceHeadWait(sess, sc, t0, 600*time.Millisecond, time.Second)
	t1 := t0.Add(sc.observationWindowFor(sc.order[0], 30) + adaptiveEvalInterval)
	advanceProgress(sc, srv, 12)
	setEffective(sc, "A", 30, t1)
	setOrdered(sess, 30, t1)
	rep := advanceHeadWait(sess, sc, t1, 750*time.Millisecond, 1500*time.Millisecond)
	if !exitActive(rep, "B") {
		t.Fatalf("P2 should enter validation: %+v", rep.Exits)
	}
	// P2 delivers 30 Mbps and ordered rises to 60 (validation benefit), but
	// HOL wait continues; P3 must wait a fresh UpgradeWait after validation.
	t2 := t1.Add(2200 * time.Millisecond)
	advanceProgress(sc, srv, 13)
	setEffective(sc, "A", 30, t2)
	setEffective(sc, "B", 30, t2)
	setSchedInflight(sc, "B", sc.cfg.ExitConcurrency)
	setOrdered(sess, 60, t2)
	rep = advanceHeadWait(sess, sc, t2, 550*time.Millisecond, 2200*time.Millisecond)
	if exitActive(rep, "C") {
		t.Fatalf("C must wait a new shortage window after B validation: %+v", rep.Exits)
	}
	t3 := t2.Add(sc.observationWindowFor(sc.order[1], 30) + adaptiveEvalInterval)
	advanceProgress(sc, srv, 14)
	setEffective(sc, "A", 30, t3)
	setEffective(sc, "B", 30, t3)
	setOrdered(sess, 60, t3)
	rep = advanceHeadWait(sess, sc, t3, 750*time.Millisecond, 1500*time.Millisecond)
	if !exitActive(rep, "C") {
		t.Fatalf("P3 should be activated when P1+P2 stall beyond fallback reference: %+v", rep.Exits)
	}
	t4 := t3.Add(400 * time.Millisecond)
	setEffective(sc, "A", 30, t4)
	setEffective(sc, "B", 30, t4)
	setEffective(sc, "C", 0, t4)
	setOrdered(sess, 60, t4)
	rep = advanceHeadWait(sess, sc, t4, 200*time.Millisecond, 400*time.Millisecond)
	var c *AdaptiveExitReport
	for i := range rep.Exits {
		if rep.Exits[i].Name == "C" {
			c = &rep.Exits[i]
		}
	}
	if c == nil || c.GateMbps <= 0 {
		t.Fatalf("P3 gate must not be capped to zero while HOL wait continues: %+v exits=%+v", c, rep.Exits)
	}
}

func TestAdaptiveDrainProbeFailureRestoresLowPriority(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 2, func(c *config.Config) {
		c.CooldownMS = 5000
	})
	setProfile(sc, &MediaProfile{BitrateBps: 80_000_000})
	base := sc.started
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	// Bring up P2 as part of validation.
	setEffective(sc, "A", 40, base.Add(2000*time.Millisecond))
	setOrdered(sess, 40, base.Add(2000*time.Millisecond))
	rep := sc.evaluate(base.Add(2000 * time.Millisecond))
	if exitActive(rep, "B") {
		t.Fatal("P2 activated too early")
	}
	pt := base.Add(3200 * time.Millisecond)
	setEffective(sc, "A", 40, pt)
	setOrdered(sess, 40, pt)
	rep = sc.evaluate(pt)
	if !exitActive(rep, "B") {
		t.Fatalf("P2 should be active after shortage: %+v", rep.Exits)
	}
	// P1 recovers to 90 with P2 contributing; validation passes at +5.5s, then
	// drain probe can start once P2 is at least min(cooldown=5s, recovery=10s)
	// old, i.e. at +8.5s.
	pt = base.Add(5500 * time.Millisecond)
	setEffective(sc, "A", 90, pt)
	setEffective(sc, "B", 20, pt)
	setOrdered(sess, 80, pt)
	rep = sc.evaluate(pt)
	if rep.UpgradeState == "drain_probe" {
		t.Fatalf("drain probe started before minimum low-priority dwell")
	}
	pt = base.Add(8500 * time.Millisecond)
	setEffective(sc, "A", 90, pt)
	setEffective(sc, "B", 20, pt)
	setOrdered(sess, 80, pt)
	rep = sc.evaluate(pt)
	if rep.UpgradeState != "drain_probe" {
		t.Fatalf("expected drain probe after P1 recovery, got %q: %+v", rep.UpgradeState, rep)
	}
	// During drain P1 drops to 50 and target is no longer met: probe fails
	// after ~900ms and P2 is restored instead of being removed.
	pt = base.Add(9000 * time.Millisecond)
	setEffective(sc, "A", 50, pt)
	setEffective(sc, "B", 0, pt)
	setOrdered(sess, 50, pt)
	sc.evaluate(pt)
	pt = base.Add(10000 * time.Millisecond)
	setEffective(sc, "A", 50, pt)
	setEffective(sc, "B", 0, pt)
	setOrdered(sess, 50, pt)
	rep = sc.evaluate(pt)
	if !exitActive(rep, "B") {
		t.Fatalf("P2 must be restored after failed drain probe: %+v", rep.Exits)
	}
	if rep.UpgradeState == "drain_probe" {
		t.Fatalf("drain probe should have failed: %+v", rep)
	}
	kinds := map[string]int{}
	for _, ev := range sc.s.events.recent() {
		kinds[ev.Kind]++
	}
	if kinds["schedule-drain-fail"] != 1 || kinds["schedule-downgrade"] != 0 {
		t.Fatalf("events = %+v, want drain-fail and no downgrade", kinds)
	}
}

func TestAdaptiveNonDemandReleasesLowerPriorityAfterGrace(t *testing.T) {
	sc, srv, sess := newAdaptiveTestScheduler(t, 3, func(c *config.Config) {
		c.CooldownMS = 1000
	})
	setProfile(sc, &MediaProfile{BitrateBps: 80_000_000})
	base := sc.started
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	// P1 short -> P2 enters validation.
	tt := base.Add(2000 * time.Millisecond)
	setEffective(sc, "A", 40, tt)
	setOrdered(sess, 40, tt)
	sc.evaluate(tt)
	tt = base.Add(3200 * time.Millisecond)
	setEffective(sc, "A", 40, tt)
	setOrdered(sess, 40, tt)
	rep := sc.evaluate(tt)
	if !exitActive(rep, "B") {
		t.Fatalf("P2 should be active: %+v", rep.Exits)
	}
	// Pause: the lower-priority line must be released while P1 stays. Release
	// happens after a short grace or immediately on entering non-demand state.
	paused := true
	srv.profiles.updateProgress("192.0.2.10", ProgressUpdate{ItemID: "item1", MediaSourceID: "ms1", PlaySessionID: "ps1", Paused: &paused})
	tt = base.Add(3800 * time.Millisecond)
	setEffective(sc, "A", 40, tt)
	setEffective(sc, "B", 0, tt)
	setOrdered(sess, 0, tt)
	rep = sc.evaluate(tt)
	if exitActive(rep, "B") {
		// Evaluate once more after the 1.5s grace period.
		tt = base.Add(5600 * time.Millisecond)
		setEffective(sc, "A", 0, tt)
		setOrdered(sess, 0, tt)
		rep = sc.evaluate(tt)
	}
	if exitActive(rep, "B") {
		t.Fatalf("P2 should be released after pause grace: %+v", rep.Exits)
	}
	if !exitActive(rep, "A") {
		t.Fatalf("P1 must remain active: %+v", rep.Exits)
	}
	if rep.DemandState != "paused" {
		t.Fatalf("demand state = %q want paused", rep.DemandState)
	}
}

func TestGzipPlaybackInfoCaptureRangeTargetEndToEnd(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.Mode = "smart"
		c.TargetMode = "custom"
		c.SafetyFactor = 1.0
		c.FallbackBitrateMbps = 500
		c.StartWindowMS = 10000
		c.UpgradeWaitMS = 10000
		c.ChunkSizeKB = 256
		c.WindowMB = 4
		c.ExitConcurrency = 2
	})
	// API advertises no Bitrate and Size=0, only RunTimeTicks=300s; total length
	// comes from HTTP Content-Range (6 MiB) => ~0.168 Mbps source bitrate.
	piJSON := `{"PlaySessionId":"ps-live","MediaSources":[{"Id":"ms1","Path":"/media/movie.mp4","Bitrate":0,"Size":0,"RunTimeTicks":3000000000,"MediaStreams":[{"Type":"Video","BitRate":0}]}]}`
	itemJSON := `{"Id":"item1","MediaSources":[{"Id":"ms1","Path":"/media/movie.mp4","Bitrate":0,"Size":0,"RunTimeTicks":3000000000,"MediaStreams":[{"Type":"Video","BitRate":0}]}]}`
	env.originSt.mu.Lock()
	env.originSt.playbackInfoGzip = gzipJSON(t, piJSON)
	env.originSt.itemDetailGzip = gzipJSON(t, itemJSON)
	env.originSt.mu.Unlock()

	client := &http.Client{Timeout: 20 * time.Second}
	// 1) gzip PlaybackInfo must be parsed and handed to the client unchanged.
	req, _ := http.NewRequest("POST", env.httpSrv.URL+"/Items/item1/PlaybackInfo?MediaSourceId=ms1", strings.NewReader(`{"DeviceProfile":{}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("playbackinfo: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(body, env.originSt.playbackInfoGzip) {
		t.Fatalf("client must receive original gzip body unchanged: status=%d len=%d", resp.StatusCode, len(body))
	}
	diag := env.server.mediaDiagnostics()
	if diag.PlaybackInfoSeen != 1 || diag.PlaybackInfoOK != 1 || diag.PlaybackInfoGzip != 1 ||
		diag.PlaybackInfoParsed != 1 || diag.StoredProfiles != 1 {
		t.Fatalf("playbackinfo diagnostics = %+v", diag)
	}
	if p := env.server.profiles.lookup("127.0.0.1", "item1", "ms1", "ps-live"); p == nil || p.RunTimeTicks != 3000000000 {
		t.Fatalf("gzip profile not stored: %+v", p)
	}
	// 2) gzip item detail is captured too and merges without losing fields.
	req, _ = http.NewRequest("GET", env.httpSrv.URL+"/Users/u1/Items/item1", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("item detail: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(body, env.originSt.itemDetailGzip) {
		t.Fatalf("item detail gzip body not preserved: status=%d", resp.StatusCode)
	}
	diag = env.server.mediaDiagnostics()
	if diag.ItemInfoSeen != 1 || diag.ItemInfoGzip != 1 || diag.ItemInfoParsed != 1 {
		t.Fatalf("item diagnostics = %+v", diag)
	}
	// 3) Start real playback through the rewritten media URL. The scheduler
	// must resolve the HTTP-range total + Emby duration and stay on P1 only.
	_, mediaPath := env.loginAndGetMapping(t, client)
	req, _ = http.NewRequest("GET", env.httpSrv.URL+mediaPath, nil)
	req.Header.Set("Range", "bytes=0-1048575")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("media: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || len(body) != 1<<20 || !bytes.Equal(body, env.data[:1<<20]) {
		t.Fatalf("media response wrong: status=%d len=%d", resp.StatusCode, len(body))
	}
	var last SessionSummary
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := env.server.Status()
		if len(st.RecentSessions) > 0 {
			last = st.RecentSessions[len(st.RecentSessions)-1]
			if last.Mode == "aggregate" && last.Status == "ok" {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if last.Adaptive == nil {
		t.Fatal("adaptive report missing")
	}
	ad := last.Adaptive
	if ad.BitrateSource != BitrateSourceHTTPRange || !ad.TargetMandatory || ad.TargetSource != "bitrate-aware" {
		t.Fatalf("target resolution: bitrate_source=%s target_source=%s mandatory=%v bitrate=%.3f target=%.3f",
			ad.BitrateSource, ad.TargetSource, ad.TargetMandatory, ad.BitrateMbps, ad.TargetMbps)
	}
	if ad.BitrateMbps < 0.16 || ad.BitrateMbps > 0.175 {
		t.Fatalf("HTTP range bitrate = %.3f Mbps want ~0.168 (6MiB/300s); range_total=%d target=%.3f", ad.BitrateMbps, ad.RangeTotalBytes, ad.TargetMbps)
	}
	// v0.5.11 startup burst intentionally starts all healthy exits for the
	// first moments of a stream; after the burst only P1 may remain active.
	if len(ad.Exits) < 1 || !ad.Exits[0].Active {
		t.Fatalf("P1 must be active for low bitrate playback: %+v", ad.Exits)
	}
	if !ad.StartupBurst && len(ad.Exits) > 1 && ad.Exits[1].Active {
		t.Fatalf("low bitrate should keep only P1 active after startup burst: %+v", ad.Exits)
	}
}

func TestGzipPlaybackInfoGetCaptureAndProfileLifecycle(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Mode = "smart" })
	piJSON := `{"Id":"item1","PlaySessionId":"ps-get","MediaSources":[{"Id":"ms1","Path":"/media/movie.strm","Bitrate":12345000,"Size":0,"RunTimeTicks":3000000000}]}`
	env.originSt.mu.Lock()
	env.originSt.playbackInfoGzip = gzipJSON(t, piJSON)
	env.originSt.mu.Unlock()
	client := &http.Client{Timeout: 10 * time.Second}
	req, _ := http.NewRequest("GET", env.httpSrv.URL+"/Items/item1/PlaybackInfo?MediaSourceId=ms1&PlaySessionId=ps-get", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("get playbackinfo: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(body, env.originSt.playbackInfoGzip) {
		t.Fatalf("GET PlaybackInfo body must pass through unchanged: status=%d", resp.StatusCode)
	}
	diag := env.server.mediaDiagnostics()
	if diag.PlaybackInfoSeen != 1 || diag.PlaybackInfoGzip != 1 || diag.PlaybackInfoParsed != 1 || diag.StoredProfiles != 1 {
		t.Fatalf("GET playbackinfo diagnostics = %+v", diag)
	}
	p := env.server.profiles.lookup("127.0.0.1", "item1", "ms1", "ps-get")
	if p == nil || !p.IsStrm || p.BitrateBps != 12345000 || p.PlaySessionID != "ps-get" {
		t.Fatalf("GET playbackinfo profile = %+v", p)
	}

	// Lifecycle: expired profiles/playback state are pruned; store stays bounded.
	old := time.Now().Add(-2 * profileTTL)
	st := newMediaProfileStore()
	st.putProfile(&MediaProfile{ClientIP: "1.1.1.1", ItemID: "old", MediaSourceID: "oldms", UpdatedAt: old})
	var prof, play int
	prof, play = st.stats()
	if prof != 0 || play != 0 {
		t.Fatalf("expired profile must be pruned, got profiles=%d playback=%d", prof, play)
	}
	st.updateProgress("1.1.1.1", ProgressUpdate{PlaySessionID: "expired", Paused: boolPtr(true)})
	st.mu.Lock()
	for k, v := range st.playback {
		v.UpdatedAt = old
		st.playback[k] = v
	}
	st.mu.Unlock()
	prof, play = st.stats()
	if play != 0 {
		t.Fatalf("expired playback state must be pruned, got %d", play)
	}
	for i := 0; i < maxStoredProfiles+25; i++ {
		st.putProfile(&MediaProfile{ClientIP: "1.1.1.1", ItemID: "item-" + strconv.Itoa(i), MediaSourceID: "ms", UpdatedAt: time.Now().Add(time.Duration(i) * time.Millisecond)})
	}
	prof, _ = st.stats()
	if prof > maxStoredProfiles {
		t.Fatalf("profile store exceeded cap: %d > %d", prof, maxStoredProfiles)
	}
}

func boolPtr(v bool) *bool { return &v }
