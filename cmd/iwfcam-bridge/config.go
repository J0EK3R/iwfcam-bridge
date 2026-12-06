// This file parses the command line and the environment into a Config. Flags
// win over environment variables, which win over the defaults. Parsing is a
// pure function (no globals, no os access) so that it can be unit tested.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"iwfcam-bridge/internal/protocol"
)

// Common holds the settings shared by the stream mode and the subcommands.
type Common struct {
	IP               netip.Addr    // camera IPv4 address; invalid = search by broadcast
	Host             string        // camera DNS name (resolved at every connect)
	UID              string        // optional UID filter for broadcast searches
	Password         string        // camera password (flag or IWFCAM_PASSWORD)
	PasswordSet      bool          // a password was configured (flag, file or IWFCAM_PASSWORD*, even if empty)
	PasswordFromFlag bool          // true when given on the command line (visible in ps)
	PasswordFile     string        // file holding the password (first line)
	PlainPassword    bool          // send the password unhashed only
	SearchTimeout    time.Duration // time budget of one search
	LogLevel         slog.Level    // log verbosity
	SearchPort       int           // UDP search port (hidden, for tests)
	InfoPort         int           // UDP port of the device info service (hidden, for tests)
	Broadcast        string        // broadcast address (hidden, for tests)
}

// Config holds the validated command line settings of the stream mode.
type Config struct {
	Common
	Output      string        // "-" (stdout MJPEG) or an rtsp:// URL
	Audio       bool          // forward audio
	Heartbeat   time.Duration // heartbeat interval
	Silence     time.Duration // silence watchdog
	NoTimeSync  bool          // do not set the camera clock
	NAK         bool          // request lost video fragments again
	ShowVersion bool          // print the version and exit
}

// commonRaw carries the raw flag strings of the common flags until validated.
type commonRaw struct {
	ip, level string
}

// addCommonFlags registers the flags every mode shares (identical environment
// fallbacks everywhere) and returns the raw values for finishCommon.
func addCommonFlags(fs *flag.FlagSet, lookup func(string) (string, bool), c *Common) *commonRaw {
	getenv := func(key string) string { v, _ := lookup(key); return v }
	// Defaults come from the environment, so an explicit flag still wins.
	envStr := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}
	raw := &commonRaw{}
	fs.StringVar(&raw.ip, "ip", envStr("IWFCAM_IP", ""), "camera IPv4 address or host name (empty: search by broadcast) [env IWFCAM_IP]")
	fs.StringVar(&c.UID, "uid", envStr("IWFCAM_UID", ""), "camera UID filter for broadcast search [env IWFCAM_UID]")
	fs.StringVar(&c.Password, "password", getenv("IWFCAM_PASSWORD"), "camera password; prefer the environment variable IWFCAM_PASSWORD (none at all: try 8888, then empty)")
	fs.StringVar(&c.PasswordFile, "password-file", getenv("IWFCAM_PASSWORD_FILE"), "read the password from the first line of this file [env IWFCAM_PASSWORD_FILE]")
	fs.BoolVar(&c.PlainPassword, "plain-password", false, "send the password as plain text only (default: hashed, plain as fallback)")
	fs.DurationVar(&c.SearchTimeout, "search-timeout", 5*time.Second, "time budget of one camera search")
	fs.StringVar(&raw.level, "log-level", envStr("IWFCAM_LOG_LEVEL", "info"), "debug, info, warn or error [env IWFCAM_LOG_LEVEL]")
	fs.IntVar(&c.SearchPort, "search-port", protocol.DefaultSearchPort, "UDP port of the camera search service")
	fs.IntVar(&c.InfoPort, "info-port", protocol.DefaultInfoPort, "UDP port of the camera device info service")
	fs.StringVar(&c.Broadcast, "broadcast", "255.255.255.255", "broadcast address used for the search")
	return raw
}

// finishCommon records how the password was configured (after fs.Parse) and
// converts the raw strings.
func finishCommon(fs *flag.FlagSet, lookup func(string) (string, bool), c *Common, raw *commonRaw) error {
	fs.Visit(func(f *flag.Flag) { // note whether the password was typed on the command line
		if f.Name == "password" {
			c.PasswordFromFlag = true
			c.PasswordSet = true
		}
	})
	// Configured through the environment (even an empty value) or a password file.
	if _, ok := lookup("IWFCAM_PASSWORD"); ok || c.PasswordFile != "" {
		c.PasswordSet = true
	}
	if raw.ip != "" {
		if err := c.setHost(raw.ip); err != nil {
			return err
		}
	}
	if err := c.LogLevel.UnmarshalText([]byte(raw.level)); err != nil {
		return fmt.Errorf("--log-level %q: %w", raw.level, err)
	}
	return nil
}

// setHost stores --ip: an IPv4 literal becomes IP, a valid DNS name becomes Host.
func (c *Common) setHost(s string) error {
	addr, host, err := parseHost(s)
	if err != nil {
		return err
	}
	c.IP, c.Host = addr, host
	return nil
}

// parseHost accepts an IPv4 literal or a DNS name (letters, digits, '-', '.';
// labels up to 63 and the whole name up to 253 characters). IPv6 literals and
// everything else are rejected.
func parseHost(s string) (netip.Addr, string, error) {
	if addr, err := netip.ParseAddr(s); err == nil {
		if !addr.Is4() {
			return netip.Addr{}, "", fmt.Errorf("--ip %q is not an IPv4 address", s)
		}
		return addr, "", nil
	}
	if !validHostName(s) {
		return netip.Addr{}, "", fmt.Errorf("--ip %q is neither an IPv4 address nor a host name", s)
	}
	return netip.Addr{}, s, nil
}

// validHostName checks the DNS name syntax.
func validHostName(s string) bool {
	s = strings.TrimSuffix(s, ".")
	if s == "" || len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

// hasTarget reports whether a camera was selected (address, host or UID).
func (c *Common) hasTarget() bool { return c.IP.IsValid() || c.Host != "" || c.UID != "" }

// errUsage is returned together with the usage text when parsing fails.
var errUsage = errors.New("invalid arguments")

// parseConfig parses args (without the program name). getenv looks up
// environment variables. Usage and flag errors are written to out.
// lookup reports whether a variable is set, so that an explicitly empty
// IWFCAM_PASSWORD counts as "configured" (os.LookupEnv semantics).
func parseConfig(args []string, lookup func(string) (string, bool), out io.Writer) (Config, error) {
	getenv := func(key string) string { v, _ := lookup(key); return v }
	var c Config
	fs := flag.NewFlagSet("iwfcam-bridge", flag.ContinueOnError)
	fs.SetOutput(out)

	raw := addCommonFlags(fs, lookup, &c.Common)
	fs.StringVar(&c.Output, "output", "", "rtsp://... URL to publish to (go2rtc: {output}) or - for raw MJPEG on stdout (video only)")
	audio := fs.String("audio", func() string {
		if v := getenv("IWFCAM_AUDIO"); v != "" {
			return v
		}
		return "true"
	}(), "forward audio (true/false) [env IWFCAM_AUDIO]")
	fs.DurationVar(&c.Heartbeat, "heartbeat", 2*time.Second, "heartbeat interval")
	fs.DurationVar(&c.Silence, "silence-timeout", 10*time.Second, "reconnect when the camera sends nothing for this long")
	fs.BoolVar(&c.NoTimeSync, "no-time-sync", false, "do not set the camera clock")
	fs.BoolVar(&c.NAK, "nak", false, "experimental: request lost video fragments again (the tested cameras do not react)")
	fs.BoolVar(&c.ShowVersion, "version", false, "print the version and exit")

	if err := fs.Parse(args); err != nil {
		return c, errUsage
	}
	if c.ShowVersion {
		finishPasswordOnly(fs, lookup, &c.Common)
		return c, nil
	}
	if err := finishCommon(fs, lookup, &c.Common, raw); err != nil {
		return c, err
	}
	return c, c.validate(*audio)
}

// finishPasswordOnly keeps the password bookkeeping for --version (which skips validation).
func finishPasswordOnly(fs *flag.FlagSet, lookup func(string) (string, bool), c *Common) {
	_ = finishCommon(fs, lookup, c, &commonRaw{level: "info"})
}

// resolvePassword applies the password precedence: --password beats
// --password-file / IWFCAM_PASSWORD_FILE, which beats IWFCAM_PASSWORD. Only the
// first line of the file is used; the result must fit the 15 byte login field.
func (c *Common) resolvePassword(readFile func(string) ([]byte, error)) error {
	if !c.PasswordFromFlag && c.PasswordFile != "" {
		data, err := readFile(c.PasswordFile)
		if err != nil {
			return fmt.Errorf("password file: %w", err)
		}
		line, _, _ := strings.Cut(string(data), "\n")
		c.Password = strings.TrimRight(line, "\r")
	}
	if len(c.Password) > protocol.MaxPasswordLen {
		return protocol.ErrPasswordTooLong
	}
	return nil
}

// validate converts and checks the raw values of the stream mode.
func (c *Config) validate(audio string) error {
	a, err := strconv.ParseBool(audio)
	if err != nil {
		return fmt.Errorf("--audio %q is not true or false", audio)
	}
	c.Audio = a
	if c.Output != "-" && !strings.HasPrefix(c.Output, "rtsp://") && !strings.HasPrefix(c.Output, "rtsps://") {
		return errors.New("--output is required: an rtsp:// URL or - for MJPEG on stdout")
	}
	if !c.hasTarget() {
		return errors.New("either --ip or --uid is required (a broadcast search without a filter could pick another camera)")
	}
	return nil
}
