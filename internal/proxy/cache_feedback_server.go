package proxy

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"embybond/internal/config"
)

// CacheFeedbackStatus is the credential-free cross-device feedback snapshot
// exposed in the local-only /__embybond/status endpoint.
type CacheFeedbackStatus struct {
	Enabled                bool   `json:"enabled"`
	Mode                   string `json:"mode"` // disabled | local_poll | cross_device | local_poll+cross_device
	LanHTTPCompat          bool   `json:"lan_http_compat"`
	ProtocolMin            int    `json:"protocol_min"`
	ProtocolMax            int    `json:"protocol_max"`
	Listen                 string `json:"listen,omitempty"`
	TLS                    bool   `json:"tls"`
	CertFingerprint        string `json:"cert_fingerprint,omitempty"`
	LocalPollURLConfigured bool   `json:"local_poll_url_configured"`
	ActiveSessions         int    `json:"active_sessions"`
	Accepted               int64  `json:"accepted"`
	Rejected               int64  `json:"rejected"`
	LastError              string `json:"last_error,omitempty"`
	LastAcceptedAt         string `json:"last_accepted_at,omitempty"`
	LastRejectAt           string `json:"last_reject_at,omitempty"`
	TTLMS                  int64  `json:"ttl_ms"`
}

func (s *Server) cacheFeedbackStatus() CacheFeedbackStatus {
	localPoll := s != nil && s.cfg != nil && strings.TrimSpace(s.cfg.CacheFeedbackURL) != ""
	enabled := s != nil && s.cfg != nil && s.cfg.CacheFeedbackServerEnabled
	mode := "disabled"
	switch {
	case enabled && localPoll:
		mode = "local_poll+cross_device"
	case enabled:
		mode = "cross_device"
	case localPoll:
		mode = "local_poll"
	}
	st := CacheFeedbackStatus{
		Enabled: enabled, Mode: mode,
		LanHTTPCompat: enabled && s != nil && s.cfg != nil && s.cfg.CacheFeedbackLanHTTPCompat,
		ProtocolMin:   CacheFeedbackProtocolMin, ProtocolMax: CacheFeedbackProtocolMax,
		LocalPollURLConfigured: localPoll,
		TLS:                    enabled,
		TTLMS:                  int64(cacheFeedbackTTL / time.Millisecond),
	}
	if s == nil {
		return st
	}
	if s.crossFeedback != nil {
		snap := s.crossFeedback.snapshotStatus(time.Now())
		st.ActiveSessions = snap.ActiveSessions
		st.Accepted = snap.Accepted
		st.Rejected = snap.Rejected
		st.LastError = snap.LastError
		st.LastAcceptedAt = snap.LastAcceptedAt
		st.LastRejectAt = snap.LastRejectAt
	}
	s.feedbackMu.Lock()
	st.Listen = s.feedbackListen
	st.CertFingerprint = s.feedbackFingerprint
	st.TLS = s.feedbackTLS || enabled
	s.feedbackMu.Unlock()
	if enabled && st.Listen == "" {
		st.Listen = s.cfg.CacheFeedbackListen
	}
	return st
}

// StartCacheFeedbackListener starts the dedicated HTTPS listener that serves
// ONLY POST /__embybond/cache-feedback/v1. Local management endpoints are never
// mounted on this listener, even if its bind address is reachable on the LAN.
func (s *Server) StartCacheFeedbackListener() error {
	if s == nil || s.cfg == nil || !s.cfg.CacheFeedbackServerEnabled {
		return nil
	}
	cert, fingerprint, err := loadOrGenerateFeedbackCertificate(s.cfg)
	if err != nil {
		return fmt.Errorf("cache feedback certificate: %w", err)
	}
	ln, err := net.Listen("tcp", s.cfg.CacheFeedbackListen)
	if err != nil {
		return fmt.Errorf("cache feedback listen %s: %w", s.cfg.CacheFeedbackListen, err)
	}
	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}
	httpSrv := &http.Server{
		Handler:           http.HandlerFunc(s.serveCacheFeedbackOnly),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
		TLSConfig:         tlsCfg,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	tlsLn := tls.NewListener(ln, tlsCfg)
	s.feedbackMu.Lock()
	if s.feedbackSrv != nil {
		s.feedbackMu.Unlock()
		_ = ln.Close()
		return fmt.Errorf("cache feedback listener already running")
	}
	s.feedbackSrv = httpSrv
	s.feedbackLn = tlsLn
	s.feedbackListen = ln.Addr().String()
	s.feedbackFingerprint = fingerprint
	s.feedbackTLS = true
	s.feedbackMu.Unlock()

	go func() {
		if err := httpSrv.Serve(tlsLn); err != nil && !strings.Contains(err.Error(), "use of closed network connection") && err != http.ErrServerClosed {
			if s.events != nil {
				s.events.add(Event{Kind: "cache-feedback", Error: "listener_stopped", Msg: "dedicated HTTPS cache feedback listener stopped"})
			}
		}
	}()
	return nil
}

func (s *Server) serveCacheFeedbackOnly(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	switch r.URL.Path {
	case CacheFeedbackPath:
		s.handleCacheFeedbackV1(w, r)
	case CachePairPath:
		s.handleCachePairV1(w, r)
	default:
		writeFeedbackError(w, http.StatusNotFound, "not_found", "only the cache feedback and pairing endpoints are served here")
	}
}

func (s *Server) FeedbackListenAddress() string {
	if s == nil {
		return ""
	}
	s.feedbackMu.Lock()
	defer s.feedbackMu.Unlock()
	return s.feedbackListen
}

func (s *Server) FeedbackCertificateFingerprint() string {
	if s == nil {
		return ""
	}
	s.feedbackMu.Lock()
	defer s.feedbackMu.Unlock()
	return s.feedbackFingerprint
}

func (s *Server) closeCacheFeedbackListener() {
	if s == nil {
		return
	}
	s.feedbackMu.Lock()
	srv := s.feedbackSrv
	ln := s.feedbackLn
	s.feedbackSrv = nil
	s.feedbackLn = nil
	s.feedbackMu.Unlock()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
	if ln != nil {
		_ = ln.Close()
	}
}

func feedbackFingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	hexStr := strings.ToUpper(hex.EncodeToString(sum[:]))
	parts := make([]string, 0, len(hexStr)/2)
	for i := 0; i < len(hexStr); i += 2 {
		parts = append(parts, hexStr[i:i+2])
	}
	return strings.Join(parts, ":")
}

func loadOrGenerateFeedbackCertificate(cfg *config.Config) (tls.Certificate, string, error) {
	if cfg.CacheFeedbackTLSCertFile != "" {
		cert, err := tls.LoadX509KeyPair(cfg.CacheFeedbackTLSCertFile, cfg.CacheFeedbackTLSKeyFile)
		if err != nil {
			return tls.Certificate{}, "", err
		}
		if len(cert.Certificate) == 0 {
			return tls.Certificate{}, "", fmt.Errorf("certificate file contains no certificate")
		}
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return tls.Certificate{}, "", err
		}
		cert.Leaf = leaf
		return cert, feedbackFingerprint(cert.Certificate[0]), nil
	}
	return generateSelfSignedFeedbackCertificate()
}

func generateSelfSignedFeedbackCertificate() (tls.Certificate, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	dnsNames := []string{"localhost"}
	if host, herr := os.Hostname(); herr == nil && host != "" {
		dnsNames = append(dnsNames, host)
	}
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	if addrs, aerr := net.InterfaceAddrs(); aerr == nil {
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip != nil && ip.IsPrivate() {
				ips = append(ips, ip)
			}
		}
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "EmbyBond Cache Feedback"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	if leaf, lerr := x509.ParseCertificate(der); lerr == nil {
		cert.Leaf = leaf
	}
	return cert, feedbackFingerprint(der), nil
}
