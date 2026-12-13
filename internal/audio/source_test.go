package audio

import (
	"bytes"
	"errors"
	"io"
	"math"
	"testing"
)

func TestFakeSourceDelivers(t *testing.T) {
	p0 := []byte{1, 2, 3, 4} // 2 mono S16 frames
	p1 := []byte{5, 6}       // 1 mono S16 frame
	src := NewFakeSource(48000, 1, [][]byte{p0, p1})

	rate, ch := src.Negotiated()
	if rate != 48000 || ch != 1 {
		t.Errorf("Negotiated = %d, %d; want 48000, 1", rate, ch)
	}

	got0, err := src.Read()
	if err != nil || got0.Frames != 2 || !bytes.Equal(got0.Buf, p0) {
		t.Fatalf("Read 0 = %+v, %v", got0, err)
	}
	got1, err := src.Read()
	if err != nil || got1.Frames != 1 || !bytes.Equal(got1.Buf, p1) {
		t.Fatalf("Read 1 = %+v, %v", got1, err)
	}
	if _, err := src.Read(); !errors.Is(err, io.EOF) {
		t.Errorf("Read after exhaustion = %v, want io.EOF", err)
	}
	if err := src.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
}

func TestGeometryRingFrames(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		g    Geometry
		want int64
	}{
		{"a buffer longer than period x count wins", Geometry{PeriodFrames: 960, Periods: 4, BufferFrames: 24000}, 24000},
		{"only period x count reported", Geometry{PeriodFrames: 960, Periods: 25}, 24000},
		{"negative fields count as zero", Geometry{PeriodFrames: -10, Periods: -10, BufferFrames: -5}, 0},
	}
	for _, tc := range cases {
		if got := tc.g.RingFrames(); got != tc.want {
			t.Errorf("%s: RingFrames(%+v) = %d, want %d", tc.name, tc.g, got, tc.want)
		}
	}
	// On a 64-bit int the product overflows int64; it must saturate, not wrap.
	if got := (Geometry{PeriodFrames: math.MaxInt, Periods: 2}).RingFrames(); got < int64(math.MaxInt) {
		t.Errorf("RingFrames(MaxInt x 2) = %d, want at least %d (no wrap)", got, int64(math.MaxInt))
	}
}
