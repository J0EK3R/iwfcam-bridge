package protocol_test

import (
	"io"
	"log/slog"
)

// newTextLogger returns a debug-level text logger writing to w.
func newTextLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}
