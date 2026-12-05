package bridge

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"io"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"iwfcam-bridge/internal/fakecam"
	"iwfcam-bridge/internal/media"
	"iwfcam-bridge/internal/protocol"
)

// recSink records everything written to it.
type recSink struct {
	mu    sync.Mutex
	video []media.Video
	audio []media.Audio
	fail  error
}

func (s *recSink) WriteVideo(v media.Video) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.video = append(s.video, v)
	return s.fail
}

func (s *recSink) WriteAudio(a media.Audio) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.audio = append(s.audio, a)
	return nil
}

func (s *recSink) Close() error { return nil }

func (s *recSink) counts() (v, a int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.video), len(s.audio)
}

// quietLogger discards log output of the code under test.
func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// bridgeConfig returns a fast configuration for the fake camera.
func bridgeConfig(cam *fakecam.Cam, pwd string, sink *recSink) Config {
	b := protocol.NewBackoff()
	b.Min, b.Max = 30*time.Millisecond, 100*time.Millisecond
	return Config{
		Sink: sink, Logger: quietLogger(), Backoff: b,
		Session: protocol.Config{
			IP: netip.MustParseAddr("127.0.0.1"), Password: pwd, Audio: true,
			SearchPort: cam.SearchPort(), SearchTimeout: 500 * time.Millisecond,
			LoginInterval: 100 * time.Millisecond, Heartbeat: 50 * time.Millisecond,
			LiveRetry: 200 * time.Millisecond, Silence: 400 * time.Millisecond,
		},
	}
}

func startBridge(t *testing.T, cfg Config) (cancel func() error) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	return func() error {
		stop()
		select {
		case err := <-done:
			return err
		case <-time.After(3 * time.Second):
			t.Fatal("bridge did not stop")
			return nil
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(4 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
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

// TestBridgeDeliversVideoAndAudio checks order, PTS and audio conversion.
func TestBridgeDeliversVideoAndAudio(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "pw", AcceptHashed: true})
	sink := &recSink{}
	stop := startBridge(t, bridgeConfig(cam, "pw", sink))
	waitFor(t, "media", func() bool { v, a := sink.counts(); return v >= 6 && a >= 3 })
	if err := stop(); err != nil {
		t.Fatalf("Run = %v, want nil on cancel", err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for i, v := range sink.video {
		if i > 0 && v.PTS <= sink.video[i-1].PTS {
			t.Fatalf("video PTS not increasing at %d: %v then %v", i, sink.video[i-1].PTS, v.PTS)
		}
		if _, err := jpeg.Decode(bytes.NewReader(v.Data)); err != nil {
			t.Fatalf("frame %d is not a JPEG: %v", i, err)
		}
	}
	if v := sink.video[1]; v.PTS-sink.video[0].PTS != 20*time.Millisecond {
		t.Errorf("frame step = %v, want the 20 ms camera period", v.PTS-sink.video[0].PTS)
	}
	for i, a := range sink.audio {
		if len(a.PCMU) != media.ADPCMBlockSamples {
			t.Fatalf("audio %d has %d samples, want 1025", i, len(a.PCMU))
		}
		if i > 0 && a.PTS <= sink.audio[i-1].PTS {
			t.Fatalf("audio PTS not increasing")
		}
	}
	// 1025 samples at 8 kHz = 128.125 ms between consecutive blocks.
	if d := sink.audio[1].PTS - sink.audio[0].PTS; d < 128*time.Millisecond || d > 129*time.Millisecond {
		t.Errorf("audio step = %v, want ~128 ms", d)
	}
}

// TestBridgeSinkFailureIsFatal expects the sink error to end Run.
func TestBridgeSinkFailureIsFatal(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "pw", AcceptHashed: true})
	boom := errors.New("pipe closed")
	err := Run(context.Background(), bridgeConfig(cam, "pw", &recSink{fail: boom}))
	var se *SinkError
	if !errors.As(err, &se) || !errors.Is(err, boom) {
		t.Errorf("err = %v, want SinkError(pipe closed)", err)
	}
}

// TestBridgeStopsAfterRepeatedAuthFailures checks the lock-out protection.
func TestBridgeStopsAfterRepeatedAuthFailures(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "right", AcceptHashed: true})
	err := Run(context.Background(), bridgeConfig(cam, "wrong", &recSink{}))
	if !errors.Is(err, ErrTooManyAuthFailures) {
		t.Fatalf("err = %v", err)
	}
	if n := len(cam.SeenPasswords()); n != 6 { // 3 rounds x (hashed + plain)
		t.Errorf("login requests = %d, want 6", n)
	}
}

// TestBridgeSurvivesCameraReboot checks that output continues on the new
// session port and the timeline keeps increasing.
func TestBridgeSurvivesCameraReboot(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "pw", AcceptHashed: true})
	sink := &recSink{}
	stop := startBridge(t, bridgeConfig(cam, "pw", sink))
	waitFor(t, "first frames", func() bool { v, _ := sink.counts(); return v >= 3 })

	cam.SetSilent(true)
	if err := cam.Reboot(); err != nil {
		t.Fatal(err)
	}
	before, _ := sink.counts()
	waitFor(t, "frames after reboot", func() bool { v, _ := sink.counts(); return v >= before+5 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for i := 1; i < len(sink.video); i++ {
		if sink.video[i].PTS <= sink.video[i-1].PTS {
			t.Fatalf("PTS went backwards at %d across the reboot", i)
		}
	}
}

// TestConverterTimelineAcrossSessions drives the converter directly.
func TestConverterTimelineAcrossSessions(t *testing.T) {
	sink := &recSink{}
	c := newConverter(sink, quietLogger())
	jpg := fakecam.TestJPEG(1)
	frame := func(ms uint32) *protocol.Frame {
		p := append(append([]byte{}, jpg...), 0, 0, 0, 0, 0)
		// trailer: pad byte + u32 LE JPEG length
		n := len(jpg)
		p[len(jpg)+1], p[len(jpg)+2], p[len(jpg)+3], p[len(jpg)+4] = byte(n), byte(n>>8), byte(n>>16), byte(n>>24)
		return &protocol.Frame{Payload: p, Header: protocol.FrameHeader{TimestampMS: ms, Width: 64, Height: 48}}
	}
	c.newSession()
	for _, ms := range []uint32{5000, 5050, 5100} {
		if err := c.OnVideo(frame(ms)); err != nil {
			t.Fatal(err)
		}
	}
	// The camera rebooted: its clock restarts near zero.
	c.newSession()
	for _, ms := range []uint32{10, 60} {
		if err := c.OnVideo(frame(ms)); err != nil {
			t.Fatal(err)
		}
	}
	want := []time.Duration{0, 50, 100, 200, 250} // ms: 100 ms reconnect gap after 100
	for i, v := range sink.video {
		if v.PTS != want[i]*time.Millisecond {
			t.Errorf("frame %d PTS = %v, want %v", i, v.PTS, want[i]*time.Millisecond)
		}
	}
}

// TestConverterRejectsH264 returns the unsupported-codec error.
func TestConverterRejectsH264(t *testing.T) {
	c := newConverter(&recSink{}, quietLogger())
	err := c.OnVideo(&protocol.Frame{Payload: []byte{0, 0, 0, 1, 0x67, 1, 2, 3}})
	if !errors.Is(err, ErrUnsupportedCodec) || fatalError(err) == nil {
		t.Errorf("err = %v, want fatal ErrUnsupportedCodec", err)
	}
}

// TestConverterDropsGarbage keeps undecodable frames away from the sink.
func TestConverterDropsGarbage(t *testing.T) {
	sink := &recSink{}
	c := newConverter(sink, quietLogger())
	if err := c.OnVideo(&protocol.Frame{Payload: []byte("not a picture")}); err != nil {
		t.Fatal(err)
	}
	if err := c.OnAudio(&protocol.AudioPacket{Data: []byte{1, 2, 3}}); err != nil {
		t.Fatal(err)
	}
	if v, a := sink.counts(); v != 0 || a != 0 {
		t.Errorf("sink got %d video and %d audio", v, a)
	}
}

// candidateConfig is bridgeConfig without a configured password: the 8888 / empty candidates.
func candidateConfig(cam *fakecam.Cam, sink *recSink) Config {
	c := bridgeConfig(cam, "", sink)
	c.Session.Passwords = []string{protocol.DefaultCameraPassword, ""}
	return c
}

// TestBridgeDefaultPasswordCandidates covers a camera that still uses 8888 and one
// with an empty password: both are found, and after a reconnect only the
// accepted candidate is sent.
func TestBridgeDefaultPasswordCandidates(t *testing.T) {
	for _, pw := range []string{"8888", ""} {
		cam := newCam(t, fakecam.Config{Password: pw, AcceptHashed: true, AcceptPlain: true})
		sink := &recSink{}
		stop := startBridge(t, candidateConfig(cam, sink))
		waitFor(t, "frames", func() bool { v, _ := sink.counts(); return v >= 3 })
		before := len(cam.SeenPasswords())
		if err := cam.Reboot(); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "relogin", func() bool { return len(cam.SeenPasswords()) > before })
		if err := stop(); err != nil {
			t.Fatal(err)
		}
		// After the reboot only the accepted candidate (hashed or plain form) may be sent.
		for _, f := range cam.SeenPasswords()[before:] {
			if f != pw && f != protocol.HashedPassword(pw) {
				t.Errorf("pw %q: unexpected login field %q after success", pw, f)
			}
		}
	}
}

// TestBridgeDefaultCandidatesFatal: a camera with another password is fatal only
// after 3 rounds of 4 attempts (8888 hashed/plain, empty hashed/plain).
func TestBridgeDefaultCandidatesFatal(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "other", AcceptHashed: true, AcceptPlain: true})
	err := Run(context.Background(), candidateConfig(cam, &recSink{}))
	if !errors.Is(err, ErrTooManyAuthFailures) {
		t.Fatalf("err = %v", err)
	}
	if n := len(cam.SeenPasswords()); n != 12 {
		t.Errorf("login requests = %d, want 12 (3 rounds x 4)", n)
	}
}

// logBuf is a concurrency-safe log capture.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// count returns how often substr occurs in the captured log.
func (l *logBuf) count(substr string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.b.String(), substr)
}

// TestBridgeLogsDefaultPasswordAtLogin: the warning appears while the session
// is still running (not only when it ends), and only once.
func TestBridgeLogsDefaultPasswordAtLogin(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true, AcceptPlain: true})
	sink := &recSink{}
	logs := &logBuf{}
	cfg := candidateConfig(cam, sink)
	cfg.Logger = slog.New(slog.NewTextHandler(logs, nil))
	cfg.Session.Logger = nil
	stop := startBridge(t, cfg)
	waitFor(t, "frames", func() bool { v, _ := sink.counts(); return v >= 3 })
	if n := logs.count("factory default password 8888"); n != 1 {
		t.Errorf("warning count while running = %d, want 1", n)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// TestBridgeLogsVideoStreamAfterReconnect: the "video stream" line is written
// for every session.
func TestBridgeLogsVideoStreamAfterReconnect(t *testing.T) {
	cam := newCam(t, fakecam.Config{Password: "pw", AcceptHashed: true})
	sink := &recSink{}
	logs := &logBuf{}
	cfg := bridgeConfig(cam, "pw", sink)
	cfg.Logger = slog.New(slog.NewTextHandler(logs, nil))
	stop := startBridge(t, cfg)
	waitFor(t, "first frames", func() bool { v, _ := sink.counts(); return v >= 3 })
	cam.SetSilent(true)
	if err := cam.Reboot(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "second video stream line", func() bool { return logs.count("video stream") >= 2 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}
