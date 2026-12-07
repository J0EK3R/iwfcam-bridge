// This file builds a minimal, fully valid "RBL" OTA test fixture using the
// same packaging recipe the vendor's packager uses (gzip -> PKCS#7 pad ->
// AES-256-CBC -> 96 byte RBL header with CRC32/size fields), reconstructed
// from static firmware analysis (task 080) and ported from
// ~/apk-analysis/iwfcam/tools/fw_pack_rbl.py. It exists ONLY to build tiny
// synthetic images for tests (see fakecam's package doc comment): no real
// firmware is used, read or shipped anywhere in this repository. The gzip
// header bytes are not byte-for-byte identical to the vendor's custom header
// (mtime/XFL/OS): fakecam never decompresses the body, so only the RBL
// header/body CRC fields the device checks before writing need to match,
// which this fixture reproduces exactly.
package fakecam

import (
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"hash/crc32"
)

// otaTestAESKey and otaTestAESIV are the public packager defaults documented
// in docs/ota.md; they are not a secret of any specific device.
var (
	otaTestAESKey = []byte("0123456789ABCDEF0123456789ABCDEF")
	otaTestAESIV  = []byte("0123456789ABCDEF")
)

// BuildTestRBL packages raw as a minimal valid RBL OTA image: gzip, PKCS#7
// pad to the AES block size, AES-256-CBC encrypt, then prepend a 96 byte RBL
// header whose body-CRC32, hash (FNV-1a-32), raw_size, pkg_size and
// header-CRC32 fields are all correctly computed, so fakecam's verifyRBL
// (ota.go) accepts the result unmodified.
func BuildTestRBL(raw []byte) []byte {
	body := aesCBCEncrypt(pkcs7Pad(gzipStream(raw), aes.BlockSize))

	h := make([]byte, rblHeaderLen)
	copy(h[0:4], "RBL\x00") // magic used for the header-CRC32 computation
	binary.LittleEndian.PutUint32(h[76:80], crc32.ChecksumIEEE(body))
	binary.LittleEndian.PutUint32(h[80:84], fnv1a32(raw))
	binary.LittleEndian.PutUint32(h[84:88], uint32(len(raw)))
	binary.LittleEndian.PutUint32(h[88:92], uint32(len(body)))
	binary.LittleEndian.PutUint32(h[92:96], crc32.ChecksumIEEE(h[:92]))
	// Genuine images overwrite the magic afterwards; the device normalises it
	// back to "RBL\0" before checking, so any value here is accepted - using
	// the vendor's own overwrite bytes keeps this fixture realistic.
	copy(h[0:4], []byte{0x20, 0x20, 0x80, 0x0c})

	return append(h, body...)
}

// gzipStream deflates raw into a gzip stream.
func gzipStream(raw []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, _ = w.Write(raw)
	_ = w.Close()
	return buf.Bytes()
}

// pkcs7Pad pads b to a multiple of block bytes (always adds 1..block bytes).
func pkcs7Pad(b []byte, block int) []byte {
	n := block - len(b)%block
	return append(append([]byte(nil), b...), bytes.Repeat([]byte{byte(n)}, n)...)
}

// aesCBCEncrypt encrypts plain (already a multiple of the AES block size)
// with the test key/IV above.
func aesCBCEncrypt(plain []byte) []byte {
	block, err := aes.NewCipher(otaTestAESKey)
	if err != nil {
		panic(err) // the fixed-size test key is always valid for AES-256
	}
	out := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, otaTestAESIV).CryptBlocks(out, plain)
	return out
}

// fnv1a32 is the 32-bit FNV-1a hash (offset basis 0x811c9dc5, prime
// 0x01000193), matching the firmware's hash field (never verified on the
// device itself, but filled in for a realistic fixture).
func fnv1a32(b []byte) uint32 {
	h := uint32(0x811c9dc5)
	for _, x := range b {
		h = (h ^ uint32(x)) * 0x01000193
	}
	return h
}
