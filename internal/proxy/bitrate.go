package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"
)

// MediaProfile is credential-free media metadata learned only from Emby API
// traffic already passing through the proxy (principally PlaybackInfo).
type MediaProfile struct {
	ClientIP       string    `json:"-"`
	ItemID         string    `json:"item_id,omitempty"`
	MediaSourceID  string    `json:"media_source_id,omitempty"`
	PlaySessionID  string    `json:"play_session_id,omitempty"`
	BitrateBps     int64     `json:"bitrate_bps,omitempty"`
	SizeBytes      int64     `json:"size_bytes,omitempty"`
	RunTimeTicks   int64     `json:"run_time_ticks,omitempty"`
	StreamsBitrate int64     `json:"streams_bitrate,omitempty"`
	Path           string    `json:"-"`
	IsStrm         bool      `json:"is_strm,omitempty"`
	UpdatedAt      time.Time `json:"-"`
}

// MediaHint links one mapped media URL to the actual selected MediaSource when
// that association is known. Selection always prefers exact MediaSourceId /
// PlaySessionId matches; it never guesses between different versions.
type MediaHint struct {
	ItemID        string
	MediaSourceID string
	PlaySessionID string
	Profile       *MediaProfile
}

// TargetInfo is the resolved bandwidth target and where its bitrate came from.
type TargetInfo struct {
	BitrateMbps   float64 `json:"bitrate_mbps"`
	BitrateSource string  `json:"bitrate_source"` // api | estimated | unknown
	TargetMbps    float64 `json:"target_mbps"`
	TargetSource  string  `json:"target_source"`         // smart | fixed | config-fallback | legacy
	SourceKind    string  `json:"source_kind,omitempty"` // file | strm | dynamic
}

type playbackState struct {
	Paused    bool      `json:"paused"`
	UpdatedAt time.Time `json:"-"`
}

type mediaProfileStore struct {
	mu       sync.Mutex
	profiles map[string]*MediaProfile // key clientIP|itemID|mediaSourceID
	latest   map[string]*MediaProfile // key clientIP|itemID
	playback map[string]playbackState // key clientIP|playSessionID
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

// parsePlaybackInfoResponse extracts media source metadata. Only bounded,
// non-streaming JSON responses are passed here.
func parsePlaybackInfoResponse(clientIP, itemID string, body []byte) []*MediaProfile {
	var data struct {
		PlaySessionID string `json:"PlaySessionId"`
		MediaSources  []struct {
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
		} `json:"MediaSources"`
	}
	if json.Unmarshal(body, &data) != nil {
		return nil
	}
	now := time.Now()
	out := make([]*MediaProfile, 0, len(data.MediaSources))
	for _, ms := range data.MediaSources {
		p := &MediaProfile{
			ClientIP: clientIP, ItemID: itemID, MediaSourceID: ms.ID,
			PlaySessionID: data.PlaySessionID,
			BitrateBps:    ms.Bitrate, SizeBytes: ms.Size, RunTimeTicks: ms.RunTimeTicks,
			Path: ms.Path, UpdatedAt: now,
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
		out = append(out, p)
	}
	return out
}

func (st *mediaProfileStore) putProfile(p *MediaProfile) {
	if p == nil || p.ItemID == "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.profiles[profileKey(p.ClientIP, p.ItemID, p.MediaSourceID)] = p
	// Keep latest per item; only used when a stream request carries no
	// MediaSourceId at all. Explicit different versions are never mixed.
	st.latest[p.ClientIP+"|"+p.ItemID] = p
}

// lookup returns the exact selected source profile if one exists. When the
// request names a MediaSourceId we refuse to substitute a different version.
func (st *mediaProfileStore) lookup(clientIP, itemID, msid, psid string) *MediaProfile {
	st.mu.Lock()
	defer st.mu.Unlock()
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

func (st *mediaProfileStore) updateProgress(clientIP string, itemID, msid, psid string, paused *bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	keys := []string{}
	if psid != "" {
		keys = append(keys, playbackKey(clientIP, psid, ""))
	}
	if msid != "" {
		keys = append(keys, playbackKey(clientIP, "", msid))
	}
	for _, k := range keys {
		cur := st.playback[k]
		if paused != nil {
			cur.Paused = *paused
		}
		cur.UpdatedAt = now
		st.playback[k] = cur
	}
}

func (st *mediaProfileStore) isPaused(clientIP, psid, msid string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	check := func(k string) (bool, bool) {
		v, ok := st.playback[k]
		if !ok || now.Sub(v.UpdatedAt) > 30*time.Second {
			return false, false
		}
		return v.Paused, true
	}
	if psid != "" {
		if p, ok := check(playbackKey(clientIP, psid, "")); ok {
			return p
		}
	}
	if msid != "" {
		if p, ok := check(playbackKey(clientIP, "", msid)); ok {
			return p
		}
	}
	return false
}

// parseProgressBody parses a small playback progress JSON body. It never logs
// or retains credentials.
func parseProgressBody(body []byte) (itemID, msid, psid string, paused *bool) {
	var d struct {
		ItemID        string `json:"ItemId"`
		MediaSourceID string `json:"MediaSourceId"`
		PlaySessionID string `json:"PlaySessionId"`
		IsPaused      *bool  `json:"IsPaused"`
	}
	if json.Unmarshal(body, &d) != nil {
		return "", "", "", nil
	}
	return d.ItemID, d.MediaSourceID, d.PlaySessionID, d.IsPaused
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
