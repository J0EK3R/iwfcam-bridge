// This file holds the READ-ONLY capture operations of the SD card: download
// (0x0f/6 answered by 0x0f/7 chunks), thumbnail (0x0f/8) and playback control
// (0x0f/3, answered by 0x0f/5 frames). They exist to record what the camera
// really sends: the reply formats are NOT verified on hardware yet, so nothing is
// reassembled or checked here; the primary result is the raw datagram dump
// (Conn.EnableCapture). None of them writes to the card, and the delete op of
// 0x0f/3 (op 2) cannot be built (buildGuarded, enumeration test).
package protocol

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"regexp"
	"sync"
	"time"
)

// Payload sizes and playback ops.
const (
	sdDownloadLen = 104 // char name[0x64] + u32 param
	sdPlayLen     = 120
	sdNameField   = 0x64
	sdNameMaxLen  = 0x5f
	sdPlayName    = 0x24 // name field of the playback payload
	sdOpPlay      = 3
	sdOpGoto      = 4
	sdOpStop      = 5
	sdOpPause     = 6
	sdOpSpeed     = 7
	// MaxThumbIndex is the highest recording index the thumbnail request can address.
	MaxThumbIndex = 0x78
)

// recordingName is what a recording name must look like before it reaches the wire.
var recordingName = regexp.MustCompile(`^[0-9A-Za-z_.-]+\.avi$`)

// ValidRecordingName reports whether name is a plausible recording name (no path
// parts, no NUL, not longer than the payload field allows).
func ValidRecordingName(name string) bool {
	return len(name) <= sdPlayName-1 && recordingName.MatchString(name)
}

// BuildSDDownload builds the download request: name[0x64] (NUL padded) and a u32
// param (start offset; the meaning is not verified, 0 for the first request).
func BuildSDDownload(session uint32, name string, param uint32) ([]byte, error) {
	if !ValidRecordingName(name) || len(name) > sdNameMaxLen {
		return nil, fmt.Errorf("%w: recording name %q", ErrBadValue, name)
	}
	p := make([]byte, sdDownloadLen)
	copy(p, name)
	binary.LittleEndian.PutUint32(p[sdNameField:], param)
	return buildGuarded(session, classSD, subSDDownload, p, false)
}

// BuildSDThumb builds the thumbnail request: one u32 with the list index in the
// high 16 bits (0..MaxThumbIndex).
func BuildSDThumb(session uint32, index int) ([]byte, error) {
	if index < 0 || index > MaxThumbIndex {
		return nil, fmt.Errorf("%w: thumbnail index %d (0..%d)", ErrBadValue, index, MaxThumbIndex)
	}
	p := binary.LittleEndian.AppendUint32(nil, uint32(index)<<16)
	return buildGuarded(session, classSD, subSDThumb, p, false)
}

// PlayOp is a playback control operation. Only the values below exist; the delete
// operation is not representable.
type PlayOp uint32

// Playback ops.
const (
	PlayStart PlayOp = sdOpPlay
	PlayGoto  PlayOp = sdOpGoto
	PlayStop  PlayOp = sdOpStop
	PlayPause PlayOp = sdOpPause
	PlaySpeed PlayOp = sdOpSpeed
)

// ParsePlayOp maps the CLI word to an op.
func ParsePlayOp(s string) (PlayOp, error) {
	for op, n := range map[PlayOp]string{PlayStart: "play", PlayGoto: "goto", PlayStop: "stop", PlayPause: "pause", PlaySpeed: "speed"} {
		if n == s {
			return op, nil
		}
	}
	return 0, fmt.Errorf("%q is not play, goto, stop, pause or speed", s)
}

// BuildSDPlay builds a playback control record (120 bytes): u32 op, u32 arg (the
// start time of play, the position of goto, the flag of pause, the speed of speed),
// u32 0, then for play the recording name[0x24].
func BuildSDPlay(session uint32, op PlayOp, arg uint32, name string) ([]byte, error) {
	p := make([]byte, sdPlayLen)
	binary.LittleEndian.PutUint32(p[0:], uint32(op))
	binary.LittleEndian.PutUint32(p[4:], arg)
	if op == PlayStart {
		if !ValidRecordingName(name) {
			return nil, fmt.Errorf("%w: recording name %q", ErrBadValue, name)
		}
		copy(p[0x0c:], name)
	}
	return buildGuarded(session, classSD, subSDPlayCtrl, p, false)
}

// CaptureStats counts what a capture saw.
type CaptureStats struct {
	Datagrams, Bytes int
	Records          map[string]int // "type=3 class=0xf sub=7" -> count (control records and reliable frames)
}

// capture is the optional raw dump of a Conn.
type capture struct {
	mu    sync.Mutex
	w     io.Writer
	stats CaptureStats
}

// EnableCapture writes every datagram received from the camera, unchanged, to w
// (the raw 2TEG records, type 3 frames not reassembled) and acknowledges every
// type 3 frame by its u16 id at 0x10 so the camera keeps sending. Call it before
// the request. It changes nothing on the camera.
func (c *Conn) EnableCapture(w io.Writer) {
	c.cap.Store(&capture{w: w, stats: CaptureStats{Records: map[string]int{}}})
}

// CaptureStats returns a copy of the counters (zero without EnableCapture).
func (c *Conn) CaptureStats() CaptureStats {
	cp := c.cap.Load()
	if cp == nil {
		return CaptureStats{}
	}
	cp.mu.Lock()
	defer cp.mu.Unlock()
	out := cp.stats
	out.Records = map[string]int{}
	for k, v := range cp.stats.Records {
		out.Records[k] = v
	}
	return out
}

// note records one datagram: dump, counters. It returns the type 3 frame ids to acknowledge.
func (cp *capture) note(dg []byte, recs []Record) (ids []uint16) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	if cp.w != nil {
		_, _ = cp.w.Write(dg)
	}
	cp.stats.Datagrams++
	cp.stats.Bytes += len(dg)
	for _, r := range recs {
		key := fmt.Sprintf("type=%d", r.Type)
		switch {
		case r.Type == RecordControl || r.Type == RecordControlResponse:
			if len(r.Raw) >= controlPayloadOffset {
				key += fmt.Sprintf(" class=%#x sub=%d", binary.LittleEndian.Uint32(r.Raw[0xc:]), binary.LittleEndian.Uint32(r.Raw[0x10:]))
			}
		case r.Type == RecordMedia && len(r.Raw) >= 0x12:
			key += fmt.Sprintf(" word0c=%#x", binary.LittleEndian.Uint32(r.Raw[0xc:]))
			ids = append(ids, binary.LittleEndian.Uint16(r.Raw[0x10:]))
		}
		cp.stats.Records[key]++
	}
	return ids
}

// CaptureWindow sends the requests (each element is sent in order; the optional gap
// separates the sends of a repeated request), then waits for d (or ctx) while the
// reader dumps whatever arrives. It returns the capture counters.
func (c *Conn) CaptureWindow(ctx context.Context, requests [][]byte, gap, d time.Duration) (CaptureStats, error) {
	for i, r := range requests {
		if i > 0 && gap > 0 {
			sleepCtx(ctx, gap)
		}
		if err := c.s.send(r); err != nil {
			return CaptureStats{}, err
		}
	}
	sleepCtx(ctx, d)
	return c.CaptureStats(), ctx.Err()
}

// SessionID returns the session id used in requests (for building capture requests).
func (c *Conn) SessionID() uint32 { return c.s.id }

// Send sends a prepared capture request (one built by BuildSDDownload, BuildSDThumb
// or BuildSDPlay, i.e. through the guarded gate).
func (c *Conn) Send(req []byte) error { return c.s.send(req) }
