// signal_windows_test.go - checks the stop signal list on Windows.
//
//go:build windows

package main

import (
	"os"
	"testing"
)

// TestStopSignalsInterruptOnly documents that Windows only handles Ctrl+C.
func TestStopSignalsInterruptOnly(t *testing.T) {
	if len(stopSignals) != 1 || stopSignals[0] != os.Interrupt {
		t.Fatalf("stopSignals = %v, want [os.Interrupt]", stopSignals)
	}
}
