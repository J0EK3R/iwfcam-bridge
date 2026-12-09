// Tests of the IR schedule encoder / decoder against the note vectors
// (0x001FFFFF / 0 / 0xFFFFE000 = ON 19:15, OFF 05:15).
package protocol

import (
	"encoding/hex"
	"errors"
	"testing"
)

const sampleOn, sampleOff = 19*60 + 15, 5*60 + 15

func TestIRSampleDecode(t *testing.T) {
	s, err := ParseIRSchedule(mustHex(t, vecIrRecord))
	if err != nil {
		t.Fatal(err)
	}
	if s.Mode != 2 || s.Words != [3]uint32{0x001FFFFF, 0, 0xFFFFE000} || !s.Enabled() {
		t.Errorf("schedule %+v", s)
	}
	w := s.Windows()
	if len(w) != 1 || w[0].OnMin != sampleOn || w[0].OffMin != sampleOff || s.Text() != "19:15-05:15" {
		t.Errorf("windows %+v text %q", w, s.Text())
	}
}

func TestIREncodeSample(t *testing.T) {
	got, err := EncodeIRWindow(sampleOn, sampleOff)
	if err != nil || got != [3]uint32{0x001FFFFF, 0, 0xFFFFE000} {
		t.Errorf("encode = %#x (%v)", got, err)
	}
}

func TestIRRoundTrip(t *testing.T) {
	for on := 0; on < irDayMinutes; on += 15 {
		for off := 0; off < irDayMinutes; off += 15 {
			if on == off {
				continue
			}
			words, err := EncodeIRWindow(on, off)
			if err != nil {
				t.Fatal(err)
			}
			w := DecodeIRWindows(words)
			if len(w) != 1 || w[0].OnMin != on || w[0].OffMin != off {
				t.Fatalf("on %d off %d decoded %+v", on, off, w)
			}
		}
	}
}

func TestIRSameDayFullDayAndEmpty(t *testing.T) {
	words, _ := EncodeIRWindow(8*60, 17*60)
	if w := DecodeIRWindows(words); len(w) != 1 || w[0].Text() != "08:00-17:00" {
		t.Errorf("same day: %+v", w)
	}
	if w := DecodeIRWindows([3]uint32{0xffffffff, 0xffffffff, 0xffffffff}); len(w) != 1 || w[0].Text() != "00:00-00:00" {
		t.Errorf("full day: %+v", w)
	}
	if w := DecodeIRWindows([3]uint32{}); len(w) != 0 {
		t.Errorf("empty: %+v", w)
	}
	// Two separate windows (not creatable here) are reported both.
	if w := DecodeIRWindows([3]uint32{0x0000000f, 0x000000f0, 0}); len(w) != 2 {
		t.Errorf("two windows: %+v", w)
	}
	s := IRSchedule{Mode: 0, Words: [3]uint32{1, 0, 0}}
	if s.Text() != "off" {
		t.Errorf("disabled text %q", s.Text())
	}
}

func TestIREncodeRejects(t *testing.T) {
	for _, c := range [][2]int{{7, 60}, {60, 7}, {-15, 60}, {1440, 60}, {60, 60}} {
		if _, err := EncodeIRWindow(c[0], c[1]); !errors.Is(err, ErrBadValue) {
			t.Errorf("%v accepted: %v", c, err)
		}
	}
}

// TestIRWithScheduleTouchesOnlyModeAndWords checks the read-modify-write bytes.
func TestIRWithScheduleTouchesOnlyModeAndWords(t *testing.T) {
	raw := mustHex(t, vecIrRecord)
	s, _ := ParseIRSchedule(raw)
	words, _ := EncodeIRWindow(22*60, 6*60)
	out, err := s.WithSchedule(IRModeActive, words)
	if err != nil || len(out) != 40 {
		t.Fatalf("%v len %d", err, len(out))
	}
	for i := range raw {
		inside := i >= irOffMode && i < irOffWords+12
		if !inside && raw[i] != out[i] {
			t.Errorf("byte %#x changed outside the schedule fields", i)
		}
	}
	if got, _ := ParseIRSchedule(out); got.Words != words || got.Mode != 2 {
		t.Errorf("round trip %+v", got)
	}
	// Disabling writes mode 0 and an empty mask.
	off, _ := s.WithSchedule(0, [3]uint32{})
	if hex.EncodeToString(off[irOffMode:irOffWords+12]) != "00000000"+"000000000000000000000000" {
		t.Errorf("disable bytes % x", off[irOffMode:irOffWords+12])
	}
	short, _ := ParseIRSchedule(raw[:0x24])
	if _, err := short.WithSchedule(2, words); !errors.Is(err, ErrShortPacket) {
		t.Errorf("short record accepted: %v", err)
	}
}

func TestIRWriteBuilderLength(t *testing.T) {
	if _, err := buildGuarded(1, classSettings, subIRSet, make([]byte, 39), true); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("39 byte IR write built: %v", err)
	}
}
