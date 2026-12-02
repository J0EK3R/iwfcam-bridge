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

// Config holds the validated command line settings.
type Config struct {
	IP               netip.Addr    // camera address; invalid = search by broadcast
	UID              string        // optional UID filter for broadcast searches
	Password         string        // camera password (flag or IWFCAM_PASSWORD)
	PasswordSet      bool          // a password was configured (flag, file or IWFCAM_PASSWORD*, even if empty)
	PasswordFromFlag bool          // true when given on the command line (visible in ps)
	PasswordFile     string        // file holding the password (first line)
	PlainPassword    bool          // send the password unhashed only
	Output           string        // "-" (stdout MJPEG) or an rtsp:// URL
	Audio            bool          // forward audio
	SearchTimeout    time.Duration // time budget of one search
	Heartbeat        time.Duration // heartbeat interval
	Silence          time.Duration // silence watchdog
	LogLevel         slog.Level    // log verbosity
	NoTimeSync       bool          // do not set the camera clock
	SearchPort       int           // UDP search port (hidden, for tests)
	Broadcast        string        // broadcast address (hidden, for tests)
	ShowVersion      bool          // print the version and exit
}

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

	// Defaults come from the environment, so an explicit flag still wins.
	envStr := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}
	ip := fs.String("ip", envStr("IWFCAM_IP", ""), "camera IPv4 address (empty: search by broadcast) [env IWFCAM_IP]")
	fs.StringVar(&c.UID, "uid", envStr("IWFCAM_UID", ""), "camera UID filter for broadcast search [env IWFCAM_UID]")
	fs.StringVar(&c.Password, "password", getenv("IWFCAM_PASSWORD"), "camera password; prefer the environment variable IWFCAM_PASSWORD (none at all: try 8888, then empty)")
	fs.StringVar(&c.PasswordFile, "password-file", getenv("IWFCAM_PASSWORD_FILE"), "read the password from the first line of this file [env IWFCAM_PASSWORD_FILE]")
	fs.BoolVar(&c.PlainPassword, "plain-password", false, "send the password as plain text only (default: hashed, plain as fallback)")
	fs.StringVar(&c.Output, "output", "", "rtsp://... URL to publish to (go2rtc: {output}) or - for raw MJPEG on stdout (video only)")
	audio := fs.String("audio", envStr("IWFCAM_AUDIO", "true"), "forward audio (true/false) [env IWFCAM_AUDIO]")
	fs.DurationVar(&c.SearchTimeout, "search-timeout", 5*time.Second, "time budget of one camera search")
	fs.DurationVar(&c.Heartbeat, "heartbeat", 2*time.Second, "heartbeat interval")
	fs.DurationVar(&c.Silence, "silence-timeout", 10*time.Second, "reconnect when the camera sends nothing for this long")
	level := fs.String("log-level", envStr("IWFCAM_LOG_LEVEL", "info"), "debug, info, warn or error [env IWFCAM_LOG_LEVEL]")
	fs.BoolVar(&c.NoTimeSync, "no-time-sync", false, "do not set the camera clock")
	fs.IntVar(&c.SearchPort, "search-port", protocol.DefaultSearchPort, "UDP port of the camera search service")
	fs.StringVar(&c.Broadcast, "broadcast", "255.255.255.255", "broadcast address used for the search")
	fs.BoolVar(&c.ShowVersion, "version", false, "print the version and exit")

	if err := fs.Parse(args); err != nil {
		return c, errUsage
	}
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
	if c.ShowVersion {
		return c, nil
	}
	return c, c.validate(*ip, *audio, *level)
}

// resolvePassword applies the password precedence: --password beats
// --password-file / IWFCAM_PASSWORD_FILE, which beats IWFCAM_PASSWORD. Only the
// first line of the file is used; the result must fit the 15 byte login field.
func (c *Config) resolvePassword(readFile func(string) ([]byte, error)) error {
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

// validate converts and checks the raw string values.
func (c *Config) validate(ip, audio, level string) error {
	if ip != "" {
		addr, err := netip.ParseAddr(ip)
		if err != nil || !addr.Is4() {
			return fmt.Errorf("--ip %q is not an IPv4 address", ip)
		}
		c.IP = addr
	}
	a, err := strconv.ParseBool(audio)
	if err != nil {
		return fmt.Errorf("--audio %q is not true or false", audio)
	}
	c.Audio = a
	if err := c.LogLevel.UnmarshalText([]byte(level)); err != nil {
		return fmt.Errorf("--log-level %q: %w", level, err)
	}
	if c.Output != "-" && !strings.HasPrefix(c.Output, "rtsp://") && !strings.HasPrefix(c.Output, "rtsps://") {
		return errors.New("--output is required: an rtsp:// URL or - for MJPEG on stdout")
	}
	if !c.IP.IsValid() && c.UID == "" {
		return errors.New("either --ip or --uid is required (a broadcast search without a filter could pick another camera)")
	}
	return nil
}
