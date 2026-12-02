package output

import (
	"bytes"
	"testing"

	"iwfcam-bridge/internal/media"
)

// TestStdoutWritesOnlyJPEG checks that exactly the frame bytes reach the writer
// and that audio and foreign codecs are not written.
func TestStdoutWritesOnlyJPEG(t *testing.T) {
	var buf bytes.Buffer
	s := NewStdout(&buf)
	a, b := testJPEG(t, 32, 16), testJPEG(t, 64, 48)
	for _, f := range [][]byte{a, b} {
		if err := s.WriteVideo(media.Video{Codec: media.CodecMJPEG, Data: f}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.WriteAudio(media.Audio{PCMU: []byte{1, 2, 3}}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), append(append([]byte{}, a...), b...)) {
		t.Error("stdout does not contain exactly the concatenated frames")
	}
	if err := s.WriteVideo(media.Video{Codec: media.CodecH264}); err == nil {
		t.Error("H264 accepted")
	}
}
