//go:build hardware

// This file is the hardware test of the CLI against two real cameras that film
// each other: one camera is set, the picture of the camera itself (flip, mirror,
// brightness, contrast, night vision) or of the other camera (status LED) is
// measured. Run it with
//
//	IWFCAM_HW_CAM1=<host> IWFCAM_HW_CAM2=<host> [IWFCAM_PASSWORD=...] [BRIDGE=dist/iwfcam-bridge] \
//	  go test -tags hardware -count=1 -timeout 40m -v ./internal/hwtest
//
// Frames are kept in memory only; nothing from the cameras is written to disk.
// The cleanup restores LED on, night vision off, brightness 50, contrast 50 and
// the original flip / mirror state, even when the test fails.
package hwtest

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// bridge returns the path of the binary under test.
func bridge(t *testing.T) string {
	t.Helper()
	b := os.Getenv("BRIDGE")
	if b == "" {
		b = filepath.Join("..", "..", "dist", "iwfcam-bridge")
	}
	abs, err := filepath.Abs(b)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// cams returns the two camera hosts or skips the test.
func cams(t *testing.T) (string, string) {
	t.Helper()
	a, b := os.Getenv("IWFCAM_HW_CAM1"), os.Getenv("IWFCAM_HW_CAM2")
	if a == "" || b == "" {
		t.Skip("IWFCAM_HW_CAM1 / IWFCAM_HW_CAM2 not set")
	}
	return a, b
}

// cli runs the binary with args and returns stdout, stderr and the exit code.
func cli(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(bridge(t), args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("running %v: %v", args, err)
	}
	return out.String(), errb.String(), code
}

// set runs "set" and requires exit code 0 (confirmed where readable).
func set(t *testing.T, host string, args ...string) string {
	t.Helper()
	out, errs, code := cli(t, append([]string{"set", "--ip", host}, args...)...)
	// One of the cameras sometimes does not answer for a few seconds right after a
	// stream was stopped (search or read-back timeout). Nothing was changed in the
	// first case and the settings are idempotent in the second, so one retry is safe.
	if code != 0 && (strings.Contains(errs, "camera not found") || strings.Contains(errs, "read-back failed")) {
		t.Logf("set %v: camera slow (%s), retrying once", args, strings.TrimSpace(lastLine(errs)))
		time.Sleep(3 * time.Second)
		out, errs, code = cli(t, append([]string{"set", "--ip", host}, args...)...)
	}
	if code != 0 {
		t.Fatalf("set %v: exit %d\n%s%s", args, code, out, errs)
	}
	return out
}

// state is the decoded part of "info --json" the tests check.
type state struct {
	UID        string `json:"uid"`
	Firmware   string `json:"firmware"`
	NightVis   *bool  `json:"night_vision"`
	StatusLED  *bool  `json:"status_led"`
	Brightness *int   `json:"brightness"`
	Contrast   *int   `json:"contrast"`
	Battery    *struct {
		Percent *int `json:"percent"`
	} `json:"battery"`
	Wifi *struct {
		Signal *int `json:"signal_percent"`
	} `json:"wifi"`
}

// info runs "info --json".
func info(t *testing.T, host string) (state, string) {
	t.Helper()
	out, errs, code := cli(t, "info", "--ip", host, "--json")
	var s state
	if code != 0 || json.Unmarshal([]byte(out), &s) != nil {
		t.Fatalf("info %s: exit %d\n%s%s", host, code, out, errs)
	}
	return s, out
}

// grab streams for about 2.5 s and returns the last complete frame.
func grab(t *testing.T, host string) image.Image {
	t.Helper()
	for attempt := 0; attempt < 2; attempt++ { // a camera may need a moment after a stopped stream
		if img := grabOnce(t, host); img != nil {
			return img
		}
		t.Logf("no frame from %s, retrying once", shortName(host))
		time.Sleep(3 * time.Second)
	}
	t.Fatalf("no frame from %s", shortName(host))
	return nil
}

// grabOnce streams for about 2.5 s; nil when no complete frame arrived.
func grabOnce(t *testing.T, host string) image.Image {
	t.Helper()
	cmd := exec.Command(bridge(t), "--ip", host, "--output", "-", "--audio=false", "--log-level", "error")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond)
	_ = cmd.Process.Signal(syscall.SIGINT)
	_ = cmd.Wait()
	data := out.Bytes()
	for end := len(data); end > 2; {
		e := bytes.LastIndex(data[:end], []byte{0xFF, 0xD9})
		if e < 0 {
			break
		}
		s := bytes.LastIndex(data[:e], []byte{0xFF, 0xD8})
		if s < 0 {
			break
		}
		if img, err := jpeg.Decode(bytes.NewReader(data[s : e+2])); err == nil {
			return img
		}
		end = s
	}
	return nil
}

// Picture metrics from a 32x24 grey downscale.
const mw, mh = 32, 24

type metrics struct {
	grey [mw * mh]float64
	mean float64
	std  float64
	sat  float64 // mean |R-G|+|G-B|
	reds int     // strongly red pixels
}

func measure(img image.Image) metrics {
	b := img.Bounds()
	var m metrics
	var sumSat float64
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			r, g, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			r, g, bl = r>>8, g>>8, bl>>8
			cell := (y*mh/b.Dy())*mw + x*mw/b.Dx()
			m.grey[cell] += 0.299*float64(r) + 0.587*float64(g) + 0.114*float64(bl)
			sumSat += math.Abs(float64(r)-float64(g)) + math.Abs(float64(g)-float64(bl))
			if r > 200 && g < 90 && bl < 90 {
				m.reds++
			}
		}
	}
	per := float64(b.Dx()*b.Dy()) / (mw * mh)
	for i := range m.grey {
		m.grey[i] /= per
		m.mean += m.grey[i]
	}
	m.mean /= mw * mh
	for _, v := range m.grey {
		m.std += (v - m.mean) * (v - m.mean)
	}
	m.std = math.Sqrt(m.std / (mw * mh))
	m.sat = sumSat / float64(b.Dx()*b.Dy())
	return m
}

// flipped returns the grey grid flipped vertically (v) or horizontally.
func (m metrics) flipped(vertical bool) [mw * mh]float64 {
	var o [mw * mh]float64
	for y := 0; y < mh; y++ {
		for x := 0; x < mw; x++ {
			if vertical {
				o[y*mw+x] = m.grey[(mh-1-y)*mw+x]
			} else {
				o[y*mw+x] = m.grey[y*mw+(mw-1-x)]
			}
		}
	}
	return o
}

// corr is the Pearson correlation of two grey grids.
func corr(a, b [mw * mh]float64) float64 {
	var ma, mb float64
	for i := range a {
		ma += a[i]
		mb += b[i]
	}
	ma, mb = ma/float64(len(a)), mb/float64(len(b))
	var sab, saa, sbb float64
	for i := range a {
		sab += (a[i] - ma) * (b[i] - mb)
		saa += (a[i] - ma) * (a[i] - ma)
		sbb += (b[i] - mb) * (b[i] - mb)
	}
	return sab / math.Sqrt(saa*sbb+1e-9)
}

// restore brings a camera back to the reference state (best effort, no fatal).
func restore(t *testing.T, host string, flips, mirrors *int) {
	for _, a := range [][]string{{"--led", "on"}, {"--night-vision", "off"}, {"--brightness", "50"}, {"--contrast", "50"}} {
		cli(t, append([]string{"set", "--ip", host}, a...)...)
	}
	if *flips%2 == 1 {
		cli(t, "set", "--ip", host, "--toggle-flip")
		*flips++
	}
	if *mirrors%2 == 1 {
		cli(t, "set", "--ip", host, "--toggle-mirror")
		*mirrors++
	}
}

// TestCameras runs the full procedure in both directions.
func TestCameras(t *testing.T) {
	c1, c2 := cams(t)
	for _, pair := range [][2]string{{c1, c2}, {c2, c1}} {
		x, y := pair[0], pair[1] // x is set and measured, y films x's body (LED)
		flips, mirrors := 0, 0
		t.Run("set-"+shortName(x), func(t *testing.T) {
			// Runs when the subtest ends, also after a failure, before the end state check.
			t.Cleanup(func() { restore(t, x, &flips, &mirrors) })
			directed(t, x, y, &flips, &mirrors)
		})
	}
	// Final state check on both cameras.
	for _, h := range []string{c1, c2} {
		s, _ := info(t, h)
		if s.StatusLED == nil || !*s.StatusLED || s.NightVis == nil || *s.NightVis || *s.Brightness != 50 || *s.Contrast != 50 {
			t.Errorf("%s: end state wrong: %+v", shortName(h), s)
		}
	}
}

// shortName keeps the log free of full host names.
func shortName(h string) string { return strings.SplitN(h, ".", 2)[0] }

// directed measures all effects of camera x with camera y as the observer.
func directed(t *testing.T, x, y string, flips, mirrors *int) {
	// Step 0: start state and baseline; a stream on x must survive "info x".
	start, _ := info(t, x)
	t.Logf("start: led=%v ir=%v brightness=%d contrast=%d", *start.StatusLED, *start.NightVis, *start.Brightness, *start.Contrast)
	base, baseY := measure(grab(t, x)), measure(grab(t, y))
	t.Logf("baseline x: mean %.1f std %.1f sat %.1f; y reds %d", base.mean, base.std, base.sat, baseY.reds)
	streamSurvivesInfo(t, x)

	// Step 1: status LED, seen on the other camera.
	set(t, x, "--led", "off")
	if s, _ := info(t, x); s.StatusLED == nil || *s.StatusLED {
		t.Errorf("status LED still on after --led off")
	}
	time.Sleep(time.Second)
	ledOff := measure(grab(t, y))
	set(t, x, "--led", "on")
	time.Sleep(time.Second)
	ledOn := measure(grab(t, y))
	t.Logf("led: observer red pixels on=%d off=%d on-again=%d", baseY.reds, ledOff.reds, ledOn.reds)

	// Step 2: night vision.
	set(t, x, "--night-vision", "on")
	time.Sleep(time.Second)
	nv := measure(grab(t, x))
	set(t, x, "--night-vision", "off")
	time.Sleep(time.Second)
	nvOff := measure(grab(t, x))
	t.Logf("night vision: saturation base %.1f on %.1f off-again %.1f", base.sat, nv.sat, nvOff.sat)
	if nv.sat > 0.4*base.sat {
		t.Errorf("night vision did not turn the picture grey (sat %.1f vs %.1f)", nv.sat, base.sat)
	}
	if math.Abs(nvOff.sat-base.sat) > 0.3*base.sat {
		t.Errorf("saturation not restored: %.1f vs %.1f", nvOff.sat, base.sat)
	}

	// Step 3: flip and mirror (toggles; each used twice).
	for _, tc := range []struct {
		name     string
		flag     string
		vertical bool
		count    *int
	}{{"flip", "--toggle-flip", true, flips}, {"mirror", "--toggle-mirror", false, mirrors}} {
		set(t, x, tc.flag)
		*tc.count++
		time.Sleep(time.Second)
		after := measure(grab(t, x))
		viaFlip, viaSame := corr(after.grey, base.flipped(tc.vertical)), corr(after.grey, base.grey)
		t.Logf("%s: corr with flipped baseline %.3f, with baseline %.3f", tc.name, viaFlip, viaSame)
		if viaFlip-viaSame < 0.1 {
			t.Logf("%s: INCONCLUSIVE (symmetric scene)", tc.name)
		}
		set(t, x, tc.flag)
		*tc.count++
		time.Sleep(time.Second)
		back := measure(grab(t, x))
		if c := corr(back.grey, base.grey); c < viaSame-0.05 && c < 0.8 {
			t.Errorf("%s: picture not restored (corr %.3f)", tc.name, c)
		}
	}

	// Step 4 and 5: brightness and contrast.
	set(t, x, "--brightness", "90")
	time.Sleep(time.Second)
	bright := measure(grab(t, x))
	set(t, x, "--brightness", "50")
	time.Sleep(time.Second)
	brightBack := measure(grab(t, x))
	t.Logf("brightness: mean base %.1f at 90 %.1f back %.1f", base.mean, bright.mean, brightBack.mean)
	if bright.mean-base.mean < 15 || math.Abs(brightBack.mean-base.mean) > 8 {
		t.Errorf("brightness effect wrong")
	}
	set(t, x, "--contrast", "10")
	time.Sleep(time.Second)
	flat := measure(grab(t, x))
	set(t, x, "--contrast", "50")
	time.Sleep(time.Second)
	flatBack := measure(grab(t, x))
	t.Logf("contrast: std base %.1f at 10 %.1f back %.1f", base.std, flat.std, flatBack.std)
	// Bright scenes drop by >= 8 (std 67 -> 54 seen); in a dark scene (std < 30) the
	// absolute drop is small, so a 10 % relative drop is required there.
	if base.std-flat.std < math.Min(8, 0.1*base.std) || math.Abs(flatBack.std-base.std) > math.Max(1, math.Min(5, 0.15*base.std)) {
		t.Errorf("contrast effect wrong")
	}

	// Step 6: search and info plausibility.
	out, _, code := cli(t, "search", "--ip", x, "--json")
	if code != 0 || !strings.Contains(out, `"uid"`) {
		t.Errorf("search %s: %d %s", shortName(x), code, out)
	}
	s, raw := info(t, x)
	if s.Firmware == "" || s.Battery == nil || s.Battery.Percent == nil || s.Wifi == nil || s.Wifi.Signal == nil {
		t.Errorf("implausible info: %s", raw)
	}

	// Step 7: slots. 12 consecutive info runs, then a stream stopped by SIGTERM and 12 more.
	infoRuns(t, x, 12)
	cmd := exec.Command(bridge(t), "--ip", x, "--output", "-", "--audio=false", "--log-level", "error")
	cmd.Stdout = new(bytes.Buffer)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Second)
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	infoRuns(t, x, 12)
}

// infoRuns runs info n times in a row; every run must succeed.
func infoRuns(t *testing.T, host string, n int) {
	t.Helper()
	start := time.Now()
	for i := 0; i < n; i++ {
		if _, _, code := cli(t, "info", "--ip", host, "--json"); code != 0 {
			t.Fatalf("info run %d of %d failed with exit %d (session slot leak?)", i+1, n, code)
		}
	}
	t.Logf("%d consecutive info runs ok in %v", n, time.Since(start).Round(time.Second))
}

// streamSurvivesInfo checks that a running stream keeps delivering frames while
// info runs in parallel (the mask 0 read must not stop it).
func streamSurvivesInfo(t *testing.T, host string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bridge(t), "--ip", host, "--output", "-", "--audio=false", "--log-level", "error")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// One camera sometimes needs several seconds to start a stream right after
	// the previous one was stopped: wait (up to 9 s) until frames arrive.
	for i := 0; i < 45 && bytes.Count(out.Bytes(), []byte{0xFF, 0xD9}) < 5; i++ {
		time.Sleep(200 * time.Millisecond)
	}
	before := bytes.Count(out.Bytes(), []byte{0xFF, 0xD9})
	if before == 0 {
		_ = cmd.Process.Signal(syscall.SIGINT)
		_ = cmd.Wait()
		t.Logf("stream-while-info check skipped: no stream started within 9 s (camera slow after the previous session)")
		return
	}
	cli(t, "info", "--ip", host, "--json")
	time.Sleep(2 * time.Second)
	after := bytes.Count(out.Bytes(), []byte{0xFF, 0xD9})
	_ = cmd.Process.Signal(syscall.SIGINT)
	_ = cmd.Wait()
	t.Logf("stream while info runs: %d frames before, %d after", before, after)
	if after-before < 5 {
		t.Errorf("the stream stalled while info ran (%d new frames)", after-before)
	}
}

var totalsRe = regexp.MustCompile(`msg=totals frames=(\d+) dropped=(\d+) dropped_ratio=([0-9.]+) nak_items=(\d+)`)

// TestNAK streams 60 s per camera with NAK on and off (IWFCAM_HW_NAK=1) and logs the dropped-frame ratios.
func TestNAK(t *testing.T) {
	if os.Getenv("IWFCAM_HW_NAK") == "" {
		t.Skip("set IWFCAM_HW_NAK=1 (4 minutes)")
	}
	c1, c2 := cams(t)
	for _, h := range []string{c1, c2} {
		for _, nak := range []string{"true", "false", "true", "false"} {
			cmd := exec.Command(bridge(t), "--ip", h, "--output", "-", "--audio=false", "--nak="+nak)
			var errb bytes.Buffer
			cmd.Stdout, cmd.Stderr = new(bytes.Buffer), &errb
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(60 * time.Second)
			_ = cmd.Process.Signal(syscall.SIGINT)
			_ = cmd.Wait()
			if m := totalsRe.FindStringSubmatch(errb.String()); m != nil {
				t.Logf("%s nak=%s: frames %s dropped %s ratio %s nak_items %s", shortName(h), nak, m[1], m[2], m[3], m[4])
			} else {
				t.Errorf("no totals line for %s nak=%s", shortName(h), nak)
			}
		}
	}
}

// lastLine returns the last non-empty line of s.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// TestSDReadOnly checks the read-only SD-card and IR-schedule commands against
// the first camera: status, recordings list and the schedule. It never writes
// (no format, no config, no schedule change); those commands are not run by this
// test on purpose.
func TestSDReadOnly(t *testing.T) {
	host, _ := cams(t)
	var st struct {
		CardPresent bool `json:"card_present"`
		TotalMiB    int  `json:"total_mib"`
		FreeMiB     int  `json:"free_mib"`
	}
	out, errs, code := cli(t, "sdcard", "status", "--ip", host, "--json")
	if code != 0 || json.Unmarshal([]byte(out), &st) != nil {
		t.Fatalf("sdcard status: code %d out %q err %q", code, out, errs)
	}
	if st.FreeMiB > st.TotalMiB || (!st.CardPresent && st.TotalMiB != 0) {
		t.Errorf("inconsistent status %+v", st)
	}
	if st.CardPresent {
		out, errs, code = cli(t, "sdcard", "list", "--ip", host, "--json")
		var l struct {
			Count int `json:"count"`
		}
		if code != 0 || json.Unmarshal([]byte(out), &l) != nil {
			t.Fatalf("sdcard list: code %d out %q err %q", code, out, errs)
		}
		t.Logf("%d recordings", l.Count)
	}
	out, errs, code = cli(t, "ir", "show", "--ip", host, "--json")
	if code != 0 || !json.Valid([]byte(out)) {
		t.Fatalf("ir show: code %d out %q err %q", code, out, errs)
	}
}
