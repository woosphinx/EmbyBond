package proxy

import (
	"fmt"
	"strconv"
	"strings"
)

// RangeSpec is a parsed single byte range from an HTTP Range header.
type RangeSpec struct {
	IsRange  bool
	SyntaxOK bool
	Multi    bool

	HasStart bool
	HasEnd   bool
	Start    int64
	End      int64

	HasSuffix bool
	Suffix    int64
}

// ParseRangeHeader parses a Range header. Only a single "bytes=" range is
// aggregatable; multi-range requests are flagged so the caller can fall back to
// a transparent single-route pass-through.
func ParseRangeHeader(h string) RangeSpec {
	h = strings.TrimSpace(h)
	if h == "" {
		return RangeSpec{}
	}
	if len(h) < 6 || !strings.EqualFold(h[:6], "bytes=") {
		return RangeSpec{IsRange: true, SyntaxOK: false}
	}
	spec := strings.TrimSpace(h[6:])
	if spec == "" {
		return RangeSpec{IsRange: true, SyntaxOK: false}
	}
	if strings.Contains(spec, ",") {
		return RangeSpec{IsRange: true, Multi: true}
	}
	parts := strings.Split(spec, "-")
	if len(parts) != 2 {
		return RangeSpec{IsRange: true, SyntaxOK: false}
	}
	a, b := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if a == "" {
		// suffix range: -N
		if b == "" {
			return RangeSpec{IsRange: true, SyntaxOK: false}
		}
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n < 0 {
			return RangeSpec{IsRange: true, SyntaxOK: false}
		}
		return RangeSpec{IsRange: true, SyntaxOK: true, HasSuffix: true, Suffix: n}
	}
	start, err := strconv.ParseInt(a, 10, 64)
	if err != nil || start < 0 {
		return RangeSpec{IsRange: true, SyntaxOK: false}
	}
	if b == "" {
		return RangeSpec{IsRange: true, SyntaxOK: true, HasStart: true, Start: start}
	}
	end, err := strconv.ParseInt(b, 10, 64)
	if err != nil || end < 0 {
		return RangeSpec{IsRange: true, SyntaxOK: false}
	}
	return RangeSpec{IsRange: true, SyntaxOK: true, HasStart: true, HasEnd: true, Start: start, End: end}
}

// Resolve maps the parsed range onto an entity with known total length.
// ok=false means the range is unsatisfiable (HTTP 416).
func (r RangeSpec) Resolve(total int64) (start, end int64, ok bool) {
	if total <= 0 || !r.IsRange || !r.SyntaxOK || r.Multi {
		return 0, 0, false
	}
	if r.HasSuffix {
		if r.Suffix == 0 {
			return 0, 0, false
		}
		if r.Suffix >= total {
			return 0, total - 1, true
		}
		return total - r.Suffix, total - 1, true
	}
	if r.Start >= total {
		return 0, 0, false
	}
	if r.HasEnd {
		if r.End < r.Start {
			return 0, 0, false
		}
		if r.End >= total {
			r.End = total - 1
		}
		return r.Start, r.End, true
	}
	return r.Start, total - 1, true
}

// ParseContentRange parses "bytes start-end/total" (or "bytes */total" when
// allowStar is true, returning start=-1,end=-1).
func ParseContentRange(h string) (start, end, total int64, ok bool) {
	h = strings.TrimSpace(h)
	if len(h) < 6 || !strings.EqualFold(h[:6], "bytes ") {
		// also accept "bytes=..." not valid for Content-Range
		return 0, 0, 0, false
	}
	rest := strings.TrimSpace(h[6:])
	slash := strings.LastIndex(rest, "/")
	if slash < 0 {
		return 0, 0, 0, false
	}
	rng, tot := strings.TrimSpace(rest[:slash]), strings.TrimSpace(rest[slash+1:])
	if tot == "*" {
		return 0, 0, 0, false
	}
	t, err := strconv.ParseInt(tot, 10, 64)
	if err != nil || t < 0 {
		return 0, 0, 0, false
	}
	if rng == "*" {
		return -1, -1, t, true
	}
	dash := strings.Index(rng, "-")
	if dash < 0 {
		return 0, 0, 0, false
	}
	s, err1 := strconv.ParseInt(strings.TrimSpace(rng[:dash]), 10, 64)
	e, err2 := strconv.ParseInt(strings.TrimSpace(rng[dash+1:]), 10, 64)
	if err1 != nil || err2 != nil || s < 0 || e < s || e >= t {
		return 0, 0, 0, false
	}
	return s, e, t, true
}

func FormatContentRange(start, end, total int64) string {
	return fmt.Sprintf("bytes %d-%d/%d", start, end, total)
}
