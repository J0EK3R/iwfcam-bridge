// This file is the SD-card and IR-schedule part of the fake camera. It models a
// card (capacity, free space, recordings), the record settings of control class
// 0x0f (sub 0 read, sub 1 write, sub 2 list, sub 4 format) and the IR schedule
// words of the settings record (0x13/1 push, 0x13/2 write).
//
// Like the rest of the fake it does NOT import the protocol package: the record
// layouts are written out independently from the documented description, so the
// tests cross-check both sides. Behaviours that mimic the real camera:
//   - sub 0 is answered by a type 1 record of 120 bytes AND an empty type 2
//     acknowledgement (sent first, so a reader that takes the first record for
//     the data fails);
//   - the recordings list is sent as reliable (type 3) control frames, fragmented,
//     and re-sent with a NEW packet id until the client acknowledges one;
//   - a format wipes the card (Free == Size), optionally after a delay.
//
// Used by tests only.
package fakecam

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"math/rand"
	"net"
	"net/netip"
	"time"
)

// SDFile is one recording of the fake card.
type SDFile struct {
	Name       string
	Start, End uint32 // camera local wall clock as time_t
	Size       uint32 // the Size field of the list (like the real camera it may be far smaller than the file)
	DataSize   uint32 // the real length of the file; 0 = Size
}

// SampleSDFiles returns the six 180 second clips of the documented sample list.
func SampleSDFiles() []SDFile {
	names := []string{
		"2026-12-09_08-20-13.avi", "2026-12-09_08-23-14.avi", "2026-12-09_08-26-15.avi",
		"2026-12-09_08-29-15.avi", "2026-12-09_08-32-15.avi", "2026-12-09_08-35-15.avi",
	}
	sizes := []uint32{45311, 45636, 44980, 45102, 45377, 45220}
	files := make([]SDFile, len(names))
	for i, n := range names {
		start := uint32(1796804414 + 181*i)
		files[i] = SDFile{Name: n, Start: start, End: start + 180, Size: sizes[i]}
	}
	return files
}

// SDSettings is the observable SD state (a copy).
type SDSettings struct {
	RecMode, RecLong uint32
	Voice, Loop      bool
	Schedule         [21]uint32 // record time-slot schedule, 7 days x 3 words
	SizeMiB, FreeMiB int32
	Files            int
	FormatCount      int // how many format records were received
	ListAckedIDs     int // distinct list packet ids the client acknowledged
}

// sdModel is the mutable card state (guarded by Cam.mu).
type sdModel struct {
	recStatus, recMode, recLong uint32
	voice, loop                 bool
	schedule                    [21]uint32
	size, free                  int32
	files                       []SDFile
	pktBase                     uint32          // list packet ids are pktBase+n, n = 1, 2, ...
	listIDs                     map[uint16]bool // low 16 bits of the list packet ids sent
	acked                       map[uint16]bool // list ids the client acknowledged
	formatCount                 int
	playStop                    chan struct{}   // closed to stop the running playback stream
	playFrames                  int             // frames sent by playbacks so far
	dropped                     map[string]bool // download chunks whose first reply was withheld
}

// newSDModel builds the initial card from the config.
func newSDModel(cfg Config) sdModel {
	m := sdModel{
		recMode: 2, recLong: 3, voice: true, loop: true,
		size: 30434, free: 29315,
		files:   cfg.SDFiles,
		listIDs: map[uint16]bool{}, acked: map[uint16]bool{},
	}
	for i := range m.schedule {
		m.schedule[i] = 0xffffffff
	}
	if cfg.SDSizeMiB != 0 {
		m.size, m.free = cfg.SDSizeMiB, cfg.SDFreeMiB
	}
	if m.files == nil && !cfg.SDEmpty {
		m.files = SampleSDFiles()
	}
	if cfg.SDEmpty { // a card without recordings has no used space
		m.free = m.size
	}
	if cfg.NoCard { // a camera without a card reports 0 / 0 and lists nothing
		m.size, m.free, m.files = 0, 0, nil
	}
	if cfg.SDRecording {
		m.recStatus = 1
	}
	return m
}

// SDState returns a copy of the SD model.
func (c *Cam) SDState() SDSettings {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := &c.sd
	return SDSettings{
		RecMode: m.recMode, RecLong: m.recLong, Voice: m.voice, Loop: m.loop, Schedule: m.schedule,
		SizeMiB: m.size, FreeMiB: m.free, Files: len(m.files), FormatCount: m.formatCount, ListAckedIDs: len(m.acked),
	}
}

// SetIRSchedule sets the camera's IR schedule (mode and the three mask words).
func (c *Cam) SetIRSchedule(mode uint32, words [3]uint32) {
	c.mu.Lock()
	c.state.IRMode, c.state.IRWords = mode, words
	c.mu.Unlock()
}

// sdConfigPayloadLocked builds the 120 byte struct: format 1, status, mode,
// 640x480, clip minutes, audio, loop, schedule words, size and free (MiB).
func (c *Cam) sdConfigPayloadLocked() []byte {
	m := &c.sd
	p := make([]byte, 120)
	le := binary.LittleEndian
	le.PutUint32(p[0x00:], 1)
	le.PutUint32(p[0x04:], m.recStatus)
	le.PutUint32(p[0x08:], m.recMode)
	le.PutUint16(p[0x0c:], 640)
	le.PutUint16(p[0x0e:], 480)
	le.PutUint32(p[0x10:], m.recLong)
	if m.voice {
		p[0x14] = 1
	}
	if m.loop {
		p[0x15] = 1
	}
	for i, w := range m.schedule {
		le.PutUint32(p[0x1c+4*i:], w)
	}
	le.PutUint32(p[0x70:], uint32(m.size))
	le.PutUint32(p[0x74:], uint32(m.free))
	return p
}

// sendSDConfigLocked answers a read (or announces a change) like the real
// camera: the empty type 2 acknowledgement first, then the type 1 record.
func (c *Cam) sendSDConfigLocked(conn *net.UDPConn, dst netip.AddrPort) {
	c.sendControlLocked(conn, dst, typeResponse, 0x0f, 0, nil)
	c.sendControlLocked(conn, dst, typeControl, 0x0f, 0, c.sdConfigPayloadLocked())
}

// handleSDLocked executes class 0x0f. It returns false for other classes.
// payload is the payload of the received record.
func (c *Cam) handleSDLocked(conn *net.UDPConn, dst netip.AddrPort, class, sub uint32, payload []byte) bool {
	if class != 0x0f {
		return false
	}
	switch sub {
	case 0:
		c.sendSDConfigLocked(conn, dst)
	case 1:
		c.applySDWriteLocked(conn, dst, payload)
	case 2:
		c.startListLocked(conn, dst)
	case 4:
		c.startFormatLocked(conn, dst)
	case 3, 6, 8:
		c.captureReplyLocked(conn, dst, sub, payload)
	}
	return true
}

// applySDWriteLocked applies the settings of a sub 1 write: mode, clip length,
// audio, loop and the schedule words (the status fields are ignored, like the
// camera does). With Revert the values are accepted but not applied.
func (c *Cam) applySDWriteLocked(conn *net.UDPConn, dst netip.AddrPort, p []byte) {
	if len(p) == 120 && !c.cfg.Revert && !c.cfg.NoAck {
		le := binary.LittleEndian
		m := &c.sd
		m.recMode = le.Uint32(p[0x08:])
		m.recLong = le.Uint32(p[0x10:])
		m.voice, m.loop = p[0x14] != 0, p[0x15] != 0
		for i := range m.schedule {
			m.schedule[i] = le.Uint32(p[0x1c+4*i:])
		}
	}
	if c.cfg.NoAck {
		return
	}
	if !c.cfg.NoPush {
		c.sendSDConfigLocked(conn, dst) // the camera re-sends sub 0 after a set
	} else {
		c.sendControlLocked(conn, dst, typeResponse, 0x0f, 0, nil)
	}
}

// startFormatLocked wipes the card (Free = Size) after cfg.SDFormatDelay. A
// format is ignored without a card. The second record of the documented pair
// simply wipes again.
func (c *Cam) startFormatLocked(conn *net.UDPConn, dst netip.AddrPort) {
	c.sd.formatCount++
	if c.sd.size <= 0 {
		return
	}
	wipe := func() {
		c.sd.free, c.sd.files = c.sd.size, nil
	}
	if c.cfg.SDFormatDelay <= 0 {
		wipe()
		return
	}
	if c.closed {
		return
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		// Sleep in small steps so that Close is not held up by a long delay.
		for waited := time.Duration(0); waited < c.cfg.SDFormatDelay; waited += 20 * time.Millisecond {
			time.Sleep(20 * time.Millisecond)
			c.mu.Lock()
			closed := c.closed
			c.mu.Unlock()
			if closed {
				return
			}
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if !c.closed {
			wipe()
		}
	}()
}

// listDatagramLocked builds the control datagram of the list reply: type 2,
// class 0x0f, sub 2, payload length, flag, then 12 byte header + entries + 8
// trailing pad bytes (as observed: length = count*108 + 0x14).
func (c *Cam) listDatagramLocked(files []SDFile) []byte {
	pl := make([]byte, 12, 12+108*len(files)+8)
	binary.LittleEndian.PutUint32(pl[0:], uint32(len(files)))
	binary.LittleEndian.PutUint32(pl[4:], 1) // tag
	binary.LittleEndian.PutUint32(pl[8:], 1) // format
	for _, f := range files {
		e := make([]byte, 108)
		copy(e, f.Name)
		for k := 0x24; k < 0x48; k += 4 { // firmware-internal pointers, ignored by clients
			binary.LittleEndian.PutUint32(e[k:], 0x20123450+uint32(k))
		}
		copy(e[0x48:], "1:/recdata.db")
		binary.LittleEndian.PutUint32(e[0x60:], f.Start)
		binary.LittleEndian.PutUint32(e[0x64:], f.End)
		binary.LittleEndian.PutUint32(e[0x68:], f.Size)
		pl = append(pl, e...)
	}
	pl = append(pl, make([]byte, 8)...)
	dg := make([]byte, 0, 20+len(pl))
	for _, v := range []uint32{2, 0x0f, 2, uint32(len(pl)), 0} {
		dg = binary.LittleEndian.AppendUint32(dg, v)
	}
	return append(dg, pl...)
}

// reliableFrame builds one type 3 reliable frame: the session id, subtype
// 0x00030001, pktid = message id | fragment index << 16, this fragment's length, the
// fragment count, a reserved 0, the total payload length (repeated on every fragment),
// then the fragment's data.
func reliableFrame(session, msg uint32, index, count, total int, data []byte) []byte {
	b := make([]byte, 0, 36+len(data))
	for _, v := range []uint32{session, 0x00030001, msg | uint32(index)<<16, uint32(len(data)), uint32(count), 0, uint32(total)} {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	return record(3, append(b, data...))
}

// startListLocked answers a list request. Without a card only the empty
// acknowledgement is sent. Otherwise a goroutine sends the datagram in
// fragments and repeats it with a new packet id until the client acknowledged
// one of the frames (at most 8 rounds).
func (c *Cam) startListLocked(conn *net.UDPConn, dst netip.AddrPort) {
	c.sendControlLocked(conn, dst, typeResponse, 0x0f, 2, nil)
	if c.sd.size <= 0 || c.cfg.SDListNoData || (len(c.sd.files) == 0 && c.cfg.SDEmpty) || c.silent || c.closed {
		return
	}
	c.wg.Add(1)
	go c.sendListRounds(conn, dst, c.listDatagramLocked(c.sd.files))
}

// sendListRounds transmits the datagram, each round with a fresh packet id.
func (c *Cam) sendListRounds(conn *net.UDPConn, dst netip.AddrPort, dg []byte) {
	defer c.wg.Done()
	frag := c.cfg.SDFragmentBytes
	if frag <= 0 {
		frag = 0x408 // the camera's fragment size
	}
	rounds := 8
	if c.cfg.SDLossy {
		rounds = 60
	}
	c.mu.Lock()
	sess := cmp.Or(c.sessionID, 1)
	c.mu.Unlock()
	rng := rand.New(rand.NewSource(7)) // reproducible losses
	loss := c.cfg.SDLossPercent
	if loss <= 0 {
		loss = 35
	}
	for round := 0; round < rounds; round++ {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return
		}
		c.sd.pktBase++
		pktid := c.sd.pktBase
		c.mu.Unlock()

		var frames [][]byte
		count := (len(dg) + frag - 1) / frag
		for i := 0; i < count; i++ {
			frames = append(frames, reliableFrame(sess, pktid&0xffff, i, count, len(dg), dg[i*frag:min((i+1)*frag, len(dg))]))
		}
		lose := len(frames) > 1 && (c.cfg.SDNeverComplete || (c.cfg.SDDropFirstFragment && round == 0))
		if c.cfg.SDLossy && len(frames) > 1 { // every repetition loses other fragments, never all of them
			var kept [][]byte
			for _, f := range frames {
				if rng.Intn(100) >= loss {
					kept = append(kept, f)
				}
			}
			frames, lose = kept, true
		}
		if lose {
			if !c.cfg.SDLossy {
				frames = frames[:len(frames)-1] // a lost last fragment: the datagram stays incomplete
			}
		} else {
			// Only a completely sent message counts as acknowledged by the client's frame ACKs
			// (the client acknowledges every frame it gets).
			c.mu.Lock()
			c.sd.listIDs[uint16(pktid)] = true
			c.mu.Unlock()
		}
		for _, f := range frames {
			c.write(conn, dst, f)
			if c.cfg.SDDupFragments {
				c.write(conn, dst, f) // same message id twice: must be delivered once
			}
		}
		time.Sleep(150 * time.Millisecond)
		c.mu.Lock()
		acked := c.sd.acked[uint16(pktid)]
		c.mu.Unlock()
		if acked {
			return
		}
	}
}

// noteListAckLocked records an ACK item for a list packet id.
func (c *Cam) noteListAckLocked(id uint16) {
	if c.sd.listIDs[id] {
		c.sd.acked[id] = true
	}
}

// captureReplyLocked answers the read-only capture requests with minimal made-up
// replies (the real formats are not verified): download (sub 6) -> two sub 7
// chunks, each a 0x6c byte header (name, offset, length) plus data; thumbnail
// (sub 8) -> one sub 8 record carrying a small JPEG; playback play (sub 3, op 3)
// -> three sub 5 records. Other playback ops are only acknowledged. An unknown
// recording name gets no data.
func (c *Cam) captureReplyLocked(conn *net.UDPConn, dst netip.AddrPort, sub uint32, p []byte) {
	le := binary.LittleEndian
	known := func(name string) bool {
		for _, f := range c.sd.files {
			if f.Name == name {
				return true
			}
		}
		return false
	}
	switch {
	case sub == 6 && len(p) == 104:
		name := string(p[:indexNUL(p[:0x64])])
		if !known(name) {
			return
		}
		c.downloadChunkLocked(conn, dst, name, int(le.Uint32(p[0x64:])))
	case sub == 8 && len(p) == 4:
		if int(le.Uint32(p)>>16) < len(c.sd.files) {
			c.sendControlLocked(conn, dst, typeControl, 0x0f, 8, TestJPEG(1))
		}
	case sub == 3 && len(p) == 120:
		switch le.Uint32(p) {
		case 3: // play: stream the recording until stopped (or the fake's 120 frames are out)
			if known(string(p[0x0c:0x0c+indexNUL(p[0x0c:0x30])])) && c.sd.playStop == nil && !c.closed {
				c.sd.playStop = make(chan struct{})
				c.wg.Add(1)
				go c.streamPlayback(conn, dst, c.sd.playStop)
			}
		case 5: // stop
			if c.sd.playStop != nil {
				close(c.sd.playStop)
				c.sd.playStop = nil
			}
		}
	}
}

// indexNUL returns the index of the first NUL byte (or the length).
func indexNUL(b []byte) int {
	for i, c := range b {
		if c == 0 {
			return i
		}
	}
	return len(b)
}

// FakeFileBytes returns the deterministic content of a fake recording: an AVI header
// with a placeholder RIFF size, then a repeating pattern.
func FakeFileBytes(name string, size uint32) []byte {
	return fakeFile(name, size, size-8)
}

// fakeFile builds the content with the given value in the RIFF size field.
func fakeFile(name string, size, riff uint32) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(i*7 + len(name))
	}
	if size >= 12 {
		copy(b, "RIFF")
		binary.LittleEndian.PutUint32(b[4:], riff)
		copy(b[8:], "AVI ")
	}
	return b
}

// downloadChunkLocked answers a download request with the chunk at offset: one type 1
// 0x0f/7 record {name[0x64], offset, len, data}, 896 data bytes (fewer at the end).
// The reply is withheld according to the SDDownload* knobs.
func (c *Cam) downloadChunkLocked(conn *net.UDPConn, dst netip.AddrPort, name string, offset int) {
	if c.cfg.SDDownloadNoData || (c.cfg.SDDownloadLose && offset == c.cfg.SDDownloadLoseOffset) {
		return
	}
	if c.cfg.SDDownloadDropFirst {
		key := fmt.Sprintf("%s@%d", name, offset)
		if c.sd.dropped == nil {
			c.sd.dropped = map[string]bool{}
		}
		if !c.sd.dropped[key] {
			c.sd.dropped[key] = true
			return
		}
	}
	var size uint32
	for _, f := range c.sd.files {
		if f.Name == name {
			size = cmp.Or(f.DataSize, f.Size)
		}
	}
	if size == 0 || offset < 0 {
		return
	}
	riff := size - 8
	if c.cfg.SDDownloadRIFFSet {
		riff = c.cfg.SDDownloadRIFF
	}
	n := min(896, int(size)-offset)
	chunk := make([]byte, 0x6c+max(n, 0))
	copy(chunk, name)
	binary.LittleEndian.PutUint32(chunk[0x64:], uint32(offset))
	switch {
	case offset >= int(size) && c.cfg.SDDownloadEndless: // a camera that never ends: zeros forever
		n = 896
		chunk = append(chunk, make([]byte, n)...)
	case offset >= int(size) && c.cfg.SDDownloadEOF: // the end of the file: a chunk of length 0
		n = 0
	case offset >= int(size):
		return
	default:
		copy(chunk[0x6c:], fakeFile(name, size, riff)[offset:offset+n])
	}
	binary.LittleEndian.PutUint32(chunk[0x68:], uint32(n))
	c.sendControlLocked(conn, dst, typeControl, 0x0f, 7, chunk)
}

// PlayFramesSent returns how many playback frames the camera has sent so far.
func (c *Cam) PlayFramesSent() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sd.playFrames
}

// streamPlayback sends a made-up playback like the camera: one JPEG per message of the reliable
// layer on channel 2, fragmented to 0x408 bytes (a 16 byte header in front of the JPEG and a 5 byte
// trailer behind it), a class 0x0f sub 5 control record first, 25 ms apart, until stopped or 120
// frames were sent.
func (c *Cam) streamPlayback(conn *net.UDPConn, dst netip.AddrPort, stop chan struct{}) {
	defer c.wg.Done()
	c.mu.Lock()
	c.sendControlLocked(conn, dst, typeControl, 0x0f, 5, make([]byte, 40))
	c.mu.Unlock()
	c.mu.Lock()
	sess := cmp.Or(c.sessionID, 1)
	c.mu.Unlock()
	frames := c.cfg.SDPlayFrames
	if frames <= 0 {
		frames = 120
	}
	for i := 0; i < frames; i++ {
		select {
		case <-stop:
			return
		case <-time.After(25 * time.Millisecond):
		}
		jpg := TestJPEG(i)
		msg := append(append(make([]byte, 16), jpg...), 0, byte(len(jpg)), byte(len(jpg)>>8), 0, 0)
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return
		}
		c.sd.pktBase++
		id := c.sd.pktBase & 0xffff
		c.sd.playFrames++
		c.mu.Unlock()
		count := (len(msg) + 0x407) / 0x408
		for k := 0; k < count; k++ {
			c.write(conn, dst, reliableFrame(sess, id, k, count, len(msg), msg[k*0x408:min((k+1)*0x408, len(msg))]))
		}
	}
}
