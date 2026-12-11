// Tests of the control-over-reliable reassembler.
package protocol

import (
	"encoding/binary"
	"testing"
	"time"
)

// reliableTestFrame builds a type 3 frame: session id, message id | index << 16, the fragment's own
// length, the fragment count and the total payload length (the frame layout of reliable.go).
func reliableTestFrame(session, msg, index, count, total uint32, data []byte) []byte {
	b := []byte{}
	for _, v := range []uint32{session, reliableSubtype, msg | index<<16, uint32(len(data)), count, 0, total} {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	return buildRecord(RecordMedia, append(b, data...))
}

func TestReliableSingleFrameGolden(t *testing.T) {
	r := newReliableReasm(1)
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
	// A repetition of a one-fragment message is a new, complete message again (harmless).
	if r.Add(rec, t0) == nil {
		t.Error("a repetition of a complete one-fragment message is not delivered")
	}
}

func TestReliableTwoFragmentsAnyOrder(t *testing.T) {
	a, b := mustHex(t, vecListFrameA), mustHex(t, vecListFrameB)
	for name, order := range map[string][][]byte{"in order": {a, b}, "reversed": {b, a}, "dup": {a, a, b, b}} {
		r := newReliableReasm(1)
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
		r := newReliableReasm(1)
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
	r := newReliableReasm(1)
	if r.Add(frames[0], t0) != nil || r.Add(frames[1], t0) != nil {
		t.Error("an incomplete datagram was delivered")
	}
}

// TestReliableIgnoresOtherSessions: the field at +0x08 is the session id of the connection; frames
// of another session are acknowledged-classified but never reassembled.
func TestReliableIgnoresOtherSessions(t *testing.T) {
	r := newReliableReasm(1)
	rec := mustHex(t, vecStreamFrameChannel2)
	if !isReliableControl(rec) {
		t.Fatal("the frame must still be classified (it is acknowledged)")
	}
	if r.Add(rec, t0) != nil || len(r.pending) != 0 {
		t.Error("a frame of another session was reassembled")
	}
}

// TestReliableMergesFragmentsAcrossRepetitions: each repetition of the list (a new message id) loses
// other fragments; the union of the repetitions completes it, a changed total or count starts over.
func TestReliableMergesFragmentsAcrossRepetitions(t *testing.T) {
	frames := [][]byte{mustHex(t, vecList21Frame0), mustHex(t, vecList21Frame1), mustHex(t, vecList21Frame2)}
	setID := func(f []byte, msg uint32, idx uint32) []byte { // the same fragment in another repetition
		g := append([]byte(nil), f...)
		binary.LittleEndian.PutUint32(g[0x10:], msg|idx<<16)
		return g
	}
	r := newReliableReasm(1)
	if r.Add(setID(frames[0], 0x10, 0), t0) != nil || r.Add(setID(frames[2], 0x10, 2), t0) != nil {
		t.Fatal("delivered with a fragment missing")
	}
	// The next repetition (new id) lacks fragment 0 but has fragment 1: now all three indices are there.
	dg := r.Add(setID(frames[1], 0x11, 1), t0.Add(2*time.Second))
	cr, _ := parseControlDatagram(dg)
	files, declared, err := ParseSDFiles(cr.Payload)
	if dg == nil || err != nil || declared != 21 || len(files) != 21 {
		t.Fatalf("merged list: %v declared %d files %d", err, declared, len(files))
	}
	// A list that changed (another total) does not mix with the old fragments.
	r = newReliableReasm(1)
	r.Add(frames[0], t0)
	other := append([]byte(nil), frames[1]...)
	binary.LittleEndian.PutUint32(other[0x20:], 3000)
	if r.Add(other, t0) != nil || r.Add(frames[2], t0) != nil || len(r.pending) != 2 {
		t.Errorf("fragments of different lists were mixed: %d collections", len(r.pending))
	}
	// A collection that got nothing new for a long time is dropped.
	r.Add(reliableTestFrame(1, 99, 0, 2, 100, make([]byte, 10)), t0.Add(reliableExpiry+time.Second))
	if len(r.pending) != 1 {
		t.Errorf("stale collections kept: %d", len(r.pending))
	}
}

func TestReliableRejectsMalformed(t *testing.T) {
	r := newReliableReasm(1)
	ten := make([]byte, 10)
	for name, rec := range map[string][]byte{
		"oversize total":    reliableTestFrame(1, 1, 0, 1, maxReliableDatagram+1, ten),
		"zero total":        reliableTestFrame(1, 2, 0, 1, 0, ten),
		"zero fragment":     reliableTestFrame(1, 3, 0, 1, 10, nil),
		"zero count":        reliableTestFrame(1, 4, 0, 0, 10, ten),
		"index beyond":      reliableTestFrame(1, 5, 3, 2, 10, ten),
		"too many":          reliableTestFrame(1, 6, 0, reliableMaxFragments+1, 10, ten),
		"lengths mismatch":  reliableTestFrame(1, 7, 0, 1, 99, ten),
		"other session":     reliableTestFrame(2, 8, 0, 1, 10, ten),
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

func TestReliablePendingIsBounded(t *testing.T) {
	r := newReliableReasm(1)
	for i := uint32(1); i <= 100; i++ {
		r.Add(reliableTestFrame(1, 1, 0, 2, 1000+i, make([]byte, 20)), t0.Add(time.Duration(i)*time.Millisecond))
	}
	if len(r.pending) > reliableMaxPending {
		t.Errorf("%d pending collections", len(r.pending))
	}
}

func FuzzReliableAdd(f *testing.F) {
	f.Add(mustHexF(vecListFrameA))
	f.Add(mustHexF(vecListFrameSingle))
	f.Fuzz(func(t *testing.T, rec []byte) {
		r := newReliableReasm(1)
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

// TestReliableUsesTheSessionOfTheConnection: the +0x08 field is the session id (it was 1 on the
// camera tested, so a filter on the value 1 worked by accident): any session id works, only
// the own one is taken.
func TestReliableUsesTheSessionOfTheConnection(t *testing.T) {
	frames := [][]byte{mustHex(t, vecList21Frame0), mustHex(t, vecList21Frame1), mustHex(t, vecList21Frame2)}
	for _, session := range []uint32{1, 2, 3, 7, 8} {
		r, foreign := newReliableReasm(session), newReliableReasm(session+1)
		var got []byte
		for _, f := range frames {
			g := append([]byte(nil), f...)
			binary.LittleEndian.PutUint32(g[0x08:], session)
			if foreign.Add(g, t0) != nil {
				t.Fatalf("session %d: a frame of another session was reassembled", session)
			}
			if dg := r.Add(g, t0); dg != nil {
				got = dg
			}
		}
		cr, _ := parseControlDatagram(got)
		if files, _, err := ParseSDFiles(cr.Payload); err != nil || len(files) != 21 {
			t.Errorf("session %d: %v files %d", session, err, len(files))
		}
	}
}

func TestParseControlDatagramRejectsStrayStreamFrames(t *testing.T) {
	jpegLike := append([]byte{0xff, 0xd8, 0xff, 0xe0}, make([]byte, 40)...)
	if _, ok := parseControlDatagram(jpegLike); ok {
		t.Error("a JPEG frame was taken for a control datagram")
	}
}
