package media

import "testing"

// muLawToLinear is the reference G.711 mu-law decoder used to check the encoder.
func muLawToLinear(b byte) int16 {
	b = ^b
	exp := (b >> 4) & 7
	mant := int32(b & 0x0F)
	v := (((mant << 3) + muLawBias) << exp) - muLawBias
	if b&0x80 != 0 {
		return int16(-v)
	}
	return int16(v)
}

// TestMuLawKnownValues checks values from the G.711 table.
func TestMuLawKnownValues(t *testing.T) {
	tests := []struct {
		in   int16
		want byte
	}{
		{0, 0xFF}, {1000, 0xCE}, {-1000, 0x4E}, {32767, 0x80}, {-32768, 0x00}, {-1, 0x7F}, {8, 0xFE},
	}
	for _, tc := range tests {
		if got := LinearToMuLaw(tc.in); got != tc.want {
			t.Errorf("LinearToMuLaw(%d) = %#x, want %#x", tc.in, got, tc.want)
		}
	}
}

// TestMuLawRoundTrip checks the quantisation error stays within the mu-law step size.
func TestMuLawRoundTrip(t *testing.T) {
	for s := -32768; s <= 32767; s += 7 {
		back := int32(muLawToLinear(LinearToMuLaw(int16(s))))
		tol := int32(1024) // largest segment step is 1024 (>= 8k magnitude)
		if int32(s) > -64 && int32(s) < 64 {
			tol = 8
		}
		if d := back - int32(s); d > tol || d < -tol {
			t.Fatalf("sample %d came back as %d", s, back)
		}
	}
}
