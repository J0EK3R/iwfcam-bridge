package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// env returns a getenv function backed by a map.
func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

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
		"long password": {"--ip", "192.0.2.1", "--output", "-", "--password", strings.Repeat("a", 16)},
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
