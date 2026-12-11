// This file implements "iwfcam-bridge sdcard": the SD card of the camera.
//
//	sdcard status                     capacity, free space, recording state, record settings
//	sdcard list                       the recordings (name, start, end, duration, size)
//	sdcard format --confirm-erase     ERASE the card (typed confirmation or --yes)
//	sdcard config [--rec-mode ...]    change the record settings (read-modify-write, verified)
//
// status and list only read. format is destructive: it needs --confirm-erase AND
// either the typed word ERASE or --yes, refuses without a card, and verifies
// Free == Size afterwards. config writes the record settings; that write is
// derived from static analysis and has not been verified on real hardware
// (docs/sdcard.md): it re-reads the settings from the camera, changes only the
// named fields and reads the result back.
//
// Exit codes: 0 success, 1 no answer / not acknowledged / aborted, 2 usage,
// login or refused (nothing sent), 3 acknowledged but not confirmed by read-back.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"iwfcam-bridge/internal/protocol"
)

// sdStatus is the JSON / text view of the card and the record settings.
type sdStatus struct {
	CardPresent   bool   `json:"card_present"`
	TotalMiB      int    `json:"total_mib"`
	FreeMiB       int    `json:"free_mib"`
	UsedMiB       int    `json:"used_mib"`
	Recording     bool   `json:"recording"`
	RecMode       string `json:"rec_mode"` // off, event, schedule
	RecModeCode   uint32 `json:"rec_mode_code"`
	Width         int    `json:"width"`
	Height        int    `json:"height"`
	ClipMinutes   uint32 `json:"clip_minutes"`
	RecordAudio   bool   `json:"record_audio"`
	LoopRecording bool   `json:"loop_recording"`
	// RecWindow is the record schedule window when all 7 days are the same single window
	// ("00:00-00:00" = the whole day, continuous), else "varies".
	RecWindow string `json:"rec_window"`
}

// recModeNames maps the camera's mode numbers to the CLI words.
var recModeNames = []string{"off", "event", "schedule"}

// recModeName renders a mode number ("mode N" for unknown values).
func recModeName(m uint32) string {
	if int(m) < len(recModeNames) {
		return recModeNames[m]
	}
	return fmt.Sprintf("mode %d", m)
}

// newSDStatus converts a decoded config.
func newSDStatus(c protocol.SDConfig) sdStatus {
	return sdStatus{
		CardPresent: c.CardPresent(), TotalMiB: c.TotalMiB(), FreeMiB: c.FreeMiB(), UsedMiB: c.UsedMiB(),
		Recording: c.Recording(), RecMode: recModeName(c.RecMode), RecModeCode: c.RecMode,
		Width: int(c.Width), Height: int(c.Height), ClipMinutes: c.RecLong, RecordAudio: c.Voice, LoopRecording: c.Loop,
		RecWindow: recWindowText(c.Schedule),
	}
}

// recWindowText renders the record schedule: "HH:MM-HH:MM" (00:00-00:00 = all day) or "varies".
func recWindowText(s [7][3]uint32) string {
	if w, ok := protocol.RecWindow(s); ok {
		return w.Text()
	}
	return "varies"
}

// printSDStatus writes the aligned key: value report.
func printSDStatus(w io.Writer, s sdStatus) {
	yn := func(b bool) string { return map[bool]string{true: "yes", false: "no"}[b] }
	if s.CardPresent {
		fmt.Fprintf(w, "card:         present, %d MiB total, %d MiB free, %d MiB used\n", s.TotalMiB, s.FreeMiB, s.UsedMiB)
	} else {
		fmt.Fprintln(w, "card:         none")
	}
	fmt.Fprintf(w, "recording:    %s\n", yn(s.Recording))
	fmt.Fprintf(w, "rec mode:     %s\n", s.RecMode)
	fmt.Fprintf(w, "resolution:   %dx%d\n", s.Width, s.Height)
	fmt.Fprintf(w, "clip length:  %d min\n", s.ClipMinutes)
	fmt.Fprintf(w, "record audio: %s\n", yn(s.RecordAudio))
	fmt.Fprintf(w, "loop:         %s\n", yn(s.LoopRecording))
	fmt.Fprintf(w, "rec window:   %s\n", s.RecWindow)
}

// cmdSDCard dispatches "sdcard <status|list|format|config>".
func cmdSDCard(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard: missing action (status, list, format, config, download, thumb, play)")
		return exitConfig
	}
	switch args[0] {
	case "status":
		return sdStatusCmd(ctx, args[1:], lookup, stdout, stderr)
	case "list":
		return sdListCmd(ctx, args[1:], lookup, stdout, stderr)
	case "format":
		return sdFormatCmd(ctx, args[1:], lookup, stdout, stderr)
	case "config":
		return sdConfigCmd(ctx, args[1:], lookup, stdout, stderr)
	case "download", "thumb", "play":
		return sdCaptureCmd(ctx, args[0], args[1:], lookup, stdout, stderr)
	}
	fmt.Fprintf(stderr, "iwfcam-bridge sdcard: unknown action %q (status, list, format, config, download, thumb, play)\n", args[0])
	return exitConfig
}

// sdStatusCmd reads and prints the card status.
func sdStatusCmd(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	var asJSON bool
	var timeout time.Duration
	sc, code := parseSub("sdcard status", args, lookup, stdout, stderr, true, func(fs *flag.FlagSet) {
		fs.BoolVar(&asJSON, "json", false, "print JSON")
		fs.DurationVar(&timeout, "timeout", 4*time.Second, "how long to wait for the camera")
	})
	if sc == nil {
		return code
	}
	if timeout <= 0 {
		fmt.Fprintln(stderr, "iwfcam-bridge: --timeout must be greater than zero")
		return exitConfig
	}
	conn, code := sc.openConn(ctx, stderr)
	if conn == nil {
		return code
	}
	defer conn.Close()
	cfg, err := conn.ReadSDConfig(ctx, timeout)
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard status:", err)
		return exitRuntime
	}
	if asJSON {
		_ = encodeJSON(stdout, newSDStatus(cfg))
	} else {
		printSDStatus(stdout, newSDStatus(cfg))
	}
	return exitOK
}

// sdFileOut is the JSON / text view of one recording. start and end are the
// camera's local wall clock without a time zone.
type sdFileOut struct {
	Name            string `json:"name"`
	Start           string `json:"start"`
	End             string `json:"end"`
	DurationSeconds int    `json:"duration_seconds"`
	SizeBytes       uint32 `json:"size_bytes"`
}

// sdListOut is the JSON object of "sdcard list".
type sdListOut struct {
	Count    int         `json:"count"`
	Declared int         `json:"declared"`
	Files    []sdFileOut `json:"files"`
}

// newSDListOut converts the list.
func newSDListOut(l protocol.SDFileList) sdListOut {
	out := sdListOut{Count: len(l.Files), Declared: l.Declared, Files: []sdFileOut{}}
	for _, f := range l.Files {
		out.Files = append(out.Files, sdFileOut{Name: f.Name, Start: f.StartLocal(), End: f.EndLocal(), DurationSeconds: f.DurationSeconds(), SizeBytes: f.Size})
	}
	return out
}

// sdListCmd lists the recordings.
func sdListCmd(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	var asJSON bool
	var timeout time.Duration
	sc, code := parseSub("sdcard list", args, lookup, stdout, stderr, true, func(fs *flag.FlagSet) {
		fs.BoolVar(&asJSON, "json", false, "print JSON")
		fs.DurationVar(&timeout, "timeout", listWait, "longest time the list read may take (it gives up earlier when nothing arrives for 10 s)")
	})
	if sc == nil {
		return code
	}
	if timeout <= 0 {
		fmt.Fprintln(stderr, "iwfcam-bridge: --timeout must be greater than zero")
		return exitConfig
	}
	conn, code := sc.openConn(ctx, stderr)
	if conn == nil {
		return code
	}
	defer conn.Close()
	list, err := conn.ListSDFiles(ctx, timeout)
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard list:", err)
		return exitRuntime
	}
	out := newSDListOut(list)
	if asJSON {
		_ = encodeJSON(stdout, out)
		return exitOK
	}
	fmt.Fprintf(stdout, "%-26s %-20s %-20s %8s %12s\n", "NAME", "START", "END", "DURATION", "SIZE")
	for _, f := range out.Files {
		fmt.Fprintf(stdout, "%-26s %-20s %-20s %7ds %10d B\n", f.Name, f.Start, f.End, f.DurationSeconds, f.SizeBytes)
	}
	fmt.Fprintf(stdout, "%d recording(s) (camera local time)\n", out.Count)
	return exitOK
}

// listWait is the hard cap of a recordings list read: the camera repeats the whole set of fragments
// until it is acknowledged and about a third of them is lost in every repetition, so a card with
// hundreds of recordings needs a minute. The read ends earlier when no fragment arrives for 10 s.
const listWait = 120 * time.Second

// eraseWord is what the user has to type to confirm a format.
const eraseWord = "ERASE"

// askErase shows the card and asks for the word ERASE; anything else (also end
// of input) is a refusal.
func askErase(stdout io.Writer, s sdStatus) bool {
	fmt.Fprintf(stdout, "About to ERASE the SD card: %d MiB total, %d MiB used by recordings. All recordings will be lost.\n", s.TotalMiB, s.UsedMiB)
	fmt.Fprintf(stdout, "Type %s to continue: ", eraseWord)
	line, _ := bufio.NewReader(confirmInput).ReadString('\n')
	fmt.Fprintln(stdout)
	return strings.TrimSpace(line) == eraseWord
}

// sdFormatOut is the JSON object of "sdcard format".
type sdFormatOut struct {
	Before   sdStatus `json:"before"`
	After    sdStatus `json:"after"`
	Verified bool     `json:"verified"`
}

// sdFormatCmd erases the card. Nothing is sent without --confirm-erase and the
// typed confirmation (or --yes).
func sdFormatCmd(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	var asJSON, confirm, yes bool
	var timeout time.Duration
	sc, code := parseSub("sdcard format", args, lookup, stdout, stderr, true, func(fs *flag.FlagSet) {
		fs.BoolVar(&confirm, "confirm-erase", false, "required: acknowledge that the whole card is ERASED")
		fs.BoolVar(&yes, "yes", false, "do not ask to type "+eraseWord+" (for scripts)")
		fs.BoolVar(&asJSON, "json", false, "print JSON")
		fs.DurationVar(&timeout, "timeout", 15*time.Second, "how long to wait for the card to report all space free")
	})
	if sc == nil {
		return code
	}
	if !confirm {
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard format: refused, this ERASES the whole card; pass --confirm-erase to proceed (nothing was sent)")
		return exitConfig
	}
	if timeout <= 0 {
		fmt.Fprintln(stderr, "iwfcam-bridge: --timeout must be greater than zero")
		return exitConfig
	}
	conn, code := sc.openConn(ctx, stderr)
	if conn == nil {
		return code
	}
	defer conn.Close()
	// Show the card and ask before anything destructive is sent.
	cur, err := conn.ReadSDConfig(ctx, 4*time.Second)
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard format: the card status cannot be read, not formatting:", err)
		return exitRuntime
	}
	if !cur.CardPresent() {
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard format: no SD card present (nothing was sent)")
		return exitConfig
	}
	if !yes && !askErase(stdout, newSDStatus(cur)) {
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard format: aborted, nothing was sent")
		return exitRuntime
	}
	// "Verified" means: after the format was sent the card reports all space free
	// (free == size). On a card that was already empty that holds at once.
	before, after, err := conn.FormatSD(ctx, protocol.FormatOptions{ConfirmErase: true, PollTimeout: timeout})
	out := sdFormatOut{Before: newSDStatus(before), After: newSDStatus(after), Verified: err == nil}
	if asJSON {
		_ = encodeJSON(stdout, out)
	} else {
		fmt.Fprintf(stdout, "before: %d MiB used of %d MiB\nafter:  %d MiB used of %d MiB\n", out.Before.UsedMiB, out.Before.TotalMiB, out.After.UsedMiB, out.After.TotalMiB)
		if err == nil {
			fmt.Fprintln(stdout, "verified: the card reports all space free (also true at once for a card that was already empty)")
		}
	}
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, protocol.ErrFormatNotVerified):
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard format:", err)
		return exitUnconfirmed
	}
	fmt.Fprintln(stderr, "iwfcam-bridge sdcard format:", err)
	return exitRuntime
}

// sdConfigOut is the JSON object of "sdcard config".
type sdConfigOut struct {
	Requested map[string]any `json:"requested"`
	Acked     bool           `json:"acked"`
	Confirmed *bool          `json:"confirmed"` // nil with --no-verify or when not acknowledged
	Observed  *sdStatus      `json:"observed"`
}

// parseRecMode maps off|event|schedule to the camera's mode number.
func parseRecMode(s string) (uint32, error) {
	for i, n := range recModeNames {
		if s == n {
			return uint32(i), nil
		}
	}
	return 0, fmt.Errorf("%q is not off, event or schedule", s)
}

// buildSDMutation turns the flag values into a mutation plus a description of
// what was requested. Empty strings are "not given".
func buildSDMutation(mode, audio, loop string, clip *int, recStart, recEnd string) (protocol.SDMutation, map[string]any, error) {
	var m protocol.SDMutation
	req := map[string]any{}
	if mode != "" {
		v, err := parseRecMode(mode)
		if err != nil {
			return m, nil, fmt.Errorf("--rec-mode: %w", err)
		}
		m.RecMode, req["rec_mode"] = &v, mode
	}
	for _, f := range []struct {
		name, value, key string
		dst              **bool
	}{{"--record-audio", audio, "record_audio", &m.Voice}, {"--loop", loop, "loop_recording", &m.Loop}} {
		if f.value == "" {
			continue
		}
		v, err := parseOnOff(f.value)
		if err != nil {
			return m, nil, fmt.Errorf("%s: %w", f.name, err)
		}
		*f.dst, req[f.key] = &v, v
	}
	if clip != nil { // an explicit 0 is given and must reach Validate (range 1..30)
		if *clip < 0 {
			return m, nil, fmt.Errorf("--clip-minutes: %d is out of range", *clip)
		}
		v := uint32(*clip)
		m.ClipMinutes, req["clip_minutes"] = &v, *clip
	}
	if (recStart == "") != (recEnd == "") {
		return m, nil, errors.New("--rec-start and --rec-end must be given together")
	}
	if recStart != "" {
		on, err := parseClock(recStart)
		if err != nil {
			return m, nil, fmt.Errorf("--rec-start: %w", err)
		}
		off, err := parseClock(recEnd)
		if err != nil {
			return m, nil, fmt.Errorf("--rec-end: %w", err)
		}
		day, err := protocol.EncodeRecWindow(on, off) // 15 minute grid; 00:00-00:00 = all day
		if err != nil {
			return m, nil, err
		}
		sched := protocol.RecScheduleAllDays(day)
		m.Schedule, req["rec_window"] = &sched, clock(on)+"-"+clock(off)
	}
	if m.Empty() {
		return m, nil, errors.New("nothing to set: give at least one of --rec-mode, --record-audio, --loop, --clip-minutes, --rec-start/--rec-end")
	}
	if err := m.Validate(); err != nil {
		return m, nil, err
	}
	return m, req, nil
}

// sdConfigCmd changes the record settings (read-modify-write).
func sdConfigCmd(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	var mode, audio, loop, recStart, recEnd string
	var clip int
	var noVerify, asJSON bool
	var timeout time.Duration
	var fset *flag.FlagSet
	sc, code := parseSub("sdcard config", args, lookup, stdout, stderr, true, func(fs *flag.FlagSet) {
		fset = fs
		fs.StringVar(&mode, "rec-mode", "", "recording mode: off, event or schedule")
		fs.StringVar(&audio, "record-audio", "", "record audio: on or off")
		fs.StringVar(&loop, "loop", "", "overwrite the oldest recordings when full: on or off")
		fs.IntVar(&clip, "clip-minutes", 0, fmt.Sprintf("clip length in minutes (%d..%d)", protocol.MinClipMinutes, protocol.MaxClipMinutes))
		fs.StringVar(&recStart, "rec-start", "", "record schedule start HH:MM, the same for all 7 days (15 minute grid; with --rec-end 00:00 = all day)")
		fs.StringVar(&recEnd, "rec-end", "", "record schedule end HH:MM (earlier than the start = next morning)")
		fs.BoolVar(&noVerify, "no-verify", false, "do not compare the camera's answer with the request")
		fs.BoolVar(&asJSON, "json", false, "print JSON")
		fs.DurationVar(&timeout, "timeout", 3*time.Second, "how long to wait for the camera's answers")
	})
	if sc == nil {
		return code
	}
	if timeout <= 0 {
		fmt.Fprintln(stderr, "iwfcam-bridge: --timeout must be greater than zero")
		return exitConfig
	}
	var clipArg *int
	fset.Visit(func(f *flag.Flag) {
		if f.Name == "clip-minutes" {
			clipArg = &clip
		}
	})
	mut, req, err := buildSDMutation(mode, audio, loop, clipArg, recStart, recEnd)
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard config:", err)
		return exitConfig
	}
	conn, code := sc.openConn(ctx, stderr)
	if conn == nil {
		return code
	}
	defer conn.Close()
	set := conn.SetSDConfig
	if noVerify {
		set = conn.SetSDConfigNoVerify
	}
	got, err := set(ctx, mut, timeout)
	out := sdConfigOut{Requested: req, Acked: err == nil || errors.Is(err, protocol.ErrNotConfirmed)}
	if out.Acked {
		st := newSDStatus(got)
		out.Observed = &st
		if !noVerify {
			ok := err == nil
			out.Confirmed = &ok
		}
	}
	if asJSON {
		_ = encodeJSON(stdout, out)
	} else if out.Acked {
		fmt.Fprintf(stdout, "%s\n", describeSDConfig(out, noVerify))
	}
	return sdConfigExit(err, stderr)
}

// describeSDConfig is the one-line text result.
func describeSDConfig(o sdConfigOut, noVerify bool) string {
	switch {
	case noVerify:
		return "record settings: written (acknowledged, not verified)"
	case o.Confirmed != nil && *o.Confirmed:
		return "record settings: confirmed by read-back"
	}
	return "record settings: acknowledged, NOT confirmed (the camera reports other values)"
}

// sdConfigExit maps a write error to the exit code and prints it.
func sdConfigExit(err error, stderr io.Writer) int {
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, protocol.ErrNotConfirmed):
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard config:", err)
		return exitUnconfirmed
	case errors.Is(err, protocol.ErrBadValue), errors.Is(err, protocol.ErrNoCard):
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard config:", err)
		return exitConfig
	}
	fmt.Fprintf(stderr, "iwfcam-bridge sdcard config: not acknowledged, the state is unknown (%v)\n", err)
	return exitRuntime
}
