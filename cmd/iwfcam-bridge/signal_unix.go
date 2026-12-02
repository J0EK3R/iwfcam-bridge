// signal_unix.go - signal handling for Unix-like systems (linux, android, ...).
//
//go:build !windows

package main

import (
	"os"
	"os/signal"
	"syscall"
)

// stopSignals are the signals that request a clean shutdown (logout from the
// camera, closing the RTSP connection). go2rtc sends SIGTERM via #killsignal=15.
var stopSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}

// ignoreSIGPIPE keeps a closed stdout/socket from killing the process silently:
// the closed pipe must surface as a write error so the session ends properly.
func ignoreSIGPIPE() {
	signal.Ignore(syscall.SIGPIPE)
}
