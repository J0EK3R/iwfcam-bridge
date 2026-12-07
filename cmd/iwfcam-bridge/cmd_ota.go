// This file implements "iwfcam-bridge ota": trigger an OTA firmware update by
// serving a locally configured firmware file over HTTP on the LAN and sending
// the camera the 0x1a/3 control command with that download URL. See
// docs/ota.md: this was reconstructed from static firmware analysis and is
// verified in this repository against the fakecam simulator ONLY. Sending it
// to real hardware is unvalidated and brick-risky; there is no safety net
// beyond what docs/ota.md describes.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"time"

	"iwfcam-bridge/internal/ota"
	"iwfcam-bridge/internal/protocol"
)

// otaResult is the JSON/text report of one "ota" run.
type otaResult struct {
	URL   string `json:"url"`
	Acked bool   `json:"acked"`
}

// cmdOTA runs the ota subcommand. Exit codes: 0 the trigger was acknowledged
// (the download/verify outcome itself is not reported back over the real
// protocol and so is not observed here), 1 not acknowledged or a runtime
// error (e.g. the HTTP server could not start), 2 usage or login error
// (nothing sent).
func cmdOTA(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	var file, bind string
	var serveFor, timeout time.Duration
	var asJSON bool
	sc, code := parseSub("ota", args, lookup, stdout, stderr, true, func(fs *flag.FlagSet) {
		fs.StringVar(&file, "file", "", "path to the firmware image to serve (required)")
		fs.StringVar(&bind, "bind", "", "host:port to serve on (default: auto-detected LAN address, ephemeral port)")
		fs.DurationVar(&serveFor, "serve-for", 60*time.Second, "how long to keep serving after the trigger is sent, so the camera has time to download")
		fs.DurationVar(&timeout, "timeout", 3*time.Second, "how long to wait for the trigger acknowledgement")
		fs.BoolVar(&asJSON, "json", false, "print JSON")
	})
	if sc == nil {
		return code
	}
	if file == "" {
		fmt.Fprintln(stderr, "iwfcam-bridge ota: --file is required")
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

	return flashImage(ctx, conn, "ota", file, bind, serveFor, timeout, asJSON, stdout, stderr)
}

// flashImage is the one flash path shared by "ota" and the "fw" subcommands:
// serve the local image at path over HTTP, send the OTA trigger with its URL
// and keep serving for serveFor so the camera can download it. name prefixes
// the error messages. Exit codes as documented at cmdOTA.
func flashImage(ctx context.Context, conn *protocol.Conn, name, path, bind string, serveFor, timeout time.Duration, asJSON bool, stdout, stderr io.Writer) int {
	prefix := "iwfcam-bridge " + name + ":"
	bindIP, bindPort, err := resolveOTABind(bind, conn.Addr())
	if err != nil {
		fmt.Fprintln(stderr, prefix, err)
		return exitRuntime
	}

	srv, err := ota.New(path, bindIP, bindPort)
	if err != nil {
		fmt.Fprintln(stderr, prefix, err)
		return exitConfig
	}
	defer srv.Close()
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve() }()

	cmd, err := protocol.OTATrigger(srv.URL())
	if err != nil {
		fmt.Fprintln(stderr, prefix, err)
		return exitConfig
	}
	res, werr := conn.Write(ctx, cmd, timeout)
	report := otaResult{URL: srv.URL(), Acked: res.Acked}
	if asJSON {
		_ = encodeJSON(stdout, report)
	} else {
		fmt.Fprintf(stdout, "firmware url: %s\n", report.URL)
		fmt.Fprintf(stdout, "trigger acked: %v\n", report.Acked)
	}
	if werr != nil {
		fmt.Fprintln(stderr, prefix, werr)
		return exitRuntime
	}

	// Keep serving: the camera's own HTTP GET happens asynchronously, well
	// after the acknowledgement of the trigger.
	sleep(ctx, serveFor)
	select {
	case err := <-serveErr:
		if err != nil {
			fmt.Fprintln(stderr, prefix, "http server:", err)
			return exitRuntime
		}
	default:
	}
	return exitOK
}

// resolveOTABind turns the --bind flag into a bind address and port. An empty
// flag auto-detects the bridge's own LAN address towards camAddr (see
// ota.LocalAddrFor) and an ephemeral port.
func resolveOTABind(bind string, camAddr netip.Addr) (netip.Addr, int, error) {
	if bind == "" {
		ip, err := ota.LocalAddrFor(camAddr)
		return ip, 0, err
	}
	host, portStr, err := net.SplitHostPort(bind)
	if err != nil {
		return netip.Addr{}, 0, fmt.Errorf("--bind: %w", err)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, 0, fmt.Errorf("--bind: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return netip.Addr{}, 0, fmt.Errorf("--bind: %w", err)
	}
	return ip, port, nil
}
