// Package bridge glues the camera session to an output sink: it converts the
// protocol frames into media frames (JPEG trailer removal, ADPCM -> PCMU,
// timestamps) and keeps the session running across camera reboots, packet
// hiccups and network outages by reconnecting with a backoff.
package bridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"iwfcam-bridge/internal/output"
	"iwfcam-bridge/internal/protocol"
)

// Errors that end the bridge.
var (
	// ErrTooManyAuthFailures is returned after repeated "wrong password"
	// answers. The bridge stops instead of hammering the camera, which might
	// lock the account.
	ErrTooManyAuthFailures = errors.New("camera keeps rejecting the password")
	// ErrUnsupportedCodec is returned when the camera sends H.264, which this
	// version cannot forward.
	ErrUnsupportedCodec = errors.New("unsupported video codec (H.264); only MJPEG cameras are supported")
)

// SinkError wraps a failure of the output sink. It is fatal: go2rtc restarts
// the bridge, which is the cheapest way to repair a broken RTSP connection.
type SinkError struct{ Err error }

func (e *SinkError) Error() string { return "output: " + e.Err.Error() }
func (e *SinkError) Unwrap() error { return e.Err }

// Config configures Run.
type Config struct {
	Session protocol.Config   // camera connection settings
	Sink    output.Sink       // where the media goes
	Logger  *slog.Logger      // defaults to slog.Default()
	Backoff *protocol.Backoff // reconnect delays; defaults to protocol.NewBackoff()
	// MaxAuthFailures is the number of consecutive rejected logins after which
	// Run gives up (default 3).
	MaxAuthFailures int
	// StatsEvery is the interval of the statistics log line (default 30 s).
	StatsEvery time.Duration
}

// Run streams from the camera into the sink until ctx is cancelled (returns
// nil) or a fatal error occurs. Camera errors are retried with backoff.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Backoff == nil {
		cfg.Backoff = protocol.NewBackoff()
	}
	if cfg.MaxAuthFailures == 0 {
		cfg.MaxAuthFailures = 3
	}
	if cfg.StatsEvery == 0 {
		cfg.StatsEvery = 30 * time.Second
	}
	stats := cfg.Session.Stats
	if stats == nil {
		stats = &protocol.Stats{}
	}
	cfg.Session.Stats = stats
	if cfg.Session.Logger == nil {
		cfg.Session.Logger = cfg.Logger
	}
	log := cfg.Logger

	conv := newConverter(cfg.Sink, log)
	go logStats(ctx, log, stats, cfg.StatsEvery)
	defer logTotals(log, stats) // one summary line when the bridge ends

	// Report the accepted password right after the login, not when the
	// session ends, and narrow reconnects down to it.
	cfg.Session.OnLogin = func(used string) {
		cfg.Session.Passwords = rememberPassword(log, cfg.Session.Passwords, used)
	}

	authFails, reconnects := 0, 0
	for ctx.Err() == nil {
		conv.newSession()
		res, err := protocol.Run(ctx, cfg.Session, conv)
		if ctx.Err() != nil {
			return nil
		}
		if fatal := fatalError(err); fatal != nil {
			return fatal
		}
		if errors.Is(err, protocol.ErrAuth) {
			authFails++
			if authFails >= cfg.MaxAuthFailures {
				return fmt.Errorf("%w (%d attempts)", ErrTooManyAuthFailures, authFails)
			}
		} else if res.LiveFor > 0 {
			authFails = 0
		}
		reconnects++
		delay := cfg.Backoff.Next(res.LiveFor)
		log.Warn("session ended, reconnecting", "err", err, "live_for", res.LiveFor.Round(time.Millisecond),
			"retry_in", delay.Round(time.Millisecond), "reconnects", reconnects)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
	}
	return nil
}

// rememberPassword is called right after a successful login. When several password
// candidates were configured (no password given by the user) it logs which one
// worked and returns only that one, so reconnects do not try the others again.
// With a single candidate the list is returned unchanged.
func rememberPassword(log *slog.Logger, candidates []string, used string) []string {
	if len(candidates) < 2 {
		return candidates
	}
	switch used {
	case protocol.DefaultCameraPassword:
		log.Warn("camera accepted the factory default password 8888; set a password in the camera app")
	case "":
		log.Info("camera accepted the empty password")
	default:
		log.Info("camera accepted a candidate password")
	}
	return []string{used}
}

// fatalError returns err when it must end the bridge, nil when the camera
// session may simply be retried.
func fatalError(err error) error {
	var se *SinkError
	switch {
	case errors.As(err, &se), errors.Is(err, ErrUnsupportedCodec), errors.Is(err, protocol.ErrPasswordTooLong):
		return err
	}
	return nil
}

// logTotals writes the cumulative counters once (frames received, frames lost
// and the share of lost frames), e.g. to compare runs.
func logTotals(log *slog.Logger, st *protocol.Stats) {
	ok, dropped := st.VideoFrames.Load(), st.FramesDropped.Load()
	ratio := 0.0
	if ok+dropped > 0 {
		ratio = float64(dropped) / float64(ok+dropped)
	}
	log.Info("totals", "frames", ok, "dropped", dropped, "dropped_ratio", fmt.Sprintf("%.4f", ratio),
		"nak_items", st.NakItems.Load(), "bad_datagrams", st.BadDatagrams.Load())
}

// logStats writes one statistics line every interval until ctx ends.
func logStats(ctx context.Context, log *slog.Logger, st *protocol.Stats, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	var lastFrames uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			frames := st.VideoFrames.Load()
			log.Info("stats",
				"frames", frames, "fps", fmt.Sprintf("%.1f", float64(frames-lastFrames)/every.Seconds()),
				"dropped", st.FramesDropped.Load(), "audio_packets", st.AudioPackets.Load(),
				"bad_datagrams", st.BadDatagrams.Load(), "nak_items", st.NakItems.Load(), "bytes", st.Bytes.Load())
			lastFrames = frames
		}
	}
}
