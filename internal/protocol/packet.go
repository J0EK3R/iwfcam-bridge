// This file defines the datagram framing shared by all packets: the "1TEG"
// layer used for device search and login, and the "2TEG" record layer used
// inside a logged-in session. All integers are little endian unless a field is
// documented as big endian (BE).
package protocol

import (
	"encoding/binary"
	"errors"
)

// Datagram magics (first four bytes of every packet).
const (
	magicLogin   = "1TEG" // search and login layer
	magicSession = "2TEG" // session layer (control, media, ACK)
)

// DefaultSearchPort is the UDP port the camera listens on for search requests.
const DefaultSearchPort = 10104

// Commands of the "1TEG" layer (u16 at offset 4).
const (
	cmdSearchRequest   = 0x000b
	cmdSearchReply     = 0x000c
	cmdConnectRequest  = 0x000d
	cmdConnectResponse = 0x000e
)

// Record types of the "2TEG" layer (u16 at offset 4).
const (
	RecordControl         = 1 // control command (client -> camera, or camera originated)
	RecordControlResponse = 2 // answer to a control command
	RecordMedia           = 3 // video fragment or audio packet
	RecordAck             = 4 // acknowledgement (client -> camera)
)

// recordHeaderLen is the size of the "2TEG" header: magic, u16 type, u16 length.
const recordHeaderLen = 8

// ErrShortPacket is returned for datagrams that are too short or malformed.
var ErrShortPacket = errors.New("short or malformed packet")

// Record is one "2TEG" record. Raw holds the complete record including its
// 8-byte header, so all offsets in this package are absolute record offsets.
type Record struct {
	Type uint16
	Raw  []byte
}

// SplitRecords splits a datagram into its "2TEG" records. One datagram may carry
// several records back to back. Splitting stops (without error) at the first
// truncated or foreign record, so the result only contains complete records.
// The returned records alias the datagram buffer.
func SplitRecords(dg []byte) []Record {
	var recs []Record
	for len(dg) >= recordHeaderLen && string(dg[:4]) == magicSession {
		typ := binary.LittleEndian.Uint16(dg[4:])
		total := recordHeaderLen + int(binary.LittleEndian.Uint16(dg[6:])) // length counts the rest
		if total > len(dg) {
			break // truncated record
		}
		recs = append(recs, Record{Type: typ, Raw: dg[:total]})
		dg = dg[total:]
	}
	return recs
}

// buildLoginHeader returns the 8-byte header of a "1TEG" packet with the given
// command and payload length.
func buildLoginHeader(cmd uint16, payloadLen int) []byte {
	h := make([]byte, 8, 8+payloadLen)
	copy(h, magicLogin)
	binary.LittleEndian.PutUint16(h[4:], cmd)
	binary.LittleEndian.PutUint16(h[6:], uint16(payloadLen))
	return h
}

// buildRecord returns a complete "2TEG" record of the given type whose body
// (everything after the header) is body.
func buildRecord(typ uint16, body []byte) []byte {
	r := make([]byte, recordHeaderLen, recordHeaderLen+len(body))
	copy(r, magicSession)
	binary.LittleEndian.PutUint16(r[4:], typ)
	binary.LittleEndian.PutUint16(r[6:], uint16(len(body)))
	return append(r, body...)
}
