package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	playbackHistoryVersion   = 1
	maxPlaybackHistoryCount  = 20
	maxPlaybackHistoryBytes  = 2 << 20 // hard cap: 2 MiB
	playbackHistoryMergeGap  = 5 * time.Minute
	maxPlaybackSessionIDs    = 8
	playbackHistoryFilePerm  = 0o600
	playbackHistoryDirPerm   = 0o700
	playbackHistoryWriteTemp = ".tmp"
)

// PlaybackExitDelivery records effective client delivery per configured line.
// Only priority labels (P1..P4) and byte counts are persisted; proxy node
// names/addresses/credentials are deliberately never written.
type PlaybackExitDelivery struct {
	Priority       int     `json:"priority"`
	DeliveredBytes int64   `json:"delivered_bytes"`
	Ratio          float64 `json:"ratio"`
}

// PlaybackHistoryRecord is one sanitized diagnostic summary for a valid
// playback session (or a short cache-continuation group of the same media).
// Fields whose source telemetry is unavailable are JSON null, never invented.
type PlaybackHistoryRecord struct {
	ID                             string                 `json:"id"`
	StartedAt                      string                 `json:"started_at"`
	EndedAt                        string                 `json:"ended_at"`
	EndedUnixMS                    int64                  `json:"ended_unix_ms"`
	SessionCount                   int                    `json:"session_count"`
	SessionIDs                     []string               `json:"session_ids,omitempty"`
	MediaSessionID                 string                 `json:"media_session_id,omitempty"`
	MediaKey                       string                 `json:"media_key,omitempty"`
	ItemID                         string                 `json:"item_id,omitempty"`
	TransferDurationMS             int64                  `json:"transfer_duration_ms"`
	TTFBMS                         int64                  `json:"ttfb_ms"`
	MediaBitrateMbps               *float64               `json:"media_bitrate_mbps"`
	BitrateSource                  string                 `json:"bitrate_source,omitempty"`
	BitrateConfidence              *float64               `json:"bitrate_confidence"`
	CacheProtectionAvgSec          *float64               `json:"cache_protection_avg_sec"`
	CacheProtectionMinSec          *float64               `json:"cache_protection_min_sec"`
	CacheFeedbackValidRatio        *float64               `json:"cache_feedback_valid_ratio"`
	CacheFeedbackSamples           int                    `json:"cache_feedback_samples,omitempty"`
	CacheFeedbackValidSamples      int                    `json:"cache_feedback_valid_samples,omitempty"`
	CacheMultiplierChanges         *int                   `json:"cache_multiplier_changes"`
	CacheForwardHighWatermarkBytes int64                  `json:"cache_forward_high_watermark_bytes,omitempty"`
	CacheStarvationWaits           *int64                 `json:"cache_starvation_waits"`
	CacheReconnects                *int64                 `json:"cache_reconnects"`
	CacheSessionID                 string                 `json:"cache_session_id,omitempty"`
	ExitDelivered                  []PlaybackExitDelivery `json:"exit_delivered"`
	UpstreamBytes                  int64                  `json:"upstream_bytes"`
	ExtraUpstreamBytes             int64                  `json:"extra_upstream_bytes"`
	ChunkRescueCount               int64                  `json:"chunk_rescue_count"`
	ChunkRetries                   int64                  `json:"chunk_retries"`
	EndReason                      string                 `json:"end_reason"`
}

type PlaybackHistoryFile struct {
	Version    int                     `json:"version"`
	MaxRecords int                     `json:"max_records"`
	UpdatedAt  string                  `json:"updated_at"`
	Records    []PlaybackHistoryRecord `json:"records"`
}

type playbackHistoryStore struct {
	mu          sync.Mutex
	path        string
	loaded      bool
	records     []PlaybackHistoryRecord
	now         func() time.Time
	lastWriteAt time.Time
}

func newPlaybackHistoryStore(path string) *playbackHistoryStore {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	return &playbackHistoryStore{path: strings.TrimSpace(path), now: time.Now}
}

func round4(v float64) float64 { return math.Round(v*10000) / 10000 }

func floatPtr(v float64) *float64 {
	c := v
	return &c
}

func intPtr(v int) *int {
	c := v
	return &c
}

func int64Ptr(v int64) *int64 {
	c := v
	return &c
}

// playbackMediaKey derives an opaque, bounded entity key for cache-continuation
// grouping. It includes origin identity + case-sensitive path + total length,
// normalized with SHA-256 so no URL, token or path is persisted in clear text.
func playbackMediaKey(m *mapping, total int64) string {
	if m == nil {
		return ""
	}
	u := m.baseURLSnapshot()
	if u == nil || u.Path == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if p := u.Port(); p != "" {
		host += ":" + p
	}
	path := u.EscapedPath()
	if path == "" {
		path = u.Path
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		strings.ToLower(u.Scheme), host, path, formatInt64(total),
	}, "\x00")))
	return hex.EncodeToString(sum[:8])
}

func validPlaybackSummary(sum SessionSummary) bool {
	if sum.DeliveredBytes <= 0 {
		return false
	}
	// Explicitly exclude metadata / 1-byte / tiny probe requests even if they
	// somehow created a session summary.
	if sum.RequestedBytes > 0 && sum.RequestedBytes <= 1024 {
		return false
	}
	if sum.Total > 0 && sum.Total <= 64<<10 {
		return false
	}
	r := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(sum.Range), " ", ""))
	if r == "bytes=0-0" || r == "bytes=0-1" {
		return false
	}
	if sum.ChunksTotal <= 1 && sum.DeliveredBytes < 256<<10 {
		return false
	}
	// A meaningful playback session delivered at least 1 MiB, or sustained
	// delivery over a few seconds above the tiny-probe floor.
	return sum.DeliveredBytes >= 1<<20 || (sum.DeliveredBytes >= 256<<10 && sum.DurationMS >= 3000)
}

func sanitizeToken(v string, maxLen int) string {
	v = strings.TrimSpace(v)
	if len(v) > maxLen {
		v = v[:maxLen]
	}
	return v
}

func buildPlaybackHistoryRecord(srv *Server, sum SessionSummary, now time.Time) *PlaybackHistoryRecord {
	if !validPlaybackSummary(sum) {
		return nil
	}
	nowMS := now.UnixMilli()
	transferMS := sum.DurationMS - sum.TTFBMS
	if transferMS < 0 {
		transferMS = 0
	}
	rec := &PlaybackHistoryRecord{
		ID:                 sanitizeToken(sum.ID, 64),
		StartedAt:          sum.StartedAt,
		EndedAt:            now.UTC().Format(time.RFC3339),
		EndedUnixMS:        nowMS,
		SessionCount:       1,
		SessionIDs:         nil,
		MediaSessionID:     sanitizeToken(sum.MediaSessionID, 64),
		MediaKey:           sanitizeToken(sum.MediaKey, 32),
		ItemID:             sanitizeToken(sum.ItemID, 64),
		TransferDurationMS: transferMS,
		TTFBMS:             sum.TTFBMS,
		ExitDelivered:      make([]PlaybackExitDelivery, 0, 4),
		UpstreamBytes:      sum.UpstreamBytes,
		ChunkRescueCount:   sum.RescueCount,
		ChunkRetries:       int64(sum.Retries),
		EndReason:          sanitizeToken(sum.Status, 64),
	}
	if rec.ID == "" {
		rec.ID = "session-" + formatInt64(nowMS)
	}
	if rec.EndReason == "" {
		rec.EndReason = "ended"
	}
	if sum.UpstreamBytes > sum.DeliveredBytes {
		rec.ExtraUpstreamBytes = sum.UpstreamBytes - sum.DeliveredBytes
	}
	if sum.ID != "" {
		rec.SessionIDs = []string{sanitizeToken(sum.ID, 64)}
	}
	if ad := sum.Adaptive; ad != nil {
		if ad.BitrateMbps > 0 && ad.BitrateSource != "" &&
			ad.BitrateSource != BitrateSourceUnknown && ad.BitrateSource != "adaptive-reference" {
			rec.MediaBitrateMbps = floatPtr(round2(ad.BitrateMbps))
			rec.BitrateSource = sanitizeToken(ad.BitrateSource, 32)
			if ad.BitrateConfidence > 0 {
				rec.BitrateConfidence = floatPtr(round3(ad.BitrateConfidence))
			}
		}
		rec.CacheFeedbackSamples = ad.CacheFeedbackSamples
		rec.CacheFeedbackValidSamples = ad.CacheFeedbackValidSamples
		if ad.CacheFeedbackSamples > 0 {
			rec.CacheFeedbackValidRatio = floatPtr(round3(float64(ad.CacheFeedbackValidSamples) / float64(ad.CacheFeedbackSamples)))
		}
		if ad.CacheFeedbackValidSamples > 0 {
			if ad.CacheProtectionAvgSec > 0 {
				rec.CacheProtectionAvgSec = floatPtr(round1(ad.CacheProtectionAvgSec))
			}
			if ad.CacheProtectionMinSec > 0 {
				rec.CacheProtectionMinSec = floatPtr(round1(ad.CacheProtectionMinSec))
			}
			rec.CacheMultiplierChanges = intPtr(ad.CacheMultiplierChanges)
			rec.CacheStarvationWaits = int64Ptr(ad.CacheStarvationCount)
			rec.CacheReconnects = int64Ptr(ad.CacheReconnectCount)
		}
		if ad.CacheForwardHighWatermarkBytes > 0 {
			rec.CacheForwardHighWatermarkBytes = ad.CacheForwardHighWatermarkBytes
		}
		rec.CacheSessionID = sanitizeToken(ad.CacheSessionID, 64)
	}
	// Per-line effective delivery, keyed only by configured priority P1..P4.
	priorityNames := map[int]string{}
	if srv != nil {
		for _, e := range srv.exits {
			if e != nil && e.Priority >= 1 && e.Priority <= 4 {
				priorityNames[e.Priority] = e.Name
			}
		}
	}
	if len(priorityNames) == 0 {
		// Fallback: accept P1..P4 names directly when exits are not attached.
		for _, name := range []string{"P1", "P2", "P3", "P4"} {
			if _, ok := sum.Exits[name]; ok {
				priorityNames[int(name[1]-'0')] = name
			}
		}
	}
	priorities := make([]int, 0, len(priorityNames))
	for p := range priorityNames {
		priorities = append(priorities, p)
	}
	sort.Ints(priorities)
	for _, p := range priorities {
		name := priorityNames[p]
		var delivered int64
		if tr := sum.Exits[name]; tr != nil {
			delivered = tr.DeliveredBytes
		}
		ratio := 0.0
		if sum.DeliveredBytes > 0 {
			ratio = round4(float64(delivered) / float64(sum.DeliveredBytes))
		}
		rec.ExitDelivered = append(rec.ExitDelivered, PlaybackExitDelivery{
			Priority: p, DeliveredBytes: delivered, Ratio: ratio,
		})
	}
	return rec
}

func appendSessionID(ids []string, id string) []string {
	id = sanitizeToken(id, 64)
	if id == "" {
		return ids
	}
	for _, old := range ids {
		if old == id {
			return ids
		}
	}
	ids = append(ids, id)
	if len(ids) > maxPlaybackSessionIDs {
		ids = ids[len(ids)-maxPlaybackSessionIDs:]
	}
	return ids
}

func mergePlaybackHistoryRecord(dst *PlaybackHistoryRecord, src *PlaybackHistoryRecord) {
	if dst == nil || src == nil {
		return
	}
	dst.EndedAt = src.EndedAt
	dst.EndedUnixMS = src.EndedUnixMS
	dst.SessionCount += src.SessionCount
	for _, id := range src.SessionIDs {
		dst.SessionIDs = appendSessionID(dst.SessionIDs, id)
	}
	if dst.MediaSessionID == "" {
		dst.MediaSessionID = src.MediaSessionID
	} else if src.MediaSessionID != "" && src.MediaSessionID != dst.MediaSessionID {
		// Keep the latest mapping id visible for console matching; history is
		// still explicitly marked as historical.
		dst.MediaSessionID = src.MediaSessionID
	}
	if dst.ItemID == "" {
		dst.ItemID = src.ItemID
	}
	dst.TransferDurationMS += src.TransferDurationMS
	// Keep the original first-byte latency of the playback group.
	if src.MediaBitrateMbps != nil {
		dst.MediaBitrateMbps = src.MediaBitrateMbps
		dst.BitrateSource = src.BitrateSource
		dst.BitrateConfidence = src.BitrateConfidence
	}
	if dst.CacheProtectionAvgSec == nil {
		dst.CacheProtectionAvgSec = src.CacheProtectionAvgSec
		dst.CacheProtectionMinSec = src.CacheProtectionMinSec
	} else if src.CacheProtectionAvgSec != nil && src.CacheFeedbackValidSamples > 0 {
		prevValid := dst.CacheFeedbackValidSamples
		totalValid := prevValid + src.CacheFeedbackValidSamples
		if totalValid > 0 {
			avg := (*dst.CacheProtectionAvgSec*float64(prevValid) + *src.CacheProtectionAvgSec*float64(src.CacheFeedbackValidSamples)) / float64(totalValid)
			dst.CacheProtectionAvgSec = floatPtr(round1(avg))
		}
		if src.CacheProtectionMinSec != nil && (dst.CacheProtectionMinSec == nil || *src.CacheProtectionMinSec < *dst.CacheProtectionMinSec) {
			dst.CacheProtectionMinSec = src.CacheProtectionMinSec
		}
	}
	dst.CacheFeedbackSamples += src.CacheFeedbackSamples
	dst.CacheFeedbackValidSamples += src.CacheFeedbackValidSamples
	if dst.CacheFeedbackSamples > 0 {
		dst.CacheFeedbackValidRatio = floatPtr(round3(float64(dst.CacheFeedbackValidSamples) / float64(dst.CacheFeedbackSamples)))
	}
	if src.CacheMultiplierChanges != nil {
		if dst.CacheMultiplierChanges == nil {
			dst.CacheMultiplierChanges = intPtr(0)
		}
		*dst.CacheMultiplierChanges += *src.CacheMultiplierChanges
	}
	if src.CacheForwardHighWatermarkBytes > 0 {
		dst.CacheForwardHighWatermarkBytes = src.CacheForwardHighWatermarkBytes
	}
	if src.CacheStarvationWaits != nil {
		if dst.CacheStarvationWaits == nil {
			dst.CacheStarvationWaits = int64Ptr(0)
		}
		// EBCache session counters are cumulative while the same cache session
		// is reused; add only when a new cache session contributed them.
		if src.CacheSessionID != "" && src.CacheSessionID == dst.CacheSessionID {
			if *src.CacheStarvationWaits > *dst.CacheStarvationWaits {
				*dst.CacheStarvationWaits = *src.CacheStarvationWaits
			}
		} else {
			*dst.CacheStarvationWaits += *src.CacheStarvationWaits
		}
	}
	if src.CacheReconnects != nil {
		if dst.CacheReconnects == nil {
			dst.CacheReconnects = int64Ptr(0)
		}
		if src.CacheSessionID != "" && src.CacheSessionID == dst.CacheSessionID {
			if *src.CacheReconnects > *dst.CacheReconnects {
				*dst.CacheReconnects = *src.CacheReconnects
			}
		} else {
			*dst.CacheReconnects += *src.CacheReconnects
		}
	}
	if src.CacheSessionID != "" {
		dst.CacheSessionID = src.CacheSessionID
	}
	// Merge per-priority delivered bytes and recompute shares.
	exitMap := map[int]*PlaybackExitDelivery{}
	for i := range dst.ExitDelivered {
		exitMap[dst.ExitDelivered[i].Priority] = &dst.ExitDelivered[i]
	}
	for _, srcExit := range src.ExitDelivered {
		if existing, ok := exitMap[srcExit.Priority]; ok {
			existing.DeliveredBytes += srcExit.DeliveredBytes
		} else {
			dst.ExitDelivered = append(dst.ExitDelivered, srcExit)
			exitMap[srcExit.Priority] = &dst.ExitDelivered[len(dst.ExitDelivered)-1]
		}
	}
	sort.Slice(dst.ExitDelivered, func(i, j int) bool { return dst.ExitDelivered[i].Priority < dst.ExitDelivered[j].Priority })
	var exitTotal int64
	for i := range dst.ExitDelivered {
		exitTotal += dst.ExitDelivered[i].DeliveredBytes
	}
	for i := range dst.ExitDelivered {
		if exitTotal > 0 {
			dst.ExitDelivered[i].Ratio = round4(float64(dst.ExitDelivered[i].DeliveredBytes) / float64(exitTotal))
		} else {
			dst.ExitDelivered[i].Ratio = 0
		}
	}
	dst.UpstreamBytes += src.UpstreamBytes
	dst.ExtraUpstreamBytes += src.ExtraUpstreamBytes
	dst.ChunkRescueCount += src.ChunkRescueCount
	dst.ChunkRetries += src.ChunkRetries
	dst.EndReason = src.EndReason
}

func (st *playbackHistoryStore) loadLocked() {
	if st.loaded {
		return
	}
	st.loaded = true
	raw, err := os.ReadFile(st.path)
	if err != nil {
		return
	}
	var file PlaybackHistoryFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return
	}
	if len(file.Records) > maxPlaybackHistoryCount {
		file.Records = file.Records[len(file.Records)-maxPlaybackHistoryCount:]
	}
	st.records = file.Records
}

func (st *playbackHistoryStore) saveLocked(now time.Time) {
	if st.path == "" {
		return
	}
	if len(st.records) > maxPlaybackHistoryCount {
		st.records = st.records[len(st.records)-maxPlaybackHistoryCount:]
	}
	file := PlaybackHistoryFile{
		Version: playbackHistoryVersion, MaxRecords: maxPlaybackHistoryCount,
		UpdatedAt: now.UTC().Format(time.RFC3339), Records: st.records,
	}
	raw, err := json.Marshal(file)
	if err != nil {
		return
	}
	for len(raw) > maxPlaybackHistoryBytes && len(st.records) > 1 {
		st.records = st.records[1:]
		file.Records = st.records
		raw, err = json.Marshal(file)
		if err != nil {
			return
		}
	}
	if err := os.MkdirAll(filepath.Dir(st.path), playbackHistoryDirPerm); err != nil {
		return
	}
	tmp := st.path + playbackHistoryWriteTemp
	if err := os.WriteFile(tmp, raw, playbackHistoryFilePerm); err != nil {
		return
	}
	if err := os.Rename(tmp, st.path); err != nil {
		_ = os.Remove(tmp)
		return
	}
	st.lastWriteAt = now
}

func (st *playbackHistoryStore) record(srv *Server, sum SessionSummary) {
	if st == nil || st.path == "" {
		return
	}
	now := time.Now()
	if st.now != nil {
		now = st.now()
	}
	rec := buildPlaybackHistoryRecord(srv, sum, now)
	if rec == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if n := len(st.records); n > 0 {
		last := &st.records[n-1]
		if last.MediaKey != "" && last.MediaKey == rec.MediaKey &&
			last.EndedUnixMS > 0 && rec.EndedUnixMS >= last.EndedUnixMS &&
			rec.EndedUnixMS-last.EndedUnixMS <= playbackHistoryMergeGap.Milliseconds() {
			mergePlaybackHistoryRecord(last, rec)
			st.saveLocked(now)
			return
		}
	}
	st.records = append(st.records, *rec)
	if len(st.records) > maxPlaybackHistoryCount {
		st.records = st.records[len(st.records)-maxPlaybackHistoryCount:]
	}
	st.saveLocked(now)
}

// snapshot returns a deep-enough copy for diagnostics/tests.
func (st *playbackHistoryStore) snapshot() PlaybackHistoryFile {
	out := PlaybackHistoryFile{
		Version: playbackHistoryVersion, MaxRecords: maxPlaybackHistoryCount,
		Records: []PlaybackHistoryRecord{},
	}
	if st == nil || st.path == "" {
		return out
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	out.Records = append(out.Records, st.records...)
	return out
}
