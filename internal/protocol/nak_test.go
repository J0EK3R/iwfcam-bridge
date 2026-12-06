package protocol_test

import (
	"fmt"
	"testing"
	"time"

	"iwfcam-bridge/internal/fakecam"
	"iwfcam-bridge/internal/protocol"
)

func TestBuildNakBytes(t *testing.T) {
	var counter uint8
	recs := protocol.BuildNak(1, &counter, []protocol.NakItem{{FrameID: 0x0102, Index: 3}, {FrameID: 7, Index: 0}})
	want := "32544547" + "0400" + "1800" + "01000000" + "01000002" + "0000000002010300" + "0000000007000000"
	if len(recs) != 1 || fmt.Sprintf("%x", recs[0]) != want || counter != 1 {
		t.Errorf("nak = %x counter %d, want %s", recs, counter, want)
	}
	// More than 255 items split into several records.
	many := make([]protocol.NakItem, 300)
	if got := len(protocol.BuildNak(1, &counter, many)); got != 2 {
		t.Errorf("%d records for 300 items", got)
	}
}

// fragment builds a video fragment of frame id (header on index 0 only).
func fragment(id, idx uint16, count uint32) *protocol.VideoFragment {
	f := &protocol.VideoFragment{FrameID: id, Index: idx, Data: []byte{1, 2, 3}}
	if idx == 0 {
		f.Header = &protocol.FrameHeader{Length: 3 * count, Count: count}
	}
	return f
}

// TestMissingPolicy covers the delay, the retry spacing, the retry limit, the
// window and the header-less frame.
func TestMissingPolicy(t *testing.T) {
	r := protocol.NewReassembler()
	t0 := time.Now()
	r.Add(fragment(5, 0, 4), t0)
	r.Add(fragment(5, 3, 4), t0)
	if got := r.Missing(t0.Add(5 * time.Millisecond)); len(got) != 0 {
		t.Errorf("requested before the reorder delay: %v", got)
	}
	got := r.Missing(t0.Add(15 * time.Millisecond))
	if len(got) != 2 || got[0] != (protocol.NakItem{FrameID: 5, Index: 1}) || got[1].Index != 2 {
		t.Fatalf("first request = %v", got)
	}
	if got := r.Missing(t0.Add(30 * time.Millisecond)); len(got) != 0 {
		t.Errorf("repeated too early: %v", got)
	}
	if got := r.Missing(t0.Add(60 * time.Millisecond)); len(got) != 2 {
		t.Errorf("second request = %v", got)
	}
	if got := r.Missing(t0.Add(110 * time.Millisecond)); len(got) != 2 {
		t.Errorf("third request = %v", got)
	}
	if got := r.Missing(t0.Add(300 * time.Millisecond)); len(got) != 0 {
		t.Errorf("fourth request although the limit is 3: %v", got)
	}

	// Frame without its header fragment: only index 0 is requested.
	r = protocol.NewReassembler()
	r.Add(fragment(9, 2, 0), t0)
	if got := r.Missing(t0.Add(40 * time.Millisecond)); len(got) != 1 || got[0] != (protocol.NakItem{FrameID: 9, Index: 0}) {
		t.Errorf("header-less request = %v", got)
	}

	// Frames older than the window are not requested any more.
	r = protocol.NewReassembler()
	r.Add(fragment(1, 0, 3), t0)
	if got := r.Missing(t0.Add(600 * time.Millisecond)); len(got) != 0 {
		t.Errorf("request outside the window: %v", got)
	}
}

// TestMissingRateLimit: at most 64 fragments per call.
func TestMissingRateLimit(t *testing.T) {
	r := protocol.NewReassembler()
	t0 := time.Now()
	r.Add(fragment(1, 0, 200), t0)
	if got := r.Missing(t0.Add(15 * time.Millisecond)); len(got) != 64 {
		t.Errorf("%d items in one call", len(got))
	}
}

// streamWithLoss streams 2 s from a lossy fake and returns completed and dropped frames.
func streamWithLoss(t *testing.T, nak, retransmit bool) (frames int, dropped uint64, naks int) {
	t.Helper()
	cam := newCam(t, fakecam.Config{Password: "8888", AcceptHashed: true, LossEvery: 4, FragmentBytes: 300, NoRetransmit: !retransmit, FramePeriod: 40 * time.Millisecond})
	cfg := testConfig(cam, "8888")
	cfg.NAK, cfg.Audio, cfg.Stats = nak, false, &protocol.Stats{}
	h := &collector{}
	stop, _ := runAsync(t, cfg, h)
	time.Sleep(2 * time.Second)
	_ = stop()
	f, _ := h.counts()
	return f, cfg.Stats.FramesDropped.Load(), cam.NakItems()
}

// TestLossyStreamRecoversWithNak: without NAK nearly every frame loses a
// fragment; with NAK the frames complete.
func TestLossyStreamRecoversWithNak(t *testing.T) {
	framesOff, droppedOff, nakOff := streamWithLoss(t, false, true)
	framesOn, droppedOn, nakOn := streamWithLoss(t, true, true)
	t.Logf("NAK off: %d ok, %d dropped, %d naks; on: %d ok, %d dropped, %d naks", framesOff, droppedOff, nakOff, framesOn, droppedOn, nakOn)
	if nakOff != 0 || nakOn == 0 {
		t.Errorf("NAK items off=%d on=%d", nakOff, nakOn)
	}
	if droppedOff < 10 || framesOn < 2*framesOff || droppedOn*2 > droppedOff {
		t.Errorf("no recovery: off %d/%d, on %d/%d", framesOff, droppedOff, framesOn, droppedOn)
	}
}

// TestNakWithoutRetransmitStillBounded: a camera that ignores NAKs causes
// only bounded requests (3 tries per fragment).
func TestNakWithoutRetransmitStillBounded(t *testing.T) {
	frames, dropped, naks := streamWithLoss(t, true, false)
	if naks > 3*int(dropped)*8 || frames > int(dropped) {
		t.Errorf("frames %d dropped %d naks %d", frames, dropped, naks)
	}
}
