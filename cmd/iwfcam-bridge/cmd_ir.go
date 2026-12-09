// This file implements "iwfcam-bridge ir": the weekly night-vision (IR LED)
// schedule.
//
//	ir show                            print the schedule
//	ir set --on HH:MM --off HH:MM      switch the IR LED on in that daily window
//	ir set --disable                   clear the schedule (mode 0, empty mask)
//	ir enable                          switch the schedule on (mode 2), mask unchanged
//	ir disable                         switch the schedule off (mode 0), mask unchanged
//
// show only reads. set writes the schedule; that write is derived from static
// analysis and has not been verified on real hardware (docs/sdcard.md): it
// re-reads the settings record from the camera, changes only the schedule fields
// and reads the result back. Times are on a 15 minute grid.
//
// Exit codes as for "set": 0 success, 1 not acknowledged, 2 usage or login
// error (nothing sent), 3 acknowledged but not confirmed by read-back.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"iwfcam-bridge/internal/protocol"
)

// irWindowOut is one ON window as clock times.
type irWindowOut struct {
	On  string `json:"on"`
	Off string `json:"off"`
}

// irOut is the JSON object of "ir show" and of the observed state of "ir set".
type irOut struct {
	Enabled   bool          `json:"enabled"`
	Mode      uint32        `json:"mode"`
	Text      string        `json:"text"` // e.g. 19:15-05:15 or off
	OnTime    *string       `json:"on_time"`
	OffTime   *string       `json:"off_time"`
	Windows   []irWindowOut `json:"windows"`
	SlotWords []string      `json:"slot_words"`
}

// clock renders minutes of the day as HH:MM.
func clock(m int) string { return fmt.Sprintf("%02d:%02d", m/60, m%60) }

// newIROut converts a decoded schedule.
func newIROut(s protocol.IRSchedule) irOut {
	o := irOut{Enabled: s.Enabled(), Mode: s.Mode, Text: s.Text(), Windows: []irWindowOut{}}
	for _, w := range s.Words {
		o.SlotWords = append(o.SlotWords, fmt.Sprintf("0x%08x", w))
	}
	for _, w := range s.Windows() {
		o.Windows = append(o.Windows, irWindowOut{On: clock(w.OnMin), Off: clock(w.OffMin)})
	}
	if o.Enabled && len(o.Windows) == 1 {
		on, off := o.Windows[0].On, o.Windows[0].Off
		o.OnTime, o.OffTime = &on, &off
	}
	return o
}

// cmdIR dispatches "ir <show|set>".
func cmdIR(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "iwfcam-bridge ir: missing action (show, set, enable, disable)")
		return exitConfig
	}
	switch args[0] {
	case "show":
		return irShowCmd(ctx, args[1:], lookup, stdout, stderr)
	case "set":
		return irSetCmd(ctx, args[1:], lookup, stdout, stderr)
	case "enable":
		return irSetCmd(ctx, args[1:], lookup, stdout, stderr, protocol.IREnable())
	case "disable":
		return irSetCmd(ctx, args[1:], lookup, stdout, stderr, protocol.IRSwitchOff())
	}
	fmt.Fprintf(stderr, "iwfcam-bridge ir: unknown action %q (show, set, enable, disable)\n", args[0])
	return exitConfig
}

// printIR writes the human readable schedule.
func printIR(w io.Writer, o irOut) {
	if !o.Enabled || len(o.Windows) == 0 {
		fmt.Fprintln(w, "night vision schedule: off")
	} else {
		fmt.Fprintf(w, "night vision schedule: IR LED on %s\n", o.Text)
	}
	fmt.Fprintf(w, "mode:                  %d\n", o.Mode)
	fmt.Fprintf(w, "slot words:            %s\n", strings.Join(o.SlotWords, " "))
}

// irShowCmd reads and prints the schedule.
func irShowCmd(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	var asJSON bool
	var timeout time.Duration
	sc, code := parseSub("ir show", args, lookup, stdout, stderr, true, func(fs *flag.FlagSet) {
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
	s, err := conn.ReadIRSchedule(ctx, timeout)
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge ir show:", err)
		return exitRuntime
	}
	if asJSON {
		_ = encodeJSON(stdout, newIROut(s))
	} else {
		printIR(stdout, newIROut(s))
	}
	return exitOK
}

// parseClock parses HH:MM (00:00..23:59) into minutes of the day.
func parseClock(s string) (int, error) {
	h, m, ok := strings.Cut(s, ":")
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if !ok || err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, fmt.Errorf("%q is not a time HH:MM", s)
	}
	return hh*60 + mm, nil
}

// irSetOut is the JSON object of "ir set".
type irSetOut struct {
	Requested map[string]any `json:"requested"`
	Acked     bool           `json:"acked"`
	Confirmed *bool          `json:"confirmed"`
	Observed  *irOut         `json:"observed"`
}

// buildIRChange validates the flags before anything is sent.
func buildIRChange(on, off string, disable bool) (protocol.IRChange, map[string]any, error) {
	switch {
	case disable && (on != "" || off != ""):
		return protocol.IRChange{}, nil, errors.New("--disable cannot be combined with --on / --off")
	case disable:
		return protocol.IRChange{Disable: true}, map[string]any{"enabled": false}, nil
	case on == "" || off == "":
		return protocol.IRChange{}, nil, errors.New("give --on HH:MM and --off HH:MM, or --disable")
	}
	onMin, err := parseClock(on)
	if err != nil {
		return protocol.IRChange{}, nil, fmt.Errorf("--on: %w", err)
	}
	offMin, err := parseClock(off)
	if err != nil {
		return protocol.IRChange{}, nil, fmt.Errorf("--off: %w", err)
	}
	if _, err := protocol.EncodeIRWindow(onMin, offMin); err != nil { // 15 minute grid, on != off
		return protocol.IRChange{}, nil, err
	}
	return protocol.IRChange{OnMin: onMin, OffMin: offMin}, map[string]any{"enabled": true, "on": clock(onMin), "off": clock(offMin)}, nil
}

// irSetCmd writes the schedule.
func irSetCmd(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer, fixed ...protocol.IRChange) int {
	var on, off string
	var disable, noVerify, asJSON bool
	var timeout time.Duration
	sc, code := parseSub("ir set", args, lookup, stdout, stderr, true, func(fs *flag.FlagSet) {
		fs.StringVar(&on, "on", "", "IR LED on time HH:MM (15 minute grid)")
		fs.StringVar(&off, "off", "", "IR LED off time HH:MM (15 minute grid); earlier than --on = next morning")
		fs.BoolVar(&disable, "disable", false, "clear the schedule")
		fs.BoolVar(&noVerify, "no-verify", false, "do not read the schedule back")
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
	var ch protocol.IRChange
	var req map[string]any
	var err error
	if len(fixed) > 0 { // "ir enable" / "ir disable": only the mode, no window flags apply
		ch, req = fixed[0], map[string]any{"enabled": fixed[0].Mode == protocol.IRModeActive}
		if on != "" || off != "" || disable {
			err = errors.New("enable and disable take no --on, --off or --disable")
		}
	} else {
		ch, req, err = buildIRChange(on, off, disable)
	}
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge ir set:", err)
		return exitConfig
	}
	conn, code := sc.openConn(ctx, stderr)
	if conn == nil {
		return code
	}
	defer conn.Close()
	set := conn.SetIRSchedule
	if noVerify {
		set = conn.SetIRScheduleNoVerify
	}
	got, err := set(ctx, ch, timeout)
	out := irSetOut{Requested: req, Acked: err == nil || errors.Is(err, protocol.ErrNotConfirmed)}
	if out.Acked {
		o := newIROut(got)
		out.Observed = &o
		if !noVerify {
			ok := err == nil
			out.Confirmed = &ok
		}
	}
	if asJSON {
		_ = encodeJSON(stdout, out)
	} else if out.Acked {
		printIR(stdout, *out.Observed)
	}
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, protocol.ErrNotConfirmed):
		fmt.Fprintln(stderr, "iwfcam-bridge ir set:", err)
		return exitUnconfirmed
	case errors.Is(err, protocol.ErrBadValue):
		fmt.Fprintln(stderr, "iwfcam-bridge ir set:", err)
		return exitConfig
	}
	fmt.Fprintf(stderr, "iwfcam-bridge ir set: not acknowledged, the state is unknown (%v)\n", err)
	return exitRuntime
}
