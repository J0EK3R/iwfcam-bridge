// Tests of the control-over-reliable reassembler.
package protocol

import (
	"encoding/binary"
	"testing"
	"time"
)

// reliableTestFrame builds a type 3 frame record; mutate lets a test alter the bytes.
func reliableTestFrame(pktid, dglen, flag, off uint32, data []byte, prefix bool) []byte {
	b := []byte{}
	for _, v := range []uint32{2, reliableSubtype, pktid, dglen, flag, off} {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	if prefix {
		b = binary.LittleEndian.AppendUint32(b, dglen)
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
	// A duplicate of the finished packet id is ignored.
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

func TestReliableMissingFragmentThenResendWithNewID(t *testing.T) {
	r := newReliableReasm()
	if r.Add(mustHex(t, vecListFrameA), t0) != nil {
		t.Fatal("incomplete packet delivered")
	}
	// The camera re-sends with a new packet id; the old partial one expires.
	if r.Add(mustHex(t, vecListFrameSingle), t0.Add(time.Second)) == nil {
		t.Error("re-send not delivered")
	}
	later := t0.Add(reliableExpiry + time.Second)
	r.Add(reliableTestFrame(99, 100, 0, 0, make([]byte, 10), true), later)
	if len(r.pending) != 1 {
		t.Errorf("expired packet kept: %d pending", len(r.pending))
	}
}

func TestReliableRejectsMalformed(t *testing.T) {
	r := newReliableReasm()
	for name, rec := range map[string][]byte{
		"oversize announce": reliableTestFrame(1, maxReliableDatagram+1, 1, 0, make([]byte, 8), true),
		"zero length":       reliableTestFrame(2, 0, 1, 0, make([]byte, 8), true),
		"offset past end":   reliableTestFrame(3, 10, 1, 10, make([]byte, 8), false),
		"offset way past":   reliableTestFrame(4, 10, 1, 0xffffffff, make([]byte, 8), false),
		"short prefix":      buildRecord(RecordMedia, []byte{2, 0, 0, 0, 1, 0, 3, 0, 5, 0, 0, 0, 9, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1, 2}),
		"not control":       mediaVideoStub(),
	} {
		if r.Add(rec, t0) != nil {
			t.Errorf("%s: delivered", name)
		}
	}
	if len(r.pending) != 0 {
		t.Errorf("malformed frames left %d pending packets", len(r.pending))
	}
}

// mediaVideoStub is a type 3 record whose subtype word is a video fragment.
func mediaVideoStub() []byte {
	return buildRecord(RecordMedia, make([]byte, 40))
}

func TestReliablePendingIsBounded(t *testing.T) {
	r := newReliableReasm()
	for i := uint32(1); i <= 100; i++ {
		r.Add(reliableTestFrame(i, 1000, 0, 0, make([]byte, 20), true), t0.Add(time.Duration(i)*time.Millisecond))
	}
	if len(r.pending) > reliableMaxPending {
		t.Errorf("%d pending packets", len(r.pending))
	}
}

func TestReliableDoneRingIsBounded(t *testing.T) {
	r := newReliableReasm()
	for i := uint32(1); i <= 200; i++ {
		r.Add(reliableTestFrame(i, 5, 1, 0, []byte{1, 2, 3, 4, 5}, true), t0)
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
