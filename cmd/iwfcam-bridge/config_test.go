package main

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"iwfcam-bridge/internal/protocol"
)

// env returns a LookupEnv-style function backed by a map (a key present with an
// empty value counts as set).
func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestParseConfigDefaultsAndEnv(t *testing.T) {
	c, err := parseConfig([]string{"--output", "rtsp://127.0.0.1:8554/cam"},
		env(map[string]string{"IWFCAM_IP": "192.0.2.10", "IWFCAM_PASSWORD": "pw", "IWFCAM_AUDIO": "false", "IWFCAM_LOG_LEVEL": "debug"}), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if c.IP.String() != "192.0.2.10" || c.Password != "pw" || c.Audio || c.LogLevel != slog.LevelDebug {
		t.Errorf("config = %+v", c)
	}
	if c.PasswordFromFlag || c.SearchTimeout != 5*time.Second || c.Heartbeat != 2*time.Second || c.Silence != 10*time.Second {
		t.Errorf("defaults wrong: %+v", c)
	}
}

func TestParseConfigFlagsBeatEnv(t *testing.T) {
	c, err := parseConfig([]string{"--ip", "192.0.2.20", "--password", "flagpw", "--audio=true", "--output", "-"},
		env(map[string]string{"IWFCAM_IP": "192.0.2.10", "IWFCAM_PASSWORD": "envpw", "IWFCAM_AUDIO": "false"}), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if c.IP.String() != "192.0.2.20" || c.Password != "flagpw" || !c.Audio || !c.PasswordFromFlag || c.Output != "-" {
		t.Errorf("config = %+v", c)
	}
}

func TestParseConfigErrors(t *testing.T) {
	tests := map[string][]string{
		"no output":     {"--ip", "192.0.2.1"},
		"bad output":    {"--ip", "192.0.2.1", "--output", "http://x"},
		"bad ip":        {"--ip", "camera.local", "--output", "-"},
		"ipv6":          {"--ip", "::1", "--output", "-"},
		"bad audio":     {"--ip", "192.0.2.1", "--output", "-", "--audio", "maybe"},
		"bad level":     {"--ip", "192.0.2.1", "--output", "-", "--log-level", "loud"},
		"no ip, no uid": {"--output", "-"},
		"unknown flag":  {"--bogus"},
	}
	for name, args := range tests {
		if _, err := parseConfig(args, env(nil), &bytes.Buffer{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A UID alone is enough for a broadcast search.
	if _, err := parseConfig([]string{"--uid", "ABC", "--output", "-"}, env(nil), &bytes.Buffer{}); err != nil {
		t.Errorf("uid only: %v", err)
	}
	if c, err := parseConfig([]string{"--version"}, env(nil), &bytes.Buffer{}); err != nil || !c.ShowVersion {
		t.Errorf("--version: %v", err)
	}
}

func TestResolvePassword(t *testing.T) {
	files := map[string]string{"/p": "filepw\r\nsecond line\n"}
	read := func(name string) ([]byte, error) {
		if v, ok := files[name]; ok {
			return []byte(v), nil
		}
		return nil, os.ErrNotExist
	}
	parse := func(args []string, e map[string]string) Config {
		c, err := parseConfig(append([]string{"--ip", "192.0.2.1", "--output", "-"}, args...), env(e), &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	// File (flag) beats the environment variable, first line only, CR removed.
	c := parse([]string{"--password-file", "/p"}, map[string]string{"IWFCAM_PASSWORD": "envpw"})
	if err := c.resolvePassword(read); err != nil || c.Password != "filepw" {
		t.Errorf("file: %q %v", c.Password, err)
	}
	// File via environment, but an explicit --password wins over it.
	c = parse([]string{"--password", "flagpw"}, map[string]string{"IWFCAM_PASSWORD_FILE": "/p"})
	if err := c.resolvePassword(read); err != nil || c.Password != "flagpw" {
		t.Errorf("flag: %q %v", c.Password, err)
	}
	// Missing file and over-long password are errors.
	c = parse([]string{"--password-file", "/missing"}, nil)
	if err := c.resolvePassword(read); err == nil {
		t.Error("missing file accepted")
	}
	c = parse([]string{"--password", strings.Repeat("a", 16)}, nil)
	if err := c.resolvePassword(read); !errors.Is(err, protocol.ErrPasswordTooLong) {
		t.Errorf("long password: %v", err)
	}
}

// TestPasswordSetDetection checks when a password counts as configured: only
// "nothing at all" enables the 8888/empty candidates; explicit empty is explicit.
func TestPasswordSetDetection(t *testing.T) {
	base := []string{"--ip", "192.0.2.1", "--output", "-"}
	cases := []struct {
		name string
		args []string
		env  map[string]string
		want bool
	}{
		{"nothing", nil, nil, false},
		{"env password", nil, map[string]string{"IWFCAM_PASSWORD": "pw"}, true},
		{"env explicit empty", nil, map[string]string{"IWFCAM_PASSWORD": ""}, true},
		{"flag", []string{"--password", "pw"}, nil, true},
		{"flag explicit empty", []string{"--password", ""}, nil, true},
		{"password file flag", []string{"--password-file", "/p"}, nil, true},
		{"password file env", nil, map[string]string{"IWFCAM_PASSWORD_FILE": "/p"}, true},
	}
	for _, tc := range cases {
		c, err := parseConfig(append(append([]string{}, base...), tc.args...), env(tc.env), &bytes.Buffer{})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if c.PasswordSet != tc.want {
			t.Errorf("%s: PasswordSet = %v, want %v", tc.name, c.PasswordSet, tc.want)
		}
		got := sessionConfig(c).Passwords
		if tc.want && got != nil {
			t.Errorf("%s: explicit password must stay a single candidate, got %q", tc.name, got)
		}
		if !tc.want && (len(got) != 2 || got[0] != "8888" || got[1] != "") {
			t.Errorf("%s: candidates = %q, want [8888 \"\"]", tc.name, got)
		}
	}
}
