// This file implements "iwfcam-bridge search": list the cameras that answer the
// LAN discovery.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"iwfcam-bridge/internal/protocol"
)

// searchEntry is one camera in the JSON output.
type searchEntry struct {
	UID      string  `json:"uid"`
	IP       string  `json:"ip"`
	Port     uint16  `json:"port"`
	MAC      *string `json:"mac"`      // null when the info service did not answer
	Firmware *string `json:"firmware"` // firmware string of the info service
}

// cmdSearch runs the search subcommand. Exit codes: 0 at least one camera,
// 1 none found, 2 usage error.
func cmdSearch(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	var asJSON bool
	var timeout time.Duration
	sc, code := parseSub("search", args, lookup, stdout, stderr, false, func(fs *flag.FlagSet) {
		fs.BoolVar(&asJSON, "json", false, "print JSON instead of a table")
		fs.DurationVar(&timeout, "timeout", 3*time.Second, "how long to wait for answers")
	})
	if sc == nil {
		return code
	}
	if timeout <= 0 {
		fmt.Fprintln(stderr, "iwfcam-bridge: --timeout must be greater than zero")
		return exitConfig
	}
	cfg := sc.common.protocolConfig()
	cfg, err := cfg.ResolveHost(ctx, sc.log)
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge:", err)
		return exitRuntime
	}
	cams, err := protocol.Discover(ctx, protocol.SearchOptions{
		IP: cfg.IP, UID: cfg.UID, Port: cfg.SearchPort, InfoPort: cfg.InfoPort, Broadcast: cfg.Broadcast,
		Timeout: timeout, Logger: sc.log,
	})
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge:", err)
		return exitRuntime
	}
	if len(cams) == 0 {
		fmt.Fprintln(stderr, "iwfcam-bridge: no camera answered the search")
		if asJSON {
			fmt.Fprintln(stdout, "[]")
		}
		return exitRuntime
	}
	if asJSON {
		out := make([]searchEntry, len(cams))
		for i, c := range cams {
			out[i] = searchEntry{UID: c.UID, IP: c.Addr().String(), Port: c.Port}
			if c.Info != nil {
				out[i].MAC, out[i].Firmware = &c.Info.MAC, &c.Info.Firmware
			}
		}
		_ = encodeJSON(stdout, out)
		return exitOK
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "UID\tIP\tPORT\tMAC\tFIRMWARE")
	for _, c := range cams {
		mac, fw, port := "-", "-", "-"
		if c.Info != nil {
			mac, fw = c.Info.MAC, c.Info.Firmware
		}
		if c.Port != 0 {
			port = fmt.Sprint(c.Port)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", c.UID, c.Addr(), port, mac, fw)
	}
	_ = tw.Flush()
	return exitOK
}
