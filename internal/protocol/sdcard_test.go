// Tests of the SD-card record parsers and of the allow-list gate, against the
// golden vectors of vectors_test.go.
package protocol

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

// mustHex decodes a hex constant.
func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseSDConfigNoCard(t *testing.T) {
	c, err := ParseSDConfig(mustHex(t, vecConfigNoCard))
	if err != nil {
		t.Fatal(err)
	}
	if c.CardPresent() || c.TotalMiB() != 0 || c.FreeMiB() != 0 || c.UsedMiB() != 0 {
		t.Errorf("no card decoded as %+v", c)
	}
	if c.RecMode != 2 || c.Width != 640 || c.Height != 480 || c.RecLong != 3 || !c.Voice || !c.Loop || c.Recording() {
		t.Errorf("settings: %+v", c)
	}
	if c.Schedule[0][0] != 0xffffffff || c.Schedule[6] != [3]uint32{} {
		t.Errorf("schedule: %v", c.Schedule)
	}
}

func TestParseSDConfigCardRecording(t *testing.T) {
	c, err := ParseSDConfig(mustHex(t, vecConfigCardRecording))
	if err != nil {
		t.Fatal(err)
	}
	if !c.CardPresent() || c.TotalMiB() != 30434 || c.FreeMiB() != 29315 || c.UsedMiB() != 1119 || !c.Recording() {
		t.Errorf("card decoded as %+v", c)
	}
}

func TestParseSDConfigShortAndLong(t *testing.T) {
	raw := mustHex(t, vecConfigCardRecording)
	if _, err := ParseSDConfig(raw[:119]); !errors.Is(err, ErrShortPacket) {
		t.Errorf("short: %v", err)
	}
	if c, err := ParseSDConfig(append(raw, 1, 2, 3)); err != nil || c.TotalMiB() != 30434 {
		t.Errorf("long: %v %+v", err, c)
	}
}

func TestSDConfigNegativeSentinelIsNotACard(t *testing.T) {
	raw := mustHex(t, vecConfigNoCard)
	copy(raw[sdOffSize:], []byte{0xfe, 0xff, 0xff, 0xff}) // -2
	c, _ := ParseSDConfig(raw)
	if c.CardPresent() || c.TotalMiB() != 0 {
		t.Errorf("sentinel treated as size: %+v", c)
	}
	if _, err := c.WithChanges(SDMutation{Voice: ptr(false)}); !errors.Is(err, ErrNoCard) {
		t.Errorf("write on a sentinel state: %v", err)
	}
}

func ptr[T any](v T) *T { return &v }

// TestWithChangesTouchesOnlySettings proves a write changes exactly the four
// settings offsets and echoes every other byte (status, resolution, schedule).
func TestWithChangesTouchesOnlySettings(t *testing.T) {
	raw := mustHex(t, vecConfigCardRecording)
	c, _ := ParseSDConfig(raw)
	out, err := c.WithChanges(SDMutation{RecMode: ptr(uint32(1)), ClipMinutes: ptr(uint32(10)), Voice: ptr(false), Loop: ptr(false)})
	if err != nil || len(out) != 120 {
		t.Fatalf("%v len %d", err, len(out))
	}
	var diff []int
	for i := range raw {
		if raw[i] != out[i] {
			diff = append(diff, i)
		}
	}
	want := []int{0x08, 0x10, 0x14, 0x15}
	if len(diff) != len(want) {
		t.Fatalf("changed offsets %v, want %v", diff, want)
	}
	for i := range want {
		if diff[i] != want[i] {
			t.Fatalf("changed offsets %v, want %v", diff, want)
		}
	}
	if out[0x08] != 1 || out[0x10] != 10 || out[0x14] != 0 || out[0x15] != 0 {
		t.Errorf("values: % x", out[:0x18])
	}
	// The source struct is not modified.
	if hex.EncodeToString(c.Raw()) != vecConfigCardRecording {
		t.Error("WithChanges altered the original")
	}
}

func TestMutationValidation(t *testing.T) {
	for _, m := range []SDMutation{
		{RecMode: ptr(uint32(3))},
		{ClipMinutes: ptr(uint32(0))},
		{ClipMinutes: ptr(uint32(31))},
	} {
		if err := m.Validate(); !errors.Is(err, ErrBadValue) {
			t.Errorf("%+v accepted: %v", m, err)
		}
	}
	if err := (SDMutation{ClipMinutes: ptr(uint32(30))}).Validate(); err != nil {
		t.Error(err)
	}
	if !(SDMutation{}).Empty() {
		t.Error("empty mutation not empty")
	}
}

func TestParseSDFilesSample(t *testing.T) {
	files, declared, err := ParseSDFiles(mustHex(t, vecFileListPayload))
	if err != nil || declared != 6 || len(files) != 6 {
		t.Fatalf("%v declared %d files %d", err, declared, len(files))
	}
	f := files[0]
	if f.Name != "2026-12-09_08-20-13.avi" || f.DBPath != "1:/recdata.db" || f.Start != 1796804414 || f.End != 1796804594 || f.Size != 45311 {
		t.Errorf("entry 0: %+v", f)
	}
	if f.DurationSeconds() != 180 || f.StartLocal() != "2026-12-09T08:20:14" || f.EndLocal() != "2026-12-09T08:23:14" {
		t.Errorf("times: %d %s %s", f.DurationSeconds(), f.StartLocal(), f.EndLocal())
	}
	if files[1].Start != 1796804595 || files[5].Name != "2026-12-09_08-35-15.avi" {
		t.Errorf("entries: %+v %+v", files[1], files[5])
	}
}

func TestParseSDFilesCountRules(t *testing.T) {
	raw := mustHex(t, vecFileListPayload)
	// Header says 9, length says 6: the length wins.
	bad := append([]byte(nil), raw...)
	bad[0] = 9
	files, declared, err := ParseSDFiles(bad)
	if err != nil || len(files) != 6 || declared != 9 {
		t.Errorf("mismatch: %v %d %d", err, len(files), declared)
	}
	// Trailing garbage entry (non-printable name) is trimmed.
	garbage := append(append([]byte(nil), raw[:len(raw)-8]...), make([]byte, 108)...)
	copy(garbage[len(garbage)-108:], []byte{0x01, 0x02, 0x03})
	if files, _, _ = ParseSDFiles(garbage); len(files) != 6 {
		t.Errorf("garbage tail kept: %d", len(files))
	}
	// Header only: empty list. Too short: error.
	if files, _, err = ParseSDFiles(raw[:12]); err != nil || len(files) != 0 {
		t.Errorf("header only: %v %d", err, len(files))
	}
	if _, _, err = ParseSDFiles(raw[:11]); !errors.Is(err, ErrShortPacket) {
		t.Errorf("short: %v", err)
	}
	// More than 5000 entries are capped.
	big := make([]byte, 12+108*5100)
	for i := 0; i < 5100; i++ {
		copy(big[12+i*108:], "a.avi")
	}
	if files, _, _ = ParseSDFiles(big); len(files) != 5000 {
		t.Errorf("cap: %d", len(files))
	}
}

func TestFormatRecordBytes(t *testing.T) {
	rec, err := buildGuarded(1, classSD, subSDFormat, nil, true)
	if err != nil || hex.EncodeToString(rec) != vecFormatRecord {
		t.Errorf("format record %x (%v), want %s", rec, err, vecFormatRecord)
	}
	if len(rec) != 28 {
		t.Errorf("format record is %d bytes", len(rec))
	}
}

func TestFormatNeedsConfirmation(t *testing.T) {
	if _, err := buildGuarded(1, classSD, subSDFormat, nil, false); !errors.Is(err, ErrNotConfirmed) {
		t.Errorf("unconfirmed format built: %v", err)
	}
}

// TestGuardedGateEnumeration lists every class/sub combination the gate can
// build: only the documented ones, with their exact payload length. Playback /
// delete (0x0f/3), download (6), thumbnail (8) and every unknown sub are refused.
func TestGuardedGateEnumeration(t *testing.T) {
	payloads := map[int][]byte{0: nil, 120: make([]byte, 120), 40: make([]byte, 40), 104: make([]byte, 104), 4: make([]byte, 4)}
	built := map[[2]uint32][]int{}
	for class := uint32(0); class <= 0x60; class++ {
		for sub := uint32(0); sub <= 16; sub++ {
			for n, p := range payloads {
				if _, err := buildGuarded(1, class, sub, p, true); err == nil {
					built[[2]uint32{class, sub}] = append(built[[2]uint32{class, sub}], n)
				}
			}
		}
	}
	want := map[[2]uint32][]int{
		{0x0f, 0}: {0}, {0x0f, 2}: {0}, {0x0f, 4}: {0}, {0x0f, 1}: {120}, {0x13, 2}: {40},
		{0x0f, 6}: {104}, {0x0f, 8}: {4}, {0x50, 0}: {0},
	}
	if len(built) != len(want) {
		t.Fatalf("buildable = %v, want %v", built, want)
	}
	for k, v := range want {
		if got := built[k]; len(got) != 1 || got[0] != v[0] {
			t.Errorf("%#x/%d buildable with %v, want %v", k[0], k[1], got, v)
		}
	}
	for _, sub := range []uint32{3, 5, 6, 7, 8} {
		if _, err := buildGuarded(1, classSD, sub, make([]byte, 120), true); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("0x0f/%d built", sub)
		}
	}
	// 0x0f/3 builds for the playback ops 3..7 only; op 2 (delete) and every other value never.
	for op := uint32(0); op < 40; op++ {
		p := make([]byte, 120)
		p[0] = byte(op)
		_, err := buildGuarded(1, classSD, subSDPlayCtrl, p, true)
		if want := op >= 3 && op <= 7; (err == nil) != want {
			t.Errorf("0x0f/3 op %d: built=%v, want %v", op, err == nil, want)
		}
	}
	p := make([]byte, 120)
	p[0], p[1] = 3, 1 // a huge op value whose low byte looks like play
	if _, err := buildGuarded(1, classSD, subSDPlayCtrl, p, true); err == nil {
		t.Error("op 0x103 built")
	}
	if _, err := BuildSDPlay(1, PlayOp(2), 0, "a.avi"); err == nil {
		t.Error("delete op built through BuildSDPlay")
	}
	// The sleep command and the settings allow-list are unchanged.
	if IsAllowedWrite(0x22, 5, nil) || IsAllowedWrite(classSD, 1, make([]byte, 120)) || IsAllowedWrite(classSD, 4, nil) {
		t.Error("IsAllowedWrite admits an SD or sleep command")
	}
	if IsAllowedWrite(classSettings, subIRSet, make([]byte, 40)) {
		t.Error("IsAllowedWrite admits 0x13/2")
	}
}

func TestReadKindsNeedPayload(t *testing.T) {
	empty := ControlRecord{Type: RecordControlResponse, Class: classSD, Sub: subSDRead}
	data := ControlRecord{Type: RecordControl, Class: classSD, Sub: subSDRead, Payload: []byte{1}}
	if ReadSDConfig.accepts(empty) || !ReadSDConfig.accepts(data) {
		t.Error("empty ACK accepted or data rejected for sd-config")
	}
	if ReadSDFiles.accepts(ControlRecord{Class: classSD, Sub: subSDList}) {
		t.Error("empty ACK accepted for sd-files")
	}
	if !ReadSettings.accepts(ControlRecord{Class: classSettings, Sub: subSettings}) {
		t.Error("settings without payload rejected (rule applies to SD kinds only)")
	}
	if !strings.Contains(ReadSDConfig.String(), "sd") {
		t.Error("name")
	}
}

// TestMergeSDFilesPacks: a 21 entry list that arrives as three packs (header + 9, bare 9,
// header + 3 + pad) in any order, with repeated packs, is merged to all 21 entries.
func TestMergeSDFilesPacks(t *testing.T) {
	p1, p2, p3 := mustHex(t, vecListPack1), mustHex(t, vecListPack2), mustHex(t, vecListPack3)
	for name, in := range map[string][][]byte{
		"in order":           {p1, p2, p3},
		"reversed":           {p3, p2, p1},
		"continuation first": {p2, p1, p3},
		"repeats":            {p1, p1, p2, p3, p2, p3, p1},
	} {
		files, declared, err := MergeSDFiles(in)
		if err != nil || declared != 21 || len(files) != 21 {
			t.Fatalf("%s: %v declared %d files %d", name, err, declared, len(files))
		}
		for i := 1; i < len(files); i++ {
			if files[i].Start <= files[i-1].Start {
				t.Fatalf("%s: not sorted at %d", name, i)
			}
		}
	}
	files, declared, _ := MergeSDFiles([][]byte{p1, p3}) // the middle pack is missing
	if declared != 21 || len(files) != 12 {
		t.Errorf("missing pack: declared %d files %d", declared, len(files))
	}
	if _, _, err := MergeSDFiles([][]byte{p2[:50]}); err == nil {
		t.Error("garbage accepted")
	}
}

func TestRecWindowEncodeDecode(t *testing.T) {
	all, _ := EncodeRecWindow(0, 0)
	if all != [3]uint32{0xffffffff, 0xffffffff, 0xffffffff} {
		t.Errorf("00:00-00:00 = %x, want the whole day", all)
	}
	if _, err := EncodeRecWindow(8*60, 8*60); !errors.Is(err, ErrBadValue) {
		t.Errorf("equal times: %v", err)
	}
	if _, err := EncodeRecWindow(7, 60); !errors.Is(err, ErrBadValue) {
		t.Errorf("off grid: %v", err)
	}
	day, _ := EncodeRecWindow(19*60, 7*60)
	w, ok := RecWindow(RecScheduleAllDays(day))
	if !ok || w.Text() != "19:00-07:00" {
		t.Errorf("window %+v %v", w, ok)
	}
	if w, ok = RecWindow(RecScheduleAllDays(all)); !ok || w.Text() != "00:00-00:00" {
		t.Errorf("all day: %+v %v", w, ok)
	}
	mixed := RecScheduleAllDays(day)
	mixed[3] = all
	if _, ok = RecWindow(mixed); ok {
		t.Error("days that differ were shown as one window")
	}
	two := RecScheduleAllDays([3]uint32{0x0000000f, 0x000000f0, 0})
	if _, ok = RecWindow(two); ok {
		t.Error("two windows shown as one")
	}
}

func TestWithChangesScheduleTouchesOnlyTheScheduleBlock(t *testing.T) {
	raw := mustHex(t, vecConfigCardRecording)
	c, _ := ParseSDConfig(raw)
	day, _ := EncodeRecWindow(8*60, 17*60)
	sched := RecScheduleAllDays(day)
	out, err := c.WithChanges(SDMutation{Schedule: &sched})
	if err != nil {
		t.Fatal(err)
	}
	for i := range raw {
		inBlock := i >= sdOffSchedule && i < sdOffSchedule+84
		if !inBlock && raw[i] != out[i] {
			t.Errorf("byte %#x changed outside the schedule block", i)
		}
	}
	got, _ := ParseSDConfig(out)
	if got.Schedule != sched || !(SDMutation{Schedule: &sched}).Matches(got) || (SDMutation{Schedule: &sched}).Matches(c) {
		t.Error("schedule round trip / matches")
	}
}
