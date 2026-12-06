// This file implements "iwfcam-bridge info": a read-only status report of one
// camera (versions, battery, sleep mode, Wi-Fi signal, night vision, status LED,
// brightness, contrast). It sends only the allow-listed reads, never prints
// network names or the station address, and does not change the camera clock.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"sync"
	"time"

	"iwfcam-bridge/internal/protocol"
)

// infoBattery is the battery part of the report.
type infoBattery struct {
	Percent   *int  `json:"percent"`
	Millivolt *int  `json:"millivolt"`
	Charging  *bool `json:"charging"`
}

// infoSleep is the sleep mode part of the report.
type infoSleep struct {
	Enabled     bool `json:"enabled"`
	IdleSeconds int  `json:"idle_seconds"`
}

// infoWifi is the Wi-Fi part of the report (numbers only).
type infoWifi struct {
	Connected     bool `json:"connected"`
	SignalPercent *int `json:"signal_percent"`
}

// Info is the report; a nil pointer or empty string is "not available" (JSON null).
type Info struct {
	UID         string       `json:"uid"`
	Address     string       `json:"address"`
	MAC         *string      `json:"mac"`
	Hardware    *string      `json:"hardware"`
	Firmware    *string      `json:"firmware"`
	FirmwareStr *string      `json:"firmware_string"`
	Battery     *infoBattery `json:"battery"`
	SleepMode   *infoSleep   `json:"sleep_mode"`
	Wifi        *infoWifi    `json:"wifi"`
	NightVision *bool        `json:"night_vision"`
	StatusLED   *bool        `json:"status_led"`
	Brightness  *int         `json:"brightness"`
	Contrast    *int         `json:"contrast"`
}

// batteryPushWait is how long info waits for the unsolicited battery record
// (the camera sends it about every 2 s) before it falls back to the power read.
const batteryPushWait = 2500 * time.Millisecond

// cmdInfo runs the info subcommand. Exit codes: 0 at least one answer, 1 no
// answer or no connection, 2 usage or login error.
func cmdInfo(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	var asJSON bool
	var timeout time.Duration
	sc, code := parseSub("info", args, lookup, stdout, stderr, true, func(fs *flag.FlagSet) {
		fs.BoolVar(&asJSON, "json", false, "print one JSON object (null = not available)")
		fs.DurationVar(&timeout, "timeout", 4*time.Second, "how long to wait for the answers")
	})
	if sc == nil {
		return code
	}
	if timeout <= 0 {
		fmt.Fprintln(stderr, "iwfcam-bridge: --timeout must be greater than zero")
		return exitConfig
	}
	conn, code := sc.openConn(ctx, stderr)
	if conn == nil {
		return code
	}
	defer conn.Close()

	info, answers := collectInfo(ctx, conn, timeout, sc.common.protocolConfig())
	if answers == 0 {
		fmt.Fprintln(stderr, "iwfcam-bridge: the camera answered none of the status requests")
		return exitRuntime
	}
	if asJSON {
		_ = encodeJSON(stdout, info)
	} else {
		printInfo(stdout, info)
	}
	return exitOK
}

// collectInfo sends all reads in parallel and fills the report from whatever
// arrives within timeout. It returns the number of records that were decoded.
func collectInfo(ctx context.Context, conn *protocol.Conn, timeout time.Duration, pc protocol.Config) (Info, int) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	info := Info{UID: conn.Camera().UID, Address: conn.Addr().String()}
	var (
		mu      sync.Mutex
		answers int
		power   *protocol.Power
		battery *protocol.Battery
		wg      sync.WaitGroup
		read    = func(kind protocol.ReadKind, apply func(rec protocol.ControlRecord) bool) {
			defer wg.Done()
			var rec protocol.ControlRecord
			var err error
			if kind == protocol.PushBattery {
				rec, err = conn.WaitFor(ctx, kind, 0, min(timeout, batteryPushWait))
			} else {
				rec, err = conn.Read(ctx, kind, timeout)
			}
			if err != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if apply(rec) {
				answers++
			}
		}
	)
	jobs := map[protocol.ReadKind]func(protocol.ControlRecord) bool{
		protocol.ReadPower: func(r protocol.ControlRecord) bool {
			p, err := protocol.ParsePower(r.Payload)
			if err == nil {
				power = &p
				info.SleepMode = &infoSleep{Enabled: p.SleepMode, IdleSeconds: p.IdleSeconds}
			}
			return err == nil
		},
		protocol.PushBattery: func(r protocol.ControlRecord) bool {
			b, err := protocol.ParseBattery(r.Payload)
			if err == nil {
				battery = &b
			}
			return err == nil
		},
		protocol.ReadWifi: func(r protocol.ControlRecord) bool {
			w, err := protocol.ParseWifi(r.Payload)
			if err == nil {
				info.Wifi = &infoWifi{Connected: w.Connected, SignalPercent: w.SignalPercent}
			}
			return err == nil
		},
		protocol.ReadDevice: func(r protocol.ControlRecord) bool {
			d, err := protocol.ParseDevice(r.Payload)
			if err == nil {
				info.Hardware, info.Firmware = &d.Hardware, &d.Firmware
			}
			return err == nil
		},
		protocol.ReadSettings: func(r protocol.ControlRecord) bool {
			s, err := protocol.ParseSettings(r.Payload)
			if err == nil {
				info.NightVision, info.StatusLED = &s.NightVision, &s.StatusLED
			}
			return err == nil
		},
		protocol.ReadStreamParams: func(r protocol.ControlRecord) bool {
			p, err := protocol.ParseStreamParams(r.Payload)
			if err == nil {
				info.Brightness, info.Contrast = p.Brightness, p.Contrast
			}
			return err == nil
		},
	}
	// The device info service (UDP 17900) adds MAC and the firmware string.
	wg.Add(1)
	go func() {
		defer wg.Done()
		m, err := protocol.QueryInfo(ctx, protocol.SearchOptions{IP: conn.Addr(), InfoPort: pc.InfoPort, Timeout: min(timeout, 1500*time.Millisecond)})
		if d, ok := m[conn.Addr()]; ok && err == nil {
			mu.Lock()
			info.MAC, info.FirmwareStr = &d.MAC, &d.Firmware // not counted: the TEG session must answer
			mu.Unlock()
		}
	}()
	for kind, apply := range jobs {
		wg.Add(1)
		go read(kind, apply)
	}
	wg.Wait()
	info.Battery = mergeBattery(power, battery)
	return info, answers
}

// mergeBattery prefers the pushed battery record (the only source of the
// charging flag) and falls back to the percent and voltage of the power read.
func mergeBattery(p *protocol.Power, b *protocol.Battery) *infoBattery {
	switch {
	case b != nil:
		return &infoBattery{Percent: &b.Percent, Millivolt: &b.Millivolt, Charging: &b.Charging}
	case p != nil:
		mv := p.Millivolt
		return &infoBattery{Percent: p.Percent, Millivolt: &mv}
	}
	return nil
}

// printInfo writes the aligned key: value report.
func printInfo(w io.Writer, i Info) {
	row := func(key, value string) { fmt.Fprintf(w, "%-14s%s\n", key+":", value) }
	str := func(s *string) string {
		if s == nil {
			return "unknown"
		}
		return *s
	}
	onOff := func(b *bool) string {
		switch {
		case b == nil:
			return "unknown"
		case *b:
			return "on"
		}
		return "off"
	}
	num := func(n *int) string {
		if n == nil {
			return "unknown"
		}
		return fmt.Sprint(*n)
	}
	row("uid", i.UID)
	row("address", i.Address)
	row("mac", str(i.MAC))
	row("hardware", str(i.Hardware))
	row("firmware", str(i.Firmware))
	if i.FirmwareStr != nil {
		row("fw text", *i.FirmwareStr)
	}
	row("battery", batteryText(i.Battery))
	if s := i.SleepMode; s != nil {
		row("sleep mode", fmt.Sprintf("%s (idle %d s)", map[bool]string{true: "on", false: "off"}[s.Enabled], s.IdleSeconds))
	} else {
		row("sleep mode", "unknown")
	}
	row("wifi", wifiText(i.Wifi))
	row("night vision", onOff(i.NightVision))
	row("status led", onOff(i.StatusLED))
	row("brightness", num(i.Brightness))
	row("contrast", num(i.Contrast))
}

// batteryText formats "87 % (4120 mV), charging: no" with unknown parts left out.
func batteryText(b *infoBattery) string {
	if b == nil {
		return "unknown"
	}
	s := "unknown"
	if b.Percent != nil {
		s = fmt.Sprintf("%d %%", *b.Percent)
	}
	if b.Millivolt != nil {
		s += fmt.Sprintf(" (%d mV)", *b.Millivolt)
	}
	if b.Charging != nil {
		s += ", charging: " + map[bool]string{true: "yes", false: "no"}[*b.Charging]
	}
	return s
}

// wifiText formats "connected, signal 78 %".
func wifiText(w *infoWifi) string {
	if w == nil {
		return "unknown"
	}
	s := map[bool]string{true: "connected", false: "not connected"}[w.Connected]
	if w.SignalPercent != nil {
		s += fmt.Sprintf(", signal %d %%", *w.SignalPercent)
	}
	return s
}
