package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"iwfcam-bridge/internal/fakecam"
)

// newFake starts a fake camera with password 8888 accepted in the hashed form.
func newFake(t *testing.T, cfg fakecam.Config) *fakecam.Cam {
	t.Helper()
	cfg.Password, cfg.AcceptHashed = "8888", true
	cam, err := fakecam.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cam.Close)
	return cam
}

// cli runs the program in-process against the fake and returns exit code,
// stdout and stderr. The common flags point at the fake (loopback).
func cli(t *testing.T, cam *fakecam.Cam, args ...string) (int, string, string) {
	t.Helper()
	full := append([]string{args[0], "--search-port", strconv.Itoa(cam.SearchPort()), "--info-port", strconv.Itoa(cam.InfoPort()), "--broadcast", "127.0.0.1", "--search-timeout", "2s"}, args[1:]...)
	var out, errb bytes.Buffer
	code := run(context.Background(), full, env(map[string]string{"IWFCAM_PASSWORD": "8888"}), &out, &errb)
	return code, out.String(), errb.String()
}

func TestSearchTextAndJSON(t *testing.T) {
	cam := newFake(t, fakecam.Config{UID: "EXAMPLE-UID"})
	code, out, _ := cli(t, cam, "search", "--timeout", "600ms")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 2 || strings.Fields(lines[0])[0] != "UID" || !strings.HasPrefix(lines[1], "EXAMPLE-UID") ||
		!strings.Contains(lines[1], "127.0.0.1") || !strings.Contains(lines[1], fakecam.InfoMAC) || !strings.Contains(lines[1], fakecam.InfoFirmware) {
		t.Errorf("code %d output %q", code, out)
	}
	code, out, _ = cli(t, cam, "search", "--timeout", "600ms", "--json")
	var got []searchEntry
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || len(got) != 1 || got[0].UID != "EXAMPLE-UID" || int(got[0].Port) != cam.SessionPort() ||
		got[0].MAC == nil || *got[0].MAC != fakecam.InfoMAC || *got[0].Firmware != fakecam.InfoFirmware {
		t.Errorf("json %q: %v", out, err)
	}
}

func TestSearchNothingFound(t *testing.T) {
	cam := newFake(t, fakecam.Config{IgnoreSearch: true})
	code, out, errs := cli(t, cam, "search", "--timeout", "400ms")
	if code != exitRuntime || out != "" || !strings.Contains(errs, "no camera") {
		t.Errorf("code %d out %q err %q", code, out, errs)
	}
}

func TestInfoText(t *testing.T) {
	cam := newFake(t, fakecam.Config{BatteryPush: true})
	code, out, errs := cli(t, cam, "info", "--ip", "127.0.0.1")
	want := `uid:          FAKE-UID-0001
address:      127.0.0.1
mac:          02:00:5e:00:53:01
hardware:     1.2.3.4
firmware:     1.5.12.0
fw text:      1.5.12 A BH&C
battery:      87 % (4150 mV), charging: yes
sleep mode:   off (idle 60 s)
wifi:         connected, signal 78 %
night vision: off
status led:   on
brightness:   50
contrast:     50
`
	if code != 0 || out != want {
		t.Errorf("code %d\n%s\nwant\n%s\nstderr: %s", code, out, want, errs)
	}
}

func TestInfoJSON(t *testing.T) {
	cam := newFake(t, fakecam.Config{BatteryPush: true})
	code, out, _ := cli(t, cam, "info", "--ip", "127.0.0.1", "--json")
	want := `{"uid":"FAKE-UID-0001","address":"127.0.0.1","mac":"02:00:5e:00:53:01","hardware":"1.2.3.4","firmware":"1.5.12.0","firmware_string":"1.5.12 A BH&C",` +
		`"battery":{"percent":87,"millivolt":4150,"charging":true},"sleep_mode":{"enabled":false,"idle_seconds":60},` +
		`"wifi":{"connected":true,"signal_percent":78},"night_vision":false,"status_led":true,"brightness":50,"contrast":50}` + "\n"
	if code != 0 || out != want {
		t.Errorf("code %d\n%s\nwant\n%s", code, out, want)
	}
}

// TestInfoNeverPrintsNetworkNames also covers the debug log.
func TestInfoNeverPrintsNetworkNames(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	for _, a := range [][]string{{"info", "--ip", "127.0.0.1", "--timeout", "1s", "--log-level", "debug"}, {"info", "--ip", "127.0.0.1", "--timeout", "1s", "--json", "--log-level", "debug"}} {
		_, out, errs := cli(t, cam, a...)
		for _, s := range []string{out, errs} {
			if strings.Contains(s, "TEST-SSID") || strings.Contains(s, "NOT-FOR-OUTPUT") || strings.Contains(s, "192.0.2.77") {
				t.Errorf("network name or station address in output: %q", s)
			}
		}
	}
}

func TestInfoPartialAndEmpty(t *testing.T) {
	cam := newFake(t, fakecam.Config{DropClasses: []uint32{0xe}})
	code, out, _ := cli(t, cam, "info", "--ip", "127.0.0.1", "--json", "--timeout", "1500ms")
	if code != 0 || !strings.Contains(out, `"wifi":null`) || !strings.Contains(out, `"battery":{"percent":87,"millivolt":4120,"charging":null}`) {
		t.Errorf("code %d out %s", code, out)
	}
	code, out, _ = cli(t, cam, "info", "--ip", "127.0.0.1", "--timeout", "1500ms")
	if !strings.Contains(out, "wifi:         unknown") {
		t.Errorf("text: %s", out)
	}
	none := newFake(t, fakecam.Config{DropClasses: []uint32{0x22, 0xe, 0x1a, 0x13, 0}})
	if code, out, _ := cli(t, none, "info", "--ip", "127.0.0.1", "--timeout", "800ms"); code != exitRuntime || out != "" {
		t.Errorf("no answer: code %d out %q", code, out)
	}
}

func TestInfoWrongPassword(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	var out, errb bytes.Buffer
	args := []string{"info", "--ip", "127.0.0.1", "--search-port", strconv.Itoa(cam.SearchPort()), "--info-port", strconv.Itoa(cam.InfoPort()), "--broadcast", "127.0.0.1"}
	if code := run(context.Background(), args, env(map[string]string{"IWFCAM_PASSWORD": "nope"}), &out, &errb); code != exitConfig {
		t.Errorf("code %d, stderr %s", code, errb.String())
	}
}

// received returns the fake's control records of the settings classes as hex.
func received(cam *fakecam.Cam) []string {
	var out []string
	for _, c := range cam.Received() {
		out = append(out, strconv.Itoa(int(c.Class))+"/"+strconv.Itoa(int(c.Sub))+":"+hex.EncodeToString(c.Payload))
	}
	return out
}

func TestSetEachSettingOnceAndConfirmed(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	code, out, errs := cli(t, cam, "set", "--ip", "127.0.0.1", "--night-vision", "on", "--led", "off",
		"--brightness", "70", "--contrast", "10", "--toggle-flip", "--toggle-mirror")
	want := `night vision: on (confirmed)
status led: off (confirmed)
brightness: 70 (confirmed)
contrast: 10 (confirmed)
flip: toggled (acknowledged, state not readable)
mirror: toggled (acknowledged, state not readable)
`
	if code != 0 || out != want {
		t.Fatalf("code %d\n%s\nstderr %s", code, out, errs)
	}
	st := cam.State()
	if !st.IR || !st.LEDOff || st.Brightness != 70 || st.Contrast != 10 || st.FlipCount != 1 || st.MirrorCount != 1 {
		t.Errorf("state %+v", st)
	}
	// Writes in the fixed order; the verification reads (0x13/1, live mask 0) are no writes.
	var writes []string
	for _, r := range received(cam) {
		if !strings.HasPrefix(r, "0/1:") && !strings.HasPrefix(r, "3/1:") && !strings.HasPrefix(r, "19/1:") {
			writes = append(writes, r)
		}
	}
	wantWrites := []string{"19/3:", "19/5:ff000100ff00000000000000", "6/70:", "7/10:", "8/1:", "8/2:"}
	if strings.Join(writes, " ") != strings.Join(wantWrites, " ") {
		t.Errorf("writes = %v, want %v", writes, wantWrites)
	}
}

func TestSetJSON(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	code, out, _ := cli(t, cam, "set", "--ip", "127.0.0.1", "--night-vision", "true", "--json")
	want := `{"results":[{"setting":"night_vision","requested":true,"acked":true,"confirmed":true,"observed":true}]}` + "\n"
	if code != 0 || out != want {
		t.Errorf("code %d out %s", code, out)
	}
}

func TestSetNoAckStopsAndExits1(t *testing.T) {
	cam := newFake(t, fakecam.Config{NoAck: true})
	code, _, errs := cli(t, cam, "set", "--ip", "127.0.0.1", "--timeout", "500ms", "--toggle-flip", "--toggle-mirror")
	if code != exitRuntime || !strings.Contains(errs, "not acknowledged") {
		t.Errorf("code %d err %s", code, errs)
	}
	if st := cam.State(); st.MirrorCount != 0 || st.FlipCount != 1 {
		t.Errorf("flip %d mirror %d: toggle resent or later command sent", st.FlipCount, st.MirrorCount)
	}
}

func TestSetUnconfirmedExits3(t *testing.T) {
	cam := newFake(t, fakecam.Config{Revert: true})
	code, out, _ := cli(t, cam, "set", "--ip", "127.0.0.1", "--brightness", "90")
	if code != exitUnconfirmed || !strings.Contains(out, "NOT confirmed: camera reports 50") {
		t.Errorf("code %d out %s", code, out)
	}
	code, _, _ = cli(t, cam, "set", "--ip", "127.0.0.1", "--led", "off")
	if code != exitUnconfirmed {
		t.Errorf("led: code %d", code)
	}
	// Without a push the settings are read back.
	nopush := newFake(t, fakecam.Config{NoPush: true})
	if code, out, _ := cli(t, nopush, "set", "--ip", "127.0.0.1", "--night-vision", "on"); code != 0 || !strings.Contains(out, "confirmed") {
		t.Errorf("no push: code %d out %s", code, out)
	}
	if code, out, _ := cli(t, nopush, "set", "--ip", "127.0.0.1", "--night-vision", "off", "--no-verify"); code != 0 || !strings.Contains(out, "not verified") {
		t.Errorf("no-verify: code %d out %s", code, out)
	}
}

func TestSetUsageErrorsSendNothing(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	for _, args := range [][]string{
		{"set", "--ip", "127.0.0.1"},
		{"set", "--ip", "127.0.0.1", "--brightness", "101"},
		{"set", "--ip", "127.0.0.1", "--contrast", "-1"},
		{"set", "--ip", "127.0.0.1", "--led", "dim"},
		{"set", "--ip", "127.0.0.1", "--bogus"},
		{"set", "--ip", "127.0.0.1", "--flip"}, // the plain name does not exist
		{"set", "--brightness", "5"},           // no camera selected
		{"set", "--ip", "127.0.0.1", "--brightness", "5", "extra"},
	} {
		if code, _, _ := cli(t, cam, args...); code != exitConfig {
			t.Errorf("%v: exit code %d", args, code)
		}
	}
	if logins, _, _, _, _ := cam.Snapshot(); logins != 0 {
		t.Errorf("%d logins for invalid invocations", logins)
	}
}

func TestSetNeverSendsSleepOrWifi(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	cli(t, cam, "set", "--ip", "127.0.0.1", "--night-vision", "on", "--led", "on", "--brightness", "50", "--contrast", "50", "--toggle-flip", "--toggle-mirror")
	for _, c := range cam.Received() {
		switch c.Class {
		case 0x13, 0x08, 0x06, 0x07, 0, 3:
		default:
			t.Errorf("unexpected record %#x/%d", c.Class, c.Sub)
		}
	}
}

func TestParseHost(t *testing.T) {
	tests := []struct {
		in       string
		ip, host string
		ok       bool
	}{
		{"192.0.2.10", "192.0.2.10", "", true},
		{"camera", "", "camera", true},
		{"camera.example.lan", "", "camera.example.lan", true},
		{"camera.example.lan.", "", "camera.example.lan.", true},
		{"cam-1.local", "", "cam-1.local", true},
		{"fe80::1", "", "", false},
		{"a b", "", "", false},
		{"", "", "", false},
		{"-bad.example", "", "", false},
		{"under_score.example", "", "", false},
		{strings.Repeat("a", 64) + ".example", "", "", false},
		{strings.Repeat("a.", 200), "", "", false},
		{"host:80", "", "", false},
	}
	for _, tc := range tests {
		ip, host, err := parseHost(tc.in)
		if (err == nil) != tc.ok || host != tc.host || (tc.ip != "" && ip != netip.MustParseAddr(tc.ip)) {
			t.Errorf("parseHost(%q) = %v %q %v", tc.in, ip, host, err)
		}
	}
}

// TestStreamModeBackwardCompatible pins the Config of the go2rtc invocations.
func TestStreamModeBackwardCompatible(t *testing.T) {
	c, err := parseConfig([]string{"--ip", "192.168.1.50", "--output", "rtsp://127.0.0.1:8554/x"}, env(nil), &bytes.Buffer{})
	if err != nil || c.IP != netip.MustParseAddr("192.168.1.50") || c.Host != "" || c.Output != "rtsp://127.0.0.1:8554/x" ||
		!c.Audio || c.PasswordSet || c.Heartbeat != 2*time.Second || c.Silence != 10*time.Second || c.SearchPort != 10104 || c.Broadcast != "255.255.255.255" {
		t.Errorf("rtsp: %+v %v", c, err)
	}
	c, err = parseConfig([]string{"--ip", "192.168.1.50", "--output", "-"}, env(nil), &bytes.Buffer{})
	if err != nil || c.Output != "-" {
		t.Errorf("stdout: %+v %v", c, err)
	}
	c, err = parseConfig([]string{"--output", "-"}, env(map[string]string{"IWFCAM_IP": "camera.example.lan"}), &bytes.Buffer{})
	if err != nil || c.Host != "camera.example.lan" || c.IP.IsValid() {
		t.Errorf("env host: %+v %v", c, err)
	}
}

func TestDispatch(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"foo"}, env(nil), &out, &errb); code != exitConfig || !strings.Contains(errb.String(), "unknown command") {
		t.Errorf("code %d err %s", code, errb.String())
	}
	out.Reset()
	if code := run(context.Background(), []string{"--version"}, env(nil), &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "iwfcam-bridge ") {
		t.Errorf("version: %d %q", code, out.String())
	}
}

// TestDiscoveryNeverShowsSecretOrServers covers all outputs and the debug log.
func TestDiscoveryNeverShowsSecretOrServers(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	for _, a := range [][]string{
		{"search", "--timeout", "600ms", "--log-level", "debug"},
		{"search", "--timeout", "600ms", "--json", "--log-level", "debug"},
		{"info", "--ip", "127.0.0.1", "--log-level", "debug"},
		{"info", "--ip", "127.0.0.1", "--json", "--log-level", "debug"},
	} {
		_, out, errs := cli(t, cam, a...)
		for _, s := range []string{out, errs} {
			if strings.Contains(s, fakecam.InfoSecret) || strings.Contains(s, fakecam.InfoServer) {
				t.Errorf("%v: secret or server name in output", a)
			}
		}
	}
}

func TestNonPositiveTimeoutIsRejected(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	for _, a := range [][]string{{"search", "--timeout", "0"}, {"info", "--ip", "127.0.0.1", "--timeout", "-1s"}, {"set", "--ip", "127.0.0.1", "--led", "on", "--timeout", "0s"}} {
		if code, _, _ := cli(t, cam, a...); code != exitConfig {
			t.Errorf("%v: exit %d", a, code)
		}
	}
	if logins, _, _, _, _ := cam.Snapshot(); logins != 0 {
		t.Errorf("%d logins", logins)
	}
}
