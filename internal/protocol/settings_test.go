package protocol_test

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"iwfcam-bridge/internal/protocol"
)

// TestAllowListIsExact enumerates class 0..0x30 x sub 0..255 (with every
// payload form a command may carry) and asserts that exactly the documented
// writes are allowed and the sleep command never is.
func TestAllowListIsExact(t *testing.T) {
	ledOn, ledOff := protocol.StatusLED(true).Payload, protocol.StatusLED(false).Payload
	payloads := [][]byte{nil, ledOn, ledOff, {1}}
	allowed := 0
	for class := uint32(0); class <= 0x30; class++ {
		for sub := uint32(0); sub <= 255; sub++ {
			for _, p := range payloads {
				want := false
				switch {
				case class == 0x13 && (sub == 3 || sub == 4):
					want = len(p) == 0
				case class == 0x13 && sub == 5:
					want = string(p) == string(ledOn) || string(p) == string(ledOff)
				case class == 8 && (sub == 1 || sub == 2):
					want = len(p) == 0
				case (class == 6 || class == 7) && sub <= 100:
					want = len(p) == 0
				}
				if got := protocol.IsAllowedWrite(class, sub, p); got != want {
					t.Fatalf("IsAllowedWrite(%#x, %d, %x) = %v, want %v", class, sub, p, got, want)
				}
				if want {
					allowed++
				}
				_, err := protocol.BuildSetting(1, protocol.Cmd{Class: class, Sub: sub, Payload: p})
				if (err == nil) != want || (err != nil && !errors.Is(err, protocol.ErrNotAllowed)) {
					t.Fatalf("BuildSetting(%#x, %d, %x) err = %v, want allowed=%v", class, sub, p, err, want)
				}
			}
		}
	}
	if allowed != 2+2+2+2*101 { // night on/off, led on/off, flip/mirror, brightness+contrast
		t.Errorf("%d allowed combinations", allowed)
	}
}

func TestSleepCommandIsRefused(t *testing.T) {
	if !protocol.IsBlocked(0x22, 5) || protocol.IsBlocked(0x22, 0) {
		t.Error("IsBlocked is wrong")
	}
	for _, p := range [][]byte{nil, {0}, make([]byte, 12)} {
		if _, err := protocol.BuildSetting(1, protocol.Cmd{Class: 0x22, Sub: 5, Payload: p}); !errors.Is(err, protocol.ErrNotAllowed) {
			t.Errorf("sleep command built: %v", err)
		}
	}
}

// wireHex spells out the expected record: magic "2TEG", type 1, body length,
// then session 1 | class | sub | payload length | 0 | payload (little endian).
func wireHex(class, sub byte, payloadHex string) string {
	n := byte(len(payloadHex) / 2)
	body := "01000000" + hex.EncodeToString([]byte{class, 0, 0, 0}) + hex.EncodeToString([]byte{sub, 0, 0, 0}) +
		hex.EncodeToString([]byte{n, 0, 0, 0}) + "00000000" + payloadHex
	return "32544547" + "0100" + hex.EncodeToString([]byte{byte(len(body) / 2), 0}) + body
}

// TestWireRecords checks the exact bytes of every constructor.
func TestWireRecords(t *testing.T) {
	br, _ := protocol.Brightness(70)
	co, _ := protocol.Contrast(0)
	tests := []struct {
		name string
		cmd  protocol.Cmd
		want string
	}{
		{"night on", protocol.NightVision(true), wireHex(0x13, 3, "")},
		{"night off", protocol.NightVision(false), wireHex(0x13, 4, "")},
		{"led on", protocol.StatusLED(true), wireHex(0x13, 5, "ff000000ff00000000000000")},
		{"led off", protocol.StatusLED(false), wireHex(0x13, 5, "ff000100ff00000000000000")},
		{"flip", protocol.ToggleFlip(), wireHex(8, 1, "")},
		{"mirror", protocol.ToggleMirror(), wireHex(8, 2, "")},
		{"brightness 70", br, wireHex(6, 70, "")},
		{"contrast 0", co, wireHex(7, 0, "")},
	}
	for _, tc := range tests {
		got, err := protocol.BuildSetting(1, tc.cmd)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if hex.EncodeToString(got) != tc.want {
			t.Errorf("%s: got %x\nwant %s", tc.name, got, tc.want)
		}
	}
	if got := hex.EncodeToString(protocol.BuildLogout(1)); got != wireHex(3, 1, "") {
		t.Errorf("logout = %s", got)
	}
}

func TestValueRange(t *testing.T) {
	for _, v := range []int{-1, 101} {
		if _, err := protocol.Brightness(v); err == nil {
			t.Errorf("brightness %d accepted", v)
		}
		if _, err := protocol.Contrast(v); err == nil {
			t.Errorf("contrast %d accepted", v)
		}
	}
}

// TestNoOtherCodeBuildsControlRecords greps the non-test sources: control
// records may only be built in control.go, settings.go (the allow-lists) and
// sdcard.go (buildGuarded, the gate of the SD and IR-schedule writes), and the sleep sub command appears only in the guard.
func TestNoOtherCodeBuildsControlRecords(t *testing.T) {
	call := regexp.MustCompile(`BuildControl\(`)
	root := filepath.Join("..", "..")
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		data, _ := os.ReadFile(path)
		switch filepath.Base(path) {
		case "control.go", "settings.go":
			return nil
		case "sdcard.go":
			if strings.Contains(path, "fakecam") {
				return nil // the independent simulator
			}
			// Exactly one call site: the guarded gate (buildGuarded).
			if n := len(call.FindAll(data, -1)); n != 1 {
				t.Errorf("sdcard.go has %d BuildControl calls, want 1 (buildGuarded)", n)
			}
			return nil
		}
		if call.Match(data) && !strings.Contains(path, "fakecam") {
			t.Errorf("%s builds control records outside the allow-list files", path)
		}
		if strings.Contains(string(data), "subPowerSleep") && filepath.Base(path) != "status.go" && filepath.Base(path) != "settings.go" {
			t.Errorf("%s references the sleep command", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
