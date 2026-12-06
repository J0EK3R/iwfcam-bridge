// This file implements "iwfcam-bridge set": change camera settings through the
// allow-listed writes only (night vision, status LED, brightness, contrast,
// flip and mirror toggles). Each command is acknowledged by the camera and, where
// the state can be read back, verified. Toggles cannot be read back and are
// never resent.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"time"

	"iwfcam-bridge/internal/protocol"
)

// setResult is the outcome of one setting (the JSON "results" item).
type setResult struct {
	Setting   string `json:"setting"`
	Requested any    `json:"requested"` // value, or true for a toggle
	Acked     bool   `json:"acked"`
	Confirmed *bool  `json:"confirmed"` // nil: not checked (toggle or --no-verify)
	Observed  any    `json:"observed"`  // read-back value, nil when unknown
}

// request is one planned write with its read-back check.
type request struct {
	setting   string // JSON name
	cmd       protocol.Cmd
	requested any
	// verify reads the state back and returns the observed value and whether it
	// matches; nil for toggles.
	verify func(ctx context.Context, c *protocol.Conn, mark int, wait time.Duration) (observed any, ok bool, err error)
}

// parseOnOff accepts on/off/true/false/1/0.
func parseOnOff(s string) (bool, error) {
	switch s {
	case "on", "true", "1":
		return true, nil
	case "off", "false", "0":
		return false, nil
	}
	return false, fmt.Errorf("%q is not on or off", s)
}

// parsePercent accepts an integer 0..100.
func parsePercent(s string) (int, error) {
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 || v > 100 {
		return 0, fmt.Errorf("%q is not a number from 0 to 100", s)
	}
	return v, nil
}

// buildRequests turns the flag values into the ordered list of writes: night
// vision, led, brightness, contrast, flip, mirror. Unset values are "".
func buildRequests(night, led, brightness, contrast string, flip, mirror bool) ([]request, error) {
	var reqs []request
	if night != "" {
		on, err := parseOnOff(night)
		if err != nil {
			return nil, fmt.Errorf("--night-vision: %w", err)
		}
		reqs = append(reqs, request{"night_vision", protocol.NightVision(on), on, verifySettings(func(s protocol.Settings) (any, bool) { return s.NightVision, s.NightVision == on })})
	}
	if led != "" {
		on, err := parseOnOff(led)
		if err != nil {
			return nil, fmt.Errorf("--led: %w", err)
		}
		reqs = append(reqs, request{"status_led", protocol.StatusLED(on), on, verifySettings(func(s protocol.Settings) (any, bool) { return s.StatusLED, s.StatusLED == on })})
	}
	for _, p := range []struct {
		flagName, value, setting string
		build                    func(int) (protocol.Cmd, error)
		pick                     func(protocol.StreamParams) *int
	}{
		{"--brightness", brightness, "brightness", protocol.Brightness, func(sp protocol.StreamParams) *int { return sp.Brightness }},
		{"--contrast", contrast, "contrast", protocol.Contrast, func(sp protocol.StreamParams) *int { return sp.Contrast }},
	} {
		if p.value == "" {
			continue
		}
		v, err := parsePercent(p.value)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.flagName, err)
		}
		cmd, err := p.build(v)
		if err != nil {
			return nil, err
		}
		reqs = append(reqs, request{p.setting, cmd, v, verifyParams(v, p.pick)})
	}
	if flip {
		reqs = append(reqs, request{"flip", protocol.ToggleFlip(), true, nil})
	}
	if mirror {
		reqs = append(reqs, request{"mirror", protocol.ToggleMirror(), true, nil})
	}
	if len(reqs) == 0 {
		return nil, errors.New("nothing to set: give at least one of --night-vision, --led, --brightness, --contrast, --toggle-flip, --toggle-mirror")
	}
	return reqs, nil
}

// readBackWait is how long a read-back request waits for its answer (a busy
// camera can need more than a second).
const readBackWait = 2500 * time.Millisecond

// settleDelay is the pause before the state is read a second time after a
// mismatch (the camera may need a moment to apply a value).
const settleDelay = 300 * time.Millisecond

// verifySettings checks night vision / status LED: wait for the pushed 0x13/1
// record, else read it once; a mismatch is re-read once before it is reported.
func verifySettings(check func(protocol.Settings) (any, bool)) func(context.Context, *protocol.Conn, int, time.Duration) (any, bool, error) {
	return func(ctx context.Context, c *protocol.Conn, mark int, _ time.Duration) (any, bool, error) {
		rec, err := c.WaitFor(ctx, protocol.ReadSettings, mark, 1500*time.Millisecond)
		if err != nil { // no push: ask for the settings once
			if rec, err = c.Read(ctx, protocol.ReadSettings, readBackWait); err != nil {
				return nil, false, err
			}
		}
		var obs any
		for attempt := 0; attempt < 2; attempt++ {
			s, perr := protocol.ParseSettings(rec.Payload)
			if perr != nil {
				return nil, false, perr
			}
			var ok bool
			if obs, ok = check(s); ok {
				return obs, true, nil
			}
			if attempt == 0 { // re-read once: the camera may need a moment
				sleep(ctx, settleDelay)
				if rec, err = c.Read(ctx, protocol.ReadSettings, readBackWait); err != nil {
					return obs, false, err
				}
			}
		}
		return obs, false, nil
	}
}

// verifyParams checks brightness / contrast with a stream parameter read.
func verifyParams(want int, pick func(protocol.StreamParams) *int) func(context.Context, *protocol.Conn, int, time.Duration) (any, bool, error) {
	return func(ctx context.Context, c *protocol.Conn, _ int, _ time.Duration) (any, bool, error) {
		var obs any
		for attempt := 0; attempt < 2; attempt++ {
			if attempt > 0 {
				sleep(ctx, settleDelay)
			}
			rec, err := c.Read(ctx, protocol.ReadStreamParams, readBackWait)
			if err != nil {
				return obs, false, err
			}
			sp, err := protocol.ParseStreamParams(rec.Payload)
			if err != nil {
				return nil, false, err
			}
			if v := pick(sp); v != nil {
				obs = *v
				if *v == want {
					return obs, true, nil
				}
			}
		}
		return obs, false, nil
	}
}

// sleep waits for d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// cmdSet runs the set subcommand. Exit codes: 0 all done (and confirmed where
// readable), 1 a command was not acknowledged or the connection failed, 2 usage
// or login error (nothing sent), 3 acknowledged but not confirmed.
func cmdSet(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	var (
		night, led, brightness, contrast string
		flip, mirror, noVerify, asJSON   bool
		timeout                          time.Duration
	)
	var reqs []request
	var reqErr error
	sc, code := parseSub("set", args, lookup, stdout, stderr, true, func(fs *flag.FlagSet) {
		fs.StringVar(&night, "night-vision", "", "night vision (IR LED): on or off")
		fs.StringVar(&led, "led", "", "status LED: on or off")
		fs.StringVar(&brightness, "brightness", "", "brightness 0..100")
		fs.StringVar(&contrast, "contrast", "", "contrast 0..100")
		fs.BoolVar(&flip, "toggle-flip", false, "TOGGLE the vertical flip (the state cannot be read back)")
		fs.BoolVar(&mirror, "toggle-mirror", false, "TOGGLE the horizontal mirror (the state cannot be read back)")
		fs.DurationVar(&timeout, "timeout", 3*time.Second, "how long to wait for the acknowledgement of each command")
		fs.BoolVar(&noVerify, "no-verify", false, "do not read the state back")
		fs.BoolVar(&asJSON, "json", false, "print JSON")
	})
	if sc == nil {
		return code
	}
	if timeout <= 0 {
		fmt.Fprintln(stderr, "iwfcam-bridge: --timeout must be greater than zero")
		return exitConfig
	}
	if reqs, reqErr = buildRequests(night, led, brightness, contrast, flip, mirror); reqErr != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge set:", reqErr)
		return exitConfig
	}
	conn, code := sc.openConn(ctx, stderr)
	if conn == nil {
		return code
	}
	defer conn.Close()

	results, code := applyRequests(ctx, conn, reqs, timeout, !noVerify, stderr)
	if asJSON {
		_ = encodeJSON(stdout, map[string]any{"results": results})
	} else {
		for _, r := range results {
			fmt.Fprintln(stdout, describeResult(r))
		}
	}
	return code
}

// applyRequests sends the writes in order, each exactly once (idempotent ones
// are resent once by Conn when no acknowledgement arrives). It stops at the
// first command that is not acknowledged.
func applyRequests(ctx context.Context, conn *protocol.Conn, reqs []request, timeout time.Duration, verify bool, stderr io.Writer) ([]setResult, int) {
	code := exitOK
	var results []setResult
	for _, rq := range reqs {
		res, err := conn.Write(ctx, rq.cmd, timeout)
		r := setResult{Setting: rq.setting, Requested: rq.requested, Acked: res.Acked}
		if err != nil {
			fmt.Fprintf(stderr, "iwfcam-bridge: %s: not acknowledged, the state is unknown (%v)\n", rq.cmd.Name, err)
			return append(results, r), exitRuntime
		}
		if verify && rq.verify != nil {
			obs, ok, verr := rq.verify(ctx, conn, res.Mark, timeout)
			r.Observed, r.Confirmed = obs, &ok
			if !ok {
				code = exitUnconfirmed
				if verr != nil {
					fmt.Fprintf(stderr, "iwfcam-bridge: %s: read-back failed: %v\n", rq.cmd.Name, verr)
				}
			}
		}
		results = append(results, r)
	}
	return results, code
}

// describeResult formats one result line, e.g. "night vision: on (confirmed)".
func describeResult(r setResult) string {
	name := map[string]string{"night_vision": "night vision", "status_led": "status led"}[r.Setting]
	if name == "" {
		name = r.Setting
	}
	val := fmt.Sprint(r.Requested)
	if b, ok := r.Requested.(bool); ok && r.Setting != "flip" && r.Setting != "mirror" {
		val = map[bool]string{true: "on", false: "off"}[b]
	}
	switch {
	case !r.Acked:
		return fmt.Sprintf("%s: %s (not acknowledged, state unknown)", name, val)
	case r.Setting == "flip" || r.Setting == "mirror":
		return fmt.Sprintf("%s: toggled (acknowledged, state not readable)", name)
	case r.Confirmed == nil:
		return fmt.Sprintf("%s: %s (acknowledged, not verified)", name, val)
	case *r.Confirmed:
		return fmt.Sprintf("%s: %s (confirmed)", name, val)
	}
	return fmt.Sprintf("%s: %s (acknowledged, NOT confirmed: camera reports %v)", name, val, r.Observed)
}
