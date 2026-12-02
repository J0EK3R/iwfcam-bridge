package protocol

import (
	"encoding/binary"
	"testing"
	"time"
)

// FuzzParseMedia feeds arbitrary records to the media decoder; it must never panic
// and decoded slices must stay inside the record.
func FuzzParseMedia(f *testing.F) {
	f.Add(buildVideoRecord(1, 2, 0, &FrameHeader{Length: 10, Count: 1}, []byte{1, 2, 3}))
	f.Add(buildVideoRecord(1, 2, 1, nil, []byte{1}))
	f.Add(buildAudioRecord(1, 3, 4, make([]byte, 16), false))
	f.Fuzz(func(t *testing.T, rec []byte) {
		m, err := ParseMedia(rec)
		if err != nil {
			return
		}
		if m.Video != nil && len(m.Video.Data) > len(rec) || m.Audio != nil && len(m.Audio.Data) > len(rec) {
			t.Fatal("decoded data longer than the record")
		}
	})
}

// FuzzParseSearchReply feeds arbitrary datagrams to the search reply parser.
func FuzzParseSearchReply(f *testing.F) {
	f.Add([]byte("1TEG\x0c\x00\x44\x00"))
	f.Add(make([]byte, 80))
	f.Fuzz(func(t *testing.T, dg []byte) { _, _ = ParseSearchReply(dg) })
}

// FuzzReassembler drives the reassembler with arbitrary fragment sequences. Each
// input byte group encodes one fragment: id, index, count and a header flag.
func FuzzReassembler(f *testing.F) {
	f.Add([]byte{1, 0, 2, 1, 1, 1, 2, 0})
	f.Fuzz(func(t *testing.T, in []byte) {
		r := NewReassembler()
		now := time.Unix(0, 0)
		for len(in) >= 4 {
			frag := &VideoFragment{FrameID: uint16(in[0]), Index: uint16(in[1]), Data: []byte{in[3]}}
			if in[3]&1 == 0 {
				frag.Header = &FrameHeader{Length: uint32(in[3]) + 1, Count: uint32(in[2]), TimestampMS: binary.LittleEndian.Uint32([]byte{in[0], in[1], in[2], in[3]})}
			}
			if fr := r.Add(frag, now); fr != nil && len(fr.Payload) != int(fr.Header.Length) {
				t.Fatal("payload length differs from the header")
			}
			now = now.Add(100 * time.Millisecond)
			in = in[4:]
		}
	})
}
