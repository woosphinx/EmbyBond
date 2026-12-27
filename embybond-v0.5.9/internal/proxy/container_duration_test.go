package proxy

import (
	"encoding/binary"
	"math"
	"testing"
)

func ebmlElement(id []byte, payload []byte) []byte {
	out := append([]byte(nil), id...)
	if len(payload) < 0x7f {
		out = append(out, byte(0x80|len(payload)))
	} else if len(payload) < 0x3fff {
		out = append(out, byte(0x40|(len(payload)>>8)), byte(len(payload)))
	} else {
		out = append(out, byte(0x20|(len(payload)>>16)), byte(len(payload)>>8), byte(len(payload)))
	}
	return append(out, payload...)
}

func buildTestMKV(durationMs float64, scaleNs uint64) []byte {
	ebml := ebmlElement([]byte{0x1a, 0x45, 0xdf, 0xa3}, []byte{0x42, 0x86, 0x81, 0x01})
	scale := make([]byte, 4)
	binary.BigEndian.PutUint32(scale, uint32(scaleNs))
	timestamp := ebmlElement([]byte{0x2a, 0xd7, 0xb1}, scale)
	dur := make([]byte, 4)
	binary.BigEndian.PutUint32(dur, math.Float32bits(float32(durationMs)))
	duration := ebmlElement([]byte{0x44, 0x89}, dur)
	info := ebmlElement([]byte{0x15, 0x49, 0xa9, 0x66}, append(timestamp, duration...))
	segment := append([]byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, info...)
	// Above is unknown-size Segment; replace with explicit size for parser tests.
	segment = append([]byte{0x18, 0x53, 0x80, 0x67}, 0x40|byte(len(info)>>8), byte(len(info)))
	segment = append(segment, info...)
	return append(ebml, segment...)
}

func buildTestMP4(timescale, duration uint32) []byte {
	ftyp := []byte{0, 0, 0, 16, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0}
	mvhdPayload := make([]byte, 20)
	mvhdPayload[0] = 0 // version 0
	binary.BigEndian.PutUint32(mvhdPayload[12:16], timescale)
	binary.BigEndian.PutUint32(mvhdPayload[16:20], duration)
	mvhd := append([]byte{0, 0, 0, 0, 'm', 'v', 'h', 'd'}, mvhdPayload...)
	binary.BigEndian.PutUint32(mvhd[0:4], uint32(len(mvhd)))
	moov := append([]byte{0, 0, 0, 0, 'm', 'o', 'o', 'v'}, mvhd...)
	binary.BigEndian.PutUint32(moov[0:4], uint32(len(moov)))
	return append(ftyp, moov...)
}

func TestParseMKVDuration(t *testing.T) {
	// The real target item's header yielded Duration=8,088,741 ms with the
	// default 1,000,000 ns TimestampScale.
	data := buildTestMKV(8088741.0, 1_000_000)
	dur, ok := parseMKVDuration(data)
	if !ok {
		t.Fatal("expected MKV duration")
	}
	if got, want := dur.Seconds(), 8088.741; math.Abs(got-want) > 0.01 {
		t.Fatalf("duration=%.3f want %.3f", got, want)
	}
	if _, ok := parseMKVDuration([]byte("not an ebml file")); ok {
		t.Fatal("junk must not parse as MKV")
	}
}

func TestParseMP4DurationHeadAndTail(t *testing.T) {
	mp4 := buildTestMP4(1000, 8057000)
	head := append([]byte("xxxx"), mp4...)
	ok := false
	for i := 0; i+8 <= len(head); i++ {
		if string(head[i:i+4]) == "ftyp" {
			head = head[i-4:]
			ok = true
			break
		}
	}
	if !ok {
		t.Fatal("test fixture ftyp not found")
	}
	d, kind, got := parseContainerDuration(head)
	if !got || kind != "mp4" || math.Abs(d.Seconds()-8057) > 0.01 {
		t.Fatalf("head parse dur=%v kind=%s ok=%v want 8057s mp4", d, kind, got)
	}
	// Tail slice where moov/mvhd is present but ftyp is far away.
	tail := buildTestMP4(1000, 8057000)[16:]
	d, kind, got = parseContainerDuration(tail)
	if !got || kind != "mp4" || math.Abs(d.Seconds()-8057) > 0.01 {
		t.Fatalf("tail parse dur=%v kind=%s ok=%v", d, kind, got)
	}
	if _, _, ok := parseContainerDuration([]byte("random bytes without containers")); ok {
		t.Fatal("junk must not parse as MP4")
	}
}

func TestMKVDurationReasonableWithoutScale(t *testing.T) {
	// Duration element alone (default TimestampScale) should still yield a
	// bounded, sane result; rejects NaN/zero/absurd durations.
	ebml := ebmlElement([]byte{0x1a, 0x45, 0xdf, 0xa3}, []byte{0x42, 0x86, 0x81, 0x01})
	dur := make([]byte, 4)
	binary.BigEndian.PutUint32(dur, math.Float32bits(8057.0))
	info := ebmlElement([]byte{0x15, 0x49, 0xa9, 0x66}, ebmlElement([]byte{0x44, 0x89}, dur))
	seg := append([]byte{0x18, 0x53, 0x80, 0x67}, 0x40|byte(len(info)>>8), byte(len(info)))
	seg = append(seg, info...)
	got, ok := parseMKVDuration(append(ebml, seg...))
	if !ok || math.Abs(got.Seconds()-8.057) > 0.01 {
		t.Fatalf("default scale duration=%v ok=%v want 8.057s", got, ok)
	}
}
