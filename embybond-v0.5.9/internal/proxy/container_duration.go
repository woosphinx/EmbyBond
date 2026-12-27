package proxy

import (
	"encoding/binary"
	"math"
	"time"
)

const (
	containerProbeBytes = 256 * 1024
	containerProbeMax   = 2 * time.Second
	maxMKVElements      = 2048
	maxMP4Boxes         = 512
	maxDurationSeconds  = 48 * 3600
)

// ebmlVint reads an EBML variable-width integer. For element IDs the marker bit
// is kept; for sizes it is stripped. unknown is true when every value bit is 1.
func ebmlVint(b []byte, keepMarker bool, maxLen int) (val uint64, n int, unknown bool, ok bool) {
	if len(b) == 0 || maxLen < 1 || maxLen > 8 {
		return 0, 0, false, false
	}
	first := b[0]
	if first == 0 {
		return 0, 0, false, false
	}
	mask := byte(0x80)
	length := 1
	for length <= maxLen && length <= len(b) && (first&mask) == 0 {
		mask >>= 1
		length++
	}
	if length > maxLen || length > len(b) || mask == 0 {
		return 0, 0, false, false
	}
	if keepMarker {
		for i := 0; i < length; i++ {
			val = (val << 8) | uint64(b[i])
		}
		return val, length, false, true
	}
	valueBits := first & (mask - 1)
	allOnes := valueBits == (mask - 1)
	val = uint64(valueBits)
	for i := 1; i < length; i++ {
		c := b[i]
		if c != 0xFF {
			allOnes = false
		}
		val = (val << 8) | uint64(c)
	}
	return val, length, allOnes, true
}

// parseMKVDuration extracts the Matroska/WebM Segment Info Duration from a
// bounded header/tail slice. Every length is validated as uint64 against the
// slice before any narrowing conversion, so 32-bit platforms cannot overflow;
// unknown-size masters are bounded to the supplied slice, nested depth and
// element count are limited, and malformed input simply degrades to unknown.
func parseMKVDuration(data []byte) (time.Duration, bool) {
	if len(data) > containerProbeBytes*2 || len(data) < 8 || !(data[0] == 0x1a && data[1] == 0x45 && data[2] == 0xdf && data[3] == 0xa3) {
		return 0, false
	}
	scale := float64(1_000_000)
	ticks := float64(0)
	foundDur := false
	foundScale := false
	elements := 0

	type elem struct {
		id      uint64
		hdr     int
		size    uint64
		unknown bool
	}
	parseElement := func(b []byte) (elem, bool) {
		if len(b) < 2 {
			return elem{}, false
		}
		id, idLen, _, ok := ebmlVint(b, true, 4)
		if !ok || idLen >= len(b) {
			return elem{}, false
		}
		size, sizeLen, unknown, ok := ebmlVint(b[idLen:], false, 8)
		if !ok || idLen+sizeLen > len(b) {
			return elem{}, false
		}
		return elem{id: id, hdr: idLen + sizeLen, size: size, unknown: unknown}, true
	}

	var walk func(b []byte, depth int)
	walk = func(b []byte, depth int) {
		if depth > 6 || foundDur && foundScale {
			return
		}
		for len(b) >= 2 && !(foundDur && foundScale) {
			elements++
			if elements > maxMKVElements {
				return
			}
			el, ok := parseElement(b)
			if !ok || el.hdr < 1 || el.hdr > len(b) {
				return
			}
			remaining := uint64(len(b) - el.hdr)
			avail := el.size
			if el.unknown || avail > remaining {
				avail = remaining
			}
			if avail > remaining { // defensive; cannot happen after clamp
				return
			}
			body := b[el.hdr : el.hdr+int(avail)]
			switch el.id {
			case 0x18538067, 0x1549A966, 0x1A45DFA3: // Segment, Info, EBML
				walk(body, depth+1)
			case 0x2AD7B1: // TimestampScale
				if len(body) > 0 && len(body) <= 8 {
					var v uint64
					for _, c := range body {
						v = (v << 8) | uint64(c)
					}
					if v > 0 && v <= 10_000_000_000 {
						scale = float64(v)
						foundScale = true
					}
				}
			case 0x4489: // Duration
				if len(body) == 4 {
					v := float64(math.Float32frombits(binary.BigEndian.Uint32(body)))
					if !math.IsNaN(v) && !math.IsInf(v, 0) {
						ticks = v
						foundDur = true
					}
				} else if len(body) == 8 {
					v := math.Float64frombits(binary.BigEndian.Uint64(body))
					if !math.IsNaN(v) && !math.IsInf(v, 0) {
						ticks = v
						foundDur = true
					}
				}
			}
			if el.id == 0x1F43B675 { // Cluster: Info must precede it
				return
			}
			if el.unknown {
				// Children already walked as rest of slice; unknown-size leaf
				// has no following sibling boundary.
				if el.id == 0x18538067 || el.id == 0x1549A966 || el.id == 0x1A45DFA3 {
					return
				}
				return
			}
			// el.size is uint64: compare against remaining BEFORE narrowing.
			if el.size > remaining {
				return
			}
			next := el.hdr + int(el.size)
			if next <= 0 || next > len(b) || next < el.hdr {
				return
			}
			b = b[next:]
		}
	}
	walk(data, 0)
	if !foundDur || math.IsNaN(ticks) || math.IsInf(ticks, 0) || ticks <= 0 {
		return 0, false
	}
	seconds := ticks * scale / 1e9
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0.5 || seconds > maxDurationSeconds {
		return 0, false
	}
	ns := seconds * float64(time.Second)
	if ns > float64(math.MaxInt64) {
		return 0, false
	}
	return time.Duration(ns), true
}

type mp4Box struct {
	typ        string
	payloadOff int
	end        int
	complete   bool
	truncated  bool
}

// parseMP4Boxes parses consecutive ISO-BMFF boxes in b. It returns boxes in
// order and the offset at which parsing stopped (invalid/truncated header).
func parseMP4Boxes(b []byte) []mp4Box {
	out := make([]mp4Box, 0, 8)
	off := 0
	for off+8 <= len(b) && len(out) < maxMP4Boxes {
		size := uint64(binary.BigEndian.Uint32(b[off : off+4]))
		typ := string(b[off+4 : off+8])
		if !validMP4Type(typ) {
			break
		}
		hdr := 8
		if size == 1 {
			if off+16 > len(b) {
				break
			}
			size = binary.BigEndian.Uint64(b[off+8 : off+16])
			hdr = 16
		} else if size == 0 {
			// Box extends to the end of the available slice.
			size = uint64(len(b) - off)
		}
		if size < uint64(hdr) {
			break
		}
		endU := uint64(off) + size
		complete := endU <= uint64(len(b))
		end := len(b)
		if complete {
			end = int(endU)
		}
		out = append(out, mp4Box{typ: typ, payloadOff: off + hdr, end: end, complete: complete, truncated: !complete})
		if !complete {
			// A top-level box (often moov/mdat in a bounded head slice) is
			// truncated by the probe window; no sibling can follow.
			break
		}
		if size == 0 || end <= off {
			break
		}
		off = end
	}
	return out
}

func validMP4Type(t string) bool {
	if len(t) != 4 {
		return false
	}
	for i := 0; i < 4; i++ {
		c := t[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == ' ' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// mvhdFromBox recognizes only a structurally valid mvhd box payload. Unknown
// versions, zero timescales, sentinel durations and out-of-range durations are
// rejected instead of guessed.
func mvhdFromBox(payload []byte) (time.Duration, bool) {
	if len(payload) < 20 {
		return 0, false
	}
	ver := payload[0]
	body := payload[4:]
	var timescale, duration uint64
	switch ver {
	case 0:
		if len(body) < 16 {
			return 0, false
		}
		timescale = uint64(binary.BigEndian.Uint32(body[8:12]))
		duration = uint64(binary.BigEndian.Uint32(body[12:16]))
		if duration == math.MaxUint32 {
			return 0, false
		}
	case 1:
		if len(body) < 28 {
			return 0, false
		}
		timescale = uint64(binary.BigEndian.Uint32(body[16:20]))
		duration = binary.BigEndian.Uint64(body[20:28])
		if duration == math.MaxUint64 {
			return 0, false
		}
	default:
		return 0, false
	}
	if timescale == 0 || duration == 0 {
		return 0, false
	}
	seconds := float64(duration) / float64(timescale)
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0.5 || seconds > maxDurationSeconds {
		return 0, false
	}
	ns := seconds * float64(time.Second)
	if ns > float64(math.MaxInt64) {
		return 0, false
	}
	return time.Duration(ns), true
}

// moovDuration parses a moov box payload and requires mvhd to be a direct,
// well-formed child of that moov. Random payload text containing "mvhd" is
// never considered because every preceding box length/type must validate.
func moovDuration(payload []byte) (time.Duration, bool) {
	children := parseMP4Boxes(payload)
	if len(children) == 0 {
		return 0, false
	}
	for _, c := range children {
		if c.typ != "mvhd" {
			continue
		}
		if c.payloadOff < 0 || c.payloadOff > len(payload) {
			return 0, false
		}
		if c.truncated {
			return 0, false
		}
		return mvhdFromBox(payload[c.payloadOff:c.end])
	}
	return 0, false
}

// parseMP4HeadDuration parses boxes starting at file offset 0. moov may be
// truncated by the bounded probe window, but mvhd itself must be complete.
func parseMP4HeadDuration(data []byte) (time.Duration, bool) {
	if len(data) > containerProbeBytes*2 {
		return 0, false
	}
	boxes := parseMP4Boxes(data)
	for _, b := range boxes {
		if b.typ != "moov" {
			continue
		}
		if b.payloadOff < 0 || b.payloadOff >= len(data) {
			return 0, false
		}
		if d, ok := moovDuration(data[b.payloadOff:b.end]); ok {
			return d, true
		}
	}
	return 0, false
}

// parseMP4TailDuration handles tail probes that start in the middle of a
// file. It accepts only a moov candidate whose declared box size ends exactly
// at the end of the supplied slice (the tail slice ends at EOF) and whose child
// boxes parse cleanly to a direct mvhd.
func parseMP4TailDuration(data []byte) (time.Duration, bool) {
	if len(data) > containerProbeBytes*2 {
		return 0, false
	}
	candidates := 0
	for i := 4; i+8 <= len(data); i++ {
		if data[i] != 'm' || data[i+1] != 'o' || data[i+2] != 'o' || data[i+3] != 'v' {
			continue
		}
		candidates++
		if candidates > 32 {
			return 0, false
		}
		start := i - 4
		size := uint64(binary.BigEndian.Uint32(data[start : start+4]))
		payload := i + 4
		var boxEnd uint64
		switch size {
		case 0:
			boxEnd = uint64(len(data))
		case 1:
			if i+12 > len(data) {
				continue
			}
			ext := binary.BigEndian.Uint64(data[i+4 : i+12])
			if ext < 16 {
				continue
			}
			payload = i + 12
			boxEnd = uint64(start) + ext
		default:
			if size < 8 {
				continue
			}
			boxEnd = uint64(start) + size
		}
		if boxEnd != uint64(len(data)) || payload >= len(data) {
			continue
		}
		if d, ok := moovDuration(data[payload:len(data)]); ok {
			return d, true
		}
	}
	return 0, false
}

// parseMP4Duration keeps the historical helper name: structured head parsing
// first, then the bounded tail-moov path.
func parseMP4Duration(data []byte) (time.Duration, bool) {
	if d, ok := parseMP4HeadDuration(data); ok {
		return d, true
	}
	return parseMP4TailDuration(data)
}

// parseContainerDuration identifies the container from magic/box signatures and
// extracts duration from the small probe slice.
func parseContainerDuration(head []byte) (dur time.Duration, kind string, ok bool) {
	if len(head) > containerProbeBytes*2 {
		return 0, "", false
	}
	if d, ok := parseMKVDuration(head); ok {
		return d, "mkv", true
	}
	if len(head) >= 8 {
		typ := string(head[4:8])
		if typ == "ftyp" || typ == "moov" || typ == "free" || typ == "wide" || typ == "mdat" || typ == "skip" {
			if d, ok := parseMP4HeadDuration(head); ok {
				return d, "mp4", true
			}
			return 0, "", false
		}
	}
	if d, ok := parseMP4TailDuration(head); ok {
		return d, "mp4", true
	}
	return 0, "", false
}
