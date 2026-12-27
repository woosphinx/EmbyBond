package proxy

import (
	"time"
)

// consumptionSample is one valid interval between consecutive trustable Emby
// playback progress updates. Bytes are the bytes actually written to the
// client during that interval; mediaSec is the playback-position advance.
type consumptionSample struct {
	at       time.Time
	wallSec  float64
	mediaSec float64
	bytes    int64
	rate     float64
}

// consumptionEstimator learns the media's average bitrate from real playback
// consumption only when (a) playback progress is fresh and advancing, and (b)
// the interval is continuous without pause/seek/rate/session change. It is
// deliberately conservative: without progress reports it stays unknown.
type consumptionEstimator struct {
	sess    *sessionRun
	started time.Time

	hasBaseline    bool
	baselineAt     time.Time
	baselinePosSec float64
	baselineBytes  int64
	baselineBuf    int64
	baselineRate   float64
	baselinePSID   string
	baselineMSID   string

	lastProcessed time.Time
	samples       []consumptionSample
	reason        string
}

const (
	// Up to ~4.5 minutes of 10-second progress reports. Circular trimming keeps
	// memory tiny on the router.
	maxConsumptionSamples = 64
	consumptionSampleGap  = 40 * time.Second
)

func newConsumptionEstimator(sess *sessionRun, started time.Time) *consumptionEstimator {
	return &consumptionEstimator{sess: sess, started: started, reason: "等待可信播放进度样本"}
}

func (e *consumptionEstimator) resetBaseline(reason string, at time.Time, posSec float64, delivered int64, rate float64, psid, msid string) {
	e.samples = nil
	e.setBaseline(reason, at, posSec, delivered, rate, psid, msid)
}

// setBaseline advances the reference point while preserving accumulated
// samples. resetBaseline is used whenever the learning window must be cleared.
func (e *consumptionEstimator) setBaseline(reason string, at time.Time, posSec float64, delivered int64, rate float64, psid, msid string) {
	e.hasBaseline = true
	e.baselineAt = at
	e.baselinePosSec = posSec
	e.baselineBytes = delivered
	if e.sess != nil {
		e.baselineBuf = e.sess.bufferedBytes()
	}
	e.baselineRate = rate
	e.baselinePSID = psid
	e.baselineMSID = msid
	e.reason = reason
}

func (e *consumptionEstimator) clear(reason string, progress playbackState, delivered int64, rate float64) {
	e.samples = nil
	e.hasBaseline = false
	e.reason = reason
	if !progress.UpdatedAt.IsZero() && progress.HasPosition {
		e.resetBaseline(reason, progress.UpdatedAt, float64(progress.PositionTicks)/1e7, delivered, rate,
			progress.PlaySessionID, progress.MediaSourceID)
		e.lastProcessed = progress.UpdatedAt
	}
}

type learningEstimate struct {
	Mbps       float64
	Confidence float64
	Level      string
	Samples    int
	WindowSec  float64
	MediaSec   float64
	Reason     string
}

func normalizeRate(r float64) float64 {
	if r < 0.25 {
		return 1
	}
	if r > 4 {
		return 4
	}
	return r
}

// observe processes at most one new progress report per call and returns the
// current estimate, if any. Confidences are intentionally coarse: 低/中/高
// represent sample length and stability, never a claim of exact source bitrate.
func (e *consumptionEstimator) observe(now time.Time, progress playbackState, hasProgress bool, paused bool) learningEstimate {
	_ = now
	if e == nil {
		return learningEstimate{Reason: "learning disabled"}
	}
	if !hasProgress {
		e.samples = nil
		e.hasBaseline = false
		e.lastProcessed = time.Time{}
		e.reason = "播放进度缺失或过期，保持未知码率"
		return learningEstimate{Reason: e.reason}
	}
	delivered := int64(0)
	if e.sess != nil {
		delivered = e.sess.deliveredTotal()
	}
	rate := normalizeRate(progress.PlaybackRate)
	if paused {
		e.clear("暂停或停止，已重置学习窗口", progress, delivered, rate)
		e.lastProcessed = progress.UpdatedAt
		return learningEstimate{Reason: "暂停或停止，已重置学习窗口"}
	}
	if !progress.HasPosition {
		e.samples = nil
		e.hasBaseline = false
		e.reason = "进度上报缺少 PositionTicks"
		return learningEstimate{Reason: e.reason}
	}
	if !progress.UpdatedAt.IsZero() && progress.UpdatedAt.Equal(e.lastProcessed) {
		return e.estimate()
	}
	posSec := float64(progress.PositionTicks) / 1e7
	updateAt := progress.UpdatedAt
	if updateAt.IsZero() {
		updateAt = time.Now()
	}
	e.lastProcessed = updateAt
	psid := progress.PlaySessionID
	msid := progress.MediaSourceID
	if !e.hasBaseline {
		e.resetBaseline("已建立播放进度基线", updateAt, posSec, delivered, rate, psid, msid)
		return e.estimate()
	}
	// Session or selected source changed (version/server switch).
	if (e.baselinePSID != "" && psid != "" && psid != e.baselinePSID) ||
		(e.baselineMSID != "" && msid != "" && msid != e.baselineMSID) {
		e.resetBaseline("播放会话或媒体源改变，重新学习", updateAt, posSec, delivered, rate, psid, msid)
		return e.estimate()
	}
	dWall := updateAt.Sub(e.baselineAt)
	dPos := posSec - e.baselinePosSec
	dBytes := delivered - e.baselineBytes
	// Exclude startup fast prebuffer spikes: the first few seconds after the
	// first byte are not used as a learning interval.
	if e.sess != nil && now.Sub(e.sess.startTime()) < 3*time.Second {
		e.resetBaseline("起播预读阶段，等待稳定播放", updateAt, posSec, delivered, rate, psid, msid)
		return e.estimate()
	}
	invalid := ""
	switch {
	case dWall <= 0:
		invalid = "进度时间戳异常，重置学习"
	case dWall > consumptionSampleGap:
		invalid = "进度上报间隔过长，重置学习"
	case e.baselineRate > 0 && (rate > e.baselineRate*1.15 || rate < e.baselineRate*0.85):
		invalid = "播放倍速变化，重置学习"
	case dPos < -1.5:
		invalid = "检测到回退/拖动，重置学习"
	case dPos > dWall.Seconds()*rate*2.2+5:
		invalid = "检测到向前拖动或跳过片头，重置学习"
	case dPos < 0.5:
		invalid = "播放进度未推进（可能缓冲或停读），重置学习"
	case dBytes < 0:
		invalid = "交付字节回退异常，重置学习"
	}
	if invalid != "" {
		e.resetBaseline(invalid, updateAt, posSec, delivered, rate, psid, msid)
		return e.estimate()
	}
	// Net consumption excludes bytes still sitting in the proxy's reorder
	// buffer. A large buffer swing means this interval is not representative of
	// steady playback consumption, so skip it rather than report a biased rate.
	validBytes := dBytes
	if e.sess != nil {
		validBytes = dBytes - (e.sess.bufferedBytes() - e.baselineBuf)
	}
	if validBytes <= 0 || (dBytes > 0 && validBytes < dBytes/4) {
		e.resetBaseline("缓存量变化明显，等待缓存状态相近的窗口", updateAt, posSec, delivered, rate, psid, msid)
		return e.estimate()
	}
	sm := consumptionSample{at: updateAt, wallSec: dWall.Seconds(), mediaSec: dPos, bytes: validBytes, rate: rate}
	e.samples = append(e.samples, sm)
	if len(e.samples) > maxConsumptionSamples {
		e.samples = append([]consumptionSample(nil), e.samples[len(e.samples)-maxConsumptionSamples:]...)
	}
	e.setBaseline("已记录有效播放进度样本", updateAt, posSec, delivered, rate, psid, msid)
	return e.estimate()
}

func (e *consumptionEstimator) estimate() learningEstimate {
	if len(e.samples) == 0 {
		return learningEstimate{Reason: e.reason}
	}
	nowRef := e.samples[len(e.samples)-1].at
	type windowSpec struct {
		window  time.Duration
		needSec float64
		level   string
		conf    float64
	}
	specs := []windowSpec{
		{window: 270 * time.Second, needSec: 200, level: "high", conf: 0.82},
		{window: 150 * time.Second, needSec: 100, level: "medium", conf: 0.65},
		{window: 75 * time.Second, needSec: 50, level: "low", conf: 0.45},
	}
	var latest learningEstimate
	for _, sp := range specs {
		cutoff := nowRef.Add(-sp.window)
		var bytes int64
		var mediaSec, wallSec float64
		count := 0
		for i := len(e.samples) - 1; i >= 0; i-- {
			s := e.samples[i]
			if s.at.Before(cutoff) {
				break
			}
			bytes += s.bytes
			mediaSec += s.mediaSec
			wallSec += s.wallSec
			count++
		}
		latest = learningEstimate{
			Samples: count, WindowSec: wallSec, MediaSec: mediaSec,
			Reason: "有效样本不足，继续观察",
		}
		if mediaSec < sp.needSec || bytes <= 0 {
			continue
		}
		// PositionTicks itself advances at the playback rate, so bytes divided
		// by media-position seconds already normalizes 2x playback back to the
		// source average bitrate. refreshTarget multiplies it by the current
		// rate again when sizing actual network demand.
		mbps := float64(bytes) * 8 / mediaSec / 1e6
		if mbps <= 0 || mbps > 5000 {
			continue
		}
		return learningEstimate{
			Mbps: mbps, Confidence: sp.conf, Level: sp.level, Samples: count,
			WindowSec: wallSec, MediaSec: mediaSec,
			Reason: "根据实际播放进度与交付字节估算（估算值，非原始码率）",
		}
	}
	if latest.Reason == "" {
		latest.Reason = e.reason
	}
	return latest
}
