package proxy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// TrafficCounter holds per-stable-node accounting. "Session" is since the
// EmbyBond process started, Today/Month/Lifetime persist across restarts.
type TrafficCounter struct {
	Session  int64  `json:"session"`
	Today    int64  `json:"today"`
	Month    int64  `json:"month"`
	Lifetime int64  `json:"lifetime"`
	Day      string `json:"day,omitempty"`
	MonthKey string `json:"month_key,omitempty"`
	// v0.5.2 per-category accounting (application-layer bytes only; protocol
	// overhead/retransmission/provider billing are not observable here).
	ProbeBytes          int64 `json:"probe_bytes,omitempty"`           // metadata/entity samples (1-byte + 64KiB windows)
	ValidationBytes     int64 `json:"validation_bytes,omitempty"`      // on-demand standby consistency verification
	ContainerProbeBytes int64 `json:"container_probe_bytes,omitempty"` // MKV/MP4 head/tail duration probes
	FailedRetryBytes    int64 `json:"failed_retry_bytes,omitempty"`    // bytes read by failed upstream attempts
	FailedAttempts      int64 `json:"failed_attempts,omitempty"`
	FailedRetries       int64 `json:"failed_retries,omitempty"`
	HedgeUnusedBytes    int64 `json:"hedge_unused_bytes,omitempty"`  // hedged attempts that lost/were canceled
	HedgeBytes          int64 `json:"hedge_bytes,omitempty"`         // all bytes read by hedged attempts
	RetryBytes          int64 `json:"retry_bytes,omitempty"`         // all bytes read by retry attempts
	EmergencyBytes      int64 `json:"emergency_bytes,omitempty"`     // retry/hedge bytes beyond normal quota
	UpstreamReadBytes   int64 `json:"upstream_read_bytes,omitempty"` // cumulative actual media reads
	DeliveredBytes      int64 `json:"delivered_bytes,omitempty"`     // effective ordered bytes written to clients
}

type TrafficExitSnapshot struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Session  int64   `json:"session_bytes"`
	Today    int64   `json:"today_bytes"`
	Month    int64   `json:"month_bytes"`
	Lifetime int64   `json:"lifetime_bytes"`
	Share    float64 `json:"share"` // lifetime share of all nodes
	// v0.5.2 categories (lifetime)
	EffectiveDeliveredBytes int64 `json:"effective_delivered_bytes"`
	ProbeBytes              int64 `json:"probe_bytes"`
	ValidationBytes         int64 `json:"validation_bytes"`
	ContainerProbeBytes     int64 `json:"container_probe_bytes"`
	FailedRetryBytes        int64 `json:"failed_retry_bytes"`
	FailedAttempts          int64 `json:"failed_attempts"`
	FailedRetries           int64 `json:"failed_retries"`
	HedgeUnusedBytes        int64 `json:"hedge_unused_bytes"`
	HedgeBytes              int64 `json:"hedge_bytes,omitempty"`
	RetryBytes              int64 `json:"retry_bytes,omitempty"`
	EmergencyBytes          int64 `json:"emergency_bytes,omitempty"`
	UpstreamReadBytes       int64 `json:"upstream_read_bytes"`
}

type TrafficSnapshot struct {
	Since     string                `json:"since"`
	Exits     []TrafficExitSnapshot `json:"exits"`
	Total     int64                 `json:"lifetime_total_bytes"`
	Persisted bool                  `json:"persisted"`
	Note      string                `json:"reset_note"`
}

type trafficStore struct {
	mu       sync.Mutex
	started  time.Time
	path     string
	dirty    bool
	order    []string
	counters map[string]*TrafficCounter
	names    map[string]string
}

func newTrafficStore(path string) *trafficStore {
	t := &trafficStore{
		started: time.Now(), path: path,
		counters: map[string]*TrafficCounter{}, names: map[string]string{},
	}
	t.loadLocked()
	return t
}

func dayKey(t time.Time) string   { return t.Format("2006-01-02") }
func monthKey(t time.Time) string { return t.Format("2006-01") }

func (t *trafficStore) loadLocked() {
	if t.path == "" {
		return
	}
	b, err := os.ReadFile(t.path)
	if err != nil {
		return
	}
	var disk struct {
		Exits map[string]*TrafficCounter `json:"exits"`
	}
	if json.Unmarshal(b, &disk) != nil {
		return
	}
	now := time.Now()
	dk, mk := dayKey(now), monthKey(now)
	for id, c := range disk.Exits {
		if c == nil {
			continue
		}
		if c.Day != dk {
			c.Today = 0
			c.Day = dk
		}
		if c.MonthKey != mk {
			c.Month = 0
			c.MonthKey = mk
		}
		c.Session = 0
		t.counters[id] = c
		t.order = append(t.order, id)
	}
}

func (t *trafficStore) register(id, name string) {
	if id == "" {
		return
	}
	t.mu.Lock()
	if t.names == nil {
		t.names = map[string]string{}
	}
	t.names[id] = name
	if _, ok := t.counters[id]; !ok {
		now := time.Now()
		t.counters[id] = &TrafficCounter{Day: dayKey(now), MonthKey: monthKey(now)}
		t.order = append(t.order, id)
	}
	t.mu.Unlock()
}

func (t *trafficStore) add(id string, n int64) {
	if n <= 0 || id == "" {
		return
	}
	now := time.Now()
	dk, mk := dayKey(now), monthKey(now)
	t.mu.Lock()
	c := t.counters[id]
	if c == nil {
		c = &TrafficCounter{Day: dk, MonthKey: mk}
		t.counters[id] = c
		t.order = append(t.order, id)
	}
	if c.Day != dk {
		c.Today = 0
		c.Day = dk
	}
	if c.MonthKey != mk {
		c.Month = 0
		c.MonthKey = mk
	}
	c.Session += n
	c.Today += n
	c.Month += n
	c.Lifetime += n
	c.DeliveredBytes += n
	c.UpstreamReadBytes += n
	t.dirty = true
	t.mu.Unlock()
}

// addCategory records application-layer bytes under one non-overlapping
// category. UpstreamReadBytes is the sum of delivered + probes + validation +
// container probes + failed retries + hedge-unused; DeliveredBytes is reported
// separately by noteTraffic and must not be added twice.
func (t *trafficStore) addCategory(id, kind string, n int64, attempts int64) {
	if (n <= 0 && attempts <= 0) || id == "" {
		return
	}
	now := time.Now()
	dk, mk := dayKey(now), monthKey(now)
	t.mu.Lock()
	c := t.counters[id]
	if c == nil {
		c = &TrafficCounter{Day: dk, MonthKey: mk}
		t.counters[id] = c
		t.order = append(t.order, id)
	}
	if c.Day != dk {
		c.Today, c.Day = 0, dk
	}
	if c.MonthKey != mk {
		c.Month, c.MonthKey = 0, mk
	}
	if n > 0 {
		switch kind {
		case "probe":
			c.ProbeBytes += n
		case "validation":
			c.ValidationBytes += n
		case "container_probe":
			c.ContainerProbeBytes += n
		case "failed":
			c.FailedRetryBytes += n
		case "hedge":
			c.HedgeUnusedBytes += n
			c.HedgeBytes += n
		case "hedge_used":
			c.HedgeBytes += n
		case "retry":
			c.RetryBytes += n
		case "emergency":
			c.EmergencyBytes += n
		case "delivered":
			c.DeliveredBytes += n
		}
		if kind != "" && kind != "delivered" && kind != "emergency" && kind != "retry" && kind != "hedge_used" {
			c.UpstreamReadBytes += n
		}
	}
	if attempts > 0 {
		if kind == "failed" {
			c.FailedAttempts += attempts
		}
		if kind == "failed_retry" {
			c.FailedRetries += attempts
		}
	}
	t.dirty = true
	t.mu.Unlock()
}

func (t *trafficStore) reset(nodeID, scope string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	targets := t.order
	if nodeID != "" && nodeID != "*" {
		targets = []string{nodeID}
	}
	for _, id := range targets {
		c := t.counters[id]
		if c == nil {
			continue
		}
		switch scope {
		case "session":
			c.Session = 0
		case "today":
			c.Today = 0
		case "month":
			c.Month = 0
		case "lifetime":
			c.Lifetime = 0
		case "all":
			c.Session, c.Today, c.Month, c.Lifetime = 0, 0, 0, 0
			c.DeliveredBytes, c.ProbeBytes, c.ValidationBytes, c.ContainerProbeBytes = 0, 0, 0, 0
			c.FailedRetryBytes, c.FailedAttempts, c.FailedRetries = 0, 0, 0
			c.HedgeUnusedBytes, c.HedgeBytes, c.RetryBytes, c.EmergencyBytes, c.UpstreamReadBytes = 0, 0, 0, 0, 0
		}
	}
	t.dirty = true
}

func (t *trafficStore) snapshot() TrafficSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	dk, mk := dayKey(now), monthKey(now)
	var total int64
	rows := make([]TrafficExitSnapshot, 0, len(t.order))
	for _, id := range t.order {
		c := t.counters[id]
		if c == nil {
			continue
		}
		if c.Day != dk {
			c.Today = 0
			c.Day = dk
		}
		if c.MonthKey != mk {
			c.Month = 0
			c.MonthKey = mk
		}
		total += c.Lifetime
		rows = append(rows, TrafficExitSnapshot{
			ID: id, Name: t.names[id], Session: c.Session, Today: c.Today, Month: c.Month, Lifetime: c.Lifetime,
			EffectiveDeliveredBytes: c.DeliveredBytes, ProbeBytes: c.ProbeBytes, ValidationBytes: c.ValidationBytes,
			ContainerProbeBytes: c.ContainerProbeBytes, FailedRetryBytes: c.FailedRetryBytes,
			FailedAttempts: c.FailedAttempts, FailedRetries: c.FailedRetries,
			HedgeUnusedBytes: c.HedgeUnusedBytes, HedgeBytes: c.HedgeBytes, RetryBytes: c.RetryBytes,
			EmergencyBytes: c.EmergencyBytes, UpstreamReadBytes: c.UpstreamReadBytes,
		})
	}
	for i := range rows {
		if total > 0 {
			rows[i].Share = float64(rows[i].Lifetime) / float64(total)
		}
	}
	return TrafficSnapshot{
		Since: t.started.UTC().Format(time.RFC3339), Exits: rows, Total: total,
		Persisted: t.path != "", Note: "application-layer byte categories only; excludes proxy protocol overhead/retransmission and provider billing; delivered=effective ordered bytes, upstream_read=cumulative media reads",
	}
}

func (t *trafficStore) flush(force bool) error {
	t.mu.Lock()
	if t.path == "" || (!t.dirty && !force) {
		t.mu.Unlock()
		return nil
	}
	body := struct {
		Version int                        `json:"version"`
		SavedAt string                     `json:"saved_at"`
		Exits   map[string]*TrafficCounter `json:"exits"`
	}{Version: 1, SavedAt: time.Now().UTC().Format(time.RFC3339), Exits: map[string]*TrafficCounter{}}
	for id, c := range t.counters {
		cp := *c
		cp.Session = 0 // session counters are intentionally process-local
		// Never write credentials or names; key is stable credential-free node ID.
		body.Exits[id] = &cp
	}
	b, _ := json.MarshalIndent(&body, "", "  ")
	b = append(b, '\n')
	t.dirty = false
	t.mu.Unlock()
	dir := filepath.Dir(t.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp := t.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, t.path)
}
