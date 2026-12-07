// Package fwsource turns the three ways of obtaining a firmware image into one
// thing: a verified local .bin file. The flash path (serve it with
// internal/ota, then send protocol.OTATrigger) is the same for all of them:
//
//   - FromFile: an image the user supplies (for example a self-built one);
//   - FromOfficial: the latest official image, downloaded from the vendor's
//     update service into the local cache directory (internal/vendorfw);
//   - FromRestore: the saved stock "restore" image in the cache directory.
//
// Every image is verified with the camera's RBL checks (internal/rbl) before it
// is returned, so nothing unverified is ever offered for flashing. Images live
// in the cache directory of the user's own host and never in the repository.
package fwsource

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"iwfcam-bridge/internal/rbl"
	"iwfcam-bridge/internal/vendorfw"
)

// restoreName is the file name of the saved stock image inside the cache dir.
const restoreName = "restore-stock.bin"

// stockDir is the sub directory of the cache dir that holds downloaded images.
const stockDir = "stock"

// ErrNoRestoreImage is returned by FromRestore when nothing was saved yet.
var ErrNoRestoreImage = errors.New("no saved restore image (run \"fw fetch\" or \"fw update --official\" first)")

// Image is a verified firmware image on local disk.
type Image struct {
	Path   string // file to serve
	Source string // "file", "official" or "restore" (for messages)
	Size   int64  // size in bytes
}

// Store is the local firmware cache. The zero Dir is invalid.
type Store struct {
	Dir string // cache directory (outside any repository)
}

// DefaultDir returns the default cache directory: <user cache dir>/iwfcam-bridge/firmware.
func DefaultDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("no user cache directory (use --cache-dir): %w", err)
	}
	return filepath.Join(base, "iwfcam-bridge", "firmware"), nil
}

// RestorePath is where the saved stock image lives.
func (s Store) RestorePath() string { return filepath.Join(s.Dir, restoreName) }

// load reads path, verifies it and wraps it as an Image.
func load(path, source string) (Image, error) {
	img, err := os.ReadFile(path)
	if err != nil {
		return Image{}, fmt.Errorf("firmware image: %w", err)
	}
	if err := rbl.Verify(img, 0); err != nil {
		return Image{}, fmt.Errorf("firmware image %s rejected: %w", path, err)
	}
	return Image{Path: path, Source: source, Size: int64(len(img))}, nil
}

// FromFile verifies a user-supplied image.
func FromFile(path string) (Image, error) { return load(path, "file") }

// FromRestore returns the saved restore image (verified again, so a damaged
// cache file is caught before flashing).
func (s Store) FromRestore() (Image, error) {
	img, err := load(s.RestorePath(), "restore")
	if errors.Is(err, os.ErrNotExist) {
		return Image{}, ErrNoRestoreImage
	}
	return img, err
}

// FromOfficial downloads the image of offer (queried with p) into the stock
// directory of the cache, verifies it and saves a copy as the restore image
// (the official image is by definition a valid stock image).
func (s Store) FromOfficial(ctx context.Context, c *vendorfw.Client, p vendorfw.Params, offer vendorfw.Offer) (Image, error) {
	path, err := c.Download(ctx, p, offer, filepath.Join(s.Dir, stockDir))
	if err != nil {
		return Image{}, err
	}
	img, err := load(path, "official")
	if err != nil {
		return Image{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Image{}, err
	}
	// Atomic (temp file + rename): a crash must never leave a half-written
	// restore image behind.
	if _, err := vendorfw.WriteFileAtomic(s.Dir, restoreName, data); err != nil {
		return Image{}, fmt.Errorf("saving the restore image: %w", err)
	}
	return img, nil
}
