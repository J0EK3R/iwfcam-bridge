// This file implements "iwfcam-bridge reboot": restart the camera (control class 0x50,
// sub 0, sent twice 200 ms apart, no reply). The camera comes back by itself after a
// while with another UDP session port, so run "search" or wait before the next command.
//
// Exit codes: 0 the command was sent, 1 connection error, 2 usage or login error.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
)

// cmdReboot runs the reboot subcommand.
func cmdReboot(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	sc, code := parseSub("reboot", args, lookup, stdout, stderr, true, func(*flag.FlagSet) {})
	if sc == nil {
		return code
	}
	conn, code := sc.openConn(ctx, stderr)
	if conn == nil {
		return code
	}
	defer conn.Close()
	if err := conn.Reboot(ctx); err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge reboot:", err)
		return exitRuntime
	}
	fmt.Fprintln(stdout, "reboot command sent; the camera restarts and gets a new session port")
	return exitOK
}
