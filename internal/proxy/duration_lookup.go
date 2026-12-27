package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	embyAuthTTL                  = 30 * time.Minute
	maxEmbyAuthEntries           = 64
	durationLookupTimeout        = 1500 * time.Millisecond
	durationLookupMaxBody        = 1 << 20
	durationSuccessTTL           = 30 * time.Minute
	durationFailureTTL           = 10 * time.Minute
	durationLookupCap            = 128
	maxConcurrentDurationLookups = 4
)

// embyClientAuth lives only in memory. It is captured from the client's own
// authenticated Emby API traffic and used solely for the targeted duration
// lookup; it is never written to logs, status payloads or disk.
type embyClientAuth struct {
	Key              string
	ClientIP         string
	Origin           string
	DeviceID         string
	UserID           string
	Token            string
	Authorization    string
	TokenFingerprint string
	UpdatedAt        time.Time
}

type durationLookupEntry struct {
	at          time.Time
	nextAllowed time.Time
	inFlight    bool
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func tokenFromAuthorization(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(v), "bearer ") {
		return strings.TrimSpace(v[7:])
	}
	// Emby MediaBrowser authorization: MediaBrowser Client="...", Token="...".
	lower := strings.ToLower(v)
	for _, key := range []string{"token=", "accesstoken="} {
		i := strings.Index(lower, key)
		if i < 0 {
			continue
		}
		rest := strings.TrimSpace(v[i+len(key):])
		if strings.HasPrefix(rest, `"`) {
			rest = rest[1:]
			if j := strings.IndexByte(rest, '"'); j >= 0 {
				rest = rest[:j]
			}
		} else {
			if j := strings.IndexAny(rest, ",; "); j >= 0 {
				rest = rest[:j]
			}
		}
		if rest != "" {
			return rest
		}
	}
	return ""
}

func extractEmbyAuth(h http.Header, q url.Values) (token, authHeader string) {
	authHeader = strings.TrimSpace(h.Get("Authorization"))
	token = firstNonEmpty(
		h.Get("X-Emby-Token"),
		h.Get("X-MediaBrowser-Token"),
		q.Get("api_key"),
		q.Get("ApiKey"),
		q.Get("X-Emby-Token"),
		q.Get("AccessToken"),
		tokenFromAuthorization(authHeader),
	)
	return
}

// userIDFromPathOrQuery extracts only the Emby user ID from traffic already
// flowing through the proxy, for example /Users/{uid}/Items/{id} or ?UserId=.
func userIDFromPathOrQuery(p string, q url.Values) string {
	if q != nil {
		if uid := firstNonEmpty(q.Get("UserId"), q.Get("userId")); uid != "" {
			return uid
		}
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		if strings.EqualFold(parts[i], "Users") {
			if uid := strings.TrimSpace(parts[i+1]); uid != "" && !strings.EqualFold(uid, "authenticatebyname") {
				return uid
			}
		}
	}
	return ""
}

func tokenFingerprint(token, authHeader string) string {
	secret := strings.TrimSpace(token)
	if secret == "" {
		secret = strings.TrimSpace(authHeader)
	}
	if secret == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:16])
}

// embyAuthKey binds a captured credential to its client origin and device.
// It is a one-way digest (never reversible to the raw token) and is the only
// identifier stored in mapping hints or dedupe keys.
func embyAuthKey(clientIP, origin, deviceID, token, authHeader string) string {
	fp := tokenFingerprint(token, authHeader)
	if fp == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{clientIP, origin, deviceID, fp}, "|")))
	return hex.EncodeToString(sum[:16])
}

func deviceIDFromHeaders(h http.Header, authHeader string) string {
	if v := firstNonEmpty(h.Get("X-Emby-Device-Id"), h.Get("X-Emby-DeviceId"), h.Get("X-MediaBrowser-DeviceId")); v != "" {
		return v
	}
	lower := strings.ToLower(authHeader)
	for _, key := range []string{"deviceid=", "device-id="} {
		i := strings.Index(lower, key)
		if i < 0 {
			continue
		}
		rest := strings.TrimSpace(authHeader[i+len(key):])
		if strings.HasPrefix(rest, `"`) {
			rest = rest[1:]
			if j := strings.IndexByte(rest, '"'); j >= 0 {
				rest = rest[:j]
			}
		} else if j := strings.IndexAny(rest, ",; "); j >= 0 {
			rest = rest[:j]
		}
		if rest != "" {
			return rest
		}
	}
	return ""
}

// rememberEmbyAuth stores a credential only after the upstream API accepted
// the request. Entries are keyed by client+origin+device+token fingerprint, so
// two Emby accounts or two clients sharing one LAN IP never overwrite or lend
// credentials to each other.
func (s *Server) rememberEmbyAuth(info reqInfo) {
	key := embyAuthKey(info.clientIP, info.origin, info.deviceID, info.authToken, info.authHeader)
	if key == "" || info.clientIP == "" {
		return
	}
	now := time.Now()
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.authCache == nil {
		s.authCache = map[string]embyClientAuth{}
	}
	for k, v := range s.authCache {
		if now.Sub(v.UpdatedAt) > embyAuthTTL {
			delete(s.authCache, k)
		}
	}
	cur := s.authCache[key]
	cur.Key = key
	cur.ClientIP = info.clientIP
	cur.Origin = info.origin
	cur.DeviceID = info.deviceID
	if info.userID != "" {
		cur.UserID = info.userID
	}
	if info.authToken != "" {
		cur.Token = info.authToken
	}
	if info.authHeader != "" {
		cur.Authorization = info.authHeader
	}
	cur.TokenFingerprint = tokenFingerprint(cur.Token, cur.Authorization)
	cur.UpdatedAt = now
	// Bound memory even if a misbehaving source presents many client IPs.
	for len(s.authCache) >= maxEmbyAuthEntries {
		if _, exists := s.authCache[key]; exists && len(s.authCache) == maxEmbyAuthEntries {
			break
		}
		var oldestKey string
		var oldest time.Time
		for k, v := range s.authCache {
			if k == key {
				continue
			}
			if oldestKey == "" || v.UpdatedAt.Before(oldest) {
				oldestKey, oldest = k, v.UpdatedAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.authCache, oldestKey)
	}
	s.authCache[key] = cur
}

func (s *Server) forgetEmbyAuth(info reqInfo) {
	key := embyAuthKey(info.clientIP, info.origin, info.deviceID, info.authToken, info.authHeader)
	if key == "" {
		return
	}
	s.authMu.Lock()
	delete(s.authCache, key)
	s.authMu.Unlock()
}

// getEmbyAuth resolves a credential for a media request. When the mapping has
// a reliable auth key, only that exact entry is eligible. The legacy fallback
// is accepted only when the client IP has exactly one unambiguous entry (used
// by older callers/tests); multiple accounts under one IP require a binding.
func (s *Server) getEmbyAuth(clientIP, authKey, userID string) (embyClientAuth, bool) {
	now := time.Now()
	s.authMu.Lock()
	defer s.authMu.Unlock()
	valid := func(v embyClientAuth) bool {
		if now.Sub(v.UpdatedAt) > embyAuthTTL {
			return false
		}
		if v.Token == "" && v.Authorization == "" {
			return false
		}
		if userID != "" && v.UserID != "" && v.UserID != userID {
			return false
		}
		return true
	}
	if authKey != "" {
		v, ok := s.authCache[authKey]
		if !ok || v.ClientIP != clientIP || !valid(v) {
			return embyClientAuth{}, false
		}
		return v, true
	}
	var match embyClientAuth
	count := 0
	for _, v := range s.authCache {
		if v.ClientIP != clientIP || !valid(v) {
			continue
		}
		match = v
		count++
	}
	if count == 1 {
		return match, true
	}
	return embyClientAuth{}, false
}

func (s *Server) beginDurationLookup(key string) bool {
	now := time.Now()
	s.durMu.Lock()
	defer s.durMu.Unlock()
	if s.durLookups == nil {
		s.durLookups = map[string]durationLookupEntry{}
	}
	for k, v := range s.durLookups {
		if !v.inFlight && now.Sub(v.at) > time.Hour {
			delete(s.durLookups, k)
		}
	}
	if v, ok := s.durLookups[key]; ok {
		if v.inFlight || now.Before(v.nextAllowed) {
			return false
		}
	}
	// Tentatively hold the failure cooldown while in flight, so concurrent
	// media range requests cannot launch duplicate metadata queries.
	s.durLookups[key] = durationLookupEntry{at: now, nextAllowed: now.Add(durationFailureTTL), inFlight: true}
	for len(s.durLookups) > durationLookupCap {
		var oldestKey string
		var oldest time.Time
		for k, v := range s.durLookups {
			if v.inFlight {
				continue
			}
			if oldestKey == "" || v.at.Before(oldest) {
				oldestKey, oldest = k, v.at
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.durLookups, oldestKey)
	}
	return true
}

func (s *Server) finishDurationLookup(key string, found bool) {
	now := time.Now()
	s.durMu.Lock()
	if s.durLookups == nil {
		s.durLookups = map[string]durationLookupEntry{}
	}
	ttl := durationFailureTTL
	if found {
		ttl = durationSuccessTTL
	}
	entry := s.durLookups[key]
	entry.at = now
	entry.nextAllowed = now.Add(ttl)
	entry.inFlight = false
	s.durLookups[key] = entry
	s.durMu.Unlock()
}

// needsDurationLookup reports whether the current profile still cannot produce
// a bitrate estimate. Profiles with an authoritative API bitrate, track
// bitrate, known duration or .strm indirection are left untouched.
func (s *Server) needsDurationLookup(hint MediaHint, clientIP string, rangeTotal int64) (itemID, msid string, ok bool) {
	if rangeTotal <= 0 {
		return "", "", false
	}
	itemID = strings.TrimSpace(hint.ItemID)
	msid = strings.TrimSpace(hint.MediaSourceID)
	psid := strings.TrimSpace(hint.PlaySessionID)
	p := s.profiles.lookup(clientIP, itemID, msid, psid)
	if p == nil && hint.Profile != nil {
		p = hint.Profile
	}
	if itemID == "" && p != nil {
		itemID = p.ItemID
	}
	if itemID == "" {
		return "", "", false
	}
	if msid == "" && p != nil {
		msid = p.MediaSourceID
	}
	if p != nil {
		if p.BitrateBps > 0 || p.StreamsBitrate > 0 || p.RunTimeTicks > 0 {
			return "", "", false
		}
	}
	return itemID, msid, true
}

// maybeLookupDuration starts at most one bounded metadata request per media
// item/source. It never blocks playback startup: the scheduler receives the
// result asynchronously and immediately re-evaluates its target.
func (s *Server) maybeLookupDuration(sc *adaptiveScheduler, hint MediaHint, clientIP string, rangeTotal int64) {
	s.maybeLookupDurationWithMedia(sc, hint, clientIP, rangeTotal, nil, nil, nil)
}

func (s *Server) maybeLookupDurationWithMedia(sc *adaptiveScheduler, hint MediaHint, clientIP string, rangeTotal int64,
	m *mapping, exit *Exit, clientHdr http.Header) {
	if s == nil || s.cfg == nil || s.cfg.OriginURL == nil {
		return
	}
	mode := s.cfg.Mode
	if mode == "" || mode == "legacy" {
		return
	}
	itemID, msid, ok := s.needsDurationLookup(hint, clientIP, rangeTotal)
	if !ok {
		return
	}
	authKey := strings.TrimSpace(hint.AuthKey)
	if authKey == "" && m != nil {
		authKey = strings.TrimSpace(m.hint.AuthKey)
	}
	key := clientIP + "|" + authKey + "|" + itemID + "|" + msid
	// Global in-flight budget: bounded metadata requests across all sessions.
	if s.lookupSem != nil {
		select {
		case s.lookupSem <- struct{}{}:
		default:
			return
		}
	}
	if !s.beginDurationLookup(key) {
		if s.lookupSem != nil {
			<-s.lookupSem
		}
		return
	}
	parent := context.Background()
	if sc != nil && sc.ctx != nil {
		parent = sc.ctx
	}
	go func() {
		if s.lookupSem != nil {
			defer func() { <-s.lookupSem }()
		}
		s.runDurationLookup(sc, parent, key, itemID, msid, clientIP, authKey, hint.UserID, rangeTotal, m, exit, clientHdr)
	}()
}

func (s *Server) runDurationLookup(sc *adaptiveScheduler, parent context.Context, key, itemID, msid, clientIP, authKey, hintUserID string, rangeTotal int64,
	m *mapping, exit *Exit, clientHdr http.Header) {
	s.diagDurationStart()
	apiErr := func(status, rawBytes int, encoding string, decodedBytes, parsed int, errMsg string) {
		s.diagDuration(status, rawBytes, encoding, decodedBytes, parsed, errMsg, false)
	}
	applyProfile := func(p *MediaProfile) {
		now := time.Now()
		p.ClientIP = clientIP
		p.AuthKey = authKey
		p.ItemID = itemID
		if msid != "" {
			p.MediaSourceID = msid
		}
		if p.MediaSourceID == "" {
			p.MediaSourceID = itemID
		}
		p.UpdatedAt = now
		s.profiles.putProfile(p)
		secs := p.RunTimeTicks / 10_000_000
		if sc != nil {
			sc.onDurationResolved(p, secs)
		}
	}
	if parent == nil {
		parent = context.Background()
	}
	if parent.Err() != nil {
		s.finishDurationLookup(key, false)
		return
	}
	// Stage 1: targeted item-detail API lookup using only the credential bound
	// to this media session. If the mapping has no reliable binding, never
	// borrow another account's token; fall through to safe container probing.
	if auth, ok := s.getEmbyAuth(clientIP, authKey, hintUserID); !ok {
		apiErr(0, 0, "", 0, 0, "未捕获到与该媒体会话绑定的 Emby 授权")
	} else {
		u := *s.cfg.OriginURL
		basePath := strings.TrimRight(u.Path, "/")
		if auth.UserID != "" {
			u.Path = basePath + "/Users/" + url.PathEscape(auth.UserID) + "/Items/" + url.PathEscape(itemID)
		} else {
			u.Path = basePath + "/Items/" + url.PathEscape(itemID)
		}
		q := u.Query()
		q.Set("Fields", "RunTimeTicks,MediaSources")
		u.RawQuery = q.Encode()
		ctx, cancel := context.WithTimeout(parent, durationLookupTimeout)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err == nil {
			req.Header.Set("Accept", "application/json")
			req.Header.Set("Accept-Encoding", "identity")
			if auth.Token != "" {
				req.Header.Set("X-Emby-Token", auth.Token)
			}
			if auth.Authorization != "" {
				req.Header.Set("Authorization", auth.Authorization)
			}
		}
		if err != nil {
			cancel()
			apiErr(0, 0, "", 0, 0, "构造时长查询失败")
		} else {
			client := s.apiClient
			if client == nil {
				client = &http.Client{Transport: s.apiTransport}
			}
			resp, derr := client.Do(req)
			if derr != nil {
				msg := "查询超时"
				if !strings.Contains(strings.ToLower(derr.Error()), "deadline") {
					msg = "查询失败：" + sanitizeDiagErr(derr)
				}
				cancel()
				apiErr(0, 0, "", 0, 0, msg)
			} else {
				raw, rerr := io.ReadAll(io.LimitReader(resp.Body, durationLookupMaxBody+1))
				resp.Body.Close()
				cancel()
				enc := resp.Header.Get("Content-Encoding")
				if rerr != nil {
					apiErr(resp.StatusCode, len(raw), enc, 0, 0, "读取响应失败")
				} else if len(raw) > durationLookupMaxBody {
					apiErr(resp.StatusCode, len(raw), enc, 0, 0, "响应超过 1 MiB 上限")
				} else if resp.StatusCode != http.StatusOK {
					apiErr(resp.StatusCode, len(raw), enc, 0, 0, fmt.Sprintf("HTTP %d", resp.StatusCode))
				} else if decoded, xerr := decodeJSONBody(raw, enc); xerr != nil {
					apiErr(resp.StatusCode, len(raw), enc, 0, 0, sanitizeDiagErr(xerr))
				} else if profs, perr := parsePlaybackInfoResponseDetailed(clientIP, itemID, decoded); perr != nil {
					apiErr(resp.StatusCode, len(raw), enc, len(decoded), 0, "解析响应失败："+sanitizeDiagErr(perr))
				} else {
					var chosen *MediaProfile
					for _, p := range profs {
						if p == nil || p.RunTimeTicks <= 0 {
							continue
						}
						if msid != "" && strings.TrimSpace(p.MediaSourceID) != msid {
							continue
						}
						chosen = p
						break
					}
					if chosen == nil {
						apiErr(resp.StatusCode, len(raw), enc, len(decoded), len(profs), "响应未包含匹配媒体源的时长")
					} else {
						chosen.DurationSource = "metadata-lookup"
						s.diagDuration(resp.StatusCode, len(raw), enc, len(decoded), len(profs), "", true)
						s.finishDurationLookup(key, true)
						applyProfile(chosen)
						return
					}
				}
			}
		}
	}

	// Stage 2: Emby's API still has no duration (common for STRM episodes whose
	// item metadata was never probed). Read only the first 256 KiB of the
	// already-signed media URL through one working exit and parse the MKV/MP4
	// container header; for MP4 with moov at the end, read the trailing 256 KiB.
	if m != nil && exit != nil && rangeTotal > 0 && parent.Err() == nil {
		dur, kind, status, rawBytes, err := s.probeContainerDuration(parent, m, exit, clientHdr, rangeTotal)
		if err == nil && dur > 0 {
			ticks := dur.Nanoseconds() / 100
			p := &MediaProfile{
				RunTimeTicks: ticks, DurationSource: "container-range",
			}
			s.diagContainerDuration(status, rawBytes, kind, true, "")
			s.finishDurationLookup(key, true)
			applyProfile(p)
			return
		}
		msg := "容器探测失败"
		if err != nil {
			msg = sanitizeDiagErr(err)
		}
		s.diagContainerDuration(status, rawBytes, kind, false, msg)
	}
	s.finishDurationLookup(key, false)
}

// probeContainerDuration issues at most two small ranged reads (head, then
// optional tail) through an existing media exit and parses container duration.
// Container probing is reserved for large media where bitrate awareness drives
// multi-line scheduling; tiny clips can rely on observed-consumption learning
// without spending an extra 256 KiB+ of upstream range traffic.
const containerProbeMinTotal = 16 << 20

func (s *Server) probeContainerDuration(parent context.Context, m *mapping, exit *Exit, clientHdr http.Header, total int64) (time.Duration, string, int, int, error) {
	if total < containerProbeMinTotal {
		return 0, "", 0, 0, fmt.Errorf("媒体长度不足 %d MiB，跳过容器探测", containerProbeMinTotal>>20)
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, containerProbeMax)
	defer cancel()
	readRange := func(start, end int64) ([]byte, int, error) {
		hdr := externalHeaders(clientHdr, fmt.Sprintf("bytes=%d-%d", start, end))
		hdr.Del("If-Range")
		resp, err := s.mediaRoundTrip(ctx, exit, m, http.MethodGet, hdr)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
		crs, cre, crTotal, okCR := ParseContentRange(resp.Header.Get("Content-Range"))
		if resp.StatusCode != http.StatusPartialContent || !okCR || crs != start || cre != end || crTotal != total {
			return nil, resp.StatusCode, fmt.Errorf("容器 Range 响应异常 HTTP %d", resp.StatusCode)
		}
		if ce != "" && ce != "identity" {
			return nil, resp.StatusCode, fmt.Errorf("容器 Range 编码异常 %s", ce)
		}
		expected := end - start + 1
		if expected <= 0 || expected > containerProbeBytes {
			return nil, resp.StatusCode, fmt.Errorf("容器探测范围过大")
		}
		buf := make([]byte, expected)
		n, rerr := io.ReadFull(resp.Body, buf)
		if rerr != nil || int64(n) != expected {
			return nil, resp.StatusCode, fmt.Errorf("容器 Range 读取不完整")
		}
		_, _ = io.CopyN(io.Discard, resp.Body, 1)
		s.traffic.addCategory(exit.ID, "container_probe", int64(expected), 0)
		return buf, resp.StatusCode, nil
	}
	headLen := int64(containerProbeBytes)
	if total < headLen {
		headLen = total
	}
	head, status, err := readRange(0, headLen-1)
	if err != nil {
		return 0, "", status, len(head), err
	}
	totalRead := len(head)
	if dur, kind, ok := parseContainerDuration(head); ok {
		return dur, kind, status, totalRead, nil
	}
	if total > headLen {
		tailStart := total - headLen
		tail, status2, err2 := readRange(tailStart, total-1)
		totalRead += len(tail)
		if err2 != nil {
			return 0, "", status2, totalRead, err2
		}
		if dur, kind, ok := parseContainerDuration(tail); ok {
			return dur, kind, status2, totalRead, nil
		}
	}
	return 0, "", status, totalRead, fmt.Errorf("容器头/尾部未识别到 MKV 或 MP4 时长")
}

// onDurationResolved refreshes the live target immediately after a late
// duration discovery. Unknown-bitrate validation is rolled back because the
// premise (missing bitrate) no longer applies; lower-priority lines are
// released at once when the highest-priority line already covers the newly
// authoritative target.
func (sc *adaptiveScheduler) onDurationResolved(p *MediaProfile, secs int64) {
	if sc == nil {
		return
	}
	now := time.Now()
	sc.mu.Lock()
	if sc.closed {
		sc.mu.Unlock()
		return
	}
	sc.refreshTargetLocked(now)
	if sc.validation.active {
		sc.cancelValidationLocked("target resolved from late duration lookup", true, now)
	}
	if sc.drain.active {
		sc.clearDrainLocked(now, "drain canceled: target resolved")
	}
	sc.shortageSince = time.Time{}
	sc.stableSince = time.Time{}
	sc.noBenefitUntil = time.Time{}
	sc.noBenefitReason = ""
	sc.lastReason = fmt.Sprintf("已补查媒体时长 %d 秒，实际媒体码率 %.2f Mbps，目标 %.2f Mbps",
		secs, sc.target.BitrateMbps, sc.target.TargetMbps)
	if sc.target.Mandatory && sc.target.TargetMbps > 0 && sc.activeCountLocked() > 1 {
		top := sc.highestActiveLocked()
		if top != nil && sc.effectiveLocked(top, now, 3*time.Second) >= sc.target.TargetMbps*0.95 {
			released := 0
			for _, se := range sc.order {
				if se.active && se != top {
					sc.deactivateLocked(se, fmt.Sprintf("standby: P%d already satisfies resolved target", top.e.Priority), now)
					released++
				}
			}
			if released > 0 {
				top.reason = "working: covers resolved target after late duration lookup"
				sc.lastReason += fmt.Sprintf("；P%d 已足够，已释放 %d 条低优先级线路", top.e.Priority, released)
			}
		}
	}
	sc.emit("duration-resolved", sc.lastReason)
	sc.wakeLocked()
	sc.mu.Unlock()
	_ = p
	sc.evaluate(now)
}
