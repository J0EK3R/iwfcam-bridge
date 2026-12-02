package protocol

import (
	"bytes"
	"testing"
	"time"
)

// makeFrame splits payload into fragments of chunk bytes, like the camera.
func makeFrame(id uint16, payload []byte, chunk int, ts uint32) []*VideoFragment {
	count := (len(payload) + chunk - 1) / chunk
	var out []*VideoFragment
	for i := 0; i < count; i++ {
		end := min((i+1)*chunk, len(payload))
		f := &VideoFragment{FrameID: id, Index: uint16(i), Data: payload[i*chunk : end]}
		if i == 0 {
			f.Header = &FrameHeader{Length: uint32(len(payload)), Count: uint32(count), Width: 64, Height: 48, TimestampMS: ts}
		}
		out = append(out, f)
	}
	return out
}

var t0 = time.Unix(1000, 0)

func TestReassembleInOrder(t *testing.T) {
	r := NewReassembler()
	payload := bytes.Repeat([]byte("abcdefg"), 400)
	var got *Frame
	for _, f := range makeFrame(7, payload, 1032, 99) {
		if got != nil {
			t.Fatal("frame completed early")
		}
		got = r.Add(f, t0)
	}
	if got == nil || !bytes.Equal(got.Payload, payload) || got.ID != 7 || got.Header.TimestampMS != 99 {
		t.Fatalf("frame = %+v", got)
	}
	if r.Stats().FramesOK != 1 {
		t.Errorf("stats = %+v", r.Stats())
	}
}

func TestReassembleOutOfOrderAndDuplicates(t *testing.T) {
	r := NewReassembler()
	payload := bytes.Repeat([]byte{1, 2, 3, 4, 5}, 700)
	frags := makeFrame(3, payload, 1032, 1)
	order := []int{2, 0, 3, 3, 1, 2} // fragment 0 late, duplicates
	var got *Frame
	for _, i := range order {
		if fr := r.Add(frags[i], t0); fr != nil {
			if got != nil {
				t.Fatal("frame emitted twice")
			}
			got = fr
		}
	}
	if got == nil || !bytes.Equal(got.Payload, payload) {
		t.Fatal("frame not reassembled")
	}
	// A late duplicate of the completed frame is ignored.
	if fr := r.Add(frags[1], t0); fr != nil || len(r.frames) != 0 {
		t.Error("late duplicate created a new frame")
	}
}

func TestIncompleteFrameDroppedByNewerFrame(t *testing.T) {
	r := NewReassembler()
	lost := makeFrame(10, bytes.Repeat([]byte{1}, 3000), 1032, 1)
	r.Add(lost[0], t0)
	r.Add(lost[2], t0) // fragment 1 never arrives
	for _, f := range makeFrame(11, bytes.Repeat([]byte{2}, 100), 1032, 2) {
		if fr := r.Add(f, t0); fr == nil {
			t.Fatal("frame 11 not completed")
		}
	}
	if len(r.frames) != 0 || r.Stats().FramesDropped != 1 {
		t.Errorf("frames=%d stats=%+v", len(r.frames), r.Stats())
	}
}

func TestIncompleteFrameTimesOut(t *testing.T) {
	r := NewReassembler()
	f := makeFrame(1, bytes.Repeat([]byte{1}, 3000), 1032, 1)
	r.Add(f[0], t0)
	r.Expire(t0.Add(2 * time.Second))
	if len(r.frames) != 0 || r.Stats().FramesDropped != 1 {
		t.Errorf("not expired: %+v", r.Stats())
	}
}

func TestFrameIDWrapAround(t *testing.T) {
	r := NewReassembler()
	old := makeFrame(65535, bytes.Repeat([]byte{1}, 3000), 1032, 1)
	r.Add(old[0], t0) // incomplete
	// Frame id 0 is newer than 65535 and must supersede it.
	for _, f := range makeFrame(0, []byte("xyz"), 1032, 2) {
		if r.Add(f, t0) == nil {
			t.Fatal("frame 0 not completed")
		}
	}
	if len(r.frames) != 0 {
		t.Error("frame 65535 survived the wrap-around")
	}
	if !idNewer(0, 65535) || idNewer(65535, 0) {
		t.Error("idNewer wrap-around wrong")
	}
}

func TestOversizeHeaderRejected(t *testing.T) {
	r := NewReassembler()
	for _, h := range []FrameHeader{
		{Length: maxFrameLen + 1, Count: 2},
		{Length: 100, Count: maxFragments + 1},
		{Length: 100, Count: 0},
	} {
		h := h
		if r.Add(&VideoFragment{FrameID: 1, Header: &h, Data: []byte{1}}, t0) != nil || len(r.frames) != 0 {
			t.Errorf("header %+v accepted", h)
		}
	}
	// Fragment index beyond the announced count is ignored.
	r.Add(&VideoFragment{FrameID: 2, Header: &FrameHeader{Length: 10, Count: 2}, Data: []byte{1}}, t0)
	if r.Add(&VideoFragment{FrameID: 2, Index: 5, Data: []byte{1}}, t0) != nil {
		t.Error("bad index completed a frame")
	}
}

func TestMaxInFlightEvictsOldest(t *testing.T) {
	r := NewReassembler()
	for id := uint16(100); id < 100+maxInFlight+1; id++ {
		r.Add(makeFrame(id, bytes.Repeat([]byte{1}, 3000), 1032, 1)[0], t0)
	}
	if len(r.frames) != maxInFlight {
		t.Errorf("in flight = %d", len(r.frames))
	}
	if _, ok := r.frames[100]; ok {
		t.Error("oldest frame was not evicted")
	}
}

func TestStripJPEGTrailer(t *testing.T) {
	jpg := []byte{0xFF, 0xD8, 1, 2, 3, 0xFF, 0xD9}
	withTrailer := append(append([]byte{}, jpg...), 0, byte(len(jpg)), 0, 0, 0)
	got, err := StripJPEGTrailer(withTrailer)
	if err != nil || !bytes.Equal(got, jpg) {
		t.Errorf("got %x err %v", got, err)
	}
	if got, err := StripJPEGTrailer(jpg); err != nil || !bytes.Equal(got, jpg) {
		t.Errorf("bare jpeg: %x %v", got, err)
	}
	for _, bad := range [][]byte{nil, {1, 2, 3, 4, 5, 6}, {0xFF, 0xD8, 1, 2, 3, 4, 5, 6}} {
		if _, err := StripJPEGTrailer(bad); err == nil {
			t.Errorf("%x accepted", bad)
		}
	}
}
