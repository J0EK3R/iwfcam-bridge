// This file implements the LAN device search: the 20-byte request that is sent
// to UDP port 10104 (unicast or broadcast) and the camera's 76-byte answer that
// tells us the UDP port of the session service. That port changes whenever the
// camera restarts, therefore a search is done before every login.
package protocol

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"
)

// ErrCameraNotFound is returned when no matching camera answered the search.
var ErrCameraNotFound = errors.New("camera not found")

// Camera describes one search reply item.
type Camera struct {
	Version   uint32     // item +0x00: format version (>= 0x100 means HashLevel is valid)
	ID1       uint32     // item +0x04: server id 1 (0 while never logged in to a server)
	ID2       uint32     // item +0x08: server id 2; both ids are echoed in the login request
	Port      uint16     // item +0x12 (BE): UDP port of the session service
	IP        netip.Addr // item +0x14: LAN IPv4 address of the camera
	UID       string     // item +0x18: 32-byte NUL terminated device id
	HashLevel uint8      // item +0x3a: non-zero when the camera understands the hashed password
}

// Offsets inside a search reply datagram (absolute) and of the first item.
const (
	searchItemOffset = 0x10 // first item starts after header(8) + u32 1 + u32 count
	searchItemLen    = 0x3C // 60 bytes; 68 when the extension flag at +0x3b is set
	searchItemExtLen = 0x44
	searchReplyMin   = searchItemOffset + searchItemLen
)

// BuildSearchRequest returns the 20-byte search request: header (cmd 0x000b,
// payload length 12) and the payload u32 1, u32 0, u32 0.
func BuildSearchRequest() []byte {
	p := buildLoginHeader(cmdSearchRequest, 12)
	p = binary.LittleEndian.AppendUint32(p, 1) // payload word 0: always 1
	return append(p, 0, 0, 0, 0, 0, 0, 0, 0)   // payload words 1 and 2: zero
}

// ParseSearchReply parses a search reply datagram (cmd 0x000c) and returns the
// first item. It accepts 60 and 68 byte items and rejects everything else
// (wrong magic or command, no item, truncated data) without panicking.
func ParseSearchReply(dg []byte) (Camera, error) {
	var c Camera
	if len(dg) < searchReplyMin || string(dg[:4]) != magicLogin ||
		binary.LittleEndian.Uint16(dg[4:]) != cmdSearchReply {
		return c, ErrShortPacket
	}
	if binary.LittleEndian.Uint32(dg[0xc:]) == 0 { // item count
		return c, ErrShortPacket
	}
	it := dg[searchItemOffset:]
	c.Version = binary.LittleEndian.Uint32(it[0x00:])
	c.ID1 = binary.LittleEndian.Uint32(it[0x04:])
	c.ID2 = binary.LittleEndian.Uint32(it[0x08:])
	c.Port = binary.BigEndian.Uint16(it[0x12:]) // network byte order
	c.IP = netip.AddrFrom4([4]byte(it[0x14:0x18]))
	c.UID = cString(it[0x18:0x38])
	if c.Version >= 0x100 {
		c.HashLevel = it[0x3a]
	}
	return c, nil
}

// cString returns b up to the first NUL byte as a string. Control characters
// and non-ASCII bytes are replaced by '?', so camera-supplied text can be
// printed without side effects (terminal escape sequences, broken JSON).
func cString(b []byte) string {
	if i := strings.IndexByte(string(b), 0); i >= 0 {
		b = b[:i]
	}
	out := make([]byte, len(b))
	for i, c := range b {
		if c < 0x20 || c > 0x7e {
			c = '?'
		}
		out[i] = c
	}
	return string(out)
}

// SearchOptions controls Search.
type SearchOptions struct {
	IP        netip.Addr    // camera address; invalid = search by broadcast only
	UID       string        // optional UID filter (used when IP is not set)
	Port      int           // destination port of the request, default 10104
	Broadcast string        // broadcast address, default 255.255.255.255
	Timeout   time.Duration // give up after this long, default 5 s
	Interval  time.Duration // resend interval of the request, default 500 ms
	InfoPort  int           // UDP port of the device info service, default 17900
	// BroadcastAfter is how long unicast is tried alone before the broadcast
	// is added (only when IP is set), default 2 s.
	BroadcastAfter time.Duration
	Logger         *slog.Logger
}

// withDefaults fills in unset fields.
func (o SearchOptions) withDefaults() SearchOptions {
	if o.Port == 0 {
		o.Port = DefaultSearchPort
	}
	if o.Broadcast == "" {
		o.Broadcast = "255.255.255.255"
	}
	if o.Timeout == 0 {
		o.Timeout = 5 * time.Second
	}
	if o.InfoPort == 0 {
		o.InfoPort = DefaultInfoPort
	}
	if o.Interval == 0 {
		o.Interval = 500 * time.Millisecond
	}
	if o.BroadcastAfter == 0 {
		o.BroadcastAfter = 2 * time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

// Search looks for the camera. With IP set the request is sent unicast every
// Interval and, after BroadcastAfter, additionally as broadcast; without IP
// only the broadcast is used. The camera answers to the sender address of the
// request, so a socket on an ephemeral port is sufficient. Replies are
// accepted from the configured IP, or - without IP - from the camera whose UID
// matches (any camera if no UID is configured).
func Search(ctx context.Context, o SearchOptions) (Camera, error) {
	o = o.withDefaults()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return Camera{}, fmt.Errorf("search socket: %w", err)
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	go func() { <-ctx.Done(); _ = conn.SetReadDeadline(time.Now()) }() // unblock reads on cancel

	req := BuildSearchRequest()
	start := time.Now()
	nextSend := start
	buf := make([]byte, 2048)
	for ctx.Err() == nil {
		if !time.Now().Before(nextSend) {
			sendSearch(conn, req, o, time.Since(start) >= o.BroadcastAfter)
			nextSend = time.Now().Add(o.Interval)
		}
		_ = conn.SetReadDeadline(minTime(nextSend, start.Add(o.Timeout)))
		n, src, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			continue // deadline: loop re-checks ctx and the send timer
		}
		cam, err := ParseSearchReply(buf[:n])
		if err != nil || !matchesSearch(cam, src.Addr(), o) {
			continue
		}
		o.Logger.Debug("search reply", "uid", cam.UID, "ip", cam.IP, "port", cam.Port)
		return cam, nil
	}
	if err := context.Cause(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return Camera{}, err // parent cancelled
	}
	return Camera{}, ErrCameraNotFound
}

// sendSearch sends the request unicast (when an IP is configured) and, when
// requested or when no IP is known, to the broadcast address. Send errors are
// logged at debug level only: the next round retries.
func sendSearch(conn *net.UDPConn, req []byte, o SearchOptions, withBroadcast bool) {
	if o.IP.IsValid() {
		_, err := conn.WriteToUDPAddrPort(req, netip.AddrPortFrom(o.IP, uint16(o.Port)))
		if err != nil {
			o.Logger.Debug("unicast search failed", "err", err)
		}
	}
	if withBroadcast || !o.IP.IsValid() {
		if b, err := netip.ParseAddr(o.Broadcast); err == nil {
			if _, err := conn.WriteToUDPAddrPort(req, netip.AddrPortFrom(b, uint16(o.Port))); err != nil {
				o.Logger.Debug("broadcast search failed", "err", err)
			}
		}
	}
}

// matchesSearch decides whether a reply belongs to the camera we look for.
func matchesSearch(c Camera, src netip.Addr, o SearchOptions) bool {
	if o.IP.IsValid() {
		return src.Unmap() == o.IP || c.IP == o.IP
	}
	return o.UID == "" || c.UID == o.UID
}

// minTime returns the earlier of two times.
func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// Found is one camera that answered SearchAll.
type Found struct {
	Camera
	Src netip.Addr // source address of the reply datagram
}

// Addr returns the camera's LAN address: the address field of the reply, or the
// datagram source when the field is empty.
func (f Found) Addr() netip.Addr {
	if f.IP.IsValid() && !f.IP.IsUnspecified() {
		return f.IP
	}
	return f.Src.Unmap()
}

// SearchAll sends the search request every Interval for the whole Timeout (to
// the broadcast address, or unicast to IP when one is configured) and returns
// every camera that answered, once per UID (once per address when the reply
// has no UID), sorted by address. An empty result is not an error. A UID in the
// options filters the replies.
func SearchAll(ctx context.Context, o SearchOptions) ([]Found, error) {
	o = o.withDefaults()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, fmt.Errorf("search socket: %w", err)
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	req := BuildSearchRequest()
	seen := map[string]bool{}
	var found []Found
	nextSend := time.Now()
	deadline := nextSend.Add(o.Timeout)
	buf := make([]byte, 2048)
	for ctx.Err() == nil {
		if !time.Now().Before(nextSend) {
			sendSearch(conn, req, o, false)
			nextSend = time.Now().Add(o.Interval)
		}
		_ = conn.SetReadDeadline(minTime(nextSend, deadline))
		n, src, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			continue // deadline: the loop re-checks ctx and the send timer
		}
		cam, err := ParseSearchReply(buf[:n])
		if err != nil || !matchesSearch(cam, src.Addr(), o) {
			continue
		}
		key := cam.UID
		if key == "" {
			key = src.Addr().String()
		}
		if !seen[key] {
			seen[key] = true
			found = append(found, Found{Camera: cam, Src: src.Addr()})
		}
	}
	if err := context.Cause(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return found, err // the parent was cancelled
	}
	sort.Slice(found, func(i, j int) bool { return found[i].Addr().Less(found[j].Addr()) })
	return found, nil
}
