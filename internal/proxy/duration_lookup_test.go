package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"embybond/internal/config"
)

func captureTestEmbyAuth(t *testing.T, env *testEnv, token string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	req, _ := http.NewRequest("POST", env.httpSrv.URL+"/Users/u1/Sessions/Playing",
		strings.NewReader(`{"ItemId":"item1","MediaSourceId":"ms1","PositionTicks":10000000,"PlaybackRate":1}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Token", token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("capture auth request: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Fatalf("capture auth status=%d", resp.StatusCode)
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not reached before timeout")
}

func TestDurationLookupResolvesBitrateAndDeduplicates(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) {
		c.Mode = "smart"
		c.TargetMode = "custom"
		c.SafetyFactor = 1.5
		c.FallbackBitrateMbps = 60
		c.MaxTargetMbps = 80
	})
	const rangeTotal = int64(10878000000)
	const ticks = int64(8057 * 10_000_000) // 2h14m17s
	env.originSt.mu.Lock()
	env.originSt.durationLookupJSON = []byte(`{"Id":"item1","MediaSources":[{"Id":"ms1","Path":"/media/movie.mkv","Bitrate":0,"Size":0,"RunTimeTicks":80570000000,"MediaStreams":[]}]}`)
	env.originSt.mu.Unlock()
	captureTestEmbyAuth(t, env, "tok-abc")

	hint := MediaHint{ItemID: "item1", MediaSourceID: "ms1"}
	env.server.maybeLookupDuration(nil, hint, "127.0.0.1", rangeTotal)
	waitForCondition(t, 2*time.Second, func() bool {
		return env.server.profiles.lookup("127.0.0.1", "item1", "ms1", "") != nil
	})
	p := env.server.profiles.lookup("127.0.0.1", "item1", "ms1", "")
	if p == nil || p.RunTimeTicks != ticks || p.DurationSource != "metadata-lookup" {
		t.Fatalf("duration profile = %+v", p)
	}
	diag := env.server.mediaDiagnostics()
	if diag.DurationLookupSeen != 1 || diag.DurationLookupOK != 1 || diag.DurationLookupFound != 1 || diag.DurationLookupError != 0 {
		t.Fatalf("duration diagnostics = %+v", diag)
	}
	if diag.LastDurationLookup == nil || !diag.LastDurationLookup.HadDuration {
		t.Fatalf("last duration lookup = %+v", diag.LastDurationLookup)
	}
	env.originSt.mu.Lock()
	reqs := env.originSt.durationLookupReqs
	gotAuth := env.originSt.durationLookupAuth
	env.originSt.mu.Unlock()
	if reqs != 1 || gotAuth != "tok-abc" {
		t.Fatalf("lookup requests=%d auth=%q", reqs, gotAuth)
	}
	// A second attempt for the same item/source must be suppressed by cache.
	env.server.maybeLookupDuration(nil, hint, "127.0.0.1", rangeTotal)
	time.Sleep(80 * time.Millisecond)
	if got := env.server.mediaDiagnostics().DurationLookupSeen; got != 1 {
		t.Fatalf("duplicate lookup was not deduplicated: seen=%d", got)
	}
	target := env.server.resolveTargetWithTotal("127.0.0.1", hint, rangeTotal, 1)
	if target.BitrateSource != BitrateSourceHTTPRange || !target.Mandatory || target.TargetSource != "bitrate-aware" {
		t.Fatalf("resolved target = %+v", target)
	}
	if target.BitrateMbps < 10.79 || target.BitrateMbps > 10.81 || target.TargetMbps < 16.19 || target.TargetMbps > 16.21 {
		t.Fatalf("bitrate=%.4f target=%.4f want 10.80/16.20", target.BitrateMbps, target.TargetMbps)
	}
	if target.DurationSeconds != 8057 || target.DurationSource != "metadata-lookup" {
		t.Fatalf("duration metadata = %d/%s", target.DurationSeconds, target.DurationSource)
	}
	// Tokens must never leak into status diagnostics.
	raw, _ := json.Marshal(diag)
	if strings.Contains(string(raw), "tok-abc") {
		t.Fatalf("diagnostics leaked token: %s", raw)
	}
}

func TestDurationLookupFailure401EntersCooldown(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Mode = "smart" })
	env.originSt.mu.Lock()
	env.originSt.durationLookupStatus = http.StatusUnauthorized
	env.originSt.durationLookupJSON = []byte(`{"Message":"Unauthorized"}`)
	env.originSt.mu.Unlock()
	captureTestEmbyAuth(t, env, "tok-abc")
	hint := MediaHint{ItemID: "item1", MediaSourceID: "ms1"}
	env.server.maybeLookupDuration(nil, hint, "127.0.0.1", 1000)
	waitForCondition(t, 2*time.Second, func() bool {
		return env.server.mediaDiagnostics().DurationLookupSeen == 1
	})
	waitForCondition(t, 2*time.Second, func() bool {
		return env.server.mediaDiagnostics().DurationLookupError == 1
	})
	diag := env.server.mediaDiagnostics()
	if diag.DurationLookupOK != 0 || diag.LastDurationLookup == nil || diag.LastDurationLookup.Status != http.StatusUnauthorized {
		t.Fatalf("401 diagnostics = %+v", diag)
	}
	env.server.maybeLookupDuration(nil, hint, "127.0.0.1", 1000)
	time.Sleep(80 * time.Millisecond)
	if got := env.server.mediaDiagnostics().DurationLookupSeen; got != 1 {
		t.Fatalf("failure cooldown did not suppress retry: seen=%d", got)
	}
}

func TestDurationLookupTimeoutIsBounded(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.Mode = "smart" })
	env.originSt.mu.Lock()
	env.originSt.durationLookupJSON = []byte(`{"Id":"item1","MediaSources":[]}`)
	env.originSt.durationLookupDelay = 1800 * time.Millisecond
	env.originSt.mu.Unlock()
	captureTestEmbyAuth(t, env, "tok-abc")
	start := time.Now()
	env.server.maybeLookupDuration(nil, MediaHint{ItemID: "item1", MediaSourceID: "ms1"}, "127.0.0.1", 1000)
	waitForCondition(t, 3*time.Second, func() bool {
		d := env.server.mediaDiagnostics()
		return d.DurationLookupSeen == 1 && d.DurationLookupError == 1 && d.LastDurationLookup != nil
	})
	elapsed := time.Since(start)
	if elapsed > 1700*time.Millisecond {
		t.Fatalf("duration lookup timeout not bounded: %s", elapsed)
	}
	diag := env.server.mediaDiagnostics()
	if diag.DurationLookupError != 1 || diag.LastDurationLookup == nil || diag.LastDurationLookup.Error == "" {
		t.Fatalf("timeout diagnostics = %+v", diag)
	}
}

func TestAdaptiveUnknownNoProgressDoesNotUpgrade(t *testing.T) {
	sc, _, sess := newAdaptiveTestScheduler(t, 4, func(c *config.Config) {
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
	})
	base := sc.started
	// P1 is slow and HOL waits persist, but there is no playback progress
	// evidence (e.g. player paused/not reading): must not open more lines.
	for i := 1; i <= 6; i++ {
		tt := base.Add(time.Duration(i) * 1100 * time.Millisecond)
		setEffective(sc, "A", 10, tt)
		setOrdered(sess, 10, tt)
		rep := advanceHeadWait(sess, sc, tt, 600*time.Millisecond, 1100*time.Millisecond)
		if rep.ProgressAdvancing {
			t.Fatalf("progress should not be considered advancing without updates: %+v", rep)
		}
		if exitActive(rep, "C") || exitActive(rep, "D") {
			t.Fatalf("unknown bitrate without progress beyond P1+P2 baseline must not activate optional tiers: %+v", rep.Exits)
		}
		if !exitActive(rep, "A") || !exitActive(rep, "B") {
			t.Fatalf("P1+P2 baseline must stay active: %+v", rep.Exits)
		}
	}
}

func TestAdaptiveLateDurationLookupConvergesToOneLine(t *testing.T) {
	sc, srv, sess := newAdaptiveTestScheduler(t, 4, func(c *config.Config) {
		c.SafetyFactor = 1.5
		c.FallbackBitrateMbps = 60
		c.MaxTargetMbps = 80
		c.StartWindowMS = 1000
		c.UpgradeWaitMS = 1000
		c.CooldownMS = 20000
		c.RecoveryObserveMS = 18000
	})
	base := sc.started
	now := base.Add(2500 * time.Millisecond)
	sc.setRangeTotal(10878000000)
	sc.mu.Lock()
	for _, se := range sc.order {
		if se.e.Priority >= 2 {
			se.active = true
			se.enabledAt = now.Add(-30 * time.Second)
		}
	}
	sc.mu.Unlock()
	setEffective(sc, "A", 21, now)
	setEffective(sc, "B", 12, now)
	setEffective(sc, "C", 8, now)
	setEffective(sc, "D", 5, now)
	setOrdered(sess, 40, now)
	_ = sc.evaluate(now)
	if !exitActive(sc.report, "D") {
		t.Fatalf("precondition: expected all lines active before duration resolution: %+v", sc.report.Exits)
	}
	prof := &MediaProfile{
		ClientIP: "192.0.2.10", ItemID: "item1", MediaSourceID: "ms1",
		RunTimeTicks: 8057 * 10_000_000, DurationSource: "metadata-lookup",
	}
	srv.profiles.putProfile(prof)
	sc.onDurationResolved(prof, 8057)
	rep := sc.report
	if rep.TargetSource != "bitrate-aware" || !rep.TargetMandatory {
		t.Fatalf("late duration did not make target authoritative: %+v", rep)
	}
	if rep.BitrateMbps < 10.79 || rep.BitrateMbps > 10.81 || rep.TargetMbps < 16.19 || rep.TargetMbps > 16.21 {
		t.Fatalf("resolved bitrate=%.4f target=%.4f want 10.80/16.20", rep.BitrateMbps, rep.TargetMbps)
	}
	for _, name := range []string{"C", "D"} {
		if exitActive(rep, name) {
			t.Fatalf("P1+P2 (21+12 Mbps) cover resolved target; %s should be released: %+v", name, rep.Exits)
		}
	}
	if !exitActive(rep, "A") || !exitActive(rep, "B") {
		t.Fatalf("P1+P2 baseline must remain active: %+v", rep.Exits)
	}
}
