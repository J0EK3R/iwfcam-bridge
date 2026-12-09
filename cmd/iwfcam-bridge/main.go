// Command iwfcam-bridge connects to an iWFCam camera over the LAN (UDP, no
// vendor servers) and publishes its video and audio to go2rtc: go2rtc starts
// the program with an exec: source and passes its RTSP URL as {output}.
//
// Subcommands: search, info, set, ota, fw, sdcard and ir (see docs/cli.md); without a subcommand the
// program streams as before.
//
// Exit codes: 0 clean stop / success, 1 runtime error, 2 configuration or login
// error, 3 (set, sdcard, ir) acknowledged but not confirmed by read-back.
// Logs go to stderr; stdout carries media only in "--output -" mode and the
// results of the subcommands.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"

	"iwfcam-bridge/internal/bridge"
	"iwfcam-bridge/internal/output"
	"iwfcam-bridge/internal/protocol"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// Process exit codes.
const (
	exitOK          = 0
	exitRuntime     = 1
	exitConfig      = 2
	exitUnconfirmed = 3 // set: acknowledged, but the read-back differs
)

func main() {
	// SIGPIPE must not kill us silently: a closed stdout has to surface as a
	// write error so that the camera session is closed properly.
	ignoreSIGPIPE()
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals...)
	code := run(ctx, os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run is main without process globals: it returns the exit code.
func run(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return runSubcommand(ctx, args[0], args[1:], lookup, stdout, stderr)
	}
	cfg, err := parseConfig(args, lookup, stderr)
	if err != nil {
		if !errors.Is(err, errUsage) { // flag already printed its own message
			fmt.Fprintln(stderr, "iwfcam-bridge:", err)
		}
		return exitConfig
	}
	if cfg.ShowVersion {
		fmt.Fprintln(stdout, "iwfcam-bridge", version)
		return exitOK
	}
	if err := cfg.resolvePassword(os.ReadFile); err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge:", err)
		return exitConfig
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	log.Info("starting", "version", version, "ip", cfg.IP, "output_mode", outputMode(cfg.Output), "audio", cfg.Audio)
	if !cfg.PasswordSet {
		log.Info("no password configured, trying the camera default 8888 first, then the empty password")
	}
	if cfg.PasswordFromFlag {
		log.Warn("password given on the command line is visible in the process list; prefer IWFCAM_PASSWORD")
	}

	sink, err := newSink(cfg, stdout, log)
	if err != nil {
		log.Error("cannot open output", "err", err)
		return exitRuntime
	}
	defer sink.Close()

	err = bridge.Run(ctx, bridge.Config{Session: sessionConfig(cfg), Sink: sink, Logger: log})
	switch {
	case err == nil:
		log.Info("stopped")
		return exitOK
	case errors.Is(err, bridge.ErrTooManyAuthFailures), errors.Is(err, protocol.ErrPasswordTooLong):
		log.Error("login failed", "err", err)
		return exitConfig
	default:
		log.Error("fatal", "err", err)
		return exitRuntime
	}
}

// outputMode names the output kind for the start-up log line.
func outputMode(o string) string {
	if o == "-" {
		return "stdout-mjpeg"
	}
	return "rtsp"
}

// newSink opens the output selected by --output.
func newSink(cfg Config, stdout io.Writer, log *slog.Logger) (output.Sink, error) {
	if cfg.Output == "-" {
		return output.NewStdout(stdout), nil
	}
	return output.NewRTSP(output.RTSPOptions{URL: cfg.Output, Audio: cfg.Audio, Logger: log})
}

// sessionConfig maps the command line settings of the stream mode to the protocol session.
func sessionConfig(cfg Config) protocol.Config {
	pc := cfg.protocolConfig()
	pc.Audio, pc.NoTimeSync, pc.NAK = cfg.Audio, cfg.NoTimeSync, cfg.NAK
	pc.Heartbeat, pc.Silence = cfg.Heartbeat, cfg.Silence
	return pc
}
