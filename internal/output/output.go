// Package output contains the sinks that deliver the camera media to go2rtc:
// RTSP publish (video and audio) and raw MJPEG on stdout (video only).
package output

import "iwfcam-bridge/internal/media"

// Sink receives the media produced by the bridge. Implementations are used by
// one goroutine at a time. A write error is fatal for the bridge process: go2rtc
// restarts the exec source, which is cheaper than repairing a broken pipe.
type Sink interface {
	// WriteVideo delivers one complete video frame.
	WriteVideo(v media.Video) error
	// WriteAudio delivers G.711 mu-law audio (ignored by video-only sinks).
	WriteAudio(a media.Audio) error
	// Close releases the sink.
	Close() error
}
