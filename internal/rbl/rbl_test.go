// Direct unit tests of the shared RBL verifier: the accept cases and every
// reject branch, including the optional size limit.
package rbl_test

import (
	"encoding/binary"
	"hash/crc32"
	"strings"
	"testing"

	"iwfcam-bridge/internal/fakecam"
	"iwfcam-bridge/internal/rbl"
)

// fixHeaderCRC recomputes the header CRC (bytes 0..91 with magic "RBL\0").
func fixHeaderCRC(img []byte) {
	h := append([]byte(nil), img[:92]...)
	copy(h[0:4], "RBL\x00")
	binary.LittleEndian.PutUint32(img[92:], crc32.ChecksumIEEE(h))
}

func TestVerify(t *testing.T) {
	good := func() []byte { return fakecam.BuildTestRBL([]byte("rbl unit test payload")) }
	cases := []struct {
		name    string
		mutate  func([]byte) []byte
		maxPkg  uint32
		wantErr string // substring; empty = accepted
	}{
		{"good", func(b []byte) []byte { return b }, 0, ""},
		{"any magic accepted", func(b []byte) []byte { copy(b[0:4], "ABCD"); return b }, 0, ""},
		{"short", func(b []byte) []byte { return b[:rbl.HeaderLen-1] }, 0, "shorter than"},
		{"header CRC", func(b []byte) []byte { b[20] ^= 1; return b }, 0, "header CRC32"},
		{"truncated body", func(b []byte) []byte { return b[:len(b)-1] }, 0, "Len Error"},
		{"extra byte", func(b []byte) []byte { return append(b, 0) }, 0, "Len Error"},
		{"body CRC", func(b []byte) []byte { b[rbl.HeaderLen] ^= 0xff; return b }, 0, "body CRC32"},
		{"over the limit", func(b []byte) []byte { return b }, 8, "Too Big"},
		{"limit disabled with 0", func(b []byte) []byte { return b }, 0, ""},
		{"within the limit", func(b []byte) []byte { return b }, 1 << 20, ""},
	}
	for _, c := range cases {
		err := rbl.Verify(c.mutate(good()), c.maxPkg)
		switch {
		case c.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error %v", c.name, err)
		case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
			t.Errorf("%s: error %v, want substring %q", c.name, err, c.wantErr)
		}
	}
	// A header whose size field matches a body beyond the limit but is otherwise consistent.
	img := good()
	fixHeaderCRC(img)
	if err := rbl.Verify(img, 0); err != nil {
		t.Errorf("re-fixed header rejected: %v", err)
	}
}
