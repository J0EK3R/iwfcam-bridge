// This file exercises the "ota" subcommand end to end against fakecam: the
// CLI starts the HTTP server, sends the trigger and the fake camera fetches
// and verifies it, all over loopback. No real camera is ever involved.
package main

import (
	"os"
	"strings"
	"testing"
	"time"

	"iwfcam-bridge/internal/fakecam"
)

// TestOTACommandTriggersFakeDownload runs "ota --file <fixture>" against a
// fakecam camera and checks the trigger is acknowledged and the fake camera
// ends up accepting the (valid) fixture it downloads from the bridge's own
// HTTP server.
func TestOTACommandTriggersFakeDownload(t *testing.T) {
	cam := newFake(t, fakecam.Config{})

	dir := t.TempDir()
	path := dir + "/fw.bin"
	image := fakecam.BuildTestRBL([]byte("cli-level synthetic firmware payload, not a real image"))
	if err := os.WriteFile(path, image, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	code, out, errs := cli(t, cam, "ota", "--ip", "127.0.0.1", "--file", path, "--serve-for", "500ms")
	if code != exitOK {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	if !strings.Contains(out, "trigger acked: true") {
		t.Errorf("unexpected output: %q", out)
	}
	if !strings.Contains(out, "firmware url: http://") {
		t.Errorf("unexpected output: %q", out)
	}

	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if r := cam.LastOTA(); r.Fetched {
			if !r.Accepted {
				t.Fatalf("fake camera rejected the served fixture: %+v", r)
			}
			return
		}
	}
	t.Fatal("fake camera never fetched the firmware")
}

// TestOTACommandMissingFile checks --file is required (exit 2, nothing sent).
func TestOTACommandMissingFile(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	code, _, errs := cli(t, cam, "ota", "--ip", "127.0.0.1")
	if code != exitConfig || !strings.Contains(errs, "--file") {
		t.Errorf("code %d err %q", code, errs)
	}
}
