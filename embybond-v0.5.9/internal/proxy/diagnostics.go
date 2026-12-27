package proxy

import (
	"net/http"
	"time"
)

// MediaDiagnostics is a bounded, credential-free summary of media metadata
// capture and lookup. It is exposed in the local detailed status endpoint and
// the admin panel so a failed bitrate association can be diagnosed without
// logging tokens, query strings or media URLs.
type MediaDiagnostics struct {
	PlaybackInfoSeen       int64         `json:"playback_info_seen"`
	PlaybackInfoOK         int64         `json:"playback_info_ok"`
	PlaybackInfoCanceled   int64         `json:"playback_info_canceled"`
	PlaybackInfoError      int64         `json:"playback_info_error"`
	PlaybackInfoGzip       int64         `json:"playback_info_gzip"`
	PlaybackInfoParsed     int64         `json:"playback_info_parsed"`
	ItemInfoSeen           int64         `json:"item_info_seen"`
	ItemInfoOK             int64         `json:"item_info_ok"`
	ItemInfoGzip           int64         `json:"item_info_gzip"`
	ItemInfoParsed         int64         `json:"item_info_parsed"`
	ItemInfoError          int64         `json:"item_info_error"`
	StoredProfiles         int           `json:"stored_profiles"`
	StoredPlaybackStates   int           `json:"stored_playback_states"`
	DurationLookupSeen     int64         `json:"duration_lookup_seen"`
	DurationLookupOK       int64         `json:"duration_lookup_ok"`
	DurationLookupFound    int64         `json:"duration_lookup_found"`
	DurationLookupError    int64         `json:"duration_lookup_error"`
	DurationContainerSeen  int64         `json:"duration_container_seen"`
	DurationContainerFound int64         `json:"duration_container_found"`
	DurationContainerError int64         `json:"duration_container_error"`
	LastLookup             string        `json:"last_lookup,omitempty"`
	LastPlaybackInfo       *MediaCapture `json:"last_playback_info,omitempty"`
	LastItemInfo           *MediaCapture `json:"last_item_info,omitempty"`
	LastDurationLookup     *MediaCapture `json:"last_duration_lookup,omitempty"`
}

type MediaCapture struct {
	At           string `json:"at,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Status       int    `json:"status,omitempty"`
	RawBytes     int    `json:"raw_bytes,omitempty"`
	Encoding     string `json:"encoding,omitempty"`
	DecodedBytes int    `json:"decoded_bytes,omitempty"`
	Parsed       int    `json:"parsed_sources,omitempty"`
	HadBitrate   bool   `json:"had_bitrate,omitempty"`
	HadSize      bool   `json:"had_size,omitempty"`
	HadDuration  bool   `json:"had_duration,omitempty"`
	Error        string `json:"error,omitempty"`
}

type mediaDiagState struct {
	counters MediaDiagnostics
	lastPI   *MediaCapture
	lastItem *MediaCapture
	lastDur  *MediaCapture
}

func nowDiagTime() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (s *Server) diagPI(status, rawBytes int, encoding string, decodedBytes, parsed int, errMsg string, hadBitrate, hadSize, hadDuration bool) {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()
	d := &s.diag
	d.counters.PlaybackInfoSeen++
	if status == 200 {
		d.counters.PlaybackInfoOK++
	} else {
		d.counters.PlaybackInfoError++
	}
	if encoding != "" && encoding != "identity" {
		d.counters.PlaybackInfoGzip++
	}
	if parsed > 0 {
		d.counters.PlaybackInfoParsed++
	}
	d.lastPI = &MediaCapture{
		At: nowDiagTime(), Status: status, RawBytes: rawBytes, Encoding: encoding,
		DecodedBytes: decodedBytes, Parsed: parsed,
		HadBitrate: hadBitrate, HadSize: hadSize, HadDuration: hadDuration, Error: errMsg,
	}
}

func (s *Server) diagPICanceled() {
	s.diagMu.Lock()
	s.diag.counters.PlaybackInfoSeen++
	s.diag.counters.PlaybackInfoCanceled++
	s.diagMu.Unlock()
}

func (s *Server) diagItem(status, rawBytes int, encoding string, decodedBytes, parsed int, errMsg string, hadBitrate, hadSize, hadDuration bool) {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()
	d := &s.diag
	d.counters.ItemInfoSeen++
	if status == 200 {
		d.counters.ItemInfoOK++
	} else {
		d.counters.ItemInfoError++
	}
	if encoding != "" && encoding != "identity" {
		d.counters.ItemInfoGzip++
	}
	if parsed > 0 {
		d.counters.ItemInfoParsed++
	}
	d.lastItem = &MediaCapture{
		At: nowDiagTime(), Status: status, RawBytes: rawBytes, Encoding: encoding,
		DecodedBytes: decodedBytes, Parsed: parsed,
		HadBitrate: hadBitrate, HadSize: hadSize, HadDuration: hadDuration, Error: errMsg,
	}
}

func (s *Server) diagDurationStart() {
	s.diagMu.Lock()
	s.diag.counters.DurationLookupSeen++
	s.diagMu.Unlock()
}

func (s *Server) diagDuration(status, rawBytes int, encoding string, decodedBytes, parsed int, errMsg string, hadDuration bool) {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()
	d := &s.diag
	if status == http.StatusOK {
		d.counters.DurationLookupOK++
		if hadDuration {
			d.counters.DurationLookupFound++
		}
	}
	if errMsg != "" {
		d.counters.DurationLookupError++
	}
	d.lastDur = &MediaCapture{
		At: nowDiagTime(), Kind: "item-api", Status: status, RawBytes: rawBytes, Encoding: encoding,
		DecodedBytes: decodedBytes, Parsed: parsed, HadDuration: hadDuration, Error: errMsg,
	}
}

func (s *Server) diagContainerDuration(status, rawBytes int, container string, found bool, errMsg string) {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()
	d := &s.diag
	d.counters.DurationContainerSeen++
	if found {
		d.counters.DurationContainerFound++
		d.counters.DurationLookupFound++
	}
	if errMsg != "" {
		d.counters.DurationContainerError++
	}
	d.lastDur = &MediaCapture{
		At: nowDiagTime(), Kind: "container-range", Status: status, RawBytes: rawBytes,
		Encoding: container, HadDuration: found, Error: errMsg,
	}
}

func (s *Server) diagLookup(note string) {
	s.diagMu.Lock()
	s.diag.counters.LastLookup = note
	s.diagMu.Unlock()
}

func (s *Server) mediaDiagnostics() MediaDiagnostics {
	s.diagMu.Lock()
	out := s.diag.counters
	if s.diag.lastPI != nil {
		cp := *s.diag.lastPI
		out.LastPlaybackInfo = &cp
	}
	if s.diag.lastItem != nil {
		cp := *s.diag.lastItem
		out.LastItemInfo = &cp
	}
	if s.diag.lastDur != nil {
		cp := *s.diag.lastDur
		out.LastDurationLookup = &cp
	}
	s.diagMu.Unlock()
	out.StoredProfiles, out.StoredPlaybackStates = s.profiles.stats()
	return out
}

func sanitizeDiagErr(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if len(msg) > 160 {
		msg = msg[:160]
	}
	return msg
}

func summarizeCaptured(profs []*MediaProfile, stored int) (hadBitrate, hadSize, hadDuration bool) {
	for _, p := range profs {
		if p == nil {
			continue
		}
		if p.BitrateBps > 0 || p.StreamsBitrate > 0 {
			hadBitrate = true
		}
		if p.SizeBytes > 0 {
			hadSize = true
		}
		if p.RunTimeTicks > 0 {
			hadDuration = true
		}
	}
	return
}

func (s *Server) capturePlaybackInfoResponse(resp *http.Response, info reqInfo, body []byte) {
	enc := resp.Header.Get("Content-Encoding")
	decoded, derr := decodeJSONBody(body, enc)
	var profs []*MediaProfile
	var perr error
	decodedLen := len(decoded)
	if derr == nil {
		profs, perr = parsePlaybackInfoResponseDetailed(info.clientIP, info.itemID, decoded)
	}
	errMsg := sanitizeDiagErr(derr)
	if errMsg == "" && perr != nil {
		errMsg = sanitizeDiagErr(perr)
	}
	parsed := 0
	for i, p := range profs {
		if p == nil {
			continue
		}
		if i == 0 && info.playSessionReq != "" && p.PlaySessionID == "" {
			p.PlaySessionID = info.playSessionReq
		}
		if p.MediaSourceID == "" && info.mediaSourceReq != "" {
			p.MediaSourceID = info.mediaSourceReq
		}
		p.AuthKey = info.authKey
		if p.RunTimeTicks > 0 {
			p.DurationSource = "playback-info"
		}
		s.profiles.putProfile(p)
		parsed++
	}
	hadBR, hadSize, hadDur := summarizeCaptured(profs, parsed)
	s.diagPI(resp.StatusCode, len(body), enc, decodedLen, parsed, errMsg, hadBR, hadSize, hadDur)
}

func (s *Server) captureItemDetailResponse(resp *http.Response, info reqInfo, itemID string, body []byte) {
	enc := resp.Header.Get("Content-Encoding")
	decoded, derr := decodeJSONBody(body, enc)
	var profs []*MediaProfile
	var perr error
	if derr == nil {
		profs, perr = parsePlaybackInfoResponseDetailed(info.clientIP, itemID, decoded)
	}
	errMsg := sanitizeDiagErr(derr)
	if errMsg == "" && perr != nil {
		errMsg = sanitizeDiagErr(perr)
	}
	parsed := 0
	for _, p := range profs {
		if p == nil {
			continue
		}
		p.AuthKey = info.authKey
		if p.RunTimeTicks > 0 {
			p.DurationSource = "item-detail"
		}
		s.profiles.putProfile(p)
		parsed++
	}
	hadBR, hadSize, hadDur := summarizeCaptured(profs, parsed)
	s.diagItem(resp.StatusCode, len(body), enc, len(decoded), parsed, errMsg, hadBR, hadSize, hadDur)
}
