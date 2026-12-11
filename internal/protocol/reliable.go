// This file reassembles control datagrams that the camera delivers inside
// reliable (type 3) frames. Large replies, such as the recordings list, do not
// fit into one control record: ONE control datagram is split into several type 3
// frames of at most 0x408 payload bytes, which must each be acknowledged by id.
//
// Frame layout (absolute record offsets, little endian):
//
//	0x08 u32 session id of the connection (the camera puts the id it gave at login here)
//	0x0c u32 subtype 0x00030001
//	0x10 u32 pktid: LOW 16 bits = message id (the same on all fragments, and the id
//	     to acknowledge), HIGH 16 bits = fragment index 0..fragcnt-1
//	0x14 u32 length of THIS fragment's payload (at most 0x408, the last one shorter)
//	0x18 u32 fragment count (the same on all fragments; not a flag)
//	0x1c u32 reserved (0): there is no byte offset and no per-fragment "last" flag
//	0x20 u32 total length of the reassembled payload (repeated on every fragment)
//	0x24 payload (fraglen bytes); concatenated in fragment index order
//
// The list and the playback stream use the same framing (and the same session id in +0x08), so what a
// message is follows from the running operation: a list reply is parsed as a control datagram, a
// playback message is a JPEG frame. Only one of them runs per connection.
//
// The reassembled payload of a list reply is one control datagram: u32 type | u32 class | u32 sub
// | u32 payload length | u32 flag | payload. The camera sends all fragments up front
// and repeats the whole set, with a NEW message id each time, until it is
// acknowledged. Over UDP single fragments are lost in every repetition, so the
// fragments are NOT collected per message id: they are merged by index across all
// repetitions that announce the same total length and fragment count (the same
// list), and the datagram is delivered as soon as every index 0..count-1 is there
// and the lengths add up to the total. A different total or count (the list grew)
// starts a new collection. Fed from the single reader goroutine only.
package protocol

import (
	"encoding/binary"
	"time"
)

// Constants of the reliable control channel.
const (
	reliableSubtype      = 0x00030001
	reliableHeaderLen    = 0x24 // up to the payload
	reliableClassifyLen  = 0x20
	reliableStreamDone   = 256 // finished stream message ids remembered (a message is acknowledged, not repeated)
	reliableMaxFragments = 1024
	// maxReliableDatagram is the firmware's per-message cap (0xd1a0) plus slack
	// for the datagram header; larger announcements are rejected.
	maxReliableDatagram = 0xd1a0 + 0x40
	reliableExpiry      = 60 * time.Second // a collection that got no new fragment for this long is dropped
	reliableMaxPending  = 8                // concurrently incomplete collections (different lists)
	datagramHeaderLen   = 0x14
)

// isReliableControl reports whether a type 3 record is a control-over-reliable
// frame (as opposed to video or audio).
func isReliableControl(rec []byte) bool {
	return len(rec) >= reliableClassifyLen && binary.LittleEndian.Uint32(rec[0x0c:]) == reliableSubtype
}

// reliableAckID returns the id to acknowledge: the low 16 bits of the packet id.
func reliableAckID(rec []byte) uint16 { return uint16(binary.LittleEndian.Uint32(rec[0x10:])) }

// listKey identifies one list: repetitions with the same total length and fragment
// count carry the same fragments.
type listKey struct{ total, count, msg int } // msg is 0 except for a per-message (stream) reassembler

// pendingPacket collects the fragments of one list across its repetitions.
type pendingPacket struct {
	updated time.Time
	frags   map[int][]byte // fragment index -> payload
}

// reliableReasm reassembles control datagrams from fragments merged across repetitions.
type reliableReasm struct {
	session    uint32 // the session id of the connection: frames of another session are ignored
	perMessage bool   // collect per message id (stream frames) instead of merging repetitions (lists)
	pending    map[listKey]*pendingPacket
	done       []uint32 // finished message ids (per-message mode only)
	stored     uint64   // fragments stored so far (new indices only): the progress of a transfer
}

// newReliableReasm returns an empty reassembler.
func newReliableReasm(session uint32) *reliableReasm {
	return &reliableReasm{session: session, pending: map[listKey]*pendingPacket{}}
}

// newStreamReasm returns a reassembler for the playback stream: every message is one JPEG
// frame, fragments are collected per message id (frames of the same size must not be mixed).
func newStreamReasm(session uint32) *reliableReasm {
	return &reliableReasm{session: session, perMessage: true, pending: map[listKey]*pendingPacket{}}
}

// finished reports whether a stream message id was delivered already.
func (r *reliableReasm) finished(msg uint32) bool {
	for _, d := range r.done {
		if d == msg {
			return true
		}
	}
	return false
}

// expire drops collections that got no fragment for a long time.
func (r *reliableReasm) expire(now time.Time) {
	for k, p := range r.pending {
		if now.Sub(p.updated) > reliableExpiry {
			delete(r.pending, k)
		}
	}
}

// evictOldest drops the collection that was updated longest ago.
func (r *reliableReasm) evictOldest() {
	var oldest listKey
	var at time.Time
	for k, p := range r.pending {
		if at.IsZero() || p.updated.Before(at) {
			oldest, at = k, p.updated
		}
	}
	delete(r.pending, oldest)
}

// Add feeds one control-over-reliable frame (a complete type 3 record) and
// returns the datagram when this frame completed it for the first time.
// Frames of another session, malformed frames, duplicates and fragments of
// unfinished messages return nil.
func (r *reliableReasm) Add(rec []byte, now time.Time) []byte {
	if !isReliableControl(rec) || len(rec) < reliableHeaderLen {
		return nil
	}
	le := binary.LittleEndian
	if le.Uint32(rec[0x08:]) != r.session {
		return nil // a frame of another session
	}
	r.expire(now)
	pktid := le.Uint32(rec[0x10:])
	idx := int(pktid >> 16) // the low 16 bits are the message id: only needed for the ACK
	fraglen, count, total := int(le.Uint32(rec[0x14:])), int(le.Uint32(rec[0x18:])), int(le.Uint32(rec[0x20:]))
	if fraglen <= 0 || count <= 0 || count > reliableMaxFragments || idx >= count ||
		total <= 0 || total > maxReliableDatagram || len(rec)-reliableHeaderLen < fraglen {
		return nil
	}
	key := listKey{total: total, count: count}
	if r.perMessage {
		if r.finished(pktid & 0xffff) {
			return nil
		}
		key.msg = int(pktid & 0xffff)
	}
	p := r.pending[key]
	if p == nil {
		for len(r.pending) >= reliableMaxPending { // bound the memory a flood can use
			r.evictOldest()
		}
		p = &pendingPacket{frags: map[int][]byte{}}
		r.pending[key] = p
	}
	p.updated = now
	if _, have := p.frags[idx]; !have {
		p.frags[idx] = append([]byte(nil), rec[reliableHeaderLen:reliableHeaderLen+fraglen]...)
		r.stored++
	}
	if len(p.frags) < count {
		return nil
	}
	delete(r.pending, key)
	var dg []byte
	for i := 0; i < count; i++ {
		dg = append(dg, p.frags[i]...)
	}
	if len(dg) != total {
		return nil // the lengths do not add up: start again with the next repetition
	}
	if r.perMessage {
		r.done = append(r.done, pktid&0xffff)
		if len(r.done) > reliableStreamDone {
			r.done = r.done[1:]
		}
	}
	return dg
}

// parseControlDatagram decodes a reassembled control datagram into a
// ControlRecord. The payload is limited to the declared length.
func parseControlDatagram(dg []byte) (ControlRecord, bool) {
	if len(dg) < datagramHeaderLen {
		return ControlRecord{}, false
	}
	le := binary.LittleEndian
	if t := le.Uint32(dg[0:]); t != uint32(RecordControl) && t != uint32(RecordControlResponse) {
		return ControlRecord{}, false // not a control datagram (a stray stream frame starts with a JPEG)
	}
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
