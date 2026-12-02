package main

import (
	"bytes"
	"context"
	"strconv"
	"testing"
	"time"

	"iwfcam-bridge/internal/fakecam"
)

// TestRunStdoutAgainstFakeCamera runs the whole program against the fake
// camera and checks that stdout only carries JPEG data and that cancelling
// stops it cleanly (exit code 0, stream switched off).
func TestRunStdoutAgainstFakeCamera(t *testing.T) {
	cam, err := fakecam.New(fakecam.Config{Password: "s3cr3t-pw", AcceptHashed: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cam.Close()

	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	args := []string{"--ip", "127.0.0.1", "--output", "-", "--audio=false", "--search-port", strconv.Itoa(cam.SearchPort()), "--broadcast", "127.0.0.1"}
	go func() {
		done <- run(ctx, args, func(k string) string {
			if k == "IWFCAM_PASSWORD" {
				return "s3cr3t-pw"
			}
			return ""
		}, &stdout, &stderr)
	}()
	time.Sleep(600 * time.Millisecond)
	cancel()
	select {
	case code := <-done:
		if code != exitOK {
			t.Fatalf("exit code %d, stderr:\n%s", code, stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("did not stop")
	}
	out := stdout.Bytes()
	if !bytes.HasPrefix(out, []byte{0xFF, 0xD8}) || bytes.Count(out, []byte{0xFF, 0xD8}) < 3 {
		t.Errorf("stdout does not start with a JPEG stream (%d bytes)", len(out))
	}
	if !bytes.HasSuffix(out, []byte{0xFF, 0xD9}) {
		t.Error("stdout does not end with a complete JPEG")
	}
	if bytes.Contains(stderr.Bytes(), []byte("s3cr3t-pw")) && bytes.Contains(stderr.Bytes(), []byte("password=pw")) {
		t.Error("password leaked into the log")
	}
	if _, _, _, masks, _ := cam.Snapshot(); masks[len(masks)-1] != 0 {
		t.Errorf("stream not switched off, masks %v", masks)
	}
}

// TestRunConfigErrorExitCode returns 2 for bad arguments.
func TestRunConfigErrorExitCode(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"--ip", "192.0.2.1"}, func(string) string { return "" }, &out, &errb); code != exitConfig {
		t.Errorf("exit code = %d, want %d", code, exitConfig)
	}
	if out.Len() != 0 {
		t.Error("error output went to stdout")
	}
}
