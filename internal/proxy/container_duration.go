package proxy

import (
	"encoding/binary"
	"math"
	"time"
)

const (
	containerProbeBytes = 256 * 1024
	containerProbeMax   = 2 * time.Second
)

// parseMKVDuration extracts the Matroska/WebM Segment Info Duration. The
// duration float is expressed in TimestampScale units (default 1,000,000 ns =
// milliseconds). Only the small header region returned by a Range request is
// inspected; no video payload is downloaded.
func parseMKVDuration(data []byte) (time.Duration, bool) {
	if len(data) < 8 || !(data[0] == 0x1a && data[1] == 0x45 && data[2] == 0xdf && data[3] == 0xa3) {
		return 0, false
	}
	var scale float64 = 1_000_000
	var ticks float64
	foundDur := false
	foundScale := false

	// parseElement returns id, header length, payload length, and whether the
	// element is a master whose children should be walked. Unknown-size
	// elements are treated as extending to the end of the supplied slice.
	parseElement := func(b []byte) (id uint64, hdr, size int, ok bool) {
		if len(b) < 2 {
			return 0, 0, 0, false
		}
		// ID vint: leading zero bits in the first byte determine its length.
		// Keep the marker bit, so 0x1A45DFA3 keeps all four bytes.
		idLen := 1
		idMask := byte(0x80)
		for idLen <= 4 && idLen <= len(b) && (b[0]&idMask) == 0 {
			idMask >>= 1
			idLen++
		}
		if idLen > 4 || idLen > len(b) || idMask == 0 {
			return 0, 0, 0, false
		}
		for _, c := range b[:idLen] {
			id = (id << 8) | uint64(c)
		}
		if idLen >= len(b) {
			return 0, 0, 0, false
		}
		// Size vint (strip marker bit). All value bits set means unknown size.
		sizeLen := 1
		sizeMask := byte(0x80)
		for sizeLen <= 8 && idLen+sizeLen <= len(b) && (b[idLen]&sizeMask) == 0 {
			sizeMask >>= 1
			sizeLen++
		}
		if sizeLen > 8 || sizeMask == 0 || idLen+sizeLen > len(b) {
			return 0, 0, 0, false
		}
		first := b[idLen]
		firstVal := first & (sizeMask - 1)
		unknown := firstVal == (sizeMask - 1)
		v := uint64(firstVal)
		for i := 1; i < sizeLen; i++ {
			c := b[idLen+i]
			if c != 0xFF {
				unknown = false
			}
			v = (v << 8) | uint64(c)
		}
		hdr = idLen + sizeLen
		if unknown || v > uint64(len(b)-hdr) {
			if unknown {
				return id, hdr, len(b) - hdr, true
			}
			return id, hdr, int(v), true
		}
		return id, hdr, int(v), true
	}

	var walk func(b []byte, depth int)
	walk = func(b []byte, depth int) {
		if depth > 4 {
			return
		}
		for len(b) >= 2 && !(foundDur && foundScale) {
			id, hdr, size, ok := parseElement(b)
			if !ok || hdr > len(b) {
				return
			}
			avail := size
			if avail > len(b)-hdr {
				avail = len(b) - hdr
			}
			body := b[hdr : hdr+avail]
			switch id {
			case 0x18538067, 0x1549A966, 0x1A45DFA3: // Segment, Info, EBML
				walk(body, depth+1)
			case 0x2AD7B1: // TimestampScale (uint)
				if len(body) > 0 && len(body) <= 8 {
					var v uint64
					for _, c := range body {
						v = (v << 8) | uint64(c)
					}
					if v > 0 {
						scale = float64(v)
						foundScale = true
					}
				}
			case 0x4489: // Duration (float32 or float64)
				if len(body) == 4 {
					ticks = float64(math.Float32frombits(binary.BigEndian.Uint32(body)))
					foundDur = true
				} else if len(body) == 8 {
					ticks = math.Float64frombits(binary.BigEndian.Uint64(body))
					foundDur = true
				}
			}
			// Stop walking once the first Cluster starts; Info must precede it.
			if id == 0x1F43B675 {
				return
			}
			next := hdr + size
			if size > len(b)-hdr || next <= 0 || next > len(b) {
				if id == 0x18538067 || id == 0x1549A966 {
					// Unknown-size master: its children are the rest of the slice.
					return
				}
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
	if seconds < 0.5 || seconds > 48*3600 {
		return 0, false
	}
	return time.Duration(seconds * float64(time.Second)), true
}

// parseMP4Duration finds an mvhd box in the supplied subset (header or tail)
// and returns its movie duration.
func parseMP4Duration(data []byte) (time.Duration, bool) {
	if len(data) < 16 {
		return 0, false
	}
	for i := 4; i+4 <= len(data); i++ {
		if data[i] != 'm' || data[i+1] != 'v' || data[i+2] != 'h' || data[i+3] != 'd' {
			continue
		}
		// mvhd payload: version(1)+flags(3) then times 4/8 + duration 4/8.
		p := i + 4
		if p+20 > len(data) {
			return 0, false
		}
		ver := data[p]
		body := data[p+4:]
		var timescale, duration uint64
		if ver == 1 {
			if len(body) < 28 {
				return 0, false
			}
			timescale = uint64(binary.BigEndian.Uint32(body[16:20]))
			duration = binary.BigEndian.Uint64(body[20:28])
		} else {
			if len(body) < 16 {
				return 0, false
			}
			timescale = uint64(binary.BigEndian.Uint32(body[8:12]))
			duration = uint64(binary.BigEndian.Uint32(body[12:16]))
		}
		if timescale == 0 || duration == 0 || duration == math.MaxUint64 || duration == math.MaxUint32 {
			continue
		}
		seconds := float64(duration) / float64(timescale)
		if seconds < 0.5 || seconds > 48*3600 {
			continue
		}
		return time.Duration(seconds * float64(time.Second)), true
	}
	return 0, false
}

// parseContainerDuration identifies the container from magic/box signatures and
// extracts duration from the small probe slice.
func parseContainerDuration(head []byte) (dur time.Duration, kind string, ok bool) {
	if d, ok := parseMKVDuration(head); ok {
		return d, "mkv", true
	}
	// MP4/MOV: ftyp box near the start, or an mvhd box anywhere in the slice
	// (tail probe cases where the moov atom is at the end of the file).
	if len(head) >= 12 && (string(head[4:8]) == "ftyp" || string(head[4:8]) == "moov") {
		if d, ok := parseMP4Duration(head); ok {
			return d, "mp4", true
		}
	} else if d, ok := parseMP4Duration(head); ok {
		return d, "mp4", true
	}
	return 0, "", false
}
