// This file builds the control commands (record type 1) the client sends
// inside a session: live request, heartbeat and time sync.
package protocol

import (
	"encoding/binary"
	"time"
)

// Media selection bits of the live request.
const (
	LiveVideo = 1 << 0
	LiveAudio = 1 << 1
)

// Control command classes and sub commands used by the bridge.
const (
	classLive      = 0x00
	subLive        = 1
	classHeartbeat = 0x02
	subHeartbeat   = 0
	classTimeSync  = 0x15
	subTimeSync    = 2
	classLogout    = 0x03
	subLogout      = 1
)

// BuildControl returns a control record. Layout after the record header:
//
//	0x08 u32 session | 0x0c u32 class | 0x10 u32 sub
//	0x14 u32 n (payload length) | 0x18 u32 0 | 0x1c payload[n]
func BuildControl(session, class, sub uint32, payload []byte) []byte {
	b := make([]byte, 0, 20+len(payload))
	b = binary.LittleEndian.AppendUint32(b, session)
	b = binary.LittleEndian.AppendUint32(b, class)
	b = binary.LittleEndian.AppendUint32(b, sub)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(payload)))
	b = binary.LittleEndian.AppendUint32(b, 0)
	return buildRecord(RecordControl, append(b, payload...))
}

// BuildLive returns the live request: class 0, sub 1, payload {u32 channel (0),
// u32 mask}. Mask bit 0 selects video, bit 1 audio; mask 0 stops the stream.
func BuildLive(session, mask uint32) []byte {
	p := binary.LittleEndian.AppendUint32(nil, 0) // channel 0 = main stream
	p = binary.LittleEndian.AppendUint32(p, mask&3)
	return BuildControl(session, classLive, subLive, p)
}

// BuildLogout returns the logout command: class 3, sub 1, no payload. It frees
// the session slot on the camera at once; without it the slot stays occupied
// until the camera's own timeout (the camera has only 8 slots).
func BuildLogout(session uint32) []byte {
	return BuildControl(session, classLogout, subLogout, nil)
}

// BuildHeartbeat returns the heartbeat: class 2, sub 0, payload {u32 0, u16
// counter, u16 0}.
func BuildHeartbeat(session uint32, counter uint16) []byte {
	p := binary.LittleEndian.AppendUint32(nil, 0)
	p = binary.LittleEndian.AppendUint16(p, counter)
	p = binary.LittleEndian.AppendUint16(p, 0)
	return BuildControl(session, classHeartbeat, subHeartbeat, p)
}

// BuildTimeSync returns the time sync command: class 0x15, sub 2, eight u32:
// year, month, day, hour, minute, second (local time), unix time, 0. The
// camera has no clock source of its own when its internet access is blocked.
func BuildTimeSync(session uint32, t time.Time) []byte {
	lt := t.Local()
	p := make([]byte, 0, 32)
	for _, v := range []uint32{
		uint32(lt.Year()), uint32(lt.Month()), uint32(lt.Day()),
		uint32(lt.Hour()), uint32(lt.Minute()), uint32(lt.Second()),
		uint32(t.Unix()), 0,
	} {
		p = binary.LittleEndian.AppendUint32(p, v)
	}
	return BuildControl(session, classTimeSync, subTimeSync, p)
}

// ControlInfo is the session, class and sub command of a received control record.
type ControlInfo struct {
	Session, Class, Sub uint32
}

// ParseControl decodes the common fields of a type 1 or 2 record.
func ParseControl(rec []byte) (ControlInfo, error) {
	if len(rec) < 0x14 {
		return ControlInfo{}, ErrShortPacket
	}
	return ControlInfo{
		Session: binary.LittleEndian.Uint32(rec[8:]),
		Class:   binary.LittleEndian.Uint32(rec[0xc:]),
		Sub:     binary.LittleEndian.Uint32(rec[0x10:]),
	}, nil
}
