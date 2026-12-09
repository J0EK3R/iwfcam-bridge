// This file reassembles control datagrams that the camera delivers inside
// reliable (type 3) frames. Large replies, such as the recordings list, do not
// fit into one control record: ONE control datagram is split into several type 3
// frames of at most 0x408 payload bytes, which must each be acknowledged by id.
//
// Frame layout (absolute record offsets, little endian):
//
//	0x08 u32 channel: 1 for control replies (the live / playback stream uses 2)
//	0x0c u32 subtype 0x00030001
//	0x10 u32 pktid: LOW 16 bits = message id (the same on all fragments, and the id
//	     to acknowledge), HIGH 16 bits = fragment index 0..fragcnt-1
//	0x14 u32 length of THIS fragment's payload (at most 0x408, the last one shorter)
//	0x18 u32 fragment count (the same on all fragments; not a flag)
//	0x1c u32 reserved (0): there is no byte offset and no per-fragment "last" flag
//	0x20 u32 total length of the reassembled payload (repeated on every fragment)
//	0x24 payload (fraglen bytes); concatenated in fragment index order
//
// The reassembled payload is one control datagram: u32 type | u32 class | u32 sub
// | u32 payload length | u32 flag | payload. It is complete when all fragcnt
// fragments are there and their lengths add up to the total. The camera sends all
// fragments up front and repeats the whole set, with a NEW message id, until it is
// acknowledged: a finished message id is not delivered twice, a re-send with a new
// id is delivered again (its content is the same). The reassembler is fed from the
// single reader goroutine only.
package protocol

import (
	"encoding/binary"
	"time"
)

// Constants of the reliable control channel.
const (
	reliableSubtype     = 0x00030001
	reliableHeaderLen   = 0x24 // up to the payload
	reliableClassifyLen = 0x20
	// reliableControlChannel is the channel of control replies; the stream uses another.
	reliableControlChannel = 1
	reliableMaxFragments   = 1024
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
	return len(rec) >= reliableClassifyLen && binary.LittleEndian.Uint32(rec[0x0c:]) == reliableSubtype
}

// reliableAckID returns the id to acknowledge: the low 16 bits of the packet id.
func reliableAckID(rec []byte) uint16 { return uint16(binary.LittleEndian.Uint32(rec[0x10:])) }

// pendingPacket collects the fragments of one message id.
type pendingPacket struct {
	total, count int // announced payload length and fragment count
	started      time.Time
	frags        map[int][]byte // fragment index -> payload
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
// Frames of another channel, malformed frames, duplicates and fragments of
// unfinished messages return nil.
func (r *reliableReasm) Add(rec []byte, now time.Time) []byte {
	if !isReliableControl(rec) || len(rec) < reliableHeaderLen {
		return nil
	}
	le := binary.LittleEndian
	if le.Uint32(rec[0x08:]) != reliableControlChannel {
		return nil // the live / playback stream shares the subtype
	}
	r.expire(now)
	pktid := le.Uint32(rec[0x10:])
	msg, idx := pktid&0xffff, int(pktid>>16)
	fraglen, count, total := int(le.Uint32(rec[0x14:])), int(le.Uint32(rec[0x18:])), int(le.Uint32(rec[0x20:]))
	if r.isDone(msg) || fraglen <= 0 || count <= 0 || count > reliableMaxFragments || idx >= count ||
		total <= 0 || total > maxReliableDatagram || len(rec)-reliableHeaderLen < fraglen {
		return nil
	}
	p := r.pending[msg]
	if p == nil {
		for len(r.pending) >= reliableMaxPending { // bound the memory a flood can use
			r.evictOldest()
		}
		p = &pendingPacket{total: total, count: count, started: now, frags: map[int][]byte{}}
		r.pending[msg] = p
	}
	if p.total != total || p.count != count {
		return nil // inconsistent announcements for one message id
	}
	p.frags[idx] = append([]byte(nil), rec[reliableHeaderLen:reliableHeaderLen+fraglen]...)
	if len(p.frags) < p.count {
		return nil
	}
	delete(r.pending, msg)
	var dg []byte
	for i := 0; i < p.count; i++ {
		dg = append(dg, p.frags[i]...)
	}
	if len(dg) != p.total {
		return nil // the lengths do not add up: drop it, the camera repeats the set
	}
	r.markDone(msg)
	return dg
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
