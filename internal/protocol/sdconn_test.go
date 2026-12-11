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

// TestListSDFilesManyEntriesInFragments: one datagram of 21 / 55 / 74 recordings split into several
// fragments (with fragoff > 0): all entries come back, also with small fragments, duplicates and a lost
// last fragment that is re-sent.
func TestListSDFilesManyEntriesInFragments(t *testing.T) {
	for _, n := range []int{21, 55, 74} {
		for name, cfg := range map[string]fakecam.Config{
			"hardware fragments":  {},
			"small fragments dup": {SDFragmentBytes: 300, SDDupFragments: true},
			"lost fragment":       {SDDropFirstFragment: true},
		} {
			cfg.SDFiles = sdFilesN(n)
			_, c := sdCam(t, cfg)
			list, err := c.ListSDFiles(context.Background(), 6*time.Second)
			if err != nil || len(list.Files) != n || list.Declared != n {
				t.Errorf("%d entries, %s: %v files %d declared %d", n, name, err, len(list.Files), list.Declared)
			}
		}
	}
}

// TestListSDFilesIncompleteDatagramIsAnError: the last fragment never arrives: no short list, an error.
func TestListSDFilesIncompleteDatagramIsAnError(t *testing.T) {
	_, c := sdCam(t, fakecam.Config{SDFiles: sdFilesN(21), SDNeverComplete: true})
	list, err := c.ListSDFiles(context.Background(), 1200*time.Millisecond)
	if err == nil || len(list.Files) != 0 {
		t.Errorf("err %v files %d", err, len(list.Files))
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

// TestListSDFilesLargeListOverLossyRepetitions: 425 recordings (46 fragments); every repetition of the
// reply (a new message id) loses about a third of the fragments, other ones each time. No single
// repetition is complete, the union is.
func TestListSDFilesLargeListOverLossyRepetitions(t *testing.T) {
	_, c := sdCam(t, fakecam.Config{SDFiles: sdFilesN(425), SDLossy: true})
	list, err := c.ListSDFiles(context.Background(), 15*time.Second)
	if err != nil || len(list.Files) != 425 || list.Declared != 425 {
		t.Fatalf("err %v files %d declared %d", err, len(list.Files), list.Declared)
	}
}

// TestListSDFilesKeepsWaitingWhileFragmentsArrive: with 85% of the fragments lost per repetition a list of
// 46 fragments needs many repetitions (several seconds); as long as new fragments keep arriving the read
// does not give up, although the stall limit is far shorter than the whole transfer.
func TestListSDFilesKeepsWaitingWhileFragmentsArrive(t *testing.T) {
	_, c := sdCam(t, fakecam.Config{SDFiles: sdFilesN(437), SDLossy: true, SDLossPercent: 85})
	c.SetListStall(1500 * time.Millisecond)
	started := time.Now()
	list, err := c.ListSDFiles(context.Background(), 40*time.Second)
	if err != nil || len(list.Files) != 437 {
		t.Fatalf("err %v files %d after %v", err, len(list.Files), time.Since(started))
	}
	if time.Since(started) < 2*time.Second {
		t.Errorf("only %v: the test did not need several repetitions", time.Since(started))
	}
}

// TestListSDFilesGivesUpWhenNothingArrivesAnymore: after the camera stopped repeating, the read ends at the
// stall limit, long before the cap.
func TestListSDFilesGivesUpWhenNothingArrivesAnymore(t *testing.T) {
	_, c := sdCam(t, fakecam.Config{SDFiles: sdFilesN(21), SDNeverComplete: true})
	c.SetListStall(500 * time.Millisecond)
	started := time.Now()
	if _, err := c.ListSDFiles(context.Background(), 60*time.Second); err == nil {
		t.Fatal("an incomplete list was returned")
	}
	if time.Since(started) > 8*time.Second {
		t.Errorf("took %v: the stall limit did not end the read", time.Since(started))
	}
}

func TestPlaySDFileStreamsJPEGsAndStops(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{})
	var frames, bad int
	seek, speed := uint32(30), uint32(2)
	err := c.PlaySDFile(context.Background(), "2026-12-09_08-20-13.avi",
		protocol.PlayOptions{Seek: &seek, Speed: &speed, EndAfter: 2 * time.Second}, func(jpeg []byte, _ time.Time) error {
			frames++
			if len(jpeg) < 4 || jpeg[0] != 0xff || jpeg[1] != 0xd8 || jpeg[len(jpeg)-2] != 0xff || jpeg[len(jpeg)-1] != 0xd9 {
				bad++
			}
			if frames == 5 {
				return errStopTest
			}
			return nil
		})
	if !errors.Is(err, errStopTest) || frames != 5 || bad != 0 {
		t.Fatalf("err %v frames %d bad %d", err, frames, bad)
	}
	// The playback was stopped: op 5 twice, and the camera stopped sending (it had 120 frames to go).
	var ops [8]int
	waitFor(t, "both stop records", func() bool {
		ops = [8]int{}
		for _, r := range cam.Received() {
			if r.Class == 0x0f && r.Sub == 3 && len(r.Payload) == 120 {
				ops[r.Payload[0]]++
			}
		}
		return ops[5] == 2
	})
	if ops[3] != 1 || ops[4] != 2 || ops[5] != 2 || ops[7] != 2 {
		t.Errorf("ops sent (index = op): %v, want play 1, goto 2, stop 2, speed 2", ops)
	}
	time.Sleep(300 * time.Millisecond)
	if n := cam.PlayFramesSent(); n > 40 {
		t.Errorf("the camera kept streaming after the stop: %d frames", n)
	}
}

var errStopTest = errors.New("enough frames")

func TestPlaySDFileEndsWhenTheRecordingIsOverAndFailsWhenNothingComes(t *testing.T) {
	_, c := sdCam(t, fakecam.Config{SDPlayFrames: 6})
	frames := 0
	if err := c.PlaySDFile(context.Background(), "2026-12-09_08-20-13.avi", protocol.PlayOptions{EndAfter: 400 * time.Millisecond},
		func([]byte, time.Time) error { frames++; return nil }); err != nil || frames != 6 {
		t.Errorf("err %v frames %d", err, frames)
	}
	// A recording the camera does not play: no stream, a clean error after the request was repeated once.
	cam, c2 := sdCam(t, fakecam.Config{})
	err := c2.PlaySDFile(context.Background(), "2000-01-01_00-00-00.avi", protocol.PlayOptions{FirstFrameWait: 300 * time.Millisecond},
		func([]byte, time.Time) error { return nil })
	if !errors.Is(err, protocol.ErrPlaybackNoData) {
		t.Errorf("err %v", err)
	}
	plays := 0
	for _, r := range cam.Received() {
		if r.Class == 0x0f && r.Sub == 3 && len(r.Payload) == 120 && r.Payload[0] == 3 {
			plays++
		}
	}
	if plays != 2 {
		t.Errorf("%d play requests, want 2", plays)
	}
	if err := c2.PlaySDFile(context.Background(), "../x.avi", protocol.PlayOptions{}, nil); !errors.Is(err, protocol.ErrBadValue) {
		t.Errorf("bad name: %v", err)
	}
}

// TestListAndPlaybackWorkWithEverySessionID is the regression test of the hard-coded channel: the
// field at +0x08 of the reliable frames is the session id the camera gave at login, so the list (46
// fragments over lossy repetitions) and the playback must work for every session id.
func TestListAndPlaybackWorkWithEverySessionID(t *testing.T) {
	for _, session := range []uint32{1, 2, 3, 7} {
		_, c := sdCam(t, fakecam.Config{SessionID: session, SDFiles: sdFilesN(437), SDLossy: true, SDPlayFrames: 6})
		if c.SessionID() != session {
			t.Fatalf("the camera gave session %d, the test wanted %d", c.SessionID(), session)
		}
		list, err := c.ListSDFiles(context.Background(), 20*time.Second)
		if err != nil || len(list.Files) != 437 {
			t.Fatalf("session %d: list err %v files %d", session, err, len(list.Files))
		}
		frames := 0
		err = c.PlaySDFile(context.Background(), list.Files[0].Name, protocol.PlayOptions{EndAfter: 600 * time.Millisecond},
			func(jpeg []byte, _ time.Time) error {
				if jpeg[0] != 0xff || jpeg[1] != 0xd8 || jpeg[len(jpeg)-1] != 0xd9 {
					t.Errorf("session %d: not a JPEG", session)
				}
				frames++
				return nil
			})
		if err != nil || frames != 6 {
			t.Errorf("session %d: play err %v frames %d", session, err, frames)
		}
	}
}

// memFile is an io.WriterAt that grows (the length of a download is not known beforehand).
type memFile struct{ b []byte }

func (m *memFile) WriteAt(p []byte, off int64) (int, error) {
	if need := int(off) + len(p); need > len(m.b) {
		m.b = append(m.b, make([]byte, need-len(m.b))...)
	}
	return copy(m.b[off:], p), nil
}

// recording is a fake recording of dataSize bytes whose list Size is much smaller, like on the camera.
func recording(dataSize uint32) []fakecam.SDFile {
	return []fakecam.SDFile{{Name: "2024-01-01_12-00-00.avi", Start: 1796804414, End: 1796804594, Size: 4321, DataSize: dataSize}}
}

const recName = "2024-01-01_12-00-00.avi"

// TestDownloadRunsToTheRIFFSizeNotTheListSize is the regression test of the 1 second clips: the Size of the
// list (4321) is far smaller than the file; the download must run to the length in the AVI header.
func TestDownloadRunsToTheRIFFSizeNotTheListSize(t *testing.T) {
	_, c := sdCam(t, fakecam.Config{SDFiles: recording(300_000)})
	var out memFile
	var lastTotal int64
	n, err := c.DownloadSDFile(context.Background(), recName, &out, func(done, total int64) { lastTotal = total }, protocol.DownloadOptions{})
	if err != nil || n != 300_000 || int64(len(out.b)) != n || lastTotal != 300_000 {
		t.Fatalf("n %d err %v len %d total %d", n, err, len(out.b), lastTotal)
	}
	if string(out.b) != string(fakecam.FakeFileBytes(recName, 300_000)) {
		t.Error("the content differs from the camera's file")
	}
	if err := protocol.VerifyAVI(out.b); err != nil {
		t.Error(err)
	}
}

func TestDownloadAsksAgainForLostReplies(t *testing.T) {
	cam, c := sdCam(t, fakecam.Config{SDFiles: recording(20_000), SDDownloadDropFirst: true})
	var out memFile
	n, err := c.DownloadSDFile(context.Background(), recName, &out, nil, protocol.DownloadOptions{ChunkWait: 80 * time.Millisecond})
	if err != nil || n != 20_000 {
		t.Fatalf("n %d err %v", n, err)
	}
	if got := sdCount(cam, 0x0f, 6); got < 2*23 {
		t.Errorf("%d requests: every chunk should have been asked for twice", got)
	}
}

// TestDownloadEndsAtEOFWhenTheHeaderCannotBeTrusted: a RIFF size of 0 (or one far larger than the data, as for
// a clip that is still being recorded) falls back to the end of the file, a chunk of length 0.
func TestDownloadEndsAtEOFWhenTheHeaderCannotBeTrusted(t *testing.T) {
	for name, cfg := range map[string]fakecam.Config{
		"riff 0":                {SDDownloadRIFFSet: true, SDDownloadRIFF: 0},
		"riff larger than data": {SDDownloadRIFFSet: true, SDDownloadRIFF: 150_000},
		"riff absurd":           {SDDownloadRIFFSet: true, SDDownloadRIFF: 0xfff00000},
	} {
		cfg.SDFiles, cfg.SDDownloadEOF = recording(30_000), true
		_, c := sdCam(t, cfg)
		var out memFile
		n, err := c.DownloadSDFile(context.Background(), recName, &out, nil, protocol.DownloadOptions{})
		if err != nil || n != 30_000 {
			t.Errorf("%s: n %d err %v", name, n, err)
		}
	}
}

// TestDownloadStopsAtTheCap: a camera that never ends (zeros after the data, no usable header) is stopped.
func TestDownloadStopsAtTheCap(t *testing.T) {
	_, c := sdCam(t, fakecam.Config{SDFiles: recording(5_000), SDDownloadRIFFSet: true, SDDownloadEndless: true})
	var out memFile
	n, err := c.DownloadSDFile(context.Background(), recName, &out, nil, protocol.DownloadOptions{MaxBytes: 20_000})
	if !errors.Is(err, protocol.ErrDownloadTooLarge) || n > 20_000+896 {
		t.Errorf("n %d err %v", n, err)
	}
}

func TestDownloadErrors(t *testing.T) {
	_, c := sdCam(t, fakecam.Config{SDFiles: recording(5_000), SDDownloadNoData: true})
	var out memFile
	if _, err := c.DownloadSDFile(context.Background(), recName, &out, nil, protocol.DownloadOptions{ChunkWait: 50 * time.Millisecond, Retries: 1}); !errors.Is(err, protocol.ErrNoData) {
		t.Errorf("no data: %v", err)
	}
	_, c2 := sdCam(t, fakecam.Config{SDFiles: recording(30_000), SDDownloadLose: true, SDDownloadLoseOffset: 896 * 3})
	if _, err := c2.DownloadSDFile(context.Background(), recName, &out, nil, protocol.DownloadOptions{ChunkWait: 50 * time.Millisecond, Retries: 1}); !errors.Is(err, protocol.ErrDownloadStalled) {
		t.Errorf("lost chunk: %v", err)
	}
	if _, err := c.DownloadSDFile(context.Background(), "../x.avi", &out, nil, protocol.DownloadOptions{}); err == nil {
		t.Error("bad name accepted")
	}
	if protocol.VerifyAVI([]byte("RIFF....WAVE")) == nil {
		t.Error("a WAVE accepted as AVI")
	}
}
