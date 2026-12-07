// Package vendorfw is a small client of the vendor's firmware update service:
// it asks which official firmware is the latest one for the installed version
// and downloads it, so the bridge can show "installed vs latest official" and
// install or restore stock firmware (docs/firmware-update.md).
//
// IMPORTANT LIMITATION: the service answers with the SINGLE latest upgrade for
// the CurrVer it is asked about. It has no "list all versions" endpoint, so
// this package can only ever report the latest official firmware; there is
// deliberately no version enumerator or history probing.
//
// Nothing here talks to a camera. Downloaded images are verified with the same
// RBL checks the camera applies (internal/rbl) before they are returned, and
// no firmware is embedded in or shipped with this repository.
package vendorfw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"iwfcam-bridge/internal/rbl"
)

// DefaultBaseURL is the update server: a dotted IP and port 808. The server
// sits behind a front end that answers a hostname Host header with a 403
// filing block, so the Host header MUST be the dotted IP (see hostHeader).
const DefaultBaseURL = "http://47.105.85.47:808"

// userAgent is the User-Agent the update service is queried with.
const userAgent = "iWFCam App"

// maxResponseBytes bounds the query answer (a small JSON document).
const maxResponseBytes = 1 << 20

// maxImageBytes is a generous memory-safety cap for a download (64 MiB), NOT a
// partition-size check: the real partition size is unknown, so no simulation
// stand-in limit gates real images here (rbl.Verify is called with 0) and the
// camera does its own size check at flash time. The cap only stops a broken
// or hostile server from making the bridge read an unbounded body.
const maxImageBytes = 64 * 1024 * 1024

// Offer is the latest official upgrade the server offers for a CurrVer.
type Offer struct {
	ID          int64  // server-side record id, needed for the download
	VerCode     uint32 // packed version of the offered firmware (UpkVerCode)
	FileName    string // original file name of the image (FileOriginName)
	Memo        string // release note (UpkMemo)
	ReleaseTime string // release time as sent by the server
}

// Version returns the offered version as dotted text, e.g. "1.5.12".
func (o Offer) Version() string { return FormatVersion(o.VerCode) }

// Client queries the update service. The zero value is not usable; use New.
type Client struct {
	baseURL *url.URL
	http    *http.Client
	lng     string
}

// New creates a client for the service at baseURL (use DefaultBaseURL; tests
// pass a local mock). hc may be nil for a client with a sane timeout.
func New(baseURL string, hc *http.Client) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid update server URL %q", baseURL)
	}
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	return &Client{baseURL: u, http: hc, lng: "en"}, nil
}

// hostHeader is the Host header value: the host part of the server address
// WITHOUT the port. For the default server this is the dotted IP, which is
// what the service requires (a hostname there triggers the 403 block).
func (c *Client) hostHeader() string { return c.baseURL.Hostname() }

// get performs one GET of path with the query values q and the fixed header
// set of the vendor client.
func (c *Client) get(ctx context.Context, path string, q url.Values) (*http.Response, error) {
	u := *c.baseURL
	u.Path = path
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Host = c.hostHeader()
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Language", c.lng)
	return c.http.Do(req)
}

// queryBase builds the query values shared by the query and download calls.
func (c *Client) queryBase(p Params) url.Values {
	return url.Values{
		"UPKType":       {strconv.Itoa(p.UPKType)},
		"UPKTypeString": {p.TypeString},
		"CurrVer":       {strconv.FormatUint(uint64(p.CurrVer), 10)},
	}
}

// queryReply is the JSON answer of queryUpgrade (only the fields used).
type queryReply struct {
	StatusCode int `json:"statusCode"`
	Data       struct {
		ID             int64  `json:"Id"`
		UpkVerCode     uint32 `json:"UpkVerCode"`
		FileOriginName string `json:"FileOriginName"`
		UpkMemo        string `json:"UpkMemo"`
		ReleaseTime    string `json:"ReleaseTime"`
	} `json:"data"`
}

// QueryLatest asks the server for the latest official upgrade newer than
// p.CurrVer. It returns (nil, nil) when the server has no update for it
// (statusCode 204). Because the service has no listing endpoint, this is the
// only information available: "the latest official firmware", not a history.
func (c *Client) QueryLatest(ctx context.Context, p Params) (*Offer, error) {
	q := c.queryBase(p)
	q.Set("lng", c.lng)
	resp, err := c.get(ctx, "/upk/queryUpgrade", q)
	if err != nil {
		return nil, fmt.Errorf("update query: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("update query: HTTP status %d", resp.StatusCode)
	}
	var r queryReply
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&r); err != nil {
		return nil, fmt.Errorf("update query: bad answer: %w", err)
	}
	switch r.StatusCode {
	case 204:
		return nil, nil
	case 200:
		if r.Data.ID == 0 || r.Data.FileOriginName == "" {
			return nil, errors.New("update query: offer without id or file name")
		}
		return &Offer{
			ID: r.Data.ID, VerCode: r.Data.UpkVerCode, FileName: r.Data.FileOriginName,
			Memo: r.Data.UpkMemo, ReleaseTime: r.Data.ReleaseTime,
		}, nil
	}
	return nil, fmt.Errorf("update query: unexpected statusCode %d", r.StatusCode)
}

// Download fetches the image of offer into dir, verifies it with the RBL
// checks of the camera (internal/rbl) and only then makes it visible under its
// final name. It returns the path of the verified image. A rejected image is
// never left on disk. p must be the same Params the offer was queried with.
func (c *Client) Download(ctx context.Context, p Params, offer Offer, dir string) (string, error) {
	q := c.queryBase(p)
	q.Set("id", strconv.FormatInt(offer.ID, 10))
	resp, err := c.get(ctx, "/upk/download", q)
	if err != nil {
		return "", fmt.Errorf("firmware download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("firmware download: HTTP status %d", resp.StatusCode)
	}
	img, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
	if err != nil {
		return "", fmt.Errorf("firmware download: %w", err)
	}
	if len(img) > maxImageBytes {
		return "", errors.New("firmware download: image larger than the safety cap")
	}
	if err := rbl.Verify(img, 0); err != nil {
		return "", fmt.Errorf("downloaded image rejected: %w", err)
	}
	return WriteFileAtomic(dir, safeName(offer.FileName), img)
}

// safeName reduces a server-supplied file name to a plain, harmless base name
// (no directories, no leading dot), falling back to a fixed name.
func safeName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, `\`, "/"))
	name = strings.TrimLeft(name, ".")
	if name == "" || name == "/" || name == string(filepath.Separator) {
		return "stock.bin"
	}
	return name
}

// WriteFileAtomic stores img as dir/name (mode 0600) via a temporary file and
// an atomic rename, so a half-written image never appears under its final name.
func WriteFileAtomic(dir, name string, img []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if _, err := tmp.Write(img); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return "", err
	}
	final := filepath.Join(dir, name)
	return final, os.Rename(tmp.Name(), final)
}
