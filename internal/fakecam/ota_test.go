// This file drives the full OTA loop against fakecam: trigger -> HTTP serve
// -> fakecam downloads and verifies -> accept/reject is observable through
// LastOTA. It never contacts a real camera and never flashes anything; the
// RBL fixtures are built in-memory by BuildTestRBL (rblfixture.go), no real
// firmware image is read or shipped.
package fakecam_test

import (
	"bytes"
	"context"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"iwfcam-bridge/internal/fakecam"
	"iwfcam-bridge/internal/ota"
	"iwfcam-bridge/internal/protocol"
)

// openOTAConn logs in to cam and returns a ready Conn; the caller must Close it.
func openOTAConn(t *testing.T, cam *fakecam.Cam) *protocol.Conn {
	t.Helper()
	conn, err := protocol.Open(context.Background(), protocol.Config{
		IP: netip.MustParseAddr("127.0.0.1"), SearchPort: cam.SearchPort(), InfoPort: cam.InfoPort(),
		Password: "8888", Passwords: []string{"8888"},
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(conn.Close)
	return conn
}

// waitOTA polls LastOTA until Fetched is true or the deadline passes.
func waitOTA(t *testing.T, cam *fakecam.Cam) fakecam.OTAResult {
	t.Helper()
	for end := time.Now().Add(4 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if r := cam.LastOTA(); r.Fetched {
			return r
		}
	}
	t.Fatal("timed out waiting for the fake camera to fetch the firmware")
	panic("unreachable")
}

// serveAndTrigger starts an ota.Server for raw (packaged as an RBL image by
// pack, or served as-is when pack is nil) and sends the 0x1a/3 trigger over
// conn, then returns the fake camera's observed result.
func serveAndTrigger(t *testing.T, cam *fakecam.Cam, conn *protocol.Conn, image []byte) fakecam.OTAResult {
	t.Helper()
	dir := t.TempDir()
	path := dir + "/fw.bin"
	if err := os.WriteFile(path, image, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	srv, err := ota.New(path, netip.MustParseAddr("127.0.0.1"), 0)
	if err != nil {
		t.Fatalf("ota.New: %v", err)
	}
	defer srv.Close()
	go srv.Serve()

	cmd, err := protocol.OTATrigger(srv.URL())
	if err != nil {
		t.Fatalf("OTATrigger: %v", err)
	}
	res, err := conn.Write(context.Background(), cmd, 2*time.Second)
	if err != nil || !res.Acked {
		t.Fatalf("trigger not acked: acked=%v err=%v", res.Acked, err)
	}
	return waitOTA(t, cam)
}

// TestOTAGoodImageAccepted drives the full loop with a valid RBL fixture and
// checks the fake camera fetches and accepts it.
func TestOTAGoodImageAccepted(t *testing.T) {
	cam, err := fakecam.New(fakecam.Config{Password: "8888", AcceptHashed: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cam.Close()
	conn := openOTAConn(t, cam)

	image := fakecam.BuildTestRBL([]byte("a tiny synthetic firmware payload, not a real image"))
	res := serveAndTrigger(t, cam, conn, image)
	if !res.Accepted || res.Reason != "" {
		t.Errorf("good image: accepted=%v reason=%q", res.Accepted, res.Reason)
	}
}

// TestOTACorruptedBodyRejected flips one byte of the encrypted body (after
// the header CRCs were computed over the good body), which must break the
// body-CRC32 check and be rejected.
func TestOTACorruptedBodyRejected(t *testing.T) {
	cam, err := fakecam.New(fakecam.Config{Password: "8888", AcceptHashed: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cam.Close()
	conn := openOTAConn(t, cam)

	image := fakecam.BuildTestRBL([]byte("another tiny synthetic firmware payload"))
	const rblHeaderLen = 96
	if len(image) <= rblHeaderLen {
		t.Fatal("fixture too short to corrupt its body")
	}
	image[rblHeaderLen] ^= 0xff // flip the first body byte, header untouched

	res := serveAndTrigger(t, cam, conn, image)
	if res.Accepted {
		t.Error("corrupted image was accepted")
	}
	if res.Reason == "" {
		t.Error("corrupted image: no reject reason recorded")
	}
}

// TestOTAURLTooLongRejected checks that a URL longer than the documented
// field is refused by OTATrigger itself, before anything is sent.
func TestOTAURLTooLongRejected(t *testing.T) {
	longURL := "http://127.0.0.1/" + string(make([]byte, 200))
	_, err := protocol.OTATrigger(longURL)
	if err == nil {
		t.Fatal("expected ErrOTAURLTooLong, got nil")
	}
	if err != protocol.ErrOTAURLTooLong {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestOTATriggerLayout checks the exact payload bytes: opcode 0x01, three
// reserved zero bytes, the URL at offset 4, NUL and zero padding up to 0xcc.
func TestOTATriggerLayout(t *testing.T) {
	const url = "http://192.0.2.1:8000/fw.bin"
	cmd, err := protocol.OTATrigger(url)
	if err != nil {
		t.Fatal(err)
	}
	p := cmd.Payload
	if len(p) != 0xcc {
		t.Fatalf("payload length = %d, want 204", len(p))
	}
	if !bytes.Equal(p[:4], []byte{0x01, 0, 0, 0}) {
		t.Errorf("header = % x, want 01 00 00 00", p[:4])
	}
	if string(p[4:4+len(url)]) != url {
		t.Errorf("URL not at offset 4: %q", p[4:4+len(url)])
	}
	if !bytes.Equal(p[4+len(url):], make([]byte, len(p)-4-len(url))) {
		t.Error("bytes after the URL are not all zero")
	}
	// The longest URL (151 bytes + NUL) must still be accepted.
	if _, err := protocol.OTATrigger(strings.Repeat("h", 151)); err != nil {
		t.Errorf("151-byte URL rejected: %v", err)
	}
}

// TestOTAWrongOpcodeIsAckedButIgnored sends a 0x1a/3 payload whose byte 0 is
// not the start opcode (here the old offset-0 layout): the command is still
// acknowledged, but the fake camera must not download anything.
func TestOTAWrongOpcodeIsAckedButIgnored(t *testing.T) {
	cam, err := fakecam.New(fakecam.Config{Password: "8888", AcceptHashed: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cam.Close()
	conn := openOTAConn(t, cam)

	good, err := protocol.OTATrigger("http://127.0.0.1:9/fw.bin")
	if err != nil {
		t.Fatal(err)
	}
	bad := good
	bad.Payload = make([]byte, len(good.Payload))
	copy(bad.Payload, "http://127.0.0.1:9/fw.bin") // URL at offset 0, byte 0 = 'h' != 0x01
	res, err := conn.Write(context.Background(), bad, 2*time.Second)
	if err != nil || !res.Acked {
		t.Fatalf("trigger not acked: acked=%v err=%v", res.Acked, err)
	}
	time.Sleep(200 * time.Millisecond) // give a (wrongly started) download time to register
	if r := cam.LastOTA(); r.URL != "" || r.Fetched {
		t.Errorf("fakecam acted on a wrong-opcode trigger: %+v", r)
	}
}
