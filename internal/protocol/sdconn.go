// This file holds the Conn operations for the SD card and the IR schedule:
// reading the card status and the recordings list, the guarded format, the
// read-modify-write of the record settings and of the IR schedule.
//
// Safety rules: every packet is built through buildGuarded (or the settings
// allow-list), the format needs FormatOptions.ConfirmErase and a present card,
// and the two writes derived from static analysis only (0x0f/1 and 0x13/2) are
// always a read-modify-write of the record the camera just reported, with a
// read-back verification. Nothing here sends more than the documented records.
package protocol

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Timing of the SD operations.
const (
	defaultListStall  = 10 * time.Second // a list read gives up when no new fragment arrived for this long
	listResendEvery   = 3 * time.Second  // the request is repeated this rarely: the camera repeats its reply by itself
	defaultFormatWait = 15 * time.Second // how long a format is polled for Free == Size
	defaultFormatPoll = 500 * time.Millisecond
	verifyPushWait    = 1500 * time.Millisecond // wait for the camera's re-sent record after a write
	verifySettle      = 300 * time.Millisecond  // pause before the second read-back
)

// ErrListIncomplete is returned when the recordings list arrived only partly; the
// partial list is returned with it.
var ErrListIncomplete = errors.New("recordings list incomplete")

// listPoll is how often ListSDFiles looks at the received packs.
const listPoll = 100 * time.Millisecond

// listPayloads returns the payloads of all list records (with data) after mark.
func (c *Conn) listPayloads(mark int) [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	first := c.total - len(c.recs)
	var out [][]byte
	for i := max(mark, first); i < c.total; i++ {
		if r := c.recs[i-first]; ReadSDFiles.accepts(r) {
			out = append(out, r.Payload)
		}
	}
	return out
}

// ErrFormatNotVerified is returned when the card did not report Free == Size
// within the polling time after a format.
var ErrFormatNotVerified = errors.New("format not confirmed: the card did not report all space free")

// SDFileList is the result of ListSDFiles.
type SDFileList struct {
	Files    []SDFile
	Declared int // entry count announced by the list header
}

// ReadSDConfig reads class 0x0f sub 0 and decodes the 120 byte struct. The
// empty acknowledgement the camera sends as well is skipped.
func (c *Conn) ReadSDConfig(ctx context.Context, wait time.Duration) (SDConfig, error) {
	rec, err := c.Read(ctx, ReadSDConfig, wait)
	if err != nil {
		return SDConfig{}, err
	}
	return ParseSDConfig(rec.Payload)
}

// ListSDFiles requests the recordings list (class 0x0f sub 2). wait is the hard cap of the whole read;
// it ends earlier when no new fragment arrived for 10 s (the transfer stalled), so a long list that
// keeps making progress gets the whole cap and a dead one fails quickly. The request is
// repeated every 3 s until a complete reply arrived (the camera re-sends the
// list in reliable frames, which Conn acknowledges and reassembles). A camera
// that only answers with the empty acknowledgement has no recordings (an empty
// list) when the card shows no used space; on a card with used space the missing
// list is an error (ErrNoAnswer), so a lost list never looks like 0 recordings.
func (c *Conn) ListSDFiles(ctx context.Context, wait time.Duration) (SDFileList, error) {
	req, err := buildRead(c.s.id, ReadSDFiles)
	if err != nil {
		return SDFileList{}, err
	}
	mark := c.Mark()
	deadline := time.Now().Add(wait)
	var partial SDFileList
	lastProgress, lastSeen := c.progress.Load(), time.Now()
	for nextSend := time.Now(); ; {
		if !time.Now().Before(nextSend) {
			if err := c.s.send(req); err != nil {
				return SDFileList{}, err
			}
			nextSend = time.Now().Add(listResendEvery)
		}
		// Wait a short step, then look at every complete list datagram that arrived (a
		// long list is one datagram in several reliable frames, re-sent until acknowledged).
		// It is complete when it holds all the entries its header announces.
		if _, _, err := c.await(ctx, mark, func(ControlRecord) bool { return false }, min(listPoll, max(time.Until(deadline), 0))); err != nil {
			return SDFileList{}, err
		}
		for _, payload := range c.listPayloads(mark) {
			files, declared, perr := ParseSDFiles(payload)
			if perr != nil {
				return SDFileList{}, perr
			}
			if len(files) >= declared {
				return SDFileList{Files: files, Declared: declared}, nil
			}
			if len(files) >= len(partial.Files) {
				partial = SDFileList{Files: files, Declared: declared}
			}
		}
		if p := c.progress.Load(); p != lastProgress {
			lastProgress, lastSeen = p, time.Now()
		}
		if !time.Now().Before(deadline) || (c.listStall > 0 && time.Since(lastSeen) > c.listStall) {
			break
		}
	}
	if len(partial.Files) > 0 || partial.Declared > 0 {
		return partial, fmt.Errorf("%w: only %d of %d entries arrived", ErrListIncomplete, len(partial.Files), partial.Declared)
	}
	// Only the empty acknowledgement seen: that is an empty list only when the card
	// really holds nothing. On a card with used space a lost list must not look like
	// "0 recordings", so it is an error then.
	if _, empty, _ := c.await(ctx, mark, func(r ControlRecord) bool {
		return r.Type == RecordControlResponse && r.Class == classSD && r.Sub == subSDList && len(r.Payload) == 0
	}, 0); empty {
		cfg, err := c.ReadSDConfig(ctx, 2*time.Second)
		if err == nil && (!cfg.CardPresent() || cfg.UsedMiB() == 0) {
			return SDFileList{}, nil
		}
		return SDFileList{}, fmt.Errorf("%w: the card holds data but no list arrived", ErrNoAnswer)
	}
	return SDFileList{}, fmt.Errorf("%w: %v", ErrNoAnswer, ReadSDFiles)
}

// awaitSDConfig waits for a 0x0f/0 payload record after mark.
func (c *Conn) awaitSDConfig(ctx context.Context, mark int, wait time.Duration) (SDConfig, error) {
	rec, err := c.WaitFor(ctx, ReadSDConfig, mark, wait)
	if err != nil {
		return SDConfig{}, err
	}
	return ParseSDConfig(rec.Payload)
}

// SetSDConfig changes record settings by read-modify-write: it reads the
// current struct, replaces only the settings named by m, sends the full 120
// bytes once (and once more when nothing answered, the write is idempotent) and
// verifies the result by the camera's re-sent record or an explicit read. It
// returns the configuration observed afterwards. ErrNotAcked means no answer at
// all (state unknown), ErrNotConfirmed that the camera reports other values.
// This write is derived from static analysis and unverified on real hardware.
func (c *Conn) SetSDConfig(ctx context.Context, m SDMutation, wait time.Duration) (SDConfig, error) {
	return c.setSDConfig(ctx, m, wait, true)
}

// SetSDConfigNoVerify is SetSDConfig without the read-back comparison: it only
// waits for the camera's answer to the write and returns what the camera
// reported then. Meant for callers that verify themselves.
func (c *Conn) SetSDConfigNoVerify(ctx context.Context, m SDMutation, wait time.Duration) (SDConfig, error) {
	return c.setSDConfig(ctx, m, wait, false)
}

// setSDConfig implements both variants.
func (c *Conn) setSDConfig(ctx context.Context, m SDMutation, wait time.Duration, verify bool) (SDConfig, error) {
	if m.Empty() {
		return SDConfig{}, fmt.Errorf("%w: nothing to change", ErrBadValue)
	}
	if err := m.Validate(); err != nil {
		return SDConfig{}, err
	}
	c.opMu.Lock()
	defer c.opMu.Unlock()
	cur, err := c.ReadSDConfig(ctx, wait)
	if err != nil {
		return SDConfig{}, err
	}
	payload, err := cur.WithChanges(m)
	if err != nil {
		return cur, err
	}
	req, err := buildGuarded(c.s.id, classSD, subSDWrite, payload, false)
	if err != nil {
		return cur, err
	}
	mark := c.Mark()
	var got SDConfig
	answered := false
	for send := 1; send <= 2 && !answered; send++ {
		if err := c.s.send(req); err != nil {
			return cur, err
		}
		slice := wait
		if send == 1 && wait > c.resendAfter {
			slice = c.resendAfter
		}
		if got, err = c.awaitSDConfig(ctx, mark, slice); err == nil {
			answered = true
		} else if !errors.Is(err, ErrNoAnswer) {
			return cur, err
		}
	}
	if !answered { // no push: ask once before giving up
		if got, err = c.ReadSDConfig(ctx, wait); err != nil {
			return cur, fmt.Errorf("%w: sd config", ErrNotAcked)
		}
	}
	if !verify {
		return got, nil
	}
	if !m.Matches(got) {
		sleepCtx(ctx, verifySettle) // the camera may need a moment to apply the values
		if got, err = c.ReadSDConfig(ctx, wait); err != nil {
			return cur, err
		}
	}
	if !m.Matches(got) {
		return got, fmt.Errorf("%w: the camera reports other record settings", ErrNotConfirmed)
	}
	return got, nil
}

// FormatSD erases the card (class 0x0f sub 4). Without ConfirmErase it returns
// ErrNotConfirmed before anything is read or sent. It refuses when no card is
// present or the status cannot be read, sends the empty format record exactly
// twice 100 ms apart, then polls until Free == Size (default 15 s). It returns
// the status before and after; ErrFormatNotVerified when the card never reported
// all space free.
func (c *Conn) FormatSD(ctx context.Context, opts FormatOptions) (before, after SDConfig, err error) {
	if !opts.ConfirmErase {
		return before, after, fmt.Errorf("%w: formatting needs an explicit confirmation", ErrNotConfirmed)
	}
	c.opMu.Lock()
	defer c.opMu.Unlock()
	if before, err = c.ReadSDConfig(ctx, 3*time.Second); err != nil {
		return before, after, fmt.Errorf("card status unreadable, not formatting: %w", err)
	}
	if !before.CardPresent() {
		return before, after, ErrNoCard
	}
	req, err := buildGuarded(c.s.id, classSD, subSDFormat, nil, opts.ConfirmErase)
	if err != nil {
		return before, after, err
	}
	// The one and only place that sends the format record: twice, as documented.
	if err := c.s.send(req); err != nil {
		return before, after, err
	}
	sleepCtx(ctx, formatResendGap)
	if err := c.s.send(req); err != nil {
		return before, after, err
	}
	return before, after, c.pollFormatted(ctx, opts, &after)
}

// pollFormatted reads the card until Free == Size and stores the last status
// in out. It returns nil when the card reported all space free.
func (c *Conn) pollFormatted(ctx context.Context, opts FormatOptions, out *SDConfig) error {
	wait, every := opts.PollTimeout, opts.PollInterval
	if wait <= 0 {
		wait = defaultFormatWait
	}
	if every <= 0 {
		every = defaultFormatPoll
	}
	deadline := time.Now().Add(wait)
	for {
		sleepCtx(ctx, every)
		if err := ctx.Err(); err != nil {
			return err
		}
		if cfg, err := c.ReadSDConfig(ctx, time.Second); err == nil {
			*out = cfg
			if cfg.CardPresent() && cfg.FreeRaw == cfg.SizeRaw {
				return nil
			}
		}
		if !time.Now().Before(deadline) {
			return ErrFormatNotVerified
		}
	}
}

// ReadIRSchedule reads the settings record (0x13/1) and decodes the schedule.
func (c *Conn) ReadIRSchedule(ctx context.Context, wait time.Duration) (IRSchedule, error) {
	rec, err := c.Read(ctx, ReadSettings, wait)
	if err != nil {
		return IRSchedule{}, err
	}
	return ParseIRSchedule(rec.Payload)
}

// SetIRSchedule changes the night-vision schedule by read-modify-write: the
// settings record the camera reported is sent back as 0x13/2 with only the mode
// and the three mask words replaced (all other fields echoed), acknowledged by
// the camera and verified through its pushed 0x13/1 or an explicit read. The
// write is idempotent and resent once when not acknowledged. It returns the
// schedule observed afterwards; errors as for SetSDConfig. Derived from static
// analysis and unverified on real hardware.
func (c *Conn) SetIRSchedule(ctx context.Context, ch IRChange, wait time.Duration) (IRSchedule, error) {
	return c.setIRSchedule(ctx, ch, wait, true)
}

// SetIRScheduleNoVerify is SetIRSchedule without the read-back: it returns the
// schedule that was sent once the camera acknowledged the write.
func (c *Conn) SetIRScheduleNoVerify(ctx context.Context, ch IRChange, wait time.Duration) (IRSchedule, error) {
	return c.setIRSchedule(ctx, ch, wait, false)
}

// setIRSchedule implements both variants.
func (c *Conn) setIRSchedule(ctx context.Context, ch IRChange, wait time.Duration, verify bool) (IRSchedule, error) {
	if !ch.SwitchOnly && !ch.Disable { // validate a window before connecting further
		if _, err := EncodeIRWindow(ch.OnMin, ch.OffMin); err != nil {
			return IRSchedule{}, err
		}
	}
	c.opMu.Lock()
	defer c.opMu.Unlock()
	cur, err := c.ReadIRSchedule(ctx, wait)
	if err != nil {
		return IRSchedule{}, err
	}
	mode, words, err := ch.target(cur)
	if err != nil {
		return cur, err
	}
	payload, err := cur.WithSchedule(mode, words)
	if err != nil {
		return cur, err
	}
	req, err := buildGuarded(c.s.id, classSettings, subIRSet, payload, false)
	if err != nil {
		return cur, err
	}
	mark := c.Mark()
	acked := false
	for send := 1; send <= 2 && !acked; send++ {
		if err := c.s.send(req); err != nil {
			return cur, err
		}
		slice := wait
		if send == 1 && wait > c.resendAfter {
			slice = c.resendAfter
		}
		_, acked, err = c.await(ctx, mark, func(r ControlRecord) bool {
			return r.Type == RecordControlResponse && r.Class == classSettings && r.Sub == 0
		}, slice)
		if err != nil {
			return cur, err
		}
	}
	if !acked {
		return cur, fmt.Errorf("%w: ir schedule", ErrNotAcked)
	}
	if !verify {
		return IRSchedule{Mode: mode, Words: words}, nil
	}
	want := func(s IRSchedule) bool { return s.Mode == mode && s.Words == words }
	got, err := c.observeIRSchedule(ctx, mark, wait)
	if err == nil && !want(got) {
		sleepCtx(ctx, verifySettle)
		got, err = c.ReadIRSchedule(ctx, wait)
	}
	if err != nil {
		return cur, err
	}
	if !want(got) {
		return got, fmt.Errorf("%w: the camera reports another schedule", ErrNotConfirmed)
	}
	return got, nil
}

// observeIRSchedule returns the schedule of the camera's pushed 0x13/1 record
// after mark, or an explicit read when none was pushed.
func (c *Conn) observeIRSchedule(ctx context.Context, mark int, wait time.Duration) (IRSchedule, error) {
	rec, err := c.WaitFor(ctx, ReadSettings, mark, verifyPushWait)
	if err != nil {
		if !errors.Is(err, ErrNoAnswer) {
			return IRSchedule{}, err
		}
		return c.ReadIRSchedule(ctx, wait)
	}
	return ParseIRSchedule(rec.Payload)
}

// sleepCtx waits for d or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
