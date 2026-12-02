// This file decodes the camera's IMA-ADPCM audio blocks.
package media

import (
	"encoding/binary"
	"errors"
)

// Block geometry: 4-byte header (int16 LE predictor, u8 step index, u8
// reserved) followed by 512 bytes with two 4-bit codes each.
const (
	ADPCMBlockLen   = 516
	ADPCMBlockCodes = 1024 // 512 bytes * 2 nibbles
	// ADPCMBlockSamples is the number of PCM samples per block: the header
	// predictor itself plus one sample per code.
	ADPCMBlockSamples = ADPCMBlockCodes + 1
)

// ErrADPCMBlockLen is returned for blocks of the wrong size.
var ErrADPCMBlockLen = errors.New("adpcm block must be 516 bytes")

// Standard IMA ADPCM step size and index adjustment tables.
var imaStepTable = [89]int32{
	7, 8, 9, 10, 11, 12, 13, 14, 16, 17, 19, 21, 23, 25, 28, 31, 34, 37, 41, 45,
	50, 55, 60, 66, 73, 80, 88, 97, 107, 118, 130, 143, 157, 173, 190, 209, 230,
	253, 279, 307, 337, 371, 408, 449, 494, 544, 598, 658, 724, 796, 876, 963,
	1060, 1166, 1282, 1411, 1552, 1707, 1878, 2066, 2272, 2499, 2749, 3024, 3327,
	3660, 4026, 4428, 4871, 5358, 5894, 6484, 7132, 7845, 8630, 9493, 10442,
	11487, 12635, 13899, 15289, 16818, 18500, 20350, 22385, 24623, 27086, 29794,
	32767,
}

var imaIndexTable = [8]int32{-1, -1, -1, -1, 2, 4, 6, 8}

// DecodeADPCMBlock decodes one 516-byte block to 1025 PCM samples. Every block
// is self-contained: decoding starts from the predictor and step index in the
// block header. The low nibble of each byte is the first code.
func DecodeADPCMBlock(blk []byte) ([]int16, error) {
	if len(blk) != ADPCMBlockLen {
		return nil, ErrADPCMBlockLen
	}
	pred := int32(int16(binary.LittleEndian.Uint16(blk)))
	index := min(int32(blk[2]), 88) // a corrupt header must not index out of range
	out := make([]int16, 0, ADPCMBlockSamples)
	out = append(out, int16(pred))
	for _, b := range blk[4:] {
		for _, code := range [2]byte{b & 0x0F, b >> 4} { // low nibble first
			pred, index = imaStep(pred, index, code)
			out = append(out, int16(pred))
		}
	}
	return out, nil
}

// imaStep advances the IMA decoder by one 4-bit code and returns the new
// predictor and step index.
func imaStep(pred, index int32, code byte) (int32, int32) {
	step := imaStepTable[index]
	diff := step >> 3
	if code&1 != 0 {
		diff += step >> 2
	}
	if code&2 != 0 {
		diff += step >> 1
	}
	if code&4 != 0 {
		diff += step
	}
	if code&8 != 0 { // sign bit
		pred -= diff
	} else {
		pred += diff
	}
	pred = max(-32768, min(32767, pred))
	index = max(0, min(88, index+imaIndexTable[code&7]))
	return pred, index
}
