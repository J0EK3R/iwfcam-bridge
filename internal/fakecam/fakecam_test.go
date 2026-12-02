package fakecam_test

import (
	"net"
	"testing"
	"time"

	"iwfcam-bridge/internal/fakecam"
	"iwfcam-bridge/internal/protocol"
)

// TestFakeHashMatchesProtocol makes sure the fake's independent hash copy and
// the production hash agree on all documented vectors.
func TestFakeHashMatchesProtocol(t *testing.T) {
	for _, pwd := range []string{"", "8888", "admin", "123456", "Esn8110!@#$"} {
		cam, err := fakecam.New(fakecam.Config{Password: pwd, AcceptHashed: true})
		if err != nil {
			t.Fatal(err)
		}
		c := dial(t, cam.SessionPort())
		pf, _ := protocol.PasswordField(pwd, true)
		req := protocol.BuildLoginRequest(protocol.LoginRequest{Password: pf})
		resp := roundTrip(t, c, req)
		if r, err := protocol.ParseLoginResponse(resp); err != nil || r.Result != 0 || r.Session != 1 {
			t.Errorf("password %q: login = %+v %v", pwd, r, err)
		}
		cam.Close()
	}
}

// TestFakeAnswersSearch checks the reply carries the current session port.
func TestFakeAnswersSearch(t *testing.T) {
	cam, err := fakecam.New(fakecam.Config{UID: "UID-X"})
	if err != nil {
		t.Fatal(err)
	}
	defer cam.Close()
	resp := roundTrip(t, dial(t, cam.SearchPort()), protocol.BuildSearchRequest())
	got, err := protocol.ParseSearchReply(resp)
	if err != nil || got.UID != "UID-X" || int(got.Port) != cam.SessionPort() {
		t.Errorf("reply = %+v %v", got, err)
	}
	old := cam.SessionPort()
	if err := cam.Reboot(); err != nil {
		t.Fatal(err)
	}
	resp = roundTrip(t, dial(t, cam.SearchPort()), protocol.BuildSearchRequest())
	got, _ = protocol.ParseSearchReply(resp)
	if int(got.Port) != cam.SessionPort() || cam.SessionPort() == old {
		t.Errorf("after reboot reply port %d, session %d, old %d", got.Port, cam.SessionPort(), old)
	}
}

func dial(t *testing.T, port int) *net.UDPConn {
	t.Helper()
	c, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func roundTrip(t *testing.T, c *net.UDPConn, req []byte) []byte {
	t.Helper()
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	return buf[:n]
}
