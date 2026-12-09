// Tests of the control-over-reliable reassembler.
package protocol

import (
	"encoding/binary"
	"testing"
	"time"
)

// reliableTestFrame builds a type 3 frame: channel, message id | index << 16, the fragment's own
// length, the fragment count and the total payload length (the frame layout of reliable.go).
func reliableTestFrame(channel, msg, index, count, total uint32, data []byte) []byte {
	b := []byte{}
	for _, v := range []uint32{channel, reliableSubtype, msg | index<<16, uint32(len(data)), count, 0, total} {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	return buildRecord(RecordMedia, append(b, data...))
}

func TestReliableSingleFrameGolden(t *testing.T) {
	r := newReliableReasm()
	rec := mustHex(t, vecListFrameSingle)
	if !isReliableControl(rec) || reliableAckID(rec) != 1 {
		t.Fatalf("frame classification: %v %d", isReliableControl(rec), reliableAckID(rec))
	}
	dg := r.Add(rec, t0)
	cr, ok := parseControlDatagram(dg)
	if dg == nil || !ok || cr.Class != classSD || cr.Sub != subSDList || cr.Type != RecordControlResponse || len(cr.Payload) != 668 {
		t.Fatalf("datagram %v %+v", ok, cr)
	}
	files, _, _ := ParseSDFiles(cr.Payload)
	if len(files) != 6 {
		t.Errorf("files %d", len(files))
	}
	// A duplicate of the finished message id is ignored.
	if r.Add(rec, t0) != nil {
		t.Error("duplicate delivered twice")
	}
}

func TestReliableTwoFragmentsAnyOrder(t *testing.T) {
	a, b := mustHex(t, vecListFrameA), mustHex(t, vecListFrameB)
	for name, order := range map[string][][]byte{"in order": {a, b}, "reversed": {b, a}, "dup": {a, a, b, b}} {
		r := newReliableReasm()
		var got [][]byte
		for _, f := range order {
			if dg := r.Add(f, t0); dg != nil {
				got = append(got, dg)
			}
		}
		if len(got) != 1 {
			t.Fatalf("%s: %d datagrams", name, len(got))
		}
		cr, _ := parseControlDatagram(got[0])
		if len(cr.Payload) != 668 || cr.Sub != subSDList {
			t.Errorf("%s: payload %d", name, len(cr.Payload))
		}
	}
}

// TestReliableFragmentLengthIsNotTheTotal is the regression test of the "only 9 entries" bug: the
// length of a fragment is not the length of the datagram. A 21 entry list is 3 fragments (the
// first holds exactly 9 entries); the datagram is complete only when all of them are there.
func TestReliableFragmentLengthIsNotTheTotal(t *testing.T) {
	frames := [][]byte{mustHex(t, vecList21Frame0), mustHex(t, vecList21Frame1), mustHex(t, vecList21Frame2)}
	for name, order := range map[string][]int{"in order": {0, 1, 2}, "reversed": {2, 1, 0}, "shuffled": {1, 0, 2}, "repeats": {0, 0, 1, 1, 2, 2, 0}} {
		r := newReliableReasm()
		var got [][]byte
		for pos, i := range order {
			if dg := r.Add(frames[i], t0); dg != nil {
				got = append(got, dg)
			}
			if pos == 0 && i == 0 && len(got) > 0 {
				t.Fatalf("%s: the datagram was delivered after the first fragment", name)
			}
		}
		if len(got) != 1 {
			t.Fatalf("%s: %d datagrams", name, len(got))
		}
		cr, _ := parseControlDatagram(got[0])
		files, declared, err := ParseSDFiles(cr.Payload)
		if err != nil || declared != 21 || len(files) != 21 {
			t.Errorf("%s: %v declared %d files %d", name, err, declared, len(files))
		}
	}
	r := newReliableReasm()
	if r.Add(frames[0], t0) != nil || r.Add(frames[1], t0) != nil {
		t.Error("an incomplete datagram was delivered")
	}
}

// TestReliableIgnoresTheStreamChannel: the playback stream has the same subtype on channel 2.
func TestReliableIgnoresTheStreamChannel(t *testing.T) {
	r := newReliableReasm()
	rec := mustHex(t, vecStreamFrameChannel2)
	if !isReliableControl(rec) {
		t.Fatal("the stream frame must still be classified (it is acknowledged)")
	}
	if r.Add(rec, t0) != nil || len(r.pending) != 0 {
		t.Error("a stream frame was taken for a control reply")
	}
}

func TestReliableMissingFragmentThenResendWithNewID(t *testing.T) {
	r := newReliableReasm()
	if r.Add(mustHex(t, vecListFrameA), t0) != nil {
		t.Fatal("incomplete message delivered")
	}
	// The camera re-sends with a new message id; the old partial one expires.
	if r.Add(mustHex(t, vecListFrameSingle), t0.Add(time.Second)) == nil {
		t.Error("re-send not delivered")
	}
	later := t0.Add(reliableExpiry + time.Second)
	r.Add(reliableTestFrame(1, 99, 0, 2, 100, make([]byte, 10)), later)
	if len(r.pending) != 1 {
		t.Errorf("expired message kept: %d pending", len(r.pending))
	}
}

func TestReliableRejectsMalformed(t *testing.T) {
	r := newReliableReasm()
	ten := make([]byte, 10)
	for name, rec := range map[string][]byte{
		"oversize total":    reliableTestFrame(1, 1, 0, 1, maxReliableDatagram+1, ten),
		"zero total":        reliableTestFrame(1, 2, 0, 1, 0, ten),
		"zero fragment":     reliableTestFrame(1, 3, 0, 1, 10, nil),
		"zero count":        reliableTestFrame(1, 4, 0, 0, 10, ten),
		"index beyond":      reliableTestFrame(1, 5, 3, 2, 10, ten),
		"too many":          reliableTestFrame(1, 6, 0, reliableMaxFragments+1, 10, ten),
		"lengths mismatch":  reliableTestFrame(1, 7, 0, 1, 99, ten),
		"stream channel":    reliableTestFrame(2, 8, 0, 1, 10, ten),
		"truncated payload": append(reliableTestFrame(1, 9, 0, 1, 10, ten)[:40], make([]byte, 0)...),
		"not control":       mediaVideoStub(),
	} {
		if r.Add(rec, t0) != nil {
			t.Errorf("%s: delivered", name)
		}
	}
	if len(r.pending) != 0 {
		t.Errorf("malformed frames left %d pending messages", len(r.pending))
	}
}

// mediaVideoStub is a type 3 record whose subtype word is a video fragment.
func mediaVideoStub() []byte {
	return buildRecord(RecordMedia, make([]byte, 40))
}

func TestReliableInconsistentAnnouncementsAreIgnored(t *testing.T) {
	r := newReliableReasm()
	r.Add(reliableTestFrame(1, 7, 0, 2, 20, make([]byte, 10)), t0)
	if r.Add(reliableTestFrame(1, 7, 1, 2, 21, make([]byte, 11)), t0) != nil { // another total for the same id
		t.Error("inconsistent fragments completed a datagram")
	}
}

func TestReliablePendingIsBounded(t *testing.T) {
	r := newReliableReasm()
	for i := uint32(1); i <= 100; i++ {
		r.Add(reliableTestFrame(1, i, 0, 2, 1000, make([]byte, 20)), t0.Add(time.Duration(i)*time.Millisecond))
	}
	if len(r.pending) > reliableMaxPending {
		t.Errorf("%d pending messages", len(r.pending))
	}
}

func TestReliableDoneRingIsBounded(t *testing.T) {
	r := newReliableReasm()
	for i := uint32(1); i <= 200; i++ {
		r.Add(reliableTestFrame(1, i, 0, 1, 5, []byte{1, 2, 3, 4, 5}), t0)
	}
	if len(r.done) > reliableDoneKeep {
		t.Errorf("done ring %d", len(r.done))
	}
}

func FuzzReliableAdd(f *testing.F) {
	f.Add(mustHexF(vecListFrameA))
	f.Add(mustHexF(vecListFrameSingle))
	f.Fuzz(func(t *testing.T, rec []byte) {
		r := newReliableReasm()
		if dg := r.Add(rec, t0); dg != nil {
			parseControlDatagram(dg)
		}
	})
}

func mustHexF(s string) []byte {
	b := make([]byte, len(s)/2)
	for i := range b {
		var v byte
		for _, c := range []byte(s[2*i : 2*i+2]) {
			v <<= 4
			switch {
			case c >= 'a':
				v |= c - 'a' + 10
			default:
				v |= c - '0'
			}
		}
		b[i] = v
	}
	return b
}
