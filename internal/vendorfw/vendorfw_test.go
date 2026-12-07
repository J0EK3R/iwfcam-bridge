// Tests of the vendor update client against a MOCK httptest server: the real
// update service is never contacted. They cover the model string -> query
// parameter derivation, the query answers (200 offer, 204 none), the dotted-IP
// Host header and the download with RBL verification (accept and reject).
package vendorfw

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"iwfcam-bridge/internal/fakecam"
)

// TestParseModel checks the derivation for the sample model string and the
// other documented branches.
func TestParseModel(t *testing.T) {
	cases := []struct {
		model string
		want  Params
	}{
		{"1.5.12 A BH&C", Params{99, "bk30w_unk_BH", 17107968}}, // 0x01050C00
		{"1.5.12 A BH&C,", Params{99, "bk30w_unk_BH", 17107968}},
		{"1.5.0 A BHXYZ", Params{99, "bk30w_unk_BHXYZ", 17104896}},
		{"1.5.12 A B9X", Params{101, "ipc_bk30w_b9", 17107968}},
		{"1.5.12.2", Params{100, "ipc_bk30w_comm", 17107970}},
		{"2.0 A VERYLONGTAGNAME", Params{99, "bk30w_unk_VERYLON", 0x02000000}},
	}
	for _, c := range cases {
		got, err := ParseModel(c.model)
		if err != nil || got != c.want {
			t.Errorf("ParseModel(%q) = %+v, %v; want %+v", c.model, got, err, c.want)
		}
	}
	if _, err := ParseModel("garbage"); err == nil {
		t.Error("model without a version must be rejected")
	}
}

// TestFormatVersion round-trips packed versions.
func TestFormatVersion(t *testing.T) {
	if got := FormatVersion(17107968); got != "1.5.12" {
		t.Errorf("got %q", got)
	}
	if got := FormatVersion(17107970); got != "1.5.12.2" {
		t.Errorf("got %q", got)
	}
}

// mock is a fake update service that records the requests it receives.
type mock struct {
	mu       sync.Mutex
	hosts    []string
	agents   []string
	langs    []string
	queries  []string
	offer    bool   // answer 200 (true) or 204
	image    []byte // body of the download
	dlStatus int    // download status, 0 = 200
}

// handler implements the two endpoints.
func (m *mock) handler(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.hosts = append(m.hosts, r.Host)
	m.agents = append(m.agents, r.UserAgent())
	m.langs = append(m.langs, r.Header.Get("Accept-Language"))
	m.queries = append(m.queries, r.URL.Path+"?"+r.URL.RawQuery)
	m.mu.Unlock()
	switch r.URL.Path {
	case "/upk/queryUpgrade":
		if !m.offer {
			fmt.Fprint(w, `{"statusCode":204,"data":{"Id":1}}`)
			return
		}
		fmt.Fprint(w, `{"statusCode":200,"data":{"Id":4242,"UpkVerCode":17107968,"FileOriginName":"../evil/FW-1-5-12.bin","UpkMemo":"notes","ReleaseTime":"2024-08-24T00:00:00+08:00"}}`)
	case "/upk/download":
		if m.dlStatus != 0 {
			w.WriteHeader(m.dlStatus)
			return
		}
		_, _ = w.Write(m.image)
	default:
		http.NotFound(w, r)
	}
}

// newMock starts the mock and a client for it.
func newMock(t *testing.T, m *mock) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(m.handler))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var sampleParams = Params{UPKType: 99, TypeString: "bk30w_unk_BH", CurrVer: 17104896}

// TestQueryOffer checks the 200 parsing, the exact request and the Host header.
func TestQueryOffer(t *testing.T) {
	m := &mock{offer: true}
	c := newMock(t, m)
	o, err := c.QueryLatest(context.Background(), sampleParams)
	if err != nil || o == nil {
		t.Fatalf("offer %+v err %v", o, err)
	}
	if o.ID != 4242 || o.Version() != "1.5.12" || o.Memo != "notes" || !strings.HasPrefix(o.ReleaseTime, "2024-08-24") {
		t.Errorf("offer %+v", o)
	}
	want := "/upk/queryUpgrade?CurrVer=17104896&UPKType=99&UPKTypeString=bk30w_unk_BH&lng=en"
	if m.queries[0] != want {
		t.Errorf("query %q, want %q", m.queries[0], want)
	}
	// The Host header is the bare IP of the server address: no port, and never
	// a hostname (a hostname triggers the filing block of the real service).
	if m.hosts[0] != "127.0.0.1" {
		t.Errorf("Host header %q, want the dotted IP without port", m.hosts[0])
	}
	if m.agents[0] != "iWFCam App" {
		t.Errorf("User-Agent %q", m.agents[0])
	}
	if m.langs[0] != "en" {
		t.Errorf("Accept-Language %q", m.langs[0])
	}
}

// TestQueryNoUpdate checks the 204 answer maps to (nil, nil).
func TestQueryNoUpdate(t *testing.T) {
	c := newMock(t, &mock{})
	o, err := c.QueryLatest(context.Background(), sampleParams)
	if o != nil || err != nil {
		t.Errorf("offer %+v err %v", o, err)
	}
}

// TestDownload checks the request, the sanitised file name and the accept path.
func TestDownload(t *testing.T) {
	m := &mock{offer: true, image: fakecam.BuildTestRBL([]byte("synthetic stock image"))}
	c := newMock(t, m)
	o, _ := c.QueryLatest(context.Background(), sampleParams)
	dir := t.TempDir()
	path, err := c.Download(context.Background(), sampleParams, *o, dir)
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(dir, "FW-1-5-12.bin") { // "../evil/" stripped
		t.Errorf("path %q", path)
	}
	got, _ := os.ReadFile(path)
	if string(got) != string(m.image) {
		t.Error("stored image differs from the download")
	}
	last := m.queries[len(m.queries)-1]
	if last != "/upk/download?CurrVer=17104896&UPKType=99&UPKTypeString=bk30w_unk_BH&id=4242" {
		t.Errorf("download request %q", last)
	}
}

// TestDownloadRejects checks that a corrupt image or a failed HTTP status
// leaves nothing in the cache directory.
func TestDownloadRejects(t *testing.T) {
	bad := fakecam.BuildTestRBL([]byte("synthetic stock image"))
	bad[len(bad)-1] ^= 0xff // body CRC no longer matches
	for name, m := range map[string]*mock{
		"corrupt body": {offer: true, image: bad},
		"truncated":    {offer: true, image: bad[:50]},
		"http error":   {offer: true, dlStatus: http.StatusForbidden},
	} {
		c := newMock(t, m)
		o, _ := c.QueryLatest(context.Background(), sampleParams)
		dir := t.TempDir()
		if _, err := c.Download(context.Background(), sampleParams, *o, dir); err == nil {
			t.Errorf("%s: download was accepted", name)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("%s: %d files left behind", name, len(entries))
		}
	}
}

// TestQueryB9AndCommonPaths checks the request of the B9 family and of a model
// string without a tag (UPKType 101 / ipc_bk30w_b9 and 100 / ipc_bk30w_comm).
func TestQueryB9AndCommonPaths(t *testing.T) {
	m := &mock{}
	c := newMock(t, m)
	for model, want := range map[string]string{
		"1.5.12 A B9X": "/upk/queryUpgrade?CurrVer=17107968&UPKType=101&UPKTypeString=ipc_bk30w_b9&lng=en",
		"1.5.12":       "/upk/queryUpgrade?CurrVer=17107968&UPKType=100&UPKTypeString=ipc_bk30w_comm&lng=en",
	} {
		p, err := ParseModel(model)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.QueryLatest(context.Background(), p); err != nil {
			t.Fatal(err)
		}
		if got := m.queries[len(m.queries)-1]; got != want {
			t.Errorf("%s: request %q, want %q", model, got, want)
		}
	}
}

// TestDownloadLargerThanSimulationLimit checks a genuine-sized image above the
// simulator's 2 MiB stand-in partition limit is not rejected by the client.
func TestDownloadLargerThanSimulationLimit(t *testing.T) {
	raw := make([]byte, 3<<20) // incompressible-ish: a simple LCG stream
	x := uint32(1)
	for i := range raw {
		x = x*1664525 + 1013904223
		raw[i] = byte(x >> 24)
	}
	m := &mock{offer: true, image: fakecam.BuildTestRBL(raw)}
	c := newMock(t, m)
	o, _ := c.QueryLatest(context.Background(), sampleParams)
	if _, err := c.Download(context.Background(), sampleParams, *o, t.TempDir()); err != nil {
		t.Errorf("large image rejected: %v", err)
	}
}
