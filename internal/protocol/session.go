// This file runs one camera session: search, login, time sync, live request and
// the live loop (heartbeat, ACKs, live re-request, silence watchdog). A session
// ends with an error (the caller reconnects) or, when its context is cancelled,
// cleanly with the stream switched off on the camera.
package protocol

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"sync/atomic"
	"time"
)

// Errors that end a session.
var (
	// ErrSilence means the camera sent nothing for the silence timeout.
	ErrSilence = errors.New("camera went silent")
	// ErrResolve means the configured host name could not be resolved.
	ErrResolve = errors.New("cannot resolve the camera host name")
	// ErrLoginTimeout means the camera did not answer the login request.
	ErrLoginTimeout = errors.New("no answer to the login request")
)

// Handler receives the media of a session. Methods run on the session
// goroutine, so a slow handler delays reading (the socket buffer absorbs short
// stalls). A non-nil error ends the session and is returned by Run.
type Handler interface {
	// OnVideo is called for every completely reassembled frame. The payload
	// still contains the codec trailer and aliases a fresh buffer.
	OnVideo(f *Frame) error
	// OnAudio is called for every audio packet (the data is only valid during the call).
	OnAudio(a *AudioPacket) error
}

// Stats are cumulative counters shared between sessions; all fields are atomic
// so the bridge can read them from another goroutine.
type Stats struct {
	Datagrams     atomic.Uint64 // datagrams received from the camera
	BadDatagrams  atomic.Uint64 // datagrams or records that failed to decode
	VideoFrames   atomic.Uint64 // completed video frames
	FramesDropped atomic.Uint64 // incomplete frames that were discarded
	AudioPackets  atomic.Uint64
	Bytes         atomic.Uint64 // received payload bytes
	NakItems      atomic.Uint64 // fragments requested again
}

// Config configures a session.
type Config struct {
	IP netip.Addr // camera address (invalid: search by broadcast)
	// Host is a DNS name of the camera, resolved at the start of every
	// session (so address changes are followed); it overrides IP.
	Host string
	// Resolve looks Host up; the default asks the system resolver for IPv4.
	Resolve  func(ctx context.Context, host string) (netip.Addr, error)
	UID      string // optional UID filter for broadcast searches
	Password string // camera password (used when Passwords is empty)
	// Passwords, when non-empty, lists the candidates tried in this order during
	// login instead of Password (see session.login for the exact attempt order).
	Passwords  []string
	PlainOnly  bool // never send the hashed password form
	Audio      bool // request audio as well as video
	NoTimeSync bool // do not set the camera clock
	// NAK requests missing video fragments again (about every 20 ms, bounded
	// retries, see Reassembler.Missing).
	NAK        bool
	SearchPort int    // UDP port of the search service (default 10104)
	InfoPort   int    // UDP port of the device info service (default 17900)
	Broadcast  string // broadcast address of the search (default 255.255.255.255)
	// Timeouts; zero values select the defaults in brackets.
	SearchTimeout time.Duration // [5 s]
	LoginInterval time.Duration // login request resend interval, three tries [1 s]
	Heartbeat     time.Duration // [2 s]
	LiveRetry     time.Duration // re-request live when no video arrived [6 s]
	Silence       time.Duration // end the session after this long without a record [10 s]
	Stats         *Stats        // optional shared counters
	// OnLogin, when set, is called right after a successful login with the
	// password candidate the camera accepted (before the stream starts).
	OnLogin func(password string)
	Logger  *slog.Logger
}

// withDefaults fills in unset fields.
func (c Config) withDefaults() Config {
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&c.SearchTimeout, 5*time.Second)
	def(&c.LoginInterval, time.Second)
	def(&c.Heartbeat, 2*time.Second)
	def(&c.LiveRetry, 6*time.Second)
	def(&c.Silence, 10*time.Second)
	if c.Stats == nil {
		c.Stats = &Stats{}
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	return c
}

// Result describes a finished session.
type Result struct {
	Camera  Camera
	Session uint32
	// Password is the candidate the camera accepted (valid when Session != 0);
	// the caller can narrow later logins down to it.
	Password string
	LiveFor  time.Duration // how long the stream was running (0 if it never started)
	LastAddr netip.AddrPort
}

// resolveTimeout bounds one host name lookup.
const resolveTimeout = 5 * time.Second

// ResolveHost returns a copy of c whose IP is the current address of Host (c
// itself when no Host is set). A failed lookup is a retryable ErrResolve.
func (c Config) ResolveHost(ctx context.Context, log *slog.Logger) (Config, error) {
	if c.Host == "" {
		return c, nil
	}
	resolve := c.Resolve
	if resolve == nil {
		resolve = systemResolve
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	addr, err := resolve(ctx, c.Host)
	if err != nil {
		return c, fmt.Errorf("%w: %s: %v", ErrResolve, c.Host, err)
	}
	c.IP = addr.Unmap()
	log.Info("host resolved", "host", c.Host, "ip", c.IP)
	return c, nil
}

// systemResolve returns the first IPv4 address of host from the system resolver.
func systemResolve(ctx context.Context, host string) (netip.Addr, error) {
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if err != nil {
		return netip.Addr{}, err
	}
	if len(addrs) == 0 {
		return netip.Addr{}, errors.New("no IPv4 address")
	}
	return addrs[0], nil
}

// passwordCandidates returns the passwords to try, in order.
func (c Config) passwordCandidates() []string {
	if len(c.Passwords) > 0 {
		return c.Passwords
	}
	return []string{c.Password}
}

// loginAttempts is how often the login request is sent per password form.
const loginAttempts = 3

// Run executes one session. It returns nil when ctx was cancelled, otherwise
// the reason the session ended (ErrResolve, ErrCameraNotFound, ErrAuth, ErrFull,
// ErrLoginTimeout, ErrSilence, a socket error or a handler error).
func Run(ctx context.Context, cfg Config, h Handler) (Result, error) {
	s, res, err := openSession(ctx, cfg, h)
	if err != nil {
		return res, ignoreCancel(ctx, err)
	}
	defer s.conn.Close()

	start := time.Now()
	err = s.live(ctx)
	if s.started {
		res.LiveFor = time.Since(start)
	}
	s.stop() // best effort: switch the stream off and log out whatever the reason was
	res.LastAddr = s.cam
	return res, ignoreCancel(ctx, err)
}

// openSession resolves the host name (if any), searches the camera, opens the
// session socket and logs in. On success the caller owns s.conn and must close
// it; on failure everything is already closed.
func openSession(ctx context.Context, cfg Config, h Handler) (*session, Result, error) {
	cfg = cfg.withDefaults()
	var res Result
	for _, pw := range cfg.passwordCandidates() {
		if len(pw) > MaxPasswordLen {
			return nil, res, ErrPasswordTooLong
		}
	}
	log := cfg.Logger
	cfg, err := cfg.ResolveHost(ctx, log)
	if err != nil {
		return nil, res, err
	}

	log.Info("searching camera", "ip", cfg.IP, "uid", cfg.UID)
	cam, err := Search(ctx, SearchOptions{
		IP: cfg.IP, UID: cfg.UID, Port: cfg.SearchPort, Broadcast: cfg.Broadcast,
		Timeout: cfg.SearchTimeout, Logger: log,
	})
	if err != nil {
		return nil, res, err
	}
	res.Camera = cam
	log.Info("camera found", "uid", cam.UID, "ip", cam.IP, "session_port", cam.Port)

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, res, fmt.Errorf("session socket: %w", err)
	}
	_ = conn.SetReadBuffer(1 << 20) // the camera sends ~300 records/s; absorb bursts

	camAddr := netip.AddrPortFrom(cam.IP, cam.Port)
	if cfg.IP.IsValid() { // trust the configured address (NAT, VLAN) over the reply's
		camAddr = netip.AddrPortFrom(cfg.IP, cam.Port)
	}
	s := &session{cfg: cfg, conn: conn, cam: camAddr, h: h, log: log, info: cam}
	sid, usedPw, err := s.login(ctx)
	if err != nil {
		conn.Close()
		return nil, res, err
	}
	res.Session, res.Password = sid, usedPw
	s.id = sid
	log.Info("logged in", "session", sid)
	if cfg.OnLogin != nil {
		cfg.OnLogin(usedPw)
	}
	return s, res, nil
}

// ignoreCancel turns errors caused by the cancelled context into nil.
func ignoreCancel(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return nil
	}
	return err
}

// session holds the state of one logged-in session.
type session struct {
	cfg     Config
	conn    *net.UDPConn
	cam     netip.AddrPort
	h       Handler
	log     *slog.Logger
	info    Camera
	id      uint32
	started bool

	acks      uint8 // running ACK counter
	heartbeat uint16
	reasm     *Reassembler
	lastStats ReassemblerStats
	opusSeen  bool // Opus warning already logged
}

// send writes a datagram to the camera; errors are returned to the caller.
func (s *session) send(b []byte) error {
	_, err := s.conn.WriteToUDPAddrPort(b, s.cam)
	return err
}

// login performs the login handshake and returns the session id and the
// accepted password candidate.
//
// Attempt order (one wrong-password answer ends one attempt immediately):
// for every candidate in cfg.passwordCandidates() in the given order, first the
// hashed form, then the plain form (only the plain form with PlainOnly).
// Without a configured password the candidates are "8888", "": the order is
// 8888 hashed, 8888 plain, empty hashed, empty plain, so one full round is at
// most 4 attempts (2 for a single explicit password). ErrAuth is returned only
// after every attempt was rejected; any other error ends the login at once.
func (s *session) login(ctx context.Context) (uint32, string, error) {
	forms := []bool{true, false}
	if s.cfg.PlainOnly {
		forms = []bool{false}
	}
	localIP, err := localAddrFor(s.cam.Addr())
	if err != nil {
		return 0, "", err
	}
	for _, candidate := range s.cfg.passwordCandidates() {
		for _, hashed := range forms {
			pw, err := PasswordField(candidate, hashed)
			if err != nil {
				return 0, "", err
			}
			req := BuildLoginRequest(LoginRequest{
				ID1: s.info.ID1, ID2: s.info.ID2, LocalIP: localIP,
				LocalPort: uint16(s.conn.LocalAddr().(*net.UDPAddr).Port), Password: pw,
			})
			sid, err := s.loginOnce(ctx, req)
			if err == nil {
				return sid, candidate, nil
			}
			if !errors.Is(err, ErrAuth) {
				return 0, "", err
			}
			s.log.Warn("password rejected", "hashed", hashed)
		}
	}
	return 0, "", ErrAuth
}

// loginOnce sends the login request up to loginAttempts times and waits for the
// response; the result code is mapped to an error.
func (s *session) loginOnce(ctx context.Context, req []byte) (uint32, error) {
	buf := make([]byte, 2048)
	for i := 0; i < loginAttempts; i++ {
		if err := s.send(req); err != nil {
			return 0, err
		}
		until := time.Now().Add(s.cfg.LoginInterval)
		for ctx.Err() == nil && time.Now().Before(until) {
			_ = s.conn.SetReadDeadline(minTime(until, time.Now().Add(100*time.Millisecond)))
			n, src, err := s.conn.ReadFromUDPAddrPort(buf)
			if err != nil || src.Addr().Unmap() != s.cam.Addr() {
				continue
			}
			r, err := ParseLoginResponse(buf[:n])
			if err != nil {
				continue // not the login response (e.g. a stray session record)
			}
			if r.Result != ResultOK {
				return 0, ResultError(r.Result)
			}
			s.cam = src // the camera may answer from another port; follow it
			return r.Session, nil
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
	}
	return 0, ErrLoginTimeout
}

// localAddrFor returns the local address the OS would use to reach dst, found
// by "connecting" a UDP socket (no packet is sent).
func localAddrFor(dst netip.Addr) (netip.Addr, error) {
	c, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(dst, 9)))
	if err != nil {
		return netip.Addr{}, fmt.Errorf("local address: %w", err)
	}
	defer c.Close()
	ip, _ := netip.AddrFromSlice(c.LocalAddr().(*net.UDPAddr).IP)
	return ip.Unmap(), nil
}

// wantedMask is the media mask of the live request.
func (s *session) wantedMask() uint32 {
	if s.cfg.Audio {
		return LiveVideo | LiveAudio
	}
	return LiveVideo
}

// stop switches the stream off on the camera (mask 0) and then logs out, which
// frees the session slot. Best effort and every record twice because UDP gives
// no delivery guarantee. Nothing is sent when the login never succeeded.
func (s *session) stop() {
	if s.id == 0 {
		return
	}
	for _, rec := range [][]byte{BuildLive(s.id, 0), BuildLogout(s.id)} {
		for i := 0; i < 2; i++ {
			_ = s.conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
			_ = s.send(rec)
		}
	}
}

// live runs the live loop until ctx is cancelled or an error occurs.
func (s *session) live(ctx context.Context) error {
	cfg := s.cfg
	s.reasm = NewReassembler()
	now := time.Now()
	if !cfg.NoTimeSync {
		if err := s.send(BuildTimeSync(s.id, now)); err != nil {
			return err
		}
	}
	if err := s.send(BuildLive(s.id, s.wantedMask())); err != nil {
		return err
	}
	s.started = true

	lastRecv, nextBeat, nextLive := now, now.Add(cfg.Heartbeat), now.Add(cfg.LiveRetry)
	nextNak := now.Add(nakInterval)
	sawVideo := false
	buf := make([]byte, 65535)
	for ctx.Err() == nil {
		// Wake up at the next timer, but at least every 200 ms so that a
		// cancelled context is noticed quickly.
		wake := minTime(minTime(nextBeat, nextLive), lastRecv.Add(cfg.Silence))
		if cfg.NAK {
			wake = minTime(wake, nextNak)
		}
		_ = s.conn.SetReadDeadline(minTime(wake, time.Now().Add(200*time.Millisecond)))
		n, src, err := s.conn.ReadFromUDPAddrPort(buf)
		now = time.Now()
		if err == nil && src.Addr().Unmap() == s.cam.Addr() {
			got, err := s.handleDatagram(buf[:n], now)
			if err != nil {
				return err
			}
			if got.records {
				lastRecv = now
			}
			sawVideo = sawVideo || got.video
		}
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			return fmt.Errorf("read: %w", err)
		}
		if now.Sub(lastRecv) >= cfg.Silence {
			return ErrSilence
		}
		if cfg.NAK && !now.Before(nextNak) {
			if err := s.sendNaks(now); err != nil {
				return err
			}
			nextNak = now.Add(nakInterval)
		}
		if !now.Before(nextBeat) {
			s.heartbeat++
			if err := s.send(BuildHeartbeat(s.id, s.heartbeat)); err != nil {
				return err
			}
			nextBeat = now.Add(cfg.Heartbeat)
		}
		if !now.Before(nextLive) {
			if !sawVideo { // the stream is not running: ask again
				s.log.Debug("re-requesting live")
				if err := s.send(BuildLive(s.id, s.wantedMask())); err != nil {
					return err
				}
			}
			sawVideo = false
			nextLive = now.Add(cfg.LiveRetry)
		}
		s.reasm.Expire(now)
	}
	return nil
}

// nakInterval is how often missing fragments are requested. A retransmission
// is only useful if it arrives before the next frame completes (about 50 ms
// apart), so gaps are checked every 20 ms.
const nakInterval = 20 * time.Millisecond

// sendNaks requests the fragments the reassembler is still missing.
func (s *session) sendNaks(now time.Time) error {
	items := s.reasm.Missing(now)
	for _, rec := range BuildNak(s.id, &s.acks, items) {
		if err := s.send(rec); err != nil {
			return err
		}
	}
	s.cfg.Stats.NakItems.Add(uint64(len(items)))
	return nil
}

// datagramResult tells the live loop what a datagram contained.
type datagramResult struct {
	records bool // at least one valid record
	video   bool // at least one video fragment
}

// handleDatagram processes all records of a datagram, then sends one ACK
// datagram for everything that completed.
func (s *session) handleDatagram(dg []byte, now time.Time) (datagramResult, error) {
	st := s.cfg.Stats
	st.Datagrams.Add(1)
	st.Bytes.Add(uint64(len(dg)))
	var res datagramResult
	var done []uint16 // frame ids to acknowledge
	recs := SplitRecords(dg)
	if len(recs) == 0 {
		st.BadDatagrams.Add(1)
	}
	for _, r := range recs {
		res.records = true
		switch r.Type {
		case RecordMedia:
			ack, video, err := s.handleMedia(r.Raw, now)
			if err != nil {
				return res, err
			}
			res.video = res.video || video
			done = append(done, ack...)
		case RecordControl, RecordControlResponse:
			if ci, err := ParseControl(r.Raw); err == nil {
				s.log.Debug("control record", "type", r.Type, "class", ci.Class, "sub", ci.Sub, "len", len(r.Raw))
			}
		}
	}
	s.syncReassemblerStats()
	for _, ack := range BuildAck(s.id, &s.acks, done) {
		if err := s.send(ack); err != nil {
			return res, err
		}
	}
	return res, nil
}

// handleMedia decodes one media record, feeds the handler and returns the ids
// to acknowledge.
func (s *session) handleMedia(rec []byte, now time.Time) (ack []uint16, video bool, err error) {
	m, perr := ParseMedia(rec)
	switch {
	case errors.Is(perr, ErrOpusAudio):
		if !s.opusSeen { // the camera sends Opus: unsupported, video keeps working
			s.opusSeen = true
			s.log.Warn("camera sends Opus audio, which is not supported: audio is dropped")
		}
		return nil, false, nil
	case perr != nil:
		s.cfg.Stats.BadDatagrams.Add(1)
		return nil, false, nil
	}
	if m.Audio != nil {
		s.cfg.Stats.AudioPackets.Add(1)
		return []uint16{uint16(m.Audio.FrameID)}, false, s.h.OnAudio(m.Audio)
	}
	f := s.reasm.Add(m.Video, now)
	if f == nil {
		return nil, true, nil
	}
	s.cfg.Stats.VideoFrames.Add(1)
	return []uint16{f.ID}, true, s.h.OnVideo(f)
}

// syncReassemblerStats adds the reassembler's counter changes to the shared stats.
func (s *session) syncReassemblerStats() {
	cur := s.reasm.Stats()
	s.cfg.Stats.FramesDropped.Add(cur.FramesDropped - s.lastStats.FramesDropped)
	s.cfg.Stats.BadDatagrams.Add(cur.BadFragments - s.lastStats.BadFragments)
	s.lastStats = cur
}
