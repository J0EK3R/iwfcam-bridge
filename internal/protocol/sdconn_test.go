// Integration tests of the SD-card and IR-schedule Conn operations against the
// fake camera: status, multi-fragment list with ACK and dedupe, guarded format,
// read-modify-write with read-back verification and its failure modes.
package protocol_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"iwfcam-bridge/internal/fakecam"
	"iwfcam-bridge/internal/protocol"
)

// sdCount returns how many received records have the given class and sub.
func sdCount(cam *fakecam.Cam, class, sub uint32) int {
	n := 0
	for _, c := range cam.Received() {
		if c.Class == class && c.Sub == sub {
			n++
		}
	}
	return n
}

func sdCam(t *testing.T, cfg fakecam.Config) (*fakecam.Cam, *protocol.Conn) {
	cfg.Password, cfg.AcceptHashed = "8888", true
	cam := newCam(t, cfg)
	c := openConn(t, cam)
	t.Cleanup(c.Close)
	return cam, c
}

// TestReadSDConfigSkipsEmptyAck: the fake sends the empty type 2 ACK first; the
// 120 byte struct must still be what is returned.
func TestReadSDConfigSkipsEmptyAck(t *testing.T) {
	_, c := sdCam(t, fakecam.Config{SDRecording: true})
	cfg, err := c.ReadSDConfig(context.Background(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TotalMiB() != 30434 || cfg.FreeMiB() != 29315 || !cfg.Recording() || cfg.RecLong != 3 || cfg.RecMode != 2 {
		t.Errorf("config %+v", cfg)
	}
}

func TestReadSDConfigNoCard(t *testing.T) {
	_, c := sdCam(t, fakecam.Config{NoCard: true})
	cfg, err := c.ReadSDConfig(context.Background(), 2*time.Second)
	if err != nil || cfg.CardPresent() || cfg.TotalMiB() != 0 {
		t.Errorf("%v %+v", err, cfg)
	}
}

func TestListSDFilesMultiFragmentAcked(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{SDFragmentBytes: 300, SDDupFragments: true})
	list, err := c.ListSDFiles(context.Background(), 4*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Files) != 6 || list.Declared != 6 || list.Files[0].Name != "2026-12-09_08-20-13.avi" || list.Files[5].Size != 45220 {
		t.Errorf("list %+v", list)
	}
	waitFor(t, "list ACK", func() bool { return cam.SDState().ListAckedIDs >= 1 })
}

func TestListSDFilesSurvivesLostFragment(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{SDDropFirstFragment: true})
	list, err := c.ListSDFiles(context.Background(), 5*time.Second)
	if err != nil || len(list.Files) != 6 {
		t.Fatalf("%v %+v", err, list)
	}
	waitFor(t, "ack of the re-sent list", func() bool { return cam.SDState().ListAckedIDs >= 1 })
}

func TestListSDFilesEmptyAndNoCard(t *testing.T) {
	for name, cfg := range map[string]fakecam.Config{"no card": {NoCard: true}, "empty card": {SDEmpty: true}} {
		_, c := sdCam(t, cfg)
		list, err := c.ListSDFiles(context.Background(), 700*time.Millisecond)
		if err != nil || len(list.Files) != 0 {
			t.Errorf("%s: %v %+v", name, err, list)
		}
	}
}

func TestListSDFilesSilentCamera(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{})
	cam.SetSilent(true)
	if _, err := c.ListSDFiles(context.Background(), 600*time.Millisecond); !errors.Is(err, protocol.ErrNoAnswer) {
		t.Errorf("silent camera: %v", err)
	}
}

func TestFormatWithoutConfirmSendsNothing(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{})
	before := len(cam.Received())
	if _, _, err := c.FormatSD(context.Background(), protocol.FormatOptions{}); !errors.Is(err, protocol.ErrNotConfirmed) {
		t.Fatalf("err %v", err)
	}
	if got := len(cam.Received()); got != before {
		t.Errorf("%d records sent without confirmation", got-before)
	}
}

func TestFormatRefusesWithoutCard(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{NoCard: true})
	_, _, err := c.FormatSD(context.Background(), protocol.FormatOptions{ConfirmErase: true})
	if !errors.Is(err, protocol.ErrNoCard) {
		t.Fatalf("err %v", err)
	}
	if sdCount(cam, 0x0f, 4) != 0 {
		t.Error("format record sent without a card")
	}
}

func TestFormatSendsTwiceAndVerifies(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{SDFormatDelay: 400 * time.Millisecond})
	before, after, err := c.FormatSD(context.Background(), protocol.FormatOptions{ConfirmErase: true, PollInterval: 100 * time.Millisecond, PollTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if before.UsedMiB() != 1119 || after.FreeMiB() != after.TotalMiB() || after.TotalMiB() != 30434 {
		t.Errorf("before %+v after %+v", before, after)
	}
	if n := sdCount(cam, 0x0f, 4); n != 2 {
		t.Errorf("%d format records, want exactly 2", n)
	}
	if cam.SDState().Files != 0 {
		t.Error("recordings survived the format")
	}
}

func TestFormatNotVerified(t *testing.T) {
	// A camera that never frees the space (delay longer than the polling).
	_, c := sdCam(t, fakecam.Config{SDFormatDelay: time.Minute})
	_, _, err := c.FormatSD(context.Background(), protocol.FormatOptions{ConfirmErase: true, PollInterval: 50 * time.Millisecond, PollTimeout: 400 * time.Millisecond})
	if !errors.Is(err, protocol.ErrFormatNotVerified) {
		t.Errorf("err %v", err)
	}
}

func TestSetSDConfigReadModifyWriteKeepsSchedule(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{})
	got, err := c.SetSDConfig(context.Background(), protocol.SDMutation{Voice: ptrBool(false), ClipMinutes: ptrU32(10)}, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	st := cam.SDState()
	if got.Voice || got.RecLong != 10 || st.Voice || st.RecLong != 10 || !st.Loop || st.RecMode != 2 {
		t.Errorf("observed %+v camera %+v", got, st)
	}
	for _, w := range st.Schedule {
		if w != 0xffffffff {
			t.Fatalf("schedule words were altered: %x", st.Schedule)
		}
	}
	if n := sdCount(cam, 0x0f, 1); n != 1 {
		t.Errorf("%d writes, want 1", n)
	}
}

func TestSetSDConfigNotConfirmedWhenCameraReverts(t *testing.T) {
	_, c := sdCam(t, fakecam.Config{Revert: true})
	got, err := c.SetSDConfig(context.Background(), protocol.SDMutation{Loop: ptrBool(false)}, 2*time.Second)
	if !errors.Is(err, protocol.ErrNotConfirmed) || !got.Loop {
		t.Errorf("err %v observed %+v", err, got)
	}
}

func TestSetSDConfigNotAckedAndResentOnce(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{NoAck: true})
	_, err := c.SetSDConfig(context.Background(), protocol.SDMutation{Loop: ptrBool(false)}, 700*time.Millisecond)
	if err == nil {
		t.Fatal("unacknowledged write reported success")
	}
	if n := sdCount(cam, 0x0f, 1); n != 2 {
		t.Errorf("%d writes, want 2 (one resend)", n)
	}
}

func TestSetSDConfigRefusesBadValuesAndNoCard(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{})
	if _, err := c.SetSDConfig(context.Background(), protocol.SDMutation{ClipMinutes: ptrU32(99)}, time.Second); !errors.Is(err, protocol.ErrBadValue) {
		t.Errorf("clip 99: %v", err)
	}
	if _, err := c.SetSDConfig(context.Background(), protocol.SDMutation{}, time.Second); !errors.Is(err, protocol.ErrBadValue) {
		t.Errorf("empty mutation: %v", err)
	}
	if sdCount(cam, 0x0f, 1) != 0 {
		t.Error("invalid input reached the camera")
	}
}

func TestReadAndSetIRSchedule(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{})
	s, err := c.ReadIRSchedule(context.Background(), 2*time.Second)
	if err != nil || s.Text() != "19:15-05:15" || s.Mode != 2 {
		t.Fatalf("%v %+v", err, s)
	}
	got, err := c.SetIRSchedule(context.Background(), protocol.IRChange{OnMin: 22 * 60, OffMin: 6*60 + 30}, 2*time.Second)
	if err != nil || got.Text() != "22:00-06:30" {
		t.Fatalf("%v %+v", err, got)
	}
	if st := cam.State(); st.IRMode != 2 || st.IRWords != got.Words {
		t.Errorf("camera state %+v", st)
	}
	off, err := c.SetIRSchedule(context.Background(), protocol.IRChange{Disable: true}, 2*time.Second)
	if err != nil || off.Mode != 0 || off.Words != [3]uint32{} || off.Text() != "off" {
		t.Errorf("disable: %v %+v", err, off)
	}
}

func TestSetIRScheduleNotConfirmedAndInvalid(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{Revert: true})
	if _, err := c.SetIRSchedule(context.Background(), protocol.IRChange{OnMin: 60, OffMin: 120}, 2*time.Second); !errors.Is(err, protocol.ErrNotConfirmed) {
		t.Errorf("revert: %v", err)
	}
	n := sdCount(cam, 0x13, 2)
	if _, err := c.SetIRSchedule(context.Background(), protocol.IRChange{OnMin: 61, OffMin: 120}, 2*time.Second); !errors.Is(err, protocol.ErrBadValue) {
		t.Errorf("off-grid: %v", err)
	}
	if sdCount(cam, 0x13, 2) != n {
		t.Error("invalid schedule reached the camera")
	}
}

func TestSetIRScheduleNoAck(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{NoAck: true})
	_, err := c.SetIRSchedule(context.Background(), protocol.IRChange{OnMin: 60, OffMin: 120}, 600*time.Millisecond)
	if !errors.Is(err, protocol.ErrNotAcked) {
		t.Errorf("err %v", err)
	}
	if n := sdCount(cam, 0x13, 2); n != 2 {
		t.Errorf("%d writes, want 2", n)
	}
}

func ptrBool(v bool) *bool    { return &v }
func ptrU32(v uint32) *uint32 { return &v }

// sdFilesN makes n recordings of 180 s each.
func sdFilesN(n int) []fakecam.SDFile {
	files := make([]fakecam.SDFile, n)
	for i := range files {
		start := uint32(1796804414 + 181*i)
		files[i] = fakecam.SDFile{Name: fmt.Sprintf("2026-12-09_08-%02d-%02d.avi", i, i), Start: start, End: start + 180, Size: uint32(1000 + i)}
	}
	return files
}

// TestListSDFilesManyEntriesInPacks: 21 recordings split into packs of 9 entries (with and
// without a header on the later packs), small reliable fragments, duplicates and a lost
// fragment: all 21 come back.
func TestListSDFilesManyEntriesInPacks(t *testing.T) {
	for name, cfg := range map[string]fakecam.Config{
		"packs with header":    {SDPackEntries: 9},
		"packs without header": {SDPackEntries: 9, SDPackRaw: true},
		"small fragments dup":  {SDPackEntries: 9, SDFragmentBytes: 300, SDDupFragments: true},
		"lost fragment":        {SDPackEntries: 9, SDDropFirstFragment: true},
		"one datagram":         {SDFragmentBytes: 400},
	} {
		cfg.SDFiles = sdFilesN(21)
		_, c := sdCam(t, cfg)
		list, err := c.ListSDFiles(context.Background(), 5*time.Second)
		if err != nil || len(list.Files) != 21 || list.Declared != 21 {
			t.Errorf("%s: %v files %d declared %d", name, err, len(list.Files), list.Declared)
		}
	}
}

// TestListSDFilesPartialIsAnError: only the first pack arrives: an error that says so, with the
// partial list, never silently 9 of 21.
func TestListSDFilesPartialIsAnError(t *testing.T) {
	_, c := sdCam(t, fakecam.Config{SDFiles: sdFilesN(21), SDPackEntries: 9, SDOnlyFirstPack: true})
	list, err := c.ListSDFiles(context.Background(), 1200*time.Millisecond)
	if !errors.Is(err, protocol.ErrListIncomplete) || len(list.Files) != 9 || list.Declared != 21 {
		t.Errorf("err %v files %d declared %d", err, len(list.Files), list.Declared)
	}
}

// memFile is an io.WriterAt over a byte slice.
type memFile []byte

func (m memFile) WriteAt(p []byte, off int64) (int, error) { return copy(m[off:], p), nil }

func TestDownloadSDFileChunksAndPartialLastChunk(t *testing.T) {
	_, c := sdCam(t, fakecam.Config{})
	const name = "2026-12-09_08-20-13.avi" // 45311 bytes
	buf := make(memFile, 45311)
	var calls int
	err := c.DownloadSDFile(context.Background(), name, 45311, buf, func(done, total int64) { calls++ }, protocol.DownloadOptions{})
	if err != nil || string(buf) != string(fakecam.FakeFileBytes(name, 45311)) {
		t.Fatalf("err %v, content equal %v", err, string(buf) == string(fakecam.FakeFileBytes(name, 45311)))
	}
	if calls != 51 { // 50 x 896 + 511
		t.Errorf("%d progress calls, want 51", calls)
	}
	if err := protocol.VerifyAVI(buf); err != nil {
		t.Error(err)
	}
	if protocol.VerifyAVI([]byte("RIFF....WAVE")) == nil {
		t.Error("a WAVE accepted as AVI")
	}
}

func TestDownloadSDFileAsksAgainForLostReplies(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{SDDownloadDropFirst: true})
	const name = "2026-12-09_08-23-14.avi" // 45636 bytes
	buf := make(memFile, 45636)
	err := c.DownloadSDFile(context.Background(), name, 45636, buf, nil, protocol.DownloadOptions{ChunkWait: 80 * time.Millisecond})
	if err != nil || string(buf) != string(fakecam.FakeFileBytes(name, 45636)) {
		t.Fatalf("err %v", err)
	}
	if n := sdCount(cam, 0x0f, 6); n < 2*51 {
		t.Errorf("%d requests: every chunk should have been asked for twice", n)
	}
}

func TestDownloadSDFileErrors(t *testing.T) {
	_, c := sdCam(t, fakecam.Config{SDDownloadNoData: true})
	err := c.DownloadSDFile(context.Background(), "2026-12-09_08-20-13.avi", 45311, make(memFile, 45311), nil,
		protocol.DownloadOptions{ChunkWait: 50 * time.Millisecond, Retries: 1})
	if !errors.Is(err, protocol.ErrNoData) {
		t.Errorf("no data: %v", err)
	}
	_, c2 := sdCam(t, fakecam.Config{SDDownloadLose: true, SDDownloadLoseOffset: 896 * 2})
	err = c2.DownloadSDFile(context.Background(), "2026-12-09_08-20-13.avi", 45311, make(memFile, 45311), nil,
		protocol.DownloadOptions{ChunkWait: 50 * time.Millisecond, Retries: 1})
	if !errors.Is(err, protocol.ErrDownloadStalled) {
		t.Errorf("lost chunk: %v", err)
	}
	if err := c.DownloadSDFile(context.Background(), "../x.avi", 10, make(memFile, 10), nil, protocol.DownloadOptions{}); err == nil {
		t.Error("bad name accepted")
	}
}

func TestSetSDConfigScheduleAllDaysAndReboot(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{})
	day, _ := protocol.EncodeRecWindow(19*60, 7*60)
	sched := protocol.RecScheduleAllDays(day)
	got, err := c.SetSDConfig(context.Background(), protocol.SDMutation{Schedule: &sched}, 2*time.Second)
	if err != nil || got.Schedule != sched {
		t.Fatalf("%v %+v", err, got.Schedule)
	}
	st := cam.SDState()
	if st.Schedule[0] != day[0] || st.Schedule[20] != day[2] || st.RecMode != 2 || !st.Voice {
		t.Errorf("camera %+v", st)
	}
	if err := c.Reboot(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "two reboot records", func() bool { return sdCount(cam, 0x50, 0) == 2 })
}
