package protocol

import "encoding/hex"

// hexOf returns the lower-case hex string of b (test helper).
func hexOf(b []byte) string { return hex.EncodeToString(b) }
