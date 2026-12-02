// This file prepares camera JPEGs for the RTP/JPEG packetiser (RFC 2435),
// which walks the marker segments itself and expects them back to back. The
// camera inserts 0xFF fill bytes between segments, which are legal JPEG but
// confuse that walker, so the header is rewritten without them.
package output

import (
	"errors"
	"fmt"
)

// ErrUnsupportedJPEG is returned for images the RTP/JPEG format cannot carry.
var ErrUnsupportedJPEG = errors.New("unsupported JPEG")

// CanonicalJPEG returns the JPEG with all header segments back to back (no fill
// bytes) and verifies the constraints of RTP/JPEG: baseline, 8-bit, 3
// components, dimensions that are multiples of 8 and below 2040. The entropy
// coded data after the scan header is copied unchanged.
func CanonicalJPEG(src []byte) ([]byte, error) {
	if len(src) < 4 || src[0] != 0xFF || src[1] != 0xD8 {
		return nil, fmt.Errorf("%w: no SOI", ErrUnsupportedJPEG)
	}
	out := make([]byte, 0, len(src))
	out = append(out, 0xFF, 0xD8)
	pos := 2
	for {
		for pos < len(src) && src[pos] == 0xFF && pos+1 < len(src) && src[pos+1] == 0xFF {
			pos++ // skip fill bytes: 0xFF may be repeated before a marker
		}
		if pos+4 > len(src) || src[pos] != 0xFF {
			return nil, fmt.Errorf("%w: truncated header", ErrUnsupportedJPEG)
		}
		marker := src[pos+1]
		segLen := int(src[pos+2])<<8 | int(src[pos+3]) // includes the two length bytes
		if segLen < 2 || pos+2+segLen > len(src) {
			return nil, fmt.Errorf("%w: bad segment length", ErrUnsupportedJPEG)
		}
		seg := src[pos : pos+2+segLen]
		if marker == 0xC0 { // SOF0 baseline: check what RTP/JPEG can carry
			if err := checkSOF(seg[4:]); err != nil {
				return nil, err
			}
		}
		if marker == 0xC1 || marker == 0xC2 {
			return nil, fmt.Errorf("%w: not baseline", ErrUnsupportedJPEG)
		}
		out = append(out, seg...)
		pos += 2 + segLen
		if marker == 0xDA { // start of scan: the rest is entropy coded data
			return append(out, src[pos:]...), nil
		}
	}
}

// checkSOF validates the SOF0 payload (after the length field).
func checkSOF(p []byte) error {
	if len(p) != 15 || p[0] != 8 || p[5] != 3 {
		return fmt.Errorf("%w: need 8-bit, 3 components", ErrUnsupportedJPEG)
	}
	h := int(p[1])<<8 | int(p[2])
	w := int(p[3])<<8 | int(p[4])
	if w == 0 || h == 0 || w%8 != 0 || h%8 != 0 || w >= 2040 || h >= 2040 {
		return fmt.Errorf("%w: size %dx%d", ErrUnsupportedJPEG, w, h)
	}
	return nil
}
