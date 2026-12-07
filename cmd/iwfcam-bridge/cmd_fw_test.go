// End-to-end tests of "fw" against fakecam (the camera) and a MOCK vendor
// update server (httptest). No real camera and no real vendor server is ever
// contacted; the images are small synthetic RBL fixtures.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"iwfcam-bridge/internal/fakecam"
)

// vendorMock answers like the update service for the fake camera's model: an
// offer (1.5.12) only for queries that claim an older installed version.
type vendorMock struct {
	mu      sync.Mutex
	queries []string
	image   []byte
}

// start runs the mock and returns its base URL.
func (v *vendorMock) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		v.queries = append(v.queries, r.URL.Path+"?"+r.URL.RawQuery)
		v.mu.Unlock()
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/upk/queryUpgrade" && q.Get("CurrVer") == "17107968":
			fmt.Fprint(w, `{"statusCode":204,"data":{}}`) // installed == latest
		case r.URL.Path == "/upk/queryUpgrade":
			fmt.Fprint(w, `{"statusCode":200,"data":{"Id":9,"UpkVerCode":17107968,"FileOriginName":"stock-1-5-12.bin","UpkMemo":"memo","ReleaseTime":"2024-08-24"}}`)
		case r.URL.Path == "/upk/download":
			_, _ = w.Write(v.image)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// fwcli runs "fw <args...>" in-process against the fake camera; the common
// flags are inserted after the action word (the shared cli helper puts them
// right after the subcommand name, which is "fw" here).
func fwcli(t *testing.T, cam *fakecam.Cam, args ...string) (int, string, string) {
	t.Helper()
	full := []string{"fw"}
	if len(args) > 0 {
		full = append(full, args[0])
		args = args[1:]
	}
	full = append(full, "--search-port", strconv.Itoa(cam.SearchPort()), "--info-port", strconv.Itoa(cam.InfoPort()),
		"--broadcast", "127.0.0.1", "--search-timeout", "2s")
	var out, errb bytes.Buffer
	code := run(context.Background(), append(full, args...), env(map[string]string{"IWFCAM_PASSWORD": "8888"}), &out, &errb)
	return code, out.String(), errb.String()
}

// waitOTA waits for the fake camera's download and returns its outcome.
func waitOTA(t *testing.T, cam *fakecam.Cam) fakecam.OTAResult {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if r := cam.LastOTA(); r.Fetched {
			return r
		}
	}
	t.Fatal("fake camera never fetched the firmware")
	return fakecam.OTAResult{}
}

// TestFWCheck shows installed and latest official, text and JSON.
func TestFWCheck(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	v := &vendorMock{}
	url := v.start(t)

	code, out, errs := fwcli(t, cam, "check", "--ip", "127.0.0.1", "--vendor-url", url, "--query-version", "1.5.0")
	if code != exitOK || !strings.Contains(out, "installed: 1.5.12") || !strings.Contains(out, "latest official: 1.5.12") {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	// The query carries the parameters derived from the camera's model string.
	if got := v.queries[0]; got != "/upk/queryUpgrade?CurrVer=17104896&UPKType=99&UPKTypeString=bk30w_unk_BH&lng=en" {
		t.Errorf("query %q", got)
	}

	code, out, _ = fwcli(t, cam, "check", "--ip", "127.0.0.1", "--vendor-url", url, "--json")
	var rep fwCheckReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil || code != exitOK || rep.Latest != nil || rep.UpdateAvailable || rep.Installed != "1.5.12" {
		t.Errorf("json %q: %v %+v", out, err, rep)
	}
}

// TestFWUpdateOfficialLoop is the full loop: query, download, verify, serve,
// trigger, and the fake camera accepts the served image.
func TestFWUpdateOfficialLoop(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	v := &vendorMock{image: fakecam.BuildTestRBL([]byte("mock official stock payload"))}
	url := v.start(t)
	cache := t.TempDir()

	code, out, errs := fwcli(t, cam, "update", "--official", "--yes", "--ip", "127.0.0.1",
		"--vendor-url", url, "--cache-dir", cache, "--query-version", "1.5.0", "--serve-for", "300ms")
	if code != exitOK || !strings.Contains(out, "trigger acked: true") {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	// --yes skips the question but never the real-hardware warning.
	if !strings.Contains(out, "WARNING") || strings.Contains(out, "Type \"yes\"") {
		t.Errorf("--yes output %q", out)
	}
	if r := waitOTA(t, cam); !r.Accepted {
		t.Fatalf("fake camera rejected the official image: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(cache, "stock", "stock-1-5-12.bin")); err != nil {
		t.Errorf("stock image not cached: %v", err)
	}

	// The saved restore image can be flashed again without the vendor server.
	code, out, errs = fwcli(t, cam, "restore", "--yes", "--ip", "127.0.0.1", "--cache-dir", cache, "--serve-for", "300ms")
	if code != exitOK || !strings.Contains(out, "trigger acked: true") {
		t.Fatalf("restore: code %d out %q err %q", code, out, errs)
	}
	if r := waitOTA(t, cam); !r.Accepted {
		t.Fatalf("fake camera rejected the restore image: %+v", r)
	}
}

// TestFWUpdateOfficialNothingNewer is a successful no-op when installed == latest.
func TestFWUpdateOfficialNothingNewer(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	v := &vendorMock{}
	code, out, errs := fwcli(t, cam, "update", "--official", "--yes", "--ip", "127.0.0.1",
		"--vendor-url", v.start(t), "--cache-dir", t.TempDir())
	if code != exitOK || !strings.Contains(out, "nothing to do") || strings.Contains(out, "trigger") {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
}

// TestFWUpdateFileConfirm covers --file and the confirmation prompt.
func TestFWUpdateFileConfirm(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	path := filepath.Join(t.TempDir(), "own.bin")
	_ = os.WriteFile(path, fakecam.BuildTestRBL([]byte("own image")), 0o600)
	args := []string{"update", "--file", path, "--ip", "127.0.0.1", "--serve-for", "300ms"}

	old := confirmInput
	t.Cleanup(func() { confirmInput = old })
	// Refusing the prompt sends nothing.
	confirmInput = strings.NewReader("no\n")
	code, _, errs := fwcli(t, cam, args...)
	if code != exitRuntime || !strings.Contains(errs, "aborted") || cam.LastOTA().URL != "" {
		t.Fatalf("refused: code %d err %q", code, errs)
	}
	// Typing yes flashes.
	confirmInput = strings.NewReader("yes\n")
	code, out, errs := fwcli(t, cam, args...)
	if code != exitOK || !strings.Contains(out, "WARNING") {
		t.Fatalf("confirmed: code %d out %q err %q", code, out, errs)
	}
	if r := waitOTA(t, cam); !r.Accepted {
		t.Fatalf("rejected: %+v", r)
	}
}

// TestFWUsageErrors covers rejected images and argument mistakes (exit 2).
func TestFWUsageErrors(t *testing.T) {
	cam := newFake(t, fakecam.Config{})
	bad := filepath.Join(t.TempDir(), "bad.bin")
	_ = os.WriteFile(bad, []byte("not an image at all, certainly not a package"), 0o600)
	for name, args := range map[string][]string{
		"corrupt file":     {"update", "--file", bad, "--yes", "--ip", "127.0.0.1"},
		"no source":        {"update", "--yes", "--ip", "127.0.0.1"},
		"both sources":     {"update", "--official", "--file", bad, "--ip", "127.0.0.1"},
		"no restore image": {"restore", "--yes", "--ip", "127.0.0.1", "--cache-dir", t.TempDir()},
		"unknown action":   {"bogus"},
		"missing action":   {"fw"},
	} {
		if code, _, _ := fwcli(t, cam, args...); code != exitConfig {
			t.Errorf("%s: code %d", name, code)
		}
	}
	if cam.LastOTA().URL != "" {
		t.Error("something was sent to the camera")
	}
}
