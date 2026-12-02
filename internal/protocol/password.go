// Package protocol implements the LAN side of the camera's UDP "TEG" protocol:
// device search, login, the session record layer (control, media, ACK) and the
// frame reassembly. It never talks to any vendor server.
//
// This file contains the password encodings the camera accepts in the login
// request.
package protocol

import (
	"errors"
	"fmt"
)

// PasswordFieldLen is the size of the password field in the login request.
const PasswordFieldLen = 16

// MaxPasswordLen is the longest password that fits the 16-byte field when it
// is sent as plain text (one byte is kept for the terminating NUL). The hashed
// form is always short enough.
const MaxPasswordLen = PasswordFieldLen - 1

// DefaultCameraPassword is the factory password of the cameras.
const DefaultCameraPassword = "8888"

// ErrPasswordTooLong is returned for passwords that do not fit the login field.
var ErrPasswordTooLong = errors.New("password longer than 15 bytes")

// rsHash is the first of the two string hashes used by the hashed login form.
// The multiplier starts at 0xF8C9 and is multiplied by 0x5C6B7 after each
// byte; all arithmetic wraps at 32 bit.
func rsHash(b []byte) uint32 {
	a := uint32(0xF8C9)
	var h uint32
	for _, c := range b {
		h = h*a + uint32(c)
		a *= 0x5C6B7
	}
	return h
}

// jsHash is the second string hash (seed 0x4E67C6A7), 32 bit wrap-around.
func jsHash(b []byte) uint32 {
	h := uint32(0x4E67C6A7)
	for _, c := range b {
		h ^= (h << 5) + uint32(c) + (h >> 2)
	}
	return h
}

// HashedPassword returns the hashed login string: a TAB followed by the
// lower-case hex of ((RSHash & 0xFFFF) << 32 | JSHash). The empty password is
// sent as "\t0".
func HashedPassword(pwd string) string {
	if pwd == "" {
		return "\t0"
	}
	b := []byte(pwd)
	v := uint64(rsHash(b)&0xFFFF)<<32 | uint64(jsHash(b))
	return fmt.Sprintf("\t%x", v)
}

// PasswordField returns the 16-byte, NUL padded password field for the login
// request. With hashed set the hashed form is used, otherwise the plain text.
// Passwords longer than 15 bytes are rejected (the camera cannot store them).
func PasswordField(pwd string, hashed bool) ([PasswordFieldLen]byte, error) {
	var field [PasswordFieldLen]byte
	if len(pwd) > MaxPasswordLen {
		return field, ErrPasswordTooLong
	}
	s := pwd
	if hashed {
		s = HashedPassword(pwd)
	}
	copy(field[:], s) // the remaining bytes stay 0 (NUL padding)
	return field, nil
}
