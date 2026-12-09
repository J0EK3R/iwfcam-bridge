// This file implements the capture subcommands of "iwfcam-bridge sdcard":
//
//	sdcard download <name> [--param N] [--seconds N] [--dump-raw FILE]
//	sdcard thumb    <name> [--seconds N] [--dump-raw FILE]
//	sdcard play     <name> [--op play|goto|stop|pause|speed] [--arg N] [--seconds N] [--dump-raw FILE]
//
// They are READ-ONLY towards the card and exist to RECORD what the camera sends
// for download (0x0f/6 -> 0x0f/7 chunks), thumbnail (0x0f/8) and playback
// (0x0f/3 -> 0x0f/5 frames). The reply formats are NOT verified on hardware, so
// nothing is reassembled or checked: --dump-raw writes every received datagram
// unchanged (type 3 frames not reassembled) for later analysis, and a summary of
// the record kinds seen is printed. The recording name is checked against a fresh
// list first; the delete op of 0x0f/3 cannot be built.
//
// Exit codes: 0 something was received, 1 the camera delivered nothing (or no
// answer), 2 usage / unknown recording (nothing sent).
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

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
	var dump, opName string
	var seconds float64
	var param, arg uint
	var asJSON bool
	sc, code := parseSub("sdcard "+action, rest, lookup, stdout, stderr, true, func(fs *flag.FlagSet) {
		fs.StringVar(&dump, "dump-raw", "", "write every received datagram unchanged to this file")
		def := map[string]float64{"download": 20, "thumb": 8, "play": 10}[action]
		fs.Float64Var(&seconds, "seconds", def, "how long to capture")
		fs.BoolVar(&asJSON, "json", false, "print JSON")
		switch action {
		case "download":
			fs.UintVar(&param, "param", 0, "download request parameter (start offset, meaning unverified)")
		case "play":
			fs.StringVar(&opName, "op", "play", "playback operation: play, goto, stop, pause or speed")
			fs.UintVar(&arg, "arg", 0, "operation argument (play: start time, goto: position, pause: flag, speed: value)")
		}
	})
	if sc == nil {
		return code
	}
	if name == "" || !protocol.ValidRecordingName(name) {
		fmt.Fprintf(stderr, "iwfcam-bridge sdcard %s: give a recording name like 2026-12-09_08-20-13.avi first (see sdcard list)\n", action)
		return exitConfig
	}
	if seconds <= 0 || seconds > 600 {
		fmt.Fprintln(stderr, "iwfcam-bridge: --seconds must be between 0 and 600")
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

	list, err := conn.ListSDFiles(ctx, 8*time.Second)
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
	var reqs [][]byte
	var gap time.Duration
	switch action {
	case "download":
		r, err := protocol.BuildSDDownload(conn.SessionID(), name, uint32(param))
		reqs = [][]byte{r}
		if err != nil {
			return captureBuildFailed(stderr, err)
		}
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
