// This file streams a recording from the SD card (read-only towards the card).
//
// Verified on a real camera: playback is started with class 0x0f sub 3 op 3 (payload
// {op, start, 0, name[0x24]}, 120 bytes). The camera then sends the recording as
// Motion-JPEG like the live stream, about 12 frames per second: every JPEG frame is one
// message of the reliable layer (type 3, subtype 0x00030001, CHANNEL 2) split into
// fragments of at most 0x408 bytes (frame layout in reliable.go), plus a few class 0x0f
// sub 5 control records. Every type 3 frame must be acknowledged (Conn does that). Op 5
// stops the playback; op 4 goes to a position, op 7 sets the speed (control ops are sent
// twice, 100 ms apart). Whether the payload of a message carries a frame header in front of the
// JPEG is not verified, so the JPEG is located inside the payload (SOI within the first 64
// bytes, up to the last EOI) instead of assuming an offset. Op 2 (delete) cannot be built.
package protocol

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"
)

// Errors of the playback.
var (
	// ErrPlaybackNoData means the camera did not start streaming (not every build supports it).
	ErrPlaybackNoData = errors.New("the camera does not deliver a playback stream")
	// ErrBadFrame means a playback message did not contain a JPEG.
	ErrBadFrame = errors.New("playback message without a JPEG")
)

// PlayOptions tune PlaySDFile; zero values give the defaults.
type PlayOptions struct {
	// Start is the start argument of the play request (0 = from the beginning; the
	// unit is not verified).
	Start uint32
	// Seek, when non-nil, sends a goto (op 4) with this position right after the start.
	Seek *uint32
	// Speed, when non-nil, sends a speed (op 7) with this value right after the start.
	Speed *uint32
	// FirstFrameWait is how long the first frame is awaited before the request is repeated once and
	// then ErrPlaybackNoData is returned (default 6 s in total).
	FirstFrameWait time.Duration
	// EndAfter ends the playback when no frame arrived for this long once frames were flowing: the
	// recording is over (default 4 s).
	EndAfter time.Duration
}

// playback receives the stream frames of a running playback.
type playback struct {
	reasm  *reliableReasm
	frames chan []byte
}

// feed adds a type 3 frame; a completed message is queued (dropped when the consumer is too slow).
func (p *playback) feed(rec []byte) {
	if dg := p.reasm.Add(rec, time.Now()); dg != nil {
		select {
		case p.frames <- dg:
		default: // the consumer is slow: drop the frame rather than block the reader
		}
	}
}

// extractJPEG finds the JPEG inside a playback message: SOI within the first 64 bytes up to the last
// EOI. A trailer after the EOI (like the live stream has) is cut off.
func extractJPEG(msg []byte) ([]byte, error) {
	start := bytes.Index(msg[:min(len(msg), 64)], []byte{0xff, 0xd8})
	end := bytes.LastIndex(msg, []byte{0xff, 0xd9})
	if start < 0 || end < start+2 {
		return nil, ErrBadFrame
	}
	return msg[start : end+2], nil
}

// sendPlayOp sends a control op once (play) or twice 100 ms apart (every other op).
func (c *Conn) sendPlayOp(op PlayOp, arg uint32, name string, twice bool) error {
	req, err := BuildSDPlay(c.s.id, op, arg, name)
	if err != nil {
		return err
	}
	if err := c.s.send(req); err != nil {
		return err
	}
	if twice {
		time.Sleep(100 * time.Millisecond)
		return c.s.send(req)
	}
	return nil
}

// PlaySDFile plays the recording name and calls onFrame for every JPEG frame until the recording
// ends (no frame for EndAfter), onFrame returns an error or ctx is cancelled. It returns nil when
// frames were delivered and the playback ended, ErrPlaybackNoData when the camera never started.
// The playback is always stopped (op 5, twice) before it returns, also after a cancelled ctx.
func (c *Conn) PlaySDFile(ctx context.Context, name string, opts PlayOptions, onFrame func(jpeg []byte, at time.Time) error) error {
	if !ValidRecordingName(name) {
		return fmt.Errorf("%w: recording name %q", ErrBadValue, name)
	}
	if opts.FirstFrameWait <= 0 {
		opts.FirstFrameWait = 3 * time.Second // per request; the request is sent twice
	}
	if opts.EndAfter <= 0 {
		opts.EndAfter = 4 * time.Second
	}
	pb := &playback{reasm: newStreamReasm(c.s.id), frames: make(chan []byte, 64)}
	c.play.Store(pb)
	defer c.play.Store(nil)
	defer func() { // never leave the camera streaming
		_ = c.sendPlayOp(PlayStop, 0, "", true)
	}()

	if err := c.sendPlayOp(PlayStart, opts.Start, name, false); err != nil {
		return err
	}
	if opts.Seek != nil {
		if err := c.sendPlayOp(PlayGoto, *opts.Seek, "", true); err != nil {
			return err
		}
	}
	if opts.Speed != nil {
		if err := c.sendPlayOp(PlaySpeed, *opts.Speed, "", true); err != nil {
			return err
		}
	}
	got, attempts := 0, 1
	timer := time.NewTimer(opts.FirstFrameWait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case msg := <-pb.frames:
			jpeg, err := extractJPEG(msg)
			if err != nil {
				continue // not a picture (e.g. a control payload): skip it
			}
			got++
			if err := onFrame(jpeg, time.Now()); err != nil {
				return err
			}
			timer.Reset(opts.EndAfter)
		case <-timer.C:
			switch {
			case got > 0:
				return nil // the recording is over
			case attempts == 1: // nothing yet: ask once more
				attempts++
				if err := c.sendPlayOp(PlayStart, opts.Start, name, false); err != nil {
					return err
				}
				timer.Reset(opts.FirstFrameWait)
			default:
				return ErrPlaybackNoData
			}
		}
	}
}
