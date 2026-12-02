package output

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

// testJPEG returns a synthetic gradient JPEG of the given size (multiples of 8).
func testJPEG(t testing.TB, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 4), G: uint8(y * 5), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCanonicalJPEGRemovesFillBytes(t *testing.T) {
	orig := testJPEG(t, 64, 48)
	// Insert fill bytes before the second marker (after the first segment).
	segLen := 2 + (int(orig[4])<<8 | int(orig[5]))
	padded := append([]byte{}, orig[:2+segLen]...)
	padded = append(padded, 0xFF, 0xFF, 0xFF)
	padded = append(padded, orig[2+segLen:]...)
	got, err := CanonicalJPEG(padded)
	if err != nil || !bytes.Equal(got, orig) {
		t.Errorf("fill bytes not removed: err %v, equal %v", err, bytes.Equal(got, orig))
	}
}

func TestCanonicalJPEGRejects(t *testing.T) {
	good := testJPEG(t, 64, 48)
	odd := testJPEG(t, 60, 50) // not a multiple of 8
	for name, in := range map[string][]byte{"nil": nil, "no soi": {1, 2, 3, 4, 5}, "truncated": good[:10], "odd size": odd} {
		if _, err := CanonicalJPEG(in); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
