// Package ota implements the bridge side of the OTA provisioning flow: a
// small, read-only HTTP server that serves one caller-supplied firmware file
// (see docs/ota.md) and a helper that finds the local LAN address the target
// camera would see. No firmware is ever embedded in the bridge: the file
// comes from a path the caller configures at runtime, and nothing here ever
// talks to a real camera - the trigger itself is sent separately over the
// session protocol (internal/protocol/ota.go).
package ota

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"time"
)

// urlPath is the fixed path the firmware is served under.
const urlPath = "/firmware.bin"

// readHeaderTimeout bounds how long a client may take to send its request
// headers (protects the short-lived LAN service against slow connections).
const readHeaderTimeout = 10 * time.Second

// Server serves exactly one firmware file over plain HTTP on the LAN.
type Server struct {
	ln  net.Listener
	srv *http.Server
}

// New opens a TCP listener on bindIP:port (port 0 picks an ephemeral port)
// and prepares to serve filePath at urlPath. It fails fast when the file
// cannot be statted or is empty, so a configuration mistake is reported
// before any trigger is sent. The file is read fresh on every request (never
// loaded into memory), so a multi-megabyte image does not need to fit in RAM.
func New(filePath string, bindIP netip.Addr, port int) (*Server, error) {
	fi, err := os.Stat(filePath)
	if err != nil {
		return nil, fmt.Errorf("firmware file: %w", err)
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("firmware file %q is a directory", filePath)
	}
	if fi.Size() == 0 {
		return nil, fmt.Errorf("firmware file %q is empty", filePath)
	}
	ln, err := net.Listen("tcp", netip.AddrPortFrom(bindIP, uint16(port)).String())
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc(urlPath, func(w http.ResponseWriter, r *http.Request) {
		// http.ServeFile sets Content-Length from the file size (it opens the
		// file itself, so the served bytes always match the current file).
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeFile(w, r, filePath)
	})
	return &Server{ln: ln, srv: &http.Server{Handler: mux, ReadHeaderTimeout: readHeaderTimeout}}, nil
}

// URL returns the download URL the camera should fetch: "http://<bound
// address>/firmware.bin".
func (s *Server) URL() string {
	return "http://" + s.ln.Addr().String() + urlPath
}

// Addr returns the bound address (host and port actually listened on; useful
// when the caller passed port 0).
func (s *Server) Addr() netip.AddrPort {
	return s.ln.Addr().(*net.TCPAddr).AddrPort()
}

// Serve runs the server until Close is called. It always returns a non-nil
// error, except the clean shutdown triggered by Close (http.ErrServerClosed),
// which it turns into nil so callers can treat "no error" as "closed cleanly".
func (s *Server) Serve() error {
	err := s.srv.Serve(s.ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Close shuts the server down; Serve then returns nil.
func (s *Server) Close() error {
	return s.srv.Close()
}

// LocalAddrFor returns the local address the kernel would use to reach dst:
// the bridge's own LAN interface address, i.e. the one the camera at dst
// sees. It performs a UDP route lookup only (dialing UDP does not send any
// packet); no data ever reaches dst through this call.
func LocalAddrFor(dst netip.Addr) (netip.Addr, error) {
	conn, err := net.Dial("udp", net.JoinHostPort(dst.String(), "9")) // port 9 (discard): never sent
	if err != nil {
		return netip.Addr{}, fmt.Errorf("finding the local LAN address: %w", err)
	}
	defer conn.Close()
	host, _, err := net.SplitHostPort(conn.LocalAddr().String())
	if err != nil {
		return netip.Addr{}, err
	}
	return netip.ParseAddr(host)
}
