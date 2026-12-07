// This file is an in-package table test of verifyRBL: every reject branch and
// the arbitrary-magic accept case (the device normalises the magic).
package fakecam

import (
	"encoding/binary"
	"hash/crc32"
	"strings"
	"testing"
)

// fixHeaderCRC recomputes the header CRC (over bytes 0..91 with magic "RBL\0").
func fixHeaderCRC(img []byte) {
	h := append([]byte(nil), img[:92]...)
	copy(h[0:4], "RBL\x00")
	binary.LittleEndian.PutUint32(img[92:], crc32.ChecksumIEEE(h))
}

func TestVerifyRBL(t *testing.T) {
	good := func() []byte { return BuildTestRBL([]byte("table test payload")) }
	cases := []struct {
		name    string
		mutate  func(img []byte) []byte
		wantErr string // substring; empty = accepted
	}{
		{"good", func(b []byte) []byte { return b }, ""},
		{"arbitrary magic still accepted", func(b []byte) []byte { copy(b[0:4], "ABCD"); return b }, ""},
		{"RBL magic accepted", func(b []byte) []byte { copy(b[0:4], "RBL\x00"); return b }, ""},
		{"short pack", func(b []byte) []byte { return b[:rblHeaderLen-1] }, "shorter than"},
		{"header CRC mismatch", func(b []byte) []byte { b[20] ^= 1; return b }, "header CRC32"},
		{"length mismatch (truncated body)", func(b []byte) []byte { return b[:len(b)-1] }, "Len Error"},
		{"length mismatch (extra byte)", func(b []byte) []byte { return append(b, 0) }, "Len Error"},
		{"too big", func(b []byte) []byte {
			// Forge a consistent header claiming a body beyond the partition.
			big := make([]byte, rblHeaderLen+maxPartitionSize+1)
			copy(big, b[:rblHeaderLen])
			binary.LittleEndian.PutUint32(big[88:], uint32(maxPartitionSize+1))
			fixHeaderCRC(big)
			return big
		}, "Too Big"},
		{"body CRC mismatch", func(b []byte) []byte { b[rblHeaderLen] ^= 0xff; return b }, "body CRC32"},
	}
	for _, c := range cases {
		err := verifyRBL(c.mutate(good()))
		switch {
		case c.wantErr == "" && err != nil:
			t.Errorf("%s: rejected: %v", c.name, err)
		case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
			t.Errorf("%s: err = %v, want containing %q", c.name, err, c.wantErr)
		}
	}
}
