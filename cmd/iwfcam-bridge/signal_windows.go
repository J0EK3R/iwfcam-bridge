// signal_windows.go - signal handling for Windows.
//
//go:build windows

package main

import "os"

// stopSignals contains only os.Interrupt (Ctrl+C / Ctrl+Break in a console).
// Windows has no SIGTERM delivery: Go's os.Process.Signal only supports Kill
// there, so go2rtc is expected (not verified) to stop its exec child hard,
// which cannot be intercepted (see docs/go2rtc.md).
var stopSignals = []os.Signal{os.Interrupt}

// ignoreSIGPIPE is a no-op: Windows has no SIGPIPE, and a closed pipe already
// returns an ordinary write error.
func ignoreSIGPIPE() {}
