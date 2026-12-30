package proxy

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"embybond/internal/config"
)

func v061PairBody(protocol int, deviceID, deviceName, pairingCode string) string {
	b, _ := json.Marshal(CachePairV1Request{
		ProtocolVersion: protocol,
		DeviceID:        deviceID,
		DeviceName:      deviceName,
		PairingCode:     pairingCode,
	})
	return string(b)
}

func v061PostPair(t *testing.T, srv *Server, body, remoteIP string, tlsOn bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, CachePairPath, bytes.NewBufferString(body))
	req.RemoteAddr = remoteIP
	req.Header.Set("Content-Type", "application/json")
	if tlsOn {
		req.TLS = &tls.ConnectionState{}
	}
	rec := httptest.NewRecorder()
	srv.handleCachePairV1(rec, req)
	return rec
}

func TestV061EBCachePairAndLanHTTPFeedbackCompat(t *testing.T) {
	_, srv, sess := newAdaptiveTestScheduler(t, 2, func(cfg *config.Config) {
		v060EnableCrossDevice(cfg)
		cfg.CacheFeedbackLanHTTPCompat = true
	})
	v060BindActiveSession(t, srv, sess, "map-test", "192.168.3.20")
	if !srv.cacheFeedbackStatus().LanHTTPCompat {
		t.Fatalf("status LanHTTPCompat = false, want true")
	}

	// EBCache v0.4.x sends pairing over the main LAN HTTP address.
	rec := v061PostPair(t, srv, v061PairBody(1, "tv-livingroom-01", "EBCache Android TV", v060PairingKey), "192.168.3.20:40010", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("pair status = %d body=%s", rec.Code, rec.Body.String())
	}
	var out CachePairV1Response
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("pair response decode: %v body=%s", err, rec.Body.String())
	}
	if !out.OK || out.ProtocolVersion != 1 || out.Token != v060PairingKey || out.Endpoint != CacheFeedbackPath {
		t.Fatalf("pair response = %+v", out)
	}

	// Wrong code and malformed/incompatible pairing requests are rejected.
	if got := v061PostPair(t, srv, v061PairBody(1, "tv-livingroom-01", "EBCache", "wrong-code"), "192.168.3.21:40010", false); got.Code != http.StatusUnauthorized {
		t.Fatalf("wrong pairing code status = %d, want 401", got.Code)
	}
	if got := v061PostPair(t, srv, v061PairBody(2, "tv-livingroom-01", "EBCache", v060PairingKey), "192.168.3.22:40010", false); got.Code != http.StatusBadRequest {
		t.Fatalf("unsupported pair protocol status = %d, want 400", got.Code)
	}
	if got := v061PostPair(t, srv, v061PairBody(1, "", "EBCache", v060PairingKey), "192.168.3.23:40010", false); got.Code != http.StatusBadRequest {
		t.Fatalf("invalid pair device status = %d, want 400", got.Code)
	}
	if got := v061PostPair(t, srv, v061PairBody(1, "tv-livingroom-01", "EBCache", v060PairingKey), "8.8.8.8:40010", false); got.Code != http.StatusForbidden {
		t.Fatalf("disallowed pair source status = %d, want 403", got.Code)
	}

	// The same pairing endpoint is also mountable on the dedicated HTTPS listener.
	tlsRec := httptest.NewRecorder()
	tlsReq := httptest.NewRequest(http.MethodPost, CachePairPath, bytes.NewBufferString(v061PairBody(1, "tv-livingroom-02", "EBCache", v060PairingKey)))
	tlsReq.RemoteAddr = "192.168.3.24:40010"
	tlsReq.TLS = &tls.ConnectionState{}
	srv.serveCacheFeedbackOnly(tlsRec, tlsReq)
	if tlsRec.Code != http.StatusOK {
		t.Fatalf("HTTPS listener pair status = %d body=%s", tlsRec.Code, tlsRec.Body.String())
	}

	// Using the token returned by pairing, feedback on main LAN HTTP is
	// accepted only because compat mode is explicitly enabled.
	payload := v060Payload("map-test", 1)
	body, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, CacheFeedbackPath, bytes.NewReader(body))
	req.RemoteAddr = "192.168.3.20:40010"
	req.Header.Set("Authorization", "Bearer "+out.Token)
	fbRec := httptest.NewRecorder()
	srv.handleCacheFeedbackV1(fbRec, req)
	if fbRec.Code != http.StatusOK {
		t.Fatalf("LAN HTTP feedback status = %d body=%s", fbRec.Code, fbRec.Body.String())
	}
}

func TestV061PairRejectedWithoutCompatOrWhenDisabled(t *testing.T) {
	// Default dedicated-HTTPS mode rejects LAN cleartext pairing with 426.
	_, strictSrv, _ := newAdaptiveTestScheduler(t, 2, v060EnableCrossDevice)
	if got := v061PostPair(t, strictSrv, v061PairBody(1, "tv-livingroom-01", "EBCache", v060PairingKey), "192.168.3.20:40011", false); got.Code != http.StatusUpgradeRequired {
		t.Fatalf("cleartext pair without compat status = %d, want 426", got.Code)
	}
	// Loopback diagnostics remain usable for tests/local tooling.
	if got := v061PostPair(t, strictSrv, v061PairBody(1, "tv-livingroom-01", "EBCache", v060PairingKey), "127.0.0.1:40011", false); got.Code != http.StatusOK {
		t.Fatalf("loopback pair status = %d body=%s, want 200", got.Code, got.Body.String())
	}

	_, disabledSrv, _ := newAdaptiveTestScheduler(t, 2, func(cfg *config.Config) {})
	if got := v061PostPair(t, disabledSrv, v061PairBody(1, "tv-livingroom-01", "EBCache", v060PairingKey), "127.0.0.1:40012", false); got.Code != http.StatusNotFound {
		t.Fatalf("disabled pair status = %d, want 404", got.Code)
	}
}

func TestV061PairRoutingDoesNotExposeOtherPaths(t *testing.T) {
	_, srv, _ := newAdaptiveTestScheduler(t, 2, func(cfg *config.Config) {
		v060EnableCrossDevice(cfg)
		cfg.CacheFeedbackLanHTTPCompat = true
	})
	req := httptest.NewRequest(http.MethodGet, "/__embybond/status", nil)
	req.RemoteAddr = "192.168.3.20:40013"
	req.TLS = &tls.ConnectionState{}
	rec := httptest.NewRecorder()
	srv.serveCacheFeedbackOnly(rec, req)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "not_found") {
		t.Fatalf("unexpected path on dedicated listener status = %d body=%s", rec.Code, rec.Body.String())
	}
}
