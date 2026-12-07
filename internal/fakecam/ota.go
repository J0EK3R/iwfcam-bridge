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
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"
)

// otaURLFieldLen mirrors protocol.otaURLFieldLen without importing the
// protocol package: fakecam is an independent description of the camera.
const otaURLFieldLen = 0x98

// rblHeaderLen is the size of the RBL OTA header (0x60).
const rblHeaderLen = 96

// maxPartitionSize stands in for the real OTA/app partition size: a
// simulation value only (the real BK7256 partition layout was not probed in
// task 080), used to exercise the "UPD Too Big" reject path.
const maxPartitionSize = 2 * 1024 * 1024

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
	url := parseOTAURL(payload)
	c.ackLocked(conn, src, 0x1a)
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.runOTA(url)
	}()
}

// parseOTAURL extracts the NUL-terminated URL string from the first
// otaURLFieldLen bytes of the trigger payload.
func parseOTAURL(p []byte) string {
	if len(p) > otaURLFieldLen {
		p = p[:otaURLFieldLen]
	}
	if i := bytes.IndexByte(p, 0); i >= 0 {
		p = p[:i]
	}
	return string(p)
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

// verifyRBL ports the device-side apply-time checks (see the package doc
// comment): "RBL" magic normalisation, header-CRC32, full-length,
// size-fits-partition and body-CRC32, in the order the firmware is
// reconstructed to run them. The firmware's pack-type check is NOT ported
// (its layout is unknown); the only extra guard is that an image shorter than
// the header cannot be parsed at all. It never decrypts or decompresses the body: those steps run on
// the device's own next boot and are out of scope for the download-time
// accept/reject decision this file simulates.
func verifyRBL(img []byte) error {
	if len(img) < rblHeaderLen {
		return fmt.Errorf("pack of %d bytes is shorter than the %d byte header", len(img), rblHeaderLen)
	}
	header := append([]byte(nil), img[:rblHeaderLen]...)
	// The device normalises the magic to "RBL\0" before checking the header
	// CRC, whatever the incoming magic word was (it never rejects on magic).
	copy(header[0:4], []byte("RBL\x00"))

	wantHdrCRC := binary.LittleEndian.Uint32(header[92:96])
	gotHdrCRC := crc32.ChecksumIEEE(header[:92])
	if gotHdrCRC != wantHdrCRC {
		return fmt.Errorf("header CRC32 mismatch: got 0x%08x want 0x%08x", gotHdrCRC, wantHdrCRC)
	}

	bodyCRCField := binary.LittleEndian.Uint32(header[76:80])
	pkgSize := binary.LittleEndian.Uint32(header[88:92])
	body := img[rblHeaderLen:]

	if int(pkgSize) != len(body) {
		return fmt.Errorf("Firmware download Len Error ! %d / %d!", len(body), pkgSize)
	}
	if pkgSize > maxPartitionSize {
		return fmt.Errorf("UPD Too Big %d", pkgSize)
	}
	gotBodyCRC := crc32.ChecksumIEEE(body)
	if gotBodyCRC != bodyCRCField {
		return fmt.Errorf("body CRC32 mismatch: got 0x%08x want 0x%08x", gotBodyCRC, bodyCRCField)
	}
	return nil
}
