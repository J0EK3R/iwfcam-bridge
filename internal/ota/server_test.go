// This file tests the firmware HTTP server: exact served bytes and
// Content-Length, 404 for other paths, rejection of unusable files and a clean
// Serve return after Close. Loopback only.
package ota

import (
	"bytes"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

var loopback = netip.MustParseAddr("127.0.0.1")

// start runs a server for data and returns it; it is closed on cleanup.
func start(t *testing.T, data []byte) *Server {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fw.bin")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := New(path, loopback, 0)
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve()
	t.Cleanup(func() { srv.Close() })
	return srv
}

// TestServesExactBytes checks body and Content-Length of the firmware URL.
func TestServesExactBytes(t *testing.T) {
	data := bytes.Repeat([]byte{0xde, 0xad, 0xbe, 0xef, 1}, 5000)
	srv := start(t, data)
	resp, err := http.Get(srv.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got bytes.Buffer
	_, _ = got.ReadFrom(resp.Body)
	if resp.StatusCode != 200 || !bytes.Equal(got.Bytes(), data) {
		t.Errorf("status %d, %d bytes, want %d identical bytes", resp.StatusCode, got.Len(), len(data))
	}
	if resp.Header.Get("Content-Length") != strconv.Itoa(len(data)) || resp.ContentLength != int64(len(data)) {
		t.Errorf("Content-Length %q (%d), want %d", resp.Header.Get("Content-Length"), resp.ContentLength, len(data))
	}
}

// TestOtherPathsNotFound checks that only the fixed path is served.
func TestOtherPathsNotFound(t *testing.T) {
	srv := start(t, []byte("x"))
	base := "http://" + srv.Addr().String()
	for _, p := range []string{"/", "/other", "/firmware.bin/x", "/../x", "/etc/passwd"} {
		resp, err := http.Get(base + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", p, resp.StatusCode)
		}
	}
}

// TestNewRejectsBadFiles checks missing, empty and directory paths.
func TestNewRejectsBadFiles(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.bin")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"missing": filepath.Join(dir, "none.bin"), "empty": empty, "directory": dir} {
		if srv, err := New(path, loopback, 0); err == nil {
			srv.Close()
			t.Errorf("%s: New succeeded, want an error", name)
		}
	}
}

// TestServeReturnsNilAfterClose checks the clean shutdown contract.
func TestServeReturnsNilAfterClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fw.bin")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := New(path, loopback, 0)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve() }()
	srv.Close()
	if err := <-done; err != nil {
		t.Errorf("Serve after Close = %v, want nil", err)
	}
}
