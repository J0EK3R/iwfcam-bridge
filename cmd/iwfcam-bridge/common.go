// This file holds what the subcommands search, info, set and ota share:
// dispatch, the common flag set, password resolution, the protocol
// configuration and opening a Conn with the exit code mapping of login errors.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"iwfcam-bridge/internal/protocol"
)

// runSubcommand dispatches "search", "info", "set", "ota", "fw", "sdcard", "ir", "reboot" and the explicit
// "stream" alias; any other word is a usage error.
func runSubcommand(ctx context.Context, name string, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	switch name {
	case "search":
		return cmdSearch(ctx, args, lookup, stdout, stderr)
	case "info":
		return cmdInfo(ctx, args, lookup, stdout, stderr)
	case "set":
		return cmdSet(ctx, args, lookup, stdout, stderr)
	case "ota":
		return cmdOTA(ctx, args, lookup, stdout, stderr)
	case "fw":
		return cmdFW(ctx, args, lookup, stdout, stderr)
	case "sdcard":
		return cmdSDCard(ctx, args, lookup, stdout, stderr)
	case "ir":
		return cmdIR(ctx, args, lookup, stdout, stderr)
	case "reboot":
		return cmdReboot(ctx, args, lookup, stdout, stderr)
	case "stream":
		return run(ctx, args, lookup, stdout, stderr)
	}
	fmt.Fprintf(stderr, "iwfcam-bridge: unknown command %q (commands: search, info, set, ota, fw, sdcard, ir, reboot; or flags for the stream mode)\n", name)
	return exitConfig
}

// protocolConfig maps the common settings to a protocol session configuration.
func (c *Common) protocolConfig() protocol.Config {
	// Without any configured password try the factory default, then the empty one.
	var candidates []string
	if !c.PasswordSet {
		candidates = []string{protocol.DefaultCameraPassword, ""}
	}
	return protocol.Config{
		IP: c.IP, Host: c.Host, UID: c.UID, Password: c.Password, Passwords: candidates,
		PlainOnly: c.PlainPassword, SearchPort: c.SearchPort, InfoPort: c.InfoPort, Broadcast: c.Broadcast,
		SearchTimeout: c.SearchTimeout,
	}
}

// subcommand is a parsed subcommand invocation.
type subcommand struct {
	common Common
	log    *slog.Logger
}

// parseSub parses the flags of a subcommand: the common flags plus those added
// by extra. Flag errors and usage go to stderr and yield exit code 2. When
// needTarget is set a camera (--ip or --uid) must be selected.
func parseSub(name string, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer, needTarget bool, extra func(fs *flag.FlagSet)) (*subcommand, int) {
	var sc subcommand
	fs := flag.NewFlagSet("iwfcam-bridge "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	raw := addCommonFlags(fs, lookup, &sc.common)
	extra(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, exitOK
		}
		return nil, exitConfig
	}
	if err := finishCommon(fs, lookup, &sc.common, raw); err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge:", err)
		return nil, exitConfig
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "iwfcam-bridge %s: unexpected argument %q\n", name, fs.Arg(0))
		return nil, exitConfig
	}
	if needTarget && !sc.common.hasTarget() {
		fmt.Fprintf(stderr, "iwfcam-bridge %s: --ip (address or host name) or --uid is required\n", name)
		return nil, exitConfig
	}
	if err := sc.common.resolvePassword(os.ReadFile); err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge:", err)
		return nil, exitConfig
	}
	sc.log = slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: sc.common.LogLevel}))
	return &sc, exitOK
}

// openConn logs in and maps failures to an exit code: a rejected or too long
// password is a configuration error (2), everything else a runtime error (1).
func (sc *subcommand) openConn(ctx context.Context, stderr io.Writer) (*protocol.Conn, int) {
	cfg := sc.common.protocolConfig()
	cfg.Logger = sc.log
	conn, err := protocol.Open(ctx, cfg)
	switch {
	case err == nil:
		return conn, exitOK
	case errors.Is(err, protocol.ErrAuth), errors.Is(err, protocol.ErrPasswordTooLong):
		fmt.Fprintln(stderr, "iwfcam-bridge: login failed:", err)
		return nil, exitConfig
	default:
		fmt.Fprintln(stderr, "iwfcam-bridge:", err)
		return nil, exitRuntime
	}
}

// encodeJSON writes v as one JSON line; '&' and '<' stay readable (the output
// is for people and scripts, not for HTML).
func encodeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
