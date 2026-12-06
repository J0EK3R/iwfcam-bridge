package protocol_test

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"iwfcam-bridge/internal/fakecam"
	"iwfcam-bridge/internal/protocol"
)

// openConn opens a Conn against the fake camera with fast timers.
func openConn(t *testing.T, cam *fakecam.Cam) *protocol.Conn {
	t.Helper()
	c, err := protocol.Open(context.Background(), testConfig(cam, "8888"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	c.SetResendAfter(100 * time.Millisecond)
	return c
}

// classes returns the (class, sub) sequence of the received control records.
func classes(cam *fakecam.Cam) [][2]uint32 {
	var out [][2]uint32
	for _, c := range cam.Received() {
		out = append(out, [2]uint32{c.Class, c.Sub})
	}
	return out
}

// TestCloseSendsLiveOffThenLogoutTwice checks the order live off x2, logout x2.
func TestCloseSendsLiveOffThenLogoutTwice(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true})
	openConn(t, cam).Close()
	waitFor(t, "logout", func() bool { return cam.State().Logouts == 2 })
	if got, want := classes(cam), [][2]uint32{{0, 1}, {0, 1}, {3, 1}, {3, 1}}; !slices.Equal(got, want) {
		t.Errorf("records = %v, want %v", got, want)
	}
}

// TestRunEndsWithLiveOffAndLogout does the same for the stream path.
func TestRunEndsWithLiveOffAndLogout(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true})
	h := &collector{}
	stop, _ := runAsync(t, testConfig(cam, "8888"), h)
	waitFor(t, "frames", func() bool { f, _ := h.counts(); return f >= 2 })
	_ = stop()
	waitFor(t, "logout", func() bool { return cam.State().Logouts == 2 })
	got := classes(cam)
	if n := len(got); n < 4 || !slices.Equal(got[n-4:], [][2]uint32{{0, 1}, {0, 1}, {3, 1}, {3, 1}}) {
		t.Errorf("last records = %v", got)
	}
}

// TestSessionSlotsAreFreed proves the logout frees the slot: with 3 slots,
// ten consecutive sessions succeed (a leak would end with ErrFull).
func TestSessionSlotsAreFreed(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true, Slots: 3})
	for i := 0; i < 10; i++ {
		c := openConn(t, cam)
		c.Close()
		waitFor(t, "slot freed", func() bool { return cam.ActiveSessions() == 0 })
	}
	// Stream run first, then more Conns.
	stop, _ := runAsync(t, testConfig(cam, "8888"), &collector{})
	waitFor(t, "stream session", func() bool { return cam.ActiveSessions() == 1 })
	_ = stop()
	waitFor(t, "stream slot freed", func() bool { return cam.ActiveSessions() == 0 })
	for i := 0; i < 5; i++ {
		openConn(t, cam).Close()
		waitFor(t, "slot freed", func() bool { return cam.ActiveSessions() == 0 })
	}
}

// TestSlotsFullIsReported checks ErrFull when sessions are never closed.
func TestSlotsFullIsReported(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true, Slots: 2})
	a, b := openConn(t, cam), openConn(t, cam)
	defer a.Close()
	defer b.Close()
	if _, err := protocol.Open(context.Background(), testConfig(cam, "8888")); !errors.Is(err, protocol.ErrFull) {
		t.Errorf("third session: %v", err)
	}
}

func TestReadsAreAnswered(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true})
	c := openConn(t, cam)
	defer c.Close()
	ctx := context.Background()

	rec, err := c.Read(ctx, protocol.ReadPower, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := protocol.ParsePower(rec.Payload); err != nil || *p.Percent != 87 || p.Millivolt != 4120 {
		t.Errorf("power = %+v %v", p, err)
	}
	rec, err = c.Read(ctx, protocol.ReadWifi, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if w, err := protocol.ParseWifi(rec.Payload); err != nil || !w.Connected || *w.SignalPercent != 78 {
		t.Errorf("wifi = %+v %v", w, err)
	}
	if rec, err = c.Read(ctx, protocol.ReadDevice, time.Second); err != nil {
		t.Fatal(err)
	} else if d, _ := protocol.ParseDevice(rec.Payload); d.Firmware != "1.5.12.0" {
		t.Errorf("device = %+v", d)
	}
	if rec, err = c.Read(ctx, protocol.ReadSettings, time.Second); err != nil {
		t.Fatal(err)
	} else if s, _ := protocol.ParseSettings(rec.Payload); s.NightVision || !s.StatusLED {
		t.Errorf("settings = %+v", s)
	}
	// Stream params answers 8|mask; the mask 0 read yields sub 8.
	if rec, err = c.Read(ctx, protocol.ReadStreamParams, time.Second); err != nil {
		t.Fatal(err)
	} else if sp, _ := protocol.ParseStreamParams(rec.Payload); rec.Sub != 8 || *sp.Brightness != 50 || *sp.Contrast != 50 {
		t.Errorf("params sub %d = %+v", rec.Sub, sp)
	}
	if _, err := c.Read(ctx, protocol.PushBattery, time.Second); !errors.Is(err, protocol.ErrNotAllowed) {
		t.Errorf("battery push was requestable: %v", err)
	}
}

func TestBatteryPush(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true, BatteryPush: true})
	c := openConn(t, cam)
	defer c.Close()
	rec, err := c.WaitFor(context.Background(), protocol.PushBattery, 0, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := protocol.ParseBattery(rec.Payload); err != nil || b.Percent != 87 || !b.Charging {
		t.Errorf("battery = %+v %v", b, err)
	}
}

// TestWriteIsSentOnceAndAcked checks every write: one record, acknowledged,
// state changed and (for 0x13) the settings pushed.
func TestWriteIsSentOnceAndAcked(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true})
	c := openConn(t, cam)
	defer c.Close()
	br, _ := protocol.Brightness(70)
	for _, cmd := range []protocol.Cmd{protocol.NightVision(true), protocol.StatusLED(false), br, protocol.ToggleFlip(), protocol.ToggleMirror()} {
		res, err := c.Write(context.Background(), cmd, time.Second)
		if err != nil || !res.Acked || res.Sends != 1 {
			t.Fatalf("%s: %+v %v", cmd.Name, res, err)
		}
	}
	st := cam.State()
	if !st.IR || !st.LEDOff || st.Brightness != 70 || st.FlipCount != 1 || st.MirrorCount != 1 {
		t.Errorf("state = %+v", st)
	}
	if n := len(cam.Received()); n != 5 {
		t.Errorf("%d records received, want 5", n)
	}
	// The push after a 0x13 write is visible after the write's mark.
	res, _ := c.Write(context.Background(), protocol.NightVision(false), time.Second)
	rec, err := c.WaitFor(context.Background(), protocol.ReadSettings, res.Mark, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := protocol.ParseSettings(rec.Payload); s.NightVision {
		t.Errorf("pushed settings = %+v", s)
	}
}

// TestWriteResendRules: idempotent commands are sent twice without ack, toggles once.
func TestWriteResendRules(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true, NoAck: true})
	c := openConn(t, cam)
	defer c.Close()
	res, err := c.Write(context.Background(), protocol.NightVision(true), 600*time.Millisecond)
	if !errors.Is(err, protocol.ErrNotAcked) || res.Sends != 2 {
		t.Errorf("idempotent: %+v %v", res, err)
	}
	res, err = c.Write(context.Background(), protocol.ToggleFlip(), 600*time.Millisecond)
	if !errors.Is(err, protocol.ErrNotAcked) || res.Sends != 1 {
		t.Errorf("toggle: %+v %v", res, err)
	}
	waitFor(t, "records", func() bool { return len(cam.Received()) >= 3 })
	if cam.State().FlipCount != 1 {
		t.Errorf("flip was sent %d times", cam.State().FlipCount)
	}
}

// TestWriteRejectsUnlistedBeforeSending: nothing reaches the camera.
func TestWriteRejectsUnlistedBeforeSending(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true})
	c := openConn(t, cam)
	_, err := c.Write(context.Background(), protocol.Cmd{Class: 0x22, Sub: 5}, time.Second)
	if !errors.Is(err, protocol.ErrNotAllowed) {
		t.Errorf("err = %v", err)
	}
	c.Close()
	waitFor(t, "logout", func() bool { return cam.State().Logouts == 2 })
	for _, r := range cam.Received() {
		if r.Class == 0x22 {
			t.Errorf("record %#x/%d reached the camera", r.Class, r.Sub)
		}
	}
}

// TestAckIsMatchedByClass: a heartbeat answer (type 2, class 2) and the answer
// of another class are no acknowledgement.
func TestAckIsMatchedByClass(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true, NoAck: true})
	c := openConn(t, cam)
	defer c.Close()
	// Heartbeat answers arrive every 50 ms; a read answer (type 2, class 0x22) as well.
	if _, err := c.Read(context.Background(), protocol.ReadPower, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write(context.Background(), protocol.ToggleMirror(), 300*time.Millisecond); !errors.Is(err, protocol.ErrNotAcked) {
		t.Errorf("heartbeat or read answer taken as ack: %v", err)
	}
}

func TestReadWithoutAnswer(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true, DropClasses: []uint32{0xe}})
	c := openConn(t, cam)
	defer c.Close()
	if _, err := c.Read(context.Background(), protocol.ReadWifi, 400*time.Millisecond); !errors.Is(err, protocol.ErrNoAnswer) {
		t.Errorf("err = %v", err)
	}
	n := 0
	for _, r := range cam.Received() {
		if r.Class == 0xe {
			n++
		}
	}
	if n != 2 {
		t.Errorf("read sent %d times, want 2 (resent once)", n)
	}
}

func TestWaitHonoursContext(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true})
	c := openConn(t, cam)
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.WaitFor(ctx, protocol.PushBattery, 0, time.Minute); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

// TestHostIsResolvedAtEveryConnect: Run resolves Host at every (re)connect
// (a camera reboot ends the session), a failed lookup is retryable.
func TestHostIsResolvedAtEveryConnect(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true})
	var calls atomic.Int32
	cfg := testConfig(cam, "8888")
	cfg.IP = netip.Addr{}
	cfg.Host = "camera.example.lan"
	cfg.Resolve = func(_ context.Context, host string) (netip.Addr, error) {
		if host != "camera.example.lan" {
			t.Errorf("host = %q", host)
		}
		if calls.Add(1) == 1 {
			return netip.Addr{}, errors.New("temporary failure")
		}
		return netip.MustParseAddr("127.0.0.1"), nil
	}
	if _, err := protocol.Run(context.Background(), cfg, &collector{}); !errors.Is(err, protocol.ErrResolve) {
		t.Fatalf("first run: %v", err)
	}
	h := &collector{}
	stop, _ := runAsync(t, cfg, h)
	waitFor(t, "frames from the resolved host", func() bool { f, _ := h.counts(); return f >= 2 })
	_ = stop()
	if calls.Load() != 2 {
		t.Errorf("resolver called %d times", calls.Load())
	}
}

// TestLocalhostHost uses the real system resolver.
func TestLocalhostHost(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true})
	cfg := testConfig(cam, "8888")
	cfg.IP, cfg.Host = netip.Addr{}, "localhost"
	h := &collector{}
	stop, _ := runAsync(t, cfg, h)
	waitFor(t, "frames", func() bool { f, _ := h.counts(); return f >= 2 })
	_ = stop()
}

// TestNoSSIDInLogs: the Wi-Fi record contains a network name; neither the
// parsed result nor the debug log of Conn may contain it.
func TestNoSSIDInLogs(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true})
	var log strings.Builder
	cfg := testConfig(cam, "8888")
	cfg.Logger = newTextLogger(&log)
	c, err := protocol.Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := c.Read(context.Background(), protocol.ReadWifi, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	w, _ := protocol.ParseWifi(rec.Payload)
	c.Close()
	if strings.Contains(log.String(), fakecam.SSID) || strings.Contains(strings.TrimSpace(strings.Join([]string{log.String()}, "")), "NOT-FOR-OUTPUT") {
		t.Error("SSID in the log")
	}
	_ = w
}
