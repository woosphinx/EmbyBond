package proxy

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"embybond/internal/config"
)

type AdaptiveExitReport struct {
	Name               string  `json:"name"`
	ID                 string  `json:"id,omitempty"`
	Priority           int     `json:"priority"`
	Active             bool    `json:"active"`
	State              string  `json:"state"` // working | standby | disabled | cooldown | fault
	InFlight           int     `json:"in_flight"`
	GateMbps           float64 `json:"gate_mbps,omitempty"`
	GateState          string  `json:"gate_state,omitempty"` // unlimited|limited|zero|draining|standby
	CapacityMbps       float64 `json:"capacity_mbps,omitempty"`
	CapacityConfidence float64 `json:"capacity_confidence,omitempty"`
	SessionBytes       int64   `json:"session_bytes,omitempty"`
	EffectiveMbps      float64 `json:"effective_mbps"`
	Reason             string  `json:"reason,omitempty"`
	// Per-exit validation / no-benefit cooldown state (v0.5.2).
	LastValidationTime time.Time `json:"last_validation_time,omitempty"`
	ValidationResult   string    `json:"validation_result,omitempty"` // passed|no_benefit|fault|canceled
	NoBenefitUntil     time.Time `json:"no_benefit_until,omitempty"`
	NoBenefitCount     int       `json:"no_benefit_count,omitempty"`
	LastValidationGain float64   `json:"last_validation_gain,omitempty"`
	Verified           bool      `json:"verified,omitempty"`
	// v0.5.10 quota/capacity learning diagnostics.
	QuotaLimited      bool   `json:"quota_limited,omitempty"`
	CapacityLearning  bool   `json:"capacity_learning,omitempty"`
	CapacityConfirmed bool   `json:"capacity_confirmed,omitempty"`
	SaturationState   string `json:"saturation_state,omitempty"`
	SaturationAgeMS   int64  `json:"saturation_age_ms,omitempty"`
}

// AdaptiveReport is the per-session, sanitized explanation of scheduling
// decisions. It distinguishes:
//   - DeliveredMbps: actual ordered bytes written to the client (recent 3s);
//   - EffectiveMbps: sum of per-exit measured upstream chunk throughput in the
//     recent window (a capacity estimate / upper bound, never proof of playback
//     delivery);
//   - TargetMbps: the derived target. Unknown-bitrate smart sessions carry a
//     non-mandatory reference and learn demand from real playback signals.
type AdaptiveReport struct {
	Mode                   string  `json:"mode"`
	AllocationMode         string  `json:"allocation_mode"`
	TargetMbps             float64 `json:"target_mbps"`
	TargetSource           string  `json:"target_source"`
	TargetMandatory        bool    `json:"target_mandatory"`
	TargetStatus           string  `json:"target_status"`
	TargetMet              bool    `json:"target_met"`
	BitrateMbps            float64 `json:"bitrate_mbps,omitempty"`
	BitrateSource          string  `json:"bitrate_source"`
	BitrateConfidence      float64 `json:"bitrate_confidence,omitempty"`
	BitrateConfidenceLevel string  `json:"bitrate_confidence_level,omitempty"`
	LearningSamples        int     `json:"learning_samples,omitempty"`
	LearningWindowSec      float64 `json:"learning_window_sec,omitempty"`
	LearningMediaSec       float64 `json:"learning_media_sec,omitempty"`
	LearningNote           string  `json:"learning_note,omitempty"`
	MediaSourceKind        string  `json:"media_source_kind,omitempty"`
	MediaSourceID          string  `json:"media_source_id,omitempty"`
	ItemID                 string  `json:"item_id,omitempty"`
	PlaybackRate           float64 `json:"playback_rate,omitempty"`
	RangeTotalBytes        int64   `json:"range_total_bytes,omitempty"`
	DurationSeconds        int64   `json:"duration_seconds,omitempty"`
	DurationSource         string  `json:"duration_source,omitempty"`
	ProgressAdvancing      bool    `json:"progress_advancing,omitempty"`
	// EffectiveMbps is the sum of measured per-exit upstream throughput samples.
	EffectiveMbps float64 `json:"effective_mbps"`
	// DeliveredMbps is ordered delivery to the client over the recent 3s window.
	DeliveredMbps        float64 `json:"delivered_mbps"`
	DeliveredWindowSec   float64 `json:"delivered_window_sec"`
	DeliveredAverageMbps float64 `json:"delivered_average_mbps,omitempty"`
	HeadWaitRatio        float64 `json:"head_wait_ratio,omitempty"`
	BackpressureRatio    float64 `json:"backpressure_ratio,omitempty"`
	BufferedBytes        int64   `json:"buffered_bytes,omitempty"`
	DemandState          string  `json:"demand_state"`            // startup|demand|backpressure|paused|cached|local_resource
	SupplyState          string  `json:"supply_state"`            // sufficient|shortage|observing|no_demand|local_limited
	ProgressState        string  `json:"progress_state"`          // ok|paused|missing
	DemandDetail         string  `json:"demand_detail,omitempty"` // startup_buffer|normal_playback|seek_buffer|probable_stall|paused|backpressure|no_progress|network_fault|cached|local_resource
	DynamicHeadroomMbps  float64 `json:"dynamic_headroom_mbps,omitempty"`
	GateTargetMbps       float64 `json:"gate_target_mbps,omitempty"`
	UpgradeState         string  `json:"upgrade_state,omitempty"` // idle|waiting|validating|drain_probe|cooldown|startup_burst
	StartupBurst         bool    `json:"startup_burst,omitempty"`
	ValidationExit       string  `json:"validation_exit,omitempty"`
	Backpressure         bool    `json:"backpressure"`
	LocalResourceLimited bool    `json:"local_resource_limited"`
	// v0.5.19 cache-watermark-aware dynamic target diagnostics.
	TargetReason       string  `json:"target_reason,omitempty"`
	CacheFeedbackValid bool    `json:"cache_feedback_valid"`
	CacheFeedbackNote  string  `json:"cache_feedback_note,omitempty"`
	CacheProtectionSec float64 `json:"cache_protection_sec,omitempty"`
	CacheMultiplier    float64 `json:"cache_multiplier,omitempty"`
	CacheFull          bool    `json:"cache_full,omitempty"`
	// v0.5.20: consumption/target basis and bounded session diagnostics.
	ConsumptionMbps                float64              `json:"consumption_mbps,omitempty"`
	CacheFeedbackSamples           int                  `json:"cache_feedback_samples,omitempty"`
	CacheFeedbackValidSamples      int                  `json:"cache_feedback_valid_samples,omitempty"`
	CacheProtectionAvgSec          float64              `json:"cache_protection_avg_sec,omitempty"`
	CacheProtectionMinSec          float64              `json:"cache_protection_min_sec,omitempty"`
	CacheFeedbackValidRatio        float64              `json:"cache_feedback_valid_ratio,omitempty"`
	CacheMultiplierChanges         int                  `json:"cache_multiplier_changes,omitempty"`
	CacheStarvationCount           int64                `json:"cache_starvation_count,omitempty"`
	CacheReconnectCount            int64                `json:"cache_reconnect_count,omitempty"`
	CacheForwardHighWatermarkBytes int64                `json:"cache_forward_high_watermark_bytes,omitempty"`
	CacheForwardLowWatermarkBytes  int64                `json:"cache_forward_low_watermark_bytes,omitempty"`
	CacheSessionID                 string               `json:"cache_session_id,omitempty"`
	CacheFeedbackSource            string               `json:"cache_feedback_source,omitempty"`
	CacheTier                      int                  `json:"cache_tier,omitempty"`
	CacheShiftKind                 string               `json:"cache_shift_kind,omitempty"`
	CacheShiftReason               string               `json:"cache_shift_reason,omitempty"`
	Reason                         string               `json:"reason"`
	Exits                          []AdaptiveExitReport `json:"exits"`
}

type rateGate struct {
	mu           sync.Mutex
	rate         float64 // bytes/sec
	tokens       float64
	last         time.Time
	burst        float64
	unlimited    bool
	lastBlocked  time.Time
	lastOverflow time.Time // last refill that hit the burst ceiling
}

func (g *rateGate) setUnlimited(v bool, now time.Time) {
	g.mu.Lock()
	g.unlimited = v
	g.mu.Unlock()
}

func (g *rateGate) setRate(bytesPerSec float64, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.last.IsZero() {
		g.last = now
	}
	g.refillLocked(now)
	oldRate := g.rate
	g.rate = bytesPerSec
	// When quota drops, discard stale surplus so old tokens cannot fund an
	// extra chunk beyond the new allowance. Small residual tokens remain for
	// intermittent small-gap chunk pickup.
	if oldRate > 0 && bytesPerSec < oldRate*0.8 {
		keep := g.burst * 0.25
		if g.tokens > keep {
			g.tokens = keep
		}
	}
	if g.tokens > g.burst {
		g.tokens = g.burst
	}
}

// resetForGap clears stale tokens/rate when an exit becomes active again or
// enters a drain probe.
func (g *rateGate) resetForGap(now time.Time, unlimited bool, bytesPerSec float64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.unlimited = unlimited
	g.rate = bytesPerSec
	g.tokens = 0
	g.lastBlocked = time.Time{}
	g.lastOverflow = time.Time{}
	g.last = now
	if g.burst <= 0 {
		g.burst = 1
	}
}

func (g *rateGate) refillLocked(now time.Time) {
	if g.last.IsZero() {
		g.last = now
		return
	}
	dt := now.Sub(g.last).Seconds()
	if dt <= 0 {
		return
	}
	g.last = now
	if g.rate > 0 {
		before := g.tokens
		g.tokens += g.rate * dt
		if g.tokens > g.burst {
			g.tokens = g.burst
			if before < g.burst-0.5 {
				g.lastOverflow = now
			}
		}
	}
}

// overflowedWithin reports whether the bucket hit its burst ceiling recently.
// A line whose real capacity is below its quota periodically lets the bucket
// fill between completions; a genuinely quota-starved line drains tokens at
// the gate rate and never reaches the ceiling.
func (g *rateGate) overflowedWithin(now time.Time, window time.Duration) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.lastOverflow.IsZero() && now.Sub(g.lastOverflow) <= window
}

// prime grants a bounded initial token allowance (normally one chunk) so a
// newly activated optional line can claim a real task immediately instead of
// waiting for the token bucket to accumulate a full chunk at a low quota.
func (g *rateGate) prime(now time.Time, bytes float64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.last.IsZero() {
		g.last = now
	}
	g.refillLocked(now)
	if g.burst <= 0 {
		g.burst = bytes
	}
	if bytes > g.burst {
		bytes = g.burst
	}
	if g.tokens < bytes {
		g.tokens = bytes
	}
}

// tryReserve takes n bytes of token budget without blocking. The returned
// duration is the estimated wait until enough tokens would accumulate.
func (g *rateGate) tryReserve(n float64, now time.Time) (bool, time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.unlimited {
		return true, 0
	}
	if g.rate <= 0 {
		g.lastBlocked = now
		return false, 30 * time.Millisecond
	}
	g.refillLocked(now)
	if g.tokens+0.5 >= n {
		g.tokens -= n
		return true, 0
	}
	g.lastBlocked = now
	missing := n - g.tokens
	wait := time.Duration(missing / g.rate * float64(time.Second))
	if wait < 5*time.Millisecond {
		wait = 5 * time.Millisecond
	}
	if wait > 200*time.Millisecond {
		wait = 200 * time.Millisecond
	}
	return false, wait
}

// constrained reports whether this token bucket is currently limiting the
// exit's task admission. Unlike comparing throughput with a percentage of the
// quota, this uses the bucket's own state: either it cannot fund a full chunk
// right now, or admission was actually denied recently. A line whose real
// capacity is below its quota lets the bucket refill to burst and is therefore
// not quota-limited even if its throughput is low.
func (g *rateGate) constrained(now time.Time, evalInterval time.Duration) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.unlimited || g.rate <= 0 {
		return false
	}
	if g.burst <= 0 {
		return false
	}
	// A token bucket is quota-constrained only when an admission request was
	// actually rejected recently. Merely having fewer than one burst of tokens
	// is the normal state while a full chunk is in flight, and a line whose
	// real capacity is below its quota refills to burst between chunks, so its
	// lastBlocked ages out. Using tokens<burst here would misclassify every
	// capacity-saturated line as quota-limited.
	if g.lastBlocked.IsZero() {
		return false
	}
	refill := time.Duration(g.burst / g.rate * float64(time.Second))
	if refill < evalInterval {
		refill = evalInterval
	}
	return now.Sub(g.lastBlocked) <= 2*refill
}

type byteSample struct {
	at    time.Time
	bytes int64
	dur   time.Duration
}

type schedExit struct {
	e         *Exit
	limited   bool
	gate      *rateGate // non-nil only when limited
	active    bool
	enabledAt time.Time
	inflight  int
	samples   []byteSample
	reason    string
	// per-line validation history
	lastValidationTime time.Time
	validationResult   string
	noBenefitUntil     time.Time
	noBenefitCount     int
	lastValidationGain float64
	verified           bool
	verifiedAt         time.Time
	verifiedTotal      int64
	verifiedETag       string
	// verifiedGeneration binds a successful verification to the current line
	// binding generation. Old results become unusable immediately after
	// Clash binding changes invalidate verification state.
	verifiedGeneration uint64
	verifyState        string // "" | verifying | rejected
	verifyActive       bool   // verification is refreshing an already-active exit
	verifyRetryAfter   time.Time
	// v0.5.7 independent passive capacity estimate. effective throughput is a
	// recent delivery sample; capacity is a slower EWMA of saturated samples.
	capacityMbps       float64
	capacityConfidence float64
	capacityUpdatedAt  time.Time
	capacitySamples    int
	// v0.5.10: distinguish a confirmed line capacity from a lower bound seen
	// while the line was held under an artificial quota. Quota-limited samples
	// may raise capacityMbps as a lower bound but can never confirm an upper
	// capacity or authorize an upgrade to the next priority tier.
	capacityConfirmed  bool
	capacityLearning   bool
	capacityLearnSince time.Time
	saturationSince    time.Time
	saturationEff      float64
	underUsedSince     time.Time
	quotaLimitedSince  time.Time
	quotaProbeUntil    time.Time
	capacityLowSince   time.Time
	lastJitterAt       time.Time
	fastChunkStreak    int
	lastProbeAt        time.Time
	// quotaMbps is the latest smoothed optional-tier allocation. Increases are
	// applied immediately; decreases are moderately smoothed.
	quotaMbps float64
}

type headWaitSample struct {
	at    time.Time
	total int64
}

type validationState struct {
	active          bool
	candidate       *schedExit
	started         time.Time
	beforeOrdered   float64
	beforeTotalEff  float64
	beforeWaitRatio float64
	beforeBytes     int64
}

type drainState struct {
	active    bool
	target    *schedExit
	started   time.Time
	failSince time.Time
}

type adaptiveScheduler struct {
	s  *Server
	mu sync.Mutex
	// ctx is the playback-session context; background metadata/container work
	// is derived from it so stopping playback cancels remaining upstream work.
	ctx context.Context

	mode     string
	cfg      *config.Config
	sess     *sessionRun
	target   TargetInfo
	m        *mapping
	clientIP string
	psid     string
	msid     string

	order         []*schedExit
	notify        chan struct{}
	started       time.Time
	rangeTotal    int64
	estimator     *consumptionEstimator
	learning      learningEstimate
	progressState string
	lastPaused    bool
	// Playback-progress advancement evidence for unknown-bitrate upgrades.
	progressAdvancing bool
	lastProgTicks     int64
	lastProgAt        time.Time
	lastProgAdvanceAt time.Time
	lastProgPosition  int64
	lastSeekAt        time.Time
	demandDetail      string
	// bounded dynamic headroom (smart mode only)
	dynamicHeadroomMbps float64
	lastHeadroomAt      time.Time
	lastSupplyPressAt   time.Time
	noProgressValidated int
	gateTargetMbps      float64

	shortageSince     time.Time
	fastStallSince    time.Time
	lastUpgradeNeedAt time.Time
	stableSince       time.Time
	nonDemandSince    time.Time
	lastTick          time.Time
	// v0.5.19 EBCache watermark feedback -> dynamic target multiplier state.
	dynTier           int
	dynPendingTier    int
	dynPendingSince   time.Time
	dynProtectionSec  float64
	dynFeedbackValid  bool
	dynFeedbackReason string
	dynTargetReason   string
	dynMultiplier     float64
	dynCacheFull      bool
	// v0.5.20 per-session cache-watermark diagnostics.
	dynSamples         int
	dynValidSamples    int
	dynProtSum         float64
	dynProtMin         float64
	dynMultChanges     int
	dynLastMult        float64
	dynStarveCount     int64
	dynReconnectCount  int64
	dynCacheSessionID  string
	dynHighBytes       int64
	dynLowBytes        int64
	dynConsumptionMbps float64
	dynFeedbackSource  string
	dynLastShiftKind   string
	dynLastShiftReason string
	prevBusyNanos      int64
	prevEval           time.Time
	hwHistory          []headWaitSample
	lastReason         string
	report             AdaptiveReport
	closed             bool
	stopCh             chan struct{}

	validation      validationState
	drain           drainState
	drainRetryAfter time.Time
	noBenefitUntil  time.Time
	noBenefitReason string

	// Startup burst: briefly run all healthy lines in parallel to fill the
	// player buffer immediately, then let the normal priority drain trim
	// P4 -> P3 -> P2 while the remaining lines still meet the dynamic target.
	startupBurst          bool
	startupBurstAt        time.Time
	startupSatisfiedSince time.Time
	burstEndedAt          time.Time
	startupFirstDrain     bool

	lastDemandState   string
	hedgeInflight     int
	retryInflight     int
	emergencyTokens   float64
	emergencyLast     time.Time
	emergencyCap      float64
	lastUpgradeDiagAt time.Time
	lastUpgradeDiag   string
}

func newScheduler(s *Server, sess *sessionRun, m *mapping, active []*Exit, hint MediaHint, clientIP string) *adaptiveScheduler {
	ctx := context.Background()
	if sess != nil && sess.adaptiveCtx != nil {
		ctx = sess.adaptiveCtx
	}
	return newSchedulerWithContext(ctx, s, sess, m, active, hint, clientIP)
}

func newSchedulerWithContext(ctx context.Context, s *Server, sess *sessionRun, m *mapping, active []*Exit, hint MediaHint, clientIP string) *adaptiveScheduler {
	if ctx == nil {
		ctx = context.Background()
	}
	mode := s.cfg.Mode
	if mode == "" {
		mode = "legacy"
	}
	sc := &adaptiveScheduler{
		s: s, ctx: ctx, mode: mode, cfg: s.cfg, sess: sess, m: m,
		clientIP: clientIP, psid: hint.PlaySessionID, msid: hint.MediaSourceID,
		notify: make(chan struct{}), started: time.Now(),
		stopCh: make(chan struct{}), dynTier: -1,
	}
	sc.estimator = newConsumptionEstimator(sess, sc.started)
	if hint.PlaySessionID == "" && hint.Profile != nil {
		sc.psid = hint.Profile.PlaySessionID
	}
	if hint.MediaSourceID == "" && hint.Profile != nil {
		sc.msid = hint.Profile.MediaSourceID
	}
	for i, e := range active {
		se := &schedExit{e: e}
		if mode != "legacy" && (i > 0 || strings.EqualFold(s.cfg.AllocationMode, "balanced")) {
			se.limited = true
			se.gate = &rateGate{burst: float64(s.cfg.ChunkSize())}
		}
		sc.order = append(sc.order, se)
	}
	for _, se := range sc.order {
		sc.s.traffic.register(se.e.ID, se.e.Name)
	}
	if mode == "legacy" {
		for _, se := range sc.order {
			se.active = true
			se.enabledAt = sc.started
			se.reason = "legacy static round-robin"
		}
	} else if len(sc.order) > 0 {
		// Every adaptive mode starts with the two highest-priority healthy
		// lines active together. P1+P2 is the permanent aggregation floor;
		// P3/P4 are only added when their combined capacity cannot keep up.
		activated := 0
		var first *schedExit
		for _, se := range sc.order {
			if !se.e.healthyNow() {
				continue
			}
			se.active = true
			se.enabledAt = sc.started
			if activated == 0 {
				se.reason = "起播基础聚合线路：P1 立即取流"
				if se.gate != nil {
					se.gate.setUnlimited(true, sc.started)
				}
				first = se
			} else {
				se.reason = "起播基础聚合线路：P2 与 P1 共同取流"
				if se.gate != nil {
					se.gate.setUnlimited(true, sc.started)
				}
			}
			activated++
			if activated >= minimumCoreLines {
				break
			}
		}
		if first == nil {
			first = sc.order[0]
		}
		for _, se := range sc.order {
			if !se.active {
				se.reason = "standby: waiting for P1+P2 measured demand shortage"
			}
		}
		sc.lastReason = fmt.Sprintf("起播基础聚合：P1/P2 共 %d 条线路同时取流", activated)
	}
	sc.lastTick = sc.started
	sc.refreshTargetLocked(sc.started)
	sc.updateReportLocked(sc.started, "startup", 0, 0, 0, 0, "observing", "observing", false)
	sc.emit("schedule-start", sc.lastReason)
	return sc
}

// startBackground decouples the 300ms scheduling evaluation from the media
// writer loop. A downstream ResponseWriter.Write can block on a slow/paused
// player for a long time; the scheduler must still observe that backpressure
// and refresh the status report instead of freezing at its last demand state.
func (sc *adaptiveScheduler) startBackground() {
	if sc == nil || sc.stopCh == nil {
		return
	}
	go func() {
		t := time.NewTicker(adaptiveEvalInterval)
		defer t.Stop()
		for {
			select {
			case <-sc.stopCh:
				return
			case now := <-t.C:
				sc.evaluate(now)
			}
		}
	}()
}

func (sc *adaptiveScheduler) emit(kind, msg string) {
	sc.s.events.add(Event{Kind: kind, Session: sc.sess.id, Msg: msg})
}

func (sc *adaptiveScheduler) wakeLocked() {
	if sc.notify != nil {
		close(sc.notify)
	}
	sc.notify = make(chan struct{})
}

func (sc *adaptiveScheduler) setRangeTotal(total int64) {
	sc.mu.Lock()
	sc.rangeTotal = total
	now := time.Now()
	sc.refreshTargetLocked(now)
	sc.mu.Unlock()
}

const (
	verificationTTL         = 2 * time.Minute
	verificationRefreshLead = 30 * time.Second
	// 200ms scheduling resolution keeps line addition responsive while still
	// giving capacity/jitter statistics several samples per second.
	adaptiveEvalInterval = 200 * time.Millisecond
	// P1+P2 are the mandatory aggregation floor in every adaptive mode and
	// allocation policy. P3/P4 are optional absorb tiers above this floor.
	minimumCoreLines = 2
	// Three scheduler ticks (600ms) of sustained head-of-line wait is enough to
	// react to a real rebuffer before the client drains its buffer while still
	// rejecting a single slow chunk.
	fastStallConfirm = 3 * adaptiveEvalInterval
	// Startup burst is aggressive but bounded. Even if the target remains
	// unreachable, normal priority scheduling must resume after the hard cap.
	startupBurstHardLimit = 4 * time.Second
	// Short observation window for sudden line drop/transport stall detection.
	shortThroughputWindow = 600 * time.Millisecond
	// Initial key-chunk rescue threshold; adapted down from recent normal
	// chunk completion time but never allowed to grow without bound.
	initialRescueDelay = 1500 * time.Millisecond
	minRescueDelay     = 300 * time.Millisecond
	// 高延迟线路（如跨境代理单块 1.5–2.5 秒）下，1.5 秒上限会让正常慢块也
	// 触发对冲、平白复制流量；把上限放宽到 4 秒，延迟按近期中位耗时的
	// 1.5 倍计算，只在某条线路明显卡死时由备用线路接管。
	maxRescueDelay = 4000 * time.Millisecond
)

func (sc *adaptiveScheduler) canUseExitLocked(se *schedExit, now time.Time) bool {
	if se == nil || se.e == nil || !se.e.Enabled {
		return false
	}
	if !se.e.healthyNow() || se.e.inCooldown() {
		return false
	}
	if se.verifyState == "rejected" {
		return false
	}
	// A standby candidate must wait for its verification result; an active exit
	// being periodically refreshed may keep serving while the probe is in flight.
	if se.verifyState == "verifying" && !se.verifyActive {
		return false
	}
	if sc.m != nil && sc.m.lazyVerify && sc.s != nil {
		curGen := sc.s.currentVerificationGeneration.Load()
		genOK := se.verifiedGeneration == curGen || (se.verifiedGeneration == 0 && curGen <= 1)
		metaOK := sc.m.meta == nil || (se.verifiedTotal == sc.m.meta.total && se.verifiedETag == sc.m.meta.etag)
		if !metaOK || !genOK {
			return false
		}
		freshSelf := se.verified && !se.verifiedAt.IsZero() && now.Sub(se.verifiedAt) <= verificationTTL
		sc.m.verifyMu.Lock()
		vt, ok := sc.m.verifiedExits[se.e.Name]
		mismatch := sc.m.verifyResults[se.e.Name].mismatch
		sc.m.verifyMu.Unlock()
		if mismatch {
			return false
		}
		freshMap := ok && now.Sub(vt) <= verificationTTL
		if !freshSelf || !freshMap {
			// Previously verified active line: allow a bounded grace window
			// while its background refresh is running instead of dropping the
			// line (and possibly never re-admitting it) merely due to TTL age.
			// The grace window is only valid for the current line binding
			// generation: invalidated verification evidence must not be used.
			if se.active && se.verified && genOK && se.verifyActive && !se.verifiedAt.IsZero() && now.Sub(se.verifiedAt) <= 2*verificationTTL {
				return true
			}
			return false
		}
	}
	return true
}

// needsActiveVerificationRefreshLocked reports whether an active verified line
// should start its background consistency refresh before the TTL expires.
func (sc *adaptiveScheduler) needsActiveVerificationRefreshLocked(se *schedExit, now time.Time) bool {
	if se == nil || se.e == nil || !se.active || sc.m == nil || !sc.m.lazyVerify {
		return false
	}
	if se.verifyState == "verifying" || se.verifyState == "rejected" {
		return false
	}
	if !se.noBenefitUntil.IsZero() && now.Before(se.noBenefitUntil) {
		return false
	}
	if !se.verified || se.verifiedAt.IsZero() {
		return true
	}
	if sc.s != nil {
		curGen := sc.s.currentVerificationGeneration.Load()
		if se.verifiedGeneration != curGen && !(se.verifiedGeneration == 0 && curGen <= 1) {
			return true
		}
	}
	if now.Sub(se.verifiedAt) >= verificationTTL-verificationRefreshLead {
		return true
	}
	if sc.m.meta != nil && (se.verifiedTotal != sc.m.meta.total || se.verifiedETag != sc.m.meta.etag) {
		return true
	}
	sc.m.verifyMu.Lock()
	vt, ok := sc.m.verifiedExits[se.e.Name]
	sc.m.verifyMu.Unlock()
	return !ok || now.Sub(vt) >= verificationTTL-verificationRefreshLead
}

func (sc *adaptiveScheduler) activeExits() []*Exit {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	now := time.Now()
	out := make([]*Exit, 0, len(sc.order))
	for _, se := range sc.order {
		if !se.active || !sc.canUseExitLocked(se, now) {
			continue
		}
		if sc.drain.active && se == sc.drain.target {
			continue
		}
		if se.limited && se.gate != nil {
			if q := se.gate.currentRateMbps(); !se.gate.isUnlimited() && q <= 0.05 {
				continue
			}
		}
		out = append(out, se.e)
	}
	return out
}

// ensureActiveOrVerifyLocked guarantees that either a verified active line
// exists or an asynchronous consistency check is running for the next
// highest-priority healthy candidate. The scheduler lock must be held; no
// network I/O happens here.
func (sc *adaptiveScheduler) ensureActiveOrVerifyLocked(now time.Time) bool {
	if sc.activeCountLocked() > 0 {
		for _, se := range sc.order {
			if se.active && sc.canUseExitLocked(se, now) {
				return true
			}
		}
		// Existing active entries lost verification/health: remove them before
		// looking for a replacement.
		sc.validation = validationState{}
		sc.drain = drainState{}
		for _, se := range sc.order {
			if se.active {
				sc.deactivateLocked(se, "standby: verification or health unavailable", now)
			}
		}
	}
	for _, se := range sc.order {
		if !sc.canUseExitLocked(se, now) {
			continue
		}
		se.active = true
		se.enabledAt = now
		se.reason = "verified failover replacement"
		if se.gate != nil {
			se.gate.resetForGap(now, true, 0)
		}
		return true
	}
	for _, se := range sc.order {
		if se.verifyState == "verifying" {
			return true // reuse the in-flight verification
		}
	}
	for _, se := range sc.order {
		if !sc.candidateEligibleLocked(se, now) {
			continue
		}
		if sc.m != nil && sc.m.lazyVerify && !sc.canUseExitLocked(se, now) {
			if sc.startExitVerificationLocked(se, now, false) {
				return true
			}
			continue
		}
		// Non-lazy mode needs no online verification.
		se.active = true
		se.enabledAt = now
		se.reason = "failover replacement"
		if se.gate != nil {
			se.gate.resetForGap(now, true, 0)
		}
		return true
	}
	return false
}

// chooseExit reserves one per-exit concurrency slot and, for lower-priority
// lines, a token-bucket allowance sized to the remaining bandwidth gap. The
// caller must call doneExit after the chunk finishes. Only verified, healthy
// exits are eligible in lazy-verification mode.
func (sc *adaptiveScheduler) chooseExit(ctx context.Context, expected int) (*Exit, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		now := time.Now()
		var minWait time.Duration
		sc.mu.Lock()
		if sc.closed {
			sc.mu.Unlock()
			return nil, context.Canceled
		}
		if sc.activeCountLocked() == 0 {
			sc.ensureActiveOrVerifyLocked(now)
		}
		usable := false
		// healthyActive is true when at least one active exit is healthy and
		// verified regardless of whether it is busy or quota-limited. If all
		// active exits are cooling down or unhealthy, waiting here would block
		// the first chunk until the cooldown expires (for example in legacy
		// mode after both exits return an entity mismatch), stalling the whole
		// response instead of letting the caller fall back to passthrough.
		healthyActive := false
		for _, se := range sc.order {
			if !se.active || !sc.canUseExitLocked(se, now) {
				continue
			}
			healthyActive = true
			if sc.drain.active && se == sc.drain.target {
				continue
			}
			if se.inflight >= sc.cfg.ExitConcurrency {
				usable = true
				continue
			}
			if se.limited {
				if se.gate == nil {
					continue
				}
				ok, wait := se.gate.tryReserve(float64(expected), now)
				if ok {
					se.inflight++
					e := se.e
					sc.mu.Unlock()
					return e, nil
				}
				usable = true
				if minWait == 0 || wait < minWait {
					minWait = wait
				}
				continue
			}
			usable = true
			se.inflight++
			e := se.e
			sc.mu.Unlock()
			return e, nil
		}
		if !usable || !healthyActive {
			pendingVerify := false
			for _, se := range sc.order {
				if se.verifyState == "verifying" {
					pendingVerify = true
					break
				}
			}
			if !pendingVerify && (!healthyActive || sc.activeCountLocked() == 0) {
				sc.mu.Unlock()
				return nil, errNoExit
			}
		}
		wake := sc.notify
		sc.mu.Unlock()
		if minWait <= 0 || minWait > 50*time.Millisecond {
			minWait = 50 * time.Millisecond
		}
		t := time.NewTimer(minWait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-wake:
			t.Stop()
		case <-t.C:
		}
	}
}

func (sc *adaptiveScheduler) doneExit(e *Exit) {
	sc.mu.Lock()
	for _, se := range sc.order {
		if se.e == e && se.inflight > 0 {
			se.inflight--
		}
	}
	sc.wakeLocked()
	sc.mu.Unlock()
}

// observe records a successful, validated upstream chunk completion. Failed,
// redundant and hedge-discarded bytes are excluded from effective capacity.
func (sc *adaptiveScheduler) observe(e *Exit, upBytes int64, ended time.Time) {
	if upBytes <= 0 {
		return
	}
	sc.observeChunk(e, upBytes, ended.Add(-time.Second), ended, false)
}

// observeChunk records both recent effective throughput and a slower passive
// capacity estimate. Quota-limited samples are lower bounds: they may raise the
// capacity estimate, but never lower it.
func (sc *adaptiveScheduler) observeChunk(e *Exit, upBytes int64, started, ended time.Time, emergency bool) {
	if upBytes <= 0 || e == nil {
		return
	}
	if ended.Before(started) {
		ended = started
	}
	dur := ended.Sub(started)
	if dur < 20*time.Millisecond {
		dur = 20 * time.Millisecond
	}
	sample := float64(upBytes) * 8 / dur.Seconds() / 1e6
	now := ended
	sc.mu.Lock()
	for _, se := range sc.order {
		if se.e != e {
			continue
		}
		med := medianChunkDurationLocked(se)
		slowOutlier := med > 0 && dur > 2*med
		fastOutlier := med > 0 && dur*2 < med
		se.samples = append(se.samples, byteSample{at: ended, bytes: upBytes, dur: dur})
		if len(se.samples) > 256 {
			se.samples = append([]byteSample(nil), se.samples[len(se.samples)-192:]...)
		}
		if slowOutlier {
			// A single stalled/slow chunk must not be mistaken for a permanent
			// capacity drop or feed the upgrade decision. Reset the continuous
			// observation window; normal traffic has to re-prove itself.
			se.lastJitterAt = now
			se.saturationSince = time.Time{}
			se.saturationEff = 0
			se.underUsedSince = time.Time{}
			se.fastChunkStreak = 0
		} else if fastOutlier && se.fastChunkStreak < 1 {
			// Ignore an isolated burst sample (for example token-bucket credit
			// accumulating during idle). Two consecutive fast chunks indicate a
			// real capacity improvement and are accepted below.
			se.fastChunkStreak++
		} else {
			if fastOutlier {
				se.fastChunkStreak++
			} else {
				se.fastChunkStreak = 0
			}
			sc.updateCapacityLocked(se, sample, now)
		}
		break
	}
	sc.mu.Unlock()
}

// medianChunkDurationLocked returns the median service time of recent chunk
// samples for this exit. It is used only as a scale reference for spotting
// isolated stalled/burst chunks; zero-duration synthetic samples are ignored.
func medianChunkDurationLocked(se *schedExit) time.Duration {
	if se == nil || len(se.samples) == 0 {
		return 0
	}
	ds := make([]time.Duration, 0, 16)
	for i := len(se.samples) - 1; i >= 0 && len(ds) < 16; i-- {
		if se.samples[i].dur > 0 {
			ds = append(ds, se.samples[i].dur)
		}
	}
	if len(ds) == 0 {
		return 0
	}
	// small insertion sort (at most 16 elements)
	for i := 1; i < len(ds); i++ {
		for j := i; j > 0 && ds[j] < ds[j-1]; j-- {
			ds[j], ds[j-1] = ds[j-1], ds[j]
		}
	}
	return ds[len(ds)/2]
}

func (sc *adaptiveScheduler) updateCapacityLocked(se *schedExit, sample float64, now time.Time) {
	if se == nil || sample <= 0 || sample > 10000 || sample != sample {
		return
	}
	demandOK := sc.lastDemandState == "" || sc.lastDemandState == "demand" || sc.lastDemandState == "startup"
	if sc.lastPaused || sc.demandDetail == "paused" || sc.demandDetail == "backpressure" || sc.demandDetail == "cached" || sc.demandDetail == "local_resource" {
		demandOK = false
	}
	limited := se.gate != nil && !se.gate.isUnlimited()
	rateMbps := 0.0
	if limited {
		rateMbps = se.gate.currentRateMbps()
	}
	// A chunk measures one connection. With parallel connections the line's
	// aggregate capacity is the per-connection rate times the configured
	// concurrency when all slots are busy. Scaling the chunk sample avoids
	// treating scheduler/head-of-line idle wall time as a capacity decrease.
	// Count only requests that are actually in flight. Configured slots are
	// an upper limit, not proof of simultaneous transfers.
	conc := se.inflight
	if conc < 1 {
		conc = 1
	}
	if conc > sc.cfg.ExitConcurrency {
		conc = sc.cfg.ExitConcurrency
	}
	effSample := sample * float64(conc)
	quotaLimited := sc.gateQuotaLimitedLocked(se, effSample, now)
	// A sample at or above a finite allocation cannot establish that the
	// line's underlying capacity has fallen, even if no worker was denied
	// a token during this particular sample.
	atQuota := limited && rateMbps > 0 && effSample >= rateMbps
	quotaLimited = quotaLimited || (atQuota && !se.capacityConfirmed)
	capSample := effSample
	if quotaLimited && rateMbps > 0 && capSample > rateMbps {
		// Under an artificial quota the long-run rate cannot exceed the
		// allocation; the token bucket burst is transient and is not capacity.
		capSample = rateMbps
	}
	saturated := se.inflight >= sc.cfg.ExitConcurrency
	old := se.capacityMbps
	if old <= 0 {
		se.capacityMbps = capSample
		se.capacityConfidence = 0.35
		se.capacityUpdatedAt = now
		se.capacitySamples = 1
		se.capacityLowSince = time.Time{}
		if quotaLimited {
			// Lower-bound observation only; confirmation happens after a clean
			// unconstrained observation window in evaluate().
			se.capacityConfirmed = false
			se.capacityLearning = true
			if se.capacityLearnSince.IsZero() {
				se.capacityLearnSince = now
			}
		}
		return
	}
	if quotaLimited {
		// Throughput under an artificial quota is only a lower bound. It can
		// raise the estimate but can never confirm an upper capacity, and it
		// must never lower an already measured capacity.
		if capSample > old {
			se.capacityMbps = capSample
			se.capacityConfidence = 0.35
			se.capacityConfirmed = false
			se.capacityLearning = true
			if se.capacityLearnSince.IsZero() {
				se.capacityLearnSince = now
			}
			se.capacityUpdatedAt = now
			se.capacitySamples++
			se.capacityLowSince = time.Time{}
		}
		return
	}
	if capSample > old {
		se.capacityMbps = old*0.8 + capSample*0.2
		se.capacityConfidence += 0.2
		if se.capacityConfidence > 1 {
			se.capacityConfidence = 1
		}
		se.capacityUpdatedAt = now
		se.capacitySamples++
		se.capacityLowSince = time.Time{}
		return
	}
	// Lowering requires real demand, saturated concurrency, no quota limit and
	// no local-resource limit. Isolated outliers were already filtered out by
	// observeChunk(), so a remaining lower sample represents sustained lower
	// service rate rather than a single jitter event.
	if !quotaLimited && !atQuota && saturated && demandOK && !sc.report.LocalResourceLimited {
		next := old*0.8 + effSample*0.2
		if next < old*0.98 {
			se.capacityMbps = next
		}
		se.capacityConfidence += 0.15
		if se.capacityConfidence > 1 {
			se.capacityConfidence = 1
		}
		se.capacityUpdatedAt = now
		se.capacitySamples++
	}
}

func (sc *adaptiveScheduler) capacityConfidenceLocked(se *schedExit, now time.Time) float64 {
	if se == nil || se.capacityMbps <= 0 || se.capacityUpdatedAt.IsZero() {
		return 0
	}
	age := now.Sub(se.capacityUpdatedAt)
	if age < 0 {
		age = 0
	}
	// Historical capacity loses credibility over time without fresh samples.
	decay := 1.0 - float64(age)/float64(60*time.Second)
	if decay <= 0 {
		return 0
	}
	return se.capacityConfidence * decay
}

// confirmedCapacityLocked returns a capacity proven by unconstrained (or
// below-quota) saturated observations. Quota-limited lower bounds are excluded.
func (sc *adaptiveScheduler) confirmedCapacityLocked(se *schedExit, now time.Time) float64 {
	if se == nil || se.capacityMbps <= 0 {
		return 0
	}
	conf := sc.capacityConfidenceLocked(se, now)
	if conf < 0.30 {
		return 0
	}
	if se.capacityConfirmed {
		return se.capacityMbps
	}
	// Compatibility with pre-v0.5.10 schedulers/tests that only carry a high
	// confidence value and were never put into explicit learning state.
	if !se.capacityLearning && se.capacityConfidence >= 0.60 {
		return se.capacityMbps
	}
	return 0
}

// capacityLowerBoundLocked returns a conservative bound from samples or
// recent effective throughput. It is never used alone to authorize a tier
// upgrade; it only plans how much remaining gap lower tiers may cover.
func (sc *adaptiveScheduler) capacityLowerBoundLocked(se *schedExit, now time.Time, eff float64) float64 {
	if se == nil {
		return 0
	}
	lb := 0.0
	if se.capacityMbps > 0 && sc.capacityConfidenceLocked(se, now) >= 0.25 {
		lb = se.capacityMbps
	}
	if eff > lb {
		lb = eff
	}
	return lb
}

// planningCapacityLocked is the conservative share used when subtracting an
// active line from the remaining gap for lower-priority planning.
func (sc *adaptiveScheduler) planningCapacityLocked(se *schedExit, now time.Time, eff float64) float64 {
	if cap := sc.confirmedCapacityLocked(se, now); cap > 0 {
		return cap
	}
	if se != nil && se.capacityMbps > 0 && sc.capacityConfidenceLocked(se, now) >= 0.25 {
		return se.capacityMbps
	}
	if eff > 0 {
		return eff
	}
	return 0
}

func (sc *adaptiveScheduler) reliableCapacityLocked(se *schedExit, now time.Time, eff float64) float64 {
	if se == nil {
		return 0
	}
	if cap := sc.confirmedCapacityLocked(se, now); cap > 0 {
		return cap
	}
	if lb := sc.planningCapacityLocked(se, now, eff); lb > 0 {
		return lb
	}
	if eff > 0 {
		return eff
	}
	// A stale or low-confidence estimate is "unknown", not a tiny hard cap;
	// callers give unknown lines a full remaining-gap learning allowance.
	return 0
}

// beginCapacityLearningLocked marks a newly activated lower-priority line as
// an unconfirmed learner. Any older capacity estimate becomes a lower bound so
// a stale low estimate (for example 5 Mbps on a 25 Mbps line) cannot cap the
// line before it receives the full remaining gap for a fair trial.
func (sc *adaptiveScheduler) beginCapacityLearningLocked(se *schedExit, now time.Time) {
	if se == nil {
		return
	}
	se.capacityConfirmed = false
	se.capacityLearning = true
	se.capacityLearnSince = now
	se.capacityUpdatedAt = now
	if se.capacityMbps > 0 && se.capacityConfidence > 0.35 {
		se.capacityConfidence = 0.35
	}
	se.saturationSince = time.Time{}
	se.saturationEff = 0
	se.underUsedSince = time.Time{}
	se.quotaLimitedSince = time.Time{}
	se.quotaProbeUntil = time.Time{}
	se.capacityLowSince = time.Time{}
}

// gateQuotaLimitedLocked reports whether the line's token-bucket allocation
// is what currently restricts admission. The evidence comes from the gate
// itself (bucket depleted or admission denied recently), not from comparing
// throughput against an arbitrary percentage of the quota. If the allocation
// is already at or below a confirmed capacity, depletion is capacity
// saturation rather than an artificial quota limit.
func (sc *adaptiveScheduler) gateQuotaLimitedLocked(se *schedExit, eff float64, now time.Time) bool {
	if se == nil || !se.limited || se.gate == nil || se.gate.isUnlimited() {
		return false
	}
	if !se.gate.constrained(now, adaptiveEvalInterval) {
		return false
	}
	if se.capacityConfirmed {
		if cap := sc.confirmedCapacityLocked(se, now); cap > 0 {
			if se.gate.currentRateMbps() <= cap+1e-6 {
				return false
			}
		}
	}
	// Token-bucket rejection can also happen in short bursts when several
	// workers finish together even if the line's true capacity is below its
	// quota. If the bucket reached its burst ceiling within roughly one chunk
	// service time, there was spare quota and the line is capacity-limited,
	// not quota-limited.
	grace := 2 * adaptiveEvalInterval
	if eff > 0.05 {
		chunkBytes := float64(sc.cfg.ChunkSize())
		if chunkBytes <= 0 {
			chunkBytes = 256 * 1024
		}
		conns := float64(sc.cfg.ExitConcurrency)
		if conns < 1 {
			conns = 1
		}
		chunkService := time.Duration(chunkBytes * 8 * conns / (eff * 1e6) * float64(time.Second))
		if chunkService > grace {
			grace = chunkService
		}
	}
	if se.gate.overflowedWithin(now, grace) {
		return false
	}
	return true
}

// saturationWindow is the minimum continuous observation span before a line's
// throughput can confirm a capacity or authorize the next priority tier. It is
// four scheduler evaluation intervals so the decision is based on multiple
// independent ticks instead of one instantaneous sample.
func (sc *adaptiveScheduler) saturationWindow() time.Duration {
	return 4 * adaptiveEvalInterval
}

// observationWindowFor sizes the clean observation span for a specific line:
// at least four evaluation ticks and at least two of that line's chunk service
// times at the observed aggregate rate. Slow lines therefore get a
// proportionally longer window without delaying fast lines with a fixed timer.
func (sc *adaptiveScheduler) observationWindowFor(se *schedExit, effMbps float64) time.Duration {
	w := sc.saturationWindow()
	rate := effMbps
	if rate <= 0 && se != nil {
		rate = se.capacityMbps
	}
	if rate > 0 {
		chunkBytes := float64(sc.cfg.ChunkSize())
		if chunkBytes <= 0 {
			chunkBytes = 256 * 1024
		}
		conns := float64(sc.cfg.ExitConcurrency)
		if conns < 1 {
			conns = 1
		}
		chunkDur := time.Duration(chunkBytes * 8 * conns / (rate * 1e6) * float64(time.Second))
		if minWin := 2 * chunkDur; minWin > w {
			w = minWin
		}
	}
	if timeout := sc.cfg.ChunkTimeout(); timeout > 0 && w > timeout {
		w = timeout
	}
	return w
}

// noteLineJitterLocked detects a line with in-flight work but no completed
// chunk for longer than two median chunk service times (floored at the
// evaluation interval resolution). Such a gap is a transient stall/jitter, not
// proof of low steady capacity; reset the observation clock so capacity must
// re-prove itself after recovery.
func (sc *adaptiveScheduler) noteLineJitterLocked(now time.Time) {
	for _, se := range sc.order {
		if !se.active || se.inflight <= 0 || len(se.samples) == 0 {
			continue
		}
		med := medianChunkDurationLocked(se)
		if med <= 0 {
			continue
		}
		gapLimit := 2 * med
		if floor := 2 * adaptiveEvalInterval; gapLimit < floor {
			gapLimit = floor
		}
		lastAt := se.samples[len(se.samples)-1].at
		if now.Sub(lastAt) > gapLimit {
			se.lastJitterAt = now
			se.saturationSince = time.Time{}
			se.saturationEff = 0
			se.underUsedSince = time.Time{}
		}
	}
}

// balancedAllocation implements water filling: slow lines keep their full
// capacity and the remaining target is shared equally by the faster lines.
func balancedAllocation(target float64, caps []float64) []float64 {
	out := make([]float64, len(caps))
	if target <= 0 || target != target {
		return out
	}
	pending := make([]int, 0, len(caps))
	for i, c := range caps {
		if c > 0 && c == c && c < 1e9 {
			pending = append(pending, i)
		} else if c <= 0 || c != c {
			// Unknown capacity gets a controlled learning floor, never zero.
			pending = append(pending, i)
			caps[i] = target
		}
	}
	remaining := target
	for len(pending) > 0 && remaining > 0 {
		share := remaining / float64(len(pending))
		next := pending[:0]
		changed := false
		for _, i := range pending {
			if caps[i] <= share {
				out[i] = caps[i]
				remaining -= caps[i]
				changed = true
			} else {
				next = append(next, i)
			}
		}
		if !changed {
			for _, i := range pending {
				out[i] = share
			}
			break
		}
		pending = next
	}
	return out
}

func (sc *adaptiveScheduler) activeCountLocked() int {
	n := 0
	for _, se := range sc.order {
		if se.active {
			n++
		}
	}
	return n
}

func (sc *adaptiveScheduler) hasOtherCandidateLocked(exclude *schedExit, now time.Time) bool {
	for _, se := range sc.order {
		if se == exclude || se.active {
			continue
		}
		if !sc.candidateEligibleLocked(se, now) {
			continue
		}
		return true
	}
	return false
}

func (sc *adaptiveScheduler) candidateEligibleLocked(se *schedExit, now time.Time) bool {
	if se == nil || se.e == nil || !se.e.Enabled || se.active || se.e.inCooldown() || !se.e.healthyNow() {
		return false
	}
	if !se.noBenefitUntil.IsZero() && now.Before(se.noBenefitUntil) {
		return false
	}
	if se.verifyState == "verifying" || se.verifyState == "rejected" {
		return false
	}
	return true
}

func (sc *adaptiveScheduler) allocationModeLocked() string {
	if sc.cfg != nil && strings.EqualFold(strings.TrimSpace(sc.cfg.AllocationMode), "balanced") {
		return "balanced"
	}
	return "supplement"
}

func (sc *adaptiveScheduler) highestActiveLocked() *schedExit {
	var best *schedExit
	for _, se := range sc.order {
		if se.active && (best == nil || se.e.Priority < best.e.Priority) {
			best = se
		}
	}
	return best
}

func (sc *adaptiveScheduler) lowestActiveLocked() *schedExit {
	var low *schedExit
	for _, se := range sc.order {
		if se.active && (low == nil || se.e.Priority > low.e.Priority) {
			low = se
		}
	}
	return low
}

// coreSetLocked returns the two highest-priority active lines. These are the
// mandatory P1+P2 aggregation floor and must never be drained to standby or
// released while paused.
func (sc *adaptiveScheduler) coreSetLocked() map[*schedExit]bool {
	core := make(map[*schedExit]bool, minimumCoreLines)
	var first, second *schedExit
	for _, se := range sc.order {
		if !se.active {
			continue
		}
		if first == nil || se.e.Priority < first.e.Priority {
			second = first
			first = se
		} else if second == nil || se.e.Priority < second.e.Priority {
			second = se
		}
	}
	if first != nil {
		core[first] = true
	}
	if second != nil {
		core[second] = true
	}
	return core
}

// lowestDrainableActiveLocked returns the lowest-priority active line outside
// the mandatory core. It returns nil when only the core remains, so controlled
// drain stops at P1+P2 and cannot remove P2.
func (sc *adaptiveScheduler) lowestDrainableActiveLocked() *schedExit {
	core := sc.coreSetLocked()
	var low *schedExit
	for _, se := range sc.order {
		if !se.active || core[se] {
			continue
		}
		if low == nil || se.e.Priority > low.e.Priority {
			low = se
		}
	}
	return low
}

// activeLinesAtConcurrencyLimitLocked reports whether every active line has
// all of its upstream concurrency slots occupied. Fast path upgrades require
// this so P3/P4 cannot jump ahead while P1 or P2 still has idle slots.
func (sc *adaptiveScheduler) activeLinesAtConcurrencyLimitLocked() bool {
	active := 0
	for _, se := range sc.order {
		if !se.active {
			continue
		}
		active++
		if se.inflight < sc.cfg.ExitConcurrency {
			return false
		}
	}
	return active > 0
}

// ensureMinimumCoreLocked keeps at least two healthy usable lines active in
// every adaptive mode. It never activates an unverified line: lazy-verified
// candidates start verification and are admitted by the normal recovery path
// once the probe succeeds.
func (sc *adaptiveScheduler) ensureMinimumCoreLocked(now time.Time) bool {
	if sc.mode == "legacy" {
		return false
	}
	target := minimumCoreLines
	if len(sc.order) < target {
		target = len(sc.order)
	}
	if sc.activeCountLocked() >= target {
		return false
	}
	changed := false
	for sc.activeCountLocked() < target {
		activated := false
		for _, se := range sc.order {
			if se.active || se.e == nil || !se.e.Enabled || se.e.inCooldown() || !se.e.healthyNow() || se.verifyState == "rejected" {
				continue
			}
			if sc.m != nil && sc.m.lazyVerify && !sc.canUseExitLocked(se, now) {
				if se.verifyState == "" && !now.Before(se.verifyRetryAfter) {
					sc.startExitVerificationLocked(se, now, se.verified)
				}
				continue
			}
			se.active = true
			se.enabledAt = now
			se.reason = fmt.Sprintf("minimum P1+P2 aggregation floor (P%d)", se.e.Priority)
			if se.gate != nil {
				se.gate.setUnlimited(true, now)
			}
			changed = true
			activated = true
			break
		}
		if !activated {
			break
		}
	}
	return changed
}

func (sc *adaptiveScheduler) deactivateLocked(se *schedExit, reason string, now time.Time) {
	if se == nil {
		return
	}
	se.active = false
	se.reason = reason
	if se.gate != nil {
		se.gate.resetForGap(now, false, 0)
	}
}

func (sc *adaptiveScheduler) cancelValidationLocked(reason string, rollback bool, now time.Time) {
	if !sc.validation.active {
		return
	}
	cand := sc.validation.candidate
	if rollback && cand != nil && cand.active {
		sc.deactivateLocked(cand, reason, now)
	}
	sc.validation = validationState{}
}

func (sc *adaptiveScheduler) clearDrainLocked(now time.Time, reason string) {
	if !sc.drain.active {
		return
	}
	target := sc.drain.target
	sc.drain = drainState{}
	if target != nil && target.active {
		target.reason = reason
		if target.gate != nil {
			target.gate.resetForGap(now, false, 0)
		}
	}
}

// onExitFailure places a failing exit in cooldown and immediately promotes the
// next healthy lower-priority exit so a stall/start timeout fails over fast.
func (sc *adaptiveScheduler) onExitFailure(e *Exit, permanent bool) {
	if sc.mode == "legacy" {
		e.markCooldown(sc.cfg.Cooldown())
		return
	}
	now := time.Now()
	sc.mu.Lock()
	var failed *schedExit
	for _, se := range sc.order {
		if se.e == e {
			failed = se
			break
		}
	}
	if failed == nil {
		sc.mu.Unlock()
		return
	}
	e.markCooldown(sc.cfg.Cooldown())
	failed.lastValidationTime = now
	failed.validationResult = "fault"
	wasActive := failed.active
	if wasActive {
		if sc.validation.active && sc.validation.candidate == failed {
			sc.validation = validationState{}
		}
		if sc.drain.active && sc.drain.target == failed {
			sc.drain = drainState{}
		}
		sc.deactivateLocked(failed, "fault: cooling down", now)
		sc.lastReason = fmt.Sprintf("P%d（%s）故障，进入冷却并切换备用线路", e.Priority, e.Name)
	}
	if sc.activeCountLocked() == 0 {
		// Never bypass media consistency just because the active line failed.
		before := sc.activeCountLocked()
		sc.ensureActiveOrVerifyLocked(now)
		if sc.activeCountLocked() > before {
			for _, se := range sc.order {
				if se.active && se.e != e {
					sc.lastReason += fmt.Sprintf("，P%d（%s）已验证补位", se.e.Priority, se.e.Name)
					break
				}
			}
		} else {
			sc.lastReason += "，正在按优先级异步验证备用线路内容一致性"
		}
	}
	sc.shortageSince = time.Time{}
	sc.stableSince = time.Time{}
	sc.wakeLocked()
	reason := sc.lastReason
	sc.mu.Unlock()
	if wasActive {
		sc.emit("schedule-failover", reason)
	}
}

// recordHeadWaitLocked appends the cumulative ordered-delivery wait counter to
// a short rolling history and returns the wait fraction over the last 3s. A
// rolling window avoids losing a long head-of-line wait as soon as the next
// 300ms tick arrives.
func (sc *adaptiveScheduler) recordHeadWaitLocked(now time.Time, total int64) float64 {
	sc.hwHistory = append(sc.hwHistory, headWaitSample{at: now, total: total})
	cutoff := now.Add(-3 * time.Second)
	drop := 0
	for drop < len(sc.hwHistory) && sc.hwHistory[drop].at.Before(cutoff) {
		drop++
	}
	if drop > 0 {
		sc.hwHistory = append([]headWaitSample(nil), sc.hwHistory[drop:]...)
	}
	if len(sc.hwHistory) > 16 {
		sc.hwHistory = append([]headWaitSample(nil), sc.hwHistory[len(sc.hwHistory)-16:]...)
	}
	if len(sc.hwHistory) < 2 {
		return 0
	}
	oldest := sc.hwHistory[0]
	span := now.Sub(oldest.at)
	if span < 500*time.Millisecond {
		return 0
	}
	delta := total - oldest.total
	if delta <= 0 {
		return 0
	}
	ratio := float64(delta) / float64(span.Nanoseconds())
	if ratio > 1 {
		ratio = 1
	}
	return ratio
}

// shortHeadWaitRatioLocked returns the head-of-line wait fraction over the
// short (~600ms) window. It complements the 3s ratio for fast transport-stall
// detection without waiting for the steady-state window to roll over.
func (sc *adaptiveScheduler) shortHeadWaitRatioLocked(now time.Time) float64 {
	window := shortThroughputWindow
	cutoff := now.Add(-window)
	var oldest *headWaitSample
	var newest *headWaitSample
	for i := range sc.hwHistory {
		sm := &sc.hwHistory[i]
		if !sm.at.Before(cutoff) {
			if oldest == nil || sm.at.Before(oldest.at) {
				oldest = sm
			}
			if newest == nil || sm.at.After(newest.at) {
				newest = sm
			}
		}
	}
	if oldest == nil || newest == nil || oldest == newest {
		return 0
	}
	span := newest.at.Sub(oldest.at)
	if span < 150*time.Millisecond {
		return 0
	}
	delta := newest.total - oldest.total
	if delta <= 0 {
		return 0
	}
	ratio := float64(delta) / float64(span.Nanoseconds())
	if ratio > 1 {
		ratio = 1
	}
	return ratio
}

// shortEffectiveLocked estimates a line's recent throughput using only the
// short throughput window. It is deliberately separate from the 3s effective
// window used for steady-state decisions.
func (sc *adaptiveScheduler) shortEffectiveLocked(se *schedExit, now time.Time) float64 {
	if se == nil || !se.active || se.enabledAt.IsZero() {
		return 0
	}
	cutoff := now.Add(-shortThroughputWindow)
	var bytes int64
	for i := len(se.samples) - 1; i >= 0; i-- {
		sm := se.samples[i]
		if sm.at.Before(cutoff) {
			break
		}
		bytes += sm.bytes
	}
	span := shortThroughputWindow
	if since := now.Sub(se.enabledAt); since > 0 && since < span {
		span = since
	}
	if span < 150*time.Millisecond {
		span = 150 * time.Millisecond
	}
	if bytes <= 0 {
		return 0
	}
	return float64(bytes*8) / span.Seconds() / 1e6
}

// rescueDelay returns the key-chunk rescue threshold. It starts at 1.5s,
// tracks recent normal chunk completion time, and is bounded so abnormal slow
// samples can never push it upward indefinitely.
func (sc *adaptiveScheduler) rescueDelay() time.Duration {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	var ds []time.Duration
	for _, se := range sc.order {
		if !se.active || len(se.samples) == 0 {
			continue
		}
		n := 0
		for i := len(se.samples) - 1; i >= 0 && n < 8; i-- {
			d := se.samples[i].dur
			if d > 0 {
				ds = append(ds, d)
				n++
			}
		}
	}
	if len(ds) == 0 {
		return initialRescueDelay
	}
	for i := 1; i < len(ds); i++ {
		for j := i; j > 0 && ds[j] < ds[j-1]; j-- {
			ds[j], ds[j-1] = ds[j-1], ds[j]
		}
	}
	med := ds[len(ds)/2]
	delay := time.Duration(float64(med) * 1.5)
	if delay < minRescueDelay {
		delay = minRescueDelay
	}
	if delay > maxRescueDelay {
		delay = maxRescueDelay
	}
	return delay
}

func (sc *adaptiveScheduler) effectiveLocked(se *schedExit, now time.Time, window time.Duration) float64 {
	if !se.active || se.enabledAt.IsZero() {
		return 0
	}
	cutoff := now.Add(-window)
	var bytes int64
	for _, sm := range se.samples {
		if !sm.at.Before(cutoff) {
			bytes += sm.bytes
		}
	}
	denom := now.Sub(se.enabledAt)
	if denom > window {
		denom = window
	}
	if denom < time.Second {
		denom = time.Second
	}
	if bytes <= 0 {
		return 0
	}
	return float64(bytes) * 8 / denom.Seconds() / 1e6
}

// refreshTargetLocked re-resolves the dynamic target from the freshest metadata,
// learned HTTP total length, playback rate and observed-consumption estimate.
func (sc *adaptiveScheduler) refreshTargetLocked(now time.Time) {
	progress, hasProg := sc.s.profiles.snapshotPlayback(sc.clientIP, sc.psid, sc.msid)
	if hasProg && progress.ItemID != "" && sc.m.hint.ItemID != "" && progress.ItemID != sc.m.hint.ItemID {
		hasProg = false
	}
	paused := hasProg && progress.Paused
	rate := 1.0
	if hasProg && progress.PlaybackRate > 0 {
		rate = normalizeRate(progress.PlaybackRate)
	}
	sc.lastPaused = paused
	// EBCache feedback is optional and strictly read-only. Cross-device v1
	// feedback is preferred when enabled and valid; otherwise the legacy local
	// loopback poller remains supported. Missing/stale or session-mismatched
	// feedback falls back to the independent static target.
	var fb CacheFeedback
	fbOK := false
	fbReason := "cache_feedback_not_configured"
	fbSource := ""
	mediaID := ""
	sessID := ""
	if sc.m != nil {
		mediaID = sc.m.id
	}
	if sc.sess != nil {
		sessID = sc.sess.id
	}
	crossConfigured := sc.cfg.CacheFeedbackServerEnabled && sc.s != nil && sc.s.crossFeedback != nil
	localConfigured := strings.TrimSpace(sc.cfg.CacheFeedbackURL) != "" && sc.s != nil && sc.s.cacheFB != nil
	if crossConfigured {
		fb, fbOK, fbReason = sc.s.crossFeedback.snapshotForSession(mediaID, sessID, now)
		if fbOK {
			fbSource = "cross_device"
		}
	}
	if !fbOK && localConfigured {
		lfb, lok, lreason := sc.s.cacheFB.snapshotFor(mediaID, now)
		if lok {
			fb, fbOK, fbReason, fbSource = lfb, true, "", "local_poll"
		} else if !crossConfigured {
			fbReason = lreason
		} else {
			fbReason = fbReason + ";local:" + lreason
		}
	}
	if !crossConfigured && !localConfigured {
		fbReason = "cache_feedback_not_configured"
	}
	if fbOK {
		// Feedback playback_rate is optional; apply it once and reuse the same
		// effective rate for protection time and target computation.
		if fb.PlaybackRate != nil && *fb.PlaybackRate > 0 {
			rate = normalizeRate(*fb.PlaybackRate)
		}
		if !fb.PlaybackActive || (fb.Paused != nil && *fb.Paused) {
			// EBCache reports the main playback reader is paused or no longer
			// active. Do not interpret falling throughput as bandwidth shortage.
			paused = true
		}
	}
	sc.lastPaused = paused
	switch {
	case paused:
		sc.progressState = "paused"
	case hasProg:
		sc.progressState = "ok"
	default:
		sc.progressState = "missing"
	}
	sc.trackProgressLocked(now, progress, hasProg, paused)
	base := sc.s.resolveTargetWithTotal(sc.clientIP, sc.m.hint, sc.rangeTotal, rate)
	if sc.mode == "smart" && base.TargetSource == "adaptive-reference" {
		est := sc.estimator.observe(now, progress, hasProg, paused)
		sc.learning = est
		if est.Mbps > 0 && !paused {
			t := est.Mbps * sc.cfg.SafetyFactor * rate
			if sc.cfg.MaxTargetMbps > 0 && t > sc.cfg.MaxTargetMbps {
				t = sc.cfg.MaxTargetMbps
			}
			base.BitrateMbps = est.Mbps
			base.BitrateSource = BitrateSourceObserved
			base.BitrateConfidence = est.Confidence
			base.TargetMbps = t
			base.TargetSource = "adaptive-learned"
			base.Mandatory = false
			base.PlaybackRate = rate
		}
	} else if sc.mode == "smart" {
		sc.learning = learningEstimate{Reason: "已有可信码率来源，无需消耗估算"}
	} else {
		sc.learning = learningEstimate{Reason: "非智能模式"}
	}
	sc.applyCacheWatermarkTargetLocked(now, &base, rate, fb, fbOK, fbReason)
	if fbOK {
		sc.dynFeedbackSource = fbSource
	}
	sc.target = base
}

// Desktop-aligned cache watermark multipliers for v0.6.0:
// extremely low 3.0x, low 2.0x, normal 1.5x, sufficient 1.2x.
var cacheWatermarkMultipliers = [4]float64{3.0, 2.0, 1.5, 1.2}

// applyCacheWatermarkTargetLocked converts EBCache contiguous forward cache
// bytes + trusted media bitrate into a protection duration and selects a
// dynamic bandwidth multiplier. EBCache never starts/stops lines; this only
// adjusts the target consumed by the existing adaptive scheduler.
//
// Watermark multiplier table (v0.6.0):
//
//	protection < 10s   -> 3.0x (升档立即生效)
//	10s..30s            -> 2.0x
//	30s..60s            -> 1.5x
//	> 60s               -> 1.2x (降档需滞回与延迟)
//
// Thresholds scale down when the configured cache capacity cannot hold 60s of
// the current bitrate, so high-bitrate media can still reach lower multipliers.
func (sc *adaptiveScheduler) applyCacheWatermarkTargetLocked(now time.Time, target *TargetInfo, rate float64, fb CacheFeedback, fbOK bool, fbReason string) {
	if target == nil {
		return
	}
	sc.dynSamples++
	wasValid := sc.dynFeedbackValid || sc.dynMultiplier > 0
	sc.dynFeedbackSource = ""
	sc.dynFeedbackValid = false
	sc.dynCacheFull = false
	if !fbOK {
		if wasValid {
			sc.dynLastShiftKind = "fallback"
			sc.dynLastShiftReason = "缓存反馈不可用（" + fbReason + "），恢复独立调度，不中断播放"
		}
		sc.dynTier = -1
		sc.dynPendingTier = 0
		sc.dynPendingSince = time.Time{}
		sc.dynProtectionSec = 0
		sc.dynMultiplier = 0
		sc.dynLastMult = 0
		sc.dynConsumptionMbps = 0
		sc.dynFeedbackReason = fbReason
		sc.dynTargetReason = "缓存水位反馈不可用（" + fbReason + "），按固定倍率独立调度"
		return
	}
	bitrate := 0.0
	bitrateSrc := ""
	if target.BitrateMbps > 0 && target.BitrateSource != BitrateSourceUnknown &&
		target.BitrateSource != "adaptive-reference" && target.BitrateConfidence >= 0.60 {
		bitrate = target.BitrateMbps
		bitrateSrc = target.BitrateSource
	} else if fb.EstimatedBitrateMbps != nil && *fb.EstimatedBitrateMbps > 0 {
		bitrate = *fb.EstimatedBitrateMbps
		bitrateSrc = "cache-feedback"
	}
	if bitrate <= 0 {
		if wasValid {
			sc.dynLastShiftKind = "fallback"
			sc.dynLastShiftReason = "缓存反馈缺少可信码率，恢复独立调度，不中断播放"
		}
		sc.dynTier = -1
		sc.dynPendingTier = 0
		sc.dynProtectionSec = 0
		sc.dynMultiplier = 0
		sc.dynLastMult = 0
		sc.dynConsumptionMbps = 0
		sc.dynFeedbackReason = "bitrate_untrusted"
		sc.dynTargetReason = "缓存水位反馈缺少可信码率，按固定倍率独立调度"
		return
	}
	if rate <= 0 {
		rate = 1.0
	}
	if fb.ContiguousForwardBytes < 0 {
		fb.ContiguousForwardBytes = 0
	}
	// Use the actual effective forward high-watermark boundary for protection
	// and tier scaling (fallback to capacity only for legacy feedback payloads).
	highBytes := fb.ForwardHighWatermarkBytes
	if highBytes <= 0 {
		highBytes = fb.CacheCapacityBytes
	}
	if highBytes <= 0 {
		if wasValid {
			sc.dynLastShiftKind = "fallback"
			sc.dynLastShiftReason = "缓存反馈缺少前向高水位，恢复独立调度，不中断播放"
		}
		sc.dynTier = -1
		sc.dynPendingTier = 0
		sc.dynProtectionSec = 0
		sc.dynMultiplier = 0
		sc.dynLastMult = 0
		sc.dynConsumptionMbps = 0
		sc.dynFeedbackReason = "high_watermark_missing"
		sc.dynTargetReason = "缓存反馈缺少前向高水位，按固定倍率独立调度"
		return
	}
	// Single basis for protection time, target bandwidth and multiplier:
	// consumption = media bitrate * playback rate. Never multiply twice.
	consumptionMbps := bitrate * rate
	protSec := float64(fb.ContiguousForwardBytes) * 8 / (consumptionMbps * 1e6)
	maxProtectionSec := float64(highBytes) * 8 / (consumptionMbps * 1e6)
	// Scale the 10/30/60s tier boundaries from the real forward high watermark.
	// Keep the top boundary at most ~78% of the high watermark (the 15% drain
	// hysteresis margin), so high-bitrate media can always reach tier 3.
	scale := maxProtectionSec * 0.90 / (60.0 * 1.15)
	if scale > 1.0 {
		scale = 1.0
	}
	if scale <= 0 {
		scale = 0.001
	}
	t10, t30, t60 := 10*scale, 30*scale, 60*scale
	// Defensive cap: the highest boundary must never exceed the real forward
	// high-watermark protection duration.
	if t60 > maxProtectionSec {
		t60 = maxProtectionSec
		if t30 > t60 {
			t30 = t60
		}
		if t10 > t30 {
			t10 = t30
		}
	}
	tier := 0
	switch {
	case protSec < t10:
		tier = 0
	case protSec < t30:
		tier = 1
	case protSec < t60:
		tier = 2
	default:
		tier = 3
	}
	prevTier := sc.dynTier
	if sc.dynTier < 0 {
		sc.dynTier = tier
		sc.dynPendingTier = 0
		sc.dynPendingSince = time.Time{}
	} else if tier < sc.dynTier {
		// Raise target immediately when cache protection is insufficient.
		sc.dynTier = tier
		sc.dynPendingTier = 0
		sc.dynPendingSince = time.Time{}
	} else if tier > sc.dynTier {
		// Lower target only after a sustained margin across the boundary.
		upperBoundary := t60
		switch sc.dynTier {
		case 0:
			upperBoundary = t10
		case 1:
			upperBoundary = t30
		case 2:
			upperBoundary = t60
		}
		if protSec >= upperBoundary*1.15 {
			if sc.dynPendingTier != tier {
				sc.dynPendingTier = tier
				sc.dynPendingSince = now
			} else if now.Sub(sc.dynPendingSince) >= 15*time.Second {
				sc.dynTier = tier
				sc.dynPendingTier = 0
				sc.dynPendingSince = time.Time{}
			}
		} else {
			sc.dynPendingTier = 0
			sc.dynPendingSince = time.Time{}
		}
	} else {
		sc.dynPendingTier = 0
		sc.dynPendingSince = time.Time{}
	}
	if sc.dynTier < 0 {
		sc.dynTier = 0
	}
	if sc.dynTier > 3 {
		sc.dynTier = 3
	}
	mult := cacheWatermarkMultipliers[sc.dynTier]
	if prevTier >= 0 && prevTier != sc.dynTier {
		oldMult := cacheWatermarkMultipliers[prevTier]
		if sc.dynTier < prevTier {
			sc.dynLastShiftKind = "upgrade"
			sc.dynLastShiftReason = fmt.Sprintf("缓存保护 %.1fs 低于分界，提升目标倍率 %.2f×→%.2f×（升档）", protSec, oldMult, mult)
		} else {
			sc.dynLastShiftKind = "downgrade"
			sc.dynLastShiftReason = fmt.Sprintf("缓存保护 %.1fs 持续高于分界 15%% 且满 15s，降低目标倍率 %.2f×→%.2f×（降档）", protSec, oldMult, mult)
		}
	}
	targetMbps := consumptionMbps * mult
	if sc.cfg.MaxTargetMbps > 0 && targetMbps > sc.cfg.MaxTargetMbps {
		targetMbps = sc.cfg.MaxTargetMbps
	}
	if sc.dynLastMult > 0 && math.Abs(mult-sc.dynLastMult) > 0.05 {
		sc.dynMultChanges++
	}
	sc.dynLastMult = mult
	target.BitrateMbps = bitrate
	if bitrateSrc != "" {
		target.BitrateSource = bitrateSrc
	}
	target.PlaybackRate = rate
	target.TargetMbps = targetMbps
	target.TargetSource = "cache-feedback"
	target.Mandatory = true
	sc.dynFeedbackValid = true
	sc.dynProtectionSec = protSec
	sc.dynMultiplier = mult
	sc.dynConsumptionMbps = consumptionMbps
	sc.dynHighBytes = highBytes
	sc.dynLowBytes = fb.ForwardLowWatermarkBytes
	sc.dynCacheSessionID = fb.SessionID
	if fb.StarvationCount > sc.dynStarveCount {
		sc.dynStarveCount = fb.StarvationCount
	}
	if fb.ReconnectCount > sc.dynReconnectCount {
		sc.dynReconnectCount = fb.ReconnectCount
	}
	sc.dynValidSamples++
	sc.dynProtSum += protSec
	if sc.dynValidSamples == 1 || protSec < sc.dynProtMin {
		sc.dynProtMin = protSec
	}
	sc.dynFeedbackReason = ""
	// Cache-full is judged against the real forward high-watermark boundary,
	// never the raw cache capacity. A small 5% tolerance covers EBCache's
	// block-aligned stop just below/at its configured high watermark.
	if fb.ContiguousForwardBytes*100 >= highBytes*95 || (fb.ForwardHighWatermarkBytes > 0 && fb.ContiguousForwardBytes >= fb.ForwardHighWatermarkBytes) {
		sc.dynCacheFull = true
	}
	cappedNote := ""
	if sc.cfg.MaxTargetMbps > 0 && consumptionMbps*mult > sc.cfg.MaxTargetMbps+0.001 {
		cappedNote = fmt.Sprintf("；受最大目标 %.2f Mbps 限制", sc.cfg.MaxTargetMbps)
	}
	sc.dynTargetReason = fmt.Sprintf("保护 %.1fs（消费 %.2f Mbps=码率 %.2f×%.2fx；水位上限 %.1fs→分界 %.1f/%.1f/%.1fs；倍率 %.2f×/%.2f×/%.2f×/%.2f×）→ 目标 %.2f Mbps（%.2f×消费）%s",
		protSec, consumptionMbps, bitrate, rate, maxProtectionSec, t10, t30, t60,
		cacheWatermarkMultipliers[0], cacheWatermarkMultipliers[1],
		cacheWatermarkMultipliers[2], cacheWatermarkMultipliers[3], targetMbps, mult, cappedNote)
	if sc.dynCacheFull {
		sc.dynTargetReason += "；缓存已达前向高水位，不因下游背压触发升档"
	}
}

// trackProgressLocked records whether the client's media position is actually
// moving forward. A stale/unchanged position or pause is not playback demand.
func (sc *adaptiveScheduler) trackProgressLocked(now time.Time, p playbackState, hasProg, paused bool) {
	if !hasProg || paused {
		sc.progressAdvancing = false
		return
	}
	if p.HasPosition {
		if sc.lastProgAt.IsZero() || p.UpdatedAt.After(sc.lastProgAt) || p.PositionTicks != sc.lastProgTicks {
			if sc.lastProgPosition > 0 {
				delta := p.PositionTicks - sc.lastProgPosition
				if delta < 0 || delta > int64(15*time.Second) {
					sc.lastSeekAt = now
				}
			}
			if sc.lastProgPosition == 0 {
				sc.lastProgPosition = p.PositionTicks
			}
			if !sc.lastProgAt.IsZero() && p.PositionTicks > sc.lastProgPosition {
				adv := p.UpdatedAt
				if adv.IsZero() {
					adv = now
				}
				sc.lastProgAdvanceAt = adv
			}
			sc.lastProgPosition = p.PositionTicks
			sc.lastProgTicks = p.PositionTicks
			if p.UpdatedAt.After(sc.lastProgAt) {
				sc.lastProgAt = p.UpdatedAt
			}
		}
	}
	const progressAdvanceTTL = 20 * time.Second
	sc.progressAdvancing = !sc.lastProgAdvanceAt.IsZero() && now.Sub(sc.lastProgAdvanceAt) <= progressAdvanceTTL
}

// balancedPlanLocked builds the Water-Filling plan for balanced mode. Unknown
// capacity gets the full target as a controlled learning allowance, never 0.
func (sc *adaptiveScheduler) balancedPlanLocked(now time.Time, target float64, eff map[string]float64, drainExclude bool) (active []*schedExit, assigned []float64, maxed bool) {
	for _, se := range sc.order {
		if !se.active || (drainExclude && sc.drain.active && se == sc.drain.target) {
			continue
		}
		active = append(active, se)
	}
	if len(active) == 0 || target <= 0 {
		return active, assigned, false
	}
	caps := make([]float64, len(active))
	for i, se := range active {
		c := sc.reliableCapacityLocked(se, now, eff[se.e.Name])
		if c <= 0 || c != c {
			c = target // unknown: allow the active line a fair learning share
		}
		caps[i] = c
	}
	assigned = balancedAllocation(target, caps)
	maxed = true
	for i, se := range active {
		full := se.inflight >= sc.cfg.ExitConcurrency
		// A line counts as maxed when it delivers its assigned share, or when
		// its slots are full and it is at least close to the assignment.
		if eff[se.e.Name] >= assigned[i]*0.85 || (full && eff[se.e.Name] >= assigned[i]*0.75) {
			continue
		}
		maxed = false
		break
	}
	return active, assigned, maxed
}

// evaluate runs every ~300ms from the background scheduler loop. It never
// blocks on I/O and never starts goroutines.
func (sc *adaptiveScheduler) hasActiveLowerLocked(se *schedExit) bool {
	if se == nil {
		return false
	}
	for _, other := range sc.order {
		if other.active && other.e.Priority > se.e.Priority {
			return true
		}
	}
	return false
}

// applySupplementQuotasLocked implements supplement-mode priority allocation.
// The two highest-priority active lines (P1+P2 core) are unlimited so they
// always aggregate together toward the dynamic target. Optional lines (P3/P4)
// are planned against the remaining gap after the core's confirmed/estimated
// capacity. A capacity learner or quota-constrained optional line gets the full
// remaining gap so an artificial quota cannot hide its capacity. When an
// optional tier is active and shortage persists, a confirmed core line gets a
// periodic controlled re-probe above its confirmed capacity.
func (sc *adaptiveScheduler) applySupplementQuotasLocked(now time.Time, gateTarget float64, eff map[string]float64, shortage bool) {
	// Dynamic headroom is a transient smart-mode margin for the core pair; the
	// optional tiers size their share against the real dynamic target so they do
	// not inflate quotas above the actual bitrate requirement.
	quotaTarget := gateTarget
	if sc.target.TargetMbps > 0 && sc.target.TargetSource != "adaptive-reference" && quotaTarget > sc.target.TargetMbps {
		quotaTarget = sc.target.TargetMbps
	}
	core := sc.coreSetLocked()
	// Quotas for optional tiers are based on what the core is delivering right
	// now, not on historical confirmed/peak capacity. Historical capacity stays
	// useful for steady-state learning, but must not pretend the current gap is
	// already covered during a shortage or rescue.
	coreEff := 0.0
	for _, se := range sc.order {
		if !se.active || !core[se] {
			continue
		}
		cover := eff[se.e.Name]
		if !shortage {
			// Outside an active shortage, confirmed capacity is allowed for
			// ordinary steady-state allocation. During shortage/rescue only
			// measured current throughput may offset the gap.
			if cap := sc.confirmedCapacityLocked(se, now); cap > cover {
				cover = cap
			}
		}
		coreEff += cover
	}
	if quotaTarget <= 0 {
		quotaTarget = 0
	}
	if coreEff > quotaTarget {
		coreEff = quotaTarget
	}
	minTrial := math.Max(0.5, quotaTarget*0.02)
	if minTrial > quotaTarget {
		minTrial = quotaTarget
	}
	optionalEff := 0.0
	for _, se := range sc.order {
		if !se.active {
			continue
		}
		if sc.drain.active && se == sc.drain.target {
			se.quotaMbps = 0
			if se.gate != nil {
				se.gate.resetForGap(now, false, 0)
			}
			continue
		}
		if core[se] {
			se.quotaMbps = 0
			if se.gate != nil {
				se.gate.setUnlimited(true, now)
			}
			continue
		}
		if se.gate == nil {
			continue
		}
		se.gate.setUnlimited(false, now)
		e := eff[se.e.Name]
		remaining := quotaTarget - coreEff - optionalEff
		if remaining < 0 {
			remaining = 0
		}
		quotaLimited := sc.gateQuotaLimitedLocked(se, e, now)
		freshlyActivated := !sc.started.IsZero() && se.enabledAt.After(sc.started) && now.Sub(se.enabledAt) <= 2*time.Second
		learning := se.capacityLearning || (!se.capacityConfirmed && e <= 0.05)
		desired := remaining
		if shortage && (freshlyActivated || learning || quotaLimited) {
			// New/learning/quota-constrained optional lines receive a real trial
			// allowance when there is a genuine shortage. This prevents "active
			// but zero quota" starvation without manufacturing traffic when
			// there is no demand.
			trial := math.Max(minTrial, quotaTarget*0.20)
			if trial > quotaTarget {
				trial = quotaTarget
			}
			if desired < trial {
				desired = trial
			}
		}
		if shortage && desired < minTrial && quotaTarget > 0 {
			desired = minTrial
		}
		// A line whose throughput is already observed may be bounded by its own
		// current/recent capacity, but never below its measured throughput: a
		// stale low historical estimate must not lock it out.
		if planCap := sc.planningCapacityLocked(se, now, e); planCap > 0 && (e > 0.05 || !shortage) {
			if planCap < e {
				planCap = e
			}
			if desired > planCap {
				desired = planCap
			}
		}
		if shortage && desired < minTrial && quotaTarget > 0 {
			desired = minTrial
		}
		if desired > quotaTarget {
			desired = quotaTarget
		}
		quota := desired
		if se.quotaMbps > 0 && desired < se.quotaMbps {
			// Increases are immediate; decreases are smoothed so a single noisy
			// tick does not cut a contributing line to zero.
			quota = se.quotaMbps*0.60 + desired*0.40
			if quota < desired {
				quota = desired
			}
		}
		if shortage && quota < minTrial && quotaTarget > 0 {
			quota = minTrial
		}
		if quota > quotaTarget {
			quota = quotaTarget
		}
		se.quotaMbps = quota
		se.gate.setRate(quota*1e6/8.0, now)
		if freshlyActivated {
			// Seed one bounded chunk worth of tokens so the line can claim a real
			// task immediately rather than starving behind the token bucket.
			se.gate.prime(now, float64(sc.cfg.ChunkSize()))
		}
		optionalEff += e
		if optionalEff > quotaTarget {
			optionalEff = quotaTarget
		}
	}
}

// supplementReadyForUpgradeLocked is the v0.5.10 supplement-mode upgrade gate.
// Every active higher-priority line must pass through one of five states:
//   - quota_limited: its token bucket, not its line capacity, is restricting
//     admission; expand its quota instead of activating another tier.
//   - capacity_learning: not enough clean fully-supplied observation yet.
//   - transient_jitter: a slow chunk or completion gap reset the observation.
//   - underutilized / no demand: it was not given enough tasks to prove capacity.
//   - saturated at confirmed capacity: clean continuous observation with full
//     task supply, no quota limit and no local bottleneck.
//
// Only when every active line is in the last state may a new lower-priority
// tier cover a real remaining gap. Fault handling remains in the existing
// health/verification/cooldown path (line removed from the active set).
func (sc *adaptiveScheduler) supplementReadyForUpgradeLocked(now time.Time, goalMbps float64, eff map[string]float64, demandOK, localLimited bool) (bool, string) {
	if !demandOK || localLimited {
		for _, se := range sc.order {
			if se.active {
				se.saturationSince = time.Time{}
				se.saturationEff = 0
			}
		}
		return false, "no_demand_or_local_limited"
	}
	if sc.drain.active {
		return false, "draining_lower_tier"
	}
	sc.noteLineJitterLocked(now)
	active := 0
	allReady := true
	var blockers []string
	covered := 0.0
	for _, se := range sc.order {
		if !se.active {
			continue
		}
		active++
		e := eff[se.e.Name]
		obsWin := sc.observationWindowFor(se, e)
		cov := sc.confirmedCapacityLocked(se, now)
		quotaLimited := sc.gateQuotaLimitedLocked(se, e, now)
		full := se.inflight >= sc.cfg.ExitConcurrency

		if quotaLimited {
			if se.quotaLimitedSince.IsZero() {
				se.quotaLimitedSince = now
			}
			allReady = false
			blockers = append(blockers, fmt.Sprintf("P%d=quota_limited", se.e.Priority))
			se.saturationSince = time.Time{}
			se.saturationEff = 0
			se.underUsedSince = time.Time{}
			covered += cov
			continue
		}
		se.quotaLimitedSince = time.Time{}

		if !full {
			if se.underUsedSince.IsZero() {
				se.underUsedSince = now
			}
			if now.Sub(se.underUsedSince) >= adaptiveEvalInterval {
				se.saturationSince = time.Time{}
				se.saturationEff = 0
			}
			allReady = false
			blockers = append(blockers, fmt.Sprintf("P%d=underutilized", se.e.Priority))
			covered += cov
			continue
		}
		se.underUsedSince = time.Time{}

		if e <= 0.2 {
			allReady = false
			blockers = append(blockers, fmt.Sprintf("P%d=no_throughput", se.e.Priority))
			se.saturationSince = time.Time{}
			se.saturationEff = 0
			covered += cov
			continue
		}
		if !se.lastJitterAt.IsZero() && now.Sub(se.lastJitterAt) < obsWin {
			allReady = false
			blockers = append(blockers, fmt.Sprintf("P%d=jitter", se.e.Priority))
			se.saturationSince = time.Time{}
			se.saturationEff = 0
			covered += cov
			continue
		}
		if se.saturationSince.IsZero() {
			se.saturationSince = now
			se.saturationEff = e
		} else {
			se.saturationEff = se.saturationEff*0.8 + e*0.2
		}
		if now.Sub(se.saturationSince) < obsWin {
			allReady = false
			blockers = append(blockers, fmt.Sprintf("P%d=observing", se.e.Priority))
			covered += cov
			continue
		}
		if se.capacityLearning || cov <= 0 {
			// Clean continuous observation: confirm the capacity estimate built
			// from individual chunk samples (fall back to effective throughput
			// for synthetic tests that never record chunk samples).
			if se.capacityMbps <= 0 {
				se.capacityMbps = e
			}
			se.capacityConfidence = 1
			se.capacityUpdatedAt = now
			se.capacitySamples++
			se.capacityConfirmed = true
			se.capacityLearning = false
			cov = se.capacityMbps
		}
		covered += cov
	}
	if active == 0 {
		return false, "no_active_lines"
	}
	if !allReady {
		return false, strings.Join(blockers, ",")
	}
	if goalMbps > 0 {
		gap := goalMbps - covered
		if gap <= 0.5 {
			return false, "existing_capacity_already_covers_target"
		}
	}
	return true, "existing_lines_saturated_at_confirmed_capacity"
}

// emitUpgradeDiagnosticLocked writes one sanitized, rate-limited diagnostic
// before a new lower-priority line is enabled. It intentionally records only
// priority numbers and numeric metrics (no exit names/labels, no URLs and no
// user credentials) so it is safe for logs and the admin event ring.
func (sc *adaptiveScheduler) emitUpgradeDiagnosticLocked(now time.Time, cand *schedExit, target TargetInfo, ordered, totalEff, goalMbps float64, eff map[string]float64, blocker string) {
	if cand == nil {
		return
	}
	if goalMbps <= 0 {
		goalMbps = target.TargetMbps
	}
	if goalMbps <= 0 {
		goalMbps = float64(sc.cfg.FallbackBitrateMbps)
	}
	key := fmt.Sprintf("P%d|%.0f|%s", cand.e.Priority, ordered, blocker)
	if key == sc.lastUpgradeDiag && now.Sub(sc.lastUpgradeDiagAt) < 2*time.Second {
		return
	}
	sc.lastUpgradeDiag = key
	sc.lastUpgradeDiagAt = now
	covered := 0.0
	for _, se := range sc.order {
		if !se.active {
			continue
		}
		e := eff[se.e.Name]
		cov := sc.confirmedCapacityLocked(se, now)
		if lb := sc.capacityLowerBoundLocked(se, now, e); lb > cov {
			cov = lb
		}
		covered += cov
	}
	var b strings.Builder
	fmt.Fprintf(&b, "升档诊断 candidate=P%d target_mbps=%.2f ordered_mbps=%.2f total_effective_mbps=%.2f gap_mbps=%.2f blocker=%s; existing:",
		cand.e.Priority, goalMbps, round2(ordered), round2(totalEff), math.Max(0, goalMbps-covered), blocker)
	for _, se := range sc.order {
		if !se.active {
			continue
		}
		e := eff[se.e.Name]
		allocated := "unlimited"
		quotaLimited := false
		limited := se.gate != nil && !se.gate.isUnlimited()
		if limited {
			q := se.gate.currentRateMbps()
			allocated = fmt.Sprintf("%.2f", round2(q))
			quotaLimited = sc.gateQuotaLimitedLocked(se, e, now)
		}
		learning := se.capacityLearning || (sc.confirmedCapacityLocked(se, now) <= 0 && se.capacitySamples > 0)
		satState := "observing"
		switch {
		case quotaLimited:
			satState = "quota_limited"
		case learning:
			satState = "capacity_learning"
		case se.saturationSince.IsZero() || e <= 0.2:
			satState = "idle_or_observing"
		case now.Sub(se.saturationSince) >= sc.saturationWindow():
			satState = "saturated"
		}
		estCap := sc.confirmedCapacityLocked(se, now)
		if estCap <= 0 {
			estCap = se.capacityMbps
		}
		fmt.Fprintf(&b, " P%d{estimated_capacity_mbps=%.2f capacity_confidence=%.2f allocated_mbps=%s effective_mbps=%.2f inflight=%d quota_limited=%t capacity_learning=%t saturation_state=%s};",
			se.e.Priority, round2(estCap), round2(sc.capacityConfidenceLocked(se, now)), allocated, round2(e), se.inflight, quotaLimited, learning, satState)
	}
	fmt.Fprintf(&b, " reason=next_tier_needed_after_existing_lines_cannot_cover_remaining_gap")
	sc.emit("upgrade-diagnostic", b.String())
}

func (sc *adaptiveScheduler) evaluate(now time.Time) AdaptiveReport {
	sc.mu.Lock()
	if sc.closed || (sc.ctx != nil && sc.ctx.Err() != nil) {
		rep := sc.report
		sc.mu.Unlock()
		return rep
	}
	sc.lastTick = now
	if sc.mode == "legacy" {
		sc.refreshTargetLocked(now)
		sc.updateReportLocked(now, "demand", sc.sess.recentDeliveredMbps(now, 3*time.Second), 0, 0, 0, "observing", "legacy", false)
		rep := sc.report
		sc.wakeLocked()
		sc.mu.Unlock()
		return rep
	}
	sc.refreshTargetLocked(now)

	busyNow := sc.sess.writerBusyTotalNanos()
	headNow := sc.sess.headWaitTotalNanos()
	wall := now.Sub(sc.prevEval)
	var busyRatio float64
	if !sc.prevEval.IsZero() && wall > 0 {
		busyDelta := busyNow - sc.prevBusyNanos
		if busyDelta < 0 {
			busyDelta = 0
		}
		busyRatio = float64(busyDelta) / float64(wall.Nanoseconds())
	}
	if sc.prevEval.IsZero() || wall >= 250*time.Millisecond {
		sc.prevEval = now
		sc.prevBusyNanos = busyNow
	}
	waitRatio := sc.recordHeadWaitLocked(now, headNow)

	// Explicit demand states. A slow sequential writer serving a player at
	// playback speed spends most of its time blocked in Write even when the
	// player is actively consuming and the proxy has no surplus buffer. Treating
	// that as "no demand" both cancels upgrades and releases lines that are
	// still needed. Only a full proxy window with no head-of-line wait proves
	// we are ahead of the client; only then may write blocking mean backpressure.
	ownBuf := sc.sess.bufferedBytes()
	winBytes := sc.cfg.WindowBytes()
	cacheFull := winBytes > 0 && ownBuf*100 >= winBytes*80 && waitRatio < 0.15
	bp := cacheFull && (sc.sess.writerStallDuration() >= 900*time.Millisecond ||
		(wall >= 250*time.Millisecond && busyRatio >= 0.65))
	clientLimited := cacheFull && wall >= 250*time.Millisecond && busyRatio >= 0.45
	bst := sc.s.bufferStats()
	localLimited := false
	if bst.LimitBytes > 0 && bst.UsedBytes*100 >= bst.LimitBytes*95 {
		// If this session itself holds most of the budget because of its window
		// cap, that is cache-full (backpressure-ish); otherwise it is shared
		// local resource pressure from other sessions.
		if !(winBytes > 0 && ownBuf*100 >= winBytes*85) {
			localLimited = true
		}
	}
	state := "demand"
	switch {
	case sc.lastPaused:
		state = "paused"
	case localLimited:
		state = "local_resource"
	case cacheFull && bp:
		state = "backpressure"
	case cacheFull:
		state = "cached"
	}
	ready := now.Sub(sc.started) >= sc.cfg.StartWindow()
	if state == "demand" && !ready {
		state = "startup"
	}
	if sc.dynCacheFull && (state == "demand" || state == "startup") {
		state = "cached"
	}
	sc.lastDemandState = state
	sc.demandDetail = classifyDemandDetail(state, sc.progressState, sc.progressAdvancing, !sc.lastSeekAt.IsZero() && now.Sub(sc.lastSeekAt) <= 5*time.Second)

	// Keep active verified lines fresh: start a background consistency probe
	// before the 2-minute validation TTL expires. The line keeps serving while
	// the probe runs; a mismatch result may still revoke it below.
	if sc.m != nil && sc.m.lazyVerify {
		for _, se := range sc.order {
			if sc.needsActiveVerificationRefreshLocked(se, now) {
				sc.startExitVerificationLocked(se, now, true)
			}
		}
	}
	// Keep active unverified lines retrying after a transient canceled probe.
	// Without this, a canceled P2 verification can leave P2 on standby while
	// lower-priority P3/P4 carry the stream for the whole session.
	if sc.m != nil && sc.m.lazyVerify {
		for _, se := range sc.order {
			if se.active && !se.verified && se.verifyState == "" && se.e.healthyNow() && !se.e.inCooldown() &&
				!now.Before(se.verifyRetryAfter) {
				sc.startExitVerificationLocked(se, now, false)
			}
		}
	}
	// Remove failed/cooling or unverified active lines. Expired lazy
	// verification is re-checked asynchronously before the line may return.
	changed := false
	for _, se := range sc.order {
		if !se.active {
			continue
		}
		if sc.startupBurst && sc.m != nil && sc.m.lazyVerify && se.e.healthyNow() && !se.e.inCooldown() &&
			!se.verified && se.verifyState != "rejected" &&
			(se.verifyState == "verifying" || now.Before(se.verifyRetryAfter)) {
			// Keep the burst pool alive while parallel entity verification is
			// in flight or waiting for a short retry; the line becomes
			// selectable as soon as it passes.
			continue
		}
		if se.e.inCooldown() || !se.e.healthyNow() || (sc.m != nil && sc.m.lazyVerify && !sc.canUseExitLocked(se, now)) {
			if sc.validation.active && sc.validation.candidate == se {
				sc.validation = validationState{}
			}
			if sc.drain.active && sc.drain.target == se {
				sc.drain = drainState{}
			}
			sc.deactivateLocked(se, "standby: health or media verification unavailable", now)
			changed = true
		}
	}
	// Never leave the session below the P1+P2 aggregation floor; verify first
	// rather than activating an unchecked standby.
	if sc.ensureMinimumCoreLocked(now) {
		changed = true
	}
	// Re-admit a recovered higher-priority line above the current lowest active
	// one in its original priority position.
	maxActivePriority := 0
	for _, se := range sc.order {
		if se.active && se.e.Priority > maxActivePriority {
			maxActivePriority = se.e.Priority
		}
	}
	for _, se := range sc.order {
		if se.active || se.e.Priority >= maxActivePriority {
			continue
		}
		if !se.noBenefitUntil.IsZero() && now.Before(se.noBenefitUntil) {
			continue
		}
		if !sc.canUseExitLocked(se, now) {
			// Higher-priority standby lines must retry verification even if
			// their first probe was canceled/failed and they never obtained a
			// verified timestamp. Otherwise P2 can stay on standby while P3/P4
			// remain active, violating the P4->P3->P2 stop order.
			if sc.m != nil && sc.m.lazyVerify && se.verifyState == "" && se.e.healthyNow() && !se.e.inCooldown() && !now.Before(se.verifyRetryAfter) {
				sc.startExitVerificationLocked(se, now, se.verified)
			}
			continue
		}
		se.active = true
		se.enabledAt = now
		se.reason = "higher-priority line recovered"
		if se.gate != nil {
			se.gate.setUnlimited(true, now)
		}
		if sc.drain.active {
			sc.clearDrainLocked(now, "drain canceled: higher-priority line recovered")
		}
		changed = true
		sc.lastReason = fmt.Sprintf("P%d（%s）恢复健康，按原优先级回归与接管", se.e.Priority, se.e.Name)
		sc.emit("schedule-recover", sc.lastReason)
		sc.shortageSince = time.Time{}
		sc.stableSince = time.Time{}
		break
	}

	// Pause/local-resource states: never upgrade. A real pause releases lower
	// priority lines after a short grace so no resources are held; a full proxy
	// window with no HOL wait (cached/backpressure) falls through so drain
	// probes can still finish, and lower lines are kept until higher-priority
	// lines are proven sufficient. Buffering at playback speed must never be
	// mistaken for "no demand" and strip away needed capacity.
	if state == "paused" || state == "local_resource" {
		if sc.startupBurst {
			sc.endStartupBurstLocked(now, "起播爆发结束：进入 "+state+" 状态")
			changed = true
		}
		if sc.validation.active {
			// Inconclusive because demand disappeared; do not penalize the exit.
			sc.cancelValidationLocked("validation canceled: no active demand", false, now)
		}
		if sc.drain.active {
			sc.clearDrainLocked(now, "drain canceled: no active demand")
		}
		sc.shortageSince = time.Time{}
		sc.stableSince = time.Time{}
		if sc.nonDemandSince.IsZero() {
			sc.nonDemandSince = now
		}
		releaseGrace := 1500 * time.Millisecond
		if state == "paused" && sc.activeCountLocked() > minimumCoreLines && now.Sub(sc.nonDemandSince) >= releaseGrace {
			keep := sc.coreSetLocked()
			released := 0
			for _, se := range sc.order {
				if se.active && !keep[se] {
					sc.deactivateLocked(se, "standby: released during "+state, now)
					released++
				}
			}
			if released > 0 {
				changed = true
				var kept []int
				for _, se := range sc.order {
					if se.active {
						se.reason = "kept during " + state
						kept = append(kept, se.e.Priority)
					}
				}
				sc.lastReason = fmt.Sprintf("暂停/停止期间无下载需求，已释放 %d 条线路，保留基础聚合线路 P%v", released, kept)
				sc.emit("schedule-downgrade", sc.lastReason)
				sc.nonDemandSince = now
			}
		}
		supply, tstatus := stateSupplyAndStatus(state, false, false)
		sc.updateReportLocked(now, state, sc.sess.recentDeliveredMbps(now, 3*time.Second),
			sc.totalEffectiveLocked(now), waitRatio, busyRatio, supply, tstatus, changed)
		sc.lastReportExtras(now, state, waitRatio, busyRatio)
		rep := sc.report
		if changed {
			sc.wakeLocked()
		}
		sc.mu.Unlock()
		return rep
	}
	if state == "backpressure" || state == "cached" {
		// With a full proxy window and no HOL wait, a pending upgrade validation
		// is inconclusive: do not penalize the candidate exit. Remember since
		// when we have been ahead of the client so a short full-buffer spell does
		// not erase otherwise sustained shortage evidence.
		if sc.validation.active {
			sc.cancelValidationLocked("validation canceled: buffer full", false, now)
		}
		if sc.nonDemandSince.IsZero() {
			sc.nonDemandSince = now
		}
	} else {
		sc.nonDemandSince = time.Time{}
	}
	// When genuine download demand resumes, clear the stale "kept during
	// paused/backpressure" reason left by a previous non-demand release so the
	// panel reflects the current role of the top-priority line accurately.
	if top := sc.highestActiveLocked(); top != nil && strings.HasPrefix(top.reason, "kept during ") {
		top.reason = "highest-priority active exit"
	}
	if state == "startup" {
		// Startup/rebuffer: no fixed blanket freeze and no fixed fallback chase.
		// A controlled upgrade still requires sustained key-chunk wait and real
		// download demand below, gated by the same UpgradeWait window.
		if sc.validation.active && !sc.progressAdvancing && sc.progressState == "missing" {
			// keep validation; missing progress is not automatically a fault
		}
	}

	// Active demand path.
	window := 3 * time.Second
	eff := make(map[string]float64, len(sc.order))
	var totalEff float64
	for _, se := range sc.order {
		v := sc.effectiveLocked(se, now, window)
		eff[se.e.Name] = v
		if se.active {
			totalEff += v
		}
	}
	ordered := sc.sess.recentDeliveredMbps(now, 3*time.Second)
	holEvidence := waitRatio >= 0.20
	target := sc.target
	mandatory := target.Mandatory && target.TargetMbps > 0
	learned := target.TargetSource == "adaptive-learned" && target.TargetMbps > 0

	var shortage bool
	switch {
	case mandatory:
		shortage = ordered < target.TargetMbps*0.92
		if state == "startup" && ordered <= 0.05 && !holEvidence {
			// No delivery signal yet during buffering: not a shortage.
			shortage = false
		}
	case learned:
		shortage = holEvidence && ordered < target.TargetMbps*0.95
	default:
		// Unknown bitrate: fallback is only a reference. Progress advancement is
		// one strong signal, not a universal precondition:
		//  - normal playback: HOL wait + real ordered demand;
		//  - startup/seek rebuffer: sustained HOL + real ordered/total supply;
		//  - probable stall (progress reports exist but stop advancing): allow a
		//    bounded validation when there is genuine transfer pressure;
		//  - no progress reports: allow limited validation from transport state
		//    (HOL wait + real ordered bytes + upstream throughput deficit).
		switch {
		case sc.progressAdvancing:
			shortage = holEvidence && ordered > 0.05
		case sc.progressState == "missing":
			upstreamGap := totalEff > 0.05 && ordered < totalEff*0.75
			shortage = holEvidence && waitRatio >= 0.30 && ordered > 0.05 &&
				(upstreamGap || (state == "startup" && totalEff > 0.05))
		default: // progress reports exist but are stalled
			upstreamGap := totalEff > 0.05 && ordered < totalEff*0.75
			shortage = holEvidence && ordered > 0.05 && totalEff > 0.05 && upstreamGap
		}
	}
	shortage = shortage && !clientLimited && !sc.lastPaused && !localLimited && !sc.dynCacheFull &&
		state != "paused" && state != "backpressure" && state != "local_resource" && state != "cached"

	// Startup burst: during the first moments of playback all healthy lines
	// run unlimited in parallel so the player gets its initial buffer without
	// waiting through sequential probes/validation windows. Once target
	// delivery or a full proxy window is sustained, normal priority quotas
	// resume and the existing controlled drain trims P4 -> P3 -> P2.
	if sc.startupBurst {
		goal := target.TargetMbps
		if goal <= 0 {
			goal = float64(sc.cfg.FallbackBitrateMbps)
		}
		// Hard cap: startup burst is an aggressive start, not a permanent
		// unlimited mode. When the target stays unreachable, normal priority
		// scheduling must still resume after the cap while keeping optional
		// lines available for genuine shortage.
		burstAge := now.Sub(sc.startupBurstAt)
		forceEnd := !sc.startupBurstAt.IsZero() && burstAge >= startupBurstHardLimit
		satisfied := !sc.lastPaused && state != "paused" && state != "local_resource" &&
			(cacheFull || ordered >= goal*0.90)
		if !forceEnd && satisfied {
			if sc.startupSatisfiedSince.IsZero() {
				sc.startupSatisfiedSince = now
			}
			if now.Sub(sc.startupSatisfiedSince) >= 1200*time.Millisecond {
				sc.endStartupBurstLocked(now, fmt.Sprintf("起播爆发完成：实际交付 %.1f/目标 %.1f Mbps，缓冲已建立，开始逐级回收低优先级线路", ordered, goal))
				changed = true
			}
		} else if !forceEnd {
			sc.startupSatisfiedSince = time.Time{}
		}
		if forceEnd && sc.startupBurst {
			sc.endStartupBurstLocked(now, fmt.Sprintf("起播爆发达到 %s 硬上限：转入正常优先级调度（仍按真实缺口保留可用线路）", startupBurstHardLimit))
			changed = true
		}
		if sc.startupBurst {
			for _, se := range sc.order {
				if se.active && se.gate != nil {
					se.gate.setUnlimited(true, now)
				}
			}
			sc.gateTargetMbps = round2(goal)
			supply, tstatus := "observing", "unknown_adaptive"
			switch {
			case mandatory || learned:
				if shortage {
					supply, tstatus = "shortage", "short"
				} else {
					supply, tstatus = "sufficient", "met"
				}
			default:
				if shortage {
					supply, tstatus = "shortage", "unknown_short"
				}
			}
			sc.updateReportLocked(now, state, ordered, totalEff, waitRatio, busyRatio, supply, tstatus, changed)
			sc.lastReportExtras(now, state, waitRatio, busyRatio)
			rep := sc.report
			if changed {
				sc.wakeLocked()
			}
			sc.mu.Unlock()
			return rep
		}
	}

	// A full proxy window waiting on a slow head chunk can mean the client is not
	// reading, but it also happens when the highest-priority line alone cannot
	// feed the head fast enough. Only allow upgrade decisions when the highest
	// active line is actually using all its allowed concurrency slots; otherwise
	// P1 itself has spare capacity and P3/P4 would jump ahead of it. Likewise,
	// if active lines already deliver the target capacity, ordered-delivery
	// jitter must not pull in a lower-priority line.
	// For unknown-bitrate sessions the fallback is only a reference, not a hard
	// ceiling, so HOL waits may still bring in another tier once the reference is
	// reached. Mandatory/learned targets are real requirements: do not add a
	// lower-priority line when active capacity already meets them.
	// Pre-size supplement quotas before deciding whether a lower tier may
	// join. Capacity learning and quota headroom must already be applied so
	// an artificially quota-limited P2 is expanded instead of being compared
	// unfairly against P3.
	preGate := target.TargetMbps
	if preGate <= 0 {
		preGate = float64(sc.cfg.FallbackBitrateMbps)
	}
	if !target.Mandatory && target.TargetSource == "adaptive-reference" && (shortage || holEvidence) && totalEff*1.25 > preGate {
		preGate = totalEff * 1.25
	}
	if sc.cfg.MaxTargetMbps > 0 && preGate > float64(sc.cfg.MaxTargetMbps) {
		preGate = float64(sc.cfg.MaxTargetMbps)
	}
	if sc.allocationModeLocked() == "balanced" {
		// Balanced quotas are sized in step 4; keep the share-based readiness.
	} else {
		sc.applySupplementQuotasLocked(now, preGate, eff, shortage)
	}
	// In balanced mode the active lines are capped at equal shares. A line that
	// already delivers its share (or has all concurrency slots busy) cannot use
	// more without rebalancing, so the next priority tier may join only when
	// every active line is in that state. This keeps P1 -> P2 -> P3 -> P4
	// progression while still distinguishing an idle, head-blocked line.
	balancedMaxed := false
	if sc.allocationModeLocked() == "balanced" {
		shareBase := target.TargetMbps
		if shareBase <= 0 {
			shareBase = float64(sc.cfg.FallbackBitrateMbps)
		}
		shareBase += sc.dynamicHeadroomMbps
		_, _, balancedMaxed = sc.balancedPlanLocked(now, shareBase, eff, true)
	}
	progressReady := false
	progressReason := ""
	if sc.allocationModeLocked() == "balanced" {
		progressReady = balancedMaxed
	} else {
		demandOK := !sc.lastPaused && !bp && !localLimited && !clientLimited &&
			state != "paused" && state != "backpressure" && state != "local_resource" && state != "cached"
		progressReady, progressReason = sc.supplementReadyForUpgradeLocked(now, preGate, eff, demandOK, localLimited)
	}
	capacitySatisfied := (mandatory || learned) && target.TargetMbps > 0 && totalEff >= target.TargetMbps*0.95
	// Fast rebuffer path uses a short (~600ms) throughput/wait window plus
	// transport-level evidence. It intentionally does NOT require progress
	// reports, confirmed capacity, fully occupied concurrency slots, or a full
	// UpgradeWait period: those gates delayed P3/P4 until the player visibly
	// rebuffered. Media consistency is still enforced by canUseExitLocked.
	shortOrdered := sc.sess.shortDeliveredMbps(now, shortThroughputWindow)
	shortWait := sc.shortHeadWaitRatioLocked(now)
	shortTotalEff := 0.0
	shortDrop := false
	for _, se := range sc.order {
		if !se.active {
			continue
		}
		shortEff := sc.shortEffectiveLocked(se, now)
		shortTotalEff += shortEff
		e3 := eff[se.e.Name]
		if se.inflight > 0 && e3 > 0.5 && shortEff < e3*0.35 {
			shortDrop = true
		}
	}
	goalMbps := target.TargetMbps
	if goalMbps <= 0 {
		goalMbps = float64(sc.cfg.FallbackBitrateMbps)
	}
	fastTransport := holEvidence || shortWait >= 0.25 || shortDrop ||
		(shortOrdered > 0 && shortTotalEff < goalMbps*0.75 && shortWait >= 0.10)
	fastStallActive := shortage && !sc.drain.active && fastTransport &&
		(holEvidence || shortWait >= 0.25 || shortDrop || shortOrdered < goalMbps*0.85)
	if sc.allocationModeLocked() == "balanced" && !balancedMaxed {
		// Balanced mode still requires its active lines to be maxed out under
		// their equal shares before adding another tier.
		fastStallActive = false
	}
	if !fastStallActive {
		sc.fastStallSince = time.Time{}
	} else if sc.fastStallSince.IsZero() {
		sc.fastStallSince = now
	}
	fastStall := fastStallActive && now.Sub(sc.fastStallSince) >= fastStallConfirm
	if fastStall {
		progressReady = true
		progressReason = "fast_rebuffer_stall"
	}
	upgradeNeed := shortage && progressReady && !capacitySatisfied

	// 1) Finish an upgrade validation started by a previous evaluation.
	if sc.validation.active {
		valWindow := 2 * sc.cfg.UpgradeWait()
		if valWindow < time.Second {
			valWindow = time.Second
		}
		if valWindow > 8*time.Second {
			valWindow = 8 * time.Second
		}
		if fastStall && now.Sub(sc.validation.started) >= fastStallConfirm && sc.validation.candidate != nil && ordered >= sc.validation.beforeOrdered {
			// The newly started line already received full concurrency supply
			// (activeLinesAtConcurrencyLimitLocked) and the player is still
			// starved on head chunks. That is a constructive need for the tier;
			// keep it and let the next optional tier be considered after fresh
			// sustained-stall evidence if the shortage remains.
			cand := sc.validation.candidate
			sc.validation = validationState{}
			cand.lastValidationTime = now
			cand.validationResult = "passed_fast_stall"
			cand.verified = true
			if sc.s != nil {
				cand.verifiedGeneration = sc.s.currentVerificationGeneration.Load()
			}
			cand.noBenefitUntil = time.Time{}
			sc.lastReason = fmt.Sprintf("P%d 快速补线验证通过：客户端持续等待关键块，P1-P%d 并发槽位已用满", candPriority(cand), cand.e.Priority)
			sc.emit("schedule-validate-pass", sc.lastReason)
			sc.shortageSince = now
			// P3 was just admitted under fast stall evidence. If the shortage
			// persists, allow P4 on the next evaluation (200ms later) instead
			// of waiting a fresh full stall-confirmation/UpgradeWait cycle.
			sc.fastStallSince = now.Add(-(fastStallConfirm - adaptiveEvalInterval))
			fastStall = false
			changed = true
		} else if now.Sub(sc.validation.started) >= valWindow {
			cand := sc.validation.candidate
			v := sc.validation
			sc.validation = validationState{}
			// If the candidate never received real tasks/bytes during the whole
			// validation window (for example a full proxy window blocked on a
			// slow head chunk), the trial is inconclusive, not a no-benefit
			// failure. Roll it back without cooldown and require fresh shortage
			// evidence before trying again. Never let this allow an immediate
			// jump to the next priority tier.
			hadTrial := cand != nil && (eff[cand.e.Name] > 0.2 ||
				(sc.sess != nil && sc.sess.deliveredByExit(cand.e.Name) > v.beforeBytes))
			if !hadTrial {
				if cand != nil && cand.active {
					sc.deactivateLocked(cand, "standby: validation inconclusive (no task supply)", now)
					changed = true
				}
				sc.lastReason = fmt.Sprintf("P%d 验证窗口内未获得充分任务，结论无效，保持待命并在下一窗口重试", candPriority(cand))
				sc.emit("schedule-validate-inconclusive", sc.lastReason)
				sc.shortageSince = now
				sc.stableSince = time.Time{}
			} else {
				orderedGain := ordered > v.beforeOrdered*1.10+0.5
				targetNowMet := mandatory && ordered >= target.TargetMbps*0.92 && v.beforeOrdered < target.TargetMbps*0.92
				waitRelief := v.beforeWaitRatio >= 0.15 && waitRatio < v.beforeWaitRatio*0.65 && ordered >= v.beforeOrdered*1.02
				// Capacity gain: the candidate is demonstrably delivering real
				// upstream bytes and total measured capacity rose, while ordered
				// delivery and HOL wait did not regress. This catches cases where
				// the ordered 3s window lags behind a newly added fast line.
				// A candidate that merely takes traffic during a high-wait window
				// is not a gain when total throughput or ordered delivery falls.
				effGain := cand != nil && eff[cand.e.Name] > 0.2 &&
					((v.beforeTotalEff <= 0 || totalEff >= v.beforeTotalEff*1.15) ||
						(v.beforeWaitRatio >= 0.5 && waitRatio >= 0.5 && ordered > 0.05 &&
							v.beforeTotalEff > 0 && eff[cand.e.Name] >= v.beforeTotalEff*0.2 &&
							ordered >= v.beforeOrdered*0.97 &&
							waitRatio <= v.beforeWaitRatio*1.05+0.01 &&
							totalEff >= v.beforeTotalEff*0.97))
				// A candidate that was only given a tiny residual gap (for
				// example P2 at ~3 Mbps after P1 consumed ~35 Mbps of a
				// 38 Mbps target) cannot show a 10% ordered gain or 20% total
				// effective gain. If it used most of its assigned quota and
				// did not regress ordered delivery or HOL wait, the trial is
				// beneficial: its low throughput was quota-limited, not a
				// lack of line capacity. It may then be expanded instead of
				// being discarded for a lower-priority tier.
				quotaLimitedGain := false
				if cand != nil && eff[cand.e.Name] > 0.2 {
					candGateMbps := 0.0
					if cand.gate != nil && !cand.gate.isUnlimited() {
						candGateMbps = cand.gate.currentRateMbps()
					}
					if candGateMbps > 0.05 && eff[cand.e.Name] >= candGateMbps*0.65 &&
						ordered >= v.beforeOrdered*0.97 &&
						waitRatio <= v.beforeWaitRatio*1.05+0.01 &&
						(v.beforeTotalEff <= 0 || totalEff >= v.beforeTotalEff*0.97) {
						quotaLimitedGain = true
					}
				}
				beneficial := orderedGain || targetNowMet || waitRelief || effGain || quotaLimitedGain
				gain := ordered - v.beforeOrdered
				if cand != nil {
					cand.lastValidationTime = now
					cand.lastValidationGain = gain
					if beneficial {
						cand.validationResult = "passed"
						cand.noBenefitUntil = time.Time{}
						cand.verified = true
						if sc.s != nil {
							cand.verifiedGeneration = sc.s.currentVerificationGeneration.Load()
						}
					} else {
						cand.validationResult = "no_benefit"
						cand.noBenefitCount++
						cooldown := sc.cfg.Cooldown()
						if cooldown < 8*time.Second {
							cooldown = 8 * time.Second
						}
						cand.noBenefitUntil = now.Add(cooldown)
					}
				}
				if beneficial {
					sc.lastReason = fmt.Sprintf("新增 P%d 验证有效：有序交付 %.1f→%.1f Mbps，等待占比 %.0f%%→%.0f%%",
						candPriority(cand), v.beforeOrdered, ordered, v.beforeWaitRatio*100, waitRatio*100)
					sc.emit("schedule-validate-pass", sc.lastReason)
					sc.shortageSince = now // require another full wait before another tier
					sc.stableSince = time.Time{}
				} else {
					if cand != nil && cand.active {
						sc.deactivateLocked(cand, "standby: added exit showed no measured delivery benefit this session", now)
						changed = true
					}
					cooldown := sc.cfg.Cooldown()
					if cooldown < 8*time.Second {
						cooldown = 8 * time.Second
					}
					if sc.hasOtherCandidateLocked(cand, now) {
						// Only this line failed to help this session. Keep its
						// priority position but skip it until cooldown ends and try
						// the next healthy priority tier promptly.
						sc.noBenefitUntil = time.Time{}
						sc.noBenefitReason = ""
						sc.shortageSince = now.Add(-sc.cfg.UpgradeWait())
						sc.lastReason = fmt.Sprintf("P%d 本次会话验证无收益（%.1f→%.1f Mbps），暂时跳过并继续验证下一优先级线路",
							candPriority(cand), v.beforeOrdered, ordered)
						sc.emit("schedule-validate-fail", sc.lastReason)
					} else {
						// Every healthy candidate failed: treat as a common bottleneck
						// (origin/local/client), not as permanent node incapability.
						sc.noBenefitUntil = now.Add(cooldown)
						sc.noBenefitReason = fmt.Sprintf("P%d 加入后有序交付未改善（%.1f→%.1f Mbps），已回退；当前无可立即验证的候选，整体冷却以避免反复加线（可能受源站、本地性能或客户端读取限制）",
							candPriority(cand), v.beforeOrdered, ordered)
						sc.lastReason = sc.noBenefitReason
						sc.emit("schedule-validate-fail", sc.lastReason)
						sc.shortageSince = time.Time{}
						sc.stableSince = time.Time{}
					}
				}
			}
		}
	} else if !now.Before(sc.noBenefitUntil) {
		sc.noBenefitReason = ""
	}

	// 2) Drain probe / active minimization: lower the lowest-priority line's
	// allowance to zero, verify the higher-priority lines still satisfy actual
	// demand for recovery_observe_ms, then release it. If shortage returns, restore.
	if sc.drain.active {
		if !sc.drain.target.active || !sc.drain.target.e.healthyNow() {
			sc.clearDrainLocked(now, "drain canceled: target unavailable")
		} else {
			// A full proxy window with no HOL wait means the higher-priority
			// lines are keeping the player fed even though ordered throughput is
			// below the 1.5x safety target (steady playback equals bitrate). Only
			// genuine shortage evidence fails the drain probe.
			failSignal := shortage
			if failSignal {
				if sc.drain.failSince.IsZero() {
					sc.drain.failSince = now
				}
				if now.Sub(sc.drain.failSince) >= 900*time.Millisecond {
					t := sc.drain.target
					sc.drain = drainState{}
					if t.gate != nil {
						t.gate.resetForGap(now, false, 0)
					}
					t.reason = "restored: higher-priority lines insufficient during drain"
					cd := sc.cfg.Cooldown()
					if cd < 5*time.Second {
						cd = 5 * time.Second
					}
					sc.drainRetryAfter = now.Add(cd)
					sc.lastReason = fmt.Sprintf("降低 P%d 配额后实际供给不足，已恢复上一稳定配置", t.e.Priority)
					sc.emit("schedule-drain-fail", sc.lastReason)
					sc.shortageSince = now
					sc.stableSince = time.Time{}
					changed = true
				}
			} else {
				sc.drain.failSince = time.Time{}
				if now.Sub(sc.drain.started) >= sc.cfg.RecoveryObserve() {
					t := sc.drain.target
					sc.drain = drainState{}
					if t.active {
						sc.deactivateLocked(t, "standby: higher-priority lines verified sufficient", now)
						changed = true
					}
					sc.lastReason = fmt.Sprintf("P%d 降低配额后仍稳定满足需求（恢复观察 %.0fs），已退出", t.e.Priority, sc.cfg.RecoveryObserve().Seconds())
					sc.emit("schedule-downgrade", sc.lastReason)
					sc.stableSince = time.Time{}
				}
			}
		}
	} else if !sc.validation.active && sc.activeCountLocked() > minimumCoreLines {
		lowest := sc.lowestDrainableActiveLocked()
		cool := sc.cfg.Cooldown()
		if cool < time.Second {
			cool = time.Second
		}
		dwellOK := lowest != nil && now.Sub(lowest.enabledAt) >= cool
		if !dwellOK && lowest != nil && sc.startupFirstDrain && !sc.burstEndedAt.IsZero() &&
			now.Sub(sc.burstEndedAt) >= 2*adaptiveEvalInterval {
			// The burst just proved enough capacity to fill the buffer; do not
			// sit on four unlimited lines for a full cooldown before testing
			// whether P4 can be reclaimed.
			dwellOK = true
		}
		if lowest != nil && dwellOK && !now.Before(sc.drainRetryAfter) && !fastStall {
			var higher float64
			for _, se := range sc.order {
				if se.active && se != lowest {
					higher += eff[se.e.Name]
				}
			}
			startProbe := false
			switch {
			case sc.allocationModeLocked() == "balanced":
				// In balanced mode the higher lines are currently capped by
				// their old shares, so they cannot prove full capacity until a
				// controlled drain reallocates the lowest line's quota to them.
				if !shortage && state == "demand" && !holEvidence && !clientLimited && !bp && !localLimited {
					if sc.stableSince.IsZero() {
						sc.stableSince = now
					}
					startProbe = now.Sub(sc.stableSince) >= sc.cfg.RecoveryObserve()
				} else {
					sc.stableSince = time.Time{}
				}
			case mandatory:
				// Only give up a lower-priority line when the higher-priority
				// lines can actually cover the full target themselves. Use
				// conservative capacity/lower-bound coverage rather than only
				// realized quota-limited throughput: a line whose quota was
				// raised can cover the target before its old quota lets it
				// prove that through ordered delivery. The drain probe itself
				// (zero quota for the lowest line, then RecoveryObserve) is the
				// empirical confirmation and restores the line on shortage.
				// A 95% threshold would drop P3 even while it is still supplying
				// a real 1Mbps gap (e.g. P1=15 + P2=14 for a 30Mbps target).
				higherCap := 0.0
				for _, se := range sc.order {
					if se.active && se != lowest {
						c := sc.reliableCapacityLocked(se, now, eff[se.e.Name])
						if eff[se.e.Name] > c {
							c = eff[se.e.Name]
						}
						higherCap += c
					}
				}
				startProbe = higherCap >= target.TargetMbps*0.99 && !shortage
			case learned:
				startProbe = higher >= target.TargetMbps*0.90 && !holEvidence
			default:
				if !shortage {
					if sc.stableSince.IsZero() {
						sc.stableSince = now
					}
					startProbe = now.Sub(sc.stableSince) >= sc.cfg.RecoveryObserve()
				} else {
					sc.stableSince = time.Time{}
				}
			}
			if startProbe {
				sc.startupFirstDrain = false
				sc.drain = drainState{active: true, target: lowest, started: now}
				if lowest.gate != nil {
					lowest.gate.resetForGap(now, false, 0)
				}
				lowest.reason = "draining: temporarily zero quota to verify higher-priority capacity"
				sc.lastReason = fmt.Sprintf("稳定后验证 P1..P%d 是否足够：临时将 P%d 配额降为 0",
					lowest.e.Priority-1, lowest.e.Priority)
				sc.emit("schedule-drain-start", sc.lastReason)
				changed = true
			}
		}
	}

	// Validation/drain resolution above may have removed or changed the active
	// set in this same tick (for example a no-benefit candidate was rolled back
	// and the next priority tier should be tried promptly). Recompute the
	// supplement readiness against the current active exits before deciding.
	if sc.allocationModeLocked() != "balanced" && !sc.validation.active {
		demandOK := !sc.lastPaused && !bp && !localLimited && !clientLimited &&
			state != "paused" && state != "backpressure" && state != "local_resource" && state != "cached"
		progressReady, progressReason = sc.supplementReadyForUpgradeLocked(now, preGate, eff, demandOK, localLimited)
		if fastStall {
			progressReady = true
			progressReason = "fast_rebuffer_stall"
		}
		upgradeNeed = shortage && progressReady && !capacitySatisfied
	}
	// 3) Upgrade only on sustained genuine capacity shortage, after validating that
	// the previously added exit actually helped. Never add a lower-priority line
	// while the proxy window is full (head-of-line blocked) or while the active
	// lines already deliver the target capability.
	if !sc.validation.active && !sc.drain.active {
		// Track sustained shortage independently from the progress-readiness
		// gate. A line may need a short saturation/learning observation to
		// become progressReady; that observation time still counts toward the
		// configured UpgradeWait. The upgrade itself is emitted only when both
		// genuine shortage and progressReady hold at the same tick.
		if shortage && !capacitySatisfied {
			sc.lastUpgradeNeedAt = now
			if sc.shortageSince.IsZero() {
				sc.shortageSince = now
			}
		}
		if upgradeNeed || (shortage && !capacitySatisfied) {
			waitReady := now.Sub(sc.shortageSince) >= sc.cfg.UpgradeWait()
			if fastStall {
				waitReady = true
			}
			if progressReady && !capacitySatisfied && waitReady && !now.Before(sc.noBenefitUntil) {
				var candidate *schedExit
				for _, se := range sc.order {
					// Do not skip an eligible higher-priority line just because its
					// entity check is still in flight.
					if !se.active && se.verifyState == "verifying" && se.e.healthyNow() && !se.e.inCooldown() {
						break
					}
					if !sc.candidateEligibleLocked(se, now) {
						continue
					}
					if sc.m != nil && sc.m.lazyVerify && !sc.canUseExitLocked(se, now) {
						if sc.startExitVerificationLocked(se, now, false) {
							candidate = nil
							break
						}
						continue
					}
					candidate = se
					break
				}
				if candidate != nil {
					if sc.progressState == "missing" {
						sc.noProgressValidated++
					}
					beforeOrdered, beforeEff, beforeWait := ordered, totalEff, waitRatio
					sc.emitUpgradeDiagnosticLocked(now, candidate, target, ordered, totalEff, preGate, eff, progressReason)
					candidate.active = true
					candidate.enabledAt = now
					sc.fastStallSince = time.Time{} // fast validation evidence must accrue after this tier is actively supplying slots
					candidate.reason = "validating: fills measured bandwidth gap"
					if sc.allocationModeLocked() != "balanced" {
						sc.beginCapacityLearningLocked(candidate, now)
					}
					if candidate.gate != nil {
						candidate.gate.resetForGap(now, false, 0)
					}
					sc.validation = validationState{
						active: true, candidate: candidate, started: now,
						beforeOrdered: beforeOrdered, beforeTotalEff: beforeEff, beforeWaitRatio: beforeWait,
						beforeBytes: sc.sess.deliveredByExit(candidate.e.Name),
					}
					changed = true
					switch {
					case mandatory:
						sc.lastReason = fmt.Sprintf("持续供给不足（实际交付 %.1f/%.1f Mbps），启用 P%d（%s）验证收益",
							ordered, target.TargetMbps, candidate.e.Priority, candidate.e.Name)
					case learned:
						sc.lastReason = fmt.Sprintf("供给不足且等待关键块（实际交付 %.1f/%.1f Mbps，等待占比 %.0f%%），启用 P%d 验证收益",
							ordered, target.TargetMbps, waitRatio*100, candidate.e.Priority)
					default:
						sc.lastReason = fmt.Sprintf("未知码率下持续等待关键数据块（等待占比 %.0f%%，实际交付 %.1f Mbps），启用 P%d（%s）验证收益",
							waitRatio*100, ordered, candidate.e.Priority, candidate.e.Name)
					}
					sc.emit("schedule-upgrade", sc.lastReason)
					sc.shortageSince = time.Time{}
					sc.stableSince = time.Time{}
				}
			}
		} else {
			// Keep a short cache-full spell from erasing an already-accumulated
			// shortage timer (buffer-full and demand can alternate when the
			// remaining line is only marginally fast enough). Only a sustained
			// full-buffer period resets the evidence.
			// A single scheduler tick can coincide with a worker returning its
			// slot. Keep already-established evidence briefly while the actual
			// shortage persists, but require a saturated line at activation.
			slotTransition := shortage && !capacitySatisfied && !progressReady &&
				!sc.lastUpgradeNeedAt.IsZero() && now.Sub(sc.lastUpgradeNeedAt) <= 600*time.Millisecond
			if !slotTransition && (state == "demand" || state == "startup" ||
				now.Sub(sc.nonDemandSince) >= 2*time.Second) {
				sc.shortageSince = time.Time{}
			}
			if sc.stableSince.IsZero() {
				sc.stableSince = now
			}
		}
	}

	// 4) Gap quotas: top active priority unlimited; every lower active line gets
	// only the remaining gap after all higher-priority active lines' measured
	// effective throughput. A drain-probe target keeps a zero allowance.
	gateTarget := target.TargetMbps
	if gateTarget <= 0 {
		gateTarget = float64(sc.cfg.FallbackBitrateMbps)
	}
	// Unknown-bitrate sessions use the fallback only as a reference, never as
	// a hard ceiling. When ordered delivery still waits on head-of-line chunks
	// even though the currently active lines reach that reference, let the next
	// tier supplement the observed shortfall. Priority reservation (higher
	// lines stay unlimited/first) is unchanged.
	if !target.Mandatory && target.TargetSource == "adaptive-reference" && (shortage || holEvidence) && totalEff*1.25 > gateTarget {
		gateTarget = totalEff * 1.25
	}
	// Bounded dynamic headroom (smart mode only): sustained credible supply
	// pressure may raise the quota above the base target for a short period;
	// stable playback, pause/backpressure/local limits and common-bottleneck
	// cooldown never raise it, and it always decays back to the base target.
	baseGate := gateTarget
	if sc.cfg.MaxTargetMbps > 0 && baseGate > float64(sc.cfg.MaxTargetMbps) {
		baseGate = float64(sc.cfg.MaxTargetMbps)
	}
	if sc.mode == "smart" && (mandatory || learned) && target.TargetMbps > 0 {
		stepWait := 2 * sc.cfg.UpgradeWait()
		if stepWait < 2*time.Second {
			stepWait = 2 * time.Second
		}
		canGrow := shortage && progressReady && !capacitySatisfied && !sc.shortageSince.IsZero() &&
			!clientLimited && !bp && !localLimited &&
			!now.Before(sc.noBenefitUntil) && now.Sub(sc.shortageSince) >= stepWait
		switch {
		case canGrow && (sc.dynamicHeadroomMbps <= 0 || now.Sub(sc.lastHeadroomAt) >= stepWait):
			step := target.TargetMbps * 0.10
			maxHead := target.TargetMbps * 0.50
			if sc.cfg.MaxTargetMbps > 0 {
				if room := float64(sc.cfg.MaxTargetMbps) - baseGate; room < maxHead {
					maxHead = room
				}
			}
			if maxHead < 0 {
				maxHead = 0
			}
			next := sc.dynamicHeadroomMbps + step
			if next > maxHead {
				next = maxHead
			}
			if next != sc.dynamicHeadroomMbps {
				sc.dynamicHeadroomMbps = next
				sc.lastHeadroomAt = now
			}
		case !shortage && !holEvidence && !bp && !clientLimited && !localLimited:
			if sc.lastHeadroomAt.IsZero() {
				sc.lastHeadroomAt = now
			}
			if sc.dynamicHeadroomMbps > 0 && now.Sub(sc.lastHeadroomAt) >= 5*time.Second {
				decay := target.TargetMbps * 0.10
				if decay <= 0 {
					decay = sc.dynamicHeadroomMbps
				}
				sc.dynamicHeadroomMbps -= decay
				if sc.dynamicHeadroomMbps < 0 {
					sc.dynamicHeadroomMbps = 0
				}
				sc.lastHeadroomAt = now
			}
		}
		gateTarget = baseGate + sc.dynamicHeadroomMbps
		if sc.cfg.MaxTargetMbps > 0 && gateTarget > float64(sc.cfg.MaxTargetMbps) {
			gateTarget = float64(sc.cfg.MaxTargetMbps)
		}
	} else {
		sc.dynamicHeadroomMbps = 0
	}
	if sc.cfg.MaxTargetMbps > 0 && gateTarget > float64(sc.cfg.MaxTargetMbps) {
		gateTarget = float64(sc.cfg.MaxTargetMbps)
	}
	sc.gateTargetMbps = round2(gateTarget)
	if sc.allocationModeLocked() == "balanced" {
		activePlan, assigned, _ := sc.balancedPlanLocked(now, gateTarget, eff, true)
		allocByName := make(map[string]float64, len(activePlan))
		for i, se := range activePlan {
			allocByName[se.e.Name] = assigned[i]
		}
		for _, se := range sc.order {
			if !se.active || se.gate == nil {
				continue
			}
			se.gate.setUnlimited(false, now)
			if sc.drain.active && se == sc.drain.target {
				se.gate.resetForGap(now, false, 0)
				continue
			}
			rate := allocByName[se.e.Name]
			if rate <= 0 {
				se.gate.resetForGap(now, false, 0)
				continue
			}
			se.gate.setRate(rate*1e6/8.0, now)
		}
	} else {
		sc.applySupplementQuotasLocked(now, gateTarget, eff, shortage)
	}

	// Supply/target status for UI and decisions. Unknown or non-mandatory
	// targets never produce a false "target not met" alarm.
	supply, tstatus := "observing", "unknown_adaptive"
	switch {
	case mandatory:
		if shortage {
			supply, tstatus = "shortage", "short"
		} else {
			supply, tstatus = "sufficient", "met"
		}
	case learned:
		if shortage {
			supply, tstatus = "shortage", "short"
		} else if ordered >= target.TargetMbps*0.90 && !holEvidence {
			supply, tstatus = "sufficient", "estimate_sufficient"
		} else {
			supply, tstatus = "observing", "estimate_observing"
		}
	default:
		if shortage {
			supply, tstatus = "shortage", "unknown_short"
		} else {
			supply, tstatus = "observing", "unknown_adaptive"
		}
	}
	sc.updateReportLocked(now, state, ordered, totalEff, waitRatio, busyRatio, supply, tstatus, changed)
	sc.lastReportExtras(now, state, waitRatio, busyRatio)
	rep := sc.report
	if changed {
		sc.wakeLocked()
	}
	sc.mu.Unlock()
	return rep
}

func (sc *adaptiveScheduler) activateStartupBurst(base *Exit) {
	if sc == nil {
		return
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	now := sc.started
	if sc.mode == "legacy" {
		for _, se := range sc.order {
			if se.e == base {
				se.verified = true
				se.verifiedAt = now
				if sc.s != nil {
					se.verifiedGeneration = sc.s.currentVerificationGeneration.Load()
				}
			}
		}
		return
	}
	sc.startupBurst = true
	sc.startupBurstAt = now
	sc.startupSatisfiedSince = time.Time{}
	sc.burstEndedAt = time.Time{}
	sc.startupFirstDrain = true
	sc.shortageSince = time.Time{}
	sc.stableSince = time.Time{}
	sc.validation = validationState{}
	sc.drain = drainState{}
	activeCount := 0
	highest := 0
	lowestPR := 0
	for _, se := range sc.order {
		eligible := se.e.Enabled && se.e.healthyNow() && !se.e.inCooldown() && se.verifyState != "rejected"
		if se.e == base {
			se.active = true
			se.verified = true
			se.verifiedAt = now
			if sc.s != nil {
				se.verifiedGeneration = sc.s.currentVerificationGeneration.Load()
			}
			if sc.m != nil && sc.m.meta != nil {
				se.verifiedTotal = sc.m.meta.total
				se.verifiedETag = sc.m.meta.etag
			}
			se.enabledAt = now
			se.reason = "起播爆发：基础线路立即取流"
			if se.gate != nil {
				se.gate.setUnlimited(true, now)
			}
			activeCount++
			if highest == 0 || se.e.Priority < highest {
				highest = se.e.Priority
			}
			if lowestPR == 0 || se.e.Priority > lowestPR {
				lowestPR = se.e.Priority
			}
			continue
		}
		if !eligible {
			se.active = false
			se.reason = "standby: unavailable for startup burst"
			if se.gate != nil {
				se.gate.resetForGap(now, false, 0)
			}
			continue
		}
		se.active = true
		se.enabledAt = now
		se.reason = "起播爆发：并行取流抢占缓冲"
		if sc.m == nil || !sc.m.lazyVerify {
			se.verified = true
			se.verifiedAt = now
			if sc.s != nil {
				se.verifiedGeneration = sc.s.currentVerificationGeneration.Load()
			}
			if sc.m != nil && sc.m.meta != nil {
				se.verifiedTotal = sc.m.meta.total
				se.verifiedETag = sc.m.meta.etag
			}
		}
		if se.gate != nil {
			se.gate.setUnlimited(true, now)
		}
		activeCount++
		if highest == 0 || se.e.Priority < highest {
			highest = se.e.Priority
		}
		if lowestPR == 0 || se.e.Priority > lowestPR {
			lowestPR = se.e.Priority
		}
	}
	if sc.m != nil && sc.m.lazyVerify {
		for _, se := range sc.order {
			if se.active && !se.verified && se.verifyState != "verifying" && se.verifyState != "rejected" {
				sc.startExitVerificationLocked(se, now, false)
			}
		}
	}
	sc.lastReason = fmt.Sprintf("起播爆发：同时启用 %d 条健康线路（P%d-P%d），尽快填满播放缓冲", activeCount, highest, lowestPR)
	sc.emit("schedule-burst-start", sc.lastReason)
	sc.wakeLocked()
}

func (sc *adaptiveScheduler) endStartupBurstLocked(now time.Time, reason string) {
	if !sc.startupBurst {
		return
	}
	// Burst samples were taken without token-bucket quotas, so a line that
	// produced clean samples has a usable capacity estimate. Confirm it here
	// so normal supplement quotas treat it as capacity-known (and still allow
	// the existing controlled re-probe if the link later improves).
	for _, se := range sc.order {
		if se.active && se.capacityMbps > 0 && se.capacityConfidence >= 0.30 && !se.capacityLearning {
			se.capacityConfirmed = true
			se.capacityUpdatedAt = now
		}
	}
	sc.startupBurst = false
	sc.burstEndedAt = now
	sc.startupSatisfiedSince = time.Time{}
	sc.shortageSince = time.Time{}
	sc.stableSince = time.Time{}
	sc.lastReason = reason
	sc.emit("schedule-burst-end", reason)
}

func classifyDemandDetail(state, progressState string, advancing, seeking bool) string {
	switch state {
	case "paused":
		return "paused"
	case "backpressure":
		return "backpressure"
	case "local_resource":
		return "local_resource"
	case "cached":
		return "cached"
	case "startup":
		return "startup_buffer"
	}
	if seeking {
		return "seek_buffer"
	}
	switch progressState {
	case "missing":
		return "no_progress"
	case "ok":
		if advancing {
			return "normal_playback"
		}
		return "probable_stall"
	}
	return "no_progress"
}

func stateZh(state string) string {
	switch state {
	case "backpressure":
		return "客户端反压"
	case "paused":
		return "暂停/停止"
	case "cached":
		return "缓存可能充足"
	case "local_resource":
		return "本地资源受限"
	}
	return state
}

func stateSupplyAndStatus(state string, shortage, learned bool) (string, string) {
	switch state {
	case "paused", "backpressure", "cached":
		return "no_demand", "not_applicable_" + state
	case "local_resource":
		return "local_limited", "not_applicable_local_resource"
	case "startup":
		return "observing", "startup"
	}
	return "observing", "observing"
}

func keepPriority(se *schedExit) int {
	if se == nil {
		return 0
	}
	return se.e.Priority
}

func candPriority(se *schedExit) int {
	if se == nil {
		return 0
	}
	return se.e.Priority
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func (sc *adaptiveScheduler) totalEffectiveLocked(now time.Time) float64 {
	var total float64
	for _, se := range sc.order {
		if se.active {
			total += sc.effectiveLocked(se, now, 3*time.Second)
		}
	}
	return total
}

// lastReportExtras fills runtime-only report fields that depend on live session
// counters; it is called after updateReportLocked in evaluate paths.
func (sc *adaptiveScheduler) lastReportExtras(now time.Time, state string, waitRatio, busyRatio float64) {
	rep := sc.report
	rep.HeadWaitRatio = round3(waitRatio)
	rep.BackpressureRatio = round3(busyRatio)
	rep.BufferedBytes = sc.sess.bufferedBytes()
	if state == "backpressure" {
		rep.Backpressure = true
	}
	if state == "local_resource" {
		rep.LocalResourceLimited = true
	}
	sc.report = rep
	if sc.sess != nil {
		sc.sess.setAdaptive(&rep)
	}
}

func (sc *adaptiveScheduler) updateReportLocked(now time.Time, demand string, ordered, totalEff, waitRatio, busyRatio float64, supply, targetStatus string, changed bool) {
	_ = changed
	rep := AdaptiveReport{
		Mode: sc.mode, AllocationMode: sc.allocationModeLocked(), TargetMbps: round2(sc.target.TargetMbps), TargetSource: sc.target.TargetSource,
		TargetMandatory: sc.target.Mandatory,
		BitrateMbps:     round2(sc.target.BitrateMbps), BitrateSource: sc.target.BitrateSource,
		BitrateConfidence: round3(sc.target.BitrateConfidence),
		MediaSourceKind:   sc.target.SourceKind, MediaSourceID: sc.msid, ItemID: sc.targetItem(),
		PlaybackRate: sc.target.PlaybackRate, RangeTotalBytes: sc.target.RangeTotalBytes,
		DurationSeconds: sc.target.DurationSeconds, DurationSource: sc.target.DurationSource,
		ProgressAdvancing:   sc.progressAdvancing,
		DemandDetail:        sc.demandDetail,
		DynamicHeadroomMbps: round2(sc.dynamicHeadroomMbps),
		GateTargetMbps:      round2(sc.gateTargetMbps),
		StartupBurst:        sc.startupBurst,
		DemandState:         demand, Backpressure: demand == "backpressure",
		LocalResourceLimited: demand == "local_resource",
		SupplyState:          supply, TargetStatus: targetStatus, ProgressState: sc.progressState,
		DeliveredMbps: round1(ordered), DeliveredWindowSec: 3,
		HeadWaitRatio: round3(waitRatio), BackpressureRatio: round3(busyRatio),
		BufferedBytes: sc.sess.bufferedBytes(), Reason: sc.lastReason,
		TargetReason:                   sc.dynTargetReason,
		CacheFeedbackValid:             sc.dynFeedbackValid,
		CacheFeedbackNote:              sc.dynFeedbackReason,
		CacheProtectionSec:             round1(sc.dynProtectionSec),
		CacheMultiplier:                round2(sc.dynMultiplier),
		CacheFull:                      sc.dynCacheFull,
		ConsumptionMbps:                round2(sc.dynConsumptionMbps),
		CacheFeedbackSamples:           sc.dynSamples,
		CacheFeedbackValidSamples:      sc.dynValidSamples,
		CacheMultiplierChanges:         sc.dynMultChanges,
		CacheStarvationCount:           sc.dynStarveCount,
		CacheReconnectCount:            sc.dynReconnectCount,
		CacheForwardHighWatermarkBytes: sc.dynHighBytes,
		CacheForwardLowWatermarkBytes:  sc.dynLowBytes,
		CacheSessionID:                 sc.dynCacheSessionID,
		CacheFeedbackSource:            sc.dynFeedbackSource,
		CacheShiftKind:                 sc.dynLastShiftKind,
		CacheShiftReason:               sc.dynLastShiftReason,
		Exits:                          make([]AdaptiveExitReport, 0, len(sc.order)),
	}
	if sc.dynTier >= 0 {
		rep.CacheTier = sc.dynTier
	}
	if sc.dynValidSamples > 0 {
		rep.CacheProtectionAvgSec = round1(sc.dynProtSum / float64(sc.dynValidSamples))
		rep.CacheProtectionMinSec = round1(sc.dynProtMin)
	}
	if sc.dynSamples > 0 {
		rep.CacheFeedbackValidRatio = round3(float64(sc.dynValidSamples) / float64(sc.dynSamples))
	}
	if sc.mode == "smart" && sc.target.TargetSource != "adaptive-reference" {
		if sc.target.BitrateSource == BitrateSourceObserved {
			rep.LearningSamples = sc.learning.Samples
			rep.LearningWindowSec = round1(sc.learning.WindowSec)
			rep.LearningMediaSec = round1(sc.learning.MediaSec)
			rep.LearningNote = sc.learning.Reason
			rep.BitrateConfidenceLevel = sc.learning.Level
		} else {
			rep.BitrateConfidenceLevel = confidenceLevel(sc.target.BitrateConfidence)
			rep.LearningNote = "使用 Emby/媒体响应提供的码率信息"
		}
	} else if sc.mode == "smart" {
		rep.LearningSamples = sc.learning.Samples
		rep.LearningWindowSec = round1(sc.learning.WindowSec)
		rep.LearningMediaSec = round1(sc.learning.MediaSec)
		rep.LearningNote = sc.learning.Reason
		if rep.LearningNote == "" {
			rep.LearningNote = "等待可信的连续播放进度样本"
		}
		if sc.progressState != "ok" {
			rep.LearningNote = "播放进度" + map[string]string{"paused": "暂停", "missing": "缺失或过期"}[sc.progressState] + "，保持未知码率"
		}
	}
	// Per-exit measured throughput and state.
	window := 3 * time.Second
	for _, se := range sc.order {
		v := sc.effectiveLocked(se, now, window)
		st := "standby"
		if !se.e.Enabled {
			st = "disabled"
		} else if se.e.inCooldown() || (!se.noBenefitUntil.IsZero() && now.Before(se.noBenefitUntil) && !se.active) {
			st = "cooldown"
		} else if se.verifyState == "verifying" {
			st = "verifying"
		} else if se.active {
			st = "working"
		} else if se.verifyState == "rejected" {
			st = "excluded"
		}
		quotaLimited := se.active && sc.gateQuotaLimitedLocked(se, v, now)
		satState := ""
		var satAgeMS int64
		if se.active {
			switch {
			case quotaLimited:
				satState = "quota_limited"
			case se.capacityLearning:
				satState = "capacity_learning"
			case v <= 0.2 || se.saturationSince.IsZero():
				satState = "observing"
			case now.Sub(se.saturationSince) >= sc.saturationWindow():
				satState = "saturated"
				satAgeMS = now.Sub(se.saturationSince).Milliseconds()
			default:
				satState = "observing"
				satAgeMS = now.Sub(se.saturationSince).Milliseconds()
			}
		}
		row := AdaptiveExitReport{
			Name: se.e.Name, ID: se.e.ID, Priority: se.e.Priority, Active: se.active,
			State: st, InFlight: se.inflight, EffectiveMbps: round1(v), Reason: se.reason,
			LastValidationTime: se.lastValidationTime, ValidationResult: se.validationResult,
			NoBenefitUntil: se.noBenefitUntil, NoBenefitCount: se.noBenefitCount,
			LastValidationGain: round2(se.lastValidationGain), Verified: se.verified,
			CapacityMbps:       round1(se.capacityMbps),
			CapacityConfidence: round3(sc.capacityConfidenceLocked(se, now)),
			GateState:          "standby",
			QuotaLimited:       quotaLimited,
			CapacityLearning:   se.active && se.capacityLearning,
			CapacityConfirmed:  se.active && sc.confirmedCapacityLocked(se, now) > 0,
			SaturationState:    satState,
			SaturationAgeMS:    satAgeMS,
		}
		if sc.sess != nil {
			row.SessionBytes = sc.sess.deliveredByExit(se.e.Name)
		}
		if se.active {
			if sc.drain.active && se == sc.drain.target {
				row.GateState = "draining"
				row.GateMbps = 0
			} else if se.gate == nil || se.gate.isUnlimited() {
				row.GateState = "unlimited"
				row.GateMbps = 0
			} else {
				q := se.gate.currentRateMbps()
				if q <= 0.05 {
					row.GateState = "zero"
					row.GateMbps = 0
				} else {
					row.GateState = "limited"
					row.GateMbps = round1(q)
				}
			}
		}
		rep.Exits = append(rep.Exits, row)
	}
	rep.EffectiveMbps = round1(totalEff)
	rep.DeliveredAverageMbps = round1(sc.sess.averageDeliveredMbps(now))
	// Upgrade state.
	switch {
	case sc.startupBurst:
		rep.UpgradeState = "startup_burst"
	case sc.validation.active:
		rep.UpgradeState = "validating"
		rep.ValidationExit = sc.validation.candidate.e.Name
	case sc.drain.active:
		rep.UpgradeState = "drain_probe"
	case sc.mode == "smart" && !now.Before(sc.noBenefitUntil):
		if sc.shortageSince.IsZero() {
			rep.UpgradeState = "idle"
		} else {
			rep.UpgradeState = "waiting"
		}
	case sc.mode == "smart":
		rep.UpgradeState = "cooldown"
		if sc.noBenefitReason != "" {
			rep.Reason = sc.noBenefitReason
		}
	default:
		rep.UpgradeState = "idle"
	}
	// TargetMet is compatibility-friendly: true means "satisfied or not an
	// alarm condition", never "shortage". UI uses TargetStatus for exact wording.
	switch targetStatus {
	case "short", "unknown_short":
		rep.TargetMet = false
	default:
		rep.TargetMet = true
	}
	if rep.TargetMbps <= 0 && sc.mode != "legacy" {
		rep.TargetMet = true
	}
	if rep.Reason == "" {
		if sc.mode == "legacy" {
			rep.Reason = "旧版静态轮询"
		} else {
			rep.Reason = "观察中"
		}
	}
	sc.report = rep
	if sc.sess != nil {
		sc.sess.setAdaptive(&rep)
	}
}

func confidenceLevel(c float64) string {
	switch {
	case c >= 0.85:
		return "high"
	case c >= 0.55:
		return "medium"
	case c > 0:
		return "low"
	}
	return ""
}

func (sc *adaptiveScheduler) targetItem() string {
	return sc.m.hint.ItemID
}

func (g *rateGate) currentRateMbps() float64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.rate * 8 / 1e6
}

func (g *rateGate) isUnlimited() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.unlimited
}

func (sc *adaptiveScheduler) stop() {
	sc.mu.Lock()
	if !sc.closed {
		sc.closed = true
		if sc.stopCh != nil {
			close(sc.stopCh)
		}
		sc.wakeLocked()
	}
	rep := sc.report
	sc.mu.Unlock()
	if sc.sess != nil {
		sc.sess.setAdaptive(&rep)
	}
}

func (sc *adaptiveScheduler) targetExitPriority(name string) int {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, se := range sc.order {
		if se.e.Name == name {
			return se.e.Priority
		}
	}
	return 0
}

// resolveTarget keeps the historical helper signature for tests/older callers.
func (s *Server) resolveTarget(clientIP string, hint MediaHint) TargetInfo {
	return s.resolveTargetWithTotal(clientIP, hint, 0, 1)
}

// resolveTargetWithTotal resolves only explicit/authoritative media bitrate
// tiers. Observed-consumption learning is layered on top by the scheduler so
// it can remain a clearly labelled estimate.
func (s *Server) resolveTargetWithTotal(clientIP string, hint MediaHint, rangeTotal int64, playbackRate float64) TargetInfo {
	cfg := s.cfg
	mode := cfg.Mode
	if mode == "" {
		mode = "legacy"
	}
	rate := normalizeRate(playbackRate)
	if mode == "legacy" {
		return TargetInfo{TargetSource: "legacy", BitrateSource: BitrateSourceUnknown}
	}
	p := hint.Profile
	if fp := s.profiles.lookup(clientIP, hint.ItemID, hint.MediaSourceID, hint.PlaySessionID); fp != nil {
		p = fp
	}
	info := TargetInfo{
		BitrateSource: BitrateSourceUnknown, SourceKind: "unknown",
		PlaybackRate: rate, RangeTotalBytes: rangeTotal,
	}
	if p != nil {
		if p.IsStrm {
			info.SourceKind = "strm"
		} else {
			info.SourceKind = "file"
		}
		if p.RunTimeTicks > 0 {
			info.DurationSeconds = int64(float64(p.RunTimeTicks)/1e7 + 0.5)
			info.DurationSource = p.DurationSource
		}
		if rangeTotal > 0 {
			info.ResourceLength = rangeTotal
			info.ResourceLengthSource = "http-content-range"
			info.ResourceLengthConfidence = 0.95
		} else if p.ResourceLength > 0 {
			info.ResourceLength = p.ResourceLength
			info.ResourceLengthSource = p.ResourceLengthSource
			info.ResourceLengthConfidence = p.ResourceLengthConfidence
		} else if !p.IsStrm && p.SizeBytes > 0 {
			// Unverified API size is only presented as a resource length for
			// normal files; a .strm pointer size is never treated as media size.
			info.ResourceLength = p.SizeBytes
			info.ResourceLengthSource = "emby-api-size"
			info.ResourceLengthConfidence = 0.70
		}
		if rangeTotal > 0 {
			info.RangeTotalBytes = rangeTotal
		}
		// Priority follows the product spec:
		// 1) API total media bitrate
		// 2) verified real total length + reliable duration (including STRM)
		// 3) HTTP Content-Range full length + Emby/container duration
		// 4) track bitrate sum from API metadata
		switch {
		case p.BitrateBps > 0:
			info.BitrateMbps = float64(p.BitrateBps) / 1e6
			info.BitrateSource = BitrateSourceAPI
			info.BitrateConfidence = 1.0
		case p.SizeBytes > 0 && p.RunTimeTicks > 0 && (!p.IsStrm || (rangeTotal > 0 && p.SizeBytes == rangeTotal)):
			secs := float64(p.RunTimeTicks) / 1e7
			if secs > 0 {
				info.BitrateMbps = float64(p.SizeBytes) * 8 / secs / 1e6
				info.BitrateSource = BitrateSourceFileSize
				info.BitrateConfidence = 0.90
				if p.IsStrm {
					// API size was independently confirmed by real Content-Range.
					info.BitrateConfidence = 0.88
				}
			}
		case rangeTotal > 0 && p.RunTimeTicks > 0:
			secs := float64(p.RunTimeTicks) / 1e7
			if secs > 0 {
				info.BitrateMbps = float64(rangeTotal) * 8 / secs / 1e6
				info.BitrateSource = BitrateSourceHTTPRange
				info.BitrateConfidence = 0.85
			}
		case p.StreamsBitrate > 0:
			info.BitrateMbps = float64(p.StreamsBitrate) / 1e6
			info.BitrateSource = BitrateSourceMediaMeta
			info.BitrateConfidence = 0.60
		}
		if info.BitrateMbps <= 0 || info.BitrateMbps > 5000 {
			info.BitrateMbps = 0
			info.BitrateSource = BitrateSourceUnknown
			info.BitrateConfidence = 0
		}
	}
	if mode == "fixed" {
		t := cfg.FixedTargetMbps
		if t <= 0 {
			t = cfg.FallbackBitrateMbps
		}
		in := info
		in.TargetMbps = t
		in.TargetSource = "fixed"
		in.Mandatory = true
		return applyTargetCap(cfg, in)
	}
	if info.BitrateSource == BitrateSourceUnknown || info.BitrateMbps <= 0 {
		in := info
		in.BitrateSource = BitrateSourceUnknown
		in.BitrateMbps = 0
		in.BitrateConfidence = 0
		// Keep the configured fallback only as a non-mandatory reference for
		// gap gating; it must never trigger upgrades by itself.
		in.TargetMbps = cfg.FallbackBitrateMbps
		in.TargetSource = "adaptive-reference"
		in.Mandatory = false
		return applyTargetCap(cfg, in)
	}
	in := info
	in.TargetMbps = info.BitrateMbps * cfg.SafetyFactor * rate
	in.TargetSource = "bitrate-aware"
	in.Mandatory = true
	return applyTargetCap(cfg, in)
}

func applyTargetCap(cfg *config.Config, in TargetInfo) TargetInfo {
	if cfg.MaxTargetMbps > 0 && in.TargetMbps > cfg.MaxTargetMbps {
		in.TargetMbps = cfg.MaxTargetMbps
	}
	return in
}

func round1(v float64) float64 {
	return float64(int64(v*10+0.5)) / 10
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

func round3(v float64) float64 {
	return float64(int64(v*1000+0.5)) / 1000
}

var errNoExit = errors.New("no healthy exit available")

// refillEmergencyLocked maintains a small shared budget for emergency retry
// and hedge traffic. Normal playback never consumes it.
func (sc *adaptiveScheduler) refillEmergencyLocked(now time.Time) {
	chunk := float64(sc.cfg.ChunkSize())
	if sc.emergencyCap <= 0 {
		win := float64(sc.cfg.WindowBytes())
		sc.emergencyCap = win / 4
		if sc.emergencyCap < 4*chunk {
			sc.emergencyCap = 4 * chunk
		}
		if sc.emergencyCap > 4*1024*1024 {
			sc.emergencyCap = 4 * 1024 * 1024
		}
		sc.emergencyTokens = sc.emergencyCap
		sc.emergencyLast = now
	}
	if sc.emergencyLast.IsZero() {
		sc.emergencyLast = now
		return
	}
	dt := now.Sub(sc.emergencyLast).Seconds()
	if dt <= 0 {
		return
	}
	sc.emergencyLast = now
	target := sc.target.TargetMbps
	if target <= 0 {
		target = float64(sc.cfg.FallbackBitrateMbps)
	}
	rate := target * 0.01 * 1e6 / 8.0 // 1% of target as emergency reserve rate
	minRate := chunk / 5.0
	if rate < minRate {
		rate = minRate
	}
	sc.emergencyTokens += rate * dt
	if sc.emergencyTokens > sc.emergencyCap {
		sc.emergencyTokens = sc.emergencyCap
	}
}

func (sc *adaptiveScheduler) takeEmergencyLocked(expected int, now time.Time) bool {
	sc.refillEmergencyLocked(now)
	if sc.emergencyTokens+0.5 >= float64(expected) {
		sc.emergencyTokens -= float64(expected)
		return true
	}
	return false
}

// tryAcquireRescue reserves the bounded emergency slot for a key-chunk rescue
// attempt. It deliberately bypasses ordinary quota/token-bucket admission and
// short queues: a blocked head chunk is already stalling the client. It still
// respects media-consistency verification, line health, per-exit concurrency
// and the global one-rescue-at-a-time limit.
func (sc *adaptiveScheduler) tryAcquireRescue(owner *Exit, expected int) (*Exit, bool) {
	now := time.Now()
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.closed || sc.hedgeInflight >= 1 {
		return nil, false
	}
	for _, se := range sc.order {
		if se.e == owner || !se.active || !sc.canUseExitLocked(se, now) || se.inflight >= sc.cfg.ExitConcurrency {
			continue
		}
		if sc.drain.active && se == sc.drain.target {
			continue
		}
		se.inflight++
		sc.hedgeInflight++
		sc.sess.rescueCount.Add(1)
		return se.e, true
	}
	return nil, false
}

// tryAcquireHedge reserves a concurrency slot and byte authorization for one
// speculative backup request. Only one hedge may run per session at a time.
func (sc *adaptiveScheduler) tryAcquireHedge(owner *Exit, expected int) (*Exit, bool, bool) {
	now := time.Now()
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.closed || sc.hedgeInflight >= 1 {
		return nil, false, false
	}
	for _, se := range sc.order {
		if se.e == owner || !se.active || !sc.canUseExitLocked(se, now) || se.inflight >= sc.cfg.ExitConcurrency {
			continue
		}
		if sc.drain.active && se == sc.drain.target {
			continue
		}
		emergency := false
		if se.gate != nil && !se.gate.isUnlimited() {
			ok, _ := se.gate.tryReserve(float64(expected), now)
			if !ok {
				if !sc.takeEmergencyLocked(expected, now) {
					continue
				}
				emergency = true
			}
		}
		se.inflight++
		sc.hedgeInflight++
		return se.e, emergency, true
	}
	return nil, false, false
}

func (sc *adaptiveScheduler) doneHedge(e *Exit) {
	sc.mu.Lock()
	for _, se := range sc.order {
		if se.e == e && se.inflight > 0 {
			se.inflight--
			break
		}
	}
	if sc.hedgeInflight > 0 {
		sc.hedgeInflight--
	}
	sc.wakeLocked()
	sc.mu.Unlock()
}

// tryAcquireRetry reserves a slot and byte allowance for one failed-chunk
// retry on a verified active exit other than the failed owner. It may use a
// bounded emergency allowance when the normal quota is exhausted.
func (sc *adaptiveScheduler) tryAcquireRetry(owner *Exit, expected int) (*Exit, bool, bool) {
	now := time.Now()
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.closed {
		return nil, false, false
	}
	for _, se := range sc.order {
		if se.e == owner || !se.active || !sc.canUseExitLocked(se, now) || se.inflight >= sc.cfg.ExitConcurrency {
			continue
		}
		if sc.drain.active && se == sc.drain.target {
			continue
		}
		emergency := false
		if se.gate != nil && !se.gate.isUnlimited() {
			ok, _ := se.gate.tryReserve(float64(expected), now)
			if !ok {
				if sc.retryInflight >= 1 || !sc.takeEmergencyLocked(expected, now) {
					continue
				}
				emergency = true
			}
		}
		se.inflight++
		if emergency {
			sc.retryInflight++
		}
		return se.e, emergency, true
	}
	return nil, false, false
}

func (sc *adaptiveScheduler) doneRetry(e *Exit, emergency bool) {
	sc.mu.Lock()
	for _, se := range sc.order {
		if se.e == e && se.inflight > 0 {
			se.inflight--
			break
		}
	}
	if emergency && sc.retryInflight > 0 {
		sc.retryInflight--
	}
	sc.wakeLocked()
	sc.mu.Unlock()
}

// selectRetryExit is kept for callers/tests that only need an eligible exit;
// it never returns an unverified line.
func (sc *adaptiveScheduler) selectRetryExit(owner *Exit, permanent bool) *Exit {
	sc.onExitFailure(owner, permanent)
	list := sc.activeExits()
	for _, e := range list {
		if e != owner {
			return e
		}
	}
	return nil
}
