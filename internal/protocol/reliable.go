// This file reassembles control datagrams that the camera delivers inside
// reliable (type 3) frames. Large replies, such as the recordings list, do not
// fit into one control record: they arrive as one or more type 3 frames with the
// subtype word 0x00030001, which must each be acknowledged by id.
//
// Frame layout (absolute record offsets, little endian):
//
//	0x08 u32 channel (2) | 0x0c u32 subtype 0x00030001 | 0x10 u32 packet id
//	0x14 u32 datagram length | 0x18 u32 flag (1 = last fragment)
//	0x1c u32 fragment offset | 0x20 data; the fragment at offset 0 starts with
//	a u32 copy of the datagram length, which is not part of the datagram.
//
// The datagram itself is: u32 type | u32 class | u32 sub | u32 payload length
// | u32 flag | payload. The camera re-sends a whole reply with a NEW packet id
// until it sees an ACK, so duplicates of an unfinished or finished packet id
// are ignored, while a re-sent reply with a new id is delivered again.
// The reassembler is fed from the single reader goroutine only.
package protocol

import (
	"encoding/binary"
	"sort"
	"time"
)

// Constants of the reliable control channel.
const (
	reliableSubtype   = 0x00030001
	reliableHeaderLen = 0x20
	// maxReliableDatagram is the firmware's per-message cap (0xd1a0) plus slack
	// for the datagram header; larger announcements are rejected.
	maxReliableDatagram = 0xd1a0 + 0x40
	reliableExpiry      = 10 * time.Second // an unfinished packet id is dropped after this
	reliableMaxPending  = 16               // concurrently incomplete packet ids
	reliableDoneKeep    = 64               // finished packet ids remembered for dedupe
	datagramHeaderLen   = 0x14
)

// isReliableControl reports whether a type 3 record is a control-over-reliable
// frame (as opposed to video or audio).
func isReliableControl(rec []byte) bool {
	return len(rec) >= reliableHeaderLen && binary.LittleEndian.Uint32(rec[0x0c:]) == reliableSubtype
}

// reliableAckID returns the id to acknowledge: the low 16 bits of the packet id.
func reliableAckID(rec []byte) uint16 { return uint16(binary.LittleEndian.Uint32(rec[0x10:])) }

// pendingPacket collects the fragments of one packet id.
type pendingPacket struct {
	dglen   int
	started time.Time
	frags   map[int][]byte // fragment offset -> data (offset-0 prefix already stripped)
}

// reliableReasm reassembles control datagrams per packet id.
type reliableReasm struct {
	pending map[uint32]*pendingPacket
	done    []uint32 // ring of finished packet ids, oldest first
}

// newReliableReasm returns an empty reassembler.
func newReliableReasm() *reliableReasm {
	return &reliableReasm{pending: map[uint32]*pendingPacket{}}
}

// isDone reports whether the packet id was delivered already.
func (r *reliableReasm) isDone(id uint32) bool {
	for _, d := range r.done {
		if d == id {
			return true
		}
	}
	return false
}

// markDone remembers a finished packet id (bounded).
func (r *reliableReasm) markDone(id uint32) {
	r.done = append(r.done, id)
	if len(r.done) > reliableDoneKeep {
		r.done = r.done[1:]
	}
}

// expire drops incomplete packets that are too old.
func (r *reliableReasm) expire(now time.Time) {
	for id, p := range r.pending {
		if now.Sub(p.started) > reliableExpiry {
			delete(r.pending, id)
		}
	}
}

// evictOldest drops the oldest incomplete packet.
func (r *reliableReasm) evictOldest() {
	var oldest uint32
	var at time.Time
	for id, p := range r.pending {
		if at.IsZero() || p.started.Before(at) {
			oldest, at = id, p.started
		}
	}
	delete(r.pending, oldest)
}

// Add feeds one control-over-reliable frame (a complete type 3 record) and
// returns the datagram when this frame completed it for the first time.
// Malformed frames, duplicates and fragments of unfinished packets return nil.
func (r *reliableReasm) Add(rec []byte, now time.Time) []byte {
	if !isReliableControl(rec) {
		return nil
	}
	r.expire(now)
	le := binary.LittleEndian
	id := le.Uint32(rec[0x10:])
	dglen := int(le.Uint32(rec[0x14:]))
	off := int(le.Uint32(rec[0x1c:]))
	data := rec[reliableHeaderLen:]
	if r.isDone(id) || dglen <= 0 || dglen > maxReliableDatagram || off < 0 || off >= dglen {
		return nil
	}
	if off == 0 {
		if len(data) < 4 {
			return nil
		}
		data = data[4:] // strip the datagram length prefix
	}
	p := r.pending[id]
	if p == nil {
		for len(r.pending) >= reliableMaxPending { // bound the memory a flood can use
			r.evictOldest()
		}
		p = &pendingPacket{dglen: dglen, started: now, frags: map[int][]byte{}}
		r.pending[id] = p
	}
	if p.dglen != dglen {
		return nil // inconsistent announcements for one id
	}
	p.frags[off] = append([]byte(nil), data...)
	if dg := p.assemble(); dg != nil {
		delete(r.pending, id)
		r.markDone(id)
		return dg
	}
	return nil
}

// assemble joins the fragments when they cover [0, dglen) without a gap.
func (p *pendingPacket) assemble() []byte {
	offs := make([]int, 0, len(p.frags))
	for o := range p.frags {
		offs = append(offs, o)
	}
	sort.Ints(offs)
	var buf []byte
	for _, o := range offs {
		if o > len(buf) {
			return nil // gap
		}
		if end := o + len(p.frags[o]); end > len(buf) {
			buf = append(buf, p.frags[o][len(buf)-o:]...)
		}
	}
	if len(buf) < p.dglen {
		return nil
	}
	return buf[:p.dglen]
}

// parseControlDatagram decodes a reassembled control datagram into a
// ControlRecord. The payload is limited to the declared length.
func parseControlDatagram(dg []byte) (ControlRecord, bool) {
	if len(dg) < datagramHeaderLen {
		return ControlRecord{}, false
	}
	le := binary.LittleEndian
	n := int(le.Uint32(dg[0xc:]))
	payload := dg[datagramHeaderLen:]
	if n >= 0 && n < len(payload) {
		payload = payload[:n]
	}
	return ControlRecord{
		Type:    uint16(le.Uint32(dg[0:])),
		Class:   le.Uint32(dg[4:]),
		Sub:     le.Uint32(dg[8:]),
		Payload: append([]byte(nil), payload...),
	}, true
}
