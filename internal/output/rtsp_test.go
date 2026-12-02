package output

import (
	"bytes"
	"image/jpeg"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/pion/rtp"

	"iwfcam-bridge/internal/media"
)

// recorder is an in-process RTSP server that accepts a publisher and records
// the descriptions and RTP packets it receives.
type recorder struct {
	mu    sync.Mutex
	desc  *description.Session
	video []*rtp.Packet
	audio []*rtp.Packet
	ready chan struct{}
}

func (r *recorder) OnAnnounce(ctx *gortsplib.ServerHandlerOnAnnounceCtx) (*base.Response, error) {
	r.mu.Lock()
	r.desc = ctx.Description
	r.mu.Unlock()
	return &base.Response{StatusCode: base.StatusOK}, nil
}

func (r *recorder) OnSetup(ctx *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return &base.Response{StatusCode: base.StatusOK}, nil, nil
}

func (r *recorder) OnRecord(ctx *gortsplib.ServerHandlerOnRecordCtx) (*base.Response, error) {
	ctx.Session.OnPacketRTPAny(func(medi *description.Media, _ format.Format, pkt *rtp.Packet) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if medi.Type == description.MediaTypeVideo {
			r.video = append(r.video, pkt)
		} else {
			r.audio = append(r.audio, pkt)
		}
	})
	close(r.ready)
	return &base.Response{StatusCode: base.StatusOK}, nil
}

// startServer starts the recorder on a free loopback port and returns its URL.
func startServer(t *testing.T) (*recorder, string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	rec := &recorder{ready: make(chan struct{})}
	srv := &gortsplib.Server{Handler: rec, RTSPAddress: addr}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	return rec, "rtsp://" + addr + "/cam"
}

// TestRTSPPublishMJPEGAndAudio publishes frames and audio to an in-process
// server and checks the announced tracks and the depacketised JPEG.
func TestRTSPPublishMJPEGAndAudio(t *testing.T) {
	rec, url := startServer(t)
	sink, err := NewRTSP(RTSPOptions{URL: url, Audio: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	select {
	case <-rec.ready:
	case <-time.After(3 * time.Second):
		t.Fatal("server never reached RECORD")
	}

	jpg := testJPEG(t, 64, 48)
	if err := sink.WriteVideo(media.Video{Codec: media.CodecMJPEG, Data: jpg, PTS: 40 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	pcmu := bytes.Repeat([]byte{0xFF}, 1025)
	if err := sink.WriteAudio(media.Audio{PCMU: pcmu}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rec.mu.Lock()
		nv, na := len(rec.video), len(rec.audio)
		rec.mu.Unlock()
		if nv > 0 && na >= 7 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()

	if rec.desc == nil || len(rec.desc.Medias) != 2 {
		t.Fatalf("announced medias: %+v", rec.desc)
	}
	if _, ok := rec.desc.Medias[0].Formats[0].(*format.MJPEG); !ok {
		t.Errorf("first track is %T, want MJPEG", rec.desc.Medias[0].Formats[0])
	}
	g711, ok := rec.desc.Medias[1].Formats[0].(*format.G711)
	if !ok || !g711.MULaw || g711.ClockRate() != 8000 {
		t.Errorf("second track is %+v, want PCMU 8 kHz", rec.desc.Medias[1].Formats[0])
	}
	if len(rec.audio) != 7 { // 1025 samples = 6 * 160 + 65
		t.Errorf("audio packets = %d, want 7", len(rec.audio))
	}

	// Depacketise the video and decode it: the picture must survive.
	dec, err := (&format.MJPEG{}).CreateDecoder()
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	for _, p := range rec.video {
		if out, err = dec.Decode(p); err == nil && out != nil {
			break
		}
	}
	img, err := jpeg.Decode(bytes.NewReader(out))
	if err != nil || img.Bounds().Dx() != 64 || img.Bounds().Dy() != 48 {
		t.Fatalf("decoded JPEG: %v %v", err, img)
	}
}

// TestRTSPVideoOnly checks that no audio track is announced without Audio.
func TestRTSPVideoOnly(t *testing.T) {
	rec, url := startServer(t)
	sink, err := NewRTSP(RTSPOptions{URL: url})
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	<-rec.ready
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.desc.Medias) != 1 {
		t.Errorf("medias = %d, want 1", len(rec.desc.Medias))
	}
}

// TestRTSPConnectFailure expects an error when nothing listens.
func TestRTSPConnectFailure(t *testing.T) {
	if _, err := NewRTSP(RTSPOptions{URL: "rtsp://127.0.0.1:1/x"}); err == nil {
		t.Error("connect to a closed port succeeded")
	}
}
