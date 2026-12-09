// This file decodes and encodes the weekly night-vision (IR LED) schedule of the
// settings record (class 0x13, sub 1 read / push, sub 2 write).
//
// Layout of the 40 byte record: u32 mode at 0x14 (0 = no schedule, 2 = active)
// and three u32 words at 0x18 / 0x1c / 0x20 that form a 96 bit mask of 15 minute
// slots, LSB first (slot i starts at minute i*15; bit set = IR LED on). The
// schedule applies to every day.
//
// Safety rule of this file: the write (0x13/2) is derived from static analysis
// only and has not been verified on real hardware. It is built exclusively by
// IRSchedule.WithSchedule, i.e. as a read-modify-write of the record the camera
// just reported (only the mode and the three words change), and only through
// buildGuarded (exactly 40 bytes).
package protocol

import (
	"encoding/binary"
	"fmt"
	"strings"
)

// IR schedule constants.
const (
	subIRSet      = 2  // class 0x13 sub 2: write the IR record
	irRecordLen   = 40 // size of the record the write carries
	irOffMode     = 0x14
	irOffWords    = 0x18
	irSlots       = 96
	irSlotMinutes = 15
	irDayMinutes  = 24 * 60
	// IRModeActive is the mode value of an active schedule.
	IRModeActive = 2
)

// IRWindow is one ON window in minutes of the day: ON from OnMin until OffMin
// (exclusive). OnMin > OffMin means the window wraps past midnight.
type IRWindow struct {
	OnMin  int `json:"on_minute"`
	OffMin int `json:"off_minute"`
}

// Text renders the window as "HH:MM-HH:MM".
func (w IRWindow) Text() string { return minuteText(w.OnMin) + "-" + minuteText(w.OffMin) }

// minuteText renders a minute of the day as HH:MM ("24:00" for 1440).
func minuteText(m int) string { return fmt.Sprintf("%02d:%02d", m/60, m%60) }

// IRSchedule is the decoded schedule part of the 0x13/1 record. The raw bytes
// are kept for the read-modify-write.
type IRSchedule struct {
	Mode  uint32
	Words [3]uint32
	raw   []byte
}

// ParseIRSchedule decodes the schedule from a 0x13/1 payload (at least 0x24
// bytes; a 40 byte record is needed to write it back).
func ParseIRSchedule(p []byte) (IRSchedule, error) {
	if len(p) < irOffWords+12 {
		return IRSchedule{}, ErrShortPacket
	}
	s := IRSchedule{Mode: binary.LittleEndian.Uint32(p[irOffMode:]), raw: append([]byte(nil), p...)}
	for i := range s.Words {
		s.Words[i] = binary.LittleEndian.Uint32(p[irOffWords+4*i:])
	}
	return s, nil
}

// Enabled reports whether the schedule is switched on (mode non-zero).
func (s IRSchedule) Enabled() bool { return s.Mode != 0 }

// Windows returns the ON windows of the mask (see DecodeIRWindows).
func (s IRSchedule) Windows() []IRWindow { return DecodeIRWindows(s.Words) }

// Text returns "19:15-05:15" (several windows separated by a comma) or "off"
// when the schedule is not active or has no ON slot.
func (s IRSchedule) Text() string {
	w := s.Windows()
	if !s.Enabled() || len(w) == 0 {
		return "off"
	}
	parts := make([]string, len(w))
	for i, x := range w {
		parts[i] = x.Text()
	}
	return strings.Join(parts, ",")
}

// WithSchedule returns the 40 byte payload of the write: the record the camera
// reported with only the mode (0x14) and the three words (0x18..0x23) replaced.
func (s IRSchedule) WithSchedule(mode uint32, words [3]uint32) ([]byte, error) {
	if len(s.raw) < irRecordLen {
		return nil, fmt.Errorf("%w: settings record has %d bytes, %d needed", ErrShortPacket, len(s.raw), irRecordLen)
	}
	out := append([]byte(nil), s.raw[:irRecordLen]...)
	binary.LittleEndian.PutUint32(out[irOffMode:], mode)
	for i, w := range words {
		binary.LittleEndian.PutUint32(out[irOffWords+4*i:], w)
	}
	return out, nil
}

// EncodeIRWindow builds the three mask words for ON at onMin and OFF at offMin
// (minutes of the day, multiples of 15 in 0..1425, different from each other).
// on > off wraps past midnight (the usual night-vision window).
func EncodeIRWindow(onMin, offMin int) ([3]uint32, error) {
	for _, m := range []int{onMin, offMin} {
		if m < 0 || m >= irDayMinutes || m%irSlotMinutes != 0 {
			return [3]uint32{}, fmt.Errorf("%w: time %s is not on the 15 minute grid 00:00..23:45", ErrBadValue, minuteText(m))
		}
	}
	if onMin == offMin {
		return [3]uint32{}, fmt.Errorf("%w: on and off time must differ", ErrBadValue)
	}
	var words [3]uint32
	for i := 0; i < irSlots; i++ {
		m := i * irSlotMinutes
		var on bool
		if onMin > offMin {
			on = m < offMin || m >= onMin
		} else {
			on = m >= onMin && m < offMin
		}
		if on {
			words[i/32] |= 1 << (i % 32)
		}
	}
	return words, nil
}

// DecodeIRWindows turns the mask into ON windows. A run touching midnight on
// both ends is merged into one wrapping window (OnMin > OffMin); a window that
// ends at midnight is reported as OffMin 0. A completely set mask is the single
// window 00:00-00:00 (always on); an empty mask yields no window.
func DecodeIRWindows(words [3]uint32) []IRWindow {
	bit := func(i int) bool { return words[i/32]>>(i%32)&1 != 0 }
	type run struct{ start, end int } // slots [start, end)
	var runs []run
	for i := 0; i < irSlots; {
		if !bit(i) {
			i++
			continue
		}
		j := i
		for j < irSlots && bit(j) {
			j++
		}
		runs = append(runs, run{i, j})
		i = j
	}
	if len(runs) == 0 {
		return nil
	}
	if len(runs) == 1 && runs[0].start == 0 && runs[0].end == irSlots {
		return []IRWindow{{OnMin: 0, OffMin: 0}} // always on
	}
	var out []IRWindow
	first, last := runs[0], runs[len(runs)-1]
	wraps := len(runs) > 1 && first.start == 0 && last.end == irSlots
	for idx, r := range runs {
		switch {
		case wraps && idx == 0:
			continue // merged into the last run
		case wraps && idx == len(runs)-1:
			out = append(out, IRWindow{OnMin: r.start * irSlotMinutes, OffMin: first.end * irSlotMinutes})
		default:
			off := r.end * irSlotMinutes
			if off == irDayMinutes {
				off = 0 // ends at midnight
			}
			out = append(out, IRWindow{OnMin: r.start * irSlotMinutes, OffMin: off})
		}
	}
	return out
}

// IRChange describes a schedule write: Disable (mode 0 and an empty mask), SwitchOnly
// (only the mode changes, the mask the camera holds stays) or an ON window.
type IRChange struct {
	Disable       bool
	SwitchOnly    bool   // change only the mode to Mode, keep the mask
	Mode          uint32 // 0 or IRModeActive, used with SwitchOnly
	OnMin, OffMin int
}

// IREnable switches the schedule on (mode 2) and keeps the mask.
func IREnable() IRChange { return IRChange{SwitchOnly: true, Mode: IRModeActive} }

// IRSwitchOff switches the schedule off (mode 0) and keeps the mask.
func IRSwitchOff() IRChange { return IRChange{SwitchOnly: true, Mode: 0} }

// target returns the mode and mask the change asks for given the schedule the
// camera holds; disabling writes mode 0 with an empty mask.
func (ch IRChange) target(cur IRSchedule) (uint32, [3]uint32, error) {
	if ch.SwitchOnly {
		return ch.Mode, cur.Words, nil
	}
	if ch.Disable {
		return 0, [3]uint32{}, nil
	}
	words, err := EncodeIRWindow(ch.OnMin, ch.OffMin)
	return IRModeActive, words, err
}

// EncodeRecWindow builds the record schedule of ONE day from a window: like
// EncodeIRWindow, except that 00:00 to 00:00 means the whole day (continuous
// recording, every slot set). Any other equal pair is refused.
func EncodeRecWindow(onMin, offMin int) ([3]uint32, error) {
	if onMin == 0 && offMin == 0 {
		return [3]uint32{0xffffffff, 0xffffffff, 0xffffffff}, nil
	}
	return EncodeIRWindow(onMin, offMin)
}

// RecScheduleAllDays returns the schedule block with the same day mask on all 7 days.
func RecScheduleAllDays(day [3]uint32) [7][3]uint32 {
	var s [7][3]uint32
	for d := range s {
		s[d] = day
	}
	return s
}

// RecWindow decodes the record schedule: when all 7 days are equal and form a single
// window it returns it (the whole day is 00:00-00:00); ok is false for a schedule
// that differs between days or is not one window.
func RecWindow(s [7][3]uint32) (w IRWindow, ok bool) {
	for d := 1; d < 7; d++ {
		if s[d] != s[0] {
			return IRWindow{}, false
		}
	}
	ws := DecodeIRWindows(s[0])
	if len(ws) != 1 {
		return IRWindow{}, false
	}
	return ws[0], true
}
