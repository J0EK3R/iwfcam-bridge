// Package fakecam is an in-process fake of the camera's UDP service for tests:
// it answers searches, checks the login password, and streams synthetic MJPEG
// frames and ADPCM audio blocks fragmented exactly like the real camera. It can
// simulate a reboot (new session port), silence, lost fragments and wrong
// passwords. It is used by tests only.
package fakecam

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"
)

// Config selects the behaviour of the fake camera.
type Config struct {
	UID           string        // reported UID (default "FAKE-UID-0001")
	Password      string        // the password that is accepted
	AcceptHashed  bool          // accept the hashed login form
	AcceptPlain   bool          // accept the plain login form
	ForceResult   uint32        // when non-zero: answer every login with this result
	FramePeriod   time.Duration // time between video frames (default 20 ms)
	AudioPeriod   time.Duration // time between audio blocks (default 60 ms)
	FragmentBytes int           // chunk size (default 1032 like the real camera)
	IgnoreSearch  bool          // do not answer unicast searches (broadcast test)

	// Slots limits the number of simultaneous sessions (login result 2 when all
	// are used); a slot is only freed by a logout (class 3, sub 1). Zero keeps
	// the legacy behaviour: unlimited logins, session id always 1.
	Slots int
	// SessionID is the session id the camera gives at login when Slots is 0 (default 1). The
	// camera also puts it into the session field of its control records and reliable frames.
	SessionID uint32
	// NoAck swallows every settings write without any answer.
	NoAck bool
	// Revert acknowledges settings writes (and pushes the settings) but does not
	// change the state, like a camera that refuses the new value.
	Revert bool
	// NoPush suppresses the unsolicited 0x13/1 settings push after a write.
	NoPush bool
	// DropClasses lists control classes that are never answered.
	DropClasses []uint32
	// LossEvery drops every Nth video fragment with index >= 1 on its first
	// transmission (0: no loss). Dropped fragments are kept and resent when the
	// client requests them with a NAK, unless NoRetransmit is set.
	LossEvery    int
	NoRetransmit bool
	// BatteryPush sends the unsolicited battery record (class 0xd, sub 9) every 200 ms.
	BatteryPush bool

	// SD card model (sdcard.go). Defaults: a 30434 MiB card with 29315 MiB free
	// and the six sample recordings.
	NoCard               bool          // no card: size/free 0/0, empty list
	SDSizeMiB            int32         // capacity (with SDFreeMiB); 0 keeps the default
	SDFreeMiB            int32         // free space
	SDFiles              []SDFile      // recordings; nil = the six samples
	SDEmpty              bool          // a card without any recording (and nothing to list)
	SDRecording          bool          // nRecStatus = 1
	SDFragmentBytes      int           // bytes of the list datagram per reliable frame (default 0x408)
	SDDupFragments       bool          // send every list frame twice with the same packet id
	SDDropFirstFragment  bool          // lose the last fragment of the first list transmission
	SDFormatDelay        time.Duration // time until a format wipes the card
	SDLossPercent        int           // with SDLossy: the share of lost fragments per repetition (default 35)
	SDPlayFrames         int           // playback frames the camera streams before it stops by itself (default 120)
	SDLossy              bool          // every repetition of a long list loses about a third of the fragments, other ones each time
	SDNeverComplete      bool          // lose the last fragment of every transmission: the list never completes
	SDDownloadRIFFSet    bool          // use SDDownloadRIFF as the RIFF size field of the fake files (default: size - 8)
	SDDownloadRIFF       uint32        // the RIFF size field written when SDDownloadRIFFSet
	SDDownloadEOF        bool          // answer a request at or beyond the end of the file with a chunk of length 0
	SDDownloadEndless    bool          // never end: answer requests beyond the end with 896 zero bytes
	SDDownloadNoData     bool          // never answer a download request
	SDDownloadLoseOffset int           // never answer the download request at this offset (-1 = none, set SDDownloadLose)
	SDDownloadLose       bool          // enable SDDownloadLoseOffset
	SDDownloadDropFirst  bool          // lose the first reply of every chunk (the client must ask again)
	SDListNoData         bool          // answer a list request only with the empty acknowledgement
}

// Cmd is a control record received from the client (heartbeats excluded).
type Cmd struct {
	Class, Sub uint32
	Payload    []byte
}

// State is the camera state changed by the settings commands.
type State struct {
	IRMode                 uint32    // IR schedule mode (0 none, 2 active)
	IRWords                [3]uint32 // IR schedule mask words (96 slots of 15 minutes)
	IR                     bool      // night vision (IR LED) on
	LEDOff                 bool      // status LED switched off
	Brightness, Contrast   int
	FlipCount, MirrorCount int // flip and mirror are toggles: only counted
	Logouts                int
}

// SSID is the fake neighbouring network name placed in the Wi-Fi record; tests
// assert that it never shows up in any output.
const SSID = "TEST-SSID-NOT-FOR-OUTPUT"

// Cam is a running fake camera.
type Cam struct {
	cfg    Config
	search *net.UDPConn // answers searches (stands in for UDP 10104)
	info   *net.UDPConn // device info service (stands in for UDP 17900)

	mu        sync.Mutex
	session   *net.UDPConn // session service socket; replaced on Reboot
	closed    bool
	client    netip.AddrPort // peer of the current session
	liveMask  uint32
	streamer  chan struct{} // closed to stop the current streaming goroutine
	dropNext  bool          // drop the next video fragment with index 1
	silent    bool          // stop sending anything (simulates a hung camera)
	frameID   uint16
	camMS     uint32          // camera uptime clock for frame/audio timestamps
	sessionID uint32          // the session id given at the last login (0: none yet, 1 is used)
	sessions  map[uint32]bool // session ids in use (Slots mode)
	state     State
	received  []Cmd
	sent      map[uint16][][]byte // fragment records of recent frames (retransmit store)
	lossN     int                 // fragment counter for LossEvery
	nakItems  int                 // NAK items received
	otaResult OTAResult           // outcome of the most recent simulated OTA attempt (ota.go)
	sd        sdModel             // SD card model (sdcard.go)

	wg sync.WaitGroup

	// Observations for the tests (guarded by mu).
	Logins     int
	Heartbeats int
	AckItems   int
	LiveMasks  []uint32
	TimeSyncs  int
	Passwords  []string // password fields seen in login requests
}

// New starts a fake camera on loopback with ephemeral ports.
func New(cfg Config) (*Cam, error) {
	if cfg.UID == "" {
		cfg.UID = "FAKE-UID-0001"
	}
	if cfg.FramePeriod == 0 {
		cfg.FramePeriod = 20 * time.Millisecond
	}
	if cfg.AudioPeriod == 0 {
		cfg.AudioPeriod = 60 * time.Millisecond
	}
	if cfg.FragmentBytes == 0 {
		cfg.FragmentBytes = 1032
	}
	loop := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}
	search, err := net.ListenUDP("udp4", loop)
	if err != nil {
		return nil, err
	}
	info, err := net.ListenUDP("udp4", loop)
	if err != nil {
		search.Close()
		return nil, err
	}
	c := &Cam{cfg: cfg, search: search, info: info, sessions: map[uint32]bool{}, sent: map[uint16][][]byte{}}
	c.state.Brightness, c.state.Contrast = 50, 50
	c.state.IRMode, c.state.IRWords = 2, [3]uint32{0x001FFFFF, 0, 0xFFFFE000} // ON 19:15 -> OFF 05:15
	c.sd = newSDModel(cfg)
	if cfg.BatteryPush {
		c.wg.Add(1)
		go c.batteryLoop()
	}
	if err := c.openSession(); err != nil {
		search.Close()
		info.Close()
		return nil, err
	}
	c.wg.Add(2)
	go c.searchLoop()
	go c.infoLoop()
	return c, nil
}

// SearchPort is the port the fake answers searches on.
func (c *Cam) SearchPort() int { return c.search.LocalAddr().(*net.UDPAddr).Port }

// InfoPort is the port the fake answers device info requests on.
func (c *Cam) InfoPort() int { return c.info.LocalAddr().(*net.UDPAddr).Port }

// SessionPort is the current session port (changes on Reboot).
func (c *Cam) SessionPort() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session.LocalAddr().(*net.UDPAddr).Port
}

// Close stops the fake camera.
func (c *Cam) Close() {
	c.mu.Lock()
	c.closed = true
	c.stopStreamLocked()
	_ = c.session.Close()
	c.mu.Unlock()
	_ = c.search.Close()
	_ = c.info.Close()
	c.wg.Wait()
}

// Reboot drops the session and moves the session service to a new port, like a
// restarted camera does.
func (c *Cam) Reboot() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopStreamLocked()
	_ = c.session.Close()
	c.client = netip.AddrPort{}
	c.liveMask = 0
	c.silent = false
	return c.openSessionLocked()
}

// SetSilent makes the camera stop sending anything while it keeps receiving.
func (c *Cam) SetSilent(v bool) {
	c.mu.Lock()
	c.silent = v
	c.mu.Unlock()
}

// DropNextFragment discards fragment 1 of the next multi-fragment frame.
func (c *Cam) DropNextFragment() {
	c.mu.Lock()
	c.dropNext = true
	c.mu.Unlock()
}

// Snapshot returns a copy of the observation counters under the lock.
func (c *Cam) Snapshot() (logins, heartbeats, acks int, masks []uint32, timeSyncs int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Logins, c.Heartbeats, c.AckItems, append([]uint32(nil), c.LiveMasks...), c.TimeSyncs
}

// State returns a copy of the settings state.
func (c *Cam) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// Received returns a copy of all control records received so far.
func (c *Cam) Received() []Cmd {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Cmd(nil), c.received...)
}

// ActiveSessions returns the number of used session slots (Slots mode).
func (c *Cam) ActiveSessions() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.sessions)
}

// SeenPasswords returns the password fields received in login requests.
func (c *Cam) SeenPasswords() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.Passwords...)
}

func (c *Cam) openSession() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.openSessionLocked()
}

// openSessionLocked opens a new session socket and starts its read loop.
func (c *Cam) openSessionLocked() error {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return err
	}
	c.session = conn
	c.wg.Add(1)
	go c.sessionLoop(conn)
	return nil
}

// searchLoop answers 20-byte search requests with the current session port.
func (c *Cam) searchLoop() {
	defer c.wg.Done()
	buf := make([]byte, 2048)
	for {
		n, src, err := c.search.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		if n == 20 && string(buf[:4]) == "1TEG" && !c.cfg.IgnoreSearch {
			_, _ = c.search.WriteToUDPAddrPort(c.searchReply(), src)
		}
	}
}

// searchReply builds the 76-byte reply of the documented layout.
func (c *Cam) searchReply() []byte {
	b := make([]byte, 76)
	copy(b, "1TEG")
	binary.LittleEndian.PutUint16(b[4:], 0x0c)
	binary.LittleEndian.PutUint16(b[6:], 0x44)
	binary.LittleEndian.PutUint32(b[8:], 1)
	binary.LittleEndian.PutUint32(b[0xc:], 1)
	it := b[0x10:]
	binary.LittleEndian.PutUint32(it[0:], 0x200) // version
	binary.LittleEndian.PutUint32(it[8:], 3302761)
	binary.BigEndian.PutUint16(it[0x12:], uint16(c.SessionPort()))
	copy(it[0x14:], []byte{127, 0, 0, 1})
	copy(it[0x18:0x38], c.cfg.UID)
	it[0x3a] = 1
	return b
}

// sessionLoop handles login and session records until its socket is closed.
func (c *Cam) sessionLoop(conn *net.UDPConn) {
	defer c.wg.Done()
	buf := make([]byte, 65535)
	for {
		n, src, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		dg := buf[:n]
		switch string(dg[:min(4, n)]) {
		case "1TEG":
			c.handleLogin(conn, src, dg)
		case "2TEG":
			c.handleRecords(conn, src, dg)
		}
	}
}

// handleLogin checks the password field and answers with the result.
func (c *Cam) handleLogin(conn *net.UDPConn, src netip.AddrPort, dg []byte) {
	if len(dg) < 0x30 || binary.LittleEndian.Uint16(dg[4:]) != 0x0d {
		return
	}
	pw := string(bytes.TrimRight(dg[0x20:0x30], "\x00"))
	c.mu.Lock()
	c.Logins++
	c.Passwords = append(c.Passwords, pw)
	result := c.cfg.ForceResult
	if result == 0 && !c.passwordOK(pw) {
		result = 3
	}
	sid := cmp.Or(c.cfg.SessionID, 1)
	if result == 0 && c.cfg.Slots > 0 {
		if sid = c.freeSlotLocked(); sid == 0 {
			result = 2 // all slots in use
		} else {
			c.sessions[sid] = true
		}
	}
	if result == 0 {
		c.client = src
		c.sessionID = sid
	}
	c.mu.Unlock()

	resp := make([]byte, 92)
	copy(resp, "1TEG")
	binary.LittleEndian.PutUint16(resp[4:], 0x0e)
	binary.LittleEndian.PutUint16(resp[6:], 0x54)
	binary.LittleEndian.PutUint32(resp[0x14:], result)
	if result == 0 {
		binary.LittleEndian.PutUint32(resp[0x18:], sid) // session id
	}
	_, _ = conn.WriteToUDPAddrPort(resp, src)
}

// freeSlotLocked returns the lowest free session id or 0 when all are used.
func (c *Cam) freeSlotLocked() uint32 {
	for id := uint32(1); id <= uint32(c.cfg.Slots); id++ {
		if !c.sessions[id] {
			return id
		}
	}
	return 0
}

// passwordOK compares the login field with the accepted forms. The hashed form
// of the test password is computed by hashForTest (an independent copy of the
// documented algorithm, so the fake does not depend on the code under test).
func (c *Cam) passwordOK(field string) bool {
	return (c.cfg.AcceptPlain && field == c.cfg.Password) ||
		(c.cfg.AcceptHashed && field == hashForTest(c.cfg.Password))
}

// hashForTest implements the documented password hash independently.
func hashForTest(pwd string) string {
	if pwd == "" {
		return "\t0"
	}
	a, rs, js := uint32(0xF8C9), uint32(0), uint32(0x4E67C6A7)
	for _, ch := range []byte(pwd) {
		rs = rs*a + uint32(ch)
		a *= 0x5C6B7
		js ^= (js << 5) + uint32(ch) + (js >> 2)
	}
	v := uint64(rs&0xFFFF)<<32 | uint64(js)
	const hexd = "0123456789abcdef"
	var out []byte
	for ; v > 0; v >>= 4 {
		out = append([]byte{hexd[v&15]}, out...)
	}
	return "\t" + string(out)
}

// handleRecords processes control and ACK records of a session datagram.
func (c *Cam) handleRecords(conn *net.UDPConn, src netip.AddrPort, dg []byte) {
	for len(dg) >= 8 {
		typ := binary.LittleEndian.Uint16(dg[4:])
		total := 8 + int(binary.LittleEndian.Uint16(dg[6:]))
		if total > len(dg) {
			return
		}
		rec := dg[:total]
		dg = dg[total:]
		switch typ {
		case 1:
			c.handleControl(conn, src, rec)
		case 4:
			c.handleAck(conn, src, rec)
		}
	}
}

// handleAck counts ACK items and answers NAK items (00 00 00 00 | u16 frame id
// | u16 fragment index) with a retransmission of the stored fragment.
func (c *Cam) handleAck(conn *net.UDPConn, src netip.AddrPort, rec []byte) {
	if len(rec) < 0x10 {
		return
	}
	items := min(int(rec[0x0f]), (len(rec)-0x10)/8)
	for i := 0; i < items; i++ {
		it := rec[0x10+8*i:]
		if it[0] != 0 { // ACK item
			c.mu.Lock()
			c.AckItems++
			c.noteListAckLocked(binary.LittleEndian.Uint16(it[4:]))
			c.mu.Unlock()
			continue
		}
		id, idx := binary.LittleEndian.Uint16(it[4:]), int(binary.LittleEndian.Uint16(it[6:]))
		c.mu.Lock()
		c.nakItems++
		var frag []byte
		if frags := c.sent[id]; !c.cfg.NoRetransmit && idx < len(frags) {
			frag = frags[idx]
		}
		c.mu.Unlock()
		if frag != nil {
			c.write(conn, src, frag)
		}
	}
}

// NakItems returns how many NAK items the camera received.
func (c *Cam) NakItems() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nakItems
}

// handleControl reacts to live, heartbeat and time sync commands.
func (c *Cam) handleControl(conn *net.UDPConn, src netip.AddrPort, rec []byte) {
	if len(rec) < 0x14 {
		return
	}
	class := binary.LittleEndian.Uint32(rec[0xc:])
	sub := binary.LittleEndian.Uint32(rec[0x10:])
	c.mu.Lock()
	defer c.mu.Unlock()
	if class != 2 {
		var payload []byte
		if len(rec) > 0x1c {
			payload = append(payload, rec[0x1c:]...)
		}
		c.received = append(c.received, Cmd{Class: class, Sub: sub, Payload: payload})
	}
	if slices.Contains(c.cfg.DropClasses, class) {
		return
	}
	switch {
	case class == 2 && sub == 0:
		c.Heartbeats++
		c.sendControlLocked(conn, src, 2, 2, 0, nil)
	case class == 3 && sub == 1:
		c.state.Logouts++
		delete(c.sessions, binary.LittleEndian.Uint32(rec[8:]))
	case class == 0x22 && sub == 5:
		panic("fakecam: the sleep command 0x22/5 must never be sent")
	case class == 0x1a && sub == 3 && len(rec) >= 0x1c:
		c.handleOTATriggerLocked(conn, src, rec[0x1c:])
	case c.handleSDLocked(conn, src, class, sub, c.lastPayloadLocked()):
	case c.handleSettingLocked(conn, src, class, sub):
	case c.handleReadLocked(conn, src, class, sub):
	case class == 0x15 && sub == 2:
		c.TimeSyncs++
	case class == 0 && sub == 1 && len(rec) >= 0x24:
		mask := binary.LittleEndian.Uint32(rec[0x20:])
		c.LiveMasks = append(c.LiveMasks, mask)
		c.liveMask = mask
		c.sendControlLocked(conn, src, 1, 0, 8|mask, c.streamParamsLocked(mask))
		c.stopStreamLocked()
		if mask != 0 {
			c.client = src
			stop := make(chan struct{})
			c.streamer = stop
			c.wg.Add(1)
			go c.stream(conn, src, mask, stop)
		}
	}
}

// lastPayloadLocked returns the payload of the most recently received command.
func (c *Cam) lastPayloadLocked() []byte {
	if len(c.received) == 0 {
		return nil
	}
	return c.received[len(c.received)-1].Payload
}

func (c *Cam) stopStreamLocked() {
	if c.streamer != nil {
		close(c.streamer)
		c.streamer = nil
	}
}

// stream sends synthetic video (bit 0) and audio (bit 1) until stopped.
func (c *Cam) stream(conn *net.UDPConn, dst netip.AddrPort, mask uint32, stop chan struct{}) {
	defer c.wg.Done()
	vt := time.NewTicker(c.cfg.FramePeriod)
	at := time.NewTicker(c.cfg.AudioPeriod)
	defer vt.Stop()
	defer at.Stop()
	var audioN uint32
	for {
		select {
		case <-stop:
			return
		case <-vt.C:
			if mask&1 != 0 {
				c.sendFrame(conn, dst)
			}
		case <-at.C:
			if mask&2 != 0 {
				c.sendAudio(conn, dst, audioN)
				audioN++
			}
		}
	}
}

// write sends a datagram unless the camera is simulating silence.
func (c *Cam) write(conn *net.UDPConn, dst netip.AddrPort, b []byte) {
	c.mu.Lock()
	silent := c.silent
	c.mu.Unlock()
	if !silent {
		_, _ = conn.WriteToUDPAddrPort(b, dst)
	}
}

// TestJPEG returns a small synthetic JPEG (64x48 gradient) that encodes n in
// its colours, so tests can tell frames apart.
func TestJPEG(n int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for y := 0; y < 48; y++ {
		for x := 0; x < 64; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 4), G: uint8(y * 5), B: uint8(n * 7), A: 255})
		}
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90})
	return buf.Bytes()
}

// sendFrame builds one MJPEG frame (JPEG + pad byte + u32 LE length trailer)
// and sends it fragmented like the camera.
func (c *Cam) sendFrame(conn *net.UDPConn, dst netip.AddrPort) {
	c.mu.Lock()
	id := c.frameID
	c.frameID++
	ts := c.camMS
	c.camMS += uint32(c.cfg.FramePeriod / time.Millisecond)
	drop := c.dropNext
	c.mu.Unlock()

	jpg := TestJPEG(int(id))
	payload := append(append([]byte{}, jpg...), 0)
	payload = binary.LittleEndian.AppendUint32(payload, uint32(len(jpg)))
	frag := c.cfg.FragmentBytes
	count := (len(payload) + frag - 1) / frag
	records := make([][]byte, count)
	for i := 0; i < count; i++ {
		chunk := payload[i*frag : min((i+1)*frag, len(payload))]
		b := binary.LittleEndian.AppendUint32(nil, 1) // session id
		b = binary.LittleEndian.AppendUint16(b, 1)
		b = binary.LittleEndian.AppendUint16(b, 0) // subtype video
		b = binary.LittleEndian.AppendUint16(b, id)
		b = binary.LittleEndian.AppendUint16(b, uint16(i))
		b = binary.LittleEndian.AppendUint32(b, uint32(len(chunk)))
		if i == 0 {
			b = binary.LittleEndian.AppendUint32(b, uint32(len(payload)))
			b = binary.LittleEndian.AppendUint32(b, uint32(count))
			b = binary.LittleEndian.AppendUint16(b, 64)
			b = binary.LittleEndian.AppendUint16(b, 48)
			b = binary.LittleEndian.AppendUint32(b, ts)
		}
		records[i] = record(3, append(b, chunk...))
	}
	c.mu.Lock()
	c.sent[id] = records
	delete(c.sent, id-32) // keep the last 32 frames
	c.mu.Unlock()
	for i, rec := range records {
		if c.dropFragment(i, drop) {
			drop = false
			continue
		}
		c.write(conn, dst, rec)
	}
}

// dropFragment decides whether fragment i is lost on its first transmission:
// the one-shot DropNextFragment (fragment 1) or the periodic LossEvery.
func (c *Cam) dropFragment(i int, dropOnce bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i == 1 && dropOnce {
		c.dropNext = false
		return true
	}
	if c.cfg.LossEvery > 0 && i >= 1 {
		c.lossN++
		return c.lossN%c.cfg.LossEvery == 0
	}
	return false
}

// sendAudio sends one 516-byte ADPCM block whose header predictor is n (so the
// decoded first sample identifies the block).
func (c *Cam) sendAudio(conn *net.UDPConn, dst netip.AddrPort, n uint32) {
	blk := make([]byte, 516)
	binary.LittleEndian.PutUint16(blk, uint16(n))
	c.mu.Lock()
	id, ts := uint32(c.frameID), c.camMS
	c.mu.Unlock()
	b := binary.LittleEndian.AppendUint32(nil, 1)
	b = binary.LittleEndian.AppendUint16(b, 1)
	b = binary.LittleEndian.AppendUint16(b, 1) // subtype audio
	b = binary.LittleEndian.AppendUint32(b, id)
	b = binary.LittleEndian.AppendUint32(b, 516)
	b = binary.LittleEndian.AppendUint32(b, ts)
	c.write(conn, dst, record(3, append(b, blk...)))
}

// record wraps a body into a 2TEG record of the given type.
func record(typ uint16, body []byte) []byte {
	r := []byte("2TEG")
	r = binary.LittleEndian.AppendUint16(r, typ)
	r = binary.LittleEndian.AppendUint16(r, uint16(len(body)))
	return append(r, body...)
}
