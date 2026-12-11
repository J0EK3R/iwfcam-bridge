// This file downloads a recording from the SD card (read-only towards the card).
//
// Verified on a real camera: the request is class 0x0f sub 6 with the 104 byte
// payload {name[0x64], u32 offset}; the answer is ONE type 1 control record of
// class 0x0f sub 7 {name[0x64], u32 offset, u32 len, data[len]} (len 896 for the
// first chunk). The camera sends one chunk per request, so the client drives the
// transfer: it asks for the next offset (offset += len).
//
// Where the file ends: the Size field of the recordings list is NOT the length of the
// file (it is far too small; the camera keeps delivering chunks far beyond it). The real
// length is in the AVI header of the first chunk: the u32 at file offset 4 ("RIFF" size
// "AVI ") plus 8. The download runs to that length. If the header is not usable (not a
// RIFF, 0, absurdly large, e.g. while the clip is still being recorded) the end is the
// first chunk with len 0 (EOF), and a hard cap (MaxBytes) stops a camera that never ends.
//
// A chunk that does not arrive is asked for again (the request is idempotent); the
// transfer fails with a clear error when the camera stops delivering.
package protocol

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"
)

// Errors of the download.
var (
	// ErrNoData means the camera never delivered the first chunk.
	ErrNoData = errors.New("the camera does not deliver the recording")
	// ErrDownloadStalled means chunks stopped arriving part way.
	ErrDownloadStalled = errors.New("the download stalled")
	// ErrThumbUnsupported: the thumbnail request (0x0f/8) is not implemented by the
	// camera firmware tested (it never answers); it is not offered.
	ErrThumbUnsupported = errors.New("thumbnails are not supported by this camera")
	// ErrDownloadTooLarge means the recording did not end within MaxBytes.
	ErrDownloadTooLarge = errors.New("the recording is larger than the download limit")
	// ErrBadRecording means the downloaded bytes are not an AVI file.
	ErrBadRecording = errors.New("the downloaded file is not an AVI")
)

// Layout of a 0x0f/7 chunk record payload.
const (
	chunkOffOffset = 0x64
	chunkOffLen    = 0x68
	chunkHeaderLen = 0x6c
)

// DownloadOptions tune DownloadSDFile; zero values give the defaults.
type DownloadOptions struct {
	// ChunkWait is how long one chunk is awaited before the request is repeated (default 1.5 s).
	ChunkWait time.Duration
	// Retries is how often one chunk request is repeated before the download
	// fails (default 3, i.e. four requests per chunk).
	Retries int
	// Total caps the whole transfer (default 30 minutes: several MB in chunks of 896 bytes take a while).
	Total time.Duration
	// MaxBytes is the hard cap of the file size (default 200 MiB): it also bounds the RIFF size that is
	// trusted and stops a camera that never signals the end.
	MaxBytes int64
}

// defaultMaxBytes is the default of DownloadOptions.MaxBytes.
const defaultMaxBytes = 200 << 20

// riffTotal returns the file size announced by the AVI header at the start of the first chunk
// (RIFF size + 8), or 0 when the header is not usable (no RIFF/AVI, zero, or larger than max).
func riffTotal(first []byte, max int64) int64 {
	if len(first) < 12 || string(first[:4]) != "RIFF" || string(first[8:12]) != "AVI " {
		return 0
	}
	total := int64(binary.LittleEndian.Uint32(first[4:])) + 8
	if total < 12 || total > max {
		return 0
	}
	return total
}

// parseChunk decodes a 0x0f/7 payload; ok is false when it is malformed or belongs to another file.
func parseChunk(p []byte, name string) (offset uint32, data []byte, ok bool) {
	if len(p) < chunkHeaderLen || cString(p[:sdNameField]) != name {
		return 0, nil, false
	}
	offset = binary.LittleEndian.Uint32(p[chunkOffOffset:])
	n := int(binary.LittleEndian.Uint32(p[chunkOffLen:]))
	if n < 0 || n > len(p)-chunkHeaderLen { // n == 0 is the end of the file
		return 0, nil, false
	}
	return offset, p[chunkHeaderLen : chunkHeaderLen+n], true
}

// DownloadSDFile reads the recording name chunk by chunk into dst and reports the progress after
// every chunk (total is 0 while the length is unknown). It returns the number of bytes written. It
// writes nothing to the card. The name must be a valid recording name. The caller checks the result
// (see VerifyAVI) and handles the temporary file. See the file comment for how the end is found.
func (c *Conn) DownloadSDFile(ctx context.Context, name string, dst io.WriterAt, progress func(done, total int64), opts DownloadOptions) (int64, error) {
	if opts.ChunkWait <= 0 {
		opts.ChunkWait = 1500 * time.Millisecond
	}
	if opts.Retries <= 0 {
		opts.Retries = 3
	}
	if opts.Total <= 0 {
		opts.Total = 30 * time.Minute
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = defaultMaxBytes
	}
	ctx, cancel := context.WithTimeout(ctx, opts.Total)
	defer cancel()
	var done, total int64
	for total == 0 || done < total {
		if done >= opts.MaxBytes {
			return done, fmt.Errorf("%w (%d bytes)", ErrDownloadTooLarge, opts.MaxBytes)
		}
		data, err := c.fetchChunk(ctx, name, uint32(done), opts)
		if err != nil {
			if done == 0 && errors.Is(err, ErrDownloadStalled) {
				return 0, fmt.Errorf("%w: no chunk arrived", ErrNoData)
			}
			return done, err
		}
		if len(data) == 0 { // EOF: the file ends here
			if done == 0 {
				return 0, fmt.Errorf("%w: empty file", ErrNoData)
			}
			return done, nil
		}
		if done == 0 {
			total = riffTotal(data, opts.MaxBytes)
		}
		if total > 0 {
			data = data[:min(int64(len(data)), total-done)] // do not write past the announced end
		}
		if _, err := dst.WriteAt(data, done); err != nil {
			return done, err
		}
		done += int64(len(data))
		if progress != nil {
			progress(done, total)
		}
	}
	return done, nil
}

// fetchChunk requests the chunk at offset and waits for the matching 0x0f/7 record.
func (c *Conn) fetchChunk(ctx context.Context, name string, offset uint32, opts DownloadOptions) ([]byte, error) {
	req, err := BuildSDDownload(c.s.id, name, offset)
	if err != nil {
		return nil, err
	}
	mark := c.Mark()
	var found []byte
	match := func(r ControlRecord) bool {
		if r.Class != classSD || r.Sub != 7 {
			return false
		}
		off, data, ok := parseChunk(r.Payload, name)
		if ok && off == offset {
			found = data
			return true
		}
		return false
	}
	for attempt := 0; attempt <= opts.Retries; attempt++ {
		if err := c.s.send(req); err != nil {
			return nil, err
		}
		if _, ok, err := c.await(ctx, mark, match, opts.ChunkWait); err != nil {
			return nil, err
		} else if ok {
			return found, nil
		}
	}
	return nil, fmt.Errorf("%w at offset %d", ErrDownloadStalled, offset)
}

// VerifyAVI checks that head (the first bytes of the file) is an AVI: "RIFF", any
// size, "AVI ". The size field is ignored on purpose (it is a placeholder).
func VerifyAVI(head []byte) error {
	if len(head) < 12 || string(head[:4]) != "RIFF" || string(head[8:12]) != "AVI " {
		return ErrBadRecording
	}
	return nil
}
