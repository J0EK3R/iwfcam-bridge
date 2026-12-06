// This file implements the second LAN discovery service of the camera, the
// device info service on UDP 17900: an 8 byte request is answered without any
// login by a 240 byte record with network settings, MAC, firmware string and
// UID. The record also contains server names and a credential-like field; the
// parser deliberately never reads those bytes, so they cannot be shown, logged
// or stored. Discover merges the answers of both services per camera.
package protocol

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"
)

// DefaultInfoPort is the UDP port of the device info service.
const DefaultInfoPort = 17900

// infoReplyLen is the size of a device info answer.
const infoReplyLen = 0xF0

// BuildInfoRequest returns the 8 byte device info request: 00 00 seq 03 | u32 8.
func BuildInfoRequest(seq byte) []byte {
	return []byte{0x00, 0x00, seq, 0x03, 0x08, 0x00, 0x00, 0x00}
}

// DeviceInfo is the decoded device info answer (public fields only).
type DeviceInfo struct {
	IP, Netmask, Gateway netip.Addr
	MAC                  string // lower case, colon separated
	Firmware             string // e.g. "1.5.12 A BH&C"
	UID                  string
}

// ParseDeviceInfo decodes an answer: type byte 5 at 0, IPv4 at 0x14, netmask
// at 0x18, gateway at 0x20, MAC at 0x24 (6 bytes), firmware string at 0x2c
// (16 bytes), UID at 0xbc (32 bytes). Bytes 0x3c..0xbb (server names) and
// everything from 0xdc on (a credential-like field) are never read.
func ParseDeviceInfo(b []byte) (DeviceInfo, error) {
	if len(b) < infoReplyLen || b[0] != 0x05 {
		return DeviceInfo{}, ErrShortPacket
	}
	ip := func(off int) netip.Addr { return netip.AddrFrom4([4]byte(b[off : off+4])) }
	m := b[0x24:0x2a]
	return DeviceInfo{
		IP: ip(0x14), Netmask: ip(0x18), Gateway: ip(0x20),
		MAC:      fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", m[0], m[1], m[2], m[3], m[4], m[5]),
		Firmware: strings.TrimRight(strings.TrimSpace(cString(b[0x2c:0x3c])), ","),
		UID:      cString(b[0xbc:0xdc]),
	}, nil
}

// QueryInfo sends the device info request every Interval for the whole Timeout
// (unicast to IP when configured, else broadcast) and returns the answers,
// one per source address. An empty result is not an error.
func QueryInfo(ctx context.Context, o SearchOptions) (map[netip.Addr]DeviceInfo, error) {
	o = o.withDefaults()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, fmt.Errorf("info socket: %w", err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()

	dst := o.Broadcast
	if o.IP.IsValid() {
		dst = o.IP.String()
	}
	to, err := netip.ParseAddr(dst)
	if err != nil {
		return nil, fmt.Errorf("info address: %w", err)
	}
	out := map[netip.Addr]DeviceInfo{}
	nextSend, deadline := time.Now(), time.Now().Add(o.Timeout)
	buf := make([]byte, 2048)
	for seq := byte(1); ctx.Err() == nil; {
		if !time.Now().Before(nextSend) {
			if _, err := conn.WriteToUDPAddrPort(BuildInfoRequest(seq), netip.AddrPortFrom(to, uint16(o.InfoPort))); err != nil {
				o.Logger.Debug("info request failed", "err", err)
			}
			seq++
			nextSend = time.Now().Add(o.Interval)
		}
		_ = conn.SetReadDeadline(minTime(nextSend, deadline))
		n, src, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			continue
		}
		if info, err := ParseDeviceInfo(buf[:n]); err == nil && (!o.IP.IsValid() || src.Addr().Unmap() == o.IP) {
			out[src.Addr().Unmap()] = info
		}
	}
	return out, nil
}

// Discovered is one camera of Discover: the TEG search answer and/or the
// device info answer. Found.Port is 0 when only the info service answered.
type Discovered struct {
	Found
	Info *DeviceInfo // nil when the info service did not answer
}

// Addr returns the camera address (from the TEG answer, else the info answer).
func (d Discovered) Addr() netip.Addr {
	if d.Info != nil && d.Port == 0 {
		return d.Info.IP
	}
	return d.Found.Addr()
}

// Discover runs the TEG search and the device info query in parallel and merges
// the answers per camera (same UID, else same address). Sorted by address.
func Discover(ctx context.Context, o SearchOptions) ([]Discovered, error) {
	type infoRes struct {
		m   map[netip.Addr]DeviceInfo
		err error
	}
	ch := make(chan infoRes, 1)
	go func() { m, err := QueryInfo(ctx, o); ch <- infoRes{m, err} }()
	found, err := SearchAll(ctx, o)
	ir := <-ch
	if err != nil {
		return nil, err
	}
	if ir.err != nil { // the info service is optional: the TEG answers are enough
		o.withDefaults().Logger.Debug("device info query failed", "err", ir.err)
	}
	var out []Discovered
	used := map[netip.Addr]bool{}
	for _, f := range found {
		d := Discovered{Found: f}
		for src, info := range ir.m {
			if info.UID == f.UID && f.UID != "" || src == f.Addr() {
				info := info
				d.Info, used[src] = &info, true
				break
			}
		}
		out = append(out, d)
	}
	for src, info := range ir.m {
		if !used[src] && (o.UID == "" || info.UID == o.UID) {
			info := info
			out = append(out, Discovered{Found: Found{Camera: Camera{UID: info.UID, IP: info.IP}, Src: src}, Info: &info})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Addr().Less(out[j].Addr()) })
	return out, nil
}
