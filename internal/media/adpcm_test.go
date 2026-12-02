package media

import (
	"encoding/binary"
	"math"
	"testing"
)

// imaEncode is a tiny reference IMA encoder (test only): it produces a block
// in the camera layout from 1025 samples, using the shared step tables.
func imaEncode(samples []int16) []byte {
	blk := make([]byte, ADPCMBlockLen)
	pred := int32(samples[0])
	index := int32(0)
	binary.LittleEndian.PutUint16(blk, uint16(samples[0]))
	blk[2] = byte(index)
	for i := 1; i < len(samples); i++ {
		step := imaStepTable[index]
		diff := int32(samples[i]) - pred
		var code byte
		if diff < 0 {
			code, diff = 8, -diff
		}
		for bit, s := byte(4), step; bit > 0; bit, s = bit>>1, s>>1 {
			if diff >= s {
				code |= bit
				diff -= s
			}
		}
		pred, index = imaStep(pred, index, code) // track the decoder state
		n := i - 1
		if n%2 == 0 {
			blk[4+n/2] = code
		} else {
			blk[4+n/2] |= code << 4
		}
	}
	return blk
}

// TestADPCMRoundTrip encodes a sine wave and checks the decoded SNR.
func TestADPCMRoundTrip(t *testing.T) {
	in := make([]int16, ADPCMBlockSamples)
	for i := range in {
		in[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/AudioSampleRate))
	}
	out, err := DecodeADPCMBlock(imaEncode(in))
	if err != nil || len(out) != ADPCMBlockSamples {
		t.Fatalf("decode: %d samples, err %v", len(out), err)
	}
	var sig, noise float64
	for i := 100; i < len(in); i++ { // skip the step adaptation phase
		sig += float64(in[i]) * float64(in[i])
		d := float64(in[i]) - float64(out[i])
		noise += d * d
	}
	if snr := 10 * math.Log10(sig/noise); snr < 25 {
		t.Errorf("SNR = %.1f dB, want >= 25", snr)
	}
}

// TestADPCMKnownBlock decodes a hand computed block: predictor 100, index 0,
// first byte 0x21 = codes 1 then 2.
//
// code 1 at step 7: diff = 7>>3 + 7>>2 = 0 + 1 = 1 -> 101, index stays 0
// code 2 at step 7: diff = 0 + 7>>1 = 3 -> 104, index stays 0
// remaining zero codes add step>>3 = 0 each.
func TestADPCMKnownBlock(t *testing.T) {
	blk := make([]byte, ADPCMBlockLen)
	binary.LittleEndian.PutUint16(blk, 100)
	blk[4] = 0x21
	out, err := DecodeADPCMBlock(blk)
	if err != nil {
		t.Fatal(err)
	}
	if out[0] != 100 || out[1] != 101 || out[2] != 104 || out[3] != 104 {
		t.Errorf("samples = %v", out[:4])
	}
}

// TestADPCMBadInput checks length validation and header clamping.
func TestADPCMBadInput(t *testing.T) {
	if _, err := DecodeADPCMBlock(make([]byte, 515)); err != ErrADPCMBlockLen {
		t.Errorf("err = %v", err)
	}
	blk := make([]byte, ADPCMBlockLen)
	blk[2] = 255 // corrupt step index must not panic
	for i := 4; i < len(blk); i++ {
		blk[i] = 0x77
	}
	if _, err := DecodeADPCMBlock(blk); err != nil {
		t.Error(err)
	}
}
