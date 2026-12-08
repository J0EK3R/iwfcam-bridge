// This file implements the simulated camera's OTA responder: on receiving the
// 0x1a/3 trigger (see internal/protocol/ota.go and docs/ota.md) it acknowledges
// the command, then performs the HTTP GET of the given URL itself and runs the
// verification checks the real firmware is reconstructed to run before it
// would write a downloaded package to the OTA partition ("RBL" magic
// normalisation, header-CRC32, full-length, size-fits-partition, body-CRC32),
// ported from the static firmware analysis (task 080). The firmware's
// pack-type check is NOT modelled (its field layout is unknown). Nothing is actually written anywhere: this only records
// accept/reject for the tests. No real camera is involved; fakecam is used by
// tests only.
package fakecam

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"

	"iwfcam-bridge/internal/rbl"
)

// otaURLFieldLen mirrors protocol.otaURLFieldLen without importing the
// protocol package: fakecam is an independent description of the camera.
const (
	otaURLOffset   = 4    // URL starts after the opcode byte and 3 reserved bytes
	otaURLFieldLen = 0x98 // size of the URL field (incl. the NUL)
	otaOpStart     = 0x01 // payload byte 0 must carry the start opcode
)

// rblHeaderLen is the RBL header size (internal/rbl). maxPartitionSize stands
// in for the real OTA/app partition size: a SIMULATION value only (the real
// partition layout was not probed in task 080), used to exercise the "UPD Too
// Big" reject path. Only fakecam applies it; the bridge does not.
const (
	rblHeaderLen     = rbl.HeaderLen
	maxPartitionSize = 2 * 1024 * 1024 // simulation stand-in, see below
)

// otaHTTPTimeout bounds how long the simulated camera waits for the download.
const otaHTTPTimeout = 10 * time.Second

// OTAResult is the outcome of one simulated OTA attempt, exposed to tests.
type OTAResult struct {
	URL      string // the URL the trigger carried
	Fetched  bool   // the HTTP GET completed with status 200
	Accepted bool   // the RBL verification passed
	Reason   string // reject reason (HTTP or verification failure), empty when accepted
}

// LastOTA returns the result of the most recent simulated OTA attempt, or the
// zero value when none has happened yet.
func (c *Cam) LastOTA() OTAResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.otaResult
}

// handleOTATriggerLocked parses the URL out of the 0x1a/3 payload, acknowledges
// the command immediately (like the real camera accepting the request before
// it fetches anything) and starts the simulated download+verify in the
// background so the session loop is not blocked by the HTTP round trip.
func (c *Cam) handleOTATriggerLocked(conn *net.UDPConn, src netip.AddrPort, payload []byte) {
	url, ok := parseOTAURL(payload)
	c.ackLocked(conn, src, 0x1a)
	if !ok {
		return // not a start request (wrong opcode): acknowledged, nothing is downloaded
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.runOTA(url)
	}()
}

// parseOTAURL extracts the NUL-terminated URL string from the URL field
// (otaURLFieldLen bytes at offset otaURLOffset) of the trigger payload. ok is
// false when the payload is too short or byte 0 is not the start opcode.
func parseOTAURL(p []byte) (url string, ok bool) {
	if len(p) <= otaURLOffset || p[0] != otaOpStart {
		return "", false
	}
	p = p[otaURLOffset:]
	if len(p) > otaURLFieldLen {
		p = p[:otaURLFieldLen]
	}
	if i := bytes.IndexByte(p, 0); i >= 0 {
		p = p[:i]
	}
	return string(p), true
}

// runOTA performs the HTTP GET and the RBL verification, then stores the
// result for LastOTA. It never touches c.mu while the HTTP request is in
// flight (no lock is held across network I/O).
func (c *Cam) runOTA(url string) {
	res := OTAResult{URL: url}
	defer func() {
		c.mu.Lock()
		c.otaResult = res
		c.mu.Unlock()
	}()

	client := &http.Client{Timeout: otaHTTPTimeout}
	resp, err := client.Get(url)
	if err != nil {
		res.Reason = fmt.Sprintf("Failed to access server %s: %v", url, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		res.Reason = fmt.Sprintf("get file flags error: HTTP status %d", resp.StatusCode)
		return
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		res.Reason = fmt.Sprintf("download read error: %v", err)
		return
	}
	res.Fetched = true

	if err := verifyRBL(body); err != nil {
		res.Reason = err.Error()
		return
	}
	res.Accepted = true
}

// verifyRBL runs the device-side apply-time checks on a downloaded package.
// The implementation lives in internal/rbl so the bridge verifies images with
// exactly the same code before it offers them for flashing.
func verifyRBL(img []byte) error { return rbl.Verify(img, maxPartitionSize) }
