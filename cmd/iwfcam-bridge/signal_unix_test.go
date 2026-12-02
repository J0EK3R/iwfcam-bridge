// signal_unix_test.go - checks the stop signal list on Unix-like systems.
//
//go:build !windows

package main

import (
	"syscall"
	"testing"
)

// TestStopSignalsContainSIGTERM guards the go2rtc "#killsignal=15" contract.
func TestStopSignalsContainSIGTERM(t *testing.T) {
	for _, s := range stopSignals {
		if s == syscall.SIGTERM {
			return
		}
	}
	t.Fatalf("stopSignals %v does not contain SIGTERM", stopSignals)
}
