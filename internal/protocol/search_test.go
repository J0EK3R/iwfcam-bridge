package protocol

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
	"time"
)

// buildSearchReply builds a 76-byte search reply from the documented layout.
func buildSearchReply(c Camera, ext bool) []byte {
	itemLen := searchItemLen
	if ext {
		itemLen = searchItemExtLen
	}
	b := buildLoginHeader(cmdSearchReply, 8+itemLen)
	b = binary.LittleEndian.AppendUint32(b, 1) // u32 1
	b = binary.LittleEndian.AppendUint32(b, 1) // item count
	it := make([]byte, itemLen)
	binary.LittleEndian.PutUint32(it[0:], c.Version)
	binary.LittleEndian.PutUint32(it[4:], c.ID1)
	binary.LittleEndian.PutUint32(it[8:], c.ID2)
	binary.BigEndian.PutUint16(it[0x12:], c.Port)
	ip := c.IP.As4()
	copy(it[0x14:], ip[:])
	copy(it[0x18:0x38], c.UID)
	it[0x3a] = c.HashLevel
	if ext {
		it[0x3b] = 1
	}
	return append(b, it...)
}

func TestBuildSearchRequestGolden(t *testing.T) {
	want := "315445470b000c00" + "01000000" + "00000000" + "00000000"
	if got := hexOf(BuildSearchRequest()); got != want {
		t.Errorf("request = %s, want %s", got, want)
	}
}

func TestParseSearchReply(t *testing.T) {
	cam := Camera{Version: 0x200, ID1: 0, ID2: 3302761, Port: 50288, IP: netip.MustParseAddr("192.0.2.7"), UID: "TEST-UID-1", HashLevel: 1}
	for _, ext := range []bool{false, true} {
		dg := buildSearchReply(cam, ext)
		got, err := ParseSearchReply(dg)
		if err != nil || got != cam {
			t.Errorf("ext=%v got %+v err %v", ext, got, err)
		}
	}
	if len(buildSearchReply(cam, false)) != 76 {
		t.Error("reply is not 76 bytes")
	}
	// Garbage never panics and is rejected.
	good := buildSearchReply(cam, false)
	for n := 0; n < len(good); n++ {
		if _, err := ParseSearchReply(good[:n]); err == nil {
			t.Errorf("truncated reply (%d bytes) accepted", n)
		}
	}
	bad := append([]byte{}, good...)
	bad[4] = 0x0d
	if _, err := ParseSearchReply(bad); err == nil {
		t.Error("wrong command accepted")
	}
}

func TestBuildLoginRequestGolden(t *testing.T) {
	pw, _ := PasswordField("8888", true)
	req := BuildLoginRequest(LoginRequest{ID1: 1, ID2: 2, LocalIP: netip.MustParseAddr("192.0.2.9"), LocalPort: 0x1234, Password: pw})
	want := "315445470d002800" + // header, cmd 0x0d, payload 40
		"00000000" + "01000000" + "02000000" + // ids
		"00000000" + "0000" + // public ip/port
		"1234" + "c0000209" + // local port BE, local ip
		"09396538303430383334623361000000" // hashed 8888
	if got := hexOf(req); got != want || len(req) != 48 {
		t.Errorf("login = %s (%d bytes)\nwant    %s", got, len(req), want)
	}
}

func TestParseLoginResponse(t *testing.T) {
	dg := make([]byte, 92)
	copy(dg, "1TEG")
	binary.LittleEndian.PutUint16(dg[4:], cmdConnectResponse)
	binary.LittleEndian.PutUint32(dg[0x14:], ResultWrongPassword)
	binary.LittleEndian.PutUint32(dg[0x18:], 5)
	r, err := ParseLoginResponse(dg)
	if err != nil || r.Result != 3 || r.Session != 5 {
		t.Errorf("response = %+v %v", r, err)
	}
	if ResultError(3) != ErrAuth || ResultError(2) != ErrFull || ResultError(1) != ErrLoginRefused || ResultError(0) != nil {
		t.Error("ResultError mapping wrong")
	}
	if _, err := ParseLoginResponse(dg[:10]); err == nil {
		t.Error("short response accepted")
	}
}

// TestSearchUnicastAndBroadcast runs Search against a minimal UDP responder on
// loopback, once with a configured IP and once through the broadcast path.
func TestSearchUnicastAndBroadcast(t *testing.T) {
	srv, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	cam := Camera{Version: 0x200, Port: 4321, IP: netip.MustParseAddr("127.0.0.1"), UID: "UID-A"}
	go func() {
		buf := make([]byte, 64)
		for {
			n, src, err := srv.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n == 20 {
				_, _ = srv.WriteToUDP(buildSearchReply(cam, false), src)
			}
		}
	}()
	port := srv.LocalAddr().(*net.UDPAddr).Port
	ctx := context.Background()

	got, err := Search(ctx, SearchOptions{IP: netip.MustParseAddr("127.0.0.1"), Port: port, Timeout: 2 * time.Second})
	if err != nil || got.Port != 4321 {
		t.Errorf("unicast search: %+v %v", got, err)
	}
	got, err = Search(ctx, SearchOptions{UID: "UID-A", Port: port, Broadcast: "127.0.0.1", Timeout: 2 * time.Second})
	if err != nil || got.UID != "UID-A" {
		t.Errorf("broadcast search: %+v %v", got, err)
	}
	// A UID filter that does not match must end in ErrCameraNotFound.
	_, err = Search(ctx, SearchOptions{UID: "OTHER", Port: port, Broadcast: "127.0.0.1", Timeout: 300 * time.Millisecond})
	if err != ErrCameraNotFound {
		t.Errorf("err = %v, want ErrCameraNotFound", err)
	}
	// Cancelling the parent context aborts quickly with the context error.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = Search(cctx, SearchOptions{UID: "OTHER", Port: port, Broadcast: "127.0.0.1"}); err != context.Canceled {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}
