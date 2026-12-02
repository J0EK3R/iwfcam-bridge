package protocol

import (
	"encoding/binary"
	"testing"
)

// buildVideoRecord builds a type-3 video record exactly as documented.
func buildVideoRecord(session uint32, id, idx uint16, hdr *FrameHeader, data []byte) []byte {
	b := binary.LittleEndian.AppendUint32(nil, session)
	b = binary.LittleEndian.AppendUint16(b, 1) // flags
	b = binary.LittleEndian.AppendUint16(b, 0) // subtype video
	b = binary.LittleEndian.AppendUint16(b, id)
	b = binary.LittleEndian.AppendUint16(b, idx)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(data)))
	if hdr != nil {
		b = binary.LittleEndian.AppendUint32(b, hdr.Length)
		b = binary.LittleEndian.AppendUint32(b, hdr.Count)
		b = binary.LittleEndian.AppendUint16(b, hdr.Width)
		b = binary.LittleEndian.AppendUint16(b, hdr.Height)
		b = binary.LittleEndian.AppendUint32(b, hdr.TimestampMS)
	}
	return buildRecord(RecordMedia, append(b, data...))
}

// buildAudioRecord builds a type-3 audio record.
func buildAudioRecord(session uint32, id, ts uint32, data []byte, opus bool) []byte {
	b := binary.LittleEndian.AppendUint32(nil, session)
	flags := uint16(1)
	if opus {
		flags = 2
	}
	b = binary.LittleEndian.AppendUint16(b, flags)
	b = binary.LittleEndian.AppendUint16(b, 1)
	b = binary.LittleEndian.AppendUint32(b, id)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(data)))
	b = binary.LittleEndian.AppendUint32(b, ts)
	return buildRecord(RecordMedia, append(b, data...))
}

func TestParseVideoRecord(t *testing.T) {
	hdr := &FrameHeader{Length: 2000, Count: 2, Width: 640, Height: 480, TimestampMS: 4242}
	rec := buildVideoRecord(2, 77, 0, hdr, []byte{9, 8, 7})
	m, err := ParseMedia(rec)
	if err != nil || m.Video == nil {
		t.Fatalf("err %v", err)
	}
	if m.Video.FrameID != 77 || m.Video.Index != 0 || *m.Video.Header != *hdr || string(m.Video.Data) != "\t\b\a" {
		t.Errorf("fragment = %+v", m.Video)
	}
	// Fragment 0 starts its data at 0x28, later fragments at 0x18.
	if rec[0x28] != 9 {
		t.Error("data offset of fragment 0 is not 0x28")
	}
	rec = buildVideoRecord(2, 77, 1, nil, []byte{5, 6})
	if rec[0x18] != 5 {
		t.Error("data offset of fragment 1 is not 0x18")
	}
	m, err = ParseMedia(rec)
	if err != nil || m.Video.Header != nil || m.Video.Index != 1 || len(m.Video.Data) != 2 {
		t.Errorf("fragment 1 = %+v %v", m.Video, err)
	}
}

func TestParseAudioRecord(t *testing.T) {
	data := make([]byte, 516)
	data[0] = 0xAB
	m, err := ParseMedia(buildAudioRecord(2, 5, 1234, data, false))
	if err != nil || m.Audio == nil || m.Audio.TimestampMS != 1234 || len(m.Audio.Data) != 516 || m.Audio.Data[0] != 0xAB {
		t.Fatalf("audio = %+v err %v", m.Audio, err)
	}
	if _, err := ParseMedia(buildAudioRecord(2, 5, 1, data, true)); err != ErrOpusAudio {
		t.Errorf("opus err = %v", err)
	}
}

func TestParseMediaMalformed(t *testing.T) {
	good := buildVideoRecord(2, 1, 0, &FrameHeader{Length: 10, Count: 1}, []byte{1, 2, 3})
	for n := 0; n < len(good); n++ { // every truncation must fail cleanly or parse
		_, _ = ParseMedia(good[:n])
	}
	if _, err := ParseMedia(good[:len(good)-1]); err == nil {
		t.Error("truncated chunk accepted")
	}
	huge := buildVideoRecord(2, 1, 1, nil, []byte{1})
	binary.LittleEndian.PutUint32(huge[0x14:], 0xFFFFFFFF)
	if _, err := ParseMedia(huge); err == nil {
		t.Error("oversized chunk accepted")
	}
}

func TestBuildAck(t *testing.T) {
	var counter uint8 = 0x0e
	recs := BuildAck(1, &counter, []uint16{7})
	// Golden bytes: header, session 1, counter 0x0f, 1 item {01 02 00 00, id 7, ff ff}.
	want := "3254454704001000" + "01000000" + "0f000001" + "01020000" + "0700ffff"
	if len(recs) != 1 || hexOf(recs[0]) != want {
		t.Errorf("ack = %x, want %s", recs, want)
	}
	if got := len(BuildAck(1, &counter, make([]uint16, 300))); got != 2 {
		t.Errorf("300 ids -> %d records, want 2", got)
	}
}
