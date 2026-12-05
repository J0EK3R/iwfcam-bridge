// This file converts protocol frames into media frames: codec detection, JPEG
// trailer removal, audio decoding and a continuous timeline across reconnects.
package bridge

import (
	"bytes"
	"log/slog"
	"time"

	"iwfcam-bridge/internal/media"
	"iwfcam-bridge/internal/output"
	"iwfcam-bridge/internal/protocol"
)

// Timeline constants.
const (
	reconnectGap  = 100 * time.Millisecond // PTS gap inserted after a reconnect
	audioResync   = 250 * time.Millisecond // resync audio to the camera clock beyond this drift
	minVideoStep  = time.Millisecond       // smallest forward step of video PTS
	maxBadWarning = 5                      // warnings logged for undecodable payloads
)

// converter implements protocol.Handler on top of an output sink.
type converter struct {
	sink output.Sink
	log  *slog.Logger

	// Timeline: output time = base + (camera ms - epoch). A new session starts
	// a new epoch just after the last output time, so PTS stays monotonic even
	// when the camera clock restarted.
	base      time.Duration
	epoch     uint32
	haveEpoch bool
	lastVideo time.Duration
	lastOut   time.Duration // highest PTS handed to the sink (audio or video)
	audioNext time.Duration // expected PTS of the next audio block
	haveAudio bool

	loggedCodec bool
	badFrames   int
}

// newConverter returns a converter writing to sink.
func newConverter(sink output.Sink, log *slog.Logger) *converter {
	return &converter{sink: sink, log: log}
}

// newSession is called before every (re)connect.
func (c *converter) newSession() {
	c.loggedCodec = false
	c.haveEpoch = false
	c.haveAudio = false
	c.base = 0
	if c.lastOut > 0 {
		c.base = c.lastOut + reconnectGap
	}
}

// pts maps a camera timestamp (ms) to the output timeline.
func (c *converter) pts(ms uint32) time.Duration {
	if !c.haveEpoch {
		c.epoch, c.haveEpoch = ms, true
	}
	// int32 difference handles the 32-bit wrap of the camera counter; frames
	// slightly older than the epoch (audio before video) clamp to zero.
	d := time.Duration(int32(ms-c.epoch)) * time.Millisecond
	return c.base + max(d, 0)
}

// OnVideo converts and forwards one frame.
func (c *converter) OnVideo(f *protocol.Frame) error {
	codec := detectCodec(f.Payload)
	switch codec {
	case media.CodecH264:
		return ErrUnsupportedCodec
	case media.CodecMJPEG:
	default:
		c.warnBad("video frame with unknown content dropped", f.ID)
		return nil
	}
	jpg, err := protocol.StripJPEGTrailer(f.Payload)
	if err != nil {
		c.warnBad("invalid JPEG frame dropped", f.ID)
		return nil
	}
	if !c.loggedCodec { // reset per session: logged after every (re)connect
		c.loggedCodec = true
		c.log.Info("video stream", "codec", codec, "width", f.Header.Width, "height", f.Header.Height)
	}
	pts := c.pts(f.Header.TimestampMS)
	if c.lastVideo > 0 && pts <= c.lastVideo {
		pts = c.lastVideo + minVideoStep // keep the RTP timestamps strictly increasing
	}
	c.lastVideo = pts
	c.lastOut = max(c.lastOut, pts)
	return wrapSink(c.sink.WriteVideo(media.Video{
		Codec: codec, Data: jpg, PTS: pts, Width: int(f.Header.Width), Height: int(f.Header.Height),
	}))
}

// OnAudio decodes an ADPCM block and forwards it as PCMU.
func (c *converter) OnAudio(a *protocol.AudioPacket) error {
	pcm, err := media.DecodeADPCMBlock(a.Data)
	if err != nil {
		c.warnBad("audio block dropped", a.FrameID)
		return nil
	}
	tsPTS := c.pts(a.TimestampMS)
	pts := c.audioNext
	// Use the continuous sample clock; fall back to the camera timestamp at the
	// start and when the two drift apart (lost packets).
	if !c.haveAudio || absDuration(pts-tsPTS) > audioResync {
		pts = tsPTS
		c.haveAudio = true
	}
	c.audioNext = pts + time.Duration(len(pcm))*time.Second/media.AudioSampleRate
	c.lastOut = max(c.lastOut, pts)
	return wrapSink(c.sink.WriteAudio(media.Audio{PCMU: media.PCMToMuLaw(pcm), PTS: pts}))
}

// warnBad logs undecodable payloads, but only the first few times.
func (c *converter) warnBad(msg string, id any) {
	c.badFrames++
	if c.badFrames <= maxBadWarning {
		c.log.Warn(msg, "id", id)
	}
}

// detectCodec sniffs the codec from the first bytes of a frame payload.
func detectCodec(p []byte) media.Codec {
	switch {
	case bytes.HasPrefix(p, []byte{0xFF, 0xD8}):
		return media.CodecMJPEG
	case bytes.HasPrefix(p, []byte{0, 0, 0, 1}), bytes.HasPrefix(p, []byte{0, 0, 1}):
		return media.CodecH264 // Annex-B start code
	}
	return 0
}

// wrapSink marks a sink failure as fatal.
func wrapSink(err error) error {
	if err == nil {
		return nil
	}
	return &SinkError{Err: err}
}

// absDuration returns |d|.
func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
