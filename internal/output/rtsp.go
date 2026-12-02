// This file implements the RTSP publish sink. go2rtc starts the bridge with
// the URL of its own RTSP server; the bridge announces a video track (RTP/JPEG,
// payload type 26) and optionally an audio track (PCMU, payload type 0) and
// then pushes RTP packets into it.
package output

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"log/slog"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtpmjpeg"
	"github.com/pion/rtp"

	"iwfcam-bridge/internal/media"
)

const (
	videoClock       = 90000 // RTP clock of RTP/JPEG
	audioPayloadType = 0     // PCMU
	audioPacketBytes = 160   // 20 ms of 8 kHz mu-law per RTP packet
)

// RTSP publishes the media to an RTSP server.
type RTSP struct {
	client   gortsplib.Client
	videoMed *description.Media
	audioMed *description.Media // nil for video-only
	jpegEnc  *rtpmjpeg.Encoder
	log      *slog.Logger

	// RTP state: random timestamp offsets, packet counters of the audio stream.
	videoOffset uint32
	audioOffset uint32
	audioSeq    uint16
	audioSSRC   uint32
}

// RTSPOptions configures NewRTSP.
type RTSPOptions struct {
	URL    string // rtsp://host:port/path (go2rtc passes this as {output})
	Audio  bool   // announce an audio track
	Logger *slog.Logger
}

// NewRTSP connects to the server, announces the tracks and starts recording.
func NewRTSP(o RTSPOptions) (*RTSP, error) {
	mjpeg := &format.MJPEG{}
	r := &RTSP{log: o.Logger}
	if r.log == nil {
		r.log = slog.Default()
	}
	r.videoMed = &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{mjpeg}}
	medias := []*description.Media{r.videoMed}
	if o.Audio {
		r.audioMed = &description.Media{
			Type:    description.MediaTypeAudio,
			Formats: []format.Format{&format.G711{MULaw: true, SampleRate: media.AudioSampleRate, ChannelCount: 1}},
		}
		medias = append(medias, r.audioMed)
	}
	var err error
	if r.jpegEnc, err = mjpeg.CreateEncoder(); err != nil {
		return nil, err
	}
	r.videoOffset, r.audioOffset, r.audioSSRC = randU32(), randU32(), randU32()
	r.audioSeq = uint16(randU32())

	// TCP interleaved transport: reliable and independent of UDP ports, which
	// matters for containers; the server is normally on the same host.
	tcp := gortsplib.ProtocolTCP
	r.client = gortsplib.Client{Protocol: &tcp}
	if err := r.client.StartRecording(o.URL, &description.Session{Medias: medias}); err != nil {
		return nil, fmt.Errorf("rtsp publish: %w", err)
	}
	return r, nil
}

// WriteVideo packetises one JPEG frame (RFC 2435) and sends it.
func (r *RTSP) WriteVideo(v media.Video) error {
	if v.Codec != media.CodecMJPEG {
		return fmt.Errorf("rtsp output supports MJPEG only, got %s", v.Codec)
	}
	jpg, err := CanonicalJPEG(v.Data)
	if err != nil {
		r.log.Warn("dropping frame", "err", err) // a bad frame is not fatal
		return nil
	}
	pkts, err := r.jpegEnc.Encode(jpg)
	if err != nil {
		r.log.Warn("dropping frame", "err", err)
		return nil
	}
	ts := r.videoOffset + toClock(v.PTS, videoClock)
	for _, p := range pkts {
		p.Timestamp = ts
		if err := r.client.WritePacketRTP(r.videoMed, p); err != nil {
			return fmt.Errorf("rtsp write video: %w", err)
		}
	}
	return nil
}

// WriteAudio splits the mu-law samples into 20 ms RTP packets.
func (r *RTSP) WriteAudio(a media.Audio) error {
	if r.audioMed == nil {
		return nil
	}
	ts := r.audioOffset + toClock(a.PTS, media.AudioSampleRate)
	for off := 0; off < len(a.PCMU); off += audioPacketBytes {
		end := min(off+audioPacketBytes, len(a.PCMU))
		pkt := &rtp.Packet{
			Header: rtp.Header{
				Version: 2, PayloadType: audioPayloadType, SSRC: r.audioSSRC,
				SequenceNumber: r.audioSeq, Timestamp: ts + uint32(off),
			},
			Payload: a.PCMU[off:end],
		}
		r.audioSeq++
		if err := r.client.WritePacketRTP(r.audioMed, pkt); err != nil {
			return fmt.Errorf("rtsp write audio: %w", err)
		}
	}
	return nil
}

// Close stops the publish session.
func (r *RTSP) Close() error {
	r.client.Close()
	return nil
}

// toClock converts a duration to RTP clock ticks (wrapping at 32 bit).
func toClock(d time.Duration, rate int64) uint32 {
	sec := int64(d / time.Second)
	frac := int64(d % time.Second)
	return uint32(sec*rate + frac*rate/int64(time.Second))
}

// randU32 returns a random 32-bit value for RTP offsets and SSRCs.
func randU32() uint32 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint32(b[:])
}
