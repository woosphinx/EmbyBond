package proxy

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"embybond/internal/config"
)

// socks5DialContext returns a DialContext function that connects to targetAddr
// through a no-auth SOCKS5 proxy at socksAddr (always IPv4/TCP locally).
func socks5DialContext(socksAddr string, dialTimeout time.Duration) func(ctx context.Context, network, targetAddr string) (net.Conn, error) {
	return func(ctx context.Context, network, targetAddr string) (net.Conn, error) {
		if network != "tcp" && network != "tcp4" && network != "tcp6" {
			return nil, fmt.Errorf("socks5: unsupported network %s", network)
		}
		d := net.Dialer{Timeout: dialTimeout}
		c, err := d.DialContext(ctx, "tcp", socksAddr)
		if err != nil {
			return nil, fmt.Errorf("socks5 dial proxy: %w", err)
		}
		ok := false
		defer func() {
			if !ok {
				c.Close()
			}
		}()
		if dl, has := ctx.Deadline(); has {
			c.SetDeadline(dl)
		} else {
			c.SetDeadline(time.Now().Add(15 * time.Second))
		}
		if tc, isTCP := c.(*net.TCPConn); isTCP {
			tc.SetNoDelay(true)
		}
		// greeting: VER=5, NMETHODS=1, METHOD=0 (no auth)
		if _, err := c.Write([]byte{5, 1, 0}); err != nil {
			return nil, fmt.Errorf("socks5 greeting: %w", err)
		}
		var rep [2]byte
		if _, err := io.ReadFull(c, rep[:]); err != nil {
			return nil, fmt.Errorf("socks5 greeting reply: %w", err)
		}
		if rep[0] != 5 || rep[1] != 0 {
			return nil, fmt.Errorf("socks5 auth method rejected: %v", rep)
		}
		host, portStr, err := net.SplitHostPort(targetAddr)
		if err != nil {
			return nil, fmt.Errorf("socks5 target: %w", err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("socks5 invalid port")
		}
		req := []byte{5, 1, 0}
		if ip := net.ParseIP(host); ip != nil {
			if ip4 := ip.To4(); ip4 != nil {
				req = append(req, 1)
				req = append(req, ip4...)
			} else {
				req = append(req, 4)
				req = append(req, ip.To16()...)
			}
		} else {
			if len(host) == 0 || len(host) > 255 {
				return nil, fmt.Errorf("socks5 invalid hostname")
			}
			req = append(req, 3, byte(len(host)))
			req = append(req, host...)
		}
		req = binary.BigEndian.AppendUint16(req, uint16(port))
		if _, err := c.Write(req); err != nil {
			return nil, fmt.Errorf("socks5 connect req: %w", err)
		}
		var hdr [4]byte
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return nil, fmt.Errorf("socks5 connect reply: %w", err)
		}
		if hdr[0] != 5 || hdr[1] != 0 {
			return nil, fmt.Errorf("socks5 connect rejected: code=%d", hdr[1])
		}
		var skip int
		switch hdr[3] {
		case 1:
			skip = 4 + 2
		case 4:
			skip = 16 + 2
		case 3:
			var lb [1]byte
			if _, err := io.ReadFull(c, lb[:]); err != nil {
				return nil, fmt.Errorf("socks5 reply addr: %w", err)
			}
			skip = int(lb[0]) + 2
		default:
			return nil, fmt.Errorf("socks5 reply atyp %d", hdr[3])
		}
		if _, err := io.CopyN(io.Discard, c, int64(skip)); err != nil {
			return nil, fmt.Errorf("socks5 reply tail: %w", err)
		}
		c.SetDeadline(time.Time{})
		ok = true
		return c, nil
	}
}

// Exit is one fixed upstream SOCKS5 exit with its own keep-alive HTTPS pool.
type Exit struct {
	ID       string
	Name     string
	Socks    string
	Priority int
	Enabled  bool
	tr       *http.Transport
	Client   *http.Client

	mu             sync.Mutex
	inFlight       int
	cooldownUntil  time.Time
	ewmaBps        float64
	okChunks       uint64
	failChunks     uint64
	retries        uint64
	upstreamBytes  uint64
	hedgeBytes     uint64
	discardedBytes uint64
	probeBytes     uint64
	lastErr        string
	lastErrAt      time.Time
	lastOKAt       time.Time
}

func newHTTPTransport(dial func(context.Context, string, string) (net.Conn, error), insecure bool) *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           dial,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   8,
		MaxConnsPerHost:       8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: insecure, // test-only config flag
		},
	}
}

func NewExit(cfg config.ExitConfig, insecure bool) *Exit {
	dial := socks5DialContext(cfg.Socks, 8*time.Second)
	tr := newHTTPTransport(dial, insecure)
	return &Exit{
		ID:       cfg.ID,
		Name:     cfg.Name,
		Socks:    cfg.Socks,
		Priority: cfg.Priority,
		Enabled:  !cfg.Disabled,
		tr:       tr,
		Client: &http.Client{
			Transport: tr,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (e *Exit) CloseIdle() { e.tr.CloseIdleConnections() }

func (e *Exit) beginRequest() {
	e.mu.Lock()
	e.inFlight++
	e.mu.Unlock()
}

func (e *Exit) endRequest() {
	e.mu.Lock()
	if e.inFlight > 0 {
		e.inFlight--
	}
	e.mu.Unlock()
}

func (e *Exit) markCooldown(d time.Duration) {
	if d <= 0 {
		return
	}
	e.mu.Lock()
	e.cooldownUntil = time.Now().Add(d)
	e.mu.Unlock()
}

func (e *Exit) inCooldown() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return time.Now().Before(e.cooldownUntil)
}

func (e *Exit) healthyNow() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.Enabled || time.Now().Before(e.cooldownUntil) {
		return false
	}
	staleFailure := !e.lastErrAt.IsZero() && time.Since(e.lastErrAt) < 8*time.Second &&
		e.failChunks > 0 && e.lastErrAt.After(e.lastOKAt)
	return !staleFailure
}

func (e *Exit) recordAttempt(bytes int64, elapsed time.Duration, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if bytes > 0 {
		e.upstreamBytes += uint64(bytes)
	}
	if ok {
		e.okChunks++
		e.lastOKAt = time.Now()
		if elapsed > 0 {
			bps := float64(bytes) / elapsed.Seconds()
			if e.ewmaBps == 0 {
				e.ewmaBps = bps
			} else {
				e.ewmaBps = 0.7*e.ewmaBps + 0.3*bps
			}
		}
	} else {
		e.failChunks++
	}
}

func (e *Exit) noteError(err error) {
	if err == nil {
		return
	}
	e.mu.Lock()
	e.lastErr = sanitizeErr(err)
	e.lastErrAt = time.Now()
	e.mu.Unlock()
}

func (e *Exit) recordFailure(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failChunks++
	if err != nil {
		e.lastErr = sanitizeErr(err)
		e.lastErrAt = time.Now()
	}
}

func (e *Exit) recordRetry() {
	e.mu.Lock()
	e.retries++
	e.mu.Unlock()
}

// recordDiscarded counts bytes consumed by a canceled/lost hedge attempt. It
// deliberately does not increment failChunks or mark the exit degraded.
func (e *Exit) recordDiscarded(bytes int64, _ time.Duration) {
	e.mu.Lock()
	if bytes > 0 {
		e.upstreamBytes += uint64(bytes)
		e.hedgeBytes += uint64(bytes)
	}
	e.mu.Unlock()
}

func (e *Exit) recordProbe(bytes int64) {
	if bytes <= 0 {
		return
	}
	e.mu.Lock()
	e.probeBytes += uint64(bytes)
	e.mu.Unlock()
}

func (e *Exit) recordRequest() {}

type ExitSnapshot struct {
	Name          string  `json:"name"`
	ID            string  `json:"id,omitempty"`
	Priority      int     `json:"priority"`
	Enabled       bool    `json:"enabled"`
	Cooldown      bool    `json:"cooldown,omitempty"`
	InFlight      int     `json:"in_flight,omitempty"`
	Socks         string  `json:"socks"`
	State         string  `json:"state"`
	EWMA_Mbps     float64 `json:"ewma_mbps"`
	OKChunks      uint64  `json:"ok_chunks"`
	FailedChunks  uint64  `json:"failed_chunks"`
	Retries       uint64  `json:"retries"`
	UpstreamBytes uint64  `json:"upstream_bytes"`
	HedgeBytes    uint64  `json:"hedge_bytes,omitempty"`
	ProbeBytes    uint64  `json:"probe_bytes,omitempty"`
	LastError     string  `json:"last_error,omitempty"`
	Degraded      bool    `json:"degraded"`
}

func (e *Exit) Snapshot() ExitSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	state := "idle"
	if e.okChunks > 0 {
		state = "ok"
	}
	// Degraded only while the most recent event is a failure within 30s. A
	// subsequent successful chunk restores the exit to ok automatically.
	degraded := !e.lastErrAt.IsZero() && time.Since(e.lastErrAt) < 30*time.Second &&
		e.failChunks > 0 && e.lastErrAt.After(e.lastOKAt)
	if degraded {
		state = "degraded"
	}
	cooldown := time.Now().Before(e.cooldownUntil)
	if !e.Enabled {
		state = "disabled"
	} else if cooldown {
		state = "cooldown"
	}
	return ExitSnapshot{
		Name:          e.Name,
		ID:            e.ID,
		Priority:      e.Priority,
		Enabled:       e.Enabled,
		Cooldown:      cooldown,
		InFlight:      e.inFlight,
		Socks:         e.Socks,
		State:         state,
		EWMA_Mbps:     float64(e.ewmaBps*8) / 1e6,
		OKChunks:      e.okChunks,
		FailedChunks:  e.failChunks,
		Retries:       e.retries,
		UpstreamBytes: e.upstreamBytes,
		HedgeBytes:    e.hedgeBytes,
		ProbeBytes:    e.probeBytes,
		LastError:     e.lastErr,
		Degraded:      degraded,
	}
}

// sanitizeErr produces a structured, bounded error string that is safe for
// logs and the status API. It never relies on truncation alone: URLs lose
// path/query, key=value secrets are redacted, UUIDs and long opaque tokens are
// replaced, and line breaks/control characters are collapsed.
func sanitizeErr(err error) string {
	if err == nil {
		return ""
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	s := err.Error()
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 {
			return -1
		}
		return r
	}, s)
	parts := strings.Fields(s)
	for i, p := range parts {
		if strings.Contains(p, "://") {
			if u, err := url.Parse(strings.Trim(p, "\"',;)")); err == nil && u.Host != "" {
				parts[i] = u.Scheme + "://" + u.Host + "/[redacted]"
				continue
			}
		}
		if strings.ContainsAny(p, "?&") {
			parts[i] = "[redacted-query]"
			continue
		}
		if eq := strings.IndexByte(p, '='); eq > 0 {
			k := strings.ToLower(strings.TrimSpace(p[:eq]))
			if secretKeyRe.MatchString(k) {
				parts[i] = k + "=[redacted]"
				continue
			}
		}
		trimmed := strings.Trim(p, "\"',;()")
		if uuidRe.MatchString(trimmed) || longOpaqueRe.MatchString(trimmed) {
			parts[i] = "[redacted-token]"
		}
	}
	out := strings.Join(parts, " ")
	if len(out) > 180 {
		out = out[:180] + "…"
	}
	return out
}

var (
	uuidRe       = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	longOpaqueRe = regexp.MustCompile(`^[A-Za-z0-9_\-]{32,}$`)
	secretKeyRe  = regexp.MustCompile(`(token|password|passwd|pwd|cookie|authorization|secret|signature|sig|key|uuid)`)
)
