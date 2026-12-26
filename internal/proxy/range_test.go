package proxy

import (
	"testing"
	"time"
)

func TestParseRangeHeader(t *testing.T) {
	cases := []struct {
		in       string
		isRange  bool
		syntaxOK bool
		multi    bool
		suffix   bool
		suffixN  int64
		start    int64
		end      int64
		hasStart bool
		hasEnd   bool
	}{
		{"", false, false, false, false, 0, 0, 0, false, false},
		{"bytes=0-1023", true, true, false, false, 0, 0, 1023, true, true},
		{"bytes=100-", true, true, false, false, 0, 100, 0, true, false},
		{"bytes=-500", true, true, false, true, 500, 0, 0, false, false},
		{"bytes=0-99,200-299", true, false, true, false, 0, 0, 0, false, false},
		{"bytes=abc", true, false, false, false, 0, 0, 0, false, false},
		{"items=0-1", true, false, false, false, 0, 0, 0, false, false},
		{"bytes=-", true, false, false, false, 0, 0, 0, false, false},
	}
	for _, c := range cases {
		r := ParseRangeHeader(c.in)
		if r.IsRange != c.isRange || r.SyntaxOK != c.syntaxOK || r.Multi != c.multi {
			t.Errorf("%q: got isRange=%v syntaxOK=%v multi=%v", c.in, r.IsRange, r.SyntaxOK, r.Multi)
			continue
		}
		if !c.syntaxOK || c.multi {
			continue
		}
		if r.HasSuffix != c.suffix || r.Suffix != c.suffixN || r.HasStart != c.hasStart || r.HasEnd != c.hasEnd || r.Start != c.start || r.End != c.end {
			t.Errorf("%q: parsed %+v", c.in, r)
		}
	}
}

func TestRangeResolve(t *testing.T) {
	const total = 1000
	type want struct {
		s, e int64
		ok   bool
	}
	cases := []struct {
		h string
		w want
	}{
		{"bytes=0-99", want{0, 99, true}},
		{"bytes=900-2000", want{900, 999, true}}, // clamp end
		{"bytes=1000-", want{0, 0, false}},       // start beyond EOF
		{"bytes=1001-2000", want{0, 0, false}},
		{"bytes=500-400", want{0, 0, false}},     // end < start
		{"bytes=-100", want{900, 999, true}},
		{"bytes=-5000", want{0, 999, true}},      // suffix longer than entity
		{"bytes=-0", want{0, 0, false}},
		{"bytes=999-", want{999, 999, true}},
	}
	for _, c := range cases {
		r := ParseRangeHeader(c.h)
		if !r.SyntaxOK {
			t.Fatalf("%q parse failed", c.h)
		}
		s, e, ok := r.Resolve(total)
		if ok != c.w.ok || (ok && (s != c.w.s || e != c.w.e)) {
			t.Errorf("%q: got %d-%d ok=%v want %+v", c.h, s, e, ok, c.w)
		}
	}
}

func TestParseContentRange(t *testing.T) {
	s, e, tot, ok := ParseContentRange("bytes 0-0/4076047449")
	if !ok || s != 0 || e != 0 || tot != 4076047449 {
		t.Fatalf("unexpected %d %d %d %v", s, e, tot, ok)
	}
	s, e, tot, ok = ParseContentRange("bytes */123")
	if !ok || s != -1 || e != -1 || tot != 123 {
		t.Fatalf("star range parse = %d %d %d %v", s, e, tot, ok)
	}
	for _, bad := range []string{"", "bytes 0-10/5", "bytes 5-4/10", "items 0-1/10", "bytes 0-1/*"} {
		if _, _, _, ok := ParseContentRange(bad); ok {
			t.Errorf("%q should be invalid", bad)
		}
	}
}

func TestOverlapMS(t *testing.T) {
	mk := func(ms ...int64) []interval {
		var out []interval
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		for i := 0; i+1 < len(ms); i += 2 {
			out = append(out, interval{Start: base.Add(time.Duration(ms[i]) * time.Millisecond), End: base.Add(time.Duration(ms[i+1]) * time.Millisecond)})
		}
		return out
	}
	a := mk(0, 1000, 2000, 3000)
	b := mk(500, 2500)
	// A: [0,1000] + [2000,3000]; B: [500,2500]
	// overlap: [500,1000]=500 + [2000,2500]=500 => 1000
	if got := overlapMS([][]interval{a, b}); got != 1000 {
		t.Fatalf("overlap = %d want 1000", got)
	}
	if got := overlapMS([][]interval{a}); got != 0 {
		t.Fatalf("single exit overlap = %d want 0", got)
	}
}
