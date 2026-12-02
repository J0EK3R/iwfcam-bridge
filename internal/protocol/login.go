// This file implements the login request (cmd 0x000d) and its response
// (cmd 0x000e). There is no challenge: the password travels in a 16-byte field,
// either as plain text or in the hashed form of password.go.
package protocol

import (
	"encoding/binary"
	"errors"
	"net/netip"
)

// Login result codes (u32 at offset 0x14 of the response).
const (
	ResultOK            = 0
	ResultInvalidID     = 1 // ids or addresses rejected
	ResultFull          = 2 // all 8 session slots are in use
	ResultWrongPassword = 3
)

// Errors reported by the login handshake.
var (
	// ErrAuth means the camera rejected the password (result 3).
	ErrAuth = errors.New("camera rejected the password")
	// ErrFull means the camera has no free session slot (result 2).
	ErrFull = errors.New("camera has no free session slot")
	// ErrLoginRefused covers all other non-zero login results.
	ErrLoginRefused = errors.New("camera refused the login")
)

// loginRequestLen is the size of the login request without a user name.
const loginRequestLen = 48

// LoginRequest holds the values of a login request.
type LoginRequest struct {
	ID1, ID2  uint32     // copied from the search reply (0 for a camera never seen by a server)
	LocalIP   netip.Addr // our IPv4 address as the camera sees it
	LocalPort uint16     // our UDP port; the camera sends the media there
	Password  [PasswordFieldLen]byte
}

// BuildLoginRequest returns the 48-byte login request:
//
//	0x00 "1TEG" | 0x04 u16 0x000d | 0x06 u16 40
//	0x08 u32 id0 (0) | 0x0c u32 id1 | 0x10 u32 id2
//	0x14 u32 public IP (0 on the LAN) | 0x18 u16 public port (0)
//	0x1a u16 BE local UDP port | 0x1c u32 local IPv4 (network order)
//	0x20 char[16] password
func BuildLoginRequest(r LoginRequest) []byte {
	p := buildLoginHeader(cmdConnectRequest, loginRequestLen-8)
	p = binary.LittleEndian.AppendUint32(p, 0) // id0: only learned from a server
	p = binary.LittleEndian.AppendUint32(p, r.ID1)
	p = binary.LittleEndian.AppendUint32(p, r.ID2)
	p = append(p, 0, 0, 0, 0, 0, 0)                   // public IP and public port: unused on the LAN
	p = binary.BigEndian.AppendUint16(p, r.LocalPort) // BE
	var ip [4]byte                                    // stays 0.0.0.0 when no local address is known
	if r.LocalIP.Is4() {
		ip = r.LocalIP.As4()
	}
	p = append(p, ip[:]...)
	return append(p, r.Password[:]...)
}

// LoginResponse is the decoded login response.
type LoginResponse struct {
	Result  uint32 // ResultOK ... ResultWrongPassword
	Session uint32 // session id (1..8), the first field of every session record
}

// ParseLoginResponse decodes a login response (cmd 0x000e): result at 0x14,
// session id at 0x18.
func ParseLoginResponse(dg []byte) (LoginResponse, error) {
	if len(dg) < 0x1c || string(dg[:4]) != magicLogin ||
		binary.LittleEndian.Uint16(dg[4:]) != cmdConnectResponse {
		return LoginResponse{}, ErrShortPacket
	}
	return LoginResponse{
		Result:  binary.LittleEndian.Uint32(dg[0x14:]),
		Session: binary.LittleEndian.Uint32(dg[0x18:]),
	}, nil
}

// ResultError maps a non-zero login result to the matching error.
func ResultError(result uint32) error {
	switch result {
	case ResultOK:
		return nil
	case ResultWrongPassword:
		return ErrAuth
	case ResultFull:
		return ErrFull
	default:
		return ErrLoginRefused
	}
}
