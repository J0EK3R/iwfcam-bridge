package protocol_test

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"

	"iwfcam-bridge/internal/protocol"
)

// TestIsStreamParams accepts exactly sub 8 | mask of class 0.
func TestIsStreamParams(t *testing.T) {
	for sub := uint32(0); sub < 0x20; sub++ {
		want := sub >= 8 && sub <= 0xb
		if got := protocol.IsStreamParams(0, sub); got != want {
			t.Errorf("IsStreamParams(0, %#x) = %v, want %v", sub, got, want)
		}
		if protocol.IsStreamParams(1, sub) {
			t.Errorf("class 1 sub %#x accepted", sub)
		}
	}
}

func TestParsePower(t *testing.T) {
	p := make([]byte, 20) // trailing bytes are tolerated
	p[2] = 87
	binary.LittleEndian.PutUint16(p[4:], 4120)
	binary.LittleEndian.PutUint16(p[6:], 60)
	binary.LittleEndian.PutUint32(p[8:], 1)
	got, err := protocol.ParsePower(p)
	if err != nil || *got.Percent != 87 || got.Millivolt != 4120 || got.IdleSeconds != 60 || !got.SleepMode {
		t.Errorf("ParsePower = %+v %v", got, err)
	}
	p[2] = 200 // out of range
	if got, _ := protocol.ParsePower(p); got.Percent != nil {
		t.Errorf("percent 200 accepted: %d", *got.Percent)
	}
	if _, err := protocol.ParsePower(p[:15]); !errors.Is(err, protocol.ErrShortPacket) {
		t.Errorf("short power: %v", err)
	}
}

// wifiRecord builds a Wi-Fi payload; the SSID bytes are filled with 0xEE so a
// parser that reads them would produce visible garbage.
func wifiRecord(entries ...[2]byte) []byte {
	p := make([]byte, 12+36*len(entries))
	binary.LittleEndian.PutUint32(p[0:], 1)
	binary.LittleEndian.PutUint32(p[8:], uint32(len(entries)))
	for i, e := range entries {
		base := 12 + 36*i
		for j := 0; j < 32; j++ {
			p[base+j] = 0xEE
		}
		p[base+0x22], p[base+0x23] = e[0], e[1]
	}
	return p
}

func TestParseWifi(t *testing.T) {
	// Entries: neighbour 95 %, connected 78 %, connected but out of range 150.
	got, err := protocol.ParseWifi(wifiRecord([2]byte{95, 0}, [2]byte{78, 1}, [2]byte{150, 1}))
	if err != nil || !got.Connected || got.SignalPercent == nil || *got.SignalPercent != 78 {
		t.Errorf("ParseWifi = %+v %v", got, err)
	}
	if got, _ := protocol.ParseWifi(wifiRecord([2]byte{95, 0})); got.SignalPercent != nil {
		t.Error("a signal without a connected entry was reported")
	}
	// Declared entry count larger than the data: only complete entries are read.
	p := wifiRecord([2]byte{60, 1})
	binary.LittleEndian.PutUint32(p[8:], 9)
	if got, _ := protocol.ParseWifi(p); got.SignalPercent == nil || *got.SignalPercent != 60 {
		t.Errorf("truncated list: %+v", got)
	}
	if _, err := protocol.ParseWifi(p[:11]); !errors.Is(err, protocol.ErrShortPacket) {
		t.Errorf("short wifi: %v", err)
	}
	// The SSID area is filled with 0xEE: it must not influence any result.
	if got, _ := protocol.ParseWifi(wifiRecord([2]byte{40, 1})); strings.ContainsRune(fmt.Sprintf("%+v", got), 0xEE) {
		t.Errorf("SSID bytes leaked into the result: %+v", got)
	}
}

func TestParseDevice(t *testing.T) {
	p := make([]byte, 0x44)
	copy(p[0x3c:], []byte{1, 2, 3, 4})
	copy(p[0x40:], []byte{1, 5, 12, 0})
	got, err := protocol.ParseDevice(p)
	if err != nil || got.Hardware != "1.2.3.4" || got.Firmware != "1.5.12.0" {
		t.Errorf("ParseDevice = %+v %v", got, err)
	}
	if _, err := protocol.ParseDevice(p[:0x43]); !errors.Is(err, protocol.ErrShortPacket) {
		t.Errorf("short device: %v", err)
	}
}

func TestParseSettings(t *testing.T) {
	p := make([]byte, 0x10)
	got, err := protocol.ParseSettings(p)
	if err != nil || got.NightVision || !got.StatusLED {
		t.Errorf("all zero: %+v %v", got, err)
	}
	binary.LittleEndian.PutUint16(p[8:], 1)
	binary.LittleEndian.PutUint32(p[0xc:], 0x10)
	if got, _ := protocol.ParseSettings(p); !got.NightVision || got.StatusLED {
		t.Errorf("ir on, led off: %+v", got)
	}
	if _, err := protocol.ParseSettings(p[:0xf]); !errors.Is(err, protocol.ErrShortPacket) {
		t.Errorf("short settings: %v", err)
	}
}

func TestParseStreamParams(t *testing.T) {
	p := make([]byte, 0x28)
	binary.LittleEndian.PutUint32(p[0x1c:], 50)
	binary.LittleEndian.PutUint32(p[0x20:], 101) // invalid
	got, err := protocol.ParseStreamParams(p)
	if err != nil || *got.Brightness != 50 || got.Contrast != nil {
		t.Errorf("ParseStreamParams = %+v %v", got, err)
	}
	if _, err := protocol.ParseStreamParams(p[:0x23]); !errors.Is(err, protocol.ErrShortPacket) {
		t.Errorf("short params: %v", err)
	}
}

func TestParseBattery(t *testing.T) {
	p := make([]byte, 0x14)
	binary.LittleEndian.PutUint32(p[8:], 16)
	binary.LittleEndian.PutUint32(p[0xc:], 87|1<<8)
	binary.LittleEndian.PutUint32(p[0x10:], 4150)
	got, err := protocol.ParseBattery(p)
	if err != nil || got.Percent != 87 || !got.Charging || got.Millivolt != 4150 {
		t.Errorf("ParseBattery = %+v %v", got, err)
	}
	binary.LittleEndian.PutUint32(p[8:], 15)
	if _, err := protocol.ParseBattery(p); !errors.Is(err, protocol.ErrNotBattery) {
		t.Errorf("wrong report type: %v", err)
	}
	if _, err := protocol.ParseBattery(p[:0x13]); !errors.Is(err, protocol.ErrShortPacket) {
		t.Errorf("short battery: %v", err)
	}
}

// TestDeviceInfoTextIsSanitised: control and non-ASCII bytes in camera text become '?'.
func TestDeviceInfoTextIsSanitised(t *testing.T) {
	b := make([]byte, 0xf0)
	b[0] = 5
	copy(b[0x2c:], "1.5\x1b[31m\xff")
	copy(b[0xbc:], "UID\n\x07X")
	got, err := protocol.ParseDeviceInfo(b)
	if err != nil || got.Firmware != "1.5?[31m?" || got.UID != "UID??X" {
		t.Errorf("got %q %q %v", got.Firmware, got.UID, err)
	}
}
