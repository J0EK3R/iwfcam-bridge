// Package rbl verifies the "RBL" OTA package format the camera firmware
// accepts (see docs/ota.md). It holds the one implementation of the
// download-time checks that is shared by the simulated camera (fakecam) and by
// the bridge, which verifies every image BEFORE it offers it for flashing
// (vendor download, user-supplied file and saved restore image alike).
//
// The checks are ported from the static firmware analysis (task 080): "RBL"
// magic normalisation, header-CRC32, full-length, size-fits-partition and
// body-CRC32. The firmware's pack-type check is NOT ported (its field layout is
// unknown). The body is never decrypted or decompressed here: that happens on
// the device's own next boot.
package rbl

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
)

// HeaderLen is the size of the RBL OTA header (0x60 bytes).
const HeaderLen = 96

// Verify runs the apply-time checks in the order the firmware is reconstructed
// to run them and returns the first failure (nil = the package would be
// accepted). The only extra guard is that an image shorter than the header
// cannot be parsed at all.
//
// maxPkg is the size-fits-partition limit for the package body in bytes; 0
// disables that check. The real partition size was never probed (task 080), so
// only the simulator passes a stand-in value. The bridge passes 0 when it
// verifies real images (vendor download, own file, restore image): the camera
// does its own size check at flash time, and a made-up limit here could
// wrongly reject a genuine image.
func Verify(img []byte, maxPkg uint32) error {
	if len(img) < HeaderLen {
		return fmt.Errorf("pack of %d bytes is shorter than the %d byte header", len(img), HeaderLen)
	}
	header := append([]byte(nil), img[:HeaderLen]...)
	// The device normalises the magic to "RBL\0" before checking the header
	// CRC, whatever the incoming magic word was (it never rejects on magic).
	copy(header[0:4], []byte("RBL\x00"))

	wantHdrCRC := binary.LittleEndian.Uint32(header[92:96])
	gotHdrCRC := crc32.ChecksumIEEE(header[:92])
	if gotHdrCRC != wantHdrCRC {
		return fmt.Errorf("header CRC32 mismatch: got 0x%08x want 0x%08x", gotHdrCRC, wantHdrCRC)
	}

	bodyCRCField := binary.LittleEndian.Uint32(header[76:80])
	pkgSize := binary.LittleEndian.Uint32(header[88:92])
	body := img[HeaderLen:]

	if int(pkgSize) != len(body) {
		return fmt.Errorf("Firmware download Len Error ! %d / %d!", len(body), pkgSize)
	}
	if maxPkg != 0 && pkgSize > maxPkg {
		return fmt.Errorf("UPD Too Big %d", pkgSize)
	}
	if gotBodyCRC := crc32.ChecksumIEEE(body); gotBodyCRC != bodyCRCField {
		return fmt.Errorf("body CRC32 mismatch: got 0x%08x want 0x%08x", gotBodyCRC, bodyCRCField)
	}
	return nil
}
