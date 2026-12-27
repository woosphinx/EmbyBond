package proxy

import (
	"encoding/binary"
	"math"
	"testing"
	"time"
)

func FuzzParseMKVDuration(f *testing.F) {
	f.Add(buildTestMKV(8057741, 1_000_000))
	f.Add([]byte{0x1a, 0x45, 0xdf, 0xa3})
	// Huge declared EBML size / truncation probes (must not overflow 32-bit int).
	f.Add([]byte{0x1a, 0x45, 0xdf, 0xa3, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x18, 0x53, 0x80, 0x67})
	f.Add([]byte{0x1a, 0x45, 0xdf, 0xa3, 0xff, 0x18, 0x53, 0x80, 0x67, 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		_ = data
		d, ok := parseMKVDuration(data)
		if ok && (d <= 0 || d > time.Duration(maxDurationSeconds)*time.Second) {
			t.Fatalf("accepted unreasonable duration %v", d)
		}
	})
}

func FuzzParseMP4Duration(f *testing.F) {
	f.Add(buildTestMP4(1000, 8057741))
	// Truncated and forged payload cases.
	f.Add([]byte{0, 0, 0, 8, 'm', 'o', 'o', 'v'})
	f.Add([]byte{0, 0, 0, 24, 'm', 'o', 'o', 'v', 0, 0, 0, 16, 'm', 'v', 'h', 'd', 0, 0, 0, 0, 0, 0, 0, 0})
	// mdat payload containing text "mvhd" must never be treated as metadata.
	payload := make([]byte, 64)
	binary.BigEndian.PutUint32(payload[0:4], uint32(len(payload)+8+24))
	copy(payload[4:8], "mdat")
	copy(payload[16:20], "mvhd")
	f.Add(payload)
	// 64-bit extended size box + unknown version.
	ext := make([]byte, 80)
	binary.BigEndian.PutUint32(ext[0:4], 1)
	copy(ext[4:8], "ftyp")
	binary.BigEndian.PutUint64(ext[8:16], 80)
	f.Add(ext)
	f.Fuzz(func(t *testing.T, data []byte) {
		d, ok := parseMP4Duration(data)
		if ok && (d <= 0 || d > time.Duration(maxDurationSeconds)*time.Second) {
			t.Fatalf("accepted unreasonable duration %v", d)
		}
	})
}

func FuzzParseContainerDuration(f *testing.F) {
	f.Add(buildTestMKV(8057741, 1_000_000))
	f.Add(buildTestMP4(1000, 8057741))
	f.Add([]byte{0, 0, 0, 16, 'f', 't', 'y', 'p', 0x69, 0x73, 0x6f, 0x6d})
	// 32-bit boundary EBML sizes and negative/huge MP4 sizes.
	f.Add([]byte{0x1a, 0x45, 0xdf, 0xa3, 0x01, 0x00, 0x00, 0x00, 0x80})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 'm', 'o', 'o', 'v', 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _, _ = parseContainerDuration(data)
	})
}

func TestMP4RejectsForgedAndInvalidBoxes(t *testing.T) {
	// version 2 mvhd is unsupported.
	payload := make([]byte, 32)
	payload[0] = 2
	binary.BigEndian.PutUint32(payload[4+8:4+12], 1000)
	binary.BigEndian.PutUint32(payload[4+12:4+16], 8057741)
	if _, ok := mvhdFromBox(payload); ok {
		t.Fatal("unknown mvhd version accepted")
	}
	// NaN / zero / absurd durations.
	mk := func(d float64) []byte {
		dur := make([]byte, 8)
		binary.BigEndian.PutUint64(dur, math.Float64bits(d))
		scale := ebmlElement([]byte{0x2a, 0xd7, 0xb1}, []byte{0x0f, 0x42, 0x40})
		infoBody := append(scale, ebmlElement([]byte{0x44, 0x89}, dur)...)
		info := ebmlElement([]byte{0x15, 0x49, 0xa9, 0x66}, infoBody)
		seg := ebmlElement([]byte{0x18, 0x53, 0x80, 0x67}, info)
		return ebmlElement([]byte{0x1a, 0x45, 0xdf, 0xa3}, seg)
	}
	for _, d := range []float64{math.NaN(), math.Inf(1), 0, -5, 1e18} {
		if _, ok := parseMKVDuration(mk(d)); ok {
			t.Fatalf("unreasonable MKV duration %.1f accepted", d)
		}
	}
}
