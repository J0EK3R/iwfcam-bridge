// This file decodes media records (type 3) and builds the ACK records (type 4).
package protocol

import (
	"encoding/binary"
	"errors"
)

// Offsets inside a media record (absolute).
const (
	offMediaFlags   = 0x0c // u16: 2 on audio records would mean Opus
	offMediaSubtype = 0x0e // u16: 0 video fragment, 1/2 audio packet
	offVideoFrameID = 0x10 // u16
	offVideoIndex   = 0x12 // u16 fragment index
	offVideoChunk   = 0x14 // u32 chunk length (without the frame header)
	offVideoHeader  = 0x18 // 16-byte frame header, fragment 0 only
	offAudioID      = 0x10 // u32
	offAudioLen     = 0x14 // u32
	offAudioTS      = 0x18 // u32 camera timestamp in ms
	offAudioData    = 0x1c
	frameHeaderLen  = 16
	maxChunkLen     = 0x408 // largest chunk the camera sends (1032 bytes)
)

// ErrOpusAudio is returned for audio packets that carry Opus instead of ADPCM.
var ErrOpusAudio = errors.New("opus audio not supported")

// FrameHeader is the 16-byte header at the start of fragment 0 of every frame.
type FrameHeader struct {
	Length      uint32 // frame length including the codec trailer
	Count       uint32 // number of fragments of the frame
	Width       uint16
	Height      uint16
	TimestampMS uint32 // camera uptime in milliseconds
}

// VideoFragment is one decoded video fragment record.
type VideoFragment struct {
	FrameID uint16
	Index   uint16
	Header  *FrameHeader // only for fragment 0
	Data    []byte       // aliases the record; copy before keeping it
}

// AudioPacket is one decoded single-record audio packet.
type AudioPacket struct {
	FrameID     uint32
	TimestampMS uint32
	Data        []byte // aliases the record
}

// MediaRecord is a decoded media record; exactly one of Video and Audio is set.
type MediaRecord struct {
	Video *VideoFragment
	Audio *AudioPacket
}

// ParseMedia decodes a type 3 record. Layout (absolute offsets):
//
//	0x08 u32 session | 0x0c u16 flags | 0x0e u16 subtype
//	video (subtype 0): 0x10 u16 frame id | 0x12 u16 fragment index |
//	  0x14 u32 chunk length | fragment 0: 0x18 frame header (16 bytes), data
//	  from 0x28; other fragments: data from 0x18
//	audio (subtype 1): 0x10 u32 id | 0x14 u32 length | 0x18 u32 ms | 0x1c data
//
// Unknown subtypes and truncated records yield ErrShortPacket.
func ParseMedia(rec []byte) (MediaRecord, error) {
	if len(rec) < offMediaSubtype+2 {
		return MediaRecord{}, ErrShortPacket
	}
	switch sub := binary.LittleEndian.Uint16(rec[offMediaSubtype:]); sub {
	case 0:
		v, err := parseVideo(rec)
		return MediaRecord{Video: v}, err
	case 1, 2:
		a, err := parseAudio(rec, sub == 2 || binary.LittleEndian.Uint16(rec[offMediaFlags:]) == 2)
		return MediaRecord{Audio: a}, err
	default:
		return MediaRecord{}, ErrShortPacket
	}
}

// parseVideo decodes a video fragment (subtype 0).
func parseVideo(rec []byte) (*VideoFragment, error) {
	if len(rec) < offVideoHeader {
		return nil, ErrShortPacket
	}
	f := &VideoFragment{
		FrameID: binary.LittleEndian.Uint16(rec[offVideoFrameID:]),
		Index:   binary.LittleEndian.Uint16(rec[offVideoIndex:]),
	}
	chunk32 := binary.LittleEndian.Uint32(rec[offVideoChunk:])
	if chunk32 > maxChunkLen { // check before converting: int may be 32 bit wide
		return nil, ErrShortPacket
	}
	chunk := int(chunk32)
	start := offVideoHeader
	if f.Index == 0 {
		if len(rec) < offVideoHeader+frameHeaderLen {
			return nil, ErrShortPacket
		}
		h := rec[offVideoHeader:]
		f.Header = &FrameHeader{
			Length:      binary.LittleEndian.Uint32(h[0:]),
			Count:       binary.LittleEndian.Uint32(h[4:]),
			Width:       binary.LittleEndian.Uint16(h[8:]),
			Height:      binary.LittleEndian.Uint16(h[10:]),
			TimestampMS: binary.LittleEndian.Uint32(h[12:]),
		}
		start += frameHeaderLen
	}
	if start+chunk > len(rec) {
		return nil, ErrShortPacket
	}
	f.Data = rec[start : start+chunk]
	return f, nil
}

// parseAudio decodes an audio packet (subtype 1/2). Opus is reported as
// ErrOpusAudio so that the caller can log once and drop the audio.
func parseAudio(rec []byte, opus bool) (*AudioPacket, error) {
	if len(rec) < offAudioData {
		return nil, ErrShortPacket
	}
	if opus {
		return nil, ErrOpusAudio
	}
	n := int(binary.LittleEndian.Uint32(rec[offAudioLen:]))
	if n < 0 || offAudioData+n > len(rec) {
		return nil, ErrShortPacket
	}
	return &AudioPacket{
		FrameID:     binary.LittleEndian.Uint32(rec[offAudioID:]),
		TimestampMS: binary.LittleEndian.Uint32(rec[offAudioTS:]),
		Data:        rec[offAudioData : offAudioData+n],
	}, nil
}

// maxAckItems is the item count limit of one ACK record (u8 field).
const maxAckItems = 255

// BuildAck returns ACK records acknowledging the completed frame ids (one
// record per 255 ids, normally just one). Layout after the record header:
//
//	0x08 u32 session | 0x0c u8 counter | 0x0d,0x0e 0 | 0x0f u8 item count
//	0x10 items of 8 bytes: 01 02 00 00 | u16 frame id | ff ff
//
// counter is the running ACK number; it is incremented per record.
func BuildAck(session uint32, counter *uint8, ids []uint16) [][]byte {
	var out [][]byte
	for len(ids) > 0 {
		n := min(len(ids), maxAckItems)
		*counter++
		b := binary.LittleEndian.AppendUint32(nil, session)
		b = append(b, *counter, 0, 0, byte(n))
		for _, id := range ids[:n] {
			b = append(b, 0x01, 0x02, 0x00, 0x00)
			b = binary.LittleEndian.AppendUint16(b, id)
			b = append(b, 0xff, 0xff)
		}
		out = append(out, buildRecord(RecordAck, b))
		ids = ids[n:]
	}
	return out
}

// NakItem names one missing video fragment.
type NakItem struct {
	FrameID uint16
	Index   uint16 // fragment index inside the frame
}

// BuildNak returns the retransmit request: a type 4 record in the layout of
// BuildAck whose items are NAKs (00 00 00 00 | u16 frame id | u16 fragment
// index). The camera answers by sending the named fragments again.
func BuildNak(session uint32, counter *uint8, items []NakItem) [][]byte {
	var out [][]byte
	for len(items) > 0 {
		n := min(len(items), maxAckItems)
		*counter++
		b := binary.LittleEndian.AppendUint32(nil, session)
		b = append(b, *counter, 0, 0, byte(n))
		for _, it := range items[:n] {
			b = append(b, 0, 0, 0, 0)
			b = binary.LittleEndian.AppendUint16(b, it.FrameID)
			b = binary.LittleEndian.AppendUint16(b, it.Index)
		}
		out = append(out, buildRecord(RecordAck, b))
		items = items[n:]
	}
	return out
}
