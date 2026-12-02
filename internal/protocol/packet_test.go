package protocol

import (
	"bytes"
	"testing"
)

// TestSplitRecords checks that several records in one datagram are separated
// and that truncated or foreign data stops the iteration without a panic.
func TestSplitRecords(t *testing.T) {
	a := buildRecord(RecordControl, []byte{1, 2, 3})
	b := buildRecord(RecordMedia, bytes.Repeat([]byte{9}, 10))
	dg := append(append([]byte{}, a...), b...)

	recs := SplitRecords(dg)
	if len(recs) != 2 || recs[0].Type != RecordControl || recs[1].Type != RecordMedia {
		t.Fatalf("records = %+v", recs)
	}
	if !bytes.Equal(recs[1].Raw, b) {
		t.Errorf("second record differs")
	}

	// Truncated tail: only the complete first record is returned.
	if recs := SplitRecords(dg[:len(dg)-1]); len(recs) != 1 {
		t.Errorf("truncated datagram gave %d records, want 1", len(recs))
	}
	// Foreign magic, short data and empty input never panic.
	for _, bad := range [][]byte{nil, {1, 2}, []byte("1TEG\x0b\x00\x0c\x00"), []byte("2TEG\x03\x00\xff\xff")} {
		if recs := SplitRecords(bad); len(recs) != 0 {
			t.Errorf("SplitRecords(%x) = %d records, want 0", bad, len(recs))
		}
	}
}

// FuzzSplitRecords makes sure arbitrary input never panics.
func FuzzSplitRecords(f *testing.F) {
	f.Add(buildRecord(RecordMedia, []byte{1, 2, 3}))
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, r := range SplitRecords(data) {
			_, _ = ParseMedia(r.Raw) // must not panic either
		}
	})
}
