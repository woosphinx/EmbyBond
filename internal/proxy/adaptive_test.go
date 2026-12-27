package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"embybond/internal/config"
)

func newAdaptiveTestScheduler(t *testing.T, n int, tweak func(*config.Config)) (*adaptiveScheduler, *Server, *sessionRun) {
	t.Helper()
	cfg := config.Default()
	cfg.Listen = "127.0.0.1:18098"
	cfg.Origin = "https://emby.example.com"
	cfg.MediaHosts = []string{"media.example.com"}
	cfg.Mode = "smart"
	cfg.TargetMode = "custom"
	cfg.SafetyFactor = 1.0
	cfg.FallbackBitrateMbps = 80
	cfg.MaxTargetMbps = 0
	cfg.ChunkSizeKB = 64
	cfg.WindowMB = 2
	cfg.GlobalBufferMB = 4
	cfg.ExitConcurrency = 2
	cfg.StartWindowMS = 1000
	cfg.UpgradeWaitMS = 1000
	cfg.RecoveryObserveMS = 10000
	cfg.CooldownMS = 5000
	cfg.ChunkTimeoutSec = 10
	cfg.ProbeTimeoutSec = 8
	cfg.StatsFile = ""
	names := []string{"A", "B", "C", "D"}
	cfg.Exits = nil
	for i := 0; i < n; i++ {
		cfg.Exits = append(cfg.Exits, config.ExitConfig{ID: "id-" + names[i], Name: names[i], Socks: "127.0.0.1:" + strconv.Itoa(10901+i)})
	}
	cfg.APIExit = cfg.Exits[0].Socks
	if tweak != nil {
		tweak(cfg)
	}
	if err := cfg.Finalize(); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	t.Cleanup(srv.Close)
	// Scheduler operates on the enabled exits in configured priority order.
	active := append([]*Exit(nil), srv.exits...)
	sess := newSessionRun("sched-test", "aggregate", "bytes=0-1048575", time.Now(), exitNames(active), cfg.ChunkSize(), true)
	m := &mapping{id: "map-test", hint: MediaHint{ItemID: "item1", MediaSourceID: "ms1", PlaySessionID: "ps1"}}
	hint := MediaHint{ItemID: "item1", MediaSourceID: "ms1", PlaySessionID: "ps1"}
	sc := newScheduler(srv, sess, m, active, hint, "192.0.2.10")
	t.Cleanup(sc.stop)
	return sc, srv, sess
}

// setOrdered injects an ordered-delivery rate for the synthetic evaluation
// clock. recentDeliveredMbps uses a 3s window, so N bytes at the sample time
// represent N/3 bytes per second.
func setOrdered(sess *sessionRun, mbps float64, now time.Time) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	bytes := int64(mbps * 1e6 / 8 * 3)
	sess.firstByteAt = now.Add(-3 * time.Second)
	sess.deliveredSamples = []deliveredSample{{at: now, bytes: bytes}}
}

func setProfile(sc *adaptiveScheduler, prof *MediaProfile) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.m.hint.Profile = prof
}

func setEffective(sc *adaptiveScheduler, name string, mbps float64, now time.Time) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, se := range sc.order {
		if se.e.Name != name {
			continue
		}
		denom := now.Sub(se.enabledAt)
		if denom > 3*time.Second {
			denom = 3 * time.Second
		}
		if denom < time.Second {
			denom = time.Second
		}
		var b int64
		if se.active {
			b = int64(mbps * 1e6 / 8 * denom.Seconds())
		}
		se.samples = []byteSample{{at: now, bytes: b}}
		return
	}
}

func schedExitByName(sc *adaptiveScheduler, name string) *schedExit {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, se := range sc.order {
		if se.e.Name == name {
			return se
		}
	}
	return nil
}

func exitActive(report AdaptiveReport, name string) bool {
	for _, e := range report.Exits {
		if e.Name == name {
			return e.Active
		}
	}
	return false
}

func exitState(report AdaptiveReport, name string) string {
	for _, e := range report.Exits {
		if e.Name == name {
			return e.State
		}
	}
	return ""
}

func TestAdaptiveTargetResolution(t *testing.T) {
	cfg := config.Default()
	cfg.Origin = "https://emby.example.com"
	cfg.MediaHosts = []string{"media.example.com"}
	cfg.Exits = []config.ExitConfig{{ID: "n1", Name: "A", Socks: "127.0.0.1:10901"}}
	cfg.APIExit = "127.0.0.1:10901"
	cfg.Mode = "smart"
	cfg.TargetMode = "balanced"
	cfg.FallbackBitrateMbps = 80
	cfg.MaxTargetMbps = 100
	if err := cfg.Finalize(); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	cases := []struct {
		name     string
		hint     MediaHint
		wantBit  string
		wantTgt  string
		wantMbps float64
	}{
		{"api bitrate", MediaHint{Profile: &MediaProfile{BitrateBps: 20_000_000}}, "emby-api", "bitrate-aware", 30},
		{"api capped", MediaHint{Profile: &MediaProfile{BitrateBps: 200_000_000}}, "emby-api", "bitrate-aware", 100},
		{"size/runtime estimate", MediaHint{Profile: &MediaProfile{SizeBytes: 9_000_000_000, RunTimeTicks: 3600 * 10_000_000}}, "file-size-duration", "bitrate-aware", 30},
		{"streams estimate", MediaHint{Profile: &MediaProfile{StreamsBitrate: 8_000_000}}, "media-metadata", "bitrate-aware", 12},
		{"strm cannot estimate from size/range", MediaHint{Profile: &MediaProfile{IsStrm: true, SizeBytes: 9_000_000_000, RunTimeTicks: 3600 * 10_000_000}}, "unknown", "adaptive-reference", 80},
		{"missing profile non-mandatory reference", MediaHint{}, "unknown", "adaptive-reference", 80},
	}
	for _, tc := range cases {
		in := srv.resolveTarget("192.0.2.1", tc.hint)
		if in.BitrateSource != tc.wantBit || in.TargetSource != tc.wantTgt || !almost(in.TargetMbps, tc.wantMbps, 0.2) {
			t.Errorf("%s: got bitrate=%s target=%s %.2f Mbps; want %s/%s %.2f", tc.name, in.BitrateSource, in.TargetSource, in.TargetMbps, tc.wantBit, tc.wantTgt, tc.wantMbps)
		}
		if tc.wantTgt == "adaptive-reference" && in.Mandatory {
			t.Errorf("%s: fallback reference must not be mandatory", tc.name)
		}
	}
	// HTTP Content-Range total length + Emby duration is a valid estimate when
	// API bitrate/size are absent (and takes precedence over track metadata).
	httpHint := MediaHint{Profile: &MediaProfile{SizeBytes: 0, BitrateBps: 0, RunTimeTicks: 1000 * 10_000_000, StreamsBitrate: 5_000_000}}
	inRange := srv.resolveTargetWithTotal("192.0.2.1", httpHint, 2_500_000_000, 1)
	if inRange.BitrateSource != "http-range-duration" || !almost(inRange.BitrateMbps, 20, 0.1) || inRange.TargetSource != "bitrate-aware" {
		t.Errorf("http range estimate = %+v", inRange)
	}
	// Playback rate multiplies real bandwidth demand for authoritative bitrate.
	inRate := srv.resolveTargetWithTotal("192.0.2.1", MediaHint{Profile: &MediaProfile{BitrateBps: 20_000_000}}, 0, 2)
	if !almost(inRate.TargetMbps, 60, 0.1) || inRate.TargetSource != "bitrate-aware" {
		t.Errorf("2x playback target = %+v", inRate)
	}
	// fixed mode ignores the safety factor and uses FixedTargetMbps, still capped.
	cfg.Mode = "fixed"
	cfg.FixedTargetMbps = 120
	in := srv.resolveTarget("192.0.2.1", MediaHint{Profile: &MediaProfile{BitrateBps: 20_000_000}})
	if in.TargetSource != "fixed" || in.TargetMbps != 100 || in.BitrateSource != "emby-api" {
		t.Errorf("fixed target = %+v", in)
	}
	// legacy reports no adaptive target.
	cfg.Mode = "legacy"
	in = srv.resolveTarget("192.0.2.1", MediaHint{Profile: &MediaProfile{BitrateBps: 20_000_000}})
	if in.TargetSource != "legacy" || in.TargetMbps != 0 {
		t.Errorf("legacy target = %+v", in)
	}
}

func almost(a, b, eps float64) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	return d <= eps
}

func TestPlaybackProfileStoreSelectsExactVersionAndPause(t *testing.T) {
	body := []byte(`{
		"PlaySessionId":"ps-top",
		"MediaSources":[
			{"Id":"ms1","Path":"/media/movie.mkv","Bitrate":12000000,"Size":1000,"RunTimeTicks":10000000,"MediaStreams":[{"Type":"Video","BitRate":10000000},{"Type":"Audio","BitRate":2000000},{"Type":"Subtitle","BitRate":500}]},
			{"Id":"ms2","Path":"https://cdn.example/movie.strm","Bitrate":0,"Size":9000,"RunTimeTicks":90000000,"MediaStreams":[{"Type":"Video","BitRate":8000000}]}
		]}`)
	profs := parsePlaybackInfoResponse("1.2.3.4", "item9", body)
	if len(profs) != 2 {
		t.Fatalf("profiles = %d", len(profs))
	}
	if profs[0].BitrateBps != 12000000 || profs[0].StreamsBitrate != 12000000 || profs[0].PlaySessionID != "ps-top" || profs[0].IsStrm {
		t.Fatalf("ms1 parsed incorrectly: %+v", profs[0])
	}
	if !profs[1].IsStrm || profs[1].BitrateBps != 0 {
		t.Fatalf("strm should not be treated as file: %+v", profs[1])
	}
	st := newMediaProfileStore()
	st.putProfile(profs[0])
	st.putProfile(profs[1])
	if p := st.lookup("1.2.3.4", "item9", "ms1", "ps-top"); p == nil || p.MediaSourceID != "ms1" {
		t.Fatalf("exact msid lookup failed: %+v", p)
	}
	if p := st.lookup("1.2.3.4", "item9", "ms-missing", "ps-top"); p != nil {
		t.Fatalf("explicit unknown version must not fall back to another version: %+v", p)
	}
	if p := st.lookup("1.2.3.4", "item9", "", ""); p == nil || p.MediaSourceID != "ms2" {
		t.Fatalf("no-msid lookup should use latest: %+v", p)
	}
	if p := st.lookup("5.6.7.8", "item9", "", "ps-top"); p != nil {
		t.Fatalf("client isolation violated: %+v", p)
	}
	pause := true
	st.updateProgress("1.2.3.4", ProgressUpdate{ItemID: "item9", MediaSourceID: "ms1", PlaySessionID: "ps-top", Paused: &pause})
	if !st.isPaused("1.2.3.4", "ps-top", "ms1") {
		t.Fatal("paused state not detected by psid")
	}
	if st.isPaused("1.2.3.4", "", "ms2") || st.isPaused("5.6.7.8", "ps-top", "ms1") {
		t.Fatal("paused state leaked to another session/client")
	}
	pause = false
	st.updateProgress("1.2.3.4", ProgressUpdate{ItemID: "item9", MediaSourceID: "ms1", PlaySessionID: "ps-top", Paused: &pause})
	if st.isPaused("1.2.3.4", "ps-top", "ms1") {
		t.Fatal("resume not cleared")
	}
}

func TestAdaptivePriorityStrictOrderGapAndRecovery(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 4, func(c *config.Config) {
		c.RecoveryObserveMS = 10000
		c.CooldownMS = 5000
	})
	setProfile(sc, &MediaProfile{BitrateBps: 80_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	base := sc.started
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	rep := sc.evaluate(base)
	if !exitActive(rep, "A") || exitActive(rep, "B") || exitActive(rep, "C") || exitActive(rep, "D") {
		t.Fatalf("start should only activate P1: %+v", rep.Exits)
	}
	// Start window must pass before P2 is considered even with a shortage.
	setEffective(sc, "A", 35, base.Add(500*time.Millisecond))
	setOrdered(sess, 35, base.Add(500*time.Millisecond))
	rep = sc.evaluate(base.Add(500 * time.Millisecond))
	if exitActive(rep, "B") {
		t.Fatal("P2 activated before start window elapsed")
	}
	// P1 35 Mbps alone is below the mandatory 80 Mbps target; after
	// UpgradeWait P2 joins in validation state.
	setEffective(sc, "A", 35, base.Add(1100*time.Millisecond))
	setOrdered(sess, 35, base.Add(1100*time.Millisecond))
	rep = sc.evaluate(base.Add(1100 * time.Millisecond))
	if exitActive(rep, "B") {
		t.Fatalf("P2 activated before shortage persisted: %+v", rep.Exits)
	}
	setEffective(sc, "A", 35, base.Add(2200*time.Millisecond))
	setOrdered(sess, 35, base.Add(2200*time.Millisecond))
	rep = sc.evaluate(base.Add(2200 * time.Millisecond))
	if !exitActive(rep, "B") || exitActive(rep, "C") {
		t.Fatalf("expected P2 only after shortage wait; got %+v", rep.Exits)
	}
	if rep.UpgradeState != "validating" {
		t.Fatalf("upgrade state = %q want validating", rep.UpgradeState)
	}
	// Next evaluation sizes P2's token bucket to the remaining 45 Mbps gap.
	setEffective(sc, "A", 35, base.Add(2500*time.Millisecond))
	setEffective(sc, "B", 0, base.Add(2500*time.Millisecond))
	setOrdered(sess, 63, base.Add(2500*time.Millisecond))
	// v0.5.10: upgrade readiness observes full concurrency utilization over a
	// continuous window, so keep P2's test workers saturated like a real run.
	setSchedInflight(sc, "B", sc.cfg.ExitConcurrency)
	rep = sc.evaluate(base.Add(2500 * time.Millisecond))
	p2 := schedExitByName(sc, "B")
	if p2 == nil || p2.gate == nil {
		t.Fatal("P2 gate missing")
	}
	if got := p2.gate.currentRateMbps(); !almost(got, 45, 0.5) {
		t.Fatalf("P2 gate = %.2f Mbps, want 45 (80-35): %+v", got, rep.Exits)
	}
	// P2 delivers 30 Mbps upstream and ordered rises to 63; validation window
	// (2s) has not finished yet, so P3 must wait.
	setEffective(sc, "A", 35, base.Add(3100*time.Millisecond))
	setEffective(sc, "B", 30, base.Add(3100*time.Millisecond))
	setOrdered(sess, 63, base.Add(3100*time.Millisecond))
	rep = sc.evaluate(base.Add(3100 * time.Millisecond))
	if !exitActive(rep, "B") || exitActive(rep, "C") {
		t.Fatalf("C should stay standby during validation: %+v", rep.Exits)
	}
	// At +4200ms P2's validation finishes (beneficial: 35 -> 63 ordered).
	// A new full UpgradeWait starts before considering P3.
	setEffective(sc, "A", 35, base.Add(4200*time.Millisecond))
	setEffective(sc, "B", 30, base.Add(4200*time.Millisecond))
	setOrdered(sess, 63, base.Add(4200*time.Millisecond))
	rep = sc.evaluate(base.Add(4200 * time.Millisecond))
	if !exitActive(rep, "B") || exitActive(rep, "C") {
		t.Fatalf("P3 must not join immediately after validation: %+v", rep.Exits)
	}
	setEffective(sc, "A", 35, base.Add(4600*time.Millisecond))
	setEffective(sc, "B", 30, base.Add(4600*time.Millisecond))
	setOrdered(sess, 63, base.Add(4600*time.Millisecond))
	rep = sc.evaluate(base.Add(4600 * time.Millisecond))
	if exitActive(rep, "C") {
		t.Fatalf("P3 activated before post-validation shortage wait: %+v", rep.Exits)
	}
	setEffective(sc, "A", 35, base.Add(5300*time.Millisecond))
	setEffective(sc, "B", 30, base.Add(5300*time.Millisecond))
	setOrdered(sess, 63, base.Add(5300*time.Millisecond))
	rep = sc.evaluate(base.Add(5300 * time.Millisecond))
	if !exitActive(rep, "C") || exitActive(rep, "D") {
		t.Fatalf("expected P3 after P1+P2 gap persisted, P4 still standby: %+v", rep.Exits)
	}
	// P3's quota is exactly the remaining 15 Mbps.
	setEffective(sc, "A", 35, base.Add(5600*time.Millisecond))
	setEffective(sc, "B", 30, base.Add(5600*time.Millisecond))
	setEffective(sc, "C", 0, base.Add(5600*time.Millisecond))
	setOrdered(sess, 100, base.Add(5600*time.Millisecond))
	rep = sc.evaluate(base.Add(5600 * time.Millisecond))
	p3 := schedExitByName(sc, "C")
	if p3 == nil || p3.gate == nil {
		t.Fatal("P3 gate missing")
	}
	if got := p3.gate.currentRateMbps(); !almost(got, 15, 0.5) {
		t.Fatalf("P3 gate = %.2f Mbps, want 15 (80-35-30): %+v", got, rep.Exits)
	}
	// Even if the low-priority line is very fast, P4 must not join when the
	// target is already met.
	for _, off := range []time.Duration{6500 * time.Millisecond, 7400 * time.Millisecond, 8000 * time.Millisecond} {
		tt := base.Add(off)
		setEffective(sc, "A", 35, tt)
		setEffective(sc, "B", 30, tt)
		setEffective(sc, "C", 100, tt)
		setOrdered(sess, 100, tt)
		rep = sc.evaluate(tt)
		if exitActive(rep, "D") || !rep.TargetMet {
			t.Fatalf("fast P3 must not activate P4 when target met at %v: %+v", off, rep.Exits)
		}
	}
	// P1 recovers to 85 Mbps alone; highest-priority lines now satisfy the
	// target. A drain probe lowers P3's allowance to zero; after the recovery
	// observe window P3 exits without entering cooldown.
	recStart := base.Add(9 * time.Second)
	rep = sc.evaluate(recStart)
	for _, off := range []time.Duration{2500 * time.Millisecond, 5000 * time.Millisecond, 9000 * time.Millisecond, 12500 * time.Millisecond, 13500 * time.Millisecond} {
		tt := recStart.Add(off)
		setEffective(sc, "A", 85, tt)
		setEffective(sc, "B", 30, tt)
		setEffective(sc, "C", 10, tt)
		setOrdered(sess, 100, tt)
		rep = sc.evaluate(tt)
	}
	// Drain started on the first evaluation at recStart; after 2s (at +2s)
	// P3 is released.
	for _, off := range []time.Duration{14000 * time.Millisecond, 14500 * time.Millisecond} {
		tt := recStart.Add(off)
		setEffective(sc, "A", 85, tt)
		setEffective(sc, "B", 30, tt)
		setEffective(sc, "C", 0, tt)
		setOrdered(sess, 100, tt)
		rep = sc.evaluate(tt)
	}
	if exitActive(rep, "C") || !exitActive(rep, "A") || !exitActive(rep, "B") {
		t.Fatalf("P3 should leave after drain observation, P1/P2 remain: %+v", rep.Exits)
	}
	if st := exitState(rep, "C"); st != "standby" {
		t.Fatalf("P3 state after downgrade = %q want standby (no cooldown): %+v", st, rep.Exits)
	}
	// Next drain probe targets P2 and releases it after another observation.
	probeB := recStart.Add(15 * time.Second)
	for _, off := range []time.Duration{0, 5000 * time.Millisecond, 10000 * time.Millisecond, 10500 * time.Millisecond} {
		tt := probeB.Add(off)
		setEffective(sc, "A", 85, tt)
		setEffective(sc, "B", 0, tt)
		setOrdered(sess, 100, tt)
		rep = sc.evaluate(tt)
	}
	if exitActive(rep, "B") || exitActive(rep, "C") || !exitActive(rep, "A") {
		t.Fatalf("only P1 should remain after recovery drain: %+v", rep.Exits)
	}
	if st := exitState(rep, "B"); st != "standby" {
		t.Fatalf("P2 state after downgrade = %q want standby: %+v", st, rep.Exits)
	}
	evs := sc.s.events.recent()
	kinds := map[string]int{}
	for _, ev := range evs {
		kinds[ev.Kind]++
	}
	if kinds["schedule-upgrade"] != 2 || kinds["schedule-downgrade"] != 2 {
		t.Fatalf("schedule event counts = %+v, want 2 upgrades and 2 downgrades", kinds)
	}
	if kinds["schedule-validate-pass"] != 2 {
		t.Fatalf("expected 2 validation passes, events = %+v", kinds)
	}
}

func TestAdaptiveDemandStatesDoNotUpgrade(t *testing.T) {
	sc, srv, sess := newAdaptiveTestScheduler(t, 3, nil)
	setProfile(sc, &MediaProfile{BitrateBps: 80_000_000, MediaSourceID: "ms1", ItemID: "item1"})
	base := sc.started
	setSchedInflight(sc, "A", sc.cfg.ExitConcurrency)
	// 1. Client backpressure: writer blocked >900ms with a full proxy window
	// and no HOL wait while P1 is short.
	win := int64(sc.cfg.WindowBytes())
	sess.addBuffered(win)
	for i := 0; i < 4; i++ {
		tt := base.Add(1500*time.Millisecond + time.Duration(i)*1200*time.Millisecond)
		setEffective(sc, "A", 35, tt)
		setOrdered(sess, 35, tt)
		sess.writerBusyNano.Store(time.Now().Add(-1200 * time.Millisecond).UnixNano())
		rep := sc.evaluate(tt)
		if rep.DemandState != "backpressure" || rep.Backpressure != true {
			t.Fatalf("expected backpressure, got %s / %+v", rep.DemandState, rep)
		}
		if exitActive(rep, "B") {
			t.Fatalf("P2 activated under client backpressure: %+v", rep.Exits)
		}
	}
	sess.writerBusyNano.Store(0)
	sess.addBuffered(-win)

	// 2. Paused playback must not trigger upgrades.
	paused := true
	srv.profiles.updateProgress("192.0.2.10", ProgressUpdate{ItemID: "item1", MediaSourceID: "ms1", PlaySessionID: "ps1", Paused: &paused})
	for i := 0; i < 4; i++ {
		tt := base.Add(8*time.Second + time.Duration(i)*1200*time.Millisecond)
		setEffective(sc, "A", 35, tt)
		setOrdered(sess, 35, tt)
		rep := sc.evaluate(tt)
		if rep.DemandState != "paused" {
			t.Fatalf("expected paused demand state, got %s", rep.DemandState)
		}
		if exitActive(rep, "B") {
			t.Fatalf("P2 activated while paused: %+v", rep.Exits)
		}
	}
	paused = false
	srv.profiles.updateProgress("192.0.2.10", ProgressUpdate{ItemID: "item1", MediaSourceID: "ms1", PlaySessionID: "ps1", Paused: &paused})

	// 3. Router-local buffer pressure must not be mistaken for network shortage.
	srv.bufMu.Lock()
	srv.bufUsed = srv.bufLimit
	srv.bufMu.Unlock()
	for i := 0; i < 4; i++ {
		tt := base.Add(14*time.Second + time.Duration(i)*1200*time.Millisecond)
		setEffective(sc, "A", 35, tt)
		setOrdered(sess, 35, tt)
		rep := sc.evaluate(tt)
		if rep.DemandState != "local_resource" || !rep.LocalResourceLimited {
			t.Fatalf("expected local_resource, got %s / %+v", rep.DemandState, rep)
		}
		if exitActive(rep, "B") {
			t.Fatalf("P2 activated under local resource pressure: %+v", rep.Exits)
		}
	}
	// 4. Once genuine demand is observed again, the pending gap is filled.
	srv.bufMu.Lock()
	srv.bufUsed = 0
	srv.bufMu.Unlock()
	t1 := base.Add(20 * time.Second)
	setEffective(sc, "A", 35, t1)
	setOrdered(sess, 35, t1)
	rep := sc.evaluate(t1)
	if rep.DemandState != "demand" {
		t.Fatalf("expected demand after clearing pressure, got %s", rep.DemandState)
	}
	t2 := t1.Add(sc.observationWindowFor(sc.order[0], 35) + adaptiveEvalInterval)
	setEffective(sc, "A", 35, t2)
	setOrdered(sess, 35, t2)
	rep = sc.evaluate(t2)
	if !exitActive(rep, "B") {
		t.Fatalf("P2 should activate once genuine shortage persists: %+v", rep.Exits)
	}
}

func TestAdaptiveFailureCooldownAndRecoveryReAdmit(t *testing.T) {
	sc, _, _ := newAdaptiveTestScheduler(t, 3, nil)
	base := sc.started
	a := schedExitByName(sc, "A").e
	// P1 fails while active: P2 immediately takes over and P1 cools down.
	sc.onExitFailure(a, false)
	rep := sc.evaluate(base.Add(400 * time.Millisecond))
	if exitActive(rep, "A") || !exitActive(rep, "B") {
		t.Fatalf("failover should deactivate P1 and activate P2: %+v", rep.Exits)
	}
	if st := exitState(rep, "A"); st != "cooldown" {
		t.Fatalf("P1 state = %q want cooldown", st)
	}
	// While P1 is in cooldown it must not re-enter.
	rep = sc.evaluate(base.Add(1200 * time.Millisecond))
	if exitActive(rep, "A") {
		t.Fatalf("P1 re-admitted during cooldown: %+v", rep.Exits)
	}
	// Expire P1's cooldown: it returns to its original priority position.
	a.mu.Lock()
	a.cooldownUntil = time.Now().Add(-time.Second)
	a.mu.Unlock()
	// First tick after cooldown only re-admits P1 above P2 (no traffic yet).
	rep = sc.evaluate(base.Add(1600 * time.Millisecond))
	if !exitActive(rep, "A") || !exitActive(rep, "B") {
		t.Fatalf("recovered P1 should re-admit above active P2: %+v", rep.Exits)
	}
	// Next tick with measured P1=70 and P2=20 gives P2 a 10 Mbps gate.
	tt := base.Add(2000 * time.Millisecond)
	setEffective(sc, "A", 70, tt)
	setEffective(sc, "B", 20, tt)
	rep = sc.evaluate(tt)
	// Recovered P1 becomes the unlimited top tier; P2 is limited again to gap.
	bGate := schedExitByName(sc, "B").gate
	if bGate == nil || bGate.isUnlimited() {
		t.Fatalf("P2 gate should be limited again after P1 recovery: %+v", rep.Exits)
	}
	if got := bGate.currentRateMbps(); !almost(got, 10, 0.5) {
		t.Fatalf("P2 remaining gate after P1 recovery = %.2f, want 10", got)
	}
	// chooseExit never returns a cooling-down/unhealthy exit and respects slots.
	got, err := sc.chooseExit(context.Background(), 1024)
	if err != nil || got == nil {
		t.Fatalf("chooseExit: %v %v", got, err)
	}
	sc.doneExit(got)
	evs := sc.s.events.recent()
	foundFailover, foundRecover := false, false
	for _, ev := range evs {
		if ev.Kind == "schedule-failover" {
			foundFailover = true
		}
		if ev.Kind == "schedule-recover" {
			foundRecover = true
		}
	}
	if !foundFailover || !foundRecover {
		t.Fatalf("missing failover/recover events: %+v", evs)
	}
}

func TestTrafficStorePerNodeResetAndPersistence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "traffic.json")
	ts := newTrafficStore(path)
	ts.register("id-a", "Node A")
	ts.register("id-b", "Node B")
	ts.add("id-a", 1000)
	ts.add("id-b", 500)
	ts.add("id-a", 250)
	// Renaming/relabeling keeps counters under the stable NodeID.
	ts.register("id-a", "Renamed A")
	if err := ts.flush(true); err != nil {
		t.Fatalf("flush: %v", err)
	}
	ts2 := newTrafficStore(path)
	snap := ts2.snapshot()
	if len(snap.Exits) != 2 || snap.Total != 1750 {
		t.Fatalf("reload snapshot = %+v", snap)
	}
	for _, e := range snap.Exits {
		if e.Session != 0 {
			t.Fatalf("session counter must reset on process restart: %+v", e)
		}
		if e.ID == "id-a" && (e.Today != 1250 || e.Month != 1250 || e.Lifetime != 1250) {
			t.Fatalf("persisted counters wrong after reload: %+v", e)
		}
	}
	// Reset one node only.
	ts2.reset("id-a", "today")
	snap = ts2.snapshot()
	for _, e := range snap.Exits {
		if e.ID == "id-a" && (e.Today != 0 || e.Lifetime != 1250) {
			t.Fatalf("single-node today reset wrong: %+v", e)
		}
		if e.ID == "id-b" && e.Today != 500 {
			t.Fatalf("reset leaked to other node: %+v", e)
		}
	}
	// Reset all scopes on all nodes and verify persistence of the reset.
	ts2.reset("*", "all")
	if err := ts2.flush(true); err != nil {
		t.Fatalf("flush reset: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("Node A")) || bytes.Contains(raw, []byte("Renamed A")) {
		t.Fatalf("traffic file must not contain node names/credentials: %s", raw)
	}
	ts3 := newTrafficStore(path)
	snap = ts3.snapshot()
	for _, e := range snap.Exits {
		if e.Session != 0 || e.Today != 0 || e.Month != 0 || e.Lifetime != 0 {
			t.Fatalf("reset did not persist: %+v", e)
		}
	}
	// Day/month rollover clears only the expired window.
	ts3.add("id-a", 100)
	ts3.mu.Lock()
	c := ts3.counters["id-a"]
	c.Day = "2000-01-01"
	c.Today = 999
	c.MonthKey = "2000-01"
	c.Month = 888
	c.Lifetime = 100
	ts3.mu.Unlock()
	snap = ts3.snapshot()
	for _, e := range snap.Exits {
		if e.ID == "id-a" && (e.Today != 0 || e.Month != 0 || e.Lifetime != 100) {
			t.Fatalf("rollover handling wrong: %+v", e)
		}
	}
}

func TestAdaptiveEndToEndSmartGapFill(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.Mode = "smart"
		c.TargetMode = "custom"
		c.SafetyFactor = 1.0
		c.FallbackBitrateMbps = 500 // target far above P1 capacity so P2 is needed
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
		c.RecoveryObserveMS = 18000
		c.CooldownMS = 5000
		c.ChunkSizeKB = 128
		c.WindowMB = 2
		c.GlobalBufferMB = 4
		c.ExitConcurrency = 2
		c.HedgeDelayMS = 0
	})
	// Throttle P1 to ~80 KiB/s so it carries real chunks but cannot meet target.
	env.socksA.throttleBPS.Store(80 * 1024)
	client := &http.Client{Timeout: 35 * time.Second}
	token, mediaPath := env.loginAndGetMapping(t, client)
	// Real playback reports a forward-moving position while media downloads.
	// Unknown-bitrate upgrades require that demand evidence.
	progressStop := make(chan struct{})
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		tk := time.NewTicker(250 * time.Millisecond)
		defer tk.Stop()
		pos := int64(1000)
		post := func() {
			body := fmt.Sprintf(`{"ItemId":"item1","MediaSourceId":"ms1","PositionTicks":%d,"PlaybackRate":1}`, pos*10000000)
			req, _ := http.NewRequest("POST", env.httpSrv.URL+"/Users/u1/Sessions/Playing", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Emby-Token", token)
			if resp, err := client.Do(req); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			pos++
		}
		post()
		for {
			select {
			case <-progressStop:
				return
			case <-tk.C:
				post()
			}
		}
	}()
	stopProgress := func() {
		select {
		case <-progressDone:
			return
		default:
			close(progressStop)
		}
		<-progressDone
	}
	defer stopProgress()
	// Leave enough real chunks in flight for both consistency and benefit
	// validation, rather than racing a very short media request against CI.
	const want = 2 << 20
	req, _ := http.NewRequest("GET", env.httpSrv.URL+mediaPath, nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", want-1))
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("media request: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read aggregate response: %v", err)
	}
	if resp.StatusCode != http.StatusPartialContent || len(body) != want {
		t.Fatalf("media response status=%d len=%d want 206/%d", resp.StatusCode, len(body), want)
	}
	if !bytes.Equal(body, env.data[:want]) {
		t.Fatal("aggregated body mismatch")
	}
	stopProgress()
	// Wait for the completed session to be recorded.
	deadline := time.Now().Add(3 * time.Second)
	var last SessionSummary
	found := false
	for time.Now().Before(deadline) {
		st := env.server.Status()
		for _, s := range st.RecentSessions {
			if s.Mode == "aggregate" && s.Status == "ok" {
				last, found = s, true
			}
		}
		if found {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !found {
		t.Fatal("aggregate session summary not found")
	}
	if last.Adaptive == nil || last.Adaptive.Mode != "smart" {
		t.Fatalf("adaptive report missing/wrong mode: %+v", last.Adaptive)
	}
	if last.Adaptive.TargetSource != "adaptive-reference" || !almost(last.Adaptive.TargetMbps, 500, 0.1) || last.Adaptive.TargetMandatory {
		t.Fatalf("target = %.2f source=%s mandatory=%v", last.Adaptive.TargetMbps, last.Adaptive.TargetSource, last.Adaptive.TargetMandatory)
	}
	if len(last.Adaptive.Exits) != 2 || last.Adaptive.Exits[0].Name != "A" || last.Adaptive.Exits[1].Name != "B" {
		t.Fatalf("adaptive exits = %+v", last.Adaptive.Exits)
	}
	aBytes, bBytes := int64(0), int64(0)
	if last.Exits != nil {
		if e := last.Exits["A"]; e != nil {
			aBytes = e.DeliveredBytes
		}
		if e := last.Exits["B"]; e != nil {
			bBytes = e.DeliveredBytes
		}
	}
	if aBytes <= 0 || bBytes <= 0 {
		t.Fatalf("expected both P1 and P2 to deliver validated chunks in smart mode; A=%d B=%d exits=%+v adaptive=%+v",
			aBytes, bBytes, last.Exits, last.Adaptive.Exits)
	}
	if !exitActive(*last.Adaptive, "B") {
		t.Fatalf("P2 should have been activated by the gap and remain active until recovery observation: %+v", last.Adaptive.Exits)
	}
	// The traffic snapshot must attribute bytes by stable node ID.
	traf := env.server.traffic.snapshot()
	var sum int64
	for _, e := range traf.Exits {
		sum += e.Session
	}
	if sum != int64(want) {
		t.Fatalf("traffic session total = %d want %d (%+v)", sum, want, traf.Exits)
	}
	// Verify the adaptive session summary JSON remains parseable for admin.
	b, _ := json.Marshal(last)
	if !strings.Contains(string(b), "target_mbps") || !strings.Contains(string(b), "demand_state") {
		t.Fatalf("adaptive summary JSON missing fields: %s", b)
	}
}

func TestChooseExitReturnsNoExitWhenAllActiveExitsCooling(t *testing.T) {
	sc, _, _ := newAdaptiveTestScheduler(t, 2, func(c *config.Config) {
		c.Mode = "legacy"
		c.CooldownMS = 20000
	})
	for _, e := range sc.s.exits {
		e.markCooldown(time.Minute)
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := sc.chooseExit(ctx, 64*1024); err != errNoExit {
		t.Fatalf("chooseExit all cooling err=%v want errNoExit", err)
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("chooseExit waited %v for cooling exits; expected fail fast", elapsed)
	}
}
