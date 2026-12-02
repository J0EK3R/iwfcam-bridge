package protocol_test

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"net/netip"
	"sync"
	"testing"
	"time"

	"iwfcam-bridge/internal/fakecam"
	"iwfcam-bridge/internal/protocol"
)

// collector is a Handler that records everything it receives.
type collector struct {
	mu     sync.Mutex
	frames []*protocol.Frame
	audio  int
	fail   error // returned from OnVideo when set
}

func (c *collector) OnVideo(f *protocol.Frame) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frames = append(c.frames, f)
	return c.fail
}

func (c *collector) OnAudio(*protocol.AudioPacket) error {
	c.mu.Lock()
	c.audio++
	c.mu.Unlock()
	return nil
}

func (c *collector) counts() (frames, audio int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.frames), c.audio
}

// testConfig returns a fast session configuration for the fake camera.
func testConfig(cam *fakecam.Cam, pwd string) protocol.Config {
	return protocol.Config{
		IP: netip.MustParseAddr("127.0.0.1"), Password: pwd, Audio: true,
		SearchPort: cam.SearchPort(), SearchTimeout: time.Second,
		LoginInterval: 100 * time.Millisecond, Heartbeat: 50 * time.Millisecond,
		LiveRetry: 200 * time.Millisecond, Silence: 400 * time.Millisecond,
	}
}

// runAsync starts protocol.Run and returns a function that cancels and waits.
func runAsync(t *testing.T, cfg protocol.Config, h protocol.Handler) (stop func() error, done <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan error, 1)
	go func() { _, err := protocol.Run(ctx, cfg, h); ch <- err }()
	return func() error {
		cancel()
		select {
		case err := <-ch:
			return err
		case <-time.After(3 * time.Second):
			t.Fatal("Run did not return after cancel")
			return nil
		}
	}, ch
}

// waitFor polls cond for up to 3 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timeout waiting for %s", what)
}

func newCam(t *testing.T, cfg fakecam.Config) *fakecam.Cam {
	t.Helper()
	cam, err := fakecam.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cam.Close)
	return cam
}

// TestSessionStreamsAndStopsCleanly covers search, login, time sync, live,
// ACKs, heartbeat and the live-off request on cancel.
func TestSessionStreamsAndStopsCleanly(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true})
	h := &collector{}
	stop, _ := runAsync(t, testConfig(cam, "8888"), h)
	waitFor(t, "frames and audio", func() bool { f, a := h.counts(); return f >= 5 && a >= 2 })
	if err := stop(); err != nil {
		t.Fatalf("Run returned %v after cancel", err)
	}

	// Run has returned, but the fake camera handles the live-off datagram on
	// its own goroutine: wait until it has been recorded before inspecting.
	waitFor(t, "live-off request", func() bool {
		_, _, _, m, _ := cam.Snapshot()
		return len(m) >= 2 && m[len(m)-1] == 0
	})
	logins, beats, acks, masks, syncs := cam.Snapshot()
	if logins != 1 || syncs != 1 {
		t.Errorf("logins=%d timesyncs=%d, want 1 each", logins, syncs)
	}
	if beats < 1 {
		t.Errorf("heartbeats = %d", beats)
	}
	frames, audio := h.counts()
	if acks < frames {
		t.Errorf("ack items %d < frames %d (one ACK per frame expected)", acks, frames)
	}
	if len(masks) < 2 || masks[0] != 3 || masks[len(masks)-1] != 0 {
		t.Errorf("live masks = %v, want first 3 and last 0", masks)
	}
	if cam.SeenPasswords()[0] != "\t9e8040834b3a" {
		t.Errorf("login password field = %q", cam.SeenPasswords()[0])
	}
	// Every delivered frame is a valid JPEG once the trailer is stripped.
	for _, f := range h.frames[:3] {
		jpg, err := protocol.StripJPEGTrailer(f.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if img, err := jpeg.Decode(bytes.NewReader(jpg)); err != nil || img.Bounds().Dx() != 64 {
			t.Errorf("frame %d does not decode: %v", f.ID, err)
		}
	}
	_ = audio
}

// TestSessionVideoOnly requests only video when audio is off.
func TestSessionVideoOnly(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "x", AcceptHashed: true})
	cfg := testConfig(cam, "x")
	cfg.Audio = false
	h := &collector{}
	stop, _ := runAsync(t, cfg, h)
	waitFor(t, "frames", func() bool { f, _ := h.counts(); return f >= 3 })
	_ = stop()
	if _, _, _, masks, _ := cam.Snapshot(); masks[0] != 1 {
		t.Errorf("first live mask = %d, want 1", masks[0])
	}
	if _, a := h.counts(); a != 0 {
		t.Errorf("received %d audio packets without asking", a)
	}
}

// TestSessionWrongPasswordRetriesPlain checks the hashed -> plain fallback and
// finally ErrAuth.
func TestSessionWrongPasswordRetriesPlain(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "right", AcceptHashed: true, AcceptPlain: true})
	_, err := protocol.Run(context.Background(), testConfig(cam, "wrong"), &collector{})
	if !errors.Is(err, protocol.ErrAuth) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
	pw := cam.SeenPasswords()
	if len(pw) != 2 || pw[0][0] != '\t' || pw[1] != "wrong" {
		t.Errorf("login attempts = %q, want hashed then plain", pw)
	}
}

// TestSessionPlainOnlyCamera logs in with the plain fallback.
func TestSessionPlainOnlyCamera(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "pw", AcceptPlain: true})
	h := &collector{}
	stop, _ := runAsync(t, testConfig(cam, "pw"), h)
	waitFor(t, "frames", func() bool { f, _ := h.counts(); return f >= 2 })
	_ = stop()
	if pw := cam.SeenPasswords(); len(pw) != 2 || pw[1] != "pw" {
		t.Errorf("attempts = %q", pw)
	}
}

// TestSessionLoginResults maps the "full" result and a silent camera.
func TestSessionLoginResults(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "x", AcceptHashed: true, ForceResult: 2})
	if _, err := protocol.Run(context.Background(), testConfig(cam, "x"), &collector{}); !errors.Is(err, protocol.ErrFull) {
		t.Errorf("err = %v, want ErrFull", err)
	}
	// No camera at all: the search times out.
	cfg := testConfig(cam, "x")
	cfg.SearchPort = 9 // nothing answers there
	cfg.SearchTimeout = 300 * time.Millisecond
	if _, err := protocol.Run(context.Background(), cfg, &collector{}); !errors.Is(err, protocol.ErrCameraNotFound) {
		t.Errorf("err = %v, want ErrCameraNotFound", err)
	}
}

// TestSessionBroadcastSearch finds the camera without a configured IP.
func TestSessionBroadcastSearch(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "x", AcceptHashed: true})
	cfg := testConfig(cam, "x")
	cfg.IP = netip.Addr{}
	cfg.Broadcast = "127.0.0.1" // stand-in for the LAN broadcast address
	cfg.UID = "FAKE-UID-0001"
	h := &collector{}
	stop, _ := runAsync(t, cfg, h)
	waitFor(t, "frames", func() bool { f, _ := h.counts(); return f >= 2 })
	_ = stop()
}

// TestSessionSilenceThenRebootFindsNewPort checks the watchdog and that a new
// search after a camera reboot picks up the new session port.
func TestSessionSilenceThenRebootFindsNewPort(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "x", AcceptHashed: true})
	cfg := testConfig(cam, "x")
	h := &collector{}
	stop, done := runAsync(t, cfg, h)
	waitFor(t, "frames", func() bool { f, _ := h.counts(); return f >= 2 })
	oldPort := cam.SessionPort()

	cam.SetSilent(true) // camera hangs: nothing arrives any more
	select {
	case err := <-done:
		if !errors.Is(err, protocol.ErrSilence) {
			t.Fatalf("err = %v, want ErrSilence", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("silence watchdog did not fire")
	}
	_ = stop

	if err := cam.Reboot(); err != nil {
		t.Fatal(err)
	}
	if cam.SessionPort() == oldPort {
		t.Skip("OS reused the same port") // practically impossible
	}
	h2 := &collector{}
	var res protocol.Result
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan error, 1)
	go func() { var err error; res, err = protocol.Run(ctx, cfg, h2); ch <- err }()
	waitFor(t, "frames after reboot", func() bool { f, _ := h2.counts(); return f >= 2 })
	cancel()
	<-ch
	if int(res.Camera.Port) != cam.SessionPort() {
		t.Errorf("session used port %d, camera is on %d", res.Camera.Port, cam.SessionPort())
	}
}

// TestSessionRerequestsLive checks that live is requested again while no video arrives.
func TestSessionRerequestsLive(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "x", AcceptHashed: true, FramePeriod: time.Hour})
	cfg := testConfig(cam, "x")
	cfg.LiveRetry = 100 * time.Millisecond
	cfg.Silence = 5 * time.Second
	stop, _ := runAsync(t, cfg, &collector{})
	waitFor(t, "live re-requests", func() bool { _, _, _, m, _ := cam.Snapshot(); return len(m) >= 3 })
	_ = stop()
}

// TestSessionDropsIncompleteFrame loses one fragment; the stream goes on.
func TestSessionDropsIncompleteFrame(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "x", AcceptHashed: true, FragmentBytes: 400})
	cfg := testConfig(cam, "x")
	cfg.Stats = &protocol.Stats{}
	h := &collector{}
	cam.DropNextFragment()
	stop, _ := runAsync(t, cfg, h)
	waitFor(t, "frames", func() bool { f, _ := h.counts(); return f >= 6 })
	_ = stop()
	if cfg.Stats.FramesDropped.Load() < 1 {
		t.Errorf("dropped = %d, want >= 1", cfg.Stats.FramesDropped.Load())
	}
}

// TestSessionHandlerErrorEndsRun makes sure a sink failure is returned.
func TestSessionHandlerErrorEndsRun(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "x", AcceptHashed: true})
	boom := errors.New("sink broke")
	h := &collector{fail: boom}
	_, err := protocol.Run(context.Background(), testConfig(cam, "x"), h)
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want the handler error", err)
	}
	// The stream was still switched off.
	waitFor(t, "live off", func() bool { _, _, _, m, _ := cam.Snapshot(); return len(m) > 0 && m[len(m)-1] == 0 })
}
