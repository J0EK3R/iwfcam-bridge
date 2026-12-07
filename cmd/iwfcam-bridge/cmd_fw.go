// This file implements "iwfcam-bridge fw": show the installed firmware next to
// the latest OFFICIAL one from the vendor update service, and install or
// restore stock firmware (docs/firmware-update.md).
//
//	fw check              installed version vs latest official (read-only)
//	fw fetch              download + verify the latest official image into the cache
//	fw update --official  fetch the latest official image, then flash it
//	fw update --file P    flash an image of your own
//	fw restore            flash the saved stock image again
//
// Flashing always uses the one path of "ota" (flashImage): serve the verified
// local .bin over HTTP and send the OTA trigger. That path is verified against
// the fakecam simulator ONLY and is brick-risky on real hardware, see
// docs/ota.md; hence every flash asks for confirmation unless --yes is given.
//
// The vendor service returns only the SINGLE latest upgrade for a given
// installed version; there is no way to list older releases, so none is
// offered here.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"iwfcam-bridge/internal/fwsource"
	"iwfcam-bridge/internal/protocol"
	"iwfcam-bridge/internal/vendorfw"
)

// confirmInput is where the flash confirmation is read from (replaced in tests).
var confirmInput io.Reader = os.Stdin

// fwOptions are the flags shared by the fw subcommands.
type fwOptions struct {
	vendorURL, cacheDir, queryVersion string
	asJSON                            bool
	timeout                           time.Duration
}

// addFwFlags registers the shared flags.
func (o *fwOptions) addFwFlags(fs *flag.FlagSet) {
	fs.StringVar(&o.vendorURL, "vendor-url", vendorfw.DefaultBaseURL, "base URL of the vendor update service (for mirrors and tests)")
	fs.StringVar(&o.cacheDir, "cache-dir", "", "local firmware cache directory (default: <user cache dir>/iwfcam-bridge/firmware)")
	fs.StringVar(&o.queryVersion, "query-version", "", "ask the service as if this version (a.b.c) were installed; default: the installed version")
	fs.BoolVar(&o.asJSON, "json", false, "print JSON")
	fs.DurationVar(&o.timeout, "timeout", 4*time.Second, "how long to wait for the camera")
}

// store resolves the cache directory.
func (o *fwOptions) store() (fwsource.Store, error) {
	dir := o.cacheDir
	if dir == "" {
		d, err := fwsource.DefaultDir()
		if err != nil {
			return fwsource.Store{}, err
		}
		dir = d
	}
	return fwsource.Store{Dir: dir}, nil
}

// client builds the vendor client.
func (o *fwOptions) client() (*vendorfw.Client, error) { return vendorfw.New(o.vendorURL, nil) }

// cmdFW dispatches "fw <check|fetch|update|restore>". Exit codes: 0 success
// (for update/restore: the trigger was acknowledged, or nothing to do), 1
// runtime error (no answer, server unreachable, not acknowledged, aborted), 2
// usage or login error or a rejected image (nothing sent).
func cmdFW(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "iwfcam-bridge fw: missing action (check, fetch, update, restore)")
		return exitConfig
	}
	switch args[0] {
	case "check":
		return fwCheck(ctx, args[1:], lookup, stdout, stderr)
	case "fetch":
		return fwUpdate(ctx, "fetch", args[1:], lookup, stdout, stderr)
	case "update":
		return fwUpdate(ctx, "update", args[1:], lookup, stdout, stderr)
	case "restore":
		return fwUpdate(ctx, "restore", args[1:], lookup, stdout, stderr)
	}
	fmt.Fprintf(stderr, "iwfcam-bridge fw: unknown action %q (check, fetch, update, restore)\n", args[0])
	return exitConfig
}

// installed is what the camera reports about its firmware.
type installed struct {
	Version string          // dotted, from the control read (falls back to the model string)
	Model   string          // model string from the UDP-17900 info service
	Params  vendorfw.Params // update query parameters derived from Model
}

// readInstalled reads the installed version (control class 0x1a) and the model
// string (UDP 17900) and derives the update query parameters from the latter.
func readInstalled(ctx context.Context, conn *protocol.Conn, timeout time.Duration, pc protocol.Config) (installed, error) {
	var in installed
	m, err := protocol.QueryInfo(ctx, protocol.SearchOptions{IP: conn.Addr(), InfoPort: pc.InfoPort, Timeout: timeout})
	d, ok := m[conn.Addr()]
	if err != nil || !ok || d.Firmware == "" {
		return in, errors.New("the camera did not report its model string on the info service (UDP 17900)")
	}
	in.Model = d.Firmware
	if in.Params, err = vendorfw.ParseModel(in.Model); err != nil {
		return in, err
	}
	in.Version = vendorfw.FormatVersion(in.Params.CurrVer)
	if rec, err := conn.Read(ctx, protocol.ReadDevice, timeout); err == nil {
		if dev, err := protocol.ParseDevice(rec.Payload); err == nil {
			if v, err := vendorfw.ParseVersion(dev.Firmware); err == nil {
				in.Version = vendorfw.FormatVersion(v)
			}
		}
	}
	return in, nil
}

// queryParams applies the --query-version override to the derived parameters.
func (o *fwOptions) queryParams(in installed) (vendorfw.Params, error) {
	p := in.Params
	if o.queryVersion != "" {
		v, err := vendorfw.ParseVersion(o.queryVersion)
		if err != nil {
			return p, fmt.Errorf("--query-version: %w", err)
		}
		p.CurrVer = v
	}
	return p, nil
}

// fwLatest is the "latest official" part of the check report.
type fwLatest struct {
	Version     string `json:"version"`
	File        string `json:"file"`
	Memo        string `json:"memo"`
	ReleaseTime string `json:"release_time"`
}

// fwCheckReport is the JSON/text report of "fw check".
type fwCheckReport struct {
	Installed       string    `json:"installed"`
	Model           string    `json:"model"`
	Latest          *fwLatest `json:"latest_official"` // null: the service has nothing newer
	UpdateAvailable bool      `json:"update_available"`
}

// latestOf converts an offer (possibly nil) to the report part.
func latestOf(o *vendorfw.Offer) *fwLatest {
	if o == nil {
		return nil
	}
	return &fwLatest{Version: o.Version(), File: o.FileName, Memo: o.Memo, ReleaseTime: o.ReleaseTime}
}

// fwCheck implements "fw check": read-only, sends only reads to the camera.
func fwCheck(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	var o fwOptions
	sc, code := parseSub("fw check", args, lookup, stdout, stderr, true, o.addFwFlags)
	if sc == nil {
		return code
	}
	if o.timeout <= 0 {
		fmt.Fprintln(stderr, "iwfcam-bridge: --timeout must be greater than zero")
		return exitConfig
	}
	client, err := o.client()
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge fw:", err)
		return exitConfig
	}
	conn, code := sc.openConn(ctx, stderr)
	if conn == nil {
		return code
	}
	defer conn.Close()

	in, err := readInstalled(ctx, conn, o.timeout, sc.common.protocolConfig())
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge fw:", err)
		return exitRuntime
	}
	p, err := o.queryParams(in)
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge fw:", err)
		return exitConfig
	}
	offer, err := client.QueryLatest(ctx, p)
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge fw:", err)
		return exitRuntime
	}
	rep := fwCheckReport{Installed: in.Version, Model: in.Model, Latest: latestOf(offer), UpdateAvailable: offer != nil}
	if o.asJSON {
		_ = encodeJSON(stdout, rep)
		return exitOK
	}
	fmt.Fprintf(stdout, "installed: %s (model %q)\n", rep.Installed, rep.Model)
	if offer == nil {
		fmt.Fprintln(stdout, "latest official: nothing newer than the installed version")
		return exitOK
	}
	fmt.Fprintf(stdout, "latest official: %s (%s, released %s)\n", offer.Version(), offer.FileName, offer.ReleaseTime)
	if offer.Memo != "" {
		fmt.Fprintf(stdout, "note: %s\n", offer.Memo)
	}
	return exitOK
}

// fwUpdate implements fetch, update and restore, which differ only in where
// the image comes from and whether it is flashed.
func fwUpdate(ctx context.Context, action string, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	var o fwOptions
	var official, yes bool
	var file, bind string
	var serveFor time.Duration
	name := "fw " + action
	sc, code := parseSub(name, args, lookup, stdout, stderr, true, func(fs *flag.FlagSet) {
		o.addFwFlags(fs)
		if action == "update" {
			fs.BoolVar(&official, "official", false, "install the latest official firmware from the vendor service")
			fs.StringVar(&file, "file", "", "install this firmware image of your own")
		}
		if action != "fetch" {
			fs.BoolVar(&yes, "yes", false, "flash without asking for confirmation")
			fs.StringVar(&bind, "bind", "", "host:port to serve on (default: auto-detected LAN address, ephemeral port)")
			fs.DurationVar(&serveFor, "serve-for", 60*time.Second, "how long to keep serving after the trigger is sent")
		}
	})
	if sc == nil {
		return code
	}
	if action == "update" && official == (file != "") {
		fmt.Fprintln(stderr, "iwfcam-bridge fw update: give exactly one of --official and --file")
		return exitConfig
	}
	if o.timeout <= 0 {
		fmt.Fprintln(stderr, "iwfcam-bridge: --timeout must be greater than zero")
		return exitConfig
	}
	store, err := o.store()
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge fw:", err)
		return exitConfig
	}

	// Own images are verified before anything touches the network.
	var img fwsource.Image
	switch {
	case action == "update" && file != "":
		if img, err = fwsource.FromFile(file); err != nil {
			fmt.Fprintln(stderr, "iwfcam-bridge fw update:", err)
			return exitConfig
		}
	case action == "restore":
		if img, err = store.FromRestore(); err != nil {
			fmt.Fprintln(stderr, "iwfcam-bridge fw restore:", err)
			return exitConfig
		}
	}

	conn, code := sc.openConn(ctx, stderr)
	if conn == nil {
		return code
	}
	defer conn.Close()

	if img.Path == "" { // official / fetch: ask the vendor service
		var done bool
		if img, done, code = fetchOfficial(ctx, conn, sc, &o, store, stdout, stderr); done {
			return code
		}
	}
	if action == "fetch" {
		fmt.Fprintf(stdout, "saved: %s\nrestore image: %s\n", img.Path, store.RestorePath())
		return exitOK
	}

	// The warning is printed on EVERY flash, with --yes too; only the question
	// is skipped by --yes.
	printFlashWarning(stdout, img)
	if !yes && !askConfirm(stdout) {
		fmt.Fprintln(stderr, "iwfcam-bridge "+name+": aborted, nothing sent")
		return exitRuntime
	}
	return flashImage(ctx, conn, name, img.Path, bind, serveFor, o.timeout, o.asJSON, stdout, stderr)
}

// fetchOfficial queries the vendor service and downloads + verifies the latest
// official image into the cache. done is true when the caller must return code
// (an error, or "nothing newer" which is a successful no-op).
func fetchOfficial(ctx context.Context, conn *protocol.Conn, sc *subcommand, o *fwOptions, store fwsource.Store, stdout, stderr io.Writer) (img fwsource.Image, done bool, code int) {
	client, err := o.client()
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge fw:", err)
		return img, true, exitConfig
	}
	in, err := readInstalled(ctx, conn, o.timeout, sc.common.protocolConfig())
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge fw:", err)
		return img, true, exitRuntime
	}
	p, err := o.queryParams(in)
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge fw:", err)
		return img, true, exitConfig
	}
	offer, err := client.QueryLatest(ctx, p)
	if err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge fw:", err)
		return img, true, exitRuntime
	}
	if offer == nil {
		fmt.Fprintf(stdout, "installed %s: the service has no newer official firmware, nothing to do\n", in.Version)
		return img, true, exitOK
	}
	fmt.Fprintf(stdout, "installed %s, latest official %s (%s)\n", in.Version, offer.Version(), offer.FileName)
	if img, err = store.FromOfficial(ctx, client, p, *offer); err != nil {
		fmt.Fprintln(stderr, "iwfcam-bridge fw:", err)
		return img, true, exitRuntime
	}
	return img, false, exitOK
}

// printFlashWarning announces what is about to be flashed and the real-hardware
// warning. It is shown unconditionally before every flash.
func printFlashWarning(stdout io.Writer, img fwsource.Image) {
	fmt.Fprintf(stdout, "About to flash %s image %s (%d bytes).\n", img.Source, img.Path, img.Size)
	fmt.Fprintln(stdout, "WARNING: flashing is unvalidated on real hardware; a bad image can brick the camera (UART recovery only). See docs/ota.md.")
}

// askConfirm asks the user to type "yes". Anything else, including end of
// input, is a refusal.
func askConfirm(stdout io.Writer) bool {
	fmt.Fprint(stdout, "Type \"yes\" to continue: ")
	line, _ := bufio.NewReader(confirmInput).ReadString('\n')
	fmt.Fprintln(stdout)
	return strings.TrimSpace(line) == "yes"
}
