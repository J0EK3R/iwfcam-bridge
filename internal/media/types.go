// Package media holds the codec-neutral frame types passed from the camera
// session to the output sinks, plus the audio conversion (IMA-ADPCM -> PCM ->
// G.711 mu-law).
package media

import "time"

// Codec identifies the video codec of a Video frame.
type Codec int

const (
	// CodecMJPEG is a baseline JPEG image per frame.
	CodecMJPEG Codec = iota + 1
	// CodecH264 is H.264 in Annex-B form (not supported yet, see the README).
	CodecH264
)

// String returns a human readable codec name.
func (c Codec) String() string {
	switch c {
	case CodecMJPEG:
		return "MJPEG"
	case CodecH264:
		return "H264"
	default:
		return "unknown"
	}
}

// Video is one complete video frame.
type Video struct {
	Codec         Codec
	Data          []byte        // JPEG bytes for MJPEG (SOI ... EOI, no trailer)
	PTS           time.Duration // presentation time, monotonic over reconnects
	Width, Height int
}

// Audio is a chunk of G.711 mu-law audio, 8 kHz mono, one byte per sample.
type Audio struct {
	PCMU []byte
	PTS  time.Duration
}

// AudioSampleRate is the sample rate of the camera audio and of the output.
const AudioSampleRate = 8000
