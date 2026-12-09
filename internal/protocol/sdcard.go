// This file implements the SD-card control class 0x0f: the 120 byte
// status + record settings struct (sub 0 read, sub 1 write), the recordings list
// (sub 2) and the card format (sub 4).
//
// Safety rule of this file: the only subs that can ever be built are 0 (read),
// 2 (list), 1 (write settings, exactly 120 bytes), 4 (format, empty payload AND an
// explicit confirmation flag) and the capture reads 3 (playback control, only the
// ops 3..7 - op 2 is the delete operation and is NEVER buildable), 6 (download
// request) and 8 (thumbnail request). The capture reads do not write to the card
// but their reply formats are unverified (sdcapture.go). The
// write of sub 1 is derived from static analysis only and has not been verified
// on real hardware; it is therefore always a read-modify-write of the struct the
// camera just reported (see Conn.SetSDConfig), never a struct built from scratch.
//
// Units, as observed on real cameras: SDCardSize / SDCardFree are MiB (binary
// megabytes), a camera without a card reports 0 / 0, nRecLong is in minutes,
// nRecStatus is 0 (idle) or 1 (recording). RecStart / RecEnd are the camera's
// local wall clock as a time_t (no time zone), Size is in bytes.
package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"time"
)

// Class 0x0f sub commands.
const (
	classSD         = 0x0f
	classReboot     = 0x50 // device reboot (sub 0, empty payload)
	subReboot       = 0
	subSDRead       = 0 // read config + status
	subSDWrite      = 1 // write record settings
	subSDList       = 2 // list recordings
	subSDPlayCtrl   = 3 // playback control (first u32 of the payload is the op)
	subSDFormat     = 4 // format the card
	subSDDownload   = 6 // download request
	subSDThumb      = 8 // thumbnail request
	sdConfigLen     = 120
	sdFileHeaderLen = 12
	sdFileEntryLen  = 108
	sdMaxFiles      = 5000 // upper bound on the entries accepted from one list
	sdNameMax       = 0x24 // name field length inside an entry
	sdNamePrintable = 0x22 // leading bytes of the name that must be printable
)

// Offsets inside the 120 byte config struct.
const (
	sdOffFormat   = 0x00
	sdOffStatus   = 0x04
	sdOffMode     = 0x08
	sdOffWidth    = 0x0c
	sdOffHeight   = 0x0e
	sdOffLong     = 0x10
	sdOffVoice    = 0x14
	sdOffLoop     = 0x15
	sdOffTag1     = 0x16
	sdOffTag2     = 0x17
	sdOffPlayer   = 0x18
	sdOffSchedule = 0x1c // 7 days x 3 words
	sdOffSize     = 0x70
	sdOffFree     = 0x74
)

// Recording modes (nRecMode).
const (
	RecModeOff      = 0
	RecModeEvent    = 1
	RecModeSchedule = 2
)

// Limits of the settings the bridge will write.
const (
	MinClipMinutes = 1
	MaxClipMinutes = 30
)

// Errors of the SD-card functions.
var (
	// ErrNotConfirmed is returned when a destructive call lacks its explicit
	// confirmation, and when a write was acknowledged but the read-back differs.
	ErrNotConfirmed = errors.New("not confirmed")
	// ErrNoCard is returned when an operation needs a card and none is present
	// (or the state is not a plain size, e.g. a negative sentinel).
	ErrNoCard = errors.New("no SD card present")
	// ErrBadValue is returned for a setting outside its allowed range.
	ErrBadValue = errors.New("value out of range")
)

// SDConfig is the decoded 120 byte config + status struct. The raw bytes are
// kept so that a write echoes every field the bridge does not change.
type SDConfig struct {
	RecFileFormat uint32 // numeric format tag (not the extension)
	RecStatus     uint32 // 0 idle, 1 recording
	RecMode       uint32 // 0 off, 1 event, 2 schedule
	Width, Height uint16 // recording resolution (read-only for the bridge)
	RecLong       uint32 // clip length in MINUTES
	Voice, Loop   bool   // record audio, overwrite oldest recordings
	Tag1, Tag2    uint8
	PlayerStatus  uint32
	Schedule      [7][3]uint32 // record time-slot schedule (never changed)
	SizeRaw       int32        // total capacity in MiB; 0 = no card; negative = sentinel
	FreeRaw       int32        // free capacity in MiB

	raw [sdConfigLen]byte
}

// ParseSDConfig decodes the struct; ErrShortPacket for fewer than 120 bytes,
// longer payloads are tolerated (the extra bytes are ignored).
func ParseSDConfig(p []byte) (SDConfig, error) {
	if len(p) < sdConfigLen {
		return SDConfig{}, ErrShortPacket
	}
	le := binary.LittleEndian
	c := SDConfig{
		RecFileFormat: le.Uint32(p[sdOffFormat:]),
		RecStatus:     le.Uint32(p[sdOffStatus:]),
		RecMode:       le.Uint32(p[sdOffMode:]),
		Width:         le.Uint16(p[sdOffWidth:]),
		Height:        le.Uint16(p[sdOffHeight:]),
		RecLong:       le.Uint32(p[sdOffLong:]),
		Voice:         p[sdOffVoice] != 0,
		Loop:          p[sdOffLoop] != 0,
		Tag1:          p[sdOffTag1],
		Tag2:          p[sdOffTag2],
		PlayerStatus:  le.Uint32(p[sdOffPlayer:]),
		SizeRaw:       int32(le.Uint32(p[sdOffSize:])),
		FreeRaw:       int32(le.Uint32(p[sdOffFree:])),
	}
	for d := 0; d < 7; d++ {
		for w := 0; w < 3; w++ {
			c.Schedule[d][w] = le.Uint32(p[sdOffSchedule+12*d+4*w:])
		}
	}
	copy(c.raw[:], p[:sdConfigLen])
	return c, nil
}

// Raw returns a copy of the 120 bytes the struct was decoded from.
func (c SDConfig) Raw() []byte { return append([]byte(nil), c.raw[:]...) }

// CardPresent reports whether a card with a plain positive size is present.
// A camera without a card reports 0 / 0; negative values (needs format,
// formatting, no card as sentinel) are never treated as a usable card.
func (c SDConfig) CardPresent() bool { return c.SizeRaw > 0 }

// TotalMiB returns the capacity in MiB (0 without a card).
func (c SDConfig) TotalMiB() int {
	if c.SizeRaw < 0 {
		return 0
	}
	return int(c.SizeRaw)
}

// FreeMiB returns the free space in MiB (0 without a card or for a sentinel).
func (c SDConfig) FreeMiB() int {
	if c.FreeRaw < 0 {
		return 0
	}
	return int(c.FreeRaw)
}

// UsedMiB returns total minus free, clamped to 0..total.
func (c SDConfig) UsedMiB() int {
	return max(0, c.TotalMiB()-c.FreeMiB())
}

// Recording reports whether a recording is in progress.
func (c SDConfig) Recording() bool { return c.RecStatus == 1 }

// SDMutation lists the record settings to change; nil fields stay untouched.
type SDMutation struct {
	RecMode     *uint32
	Voice, Loop *bool
	ClipMinutes *uint32
	// Schedule replaces the record time-slot schedule (7 days x 3 words). The write of
	// this block is derived from static analysis and unverified on real hardware.
	Schedule *[7][3]uint32
}

// Empty reports whether the mutation changes nothing.
func (m SDMutation) Empty() bool {
	return m.RecMode == nil && m.Voice == nil && m.Loop == nil && m.ClipMinutes == nil && m.Schedule == nil
}

// Validate checks the ranges before anything is sent: mode 0..2, clip 1..30.
func (m SDMutation) Validate() error {
	if m.RecMode != nil && *m.RecMode > RecModeSchedule {
		return fmt.Errorf("%w: recording mode %d (0..2)", ErrBadValue, *m.RecMode)
	}
	if m.ClipMinutes != nil && (*m.ClipMinutes < MinClipMinutes || *m.ClipMinutes > MaxClipMinutes) {
		return fmt.Errorf("%w: clip length %d minutes (%d..%d)", ErrBadValue, *m.ClipMinutes, MinClipMinutes, MaxClipMinutes)
	}
	return nil
}

// Matches reports whether the (read-back) config carries every changed value.
func (m SDMutation) Matches(c SDConfig) bool {
	return (m.RecMode == nil || *m.RecMode == c.RecMode) &&
		(m.Voice == nil || *m.Voice == c.Voice) &&
		(m.Loop == nil || *m.Loop == c.Loop) &&
		(m.ClipMinutes == nil || *m.ClipMinutes == c.RecLong) &&
		(m.Schedule == nil || *m.Schedule == c.Schedule)
}

// WithChanges returns the 120 byte payload of a settings write: a copy of the
// struct the camera reported with ONLY the settings fields named by the mutation
// (mode 0x08, clip 0x10, audio 0x14, loop 0x15 and the schedule block 0x1c..0x6f)
// replaced. Status fields and the resolution are echoed unchanged. A config whose size
// is a negative sentinel is refused: the camera is not in a plain state.
func (c SDConfig) WithChanges(m SDMutation) ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if c.SizeRaw < 0 || c.FreeRaw < 0 {
		return nil, fmt.Errorf("%w: card state is not a plain size (%d / %d)", ErrNoCard, c.SizeRaw, c.FreeRaw)
	}
	out := c.Raw()
	if m.RecMode != nil {
		binary.LittleEndian.PutUint32(out[sdOffMode:], *m.RecMode)
	}
	if m.ClipMinutes != nil {
		binary.LittleEndian.PutUint32(out[sdOffLong:], *m.ClipMinutes)
	}
	if m.Voice != nil {
		out[sdOffVoice] = boolByte(*m.Voice)
	}
	if m.Loop != nil {
		out[sdOffLoop] = boolByte(*m.Loop)
	}
	if m.Schedule != nil {
		for d := 0; d < 7; d++ {
			for w := 0; w < 3; w++ {
				binary.LittleEndian.PutUint32(out[sdOffSchedule+12*d+4*w:], m.Schedule[d][w])
			}
		}
	}
	return out, nil
}

// boolByte maps a bool to the camera's 0/1 byte.
func boolByte(v bool) byte {
	if v {
		return 1
	}
	return 0
}

// SDFile is one recording of the list. Start and End are the camera's local
// wall clock as a time_t (no time zone): use StartLocal / EndLocal for text.
type SDFile struct {
	Name   string `json:"name"`
	DBPath string `json:"dbpath"`
	Start  uint32 `json:"start_unix"` // camera local wall clock, seconds
	End    uint32 `json:"end_unix"`
	Size   uint32 `json:"size_bytes"`
}

// naiveTime renders a camera-local time_t as an ISO string without any zone
// designator ("2026-12-09T08:20:14"); it is deliberately not converted.
func naiveTime(t uint32) string {
	return time.Unix(int64(t), 0).UTC().Format("2006-01-02T15:04:05")
}

// StartLocal is the start as a naive local ISO string.
func (f SDFile) StartLocal() string { return naiveTime(f.Start) }

// EndLocal is the end as a naive local ISO string.
func (f SDFile) EndLocal() string { return naiveTime(f.End) }

// DurationSeconds is End - Start (0 when the end precedes the start).
func (f SDFile) DurationSeconds() int {
	if f.End < f.Start {
		return 0
	}
	return int(f.End - f.Start)
}

// printableName reports whether the leading bytes of an entry name are
// printable ASCII and the name is not empty (entries with garbage names are padding, not recordings).
func printableName(e []byte) bool {
	if e[0] == 0 {
		return false
	}
	for _, c := range e[:sdNamePrintable] {
		if c == 0 {
			return true
		}
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

// ParseSDFiles decodes the list payload: u32 count, u32 tag, u32 format, then
// 108 byte entries (name at 0, db path at 0x48, start 0x60, end 0x64, size
// 0x68). The entry count is recomputed from the length when it disagrees with
// the header, trailing entries with a non-printable name are dropped and at most
// 5000 entries are returned. The declared header count is returned as well.
func ParseSDFiles(p []byte) (files []SDFile, declared int, err error) {
	if len(p) < sdFileHeaderLen {
		return nil, 0, ErrShortPacket
	}
	declared = int(binary.LittleEndian.Uint32(p[0:]))
	// When the count in the header disagrees with the payload length, the
	// length is trusted.
	n := (len(p) - sdFileHeaderLen) / sdFileEntryLen
	n = min(n, sdMaxFiles)
	// Trim trailing garbage entries.
	for n > 0 && !printableName(p[sdFileHeaderLen+(n-1)*sdFileEntryLen:]) {
		n--
	}
	le := binary.LittleEndian
	for i := 0; i < n; i++ {
		e := p[sdFileHeaderLen+i*sdFileEntryLen : sdFileHeaderLen+(i+1)*sdFileEntryLen]
		files = append(files, SDFile{
			Name:   cString(e[:sdNameMax]),
			DBPath: cString(e[0x48:0x60]),
			Start:  le.Uint32(e[0x60:]),
			End:    le.Uint32(e[0x64:]),
			Size:   le.Uint32(e[0x68:]),
		})
	}
	return files, declared, nil
}

// MergeSDFiles combines the payloads of all list datagrams received for one request.
// A long list arrives in several packs (and every pack is re-sent until it is
// acknowledged), so a single datagram may hold only part of the recordings. The
// announced entry count comes from the first payload with a plausible count; a payload that starts with the
// same count carries the 12 byte header, any other payload is a continuation made
// of bare entries. Entries are de-duplicated by name and sorted by start time.
// declared is the announced count; the list is complete when len(files) >= declared.
func MergeSDFiles(payloads [][]byte) (files []SDFile, declared int, err error) {
	seen := map[string]bool{}
	found := false
	for _, p := range payloads { // the announced count: the first payload that starts with a plausible count
		if len(p) >= sdFileHeaderLen && binary.LittleEndian.Uint32(p) <= sdMaxFiles {
			declared, found = int(binary.LittleEndian.Uint32(p)), true
			break
		}
	}
	if !found {
		return nil, 0, ErrShortPacket
	}
	for _, p := range payloads {
		body := p
		if len(p) < sdFileHeaderLen || int(binary.LittleEndian.Uint32(p)) != declared {
			body = append(make([]byte, sdFileHeaderLen), p...) // bare entries: give them a header
		}
		part, _, perr := ParseSDFiles(body)
		if perr != nil {
			continue
		}
		for _, f := range part {
			if !seen[f.Name] {
				seen[f.Name] = true
				files = append(files, f)
			}
		}
	}
	sort.SliceStable(files, func(a, b int) bool {
		if files[a].Start != files[b].Start {
			return files[a].Start < files[b].Start
		}
		return files[a].Name < files[b].Name
	})
	return files, declared, nil
}

// FormatOptions control Conn.FormatSD.
type FormatOptions struct {
	// ConfirmErase must be true: without it FormatSD returns ErrNotConfirmed
	// before any packet is built or sent.
	ConfirmErase bool
	// PollTimeout is how long the card is polled for Free == Size (default 15 s).
	PollTimeout time.Duration
	// PollInterval is the pause between polls (default 500 ms).
	PollInterval time.Duration
}

// formatResendGap is the pause between the two format records.
const formatResendGap = 100 * time.Millisecond

// buildGuarded is the single gate for every record of the classes that can
// change the camera beyond the plain settings writes (0x0f and the IR schedule
// 0x13/2). It builds only: 0x50/0 (reboot, empty), 0x0f/0 and 0x0f/2 (empty reads), 0x0f/1 (exactly 120
// bytes), 0x0f/4 (empty AND confirmed), 0x0f/3 (120 bytes, op 3..7 only), 0x0f/6
// (104 bytes), 0x0f/8 (4 bytes) and 0x13/2 (exactly 40 bytes). Everything else,
// in particular the delete op 2 of 0x0f/3, yields ErrNotAllowed.
func buildGuarded(session, class, sub uint32, payload []byte, confirmErase bool) ([]byte, error) {
	allowed := false
	switch {
	case class == classSD && (sub == subSDRead || sub == subSDList):
		allowed = len(payload) == 0
	case class == classSD && sub == subSDWrite:
		allowed = len(payload) == sdConfigLen
	case class == classSD && sub == subSDFormat:
		if len(payload) == 0 && !confirmErase {
			return nil, fmt.Errorf("%w: formatting needs an explicit confirmation", ErrNotConfirmed)
		}
		allowed = len(payload) == 0
	case class == classSD && sub == subSDPlayCtrl:
		// 120 bytes; op 3 play, 4 goto, 5 stop, 6 pause, 7 speed. Op 2 (delete) and
		// every other value are refused.
		allowed = len(payload) == sdPlayLen && binary.LittleEndian.Uint32(payload) >= sdOpPlay && binary.LittleEndian.Uint32(payload) <= sdOpSpeed
	case class == classSD && sub == subSDDownload:
		allowed = len(payload) == sdDownloadLen
	case class == classSD && sub == subSDThumb:
		allowed = len(payload) == 4
	case class == classReboot && sub == subReboot:
		allowed = len(payload) == 0
	case class == classSettings && sub == subIRSet:
		allowed = len(payload) == irRecordLen
	}
	if !allowed {
		return nil, fmt.Errorf("%w: %#x/%d (%d bytes)", ErrNotAllowed, class, sub, len(payload))
	}
	return BuildControl(session, class, sub, payload), nil
}
