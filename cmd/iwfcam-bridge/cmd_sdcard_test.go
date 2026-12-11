// Tests of the sdcard and ir subcommands against the fake camera: output
// shapes, exit codes, flag validation before connecting, and the format safety
// gates (no packet without confirmation).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"iwfcam-bridge/internal/fakecam"
)

// subcli runs "<cmd> <action> ..." (sdcard / ir): the common flags that point at
// the fake are inserted after the action word.
func subcli(t *testing.T, cam *fakecam.Cam, args ...string) (int, string, string) {
	t.Helper()
	lead := min(len(args), 2)
	if len(args) > 2 && !strings.HasPrefix(args[2], "-") { // "sdcard download <name>": the name stays first
		lead = 3
	}
	full := append([]string(nil), args[:lead]...)
	full = append(full, "--search-port", strconv.Itoa(cam.SearchPort()), "--info-port", strconv.Itoa(cam.InfoPort()),
		"--broadcast", "127.0.0.1", "--search-timeout", "2s")
	if len(args) > lead {
		full = append(full, args[lead:]...)
	}
	var out, errb bytes.Buffer
	code := run(context.Background(), full, env(map[string]string{"IWFCAM_PASSWORD": "8888"}), &out, &errb)
	return code, out.String(), errb.String()
}

// sdSent counts the received 0x0f records with the given sub.
func sdSent(cam *fakecam.Cam, class, sub uint32) int {
	n := 0
	for _, c := range cam.Received() {
		if c.Class == class && c.Sub == sub {
			n++
		}
	}
	return n
}

func TestSDStatusText(t *testing.T) {
	cam := newFake(t, fakecam.Config{SDRecording: true})
	code, out, errs := subcli(t, cam, "sdcard", "status", "--ip", "127.0.0.1")
	want := `card:         present, 30434 MiB total, 29315 MiB free, 1119 MiB used
recording:    yes
rec mode:     schedule
resolution:   640x480
clip length:  3 min
record audio: yes
loop:         yes
rec window:   00:00-00:00
`
	if code != 0 || out != want {
		t.Errorf("code %d err %q out:\n%s", code, errs, out)
	}
}

func TestSDStatusJSONAndNoCard(t *testing.T) {
	cam := newFake(t, fakecam.Config{NoCard: true})
	code, out, _ := subcli(t, cam, "sdcard", "status", "--ip", "127.0.0.1", "--json")
	var got sdStatus
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 {
		t.Fatalf("%v %q", err, out)
	}
	if got.CardPresent || got.TotalMiB != 0 || got.FreeMiB != 0 || got.RecMode != "schedule" || got.ClipMinutes != 3 || got.Width != 640 {
		t.Errorf("%+v", got)
	}
	_, text, _ := subcli(t, cam, "sdcard", "status", "--ip", "127.0.0.1")
	if !strings.HasPrefix(text, "card:         none\n") {
		t.Errorf("text %q", text)
	}
}

func TestSDListJSONAndText(t *testing.T) {
	cam := newFake(t, fakecam.Config{SDFragmentBytes: 300})
	code, out, errs := subcli(t, cam, "sdcard", "list", "--ip", "127.0.0.1", "--json")
	var got sdListOut
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 {
		t.Fatalf("%v code %d %q %q", err, code, out, errs)
	}
	if got.Count != 6 || got.Declared != 6 || got.Files[0].Name != "2026-12-09_08-20-13.avi" || got.Files[0].Start != "2026-12-09T08:20:14" ||
		got.Files[0].DurationSeconds != 180 || got.Files[0].SizeBytes != 45311 {
		t.Errorf("%+v", got)
	}
	code, out, _ = subcli(t, cam, "sdcard", "list", "--ip", "127.0.0.1")
	if code != 0 || !strings.Contains(out, "2026-12-09_08-35-15.avi") || !strings.Contains(out, "6 recording(s)") {
		t.Errorf("text:\n%s", out)
	}
}

func TestSDListEmptyCardIsNotAnError(t *testing.T) {
	cam := newFake(t, fakecam.Config{SDEmpty: true})
	code, out, _ := subcli(t, cam, "sdcard", "list", "--ip", "127.0.0.1", "--json", "--timeout", "700ms")
	if code != 0 || !strings.Contains(out, `"count":0`) || !strings.Contains(out, `"files":[]`) {
		t.Errorf("code %d %q", code, out)
	}
}

func TestSDFormatRefusedWithoutConfirmSendsNothing(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	code, _, errs := subcli(t, cam, "sdcard", "format", "--ip", "127.0.0.1", "--yes")
	if code != exitConfig || !strings.Contains(errs, "--confirm-erase") {
		t.Errorf("code %d %q", code, errs)
	}
	if len(cam.Received()) != 0 || cam.SDState().FormatCount != 0 {
		t.Errorf("packets were sent: %v", cam.Received())
	}
}

func TestSDFormatPromptDeclinedSendsNoFormat(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	old := confirmInput
	t.Cleanup(func() { confirmInput = old })
	confirmInput = strings.NewReader("yes\n") // "yes" is not the word
	code, out, errs := subcli(t, cam, "sdcard", "format", "--ip", "127.0.0.1", "--confirm-erase")
	if code != exitRuntime || !strings.Contains(errs, "aborted") || !strings.Contains(out, "Type ERASE") {
		t.Errorf("code %d out %q err %q", code, out, errs)
	}
	if cam.SDState().FormatCount != 0 {
		t.Error("format sent after a declined prompt")
	}
}

func TestSDFormatTypedConfirmationAndYes(t *testing.T) {
	old := confirmInput
	t.Cleanup(func() { confirmInput = old })
	cam := newFake(t, fakecam.Config{})
	confirmInput = strings.NewReader("ERASE\n")
	code, out, errs := subcli(t, cam, "sdcard", "format", "--ip", "127.0.0.1", "--confirm-erase", "--timeout", "5s")
	if code != 0 || !strings.Contains(out, "1119 MiB used of 30434 MiB") || !strings.Contains(out, "after:  0 MiB used") {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	if st := cam.SDState(); st.FormatCount != 2 || st.FreeMiB != st.SizeMiB || st.Files != 0 {
		t.Errorf("camera %+v", st)
	}
	cam2 := newFake(t, fakecam.Config{})
	code, out, _ = subcli(t, cam2, "sdcard", "format", "--ip", "127.0.0.1", "--confirm-erase", "--yes", "--json", "--timeout", "5s")
	var got sdFormatOut
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || !got.Verified || got.After.UsedMiB != 0 || got.Before.UsedMiB != 1119 {
		t.Errorf("code %d %v %+v", code, err, got)
	}
}

func TestSDFormatNoCardRefuses(t *testing.T) {
	cam := newFake(t, fakecam.Config{NoCard: true})
	code, _, errs := subcli(t, cam, "sdcard", "format", "--ip", "127.0.0.1", "--confirm-erase", "--yes")
	if code != exitConfig || !strings.Contains(errs, "no SD card") || cam.SDState().FormatCount != 0 {
		t.Errorf("code %d %q", code, errs)
	}
}

func TestSDFormatNotVerifiedExit3(t *testing.T) {
	cam := newFake(t, fakecam.Config{SDFormatDelay: time.Minute})
	code, _, errs := subcli(t, cam, "sdcard", "format", "--ip", "127.0.0.1", "--confirm-erase", "--yes", "--timeout", "700ms")
	if code != exitUnconfirmed || !strings.Contains(errs, "not confirmed") {
		t.Errorf("code %d %q", code, errs)
	}
}

func TestSDConfigWritesAndVerifies(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	code, out, errs := subcli(t, cam, "sdcard", "config", "--ip", "127.0.0.1", "--rec-mode", "event", "--record-audio", "off", "--clip-minutes", "5", "--json")
	var got sdConfigOut
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 {
		t.Fatalf("code %d %v %q %q", code, err, out, errs)
	}
	if !got.Acked || got.Confirmed == nil || !*got.Confirmed || got.Observed.RecMode != "event" || got.Observed.ClipMinutes != 5 || got.Observed.RecordAudio {
		t.Errorf("%+v", got)
	}
	if st := cam.SDState(); st.RecMode != 1 || st.RecLong != 5 || st.Voice || !st.Loop {
		t.Errorf("camera %+v", st)
	}
}

func TestSDConfigRevertExit3(t *testing.T) {
	cam := newFake(t, fakecam.Config{Revert: true})
	code, out, errs := subcli(t, cam, "sdcard", "config", "--ip", "127.0.0.1", "--loop", "off")
	if code != exitUnconfirmed || !strings.Contains(out, "NOT confirmed") || errs == "" {
		t.Errorf("code %d %q %q", code, out, errs)
	}
}

func TestSDConfigNoVerify(t *testing.T) {
	cam := newFake(t, fakecam.Config{Revert: true})
	code, out, _ := subcli(t, cam, "sdcard", "config", "--ip", "127.0.0.1", "--loop", "off", "--no-verify")
	if code != 0 || !strings.Contains(out, "not verified") {
		t.Errorf("code %d %q", code, out)
	}
}

func TestSDConfigValidatesBeforeConnecting(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	for _, args := range [][]string{
		{},
		{"--clip-minutes", "31"},
		{"--clip-minutes", "-2"},
		{"--clip-minutes", "0"},
		{"--clip-minutes", "0", "--loop", "off"},
		{"--rec-mode", "always"},
		{"--loop", "maybe"},
	} {
		code, _, errs := subcli(t, cam, append([]string{"sdcard", "config", "--ip", "127.0.0.1"}, args...)...)
		if code != exitConfig || errs == "" {
			t.Errorf("%v: code %d %q", args, code, errs)
		}
	}
	if len(cam.Received()) != 0 {
		t.Errorf("invalid input reached the camera: %v", cam.Received())
	}
}

func TestSDActionErrors(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	for _, args := range [][]string{{"sdcard"}, {"sdcard", "wipe", "--ip", "127.0.0.1"}, {"ir"}, {"ir", "x"}} {
		if code, _, _ := subcli(t, cam, args...); code != exitConfig {
			t.Errorf("%v: code %d", args, code)
		}
	}
}

func TestIRShow(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	code, out, _ := subcli(t, cam, "ir", "show", "--ip", "127.0.0.1")
	want := "night vision schedule: IR LED on 19:15-05:15\nmode:                  2\nslot words:            0x001fffff 0x00000000 0xffffe000\n"
	if code != 0 || out != want {
		t.Errorf("code %d\n%s", code, out)
	}
	_, out, _ = subcli(t, cam, "ir", "show", "--ip", "127.0.0.1", "--json")
	var got irOut
	if err := json.Unmarshal([]byte(out), &got); err != nil || !got.Enabled || *got.OnTime != "19:15" || *got.OffTime != "05:15" || got.SlotWords[2] != "0xffffe000" || got.Text != "19:15-05:15" {
		t.Errorf("%v %+v", err, got)
	}
	cam.SetIRSchedule(0, [3]uint32{})
	_, out, _ = subcli(t, cam, "ir", "show", "--ip", "127.0.0.1")
	if !strings.HasPrefix(out, "night vision schedule: off") {
		t.Errorf("%q", out)
	}
}

func TestIRSetAndDisable(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	code, out, errs := subcli(t, cam, "ir", "set", "--ip", "127.0.0.1", "--on", "21:30", "--off", "06:00", "--json")
	var got irSetOut
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || got.Confirmed == nil || !*got.Confirmed || got.Observed.Text != "21:30-06:00" {
		t.Fatalf("code %d %v %q %q", code, err, out, errs)
	}
	if st := cam.State(); st.IRMode != 2 || st.IRWords == [3]uint32{} {
		t.Errorf("camera %+v", st)
	}
	code, out, _ = subcli(t, cam, "ir", "set", "--ip", "127.0.0.1", "--disable")
	if code != 0 || !strings.HasPrefix(out, "night vision schedule: off") || cam.State().IRMode != 0 {
		t.Errorf("code %d %q", code, out)
	}
}

func TestIRSetValidationAndRevert(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	for _, args := range [][]string{
		{}, {"--on", "19:15"}, {"--on", "19:10", "--off", "05:15"}, {"--on", "19:15", "--off", "19:15"},
		{"--on", "25:00", "--off", "01:00"}, {"--disable", "--on", "19:15", "--off", "05:15"}, {"--on", "x", "--off", "01:00"},
	} {
		if code, _, errs := subcli(t, cam, append([]string{"ir", "set", "--ip", "127.0.0.1"}, args...)...); code != exitConfig || errs == "" {
			t.Errorf("%v: code %d %q", args, code, errs)
		}
	}
	if len(cam.Received()) != 0 {
		t.Errorf("invalid input reached the camera: %v", cam.Received())
	}
	rev := newFake(t, fakecam.Config{Revert: true})
	if code, _, _ := subcli(t, rev, "ir", "set", "--ip", "127.0.0.1", "--on", "20:00", "--off", "05:00"); code != exitUnconfirmed {
		t.Errorf("revert: code %d", code)
	}
	noack := newFake(t, fakecam.Config{NoAck: true})
	if code, _, _ := subcli(t, noack, "ir", "set", "--ip", "127.0.0.1", "--on", "20:00", "--off", "05:00", "--timeout", "600ms"); code != exitRuntime {
		t.Errorf("no ack: code %d", code)
	}
}

func TestSDListLostListOnUsedCardIsAnError(t *testing.T) {
	// The camera acknowledges the list request but never delivers the list, while the
	// card shows used space: that must not look like "0 recordings".
	cam := newFake(t, fakecam.Config{SDListNoData: true})
	code, _, errs := subcli(t, cam, "sdcard", "list", "--ip", "127.0.0.1", "--timeout", "900ms")
	if code != exitRuntime || errs == "" {
		t.Errorf("code %d %q", code, errs)
	}
}

func TestIREnableDisableKeepTheMask(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	code, out, errs := subcli(t, cam, "ir", "disable", "--ip", "127.0.0.1", "--json")
	var got irSetOut
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || got.Confirmed == nil || !*got.Confirmed {
		t.Fatalf("code %d %v %q %q", code, err, out, errs)
	}
	if st := cam.State(); st.IRMode != 0 || st.IRWords != [3]uint32{0x001FFFFF, 0, 0xFFFFE000} {
		t.Errorf("disable changed more than the mode: %+v", st)
	}
	code, out, _ = subcli(t, cam, "ir", "enable", "--ip", "127.0.0.1")
	if st := cam.State(); code != 0 || st.IRMode != 2 || st.IRWords != [3]uint32{0x001FFFFF, 0, 0xFFFFE000} || !strings.Contains(out, "19:15-05:15") {
		t.Errorf("code %d out %q state %+v", code, out, st)
	}
	if code, _, _ := subcli(t, cam, "ir", "enable", "--ip", "127.0.0.1", "--on", "10:00"); code != exitConfig {
		t.Errorf("enable with --on: code %d", code)
	}
}

func TestSDCaptureCommandsDumpRawDatagrams(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	const name = "2026-12-09_08-26-15.avi"
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"thumb", name}, "sub=8"},
		{[]string{"play", name}, "sub=5"},
		{[]string{"play", name, "--op", "pause", "--arg", "1"}, ""},
	} {
		dump := filepath.Join(t.TempDir(), "raw.bin")
		args := append([]string{"sdcard", tc.args[0], tc.args[1]}, "--ip", "127.0.0.1", "--seconds", "0.7", "--dump-raw", dump)
		args = append(args, tc.args[2:]...)
		code, out, errs := subcli(t, cam, args...)
		if tc.want == "" { // a control op without frames: nothing arrives, exit 1
			if code != exitRuntime {
				t.Errorf("%v: code %d", tc.args, code)
			}
			continue
		}
		raw, _ := os.ReadFile(dump)
		if code != 0 || !strings.Contains(out, tc.want) || len(raw) < 100 || string(raw[:4]) != "2TEG" {
			t.Errorf("%v: code %d out %q err %q dump %d bytes", tc.args, code, out, errs, len(raw))
		}
	}
	// The delete op and bad names never reach the camera; an unlisted name is refused.
	before := len(cam.Received())
	for _, args := range [][]string{
		{"sdcard", "play", name, "--op", "delete"},
		{"sdcard", "download", "../etc/passwd"},
		{"sdcard", "download", "2026-01-01_00-00-00.avi"},
		{"sdcard", "thumb"},
	} {
		if code, _, _ := subcli(t, cam, append(args, "--ip", "127.0.0.1")...); code != exitConfig {
			t.Errorf("%v: code %d", args, code)
		}
	}
	for _, c := range cam.Received()[before:] {
		if c.Class == 0x0f && (c.Sub == 3 || c.Sub == 6 || c.Sub == 8) {
			t.Errorf("a refused capture command reached the camera: %+v", c)
		}
	}
}

func TestSDDownloadWholeFile(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	const name = "2026-12-09_08-26-15.avi" // 44980 bytes: 50 full chunks and a partial last one
	dir := t.TempDir()
	out := filepath.Join(dir, "rec.avi")
	dump := filepath.Join(dir, "raw.bin")
	code, so, errs := subcli(t, cam, "sdcard", "download", name, "--ip", "127.0.0.1", "--out", out, "--dump-raw", dump)
	if code != 0 || !strings.Contains(so, "saved") {
		t.Fatalf("code %d out %q err %q", code, so, errs)
	}
	got, _ := os.ReadFile(out)
	if string(got) != string(fakecam.FakeFileBytes(name, 44980)) {
		t.Errorf("downloaded %d bytes differ from the camera's file", len(got))
	}
	if _, err := os.Stat(out + ".part"); err == nil {
		t.Error("the .part file was left behind")
	}
	if raw, _ := os.ReadFile(dump); len(raw) < 44980 {
		t.Errorf("raw dump has %d bytes", len(raw))
	}
	// An existing target is not overwritten without --force.
	if code, _, _ := subcli(t, cam, "sdcard", "download", name, "--ip", "127.0.0.1", "--out", out); code != exitConfig {
		t.Errorf("overwrite without --force: code %d", code)
	}
	if code, _, _ := subcli(t, cam, "sdcard", "download", name, "--ip", "127.0.0.1", "--out", out, "--force"); code != 0 {
		t.Errorf("--force: code %d", code)
	}
}

func TestSDDownloadFailsCleanly(t *testing.T) {
	for name, cfg := range map[string]fakecam.Config{
		"nothing delivered": {SDDownloadNoData: true},
		"a lost chunk":      {SDDownloadLose: true, SDDownloadLoseOffset: 896 * 3},
	} {
		cam := newFake(t, cfg)
		out := filepath.Join(t.TempDir(), "rec.avi")
		code, _, errs := subcli(t, cam, "sdcard", "download", "2026-12-09_08-26-15.avi", "--ip", "127.0.0.1", "--out", out, "--seconds", "6")
		if code != exitRuntime || errs == "" {
			t.Errorf("%s: code %d %q", name, code, errs)
		}
		for _, p := range []string{out, out + ".part"} {
			if _, err := os.Stat(p); err == nil {
				t.Errorf("%s: %s exists after a failed download", name, p)
			}
		}
	}
}

func TestSDConfigRecWindowAndStatus(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	code, out, errs := subcli(t, cam, "sdcard", "config", "--ip", "127.0.0.1", "--rec-start", "19:00", "--rec-end", "07:00", "--json")
	var got sdConfigOut
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || got.Confirmed == nil || !*got.Confirmed || got.Observed.RecWindow != "19:00-07:00" {
		t.Fatalf("code %d %v %q %q", code, err, out, errs)
	}
	st := cam.SDState()
	if st.Schedule[0] != st.Schedule[18] || st.Schedule[2] != st.Schedule[20] {
		t.Errorf("not the same on all days: %x", st.Schedule)
	}
	_, text, _ := subcli(t, cam, "sdcard", "status", "--ip", "127.0.0.1")
	if !strings.Contains(text, "rec window:   19:00-07:00") {
		t.Errorf("status:\n%s", text)
	}
	if code, _, _ := subcli(t, cam, "sdcard", "config", "--ip", "127.0.0.1", "--rec-start", "00:00", "--rec-end", "00:00"); code != 0 {
		t.Errorf("all day: code %d", code)
	}
	if _, text, _ = subcli(t, cam, "sdcard", "status", "--ip", "127.0.0.1"); !strings.Contains(text, "rec window:   00:00-00:00") {
		t.Errorf("status:\n%s", text)
	}
	before := sdSent(cam, 0x0f, 1)
	for _, args := range [][]string{{"--rec-start", "19:00"}, {"--rec-start", "19:10", "--rec-end", "07:00"}, {"--rec-start", "08:00", "--rec-end", "08:00"}, {"--rec-start", "x", "--rec-end", "07:00"}} {
		if code, _, _ := subcli(t, cam, append([]string{"sdcard", "config", "--ip", "127.0.0.1"}, args...)...); code != exitConfig {
			t.Errorf("%v: code %d", args, code)
		}
	}
	if sdSent(cam, 0x0f, 1) != before {
		t.Error("invalid input reached the camera")
	}
}

func TestRebootCommand(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	code, out, errs := subcli(t, cam, "reboot", "--ip", "127.0.0.1")
	if code != 0 || !strings.Contains(out, "reboot command sent") {
		t.Fatalf("code %d %q %q", code, out, errs)
	}
	if n := sdSent(cam, 0x50, 0); n != 2 {
		t.Errorf("%d reboot records, want 2", n)
	}
}

func TestSDListManyRecordingsAcrossFragments(t *testing.T) {
	files := make([]fakecam.SDFile, 74)
	for i := range files {
		start := uint32(1796804414 + 181*i)
		files[i] = fakecam.SDFile{Name: fmt.Sprintf("2026-12-09_%02d-%02d-00.avi", i/60+8, i%60), Start: start, End: start + 180, Size: 1000}
	}
	cam := newFake(t, fakecam.Config{SDFiles: files})
	code, out, errs := subcli(t, cam, "sdcard", "list", "--ip", "127.0.0.1", "--json")
	var got sdListOut
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || got.Count != 74 || got.Declared != 74 {
		t.Errorf("code %d %v count %d declared %d err %q", code, err, got.Count, got.Declared, errs)
	}
}

func TestSDPlayStreamsMJPEGToStdout(t *testing.T) {
	cam := newFake(t, fakecam.Config{SDPlayFrames: 8})
	code, out, errs := subcli(t, cam, "sdcard", "play", "2026-12-09_08-20-13.avi", "--ip", "127.0.0.1", "--output", "-", "--end-after", "500ms", "--seek", "10", "--speed", "2")
	if code != 0 || !strings.Contains(errs, "playback ended after 8 frames") {
		t.Fatalf("code %d err %q", code, errs)
	}
	if n := strings.Count(out, "\xff\xd8"); n < 8 || strings.Count(out, "\xff\xd9") < 8 {
		t.Errorf("%d JPEG frames on stdout, want 8", n)
	}
	ops := map[byte]int{}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		ops = map[byte]int{}
		for _, r := range cam.Received() {
			if r.Class == 0x0f && r.Sub == 3 && len(r.Payload) == 120 {
				ops[r.Payload[0]]++
			}
		}
		if ops[5] == 2 {
			break
		}
	}
	if ops[3] != 1 || ops[4] != 2 || ops[5] != 2 || ops[7] != 2 || ops[2] != 0 {
		t.Errorf("ops %v: want play 1, goto 2, stop 2, speed 2 and never delete", ops)
	}
}

func TestSDPlayNeedsAnOutputAndAKnownRecording(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	before := sdSent(cam, 0x0f, 3)
	for _, args := range [][]string{
		{"sdcard", "play", "2026-12-09_08-20-13.avi"},
		{"sdcard", "play", "2000-01-01_00-00-00.avi", "--output", "-"},
	} {
		if code, _, _ := subcli(t, cam, append(args, "--ip", "127.0.0.1")...); code != exitConfig {
			t.Errorf("%v: code %d", args, code)
		}
	}
	if sdSent(cam, 0x0f, 3) != before {
		t.Error("a refused play reached the camera")
	}
}

func TestSDDownloadIgnoresTheSmallListSize(t *testing.T) {
	const name = "2024-01-01_12-00-00.avi"
	cam := newFake(t, fakecam.Config{SDFiles: []fakecam.SDFile{{Name: name, Start: 1796804414, End: 1796804594, Size: 4321, DataSize: 120_000}}})
	out := filepath.Join(t.TempDir(), "clip.avi")
	code, so, errs := subcli(t, cam, "sdcard", "download", name, "--ip", "127.0.0.1", "--out", out)
	if code != 0 || !strings.Contains(so, "120000 bytes") {
		t.Fatalf("code %d out %q err %q", code, so, errs)
	}
	got, _ := os.ReadFile(out)
	if string(got) != string(fakecam.FakeFileBytes(name, 120_000)) {
		t.Errorf("downloaded %d bytes, want the whole 120000", len(got))
	}
}
