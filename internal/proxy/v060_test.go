package proxy

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"embybond/internal/config"
)

const v060PairingKey = "test-cache-feedback-pairing-key-0123456789"

func v060EnableCrossDevice(cfg *config.Config) {
	cfg.CacheFeedbackServerEnabled = true
	cfg.CacheFeedbackPairingKey = v060PairingKey
	cfg.CacheFeedbackListen = "127.0.0.1:18443"
	cfg.CacheFeedbackAllowedCIDRs = nil
}

func v060Payload(mediaID string, seq int64) CacheFeedbackV1 {
	bitrate := 20.0
	rate := 1.0
	paused := false
	starveMS := int64(0)
	return CacheFeedbackV1{
		ProtocolVersion:           1,
		DeviceID:                  "tv-livingroom-01",
		SessionID:                 "ebcache-session-1",
		MediaSessionID:            mediaID,
		Seq:                       seq,
		ContiguousForwardBytes:    16 << 20,
		CacheCapacityBytes:        256 << 20,
		ForwardHighWatermarkBytes: 240 << 20,
		ForwardLowWatermarkBytes:  64 << 20,
		EstimatedBitrateMbps:      &bitrate,
		PlaybackRate:              &rate,
		PlaybackActive:            true,
		Paused:                    &paused,
		CacheState:                "low",
		StarvationCount:           0,
		StarvationDurationMS:      &starveMS,
		ReconnectCount:            0,
		UpdatedAt:                 time.Now().UnixMilli(),
	}
}

func v060Post(t *testing.T, srv *Server, payload CacheFeedbackV1, remoteIP, auth string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal feedback: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, CacheFeedbackPath, bytes.NewReader(body))
	req.RemoteAddr = remoteIP
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", auth)
	req.TLS = &tls.ConnectionState{}
	rec := httptest.NewRecorder()
	srv.handleCacheFeedbackV1(rec, req)
	return rec
}

func v060BindActiveSession(t *testing.T, srv *Server, sess *sessionRun, mediaID, clientIP string) {
	t.Helper()
	sess.mu.Lock()
	sess.mediaSessionID = mediaID
	sess.clientIP = clientIP
	sess.status = "running"
	sess.mu.Unlock()
	srv.registerSession(sess)
}

func TestV060ValidFeedbackChangesTargetBandwidth(t *testing.T) {
	sc, srv, sess := newAdaptiveTestScheduler(t, 2, v060EnableCrossDevice)
	v060BindActiveSession(t, srv, sess, "map-test", "192.168.3.20")
	setProfile(sc, &MediaProfile{ItemID: "item1", MediaSourceID: "ms1", PlaySessionID: "ps1", BitrateBps: 20_000_000})
	now := sc.started.Add(1500 * time.Millisecond)
	srv.crossFeedback.now = func() time.Time { return now }

	sc.mu.Lock()
	sc.refreshTargetLocked(now)
	before := sc.target.TargetMbps
	sc.mu.Unlock()
	if before < 19.9 || before > 20.1 {
		t.Fatalf("independent target before feedback = %.2f Mbps, want 20.00", before)
	}

	payload := v060Payload("map-test", 1)
	rec := v060Post(t, srv, payload, "192.168.3.20:40000", "Bearer "+v060PairingKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid feedback status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp["ok"] != true {
		t.Fatalf("valid feedback response = %s (%v)", rec.Body.String(), err)
	}

	sc.mu.Lock()
	sc.refreshTargetLocked(now)
	after := sc.target.TargetMbps
	valid := sc.dynFeedbackValid
	source := sc.dynFeedbackSource
	mult := sc.dynMultiplier
	reason := sc.dynTargetReason
	sc.mu.Unlock()
	if !valid || source != "cross_device" {
		t.Fatalf("feedback valid=%v source=%q, want valid cross_device", valid, source)
	}
	if mult < 2.99 || mult > 3.01 || after < 59.9 || after > 60.1 {
		t.Fatalf("low cache protection target = %.2f Mbps mult=%.2fx, want 60.00 Mbps @ 3.0x; reason=%s", after, mult, reason)
	}
}

func TestV060ExpiredAndWrongSessionFeedbackFallback(t *testing.T) {
	sc, srv, sess := newAdaptiveTestScheduler(t, 2, v060EnableCrossDevice)
	v060BindActiveSession(t, srv, sess, "map-test", "192.168.3.20")
	setProfile(sc, &MediaProfile{ItemID: "item1", MediaSourceID: "ms1", PlaySessionID: "ps1", BitrateBps: 20_000_000})
	now := sc.started.Add(1500 * time.Millisecond)
	srv.crossFeedback.now = func() time.Time { return now }

	// updated_at is deliberately decades stale: validity MUST come from the
	// router's local monotonic receive time, not the TV wall clock.
	payload := v060Payload("map-test", 1)
	payload.UpdatedAt = 12345
	rec := v060Post(t, srv, payload, "192.168.3.20:40001", "Bearer "+v060PairingKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("skewed updated_at feedback status = %d body=%s", rec.Code, rec.Body.String())
	}

	// Duplicate/old seq for the same session must be rejected without updating.
	dup := v060Post(t, srv, payload, "192.168.3.20:40001", "Bearer "+v060PairingKey)
	if dup.Code != http.StatusConflict || !strings.Contains(dup.Body.String(), "stale_sequence") {
		t.Fatalf("duplicate seq status = %d body=%s, want 409 stale_sequence", dup.Code, dup.Body.String())
	}

	// A well-formed payload for a non-active media session must not bind.
	wrong := v060Payload("map-does-not-exist", 1)
	wrongRec := v060Post(t, srv, wrong, "192.168.3.20:40001", "Bearer "+v060PairingKey)
	if wrongRec.Code != http.StatusConflict || !strings.Contains(wrongRec.Body.String(), "playback_session_mismatch") {
		t.Fatalf("wrong session status = %d body=%s, want 409 playback_session_mismatch", wrongRec.Code, wrongRec.Body.String())
	}

	// Unsupported protocol version must be rejected cleanly.
	badVer := v060Payload("map-test", 2)
	badVer.ProtocolVersion = 2
	badVerRec := v060Post(t, srv, badVer, "192.168.3.20:40001", "Bearer "+v060PairingKey)
	if badVerRec.Code != http.StatusBadRequest || !strings.Contains(badVerRec.Body.String(), "unsupported_protocol") {
		t.Fatalf("unsupported protocol status = %d body=%s, want 400 unsupported_protocol", badVerRec.Code, badVerRec.Body.String())
	}

	// LAN cleartext and bad pairing credentials must never be accepted.
	badAuth := v060Post(t, srv, payload, "192.168.3.20:40001", "Bearer wrong-key")
	if badAuth.Code != http.StatusUnauthorized {
		t.Fatalf("bad auth status = %d, want 401", badAuth.Code)
	}
	rawBody, _ := json.Marshal(payload)
	plainReq := httptest.NewRequest(http.MethodPost, CacheFeedbackPath, bytes.NewReader(rawBody))
	plainReq.RemoteAddr = "192.168.3.20:40001"
	plainReq.Header.Set("Authorization", "Bearer "+v060PairingKey)
	plainRec := httptest.NewRecorder()
	srv.handleCacheFeedbackV1(plainRec, plainReq)
	if plainRec.Code != http.StatusUpgradeRequired {
		t.Fatalf("LAN cleartext status = %d, want 426", plainRec.Code)
	}

	// Still valid locally within the 3s TTL.
	sc.mu.Lock()
	sc.refreshTargetLocked(now)
	targetValid := sc.target.TargetMbps
	sc.mu.Unlock()
	if targetValid < 59.9 {
		t.Fatalf("target while feedback fresh = %.2f, want ~60", targetValid)
	}

	// Local monotonic receive time advances >3s: feedback expires and the
	// scheduler falls back to the independent target without touching playback.
	later := now.Add(3100 * time.Millisecond)
	srv.crossFeedback.now = func() time.Time { return later }
	sc.mu.Lock()
	sc.refreshTargetLocked(later)
	targetFallback := sc.target.TargetMbps
	valid := sc.dynFeedbackValid
	shiftKind := sc.dynLastShiftKind
	shiftReason := sc.dynLastShiftReason
	sc.mu.Unlock()
	if valid || targetFallback < 19.9 || targetFallback > 20.1 {
		t.Fatalf("after expiry valid=%v target=%.2f, want invalid + 20.00 fallback", valid, targetFallback)
	}
	if shiftKind != "fallback" || !strings.Contains(shiftReason, "不中断播放") {
		t.Fatalf("fallback shift = %q %q", shiftKind, shiftReason)
	}
	if srv.activeFeedbackSessionByID(sess.id, "map-test") == nil {
		t.Fatalf("playback session was removed on feedback expiry")
	}
}

func TestV060SufficientCacheDoesNotActivateP3P4(t *testing.T) {
	sc, srv, sess := newAdaptiveTestScheduler(t, 4, v060EnableCrossDevice)
	v060BindActiveSession(t, srv, sess, "map-test", "192.168.3.20")
	setProfile(sc, &MediaProfile{ItemID: "item1", MediaSourceID: "ms1", PlaySessionID: "ps1", BitrateBps: 20_000_000})
	now := sc.started.Add(1500 * time.Millisecond)
	srv.crossFeedback.now = func() time.Time { return now }

	payload := v060Payload("map-test", 1)
	// Near/at forward high watermark: protection ~96s -> 1.2x, cache full.
	payload.ContiguousForwardBytes = 240 << 20
	payload.CacheState = "full"
	rec := v060Post(t, srv, payload, "192.168.3.20:40002", "Bearer "+v060PairingKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("sufficient cache feedback status = %d body=%s", rec.Code, rec.Body.String())
	}

	sc.mu.Lock()
	sc.refreshTargetLocked(now)
	target := sc.target.TargetMbps
	mult := sc.dynMultiplier
	cacheFull := sc.dynCacheFull
	sc.mu.Unlock()
	if mult < 1.19 || mult > 1.21 || target < 23.9 || target > 24.1 || !cacheFull {
		t.Fatalf("sufficient cache mult=%.2fx target=%.2f full=%v, want 1.2x / 24.00 / true", mult, target, cacheFull)
	}

	// Simulate P1+P2 only delivering 16 Mbps (< 24 target) while the TV cache is
	// already at its high watermark. This is downstream backpressure, not line
	// incapacity: P3/P4 must stay in standby.
	setEffective(sc, "A", 8, now)
	setEffective(sc, "B", 8, now)
	setOrdered(sess, 16, now)
	rep := sc.evaluate(now)

	if exitActive(rep, "C") || exitActive(rep, "D") {
		t.Fatalf("P3/P4 activated with sufficient TV cache: C=%v D=%v state=%s reason=%s",
			exitActive(rep, "C"), exitActive(rep, "D"), rep.DemandState, rep.Reason)
	}
	if rep.DemandState != "cached" && rep.DemandState != "backpressure" && rep.DemandState != "paused" {
		t.Logf("demand state with cache full = %s", rep.DemandState)
	}
}

func TestV060DedicatedHTTPSListenerOnlyServesFeedback(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	sc, srv, sess := newAdaptiveTestScheduler(t, 2, func(cfg *config.Config) {
		v060EnableCrossDevice(cfg)
		cfg.CacheFeedbackListen = addr
	})
	v060BindActiveSession(t, srv, sess, "map-test", "127.0.0.1")
	setProfile(sc, &MediaProfile{ItemID: "item1", MediaSourceID: "ms1", PlaySessionID: "ps1", BitrateBps: 20_000_000})
	if err := srv.StartCacheFeedbackListener(); err != nil {
		t.Fatalf("start listener: %v", err)
	}
	if fp := srv.FeedbackCertificateFingerprint(); len(fp) < 32 || !strings.Contains(fp, ":") {
		t.Fatalf("missing certificate fingerprint: %q", fp)
	}
	if listen := srv.FeedbackListenAddress(); listen != addr {
		t.Fatalf("listener address = %q, want %q", listen, addr)
	}

	client := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, // self-signed test certificate, pinning is verified by fingerprint
			MinVersion:         tls.VersionTLS12,
		}},
	}
	base := "https://" + addr
	payload := v060Payload("map-test", 1)
	body, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, base+CacheFeedbackPath, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+v060PairingKey)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HTTPS feedback request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTPS feedback status = %d, want 200", resp.StatusCode)
	}

	// The dedicated listener must not expose local status/control endpoints.
	statusResp, err := client.Get(base + "/__embybond/status")
	if err != nil {
		t.Fatalf("HTTPS status probe: %v", err)
	}
	_ = statusResp.Body.Close()
	if statusResp.StatusCode != http.StatusNotFound {
		t.Fatalf("dedicated listener exposed /status with HTTP %d, want 404", statusResp.StatusCode)
	}
}
