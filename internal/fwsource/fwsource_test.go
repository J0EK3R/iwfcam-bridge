// Tests of the firmware sources: own file, saved restore image and the
// official download (against a mock server; the real service is never contacted).
package fwsource

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"iwfcam-bridge/internal/fakecam"
	"iwfcam-bridge/internal/vendorfw"
)

// TestFromFile accepts a valid image and rejects a corrupt one.
func TestFromFile(t *testing.T) {
	dir := t.TempDir()
	good := fakecam.BuildTestRBL([]byte("own image"))
	gp := filepath.Join(dir, "good.bin")
	_ = os.WriteFile(gp, good, 0o600)
	if img, err := FromFile(gp); err != nil || img.Source != "file" || img.Size != int64(len(good)) {
		t.Errorf("good: %+v %v", img, err)
	}
	good[100] ^= 1
	bp := filepath.Join(dir, "bad.bin")
	_ = os.WriteFile(bp, good, 0o600)
	if _, err := FromFile(bp); err == nil {
		t.Error("corrupt image accepted")
	}
	if _, err := FromFile(filepath.Join(dir, "missing.bin")); err == nil {
		t.Error("missing image accepted")
	}
}

// TestOfficialThenRestore downloads an official image from a mock and checks it
// becomes the restore image; an empty store reports ErrNoRestoreImage.
func TestOfficialThenRestore(t *testing.T) {
	image := fakecam.BuildTestRBL([]byte("stock image"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/upk/queryUpgrade" {
			fmt.Fprint(w, `{"statusCode":200,"data":{"Id":7,"UpkVerCode":17107968,"FileOriginName":"stock.bin"}}`)
			return
		}
		_, _ = w.Write(image)
	}))
	defer srv.Close()
	c, _ := vendorfw.New(srv.URL, nil)
	s := Store{Dir: t.TempDir()}

	if _, err := s.FromRestore(); !errors.Is(err, ErrNoRestoreImage) {
		t.Fatalf("empty store: %v", err)
	}
	p := vendorfw.Params{UPKType: 99, TypeString: "bk30w_unk_BH", CurrVer: 1}
	offer, err := c.QueryLatest(context.Background(), p)
	if err != nil || offer == nil {
		t.Fatal(offer, err)
	}
	img, err := s.FromOfficial(context.Background(), c, p, *offer)
	if err != nil || img.Source != "official" {
		t.Fatalf("%+v %v", img, err)
	}
	rest, err := s.FromRestore()
	if err != nil || rest.Source != "restore" || rest.Size != img.Size {
		t.Fatalf("restore %+v %v", rest, err)
	}
}
