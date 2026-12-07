// This file derives the update-query parameters (UPKType, UPKTypeString,
// CurrVer) from the model string the camera reports on its device info
// service (UDP 17900), e.g. "1.5.12 A BH&C". The derivation follows the
// documented behaviour of the vendor's own client (task 080 firmware-analysis
// notes, reproduced by the helper script upk_query.py):
//
//   - the text before the first ',' is the model string "<version> <words...>";
//   - the part before the first space is the dotted version a.b.c[.d], packed
//     as a<<24 | b<<16 | c<<8 | d (CurrVer);
//   - the LAST word of the rest, cut to 7 characters, is the model tag;
//   - a tag starting with "B9" selects UPKType 101 / "ipc_bk30w_b9", any other
//     tag UPKType 99 / "bk30w_unk_<tag>";
//   - a model string without a space selects UPKType 100 / "ipc_bk30w_comm".
package vendorfw

import (
	"errors"
	"fmt"
	"strings"
)

// Params are the identifiers the update server keys its answer on. They are
// derived from the model string only; no camera UID, MAC or other device
// identifier is part of them.
type Params struct {
	UPKType    int    // numeric model family
	TypeString string // model family string, e.g. "bk30w_unk_BH"
	CurrVer    uint32 // installed version, packed a<<24|b<<16|c<<8|d
}

// ErrBadModel is returned when the model string carries no usable version.
var ErrBadModel = errors.New("model string has no parsable version")

// maxModelLen mirrors the vendor client's 60 character limit on the model
// string head.
const maxModelLen = 60

// maxTagLen is the number of characters of the model tag that are used.
const maxTagLen = 7

// ParseModel derives the query parameters from a model string such as
// "1.5.12 A BH&C" (a trailing ",..." part is ignored).
//
// The tag "BH&C" contains a '&'. The vendor client puts it into the query
// string unescaped, so the server sees the tag only up to the '&' (it reads
// "bk30w_unk_BH"); an escaped '&' is answered differently (no offer). The tag
// is therefore cut at the first '&' here, which produces the identical request
// without relying on the server splitting a malformed query string.
func ParseModel(model string) (Params, error) {
	head, _, _ := strings.Cut(model, ",")
	if len(head) > maxModelLen {
		head = head[:maxModelLen]
	}
	head = strings.TrimSpace(head)

	verText, rest, hasSpace := strings.Cut(head, " ")
	ver, err := ParseVersion(verText)
	if err != nil {
		return Params{}, err
	}
	if !hasSpace {
		return Params{UPKType: 100, TypeString: "ipc_bk30w_comm", CurrVer: ver}, nil
	}

	words := strings.Split(strings.TrimSpace(rest), " ")
	tag := words[len(words)-1]
	if len(tag) > maxTagLen {
		tag = tag[:maxTagLen]
	}
	if strings.HasPrefix(tag, "B9") {
		return Params{UPKType: 0x65, TypeString: "ipc_bk30w_b9", CurrVer: ver}, nil
	}
	tag, _, _ = strings.Cut(tag, "&") // see the doc comment
	return Params{UPKType: 99, TypeString: "bk30w_unk_" + tag, CurrVer: ver}, nil
}

// ParseVersion packs a dotted version "a.b.c[.d]" (each part 0..255, missing
// parts 0) into a<<24 | b<<16 | c<<8 | d. Parts may carry trailing non-digits,
// which are ignored, like the vendor client does.
func ParseVersion(s string) (uint32, error) {
	var v uint32
	n := 0
	for i, part := range strings.Split(s, ".") {
		if i >= 4 {
			break
		}
		digits := part
		for j, ch := range part {
			if ch < '0' || ch > '9' {
				digits = part[:j]
				break
			}
		}
		if digits == "" {
			break
		}
		var num int
		if _, err := fmt.Sscanf(digits, "%d", &num); err != nil || num > 255 {
			break
		}
		v |= uint32(num) << (24 - 8*uint(i))
		n++
	}
	if n == 0 {
		return 0, fmt.Errorf("%w: %q", ErrBadModel, s)
	}
	return v, nil
}

// FormatVersion renders a packed version as dotted text without a trailing
// zero fourth part: 0x01050C00 -> "1.5.12", 0x01050C02 -> "1.5.12.2".
func FormatVersion(v uint32) string {
	a, b, c, d := v>>24, (v>>16)&0xff, (v>>8)&0xff, v&0xff
	if d == 0 {
		return fmt.Sprintf("%d.%d.%d", a, b, c)
	}
	return fmt.Sprintf("%d.%d.%d.%d", a, b, c, d)
}
