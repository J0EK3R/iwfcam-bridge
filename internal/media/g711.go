// This file converts 16-bit PCM to G.711 mu-law (PCMU), the audio format of
// the RTSP output.
package media

const (
	muLawBias = 0x84  // standard G.711 bias
	muLawClip = 32635 // largest magnitude before the bias is added
)

// LinearToMuLaw encodes one sample with the standard G.711 mu-law algorithm.
func LinearToMuLaw(s int16) byte {
	v := int32(s)
	var sign byte
	if v < 0 {
		v = -v
		sign = 0x80
	}
	v = min(v, muLawClip) + muLawBias
	// exponent = position of the highest set bit above bit 7 (0..7)
	exp := byte(7)
	for mask := int32(0x4000); v&mask == 0 && exp > 0; mask >>= 1 {
		exp--
	}
	mantissa := byte(v>>(exp+3)) & 0x0F
	return ^(sign | exp<<4 | mantissa) // mu-law bytes are transmitted inverted
}

// PCMToMuLaw encodes a slice of samples.
func PCMToMuLaw(pcm []int16) []byte {
	out := make([]byte, len(pcm))
	for i, s := range pcm {
		out[i] = LinearToMuLaw(s)
	}
	return out
}
