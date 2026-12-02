// This file implements the stdout sink: concatenated JPEG images (FF D8 ... FF
// D9 back to back), which go2rtc detects as an MJPEG stream. The format has no
// room for audio, so audio is dropped. Only image bytes may be written to the
// writer; all logging goes to stderr.
package output

import (
	"fmt"
	"io"

	"iwfcam-bridge/internal/media"
)

// Stdout writes raw MJPEG to w.
type Stdout struct {
	w io.Writer
}

// NewStdout returns a sink writing JPEG frames to w (normally os.Stdout).
func NewStdout(w io.Writer) *Stdout { return &Stdout{w: w} }

// WriteVideo writes the JPEG bytes of an MJPEG frame; other codecs are an error.
func (s *Stdout) WriteVideo(v media.Video) error {
	if v.Codec != media.CodecMJPEG {
		return fmt.Errorf("stdout output supports MJPEG only, got %s", v.Codec)
	}
	_, err := s.w.Write(v.Data)
	return err
}

// WriteAudio drops the audio: a raw JPEG stream cannot carry it.
func (s *Stdout) WriteAudio(media.Audio) error { return nil }

// Close does nothing; the writer belongs to the caller.
func (s *Stdout) Close() error { return nil }
