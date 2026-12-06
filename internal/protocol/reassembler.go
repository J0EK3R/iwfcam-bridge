// This file reassembles video frames from their fragments. The camera splits
// every frame into chunks of up to 1032 bytes; fragments may arrive reordered,
// duplicated or not at all. Incomplete frames are dropped (every MJPEG frame is
// an intra frame, so nothing depends on a lost one).
package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"sort"
	"time"
)

// Limits protecting against corrupt headers.
const (
	maxFrameLen     = 0x204000 // largest frame length the camera may announce
	maxFragments    = 2048     // largest fragment count per frame
	maxInFlight     = 8        // frames being assembled at the same time
	frameTimeout    = time.Second
	recentDoneCount = 16 // remembered completed ids, to ignore late duplicates
)

// Frame is a completely reassembled video frame.
type Frame struct {
	ID      uint16
	Header  FrameHeader
	Payload []byte // frame bytes including the codec specific trailer
}

// ReassemblerStats are cumulative counters.
type ReassemblerStats struct {
	FramesOK      uint64 // completed frames
	FramesDropped uint64 // frames discarded incomplete (superseded, timed out, evicted)
	BadFragments  uint64 // fragments rejected (bad index, oversized header)
}

// pending is a frame that is still being assembled.
type pending struct {
	header   *FrameHeader
	chunks   [][]byte // by fragment index; nil = missing
	received int
	last     time.Time        // arrival of the last new fragment
	first    time.Time        // arrival of the first fragment
	naks     map[int]nakState // retransmit requests per fragment index
}

// nakState tracks the retransmit requests of one missing fragment.
type nakState struct {
	count int       // requests sent so far
	last  time.Time // time of the last request
}

// NAK policy: a gap is requested when the frame saw no new fragment for
// nakDelay (fragments may be reordered), each fragment at most nakMaxTries
// times, nakRetry apart, only while the frame is younger than nakWindow, and
// at most nakMaxItems fragments per call (rate limit; the session calls about
// every 40 ms like the app does).
const (
	nakDelay    = 10 * time.Millisecond
	nakRetry    = 40 * time.Millisecond
	nakMaxTries = 3
	nakWindow   = 500 * time.Millisecond
	nakMaxItems = 64
)

// Reassembler collects fragments into frames. It is not safe for concurrent use.
type Reassembler struct {
	frames map[uint16]*pending
	done   []uint16 // ring of recently completed ids
	stats  ReassemblerStats
}

// NewReassembler returns an empty reassembler.
func NewReassembler() *Reassembler {
	return &Reassembler{frames: make(map[uint16]*pending)}
}

// Stats returns the cumulative counters.
func (r *Reassembler) Stats() ReassemblerStats { return r.stats }

// idNewer reports whether frame id a is newer than b using 16-bit wrap-around
// arithmetic (a is newer when it is within half the id space ahead of b).
func idNewer(a, b uint16) bool { return int16(a-b) > 0 }

// Add feeds one fragment received at now. It returns a frame when this
// fragment completed it. The fragment data is copied.
func (r *Reassembler) Add(f *VideoFragment, now time.Time) *Frame {
	r.Expire(now)
	if r.wasCompleted(f.FrameID) {
		// Late duplicate of a frame that is already delivered. It is not ACKed
		// again: a lost ACK is never repeated (this worked on the real camera).
		return nil
	}
	if f.Header != nil && (f.Header.Count == 0 || f.Header.Count > maxFragments ||
		f.Header.Length == 0 || f.Header.Length > maxFrameLen) {
		r.stats.BadFragments++
		return nil
	}
	p := r.frames[f.FrameID]
	if p == nil {
		if len(r.frames) >= maxInFlight {
			r.evictOldest()
		}
		p = &pending{last: now, first: now}
		r.frames[f.FrameID] = p
	}
	if f.Header != nil {
		hdr := *f.Header
		p.header = &hdr
		if len(p.chunks) > int(hdr.Count) { // fragments parked earlier exceed the count
			delete(r.frames, f.FrameID)
			r.stats.BadFragments++
			return nil
		}
		for len(p.chunks) < int(hdr.Count) {
			p.chunks = append(p.chunks, nil)
		}
	}
	if !p.store(f, &r.stats) {
		return nil
	}
	p.last = now
	if p.header == nil || p.received < len(p.chunks) {
		return nil
	}
	return r.complete(f.FrameID, p)
}

// store records one fragment; it returns false when the fragment is a
// duplicate or invalid. Fragments that arrive before fragment 0 are parked in
// a growing slice until the count is known.
func (p *pending) store(f *VideoFragment, st *ReassemblerStats) bool {
	idx := int(f.Index)
	if idx >= maxFragments || (p.header != nil && idx >= len(p.chunks)) {
		st.BadFragments++
		return false
	}
	for idx >= len(p.chunks) { // header not seen yet: grow on demand
		p.chunks = append(p.chunks, nil)
	}
	if p.chunks[idx] != nil {
		return false // duplicate
	}
	p.chunks[idx] = append([]byte{}, f.Data...) // never nil, even for empty data
	p.received++
	return true
}

// Missing returns the fragments to request again (see the NAK policy above)
// and records the requests. A frame whose header fragment is missing asks for
// index 0 only. The oldest frames are served first.
func (r *Reassembler) Missing(now time.Time) []NakItem {
	ids := make([]uint16, 0, len(r.frames))
	for id := range r.frames {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return idNewer(ids[j], ids[i]) })
	var items []NakItem
	for _, id := range ids {
		p := r.frames[id]
		if now.Sub(p.last) < nakDelay || now.Sub(p.first) > nakWindow {
			continue
		}
		for idx := range p.missingIndices() {
			if len(items) >= nakMaxItems {
				return items
			}
			st := p.naks[idx]
			if st.count >= nakMaxTries || (st.count > 0 && now.Sub(st.last) < nakRetry) {
				continue
			}
			if p.naks == nil {
				p.naks = map[int]nakState{}
			}
			p.naks[idx] = nakState{count: st.count + 1, last: now}
			items = append(items, NakItem{FrameID: id, Index: uint16(idx)})
		}
	}
	return items
}

// missingIndices lists the fragment indices not received yet, in ascending
// order (only index 0 while the header is unknown).
func (p *pending) missingIndices() func(yield func(int) bool) {
	return func(yield func(int) bool) {
		if p.header == nil {
			if len(p.chunks) == 0 || p.chunks[0] == nil {
				yield(0)
			}
			return
		}
		for i, c := range p.chunks {
			if c == nil && !yield(i) {
				return
			}
		}
	}
}

// complete assembles a finished frame, supersedes older frames and returns it.
func (r *Reassembler) complete(id uint16, p *pending) *Frame {
	delete(r.frames, id)
	r.remember(id)
	// Older incomplete frames can no longer complete usefully: drop them.
	for other := range r.frames {
		if idNewer(id, other) {
			delete(r.frames, other)
			r.stats.FramesDropped++
		}
	}
	payload := bytes.Join(p.chunks, nil)
	if uint32(len(payload)) < p.header.Length {
		r.stats.FramesDropped++ // fragments shorter than announced
		return nil
	}
	r.stats.FramesOK++
	return &Frame{ID: id, Header: *p.header, Payload: payload[:p.header.Length]}
}

// Expire drops frames that received no new fragment for frameTimeout.
func (r *Reassembler) Expire(now time.Time) {
	for id, p := range r.frames {
		if now.Sub(p.last) > frameTimeout {
			delete(r.frames, id)
			r.stats.FramesDropped++
		}
	}
}

// evictOldest removes the frame id that is oldest in wrap-around order.
func (r *Reassembler) evictOldest() {
	var oldest uint16
	first := true
	for id := range r.frames {
		if first || idNewer(oldest, id) {
			oldest, first = id, false
		}
	}
	delete(r.frames, oldest)
	r.stats.FramesDropped++
}

// remember stores a completed id in the ring buffer.
func (r *Reassembler) remember(id uint16) {
	if len(r.done) >= recentDoneCount {
		r.done = r.done[1:]
	}
	r.done = append(r.done, id)
}

// wasCompleted reports whether id was completed recently.
func (r *Reassembler) wasCompleted(id uint16) bool {
	for _, d := range r.done {
		if d == id {
			return true
		}
	}
	return false
}

// ErrBadJPEG is returned when a frame payload is not a well-formed MJPEG frame.
var ErrBadJPEG = errors.New("frame is not a valid JPEG")

// StripJPEGTrailer removes the 5-byte trailer of an MJPEG frame (one pad byte
// plus the JPEG length as u32 LE) and validates the SOI (FF D8) and EOI (FF D9)
// markers. A payload that already is a bare JPEG is returned unchanged.
func StripJPEGTrailer(payload []byte) ([]byte, error) {
	if len(payload) < 6 || payload[0] != 0xFF || payload[1] != 0xD8 {
		return nil, ErrBadJPEG
	}
	if jl := int(binary.LittleEndian.Uint32(payload[len(payload)-4:])); jl > 2 &&
		jl <= len(payload)-4 && payload[jl-2] == 0xFF && payload[jl-1] == 0xD9 {
		return payload[:jl], nil
	}
	if payload[len(payload)-2] == 0xFF && payload[len(payload)-1] == 0xD9 {
		return payload, nil // no trailer present
	}
	return nil, ErrBadJPEG
}
