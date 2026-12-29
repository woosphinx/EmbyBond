package proxy

import (
	"encoding/json"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"embybond/internal/config"
)

func v121Scheduler() *adaptiveScheduler {
	cfg := config.Default()
	cfg.SafetyFactor = 3.0
	cfg.MaxTargetMbps = 0
	return &adaptiveScheduler{cfg: cfg, dynTier: -1}
}

func v121Feedback(bitrate, fwd, high int64) CacheFeedback {
	return CacheFeedback{
		SessionID:                 "cache-sess-1",
		ContiguousForwardBytes:    fwd,
		CacheCapacityBytes:        high + 16<<20,
		ForwardHighWatermarkBytes: high,
		ForwardLowWatermarkBytes:  high * 3 / 4,
		PlaybackActive:            true,
	}
}

func TestV121DynamicTiersReachableAt256MiB(t *testing.T) {
	const high = int64(220 << 20) // realistic forward high watermark inside a 256 MiB cache
	cases := []struct {
		bitrate float64
		tiers   []float64
	}{
		{10, []float64{3.0, 2.0, 1.5, 1.2}},
		{25, []float64{3.0, 2.0, 1.5, 1.2}},
		{50, []float64{3.0, 2.0, 1.5, 1.2}},
		{80, []float64{3.0, 2.0, 1.5, 1.2}},
	}
	for _, tc := range cases {
		sc := v121Scheduler()
		target := &TargetInfo{BitrateMbps: tc.bitrate, BitrateSource: BitrateSourceMediaMeta, BitrateConfidence: 0.9}
		consumption := tc.bitrate
		maxProt := float64(high) * 8 / (consumption * 1e6)
		scale := maxProt * 0.90 / (60 * 1.15)
		if scale > 1 {
			scale = 1
		}
		now := time.Unix(1000, 0)
		// Start in tier 0: below the first boundary.
		fwd0 := int64((5.0 * scale) * consumption * 1e6 / 8)
		sc.applyCacheWatermarkTargetLocked(now, target, 1.0, v121Feedback(int64(tc.bitrate), fwd0, high), true, "")
		if sc.dynTier != 0 || math.Abs(target.TargetMbps-consumption*3.0) > 0.01 {
			t.Fatalf("bitrate %.0f tier0 got tier=%d target=%.3f", tc.bitrate, sc.dynTier, target.TargetMbps)
		}
		// Every boundary must be reachable, including tier 3 under the real high watermark.
		steps := []struct{ fwdSec, wantTier float64 }{
			{20 * scale, 1},
			{40 * scale, 2},
			{0, 3}, // use the real high watermark directly
		}
		for i, step := range steps {
			fwd := int64(step.fwdSec * consumption * 1e6 / 8)
			if step.wantTier == 3 {
				fwd = high
			}
			fb := v121Feedback(int64(tc.bitrate), fwd, high)
			// First observation arms the 15s sustained-lowering hysteresis; the
			// second evaluation 16s later commits the lower tier.
			sc.applyCacheWatermarkTargetLocked(now, target, 1.0, fb, true, "")
			now = now.Add(16 * time.Second)
			sc.applyCacheWatermarkTargetLocked(now, target, 1.0, fb, true, "")
			if sc.dynTier != int(step.wantTier) {
				t.Fatalf("bitrate %.0f step %d reachable tier=%v got tier=%d (maxProt=%.2f scale=%.4f prot=%.2f)", tc.bitrate, i, step.wantTier, sc.dynTier, maxProt, scale, sc.dynProtectionSec)
			}
			wantMult := []float64{3.0, 2.0, 1.5, 1.2}[int(step.wantTier)]
			if math.Abs(sc.dynMultiplier-wantMult) > 0.05 {
				t.Fatalf("bitrate %.0f tier %v mult got %.2f want %.2f", tc.bitrate, step.wantTier, sc.dynMultiplier, wantMult)
			}
			if math.Abs(target.TargetMbps-consumption*wantMult) > 0.05 {
				t.Fatalf("bitrate %.0f target got %.3f want %.3f", tc.bitrate, target.TargetMbps, consumption*wantMult)
			}
		}
		if !sc.dynCacheFull {
			t.Fatalf("bitrate %.0f: cache at real high watermark must be marked full", tc.bitrate)
		}
		if sc.dynHighBytes != high {
			t.Fatalf("high watermark exported got %d want %d", sc.dynHighBytes, high)
		}
	}
}

func TestV121PlaybackRateAndMaxTarget(t *testing.T) {
	const high = int64(220 << 20)
	for _, rate := range []float64{1.0, 1.5, 2.0} {
		sc := v121Scheduler()
		target := &TargetInfo{BitrateMbps: 20, BitrateSource: BitrateSourceMediaMeta, BitrateConfidence: 0.9}
		fwd := int64(float64(high) * 0.25)
		sc.applyCacheWatermarkTargetLocked(time.Unix(50, 0), target, rate, v121Feedback(20, fwd, high), true, "")
		wantConsumption := 20 * rate
		wantProt := float64(fwd) * 8 / (wantConsumption * 1e6)
		if math.Abs(sc.dynProtectionSec-wantProt) > 1e-6 {
			t.Fatalf("rate %.1f protection got %.4f want %.4f", rate, sc.dynProtectionSec, wantProt)
		}
		if math.Abs(sc.dynConsumptionMbps-wantConsumption) > 1e-6 {
			t.Fatalf("rate %.1f consumption got %.3f want %.3f", rate, sc.dynConsumptionMbps, wantConsumption)
		}
		if math.Abs(target.TargetMbps-wantConsumption*sc.dynMultiplier) > 1e-6 {
			t.Fatalf("rate %.1f target got %.3f want %.3f", rate, target.TargetMbps, wantConsumption*sc.dynMultiplier)
		}
		if target.PlaybackRate != rate {
			t.Fatalf("rate %.1f target.PlaybackRate got %.2f", rate, target.PlaybackRate)
		}
	}
	sc := v121Scheduler()
	sc.cfg.MaxTargetMbps = 25
	target := &TargetInfo{BitrateMbps: 20, BitrateSource: BitrateSourceMediaMeta, BitrateConfidence: 0.9}
	sc.applyCacheWatermarkTargetLocked(time.Unix(60, 0), target, 2.0, v121Feedback(20, int64(float64(high)*0.1), high), true, "")
	if target.TargetMbps != 25 {
		t.Fatalf("max target cap failed: got %.2f want 25", target.TargetMbps)
	}
	if sc.dynMultiplier != 3.0 {
		t.Fatalf("selected multiplier should remain 3.0x under max cap, got %.2f", sc.dynMultiplier)
	}
}

func TestV121CacheFullUsesHighWatermark(t *testing.T) {
	const high = int64(100 << 20)
	sc := v121Scheduler()
	target := &TargetInfo{BitrateMbps: 10, BitrateSource: BitrateSourceMediaMeta, BitrateConfidence: 0.9}
	sc.applyCacheWatermarkTargetLocked(time.Unix(70, 0), target, 1.0, v121Feedback(10, high*80/100, high), true, "")
	if sc.dynCacheFull {
		t.Fatalf("80%% of forward high watermark must not be treated as full")
	}
	sc.applyCacheWatermarkTargetLocked(time.Unix(72, 0), target, 1.0, v121Feedback(10, high, high), true, "")
	if !sc.dynCacheFull {
		t.Fatalf("reaching real forward high watermark must be treated as full")
	}
	// Invalid feedback must restore independent scheduling and clear dynamic target state.
	sc.applyCacheWatermarkTargetLocked(time.Unix(74, 0), target, 1.0, CacheFeedback{}, false, "stale")
	if sc.dynFeedbackValid || sc.dynMultiplier != 0 || sc.dynTier != -1 {
		t.Fatalf("invalid feedback did not restore independent scheduling: %+v", sc)
	}
}

func v121TestMapping(rawURL string, total int64, etag, lm string, samples [][32]byte) *mapping {
	u, _ := url.Parse(rawURL)
	return &mapping{
		id:             "map-1",
		baseURL:        u,
		curURL:         u,
		meta:           &mediaMeta{total: total, etag: etag, lastModified: lm, baseSamples: samples},
		verifiedExits:  map[string]time.Time{},
		verifyResults:  map[string]verifyOutcome{},
		verifyFeatures: map[string]string{},
		lazyVerify:     true,
	}
}

func TestV121VerificationKeySafetyAndGeneration(t *testing.T) {
	sampleA := [][32]byte{{1, 2, 3}}
	sampleB := [][32]byte{{9, 9, 9}}
	m1 := v121TestMapping("https://CDN.Example.com:8443/Media/Movie.mkv?token=secret1", 1000000, `"strong-1"`, "", sampleA)
	m2 := v121TestMapping("https://cdn.example.com:8443/Media/Movie.mkv?token=secret2", 1000000, `"strong-1"`, "", sampleA)
	m3 := v121TestMapping("https://cdn.example.com:8443/media/movie.mkv", 1000000, `"strong-1"`, "", sampleA)
	m4 := v121TestMapping("https://cdn.example.com:8443/Media/Movie.mkv", 1000001, `"strong-1"`, "", sampleA)
	core1 := verifyEntityCore(m1, 1000000)
	if core1 == "" || core1 != verifyEntityCore(m2, 1000000) {
		t.Fatalf("same origin/path/total with different token query should share entity core")
	}
	if core1 == verifyEntityCore(m3, 1000000) {
		t.Fatalf("case-sensitive media path must be part of entity identity")
	}
	if core1 == verifyEntityCore(m4, 1000001) {
		t.Fatalf("total length must be part of entity identity")
	}
	if verifyEntityCore(m1, 1000000) == verifyEntityCore(v121TestMapping("https://other.example.com:8443/Media/Movie.mkv", 1000000, "", "", nil), 1000000) {
		t.Fatalf("origin identity must be part of entity core")
	}
	// Strong ETag is reliable; weak ETag or Last-Modified alone is not.
	strongFeat := verifyFeatureKey(&mediaMeta{total: 100, etag: `"v1"`}, "core")
	if strongFeat == "" {
		t.Fatalf("strong ETag must produce a feature key")
	}
	weakMeta := &mediaMeta{total: 100, etag: `W/"v1"`, lastModified: "Mon, 01 Jan 2026 00:00:00 GMT"}
	if verifyFeatureKey(weakMeta, "core") != "" {
		t.Fatalf("weak ETag/Last-Modified alone must not be reliable entity features")
	}
	if verifyFeatureKey(&mediaMeta{total: 100, baseSamples: sampleA}, "core") == "" {
		t.Fatalf("sampled content hashes must produce feature key when no strong ETag exists")
	}
	mWeak := v121TestMapping("https://cdn.example.com/a.mkv", 100, `W/"weak"`, "", sampleA)
	metaWeak := &mediaMeta{total: 100, etag: `W/"weak"`, baseSamples: sampleB}
	if key := verifySamplesKeyFor(mWeak, metaWeak); key != "" {
		t.Fatalf("weak ETag must not allow cross-mapping sample reuse: got key %q", key)
	}
	if k1, k2 := verifySamplesKeyFor(m1, m1.meta), verifySamplesKeyFor(m2, m2.meta); k1 == "" || k1 != k2 {
		t.Fatalf("strong ETag should allow same-entity cross-mapping sample reuse: %q vs %q", k1, k2)
	}
	if k1, k3 := verifySamplesKeyFor(m1, m1.meta), verifySamplesKeyFor(m1, &mediaMeta{total: 1000000, etag: `"strong-2"`}); k1 == k3 {
		t.Fatalf("different strong ETag must not reuse sample cache key")
	}

	s := &Server{verifyCache: newVerifyResultCache(), mappings: map[string]*mapping{"m": m1}}
	s.currentVerificationGeneration.Store(1)
	e := &Exit{Name: "P2", Priority: 2, Enabled: true}
	key1 := s.verifyCacheKeyFor(m1, m1.meta, e)
	now := time.Now()
	s.verifyCache.put(key1, verifyOutcome{ok: true, at: now, featureKey: verifyFeatureKey(m1.meta, core1), generation: 1}, now)
	// Old-generation result must not be written after invalidation.
	s.invalidateVerifications()
	if s.currentVerificationGeneration.Load() != 2 {
		t.Fatalf("invalidateVerifications must bump generation, got %d", s.currentVerificationGeneration.Load())
	}
	if _, ok := s.verifyCache.get(key1, time.Now()); ok {
		t.Fatalf("invalidateVerifications must clear verification cache")
	}
	key2 := s.verifyCacheKeyFor(m1, m1.meta, e)
	if key1 == key2 {
		t.Fatalf("verification cache key must change with line-binding generation")
	}
	m1.verifiedExits = map[string]time.Time{}
	m1.verifyFeatures = map[string]string{}
	m1.verifyResults = map[string]verifyOutcome{}
	s.markExitVerifiedGen(m1, e, now, "", 1, "old-feature")
	if _, ok := m1.verifiedExits[e.Name]; ok {
		t.Fatalf("old-generation verification must not write verifiedExits")
	}
	s.markExitVerifiedGen(m1, e, now, "", 2, "new-feature")
	if _, ok := m1.verifiedExits[e.Name]; !ok {
		t.Fatalf("current-generation verification should write verifiedExits")
	}
	// Scheduler-level generation check must reject stale verification and its grace window.
	se := &schedExit{e: e, active: true, verified: true, verifiedAt: now, verifiedTotal: m1.meta.total, verifiedETag: m1.meta.etag, verifiedGeneration: 1, verifyActive: true}
	sc := &adaptiveScheduler{s: s, m: m1, cfg: config.Default(), order: []*schedExit{se}}
	if sc.canUseExitLocked(se, now) {
		t.Fatalf("old scheduler verification generation must not authorize new chunk requests")
	}
	se.verifiedGeneration = 2
	m1.verifyResults[e.Name] = verifyOutcome{ok: true, at: now, featureKey: verifyFeatureKey(m1.meta, core1), generation: 2}
	m1.verifyFeatures[e.Name] = verifyFeatureKey(m1.meta, core1)
	if !sc.canUseExitLocked(se, now) {
		t.Fatalf("current-generation verification should be accepted")
	}
}

func v121Summary(id, mediaKey string, now time.Time) SessionSummary {
	return SessionSummary{
		ID: id, MediaSessionID: "msid-1", ItemID: "item-42", MediaKey: mediaKey,
		StartedAt: now.Add(-30 * time.Second).UTC().Format(time.RFC3339), DurationMS: 30000, TTFBMS: 1200,
		DeliveredBytes: 8 << 20, UpstreamBytes: 10 << 20, RequestedBytes: 8 << 20, Total: 100 << 20,
		ChunksTotal: 8, ChunksOK: 8, Retries: 1, RescueCount: 2, Status: "ok",
		Exits: map[string]*exitTrace{"P1": {DeliveredBytes: 6 << 20, UpstreamBytes: 7 << 20}, "P2": {DeliveredBytes: 2 << 20, UpstreamBytes: 3 << 20}},
		Adaptive: &AdaptiveReport{
			BitrateMbps: 20, BitrateSource: BitrateSourceMediaMeta, BitrateConfidence: 0.9,
			CacheFeedbackSamples: 10, CacheFeedbackValidSamples: 8, CacheProtectionAvgSec: 24.5, CacheProtectionMinSec: 8.0,
			CacheFeedbackValidRatio: 0.8, CacheMultiplierChanges: 2, CacheStarvationCount: 1, CacheReconnectCount: 1,
			CacheSessionID: "cache-1", CacheForwardHighWatermarkBytes: 200 << 20,
		},
	}
}

func TestV121PlaybackHistoryPersistenceAndBounds(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history", "playback-history.json")
	st := newPlaybackHistoryStore(path)
	now := time.Unix(2000, 0)
	st.now = func() time.Time { return now }
	srv := &Server{exits: []*Exit{{Name: "P1", Priority: 1}, {Name: "P2", Priority: 2}}}
	// Tiny probe summaries must be ignored.
	probe := SessionSummary{ID: "probe", DeliveredBytes: 1, RequestedBytes: 1, Total: 1, Range: "bytes=0-0", Status: "ok"}
	st.record(srv, probe)
	if got := st.snapshot(); len(got.Records) != 0 {
		t.Fatalf("probe session must not be recorded, got %d", len(got.Records))
	}
	// Same film cache continuation within 5 minutes is grouped into one summary.
	st.record(srv, v121Summary("sess-1", "film-key-1", now))
	now = now.Add(45 * time.Second)
	st.record(srv, v121Summary("sess-2", "film-key-1", now))
	got := st.snapshot()
	if len(got.Records) != 1 {
		t.Fatalf("same media continuation should merge, got %d records", len(got.Records))
	}
	rec := got.Records[0]
	if rec.SessionCount != 2 {
		t.Fatalf("session_count got %d want 2", rec.SessionCount)
	}
	if rec.TransferDurationMS != 2*(30000-1200) || rec.UpstreamBytes != 2*(10<<20) {
		t.Fatalf("merged duration/upstream mismatch: %+v", rec)
	}
	if len(rec.ExitDelivered) != 2 || rec.ExitDelivered[0].DeliveredBytes != 12<<20 || math.Abs(rec.ExitDelivered[0].Ratio-0.75) > 0.001 {
		t.Fatalf("merged per-line delivery mismatch: %+v", rec.ExitDelivered)
	}
	if rec.CacheProtectionAvgSec == nil || *rec.CacheProtectionAvgSec != 24.5 || rec.CacheFeedbackValidSamples != 16 || rec.CacheFeedbackSamples != 20 {
		t.Fatalf("merged cache protection metrics mismatch: %+v", rec)
	}
	if rec.CacheStarvationWaits == nil || *rec.CacheStarvationWaits != 1 {
		t.Fatalf("same cache session counters should take max not double count: %v", rec.CacheStarvationWaits)
	}
	if rec.CacheMultiplierChanges == nil || *rec.CacheMultiplierChanges != 4 || rec.ChunkRescueCount != 4 {
		t.Fatalf("merged multiplier/rescue counts mismatch: %+v", rec)
	}
	// Unknown metrics must remain null (unknown), never fabricated.
	noAdaptive := v121Summary("sess-3", "film-key-2", now)
	noAdaptive.Adaptive = nil
	noAdaptive.Exits = nil
	now = now.Add(time.Minute)
	st.record(srv, noAdaptive)
	got = st.snapshot()
	if len(got.Records) != 2 {
		t.Fatalf("different media should append, got %d", len(got.Records))
	}
	unknown := got.Records[1]
	if unknown.MediaBitrateMbps != nil || unknown.CacheProtectionAvgSec != nil || unknown.CacheStarvationWaits != nil || unknown.CacheFeedbackValidRatio != nil {
		t.Fatalf("unavailable metrics must be null, got %+v", unknown)
	}
	// Bounded to 20 records and <=2 MiB; sanitized file must not contain URLs/tokens.
	for i := 0; i < 24; i++ {
		now = now.Add(time.Minute)
		st.record(srv, v121Summary("extra-"+string(rune('a'+i)), "key-"+string(rune('a'+i)), now))
	}
	st2 := newPlaybackHistoryStore(path)
	reloaded := st2.snapshot()
	if len(reloaded.Records) != 20 {
		t.Fatalf("history must retain at most 20 records, got %d", len(reloaded.Records))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("history file missing: %v", err)
	}
	if len(raw) > 2<<20 {
		t.Fatalf("history file exceeds 2 MiB: %d", len(raw))
	}
	var parsed PlaybackHistoryFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("history file invalid json: %v", err)
	}
	low := strings.ToLower(string(raw))
	for _, forbidden := range []string{"http://", "https://", "token", "cookie", "password"} {
		if strings.Contains(low, forbidden) {
			t.Fatalf("history file must not contain %q", forbidden)
		}
	}
}
