// This file implements Conn, a logged-in session for status reads and settings
// writes (no media). It runs a reader goroutine that stores every control record
// (answers, acknowledgements, pushes) and a heartbeat goroutine, and offers only
// allow-listed operations: Read for the status reads and Write for the settings
// writes. There is deliberately no raw send, so a command outside the
// allow-lists of settings.go cannot be sent through a Conn. Record payloads are
// never logged (the Wi-Fi record contains network names).
package protocol

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Errors of Conn operations.
var (
	// ErrNoAnswer means a read request got no answer in time.
	ErrNoAnswer = errors.New("no answer from the camera")
	// ErrNotAcked means a settings write was not acknowledged: its state is unknown.
	ErrNotAcked = errors.New("command not acknowledged")
)

// ControlRecord is a received control record (type 1 or 2).
type ControlRecord struct {
	Type       uint16 // RecordControl or RecordControlResponse
	Class, Sub uint32
	Payload    []byte // after the 28 byte header, limited to the declared length
}

// controlPayloadOffset is where the payload starts inside a control record
// (8 byte record header + 20 byte control header).
const controlPayloadOffset = 0x1c

// parseControlRecord decodes a control record; trailing bytes beyond the
// declared payload length (relay-only extras) are dropped.
func parseControlRecord(r Record) (ControlRecord, bool) {
	if len(r.Raw) < controlPayloadOffset {
		return ControlRecord{}, false
	}
	n := int(binary.LittleEndian.Uint32(r.Raw[0x14:]))
	payload := r.Raw[controlPayloadOffset:]
	if n >= 0 && n < len(payload) {
		payload = payload[:n]
	}
	return ControlRecord{
		Type:    r.Type,
		Class:   binary.LittleEndian.Uint32(r.Raw[0xc:]),
		Sub:     binary.LittleEndian.Uint32(r.Raw[0x10:]),
		Payload: append([]byte(nil), payload...),
	}, true
}

// historyLen is how many received records a Conn remembers.
const historyLen = 512

// defaultResendAfter is how long a request waits before it is sent a second time.
const defaultResendAfter = time.Second

// Conn is a logged-in session for status reads and settings writes.
type Conn struct {
	s           *session
	resendAfter time.Duration
	listStall   time.Duration // a list read gives up when no new fragment arrived for this long

	mu      sync.Mutex
	recs    []ControlRecord // the last historyLen records
	total   int             // number of records ever received (absolute index of the next)
	changed chan struct{}   // closed and replaced whenever a record arrives
	readErr error           // fatal socket error of the reader

	// Reader-goroutine state (touched only by readLoop): reassembly of control
	// datagrams that arrive in reliable frames and their ACK counter.
	reliable *reliableReasm
	play     atomic.Pointer[playback] // the running playback (PlaySDFile), nil otherwise
	progress atomic.Uint64            // fragments stored so far (a list read watches it to see that data keeps coming)
	acks     uint8

	// opMu serialises the multi-step operations (settings read-modify-write,
	// format), so two of them never interleave their read and write.
	opMu sync.Mutex

	// cap is the optional raw capture (EnableCapture); nil = off.
	cap atomic.Pointer[capture]

	done      chan struct{}
	wg        sync.WaitGroup
	closeOnce sync.Once
}

// Open resolves, searches and logs in (no time sync, no live request) and
// starts the reader and the heartbeat. The caller must Close the Conn, which
// logs out and frees the camera's session slot.
func Open(ctx context.Context, cfg Config) (*Conn, error) {
	s, _, err := openSession(ctx, cfg, nil)
	if err != nil {
		return nil, ignoreCancelErr(ctx, err)
	}
	c := &Conn{s: s, resendAfter: defaultResendAfter, listStall: defaultListStall, changed: make(chan struct{}), done: make(chan struct{}), reliable: newReliableReasm(s.id)}
	c.wg.Add(2)
	go c.readLoop()
	go c.heartbeatLoop()
	return c, nil
}

// ignoreCancelErr keeps a cancellation visible for CLI sessions (unlike Run,
// where a cancelled context is a clean stop).
func ignoreCancelErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Camera returns the search reply of the camera this Conn is logged in to.
func (c *Conn) Camera() Camera { return c.s.info }

// SetResendAfter changes how long a request waits for its answer before it is
// sent again (default 1 s); intended for tests.
func (c *Conn) SetResendAfter(d time.Duration) { c.resendAfter = d }

// SetListStall changes how long a list read waits without any new fragment before it gives
// up (default 10 s); intended for tests.
func (c *Conn) SetListStall(d time.Duration) { c.listStall = d }

// addReliable feeds a control-over-reliable frame to the reassembler, publishes the progress
// counter and returns the datagram it completed (nil if none).
func (c *Conn) addReliable(rec []byte) []byte {
	dg := c.reliable.Add(rec, time.Now())
	c.progress.Store(c.reliable.stored)
	return dg
}

// Close switches the stream off, logs out (both twice) and closes the socket.
// It is safe to call more than once and does not depend on a context, so it
// also runs after SIGINT.
func (c *Conn) Close() {
	c.closeOnce.Do(func() {
		close(c.done)
		c.s.stop()
		_ = c.s.conn.Close() // unblocks the reader
		c.wg.Wait()
	})
}

// readLoop stores every control record the camera sends, including control
// datagrams carried by reliable frames; video and audio are ignored.
func (c *Conn) readLoop() {
	defer c.wg.Done()
	buf := make([]byte, 65535)
	for {
		_ = c.s.conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, src, err := c.s.conn.ReadFromUDPAddrPort(buf)
		select {
		case <-c.done:
			return
		default:
		}
		if err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				c.fail(err)
				return
			}
			continue
		}
		if src.Addr().Unmap() != c.s.cam.Addr() {
			continue
		}
		recs := SplitRecords(buf[:n])
		if cp := c.cap.Load(); cp != nil {
			for _, id := range cp.note(buf[:n], recs) {
				for _, ack := range BuildAck(c.s.id, &c.acks, []uint16{id}) {
					_ = c.s.send(ack)
				}
			}
		}
		for _, r := range recs {
			switch r.Type {
			case RecordControl, RecordControlResponse:
				if rec, ok := parseControlRecord(r); ok {
					c.add(rec)
				}
			case RecordMedia:
				c.handleReliable(r.Raw) // other media (video, audio) is ignored
			}
		}
	}
}

// handleReliable acknowledges a control-over-reliable frame (always, also for
// duplicates, so the camera stops re-sending) and stores the datagram it
// completes. Other type 3 records are ignored.
func (c *Conn) handleReliable(rec []byte) {
	if !isReliableControl(rec) {
		return
	}
	if pb := c.play.Load(); pb != nil {
		// A playback is running: the frames are its JPEG frames (the framing is the same as that of a
		// list reply), they must not reach the control reassembler.
		pb.feed(rec)
		if c.cap.Load() == nil { // capture mode acknowledged every frame in readLoop already
			for _, ack := range BuildAck(c.s.id, &c.acks, []uint16{reliableAckID(rec)}) {
				_ = c.s.send(ack)
			}
		}
		return
	}
	if c.cap.Load() != nil {
		// Capture mode already acknowledged every type 3 frame in readLoop.
		if dg := c.addReliable(rec); dg != nil {
			if cr, ok := parseControlDatagram(dg); ok {
				c.add(cr)
			}
		}
		return
	}
	for _, ack := range BuildAck(c.s.id, &c.acks, []uint16{reliableAckID(rec)}) {
		_ = c.s.send(ack)
	}
	if dg := c.addReliable(rec); dg != nil {
		if cr, ok := parseControlDatagram(dg); ok {
			c.add(cr)
		}
	}
}

// heartbeatLoop keeps the session alive.
func (c *Conn) heartbeatLoop() {
	defer c.wg.Done()
	t := time.NewTicker(c.s.cfg.Heartbeat)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			c.s.heartbeat++
			_ = c.s.send(BuildHeartbeat(c.s.id, c.s.heartbeat))
		}
	}
}

// add appends a record and wakes all waiters.
func (c *Conn) add(rec ControlRecord) {
	c.mu.Lock()
	c.recs = append(c.recs, rec)
	if len(c.recs) > historyLen {
		c.recs = c.recs[len(c.recs)-historyLen:]
	}
	c.total++
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
}

// fail records a fatal reader error and wakes all waiters.
func (c *Conn) fail(err error) {
	c.mu.Lock()
	c.readErr = fmt.Errorf("read: %w", err)
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
}

// Mark returns a position in the record stream: only records received after
// it are considered by the Wait functions.
func (c *Conn) Mark() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

// await returns the first record after mark for which match is true, or false
// after wait (or when ctx ends).
func (c *Conn) await(ctx context.Context, mark int, match func(ControlRecord) bool, wait time.Duration) (ControlRecord, bool, error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		c.mu.Lock()
		first := c.total - len(c.recs) // absolute index of recs[0]
		for i := max(mark, first); i < c.total; i++ {
			if rec := c.recs[i-first]; match(rec) {
				c.mu.Unlock()
				return rec, true, nil
			}
		}
		ch, err := c.changed, c.readErr
		c.mu.Unlock()
		if err != nil {
			return ControlRecord{}, false, err
		}
		select {
		case <-ch:
		case <-timer.C:
			return ControlRecord{}, false, nil
		case <-ctx.Done():
			return ControlRecord{}, false, ctx.Err()
		}
	}
}

// WaitFor waits for a record of the given kind (an answer or a push) that
// arrived after mark.
func (c *Conn) WaitFor(ctx context.Context, kind ReadKind, mark int, wait time.Duration) (ControlRecord, error) {
	rec, ok, err := c.await(ctx, mark, kind.accepts, wait)
	if err != nil {
		return rec, err
	}
	if !ok {
		return rec, fmt.Errorf("%w: %v", ErrNoAnswer, kind)
	}
	return rec, nil
}

// Read requests a status record and waits for the answer. The request is
// idempotent, so it is sent a second time when no answer arrives within the
// resend interval. PushBattery cannot be requested (use WaitFor).
func (c *Conn) Read(ctx context.Context, kind ReadKind, wait time.Duration) (ControlRecord, error) {
	req, err := buildRead(c.s.id, kind)
	if err != nil {
		return ControlRecord{}, err
	}
	mark := c.Mark()
	match := kind.accepts
	for attempt := 0; ; attempt++ {
		if err := c.s.send(req); err != nil {
			return ControlRecord{}, err
		}
		slice := wait
		if attempt == 0 && wait > c.resendAfter {
			slice = c.resendAfter // leave time for the second try
		}
		rec, ok, err := c.await(ctx, mark, match, slice)
		if err != nil || ok {
			return rec, err
		}
		if attempt == 1 || slice == wait {
			return ControlRecord{}, fmt.Errorf("%w: %v", ErrNoAnswer, kind)
		}
		wait -= slice
	}
}

// WriteResult describes a settings write.
type WriteResult struct {
	Acked bool // the camera acknowledged the command
	Sends int  // how often the record was sent (2 only for resent idempotent commands)
	Mark  int  // record stream position before the first send (for WaitFor)
}

// Write sends an allow-listed settings write and waits for its acknowledgement
// (a type 2 record of the same class, sub 0). Idempotent commands are sent a second
// time when no acknowledgement arrives within the resend interval; toggles
// (flip, mirror) are sent exactly once. The command is validated before
// anything is sent. Without acknowledgement the error wraps ErrNotAcked and the
// state on the camera is unknown.
func (c *Conn) Write(ctx context.Context, cmd Cmd, wait time.Duration) (WriteResult, error) {
	req, err := BuildSetting(c.s.id, cmd)
	if err != nil {
		return WriteResult{}, err
	}
	res := WriteResult{Mark: c.Mark()}
	match := func(r ControlRecord) bool {
		return r.Type == RecordControlResponse && r.Class == cmd.Class && r.Sub == 0
	}
	for {
		if err := c.s.send(req); err != nil {
			return res, err
		}
		res.Sends++
		slice := wait
		if cmd.Idempotent && res.Sends == 1 && wait > c.resendAfter {
			slice = c.resendAfter
		}
		_, ok, err := c.await(ctx, res.Mark, match, slice)
		if err != nil {
			return res, err
		}
		if ok {
			res.Acked = true
			return res, nil
		}
		if !cmd.Idempotent || res.Sends == 2 || slice == wait {
			return res, fmt.Errorf("%w: %s", ErrNotAcked, cmd.Name)
		}
		wait -= slice
	}
}

// Addr returns the address of the camera this Conn talks to.
func (c *Conn) Addr() netip.Addr { return c.s.cam.Addr() }
