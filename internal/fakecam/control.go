// This file is the control-record part of the fake camera: it answers the
// documented read requests (power, Wi-Fi, device info, settings, stream
// parameters), executes the allow-listed settings writes (night vision, status
// LED, flip, mirror, brightness, contrast) with the camera's acknowledgement and
// push behaviour, and sends the unsolicited battery record. Used by tests only.
package fakecam

import (
	"cmp"
	"encoding/binary"
	"net"
	"net/netip"
	"time"
)

// Record types of the session layer (the fake does not import the protocol
// package on purpose: it is an independent description of the camera).
const (
	typeControl  = 1
	typeResponse = 2
)

// sendControlLocked sends a control record of the given type (1 = camera
// originated or read answer, 2 = acknowledgement) unless the camera is silent.
// Layout: u32 session | u32 class | u32 sub | u32 n | u32 0 | payload.
func (c *Cam) sendControlLocked(conn *net.UDPConn, dst netip.AddrPort, typ uint16, class, sub uint32, payload []byte) {
	if c.silent {
		return
	}
	b := binary.LittleEndian.AppendUint32(nil, cmp.Or(c.sessionID, 1)) // session id
	b = binary.LittleEndian.AppendUint32(b, class)
	b = binary.LittleEndian.AppendUint32(b, sub)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(payload)))
	b = binary.LittleEndian.AppendUint32(b, 0)
	_, _ = conn.WriteToUDPAddrPort(record(typ, append(b, payload...)), dst)
}

// ack sends the acknowledgement of a write: type 2, request class, sub 0, n 0.
// With NoAck nothing is sent.
func (c *Cam) ackLocked(conn *net.UDPConn, dst netip.AddrPort, class uint32) {
	if !c.cfg.NoAck {
		c.sendControlLocked(conn, dst, typeResponse, class, 0, nil)
	}
}

// handleSettingLocked executes a settings write. It returns false when the
// command is not a settings write. State changes are skipped with Revert.
func (c *Cam) handleSettingLocked(conn *net.UDPConn, dst netip.AddrPort, class, sub uint32) bool {
	apply := !c.cfg.Revert
	switch {
	case class == 0x13 && (sub == 3 || sub == 4):
		if apply {
			c.state.IR = sub == 3
		}
	case class == 0x13 && sub == 2:
		// IR schedule write (40 byte record): mode at 0x14, mask words at 0x18.
		if p := c.lastPayloadLocked(); apply && len(p) == 40 {
			c.state.IRMode = binary.LittleEndian.Uint32(p[0x14:])
			for i := range c.state.IRWords {
				c.state.IRWords[i] = binary.LittleEndian.Uint32(p[0x18+4*i:])
			}
		}
	case class == 0x13 && sub == 5:
		if apply {
			// The LED value travels in the payload (VV at byte 2); read from the
			// last received command.
			p := c.received[len(c.received)-1].Payload
			c.state.LEDOff = len(p) >= 3 && p[2] == 1
		}
	case class == 0x8 && (sub == 1 || sub == 2):
		if sub == 1 {
			c.state.FlipCount++
		} else {
			c.state.MirrorCount++
		}
	case class == 0x6 || class == 0x7:
		if apply && sub <= 100 {
			if class == 0x6 {
				c.state.Brightness = int(sub)
			} else {
				c.state.Contrast = int(sub)
			}
		}
	default:
		return false
	}
	c.ackLocked(conn, dst, class)
	if class == 0x13 && !c.cfg.NoAck && !c.cfg.NoPush {
		c.sendControlLocked(conn, dst, typeControl, 0x13, 1, c.settingsPayloadLocked())
	}
	return true
}

// handleReadLocked answers a read request. It returns false for other commands.
func (c *Cam) handleReadLocked(conn *net.UDPConn, dst netip.AddrPort, class, sub uint32) bool {
	switch {
	case class == 0x22 && sub == 0:
		c.sendControlLocked(conn, dst, typeResponse, 0x22, 0, c.powerPayload())
	case class == 0xe && sub == 2:
		c.sendControlLocked(conn, dst, typeResponse, 0xe, 2, wifiPayload())
	case class == 0x1a && sub == 0:
		c.sendControlLocked(conn, dst, typeResponse, 0x1a, 0, devicePayload())
	case class == 0x13 && sub == 1:
		c.sendControlLocked(conn, dst, typeResponse, 0x13, 1, c.settingsPayloadLocked())
	default:
		return false
	}
	return true
}

// streamParamsLocked builds the stream parameter answer: width and height at
// 0x10/0x14, brightness at 0x1c, contrast at 0x20.
func (c *Cam) streamParamsLocked(mask uint32) []byte {
	p := make([]byte, 56)
	binary.LittleEndian.PutUint32(p[0x00:], mask)
	binary.LittleEndian.PutUint32(p[0x10:], 640)
	binary.LittleEndian.PutUint32(p[0x14:], 480)
	binary.LittleEndian.PutUint32(p[0x1c:], uint32(c.state.Brightness))
	binary.LittleEndian.PutUint32(p[0x20:], uint32(c.state.Contrast))
	return p
}

// settingsPayloadLocked builds the 40 byte settings record: IR LED at 8, IR cut
// at 0xa, flags at 0xc (bit 0x10 set = status LED off), IR schedule mode at 0x14
// and the three mask words at 0x18.
func (c *Cam) settingsPayloadLocked() []byte {
	p := make([]byte, 40)
	binary.LittleEndian.PutUint32(p[0x14:], c.state.IRMode)
	for i, w := range c.state.IRWords {
		binary.LittleEndian.PutUint32(p[0x18+4*i:], w)
	}
	if c.state.IR {
		binary.LittleEndian.PutUint16(p[8:], 1)
	}
	var flags uint32
	if c.state.LEDOff {
		flags |= 0x10
	}
	binary.LittleEndian.PutUint32(p[0xc:], flags)
	return p
}

// powerPayload builds the power record: 87 %, 4120 mV, idle 60 s, sleep mode off.
func (c *Cam) powerPayload() []byte {
	p := make([]byte, 60)
	p[2] = 87
	binary.LittleEndian.PutUint16(p[4:], 4120)
	binary.LittleEndian.PutUint16(p[6:], 60)
	return p
}

// wifiPayload builds the Wi-Fi record: connected, two entries of 36 bytes with
// the (fake) SSID in the first 32 bytes, signal at +0x22, connected at +0x23.
func wifiPayload() []byte {
	p := make([]byte, 12+2*36)
	binary.LittleEndian.PutUint32(p[0:], 1) // bit 0: connected
	copy(p[4:], []byte{192, 0, 2, 77})      // station address (never printed)
	binary.LittleEndian.PutUint32(p[8:], 2) // declared entries
	copy(p[12:], SSID)                      // entry 0: connected network
	p[12+0x22], p[12+0x23] = 78, 1          // signal 78 %, connected
	copy(p[12+36:], SSID+"-OTHER")          // entry 1: neighbour
	p[12+36+0x22], p[12+36+0x23] = 95, 0    // stronger, but not connected
	return p
}

// devicePayload builds the device record: hardware 1.2.3.4 at 0x3c, firmware
// 1.5.12.0 at 0x40 (bytes in print order).
func devicePayload() []byte {
	p := make([]byte, 104)
	copy(p[0x3c:], []byte{1, 2, 3, 4})
	copy(p[0x40:], []byte{1, 5, 12, 0})
	return p
}

// batteryLoop pushes the unsolicited battery record (class 0xd, sub 9) every
// 200 ms to the current client: report type 16 at 8, value at 0xc (87 %,
// charging bit 8), millivolt at 0x10.
func (c *Cam) batteryLoop() {
	defer c.wg.Done()
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for range t.C {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return
		}
		if c.client.IsValid() {
			p := make([]byte, 20)
			binary.LittleEndian.PutUint32(p[8:], 16)
			binary.LittleEndian.PutUint32(p[0xc:], 87|1<<8)
			binary.LittleEndian.PutUint32(p[0x10:], 4150)
			c.sendControlLocked(c.session, c.client, typeControl, 0xd, 9, p)
		}
		c.mu.Unlock()
	}
}

// Values of the device info answer (documentation / test values).
const (
	InfoMAC      = "02:00:5e:00:53:01"
	InfoFirmware = "1.5.12 A BH&C"
	// InfoServer and InfoSecret fill the parts of the answer that must never be
	// shown: a server name and the credential-like field at 0xe2.
	InfoServer = "server1.example.test"
	InfoSecret = "FAKE-FACTORY-SECRET"
)

// infoLoop answers 8 byte device info requests (00 00 seq type | u32 8).
func (c *Cam) infoLoop() {
	defer c.wg.Done()
	buf := make([]byte, 2048)
	for {
		n, src, err := c.info.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		if n == 8 && buf[0] == 0 && buf[4] == 8 && !c.cfg.IgnoreSearch {
			_, _ = c.info.WriteToUDPAddrPort(c.infoReply(buf[2]), src)
		}
	}
}

// infoReply builds the 240 byte answer: type 5, seq, length 0xf0, IPv4 at
// 0x14, netmask 0x18, gateway 0x20, MAC 0x24, firmware 0x2c, server names at
// 0x3c/0x5c/0x7c/0x9c, UID at 0xbc and the credential-like string at 0xe2.
func (c *Cam) infoReply(seq byte) []byte {
	b := make([]byte, 0xf0)
	b[0], b[2], b[4] = 5, seq, 0xf0
	copy(b[0x14:], []byte{127, 0, 0, 1})
	copy(b[0x18:], []byte{255, 255, 255, 0})
	copy(b[0x20:], []byte{127, 0, 0, 254})
	copy(b[0x24:], []byte{0x02, 0x00, 0x5e, 0x00, 0x53, 0x01})
	copy(b[0x2c:], InfoFirmware+",")
	for _, off := range []int{0x3c, 0x5c, 0x7c, 0x9c} {
		copy(b[off:], InfoServer)
	}
	copy(b[0xbc:], c.cfg.UID)
	copy(b[0xe2:], InfoSecret)
	return b
}
