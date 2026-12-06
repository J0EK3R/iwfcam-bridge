package protocol_test

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"iwfcam-bridge/internal/fakecam"
	"iwfcam-bridge/internal/protocol"
)

func TestInfoRequestBytes(t *testing.T) {
	if got := fmt.Sprintf("%x", protocol.BuildInfoRequest(1)); got != "0000010308000000" {
		t.Errorf("request = %s", got)
	}
}

// TestParseDeviceInfoIgnoresSecretAndServers poisons the bytes that must never
// be read and checks that no field of the result contains them.
func TestParseDeviceInfoIgnoresSecretAndServers(t *testing.T) {
	b := make([]byte, 0xf0)
	b[0] = 5
	copy(b[0x14:], []byte{192, 0, 2, 10})
	copy(b[0x18:], []byte{255, 255, 255, 0})
	copy(b[0x20:], []byte{192, 0, 2, 1})
	copy(b[0x24:], []byte{0x02, 0, 0x5e, 0, 0x53, 0x01})
	copy(b[0x2c:], "1.5.12 A BH&C,")
	copy(b[0x3c:], "SERVERNAME")
	copy(b[0xbc:], "EXAMPLE-UID")
	copy(b[0xe2:], "SECRETVALUE")
	got, err := protocol.ParseDeviceInfo(b)
	if err != nil || got.IP.String() != "192.0.2.10" || got.Gateway.String() != "192.0.2.1" || got.MAC != "02:00:5e:00:53:01" ||
		got.Firmware != "1.5.12 A BH&C" || got.UID != "EXAMPLE-UID" {
		t.Errorf("got %+v %v", got, err)
	}
	if s := fmt.Sprintf("%+v", got); strings.Contains(s, "SECRET") || strings.Contains(s, "SERVERNAME") {
		t.Errorf("ignored bytes leaked: %s", s)
	}
	if _, err := protocol.ParseDeviceInfo(b[:0xef]); err == nil {
		t.Error("short answer accepted")
	}
	b[0] = 1
	if _, err := protocol.ParseDeviceInfo(b); err == nil {
		t.Error("foreign type accepted")
	}
}

func TestDiscoverMergesBothServices(t *testing.T) {
	cam := newCam(t, fakecam.Config{UID: "EXAMPLE-UID"})
	got, err := protocol.Discover(context.Background(), protocol.SearchOptions{
		Port: cam.SearchPort(), InfoPort: cam.InfoPort(), Broadcast: "127.0.0.1", Timeout: 600 * time.Millisecond,
	})
	if err != nil || len(got) != 1 {
		t.Fatalf("%v %v", got, err)
	}
	d := got[0]
	if d.UID != "EXAMPLE-UID" || d.Addr() != netip.MustParseAddr("127.0.0.1") || int(d.Port) != cam.SessionPort() ||
		d.Info == nil || d.Info.MAC != fakecam.InfoMAC || d.Info.Firmware != fakecam.InfoFirmware {
		t.Errorf("discovered %+v", d)
	}
	if s := fmt.Sprintf("%+v", d); strings.Contains(s, fakecam.InfoSecret) || strings.Contains(s, fakecam.InfoServer) {
		t.Errorf("secret or server name in %s", s)
	}
}
