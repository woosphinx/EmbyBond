package proxy

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// profileTTL bounds how long media metadata learned from an API response can
	// be associated with a later media request. PlaybackInfo prefetch must never
	// live forever or override a different active session.
	profileTTL = 30 * time.Minute
	// Stored entries are deliberately capped for the 256 MB router target.
	maxStoredProfiles = 384
	maxStoredPlayback = 256
	// Progress updates normally arrive every few seconds; stale progress is not
	// trusted for pause or consumption learning.
	playbackTTL = 45 * time.Second
	// Decompressed API JSON is bounded to avoid zip-bomb memory amplification.
	maxDecodedAPIBytes = 4 << 20
)

// Bitrate source identifiers. Fallback values must never be reported as a real
// media bitrate.
const (
	BitrateSourceAPI       = "emby-api"
	BitrateSourceFileSize  = "file-size-duration"
	BitrateSourceHTTPRange = "http-range-duration"
	BitrateSourceMediaMeta = "media-metadata"
	BitrateSourceObserved  = "observed-consumption"
	BitrateSourceUnknown   = "unknown"
)

// MediaProfile is credential-free media metadata learned only from Emby API
// traffic already passing through the proxy (PlaybackInfo or item detail).
type MediaProfile struct {
	ClientIP       string `json:"-"`
	ItemID         string `json:"item_id,omitempty"`
	MediaSourceID  string `json:"media_source_id,omitempty"`
	PlaySessionID  string `json:"play_session_id,omitempty"`
	BitrateBps     int64  `json:"bitrate_bps,omitempty"`
	SizeBytes      int64  `json:"size_bytes,omitempty"`
	RunTimeTicks   int64  `json:"run_time_ticks,omitempty"`
	DurationSource string `json:"duration_source,omitempty"`
	StreamsBitrate int64  `json:"streams_bitrate,omitempty"`
	Path           string `json:"-"`
	AuthKey        string `json:"-"`
	IsStrm         bool   `json:"is_strm,omitempty"`
	// ResourceLength is the verified full length of the actual media resource
	// (for example Content-Range total), never the .strm pointer file size.
	ResourceLength           int64     `json:"resource_length,omitempty"`
	ResourceLengthSource     string    `json:"resource_length_source,omitempty"`
	ResourceLengthConfidence float64   `json:"resource_length_confidence,omitempty"`
	UpdatedAt                time.Time `json:"-"`
}

// MediaHint links one mapped media URL to the actual selected MediaSource when
// that association is known. Selection always prefers exact MediaSourceId /
// PlaySessionId matches; it never guesses between different versions.
type MediaHint struct {
	ItemID        string
	MediaSourceID string
	PlaySessionID string
	Profile       *MediaProfile
	// AuthKey is a one-way digest binding this media mapping to the exact
	// successful API credential context that produced it (empty if unknown).
	AuthKey string
	UserID  string
}

// TargetInfo is the resolved bandwidth target and where its bitrate came from.
type TargetInfo struct {
	BitrateMbps       float64 `json:"bitrate_mbps"`
	BitrateSource     string  `json:"bitrate_source"`
	BitrateConfidence float64 `json:"bitrate_confidence,omitempty"`
	TargetMbps        float64 `json:"target_mbps"`
	// TargetSource: bitrate-aware | adaptive-reference | adaptive-learned |
	// fixed | legacy. For smart mode with unknown bitrate the target is only a
	// reference and Mandatory is false.
	TargetSource    string  `json:"target_source"`
	SourceKind      string  `json:"source_kind,omitempty"` // file | strm | dynamic
	Mandatory       bool    `json:"mandatory,omitempty"`
	PlaybackRate    float64 `json:"playback_rate,omitempty"`
	RangeTotalBytes int64   `json:"range_total_bytes,omitempty"`
	DurationSeconds int64   `json:"duration_seconds,omitempty"`
	DurationSource  string  `json:"duration_source,omitempty"`
	// Resource length provenance (kept separate from duration provenance so
	// .strm pointers and real media lengths can never be conflated).
	ResourceLength           int64   `json:"resource_length,omitempty"`
	ResourceLengthSource     string  `json:"resource_length_source,omitempty"`
	ResourceLengthConfidence float64 `json:"resource_length_confidence,omitempty"`
}

// ProgressUpdate is the parsed, credential-free subset of Emby playback
// progress/profile updates we need for demand learning and pause handling.
type ProgressUpdate struct {
	ItemID          string
	MediaSourceID   string
	PlaySessionID   string
	Paused          *bool
	PositionTicks   int64
	HasPosition     bool
	PlaybackRate    float64
	HasPlaybackRate bool
	PlayMethod      string
}

type playbackState struct {
	Paused        bool
	PositionTicks int64
	HasPosition   bool
	PlaybackRate  float64
	PlayMethod    string
	ItemID        string
	MediaSourceID string
	PlaySessionID string
	UpdatedAt     time.Time
}

type mediaProfileStore struct {
	mu       sync.Mutex
	profiles map[string]*MediaProfile // key clientIP|itemID|mediaSourceID
	latest   map[string]*MediaProfile // key clientIP|itemID
	playback map[string]playbackState // key clientIP|ps|<psid> or clientIP|ms|<msid>
}

func newMediaProfileStore() *mediaProfileStore {
	return &mediaProfileStore{
		profiles: map[string]*MediaProfile{},
		latest:   map[string]*MediaProfile{},
		playback: map[string]playbackState{},
	}
}

func profileKey(clientIP, itemID, msid string) string {
	return clientIP + "|" + itemID + "|" + msid
}

func playbackKey(clientIP, psid, msid string) string {
	if psid != "" {
		return clientIP + "|ps|" + psid
	}
	return clientIP + "|ms|" + msid
}

type playbackInfoSource struct {
	ID           string `json:"Id"`
	Path         string `json:"Path"`
	Protocol     string `json:"Protocol"`
	Bitrate      int64  `json:"Bitrate"`
	Size         int64  `json:"Size"`
	RunTimeTicks int64  `json:"RunTimeTicks"`
	MediaStreams []struct {
		Type    string `json:"Type"`
		BitRate int64  `json:"BitRate"`
	} `json:"MediaStreams"`
}

type playbackInfoPayload struct {
	PlaySessionID string               `json:"PlaySessionId"`
	Id            string               `json:"Id"`
	Bitrate       int64                `json:"Bitrate"`
	Size          int64                `json:"Size"`
	RunTimeTicks  int64                `json:"RunTimeTicks"`
	MediaSources  []playbackInfoSource `json:"MediaSources"`
}

// parsePlaybackInfoResponse extracts media source metadata. Both PlaybackInfo
// and GET /Users/{uid}/Items/{id} share the MediaSources shape; when the
// PlaybackInfo body lacks MediaSources the item-level fields are still usable.
func parsePlaybackInfoResponse(clientIP, itemID string, body []byte) []*MediaProfile {
	out, _ := parsePlaybackInfoResponseDetailed(clientIP, itemID, body)
	return out
}

func parsePlaybackInfoResponseDetailed(clientIP, itemID string, body []byte) ([]*MediaProfile, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, errors.New("empty json body")
	}
	var data playbackInfoPayload
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}
	now := time.Now()
	makeProfile := func(ms playbackInfoSource) *MediaProfile {
		msid := strings.TrimSpace(ms.ID)
		if msid == "" {
			msid = itemID
		}
		if itemID == "" {
			itemID = strings.TrimSpace(data.Id)
		}
		rt := ms.RunTimeTicks
		if rt <= 0 {
			rt = data.RunTimeTicks
		}
		size := ms.Size
		if size <= 0 && data.Size > 0 {
			size = data.Size
		}
		br := ms.Bitrate
		if br <= 0 && data.Bitrate > 0 && len(data.MediaSources) == 0 {
			br = data.Bitrate
		}
		p := &MediaProfile{
			ClientIP: clientIP, ItemID: itemID, MediaSourceID: msid,
			PlaySessionID: strings.TrimSpace(data.PlaySessionID),
			BitrateBps:    br, SizeBytes: size, RunTimeTicks: rt,
			Path: ms.Path, UpdatedAt: now,
		}
		if rt > 0 {
			p.DurationSource = "playback-info"
		}
		lp := strings.ToLower(strings.TrimSpace(ms.Path))
		lp = strings.SplitN(lp, "?", 2)[0]
		p.IsStrm = strings.HasSuffix(lp, ".strm") || strings.EqualFold(ms.Protocol, "strm")
		// Sum only direct media tracks (video + audio). Subtitle/external tracks
		// are not part of the container transfer and are intentionally excluded.
		for _, st := range ms.MediaStreams {
			switch strings.ToLower(st.Type) {
			case "video", "audio":
				if st.BitRate > 0 {
					p.StreamsBitrate += st.BitRate
				}
			}
		}
		return p
	}
	out := make([]*MediaProfile, 0, len(data.MediaSources))
	if len(data.MediaSources) > 0 {
		for _, ms := range data.MediaSources {
			out = append(out, makeProfile(ms))
		}
		return out, nil
	}
	// Item detail without MediaSources: keep RunTimeTicks/Size if present. The
	// media request still supplies the real resource length via Content-Range.
	if strings.TrimSpace(data.Id) != "" && data.RunTimeTicks > 0 {
		out = append(out, makeProfile(playbackInfoSource{
			ID: itemID, Size: data.Size, RunTimeTicks: data.RunTimeTicks,
		}))
	}
	return out, nil
}

func (st *mediaProfileStore) pruneLocked(now time.Time) {
	for k, p := range st.profiles {
		if p == nil || now.Sub(p.UpdatedAt) > profileTTL {
			delete(st.profiles, k)
		}
	}
	for k, p := range st.latest {
		if p == nil || now.Sub(p.UpdatedAt) > profileTTL {
			delete(st.latest, k)
			continue
		}
		if _, ok := st.profiles[profileKey(p.ClientIP, p.ItemID, p.MediaSourceID)]; !ok {
			delete(st.latest, k)
		}
	}
	for k, v := range st.playback {
		if v.UpdatedAt.IsZero() || now.Sub(v.UpdatedAt) > playbackTTL {
			delete(st.playback, k)
		}
	}
}

func (st *mediaProfileStore) trimLocked() {
	for len(st.profiles) > maxStoredProfiles {
		var oldestKey string
		var oldest time.Time
		for k, p := range st.profiles {
			if p == nil {
				oldestKey = k
				break
			}
			if oldestKey == "" || p.UpdatedAt.Before(oldest) {
				oldestKey, oldest = k, p.UpdatedAt
			}
		}
		if oldestKey == "" {
			break
		}
		if p := st.profiles[oldestKey]; p != nil {
			lk := p.ClientIP + "|" + p.ItemID
			if st.latest[lk] == p {
				delete(st.latest, lk)
			}
		}
		delete(st.profiles, oldestKey)
	}
	for len(st.playback) > maxStoredPlayback {
		var oldestKey string
		var oldest time.Time
		for k, v := range st.playback {
			if oldestKey == "" || v.UpdatedAt.Before(oldest) {
				oldestKey, oldest = k, v.UpdatedAt
			}
		}
		delete(st.playback, oldestKey)
	}
}

func (st *mediaProfileStore) putProfile(p *MediaProfile) {
	if p == nil || p.ItemID == "" {
		return
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = time.Now()
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	now := p.UpdatedAt
	st.pruneLocked(now)
	// Do not let a later item-detail response with fewer fields erase a rich
	// PlaybackInfo profile for the same client/item/source.
	key := profileKey(p.ClientIP, p.ItemID, p.MediaSourceID)
	if old := st.profiles[key]; old != nil && old.ItemID == p.ItemID && old.MediaSourceID == p.MediaSourceID {
		merged := *old
		if p.BitrateBps > 0 {
			merged.BitrateBps = p.BitrateBps
		}
		if p.SizeBytes > 0 {
			merged.SizeBytes = p.SizeBytes
		}
		if p.RunTimeTicks > 0 {
			merged.RunTimeTicks = p.RunTimeTicks
			if p.DurationSource != "" {
				merged.DurationSource = p.DurationSource
			}
		}
		if p.StreamsBitrate > 0 {
			merged.StreamsBitrate = p.StreamsBitrate
		}
		if p.PlaySessionID != "" {
			merged.PlaySessionID = p.PlaySessionID
		}
		if p.Path != "" {
			merged.Path = p.Path
			merged.IsStrm = p.IsStrm
		}
		if p.AuthKey != "" {
			merged.AuthKey = p.AuthKey
		}
		if p.ResourceLength > 0 {
			merged.ResourceLength = p.ResourceLength
			if p.ResourceLengthSource != "" {
				merged.ResourceLengthSource = p.ResourceLengthSource
			}
			merged.ResourceLengthConfidence = p.ResourceLengthConfidence
		}
		merged.UpdatedAt = now
		p = &merged
	}
	st.profiles[key] = p
	// Keep latest per item only for requests that carry no MediaSourceId; an
	// explicit different version is never substituted.
	st.latest[p.ClientIP+"|"+p.ItemID] = p
	st.trimLocked()
}

// lookup returns the exact selected source profile if one exists. When the
// request names a MediaSourceId we refuse to substitute a different version.
func (st *mediaProfileStore) lookup(clientIP, itemID, msid, psid string) *MediaProfile {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.pruneLocked(time.Now())
	cp := func(p *MediaProfile) *MediaProfile {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}
	if itemID != "" && msid != "" {
		if p := st.profiles[profileKey(clientIP, itemID, msid)]; p != nil {
			return cp(p)
		}
		return nil
	}
	if itemID != "" {
		if p := st.latest[clientIP+"|"+itemID]; p != nil {
			return cp(p)
		}
	}
	if psid != "" {
		for _, p := range st.profiles {
			if p.ClientIP == clientIP && p.PlaySessionID == psid {
				return cp(p)
			}
		}
	}
	return nil
}

func (st *mediaProfileStore) setPlaySession(clientIP, psid, msid, itemID string) {
	if psid == "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for k, p := range st.profiles {
		if p.ClientIP == clientIP && (msid == "" || p.MediaSourceID == msid) && (itemID == "" || p.ItemID == itemID) {
			p.PlaySessionID = psid
			st.profiles[k] = p
		}
	}
}

func (st *mediaProfileStore) updateProgress(clientIP string, u ProgressUpdate) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	keys := []string{}
	if u.PlaySessionID != "" {
		keys = append(keys, playbackKey(clientIP, u.PlaySessionID, ""))
	}
	if u.MediaSourceID != "" {
		keys = append(keys, playbackKey(clientIP, "", u.MediaSourceID))
	}
	if len(keys) == 0 && u.ItemID != "" {
		keys = append(keys, clientIP+"|it|"+u.ItemID)
	}
	if len(keys) == 0 {
		return
	}
	for _, k := range keys {
		cur, ok := st.playback[k]
		if !ok {
			cur.PlaybackRate = 1
		}
		if u.Paused != nil {
			cur.Paused = *u.Paused
		}
		if u.HasPosition {
			cur.PositionTicks = u.PositionTicks
			cur.HasPosition = true
		}
		if u.HasPlaybackRate && u.PlaybackRate > 0 {
			cur.PlaybackRate = u.PlaybackRate
		}
		if u.PlayMethod != "" {
			cur.PlayMethod = u.PlayMethod
		}
		if u.ItemID != "" {
			cur.ItemID = u.ItemID
		}
		if u.MediaSourceID != "" {
			cur.MediaSourceID = u.MediaSourceID
		}
		if u.PlaySessionID != "" {
			cur.PlaySessionID = u.PlaySessionID
		}
		cur.UpdatedAt = now
		st.playback[k] = cur
	}
	st.pruneLocked(now)
	st.trimLocked()
}

func (st *mediaProfileStore) snapshotPlayback(clientIP, psid, msid string) (playbackState, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	check := func(k string) (playbackState, bool) {
		v, ok := st.playback[k]
		if !ok || v.UpdatedAt.IsZero() || now.Sub(v.UpdatedAt) > playbackTTL {
			return playbackState{}, false
		}
		return v, true
	}
	if psid != "" {
		if p, ok := check(playbackKey(clientIP, psid, "")); ok {
			return p, true
		}
	}
	if msid != "" {
		if p, ok := check(playbackKey(clientIP, "", msid)); ok {
			return p, true
		}
	}
	return playbackState{}, false
}

func (st *mediaProfileStore) isPaused(clientIP, psid, msid string) bool {
	p, ok := st.snapshotPlayback(clientIP, psid, msid)
	return ok && p.Paused
}

func (st *mediaProfileStore) stats() (profiles, playback int) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.pruneLocked(time.Now())
	return len(st.profiles), len(st.playback)
}

// parseProgressBody parses a small playback progress/profile JSON body. It
// never logs or retains credentials.
func parseProgressBody(body []byte) ProgressUpdate {
	var d struct {
		ItemID        string   `json:"ItemId"`
		MediaSourceID string   `json:"MediaSourceId"`
		PlaySessionID string   `json:"PlaySessionId"`
		IsPaused      *bool    `json:"IsPaused"`
		PositionTicks *int64   `json:"PositionTicks"`
		PlaybackRate  *float64 `json:"PlaybackRate"`
		PlayMethod    string   `json:"PlayMethod"`
	}
	if json.Unmarshal(body, &d) != nil {
		return ProgressUpdate{}
	}
	u := ProgressUpdate{
		ItemID: d.ItemID, MediaSourceID: d.MediaSourceID, PlaySessionID: d.PlaySessionID,
		Paused: d.IsPaused, PlayMethod: d.PlayMethod,
	}
	if d.PositionTicks != nil {
		u.PositionTicks = *d.PositionTicks
		u.HasPosition = true
	}
	if d.PlaybackRate != nil && *d.PlaybackRate > 0 {
		u.PlaybackRate = *d.PlaybackRate
		u.HasPlaybackRate = true
	}
	return u
}

// decodeJSONBody returns a JSON copy for parsing while leaving the original
// HTTP body untouched for the client. Emby/ASP.NET commonly returns gzip when
// the TV client advertises Accept-Encoding: gzip; parsing the compressed bytes
// directly was the v0.4.0 bitrate-recognition root cause.
func decodeJSONBody(raw []byte, contentEncoding string) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty body")
	}
	enc := strings.ToLower(strings.TrimSpace(contentEncoding))
	// Content-Encoding may list multiple codings (rare for Emby); handle gzip
	// and deflate and fail safely on anything unknown.
	if strings.Contains(enc, "gzip") || (len(trimmed) >= 2 && trimmed[0] == 0x1f && trimmed[1] == 0x8b) {
		zr, err := gzip.NewReader(bytes.NewReader(trimmed))
		if err != nil {
			return nil, fmt.Errorf("gzip reader: %w", err)
		}
		defer zr.Close()
		b, err := io.ReadAll(io.LimitReader(zr, maxDecodedAPIBytes+1))
		if err != nil {
			return nil, fmt.Errorf("gzip decode: %w", err)
		}
		if len(b) > maxDecodedAPIBytes {
			return nil, errors.New("decoded json too large")
		}
		return b, nil
	}
	if strings.Contains(enc, "deflate") {
		if zr, err := zlib.NewReader(bytes.NewReader(trimmed)); err == nil {
			defer zr.Close()
			b, rerr := io.ReadAll(io.LimitReader(zr, maxDecodedAPIBytes+1))
			if rerr == nil && len(b) <= maxDecodedAPIBytes {
				return b, nil
			}
		}
		fr := flate.NewReader(bytes.NewReader(trimmed))
		defer fr.Close()
		b, err := io.ReadAll(io.LimitReader(fr, maxDecodedAPIBytes+1))
		if err != nil {
			return nil, fmt.Errorf("deflate decode: %w", err)
		}
		if len(b) > maxDecodedAPIBytes {
			return nil, errors.New("decoded json too large")
		}
		return b, nil
	}
	if enc != "" && enc != "identity" {
		return nil, fmt.Errorf("unsupported content-encoding %q", enc)
	}
	return trimmed, nil
}

// readBoundedBody reads and restores a response body for small JSON endpoints.
func replaceResponseBody(resp io.ReadCloser, limit int64) ([]byte, io.ReadCloser) {
	if resp == nil {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(resp, limit+1))
	if err != nil || int64(len(b)) > limit {
		// Reassemble best-effort; callers only invoke this on bounded API JSON.
		return nil, io.NopCloser(io.MultiReader(bytes.NewReader(b), resp))
	}
	return b, io.NopCloser(bytes.NewReader(b))
}

func itemIDFromPath(p string) string {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		if strings.EqualFold(parts[i], "Items") || strings.EqualFold(parts[i], "Videos") {
			return parts[i+1]
		}
	}
	return ""
}

// itemDetailID reports the item ID only for a single-item detail endpoint such
// as /Users/{uid}/Items/{id} or /Items/{id}; collection endpoints return "".
// The ID keeps its original case (Emby IDs are opaque strings) while path
// keywords are matched case-insensitively.
func itemDetailID(p string) string {
	trimmed := strings.TrimSpace(p)
	lp := strings.ToLower(trimmed)
	if strings.Contains(lp, "playbackinfo") || strings.Contains(lp, "/images/") ||
		strings.Contains(lp, "/stream") || strings.Contains(lp, "/download") ||
		strings.Contains(lp, "/similar") || strings.Contains(lp, "/children") ||
		strings.Contains(lp, "/seasons") || strings.Contains(lp, "/episodes") ||
		strings.Contains(lp, "/criticreviews") || strings.Contains(lp, "/theme") {
		return ""
	}
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	if !strings.EqualFold(parts[len(parts)-2], "items") {
		return ""
	}
	id := strings.TrimSpace(parts[len(parts)-1])
	if id == "" || strings.ContainsAny(id, "?=&/") {
		return ""
	}
	return id
}

func mediaHintFromRequest(clientIP, itemID, path string, q url.Values) MediaHint {
	h := MediaHint{ItemID: itemID, MediaSourceID: q.Get("MediaSourceId"), PlaySessionID: q.Get("PlaySessionId")}
	if h.ItemID == "" {
		h.ItemID = q.Get("ItemId")
	}
	if h.ItemID == "" {
		h.ItemID = itemIDFromPath(path)
	}
	return h
}
