// This file implements the capture subcommands of "iwfcam-bridge sdcard":
//
//	sdcard download <name> [--out FILE] [--force] [--seconds N] [--dump-raw FILE]
//	sdcard thumb    <name> [--seconds N] [--dump-raw FILE]
//	sdcard play     <name> --output <rtsp-url | -> [--seek N] [--speed N] [--dump-raw FILE]
//	sdcard play     <name> --dump-raw FILE [--op play|goto|stop|pause|speed] [--arg N] [--seconds N]
//
// They are READ-ONLY towards the card. download fetches the whole recording
// (0x0f/6 requests answered by 0x0f/7 chunks, see internal/protocol/sddownload.go)
// into a temporary file next to the target, checks size and AVI header and renames
// it atomically; --dump-raw additionally records every datagram. thumb and play
// only RECORD what the camera sends (--dump-raw writes every received datagram
// unchanged, a summary of the record kinds is printed); the thumbnail request is
// not implemented by the camera tested. play with --output streams the recording as Motion-JPEG
// to an RTSP server (go2rtc) or to stdout (see internal/protocol/sdplay.go); play with only
// --dump-raw is the diagnostic capture. The recording name is checked against a
// fresh list first; the delete op of 0x0f/3 cannot be built.
//
// Exit codes: 0 something was received, 1 the camera delivered nothing (or no
// answer), 2 usage / unknown recording (nothing sent).
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"image/jpeg"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"iwfcam-bridge/internal/media"
	"iwfcam-bridge/internal/output"
	"iwfcam-bridge/internal/protocol"
)

// captureSummary is the JSON object of the capture commands.
type captureSummary struct {
	Action    string         `json:"action"`
	Name      string         `json:"name"`
	Seconds   float64        `json:"seconds"`
	Datagrams int            `json:"datagrams"`
	Bytes     int            `json:"bytes"`
	Records   map[string]int `json:"records"`
	DumpFile  string         `json:"dump_raw,omitempty"`
}

// captureArgs splits "<name> flags..." (the name is the first non-flag argument).
func captureArgs(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

// sdCaptureCmd runs download, thumb or play.
func sdCaptureCmd(ctx context.Context, action string, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	name, rest := captureArgs(args)
	var dump, opName, out, output string
	var seek, speed int64
	var endAfter time.Duration
	var force bool
	var seconds float64
	var arg uint
	var asJSON bool
	sc, code := parseSub("sdcard "+action, rest, lookup, stdout, stderr, true, func(fs *flag.FlagSet) {
		fs.StringVar(&dump, "dump-raw", "", "write every received datagram unchanged to this file")
		def := map[string]float64{"download": 0, "thumb": 8, "play": 10}[action]
		usage := "how long to capture, 1 to 600 seconds"
		if action == "download" {
			usage = "time limit of the whole download in seconds (0 = automatic, at most 3600)"
		}
		fs.Float64Var(&seconds, "seconds", def, usage)
		fs.BoolVar(&asJSON, "json", false, "print JSON")
		switch action {
		case "download":
			fs.StringVar(&out, "out", "", "output file (default: the recording name in the current directory)")
			fs.BoolVar(&force, "force", false, "overwrite an existing output file")
		case "play":
			fs.StringVar(&opName, "op", "play", "playback operation: play, goto, stop, pause or speed")
			fs.UintVar(&arg, "arg", 0, "capture mode: operation argument (play: start time, goto: position, pause: flag, speed: value)")
			fs.StringVar(&output, "output", "", "stream the recording to this RTSP URL, or '-' for Motion-JPEG on stdout")
			fs.Int64Var(&seek, "seek", -1, "streaming: jump to this position after the start (goto, unit not verified)")
			fs.DurationVar(&endAfter, "end-after", 4*time.Second, "streaming: the playback is over when no frame arrived for this long")
			fs.Int64Var(&speed, "speed", -1, "streaming: playback speed value (unit not verified)")
		}
	})
	if sc == nil {
		return code
	}
	if name == "" || !protocol.ValidRecordingName(name) {
		fmt.Fprintf(stderr, "iwfcam-bridge sdcard %s: give a recording name like 2024-01-01_12-00-00.avi first (see sdcard list)\n", action)
		return exitConfig
	}
	if action == "play" && output == "" && dump == "" {
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard play: give --output <rtsp-url | -> to stream (or --dump-raw FILE to only record)")
		return exitConfig
	}
	if action != "download" && (seconds <= 0 || seconds > 600) || seconds < 0 || seconds > 3600 {
		fmt.Fprintln(stderr, "iwfcam-bridge: --seconds is out of range (capture: 1 to 600, download: 0 to 3600)")
		return exitConfig
	}
	op := protocol.PlayStart
	if action == "play" {
		var err error
		if op, err = protocol.ParsePlayOp(opName); err != nil {
			fmt.Fprintln(stderr, "iwfcam-bridge sdcard play: --op:", err)
			return exitConfig
		}
	}
	var dumpFile *os.File
	if dump != "" {
		var err error
		if dumpFile, err = os.OpenFile(dump, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err != nil {
			fmt.Fprintln(stderr, "iwfcam-bridge: cannot create the dump file (it must not exist yet):", err)
			return exitConfig
		}
		defer dumpFile.Close()
	}
	conn, code := sc.openConn(ctx, stderr)
	if conn == nil {
		return code
	}
	defer conn.Close()

	list, err := conn.ListSDFiles(ctx, listWait)
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge: cannot read the recordings list to check the name:", err)
		return exitRuntime
	}
	index := -1
	for i, f := range list.Files {
		if f.Name == name {
			index = i
		}
	}
	if index < 0 {
		fmt.Fprintf(stderr, "iwfcam-bridge sdcard %s: %q is not on the card (nothing was sent)\n", action, name)
		return exitConfig
	}
	if action == "download" {
		if dumpFile != nil {
			conn.EnableCapture(dumpFile)
		}
		return sdDownload(ctx, conn, name, out, force, seconds, asJSON, stdout, stderr)
	}
	if action == "play" && output != "" {
		if dumpFile != nil {
			conn.EnableCapture(dumpFile)
		}
		return sdStream(ctx, conn, sc.log, name, output, seek, speed, endAfter, stdout, stderr)
	}
	var reqs [][]byte
	var gap time.Duration
	switch action {
	case "thumb":
		r, err := protocol.BuildSDThumb(conn.SessionID(), index)
		reqs = [][]byte{r}
		if err != nil {
			return captureBuildFailed(stderr, err)
		}
	case "play":
		r, err := protocol.BuildSDPlay(conn.SessionID(), op, uint32(arg), name)
		if err != nil {
			return captureBuildFailed(stderr, err)
		}
		reqs = [][]byte{r}
		if op != protocol.PlayStart { // control ops are sent twice, 100 ms apart
			reqs, gap = [][]byte{r, r}, 100*time.Millisecond
		}
	}
	if dumpFile != nil {
		conn.EnableCapture(dumpFile)
	} else {
		conn.EnableCapture(nil)
	}
	stats, err := conn.CaptureWindow(ctx, reqs, gap, time.Duration(seconds*float64(time.Second)))
	if action == "play" && op == protocol.PlayStart { // tidy up: stop the playback (op 5, twice)
		if stop, serr := protocol.BuildSDPlay(conn.SessionID(), protocol.PlayStop, 0, ""); serr == nil {
			_ = conn.Send(stop)
			time.Sleep(100 * time.Millisecond)
			_ = conn.Send(stop)
		}
	}
	sum := captureSummary{Action: action, Name: name, Seconds: seconds, Datagrams: stats.Datagrams, Bytes: stats.Bytes, Records: stats.Records, DumpFile: dump}
	printCapture(stdout, sum, asJSON)
	if err != nil {
		return exitRuntime
	}
	if !sawData(stats, action) {
		fmt.Fprintf(stderr, "iwfcam-bridge sdcard %s: the camera delivered no %s data in %.0f s (the reply format is not verified; see the dump)\n", action, action, seconds)
		return exitRuntime
	}
	return exitOK
}

// captureBuildFailed reports a request that could not be built.
func captureBuildFailed(stderr io.Writer, err error) int {
	fmt.Fprintln(stderr, "iwfcam-bridge:", err)
	return exitConfig
}

// sawData reports whether data of the action arrived: a control record of 0x0f sub 7
// (download), 8 (thumbnail) or 5 (playback), or any type 3 frame (the reply may be
// framed as reliable or media records, which are not decoded here).
func sawData(s protocol.CaptureStats, action string) bool {
	sub := map[string]string{"download": "sub=7", "thumb": "sub=8", "play": "sub=5"}[action]
	for k, n := range s.Records {
		if n > 0 && (strings.HasPrefix(k, "type=3") || strings.Contains(k, "class=0xf "+sub) && !strings.HasPrefix(k, "type=2")) {
			return true
		}
	}
	return false
}

// printCapture prints the summary as text or JSON.
func printCapture(w io.Writer, s captureSummary, asJSON bool) {
	if asJSON {
		_ = encodeJSON(w, s)
		return
	}
	fmt.Fprintf(w, "%s %s: %d datagrams, %d bytes in %.0f s\n", s.Action, s.Name, s.Datagrams, s.Bytes, s.Seconds)
	keys := make([]string, 0, len(s.Records))
	for k := range s.Records {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(w, "  %-40s x%d\n", k, s.Records[k])
	}
	if s.DumpFile != "" {
		fmt.Fprintf(w, "raw datagrams written to %s\n", s.DumpFile)
	}
}

// downloadSummary is the JSON object of "sdcard download".
type downloadSummary struct {
	Name    string  `json:"name"`
	Out     string  `json:"out"`
	Bytes   int64   `json:"bytes"`
	Seconds float64 `json:"seconds"`
}

// sdDownload fetches the recording into <out>.part, checks the size and the AVI header
// and renames it to out. Exit 0 done, 1 camera did not deliver / failed, 2 usage.
func sdDownload(ctx context.Context, conn *protocol.Conn, name string, out string, force bool, seconds float64, asJSON bool, stdout, stderr io.Writer) int {
	if out == "" {
		out = name
	}
	if _, err := os.Stat(out); err == nil && !force {
		fmt.Fprintf(stderr, "iwfcam-bridge sdcard download: %s exists (use --force to overwrite; nothing was sent)\n", out)
		return exitConfig
	}
	part := out + ".part"
	f, err := os.OpenFile(part, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard download: cannot create the temporary file:", err)
		return exitConfig
	}
	fail := func(code int, err error) int {
		f.Close()
		os.Remove(part) // never leave a partial file behind
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard download:", err)
		return code
	}
	started := time.Now()
	lastPct := -1
	progress := func(done, total int64) {
		if total <= 0 { // the length is not known (yet): report every 256 kB
			if int(done/(256<<10)) != lastPct {
				lastPct = int(done / (256 << 10))
				fmt.Fprintf(stderr, "%s: %d bytes\n", name, done)
			}
			return
		}
		if pct := int(done * 100 / total); pct/10 != lastPct/10 || done == total {
			lastPct = pct
			fmt.Fprintf(stderr, "%s: %d%% (%d of %d bytes)\n", name, pct, done, total)
		}
	}
	opts := protocol.DownloadOptions{Total: time.Duration(seconds * float64(time.Second))}
	written, err := conn.DownloadSDFile(ctx, name, f, progress, opts)
	if err != nil {
		return fail(exitRuntime, err)
	}
	head := make([]byte, 12)
	if _, err := f.ReadAt(head, 0); err != nil {
		return fail(exitRuntime, err)
	}
	if err := protocol.VerifyAVI(head); err != nil {
		return fail(exitRuntime, err)
	}
	// The Size of the recordings list is not the file length (it is far too small), so it is not checked.
	if st, err := f.Stat(); err != nil || st.Size() != written {
		return fail(exitRuntime, fmt.Errorf("size mismatch: the file has %d bytes, %d were received", st.Size(), written))
	}
	if err := f.Close(); err != nil {
		return fail(exitRuntime, err)
	}
	if err := os.Rename(part, out); err != nil {
		os.Remove(part)
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard download:", err)
		return exitRuntime
	}
	sum := downloadSummary{Name: name, Out: out, Bytes: written, Seconds: time.Since(started).Seconds()}
	if asJSON {
		_ = encodeJSON(stdout, sum)
	} else {
		fmt.Fprintf(stdout, "saved %s (%d bytes) in %.1f s\n", out, written, sum.Seconds)
	}
	return exitOK
}

// sdStream plays the recording and writes its JPEG frames to the output (an RTSP URL or "-" for
// Motion-JPEG on stdout) until the recording ends or the process is stopped. Exit 0 when frames were
// played, 1 when the camera delivered no playback stream, 2 for an output that cannot be opened.
func sdStream(ctx context.Context, conn *protocol.Conn, log *slog.Logger, name, target string, seek, speed int64, endAfter time.Duration, stdout, stderr io.Writer) int {
	var sink output.Sink
	var err error
	if target == "-" {
		sink = output.NewStdout(stdout)
	} else if sink, err = output.NewRTSP(output.RTSPOptions{URL: target, Logger: log}); err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard play: cannot open the output:", err)
		return exitConfig
	}
	defer sink.Close()
	opts := protocol.PlayOptions{EndAfter: endAfter}
	if seek >= 0 {
		v := uint32(seek)
		opts.Seek = &v
	}
	if speed >= 0 {
		v := uint32(speed)
		opts.Speed = &v
	}
	started := time.Now()
	frames := 0
	err = conn.PlaySDFile(ctx, name, opts, func(frame []byte, at time.Time) error {
		w, h := 640, 480
		if cfg, derr := jpeg.DecodeConfig(bytes.NewReader(frame)); derr == nil {
			w, h = cfg.Width, cfg.Height
		}
		frames++
		return sink.WriteVideo(media.Video{Codec: media.CodecMJPEG, Data: frame, PTS: at.Sub(started), Width: w, Height: h})
	})
	switch {
	case errors.Is(err, protocol.ErrPlaybackNoData):
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard play: the camera does not deliver a playback stream (not every firmware supports it)")
		return exitRuntime
	case err != nil:
		fmt.Fprintln(stderr, "iwfcam-bridge sdcard play:", err)
		return exitRuntime
	}
	fmt.Fprintf(stderr, "playback ended after %d frames\n", frames)
	return exitOK
}
