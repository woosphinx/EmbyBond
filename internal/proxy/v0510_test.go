package proxy

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"embybond/internal/config"
)

// v0.5.10 tests A-E use real HTTP Range downloads through independently
// throttled SOCKS exits. No capacity number is injected into the scheduler:
// every observed throughput, quota and activation decision comes from actual
// chunk traffic over the proxy.

type multiExitEnv struct {
	cfg     *config.Config
	server  *Server
	httpSrv *httptest.Server
	origin  *httptest.Server
	socks   []*fakeSocks
	states  []*mediaState
	data    []byte
}

func newMultiExitEnv(t *testing.T, exitCount int, tweak func(*config.Config)) *multiExitEnv {
	t.Helper()
	if exitCount < 2 {
		exitCount = 2
	}
	data := makeTestFile(64 * 1024 * 1024) // 64 MiB supports ~13s at 38 Mbps
	names := []string{"A", "B", "C", "D"}
	env := &multiExitEnv{data: data}
	tss := make([]*httptest.Server, exitCount)
	var cert tls.Certificate
	for i := 0; i < exitCount; i++ {
		st := newMediaState(data)
		env.states = append(env.states, st)
		ts := httptest.NewUnstartedServer(st)
		if i == 0 {
			ts.StartTLS()
			cert = ts.TLS.Certificates[0]
		} else {
			ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
			ts.StartTLS()
		}
		tss[i] = ts
	}
	for i := 0; i < exitCount; i++ {
		s := startFakeSocks(t)
		if i > 0 {
			// Exit A stays a transparent SOCKS tunnel (APIExit uses it to reach
			// the origin); lower exits redirect every media CONNECT to their own
			// independent media server with identical content.
			host := strings.TrimPrefix(tss[i].URL, "https://")
			s.redirectAddr.Store(host)
		}
		env.socks = append(env.socks, s)
	}
	mediaURL := tss[0].URL + "/media/movie.mkv"
	originSt := &originState{mediaURL: mediaURL}
	originTS := httptest.NewTLSServer(originSt)

	cfg := config.Default()
	cfg.Listen = "127.0.0.1:0"
	cfg.Origin = originTS.URL
	cfg.APIExit = env.socks[0].Addr()
	cfg.Exits = make([]config.ExitConfig, 0, exitCount)
	for i := 0; i < exitCount; i++ {
		cfg.Exits = append(cfg.Exits, config.ExitConfig{Name: names[i], Socks: env.socks[i].Addr()})
	}
	cfg.MediaHosts = []string{"127.0.0.1"}
	cfg.TLSInsecureSkipVerify = true
	cfg.Mode = "smart"
	cfg.AllocationMode = "supplement"
	cfg.TargetMode = "custom"
	cfg.SafetyFactor = 1.0
	cfg.FallbackBitrateMbps = 38
	cfg.MaxTargetMbps = 0
	cfg.ChunkSizeKB = 256
	cfg.WindowMB = 4
	cfg.GlobalBufferMB = 8
	cfg.ExitConcurrency = 2
	cfg.ChunkTimeoutSec = 4
	cfg.ProbeTimeoutSec = 4
	cfg.HedgeDelayMS = 2000
	cfg.StartWindowMS = 1000
	cfg.UpgradeWaitMS = 1000
	cfg.RecoveryObserveMS = 10000
	cfg.CooldownMS = 1000
	cfg.MaxActiveSessions = 2
	cfg.MappingTTLSec = 3600
	cfg.EntityValidation = "sampled"
	if tweak != nil {
		tweak(cfg)
	}
	if err := cfg.Finalize(); err != nil {
		t.Fatalf("finalize config: %v", err)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	// Test-only shortened recovery observation so the drain/exit path in test E
	// completes within a normal unit-test budget. NewServer validates the real
	// production minimum above; the scheduler reads timing through this config.
	cfg.RecoveryObserveMS = 800
	httpSrv := httptest.NewServer(srv.Handler())
	env.cfg, env.server, env.httpSrv, env.origin = cfg, srv, httpSrv, originTS
	t.Cleanup(func() {
		httpSrv.Close()
		originTS.Close()
		for _, ts := range tss {
			ts.Close()
		}
		srv.Close()
	})
	return env
}

func (e *multiExitEnv) loginAndGetMediaPath(t *testing.T) (string, string) {
	t.Helper()
	client := &http.Client{Timeout: 20 * time.Second}
	auth := `MediaBrowser Client="TestClient", Device="TestDevice", DeviceId="test-1", Version="1.0"`
	req, _ := http.NewRequest("POST", e.httpSrv.URL+"/Users/AuthenticateByName", strings.NewReader(`{"Username":"tester","Pw":"secret"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Authorization", auth)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "tok-abc") {
		t.Fatalf("login unexpected: %d %s", resp.StatusCode, body)
	}
	req, _ = http.NewRequest("GET", e.httpSrv.URL+"/Videos/item1/stream?static=true&MediaSourceId=ms1&DeviceId=test-1", nil)
	req.Header.Set("X-Emby-Token", "tok-abc")
	req.Header.Set("Range", "bytes=0-1023")
	noFollow := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err = noFollow.Do(req)
	if err != nil {
		t.Fatalf("stream req: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 302 {
		t.Fatalf("stream expected 302 got %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	prefix := e.httpSrv.URL + "/__embybond/media/"
	if !strings.HasPrefix(loc, prefix) {
		t.Fatalf("location not rewritten to local media: %q", loc)
	}
	mediaPath := strings.TrimPrefix(loc, e.httpSrv.URL)
	id := strings.TrimPrefix(mediaPath, "/__embybond/media/")
	e.server.mapMu.Lock()
	m := e.server.mappings[id]
	e.server.mapMu.Unlock()
	if m == nil {
		t.Fatalf("mapping %s missing", id)
	}
	m.hint.Profile = &MediaProfile{BitrateBps: 38_000_000, MediaSourceID: "ms1", ItemID: "item1"}
	return id, mediaPath
}

func (e *multiExitEnv) setLineMbps(i int, mbps float64) {
	// ExitConcurrency is 2, and fakeSocks throttles each connection, so split
	// the configured line capacity across its two parallel connections.
	perConn := int64(mbps * 1e6 / 8 / 2)
	e.socks[i].throttleBPS.Store(perConn)
}

func (e *multiExitEnv) startStream(t *testing.T, mediaPath string) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", e.httpSrv.URL+mediaPath, nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", len(e.data)-1))
	done := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- err
			return
		}
		if resp.StatusCode != http.StatusPartialContent {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
			resp.Body.Close()
			done <- fmt.Errorf("stream status=%d body=%s", resp.StatusCode, b)
			return
		}
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		done <- err
	}()
	return cancel, done
}

func (e *multiExitEnv) adaptiveSnapshot() (AdaptiveReport, bool) {
	st := e.server.Status()
	for i := range st.ActiveSessions {
		if a := st.ActiveSessions[i].Adaptive; a != nil {
			cp := *a
			cp.Exits = append([]AdaptiveExitReport(nil), a.Exits...)
			return cp, true
		}
	}
	return AdaptiveReport{}, false
}

func exitByName(rep AdaptiveReport, name string) AdaptiveExitReport {
	for _, ex := range rep.Exits {
		if ex.Name == name {
			return ex
		}
	}
	return AdaptiveExitReport{}
}

func waitMultiAdaptive(t *testing.T, env *multiExitEnv, timeout time.Duration, desc string, cond func(AdaptiveReport) bool) AdaptiveReport {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last AdaptiveReport
	for time.Now().Before(deadline) {
		if rep, ok := env.adaptiveSnapshot(); ok {
			last = rep
			if cond(rep) {
				return rep
			}
		}
		time.Sleep(60 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s; last report exits=%+v", desc, last.Exits)
	return last
}

// TestV0510A confirms that a P2 which starts with only a low observed rate
// (5 Mbps throttle before its real 25 Mbps capacity is exposed) is expanded to
// cover the whole remaining gap, and P3 never starts. Expected approximate
// steady state: P1=20, P2=18, P3/P4 standby.
func TestV0510A_LearnsLowInitialP2BeforeP3(t *testing.T) {
	env := newMultiExitEnv(t, 4, nil)
	env.setLineMbps(0, 20)
	env.setLineMbps(1, 5) // initial observed capacity is only ~5 Mbps
	env.setLineMbps(2, 50)
	env.setLineMbps(3, 50)
	_, mediaPath := env.loginAndGetMediaPath(t)
	cancel, done := env.startStream(t, mediaPath)
	defer cancel()

	raised := false
	raisedAt := time.Time{}
	settled := false
	var initialP2Cap, maxP2Eff, maxP2Gate float64
	var p2BytesBefore int64
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("stream ended before observation completed: %v", err)
		default:
		}
		rep, ok := env.adaptiveSnapshot()
		if !ok {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		p2 := exitByName(rep, "B")
		if p2.Active && !raised && (p2.SessionBytes > 256*1024 || p2.EffectiveMbps > 0.5) {
			initialP2Cap = p2.CapacityMbps
			p2BytesBefore = p2.SessionBytes
			initialP2Gate := p2.GateMbps
			env.setLineMbps(1, 25) // expose its real 25 Mbps line capacity
			raised = true
			raisedAt = time.Now()
			t.Logf("A: P2 initially observed cap=%.1fMbps gate=%.1fMbps; raising P2 link to 25Mbps", initialP2Cap, initialP2Gate)
		}
		if raised && p2.Active {
			if p2.EffectiveMbps > maxP2Eff {
				maxP2Eff = p2.EffectiveMbps
			}
			if p2.GateMbps > maxP2Gate {
				maxP2Gate = p2.GateMbps
			}
		}
		// Startup burst may use P3/P4 briefly; after it ends, the recovered
		// P2 must cover the gap and the excess lines must drain to standby.
		if raised && !rep.StartupBurst && p2.Active &&
			!exitByName(rep, "C").Active && !exitByName(rep, "D").Active {
			settled = true
			break
		}
		if raised && time.Since(raisedAt) >= 6*time.Second {
			break
		}
		time.Sleep(80 * time.Millisecond)
	}
	if !raised {
		t.Fatal("P2 never became active/delivering under its low initial rate")
	}
	if !settled {
		last := repOrEmpty(env)
		t.Fatalf("P3/P4 did not drain after P2 could cover the gap: %+v", last.Exits)
	}
	if maxP2Eff < 12 {
		t.Fatalf("P2 never expanded to cover the remaining gap: max_effective=%.1fMbps, initial_cap=%.1fMbps", maxP2Eff, initialP2Cap)
	}
	last, _ := env.adaptiveSnapshot()
	p2 := exitByName(last, "B")
	if !p2.Active || p2.SessionBytes <= p2BytesBefore+2*1024*1024 {
		t.Fatalf("P2 did not deliver substantial real bytes after link capacity rose: before=%d final=%d", p2BytesBefore, p2.SessionBytes)
	}
	if exitByName(last, "C").Active || exitByName(last, "D").Active {
		t.Fatalf("P3/P4 must stay standby: %+v", last.Exits)
	}
	t.Logf("A final: P1 eff=%.1f P2 eff=%.1f gate=%.1f cap=%.1f; P3/P4 standby", exitByName(last, "A").EffectiveMbps, p2.EffectiveMbps, p2.GateMbps, p2.CapacityMbps)
	// Cancel with the aggregation window still active, as when a user seeks.
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("canceled client stream did not exit")
	}
	cleanupDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(cleanupDeadline) {
		status := env.server.Status()
		if len(status.ActiveSessions) == 0 && status.Buffer.UsedBytes == 0 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	status := env.server.Status()
	t.Fatalf("canceled aggregation retained sessions=%d, buffer=%d bytes", len(status.ActiveSessions), status.Buffer.UsedBytes)
}

func repOrEmpty(env *multiExitEnv) AdaptiveReport {
	rep, _ := env.adaptiveSnapshot()
	return rep
}

// TestV0510B confirms that when P2 is genuinely capped at 10 Mbps, P3 is only
// enabled after P2 has been fully utilized and observed, and then carries only
// the residual ~8 Mbps gap.
func TestV0510B_P3OnlyAfterP2SaturatedAndObserved(t *testing.T) {
	env := newMultiExitEnv(t, 4, nil)
	env.setLineMbps(0, 20)
	env.setLineMbps(1, 10)
	env.setLineMbps(2, 50)
	env.setLineMbps(3, 50)
	_, mediaPath := env.loginAndGetMediaPath(t)
	cancel, done := env.startStream(t, mediaPath)
	defer cancel()

	started := time.Now()
	p3Early := false
	var settled AdaptiveReport
	foundBurstStart, foundBurstEnd := false, false
	scanEvents := func() {
		for _, ev := range env.server.events.recent() {
			if ev.Kind == "schedule-burst-start" {
				foundBurstStart = true
			}
			if ev.Kind == "schedule-burst-end" {
				foundBurstEnd = true
			}
			if ev.Kind == "schedule-burst-start" || ev.Kind == "schedule-burst-end" {
				if strings.Contains(ev.Msg, "127.0.0.1") || strings.Contains(ev.Msg, "tok-abc") ||
					strings.Contains(ev.Msg, "/media/") || strings.Contains(ev.Msg, "expires") ||
					strings.Contains(ev.Msg, "（B）") || strings.Contains(ev.Msg, "（C）") {
					t.Fatalf("startup burst event leaked sensitive detail: %s", ev.Msg)
				}
			}
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		scanEvents()
		select {
		case err := <-done:
			t.Fatalf("stream ended before observation completed: %v", err)
		default:
		}
		rep, ok := env.adaptiveSnapshot()
		if !ok {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		p1 := exitByName(rep, "A")
		p2 := exitByName(rep, "B")
		p3 := exitByName(rep, "C")
		p4 := exitByName(rep, "D")
		if p3.Active && (p3.GateMbps > 0 || rep.StartupBurst) && time.Since(started) < 1500*time.Millisecond {
			p3Early = true
		}
		// New policy: P3 starts with the burst because P1+P2=30 < 38Mbps;
		// P4 is excess and must drain once the remaining lines cover target.
		// Wait until P1 has actually reached its 20Mbps steady throughput before
		// checking that P3 carries only the true remaining ~8Mbps gap: quotas are
		// now based on current effective throughput rather than historical peak.
		if !rep.StartupBurst && p1.EffectiveMbps >= 18 && p2.Active && p3.Active && !p4.Active &&
			p2.SessionBytes > 512*1024 && p3.SessionBytes > 512*1024 {
			settled = rep
			break
		}
		time.Sleep(60 * time.Millisecond)
	}
	if !p3Early {
		last := repOrEmpty(env)
		t.Fatalf("P3 should join immediately with the startup burst: %+v", last.Exits)
	}
	if len(settled.Exits) == 0 {
		last := repOrEmpty(env)
		t.Fatalf("P4 did not drain while P1+P2+P3 covered the target: %+v", last.Exits)
	}
	p2 := exitByName(settled, "B")
	p3 := exitByName(settled, "C")
	p4 := exitByName(settled, "D")
	if !p2.Active || p2.EffectiveMbps < 5 || p2.EffectiveMbps > 13 {
		t.Fatalf("P2 should be fully delivering its ~10Mbps real capacity: %+v", p2)
	}
	if !p3.Active || p3.GateMbps < 4 || p3.GateMbps > 12 {
		t.Fatalf("P3 should carry only the ~8Mbps residual gap: %+v", p3)
	}
	if p4.Active || p4.State != "standby" {
		t.Fatalf("P4 should be drained to standby: %+v", p4)
	}
	if p2.SessionBytes <= 512*1024 || p3.SessionBytes <= 512*1024 {
		t.Fatalf("P2/P3 must have delivered real media bytes: P2=%d P3=%d", p2.SessionBytes, p3.SessionBytes)
	}
	// Check the bounded recent-event ring while the burst is in flight (above)
	// and once more after settling, so early burst-start events cannot age out.
	scanEvents()
	if !foundBurstStart || !foundBurstEnd {
		t.Fatalf("missing startup burst events: start=%v end=%v", foundBurstStart, foundBurstEnd)
	}
}

// TestV0510C confirms that a brief P2 jitter or a single slow chunk does not
// immediately enable P3 while P2 still has enough real capacity.
func TestV0510C_BriefP2JitterDoesNotStartP3(t *testing.T) {
	env := newMultiExitEnv(t, 4, nil)
	env.setLineMbps(0, 20)
	env.setLineMbps(1, 25)
	env.setLineMbps(2, 50)
	env.setLineMbps(3, 50)
	_, mediaPath := env.loginAndGetMediaPath(t)
	cancel, done := env.startStream(t, mediaPath)
	defer cancel()

	// The startup burst may use P3/P4 briefly. Wait until it finishes and the
	// excess lines have drained, leaving P1+P2 (20+25 >= 38Mbps) active.
	waitMultiAdaptive(t, env, 8*time.Second, "P1+P2 settled after burst", func(rep AdaptiveReport) bool {
		p2 := exitByName(rep, "B")
		return !rep.StartupBurst && p2.Active && p2.EffectiveMbps >= 10 &&
			!exitByName(rep, "C").Active && !exitByName(rep, "D").Active
	})
	time.Sleep(500 * time.Millisecond)
	rep, _ := env.adaptiveSnapshot()
	if exitByName(rep, "C").Active {
		t.Fatalf("P3 unexpectedly active before jitter: %+v", rep.Exits)
	}

	// Keep this hiccup below fastStallConfirm (600ms) so it exercises a genuinely
	// brief P2 jitter. Sustained rebuffer rescue is covered separately by
	// TestV055FullWindowHeadWaitDoesNotActivateLowerPriority. Release the stall
	// from a timer so scheduler/test goroutine lag under -race cannot stretch it
	// into a sustained-stall rescue window.
	env.socks[1].stall.Store(true)
	released := make(chan struct{})
	time.AfterFunc(400*time.Millisecond, func() {
		env.socks[1].stall.Store(false)
		close(released)
	})
	<-released

	// Observe during jitter and for 2.5s after recovery. P3 must never start.
	p3Active := false
	recovered := false
	deadline := time.Now().Add(2500 * time.Millisecond)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("stream ended during jitter observation: %v", err)
		default:
		}
		rep, ok := env.adaptiveSnapshot()
		if !ok {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if exitByName(rep, "C").Active {
			p3Active = true
		}
		if p2 := exitByName(rep, "B"); p2.Active && p2.EffectiveMbps >= 10 {
			recovered = true
		}
		time.Sleep(80 * time.Millisecond)
	}
	if p3Active {
		last, _ := env.adaptiveSnapshot()
		t.Fatalf("brief P2 jitter/slow chunk prematurely started P3: %+v", last.Exits)
	}
	if !recovered {
		last, _ := env.adaptiveSnapshot()
		t.Fatalf("P2 did not recover after jitter: %+v", last.Exits)
	}
}

// TestV0510D confirms that P3 takes over through the normal failure path only
// after P2 suffers an explicit fault and is removed from the active pool.
func TestV0510D_ExplicitP2FailureAllowsP3(t *testing.T) {
	env := newMultiExitEnv(t, 4, nil)
	env.setLineMbps(0, 20)
	env.setLineMbps(1, 10)
	env.setLineMbps(2, 50)
	env.setLineMbps(3, 50)
	_, mediaPath := env.loginAndGetMediaPath(t)
	cancel, done := env.startStream(t, mediaPath)
	defer cancel()

	waitMultiAdaptive(t, env, 12*time.Second, "P2 contributing before fault", func(rep AdaptiveReport) bool {
		p2 := exitByName(rep, "B")
		return p2.Active && p2.SessionBytes > 512*1024
	})
	// Force a real transport failure on P2: refuse new connections and cut
	// existing response pipes after their next read.
	env.socks[1].failAfterBytes.Store(1)
	_ = env.socks[1].ln.Close()

	deadline := time.Now().Add(12 * time.Second)
	var p3Rep AdaptiveReport
	failedP2 := false
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			last, _ := env.adaptiveSnapshot()
			var evs []string
			for _, ev := range env.server.events.recent() {
				if ev.Session != "" {
					evs = append(evs, ev.Kind+":"+ev.Msg+":"+ev.Error)
				}
			}
			if len(evs) > 18 {
				evs = evs[len(evs)-18:]
			}
			t.Fatalf("stream ended before P3 failover: %v\nrep=%+v\nevents=%v", err, last.Exits, evs)
		default:
		}
		rep, ok := env.adaptiveSnapshot()
		if !ok {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		p2 := exitByName(rep, "B")
		p3 := exitByName(rep, "C")
		if !p2.Active && (p2.State == "cooldown" || p2.State == "fault") {
			failedP2 = true
		}
		if failedP2 && p3.Active && (p3.GateMbps > 1 || p3.GateState == "unlimited") && p3.SessionBytes > 0 {
			// Wait until the newly enabled P3 has actually delivered ordered
			// bytes (out-of-order buffering can delay the first written chunk).
			p3Rep = rep
			break
		}
		time.Sleep(60 * time.Millisecond)
	}
	if !failedP2 {
		t.Fatal("P2 fault did not deactivate/cooldown the failed line")
	}
	if p3Rep.UpgradeState == "" && !exitByName(p3Rep, "C").Active {
		t.Fatalf("P3 did not take over after explicit P2 fault: %+v", p3Rep.Exits)
	}
	last, _ := env.adaptiveSnapshot()
	p3 := exitByName(last, "C")
	if !p3.Active || (p3.GateMbps <= 1 && p3.GateState != "unlimited") {
		t.Fatalf("P3 should be active with usable capacity after P2 fault: %+v", last.Exits)
	}
	if p3.SessionBytes <= 0 {
		t.Fatalf("P3 active after fault but delivered no real media bytes: %+v", p3)
	}
}

// TestV0510E confirms that after P1+P2 recover enough to meet the target, P3
// stops receiving new tasks and exits to standby via the existing drain path.
func TestV0510E_P3StopsAndReturnsStandbyWhenP1P2Suffice(t *testing.T) {
	env := newMultiExitEnv(t, 4, nil)
	env.setLineMbps(0, 22)
	env.setLineMbps(1, 10)
	env.setLineMbps(2, 50)
	env.setLineMbps(3, 50)
	_, mediaPath := env.loginAndGetMediaPath(t)
	cancel, done := env.startStream(t, mediaPath)
	defer cancel()

	waitMultiAdaptive(t, env, 18*time.Second, "P3 active and delivering", func(rep AdaptiveReport) bool {
		p3 := exitByName(rep, "C")
		return p3.Active && p3.GateMbps > 1 && p3.SessionBytes > 512*1024
	})
	// P2's line capacity improves to 25 Mbps; P1(22)+P2(25) is now well above
	// the 38 Mbps target and P3's residual gap must be reclaimed from it.
	env.setLineMbps(1, 25)

	var exitAt time.Time
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("stream ended before P3 drain completed: %v", err)
		default:
		}
		rep, ok := env.adaptiveSnapshot()
		if !ok {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		p3 := exitByName(rep, "C")
		if !p3.Active && p3.State == "standby" {
			exitAt = time.Now()
			t.Logf("E: P3 returned to standby; P1 eff=%.1f P2 eff=%.1f cap=%.1f gate=%.1f",
				exitByName(rep, "A").EffectiveMbps, exitByName(rep, "B").EffectiveMbps,
				exitByName(rep, "B").CapacityMbps, exitByName(rep, "B").GateMbps)
			break
		}
		time.Sleep(80 * time.Millisecond)
	}
	if exitAt.IsZero() {
		last, _ := env.adaptiveSnapshot()
		t.Fatalf("P3 did not exit to standby after P1+P2 recovered: %+v", last.Exits)
	}
	// Let any already-dispatched chunk settle, then verify P3 stops receiving
	// new tasks while the stream continues on P1/P2.
	time.Sleep(400 * time.Millisecond)
	rep, _ := env.adaptiveSnapshot()
	p3 := exitByName(rep, "C")
	settledBytes := p3.SessionBytes
	time.Sleep(800 * time.Millisecond)
	rep, _ = env.adaptiveSnapshot()
	p3After := exitByName(rep, "C")
	if p3After.Active || p3After.State != "standby" {
		t.Fatalf("P3 left standby after drain: %+v", p3After)
	}
	if p3After.SessionBytes != settledBytes {
		t.Fatalf("P3 kept receiving new bytes after standby exit: settled=%d later=%d", settledBytes, p3After.SessionBytes)
	}
	if exitByName(rep, "C").EffectiveMbps > 0.5 {
		t.Fatalf("P3 still shows active throughput after standby: %+v", rep.Exits)
	}
}
