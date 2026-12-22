package pipeline

import (
	"bytes"
	"errors"
	"log"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tphakala/go-opus/opus"

	"github.com/tphakala/birdnet-go-remote-mic/internal/audio"
)

// countingEncoder wraps the real encoder and records the work done on it.
type countingEncoder struct {
	inner          opusEncoder
	encodes, reset int
	complexity     int   // in effect now
	encodedAt      []int // the complexity each Encode ran at
	asked          []int // every SetComplexity call
	refuse         []int // the SetComplexity calls to refuse, counted from 1
}

func (c *countingEncoder) Encode(pcm []int16, buf []byte) (int, error) {
	c.encodes++
	c.encodedAt = append(c.encodedAt, c.complexity)
	return c.inner.Encode(pcm, buf)
}

func (c *countingEncoder) Reset() {
	c.reset++
	c.inner.Reset()
}

func (c *countingEncoder) SetComplexity(complexity int) error {
	c.asked = append(c.asked, complexity)
	if slices.Contains(c.refuse, len(c.asked)) {
		return errors.New("refused")
	}
	c.complexity = complexity
	return c.inner.SetComplexity(complexity)
}

// countingStage returns an Opus stage whose encoder is counted in enc.
func countingStage(t *testing.T) (*opusStage, *countingEncoder) {
	t.Helper()
	enc := &countingEncoder{}
	return &opusStage{bitrate: 64000, newEncoder: func(cfg opus.EncoderConfig) (opusEncoder, error) {
		inner, err := newOpusEncoder(cfg)
		enc.inner, enc.complexity = inner, cfg.Complexity
		return enc, err
	}}, enc
}

// TestOpusStageEncoderBitrate pins the bitrate the encoder itself is built with,
// not only the SDP's maxaveragebitrate: an unset bitrate follows the default of
// 128 kbps per channel carried, and an explicit one is passed through.
func TestOpusStageEncoderBitrate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name              string
		bitrate, channels int
		want              int
	}{
		{"mono default", 0, 1, 128000},
		{"stereo default", 0, 2, 256000},
		{"explicit", 64000, 2, 64000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got opus.EncoderConfig
			st := &opusStage{bitrate: tc.bitrate, newEncoder: func(cfg opus.EncoderConfig) (opusEncoder, error) {
				got = cfg
				return newOpusEncoder(cfg)
			}}
			src := audio.NewFakeSource(48000, tc.channels, nil)
			if err := st.Run(src, func() (bool, uint64) { return false, 0 }, func(Frame) error { return nil }); err != nil {
				t.Fatalf("Run: got error %v, want none", err)
			}
			if got.Bitrate != tc.want || got.Channels != tc.channels {
				t.Errorf("encoder config: got %d bps %d ch, want %d bps %d ch", got.Bitrate, got.Channels, tc.want, tc.channels)
			}
		})
	}
}

// silence returns n periods of mono audio, one Opus packet each.
func silence(n int) [][]byte {
	periods := make([][]byte, n)
	for i := range periods {
		periods[i] = make([]byte, opusPacketSamples(1)*2)
	}
	return periods
}

// TestOpusStageIdleRunsNoEncode proves an unplayed stream costs no encode, not
// merely that it emits nothing: a stage that encoded and then discarded would
// pass an emit-only check while burning the CPU the gate exists to save. Nor
// does it touch the encoder's complexity, since nobody hears that it is behind.
func TestOpusStageIdleRunsNoEncode(t *testing.T) {
	t.Parallel()
	st, enc := countingStage(t)
	idle := func() (bool, uint64) { return false, 0 }
	if err := st.Run(audio.NewFakeSource(48000, 1, silence(8)), idle, func(Frame) error { return nil }); err != nil {
		t.Fatalf("Run: got error %v, want none", err)
	}
	if enc.encodes != 0 || enc.reset != 0 {
		t.Errorf("idle stream: got %d encodes and %d resets, want 0 and 0", enc.encodes, enc.reset)
	}
	if len(enc.asked) != 0 {
		t.Errorf("idle stream: got SetComplexity calls %v, want none", enc.asked)
	}
}

// TestOpusStageResetsOncePerSession pins the reset to the session change: one
// per session, not one per period, so a playing stream keeps its encoder state
// from frame to frame.
func TestOpusStageResetsOncePerSession(t *testing.T) {
	t.Parallel()
	st, enc := countingStage(t)
	sessions := []uint64{1, 1, 1, 2, 2, 2}
	n := 0
	gate := func() (bool, uint64) {
		if n >= len(sessions) {
			t.Errorf("gate called %d times, want one call per period (%d)", n+1, len(sessions))
			return false, 0
		}
		s := sessions[n]
		n++
		return true, s
	}
	if err := st.Run(audio.NewFakeSource(48000, 1, silence(len(sessions))), gate, func(Frame) error { return nil }); err != nil {
		t.Fatalf("Run: got error %v, want none", err)
	}
	if enc.encodes != len(sessions) {
		t.Errorf("got %d encodes, want %d (one per period)", enc.encodes, len(sessions))
	}
	if enc.reset != 2 {
		t.Errorf("got %d resets, want 2 (one per session)", enc.reset)
	}
}

// TestOpusStageComplexityFollowsLag pins which complexity each packet is
// encoded at as the stream falls behind and catches up, and that the encoder is
// told only about a change. Every period is one packet and is stamped behind the
// clock, which stands still in the bubble.
func TestOpusStageComplexityFollowsLag(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	for _, tc := range []struct {
		name      string
		behind    []time.Duration
		sessions  []uint64 // of each period
		refuse    []int    // see countingEncoder
		encodedAt []int
		asked     []int
	}{
		{"up to 3 s behind changes nothing",
			[]time.Duration{0, 2900 * ms, 3000 * ms}, []uint64{1, 1, 1}, nil,
			[]int{10, 10, 10}, nil},
		{"down above 3 s, back below 0.5 s, unchanged between",
			[]time.Duration{3001 * ms, 2900 * ms, 500 * ms, 499 * ms, 2900 * ms, 3001 * ms}, []uint64{1, 1, 1, 1, 1, 1}, nil,
			[]int{4, 4, 4, 10, 10, 4}, []int{4, 10, 4}},
		{"a new session does not keep the lower one",
			[]time.Duration{5000 * ms, 1000 * ms, 1000 * ms}, []uint64{1, 1, 2}, nil,
			[]int{4, 4, 10}, []int{4, 10}},
		{"a new session that is behind itself does not go through 10",
			[]time.Duration{5000 * ms, 5000 * ms}, []uint64{1, 2}, nil,
			[]int{4, 4}, []int{4}},
		{"a refused switch down is asked again and the stream goes on",
			[]time.Duration{5000 * ms, 5000 * ms, 5000 * ms}, []uint64{1, 1, 1}, []int{1},
			[]int{10, 4, 4}, []int{4, 4}},
		{"a refused return to 10 is asked again",
			[]time.Duration{5000 * ms, 0, 0}, []uint64{1, 1, 2}, []int{2},
			[]int{4, 4, 10}, []int{4, 10, 10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				st, enc := countingStage(t)
				enc.refuse = tc.refuse
				periods := make([]audio.Period, len(tc.behind))
				for i, buf := range silence(len(periods)) {
					periods[i] = audio.Period{Buf: buf, Frames: opusPacketSamples(1), Session: tc.sessions[i], Captured: time.Now().Add(-tc.behind[i])}
				}
				if err := st.Run(audio.NewPeriodSource(48000, 1, periods), nil, func(Frame) error { return nil }); err != nil {
					t.Fatalf("Run: got error %v, want none", err)
				}
				if !slices.Equal(enc.encodedAt, tc.encodedAt) {
					t.Errorf("packets encoded at complexity %v, want %v", enc.encodedAt, tc.encodedAt)
				}
				if !slices.Equal(enc.asked, tc.asked) {
					t.Errorf("SetComplexity calls: got %v, want %v", enc.asked, tc.asked)
				}
			})
		})
	}
}

// TestOpusStageLimitsComplexityLog pins that a stream which keeps switching
// logs one switch down per complexityLogEvery, each with its switch back, and
// that the total in the line counts the ones not logged.
func TestOpusStageLimitsComplexityLog(t *testing.T) {
	// Not parallel: it swaps the process-wide log output.
	var out bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(prev) })
	synctest.Test(t, func(t *testing.T) {
		// One period every 10 s for half an hour, in turn 5 s behind and on time.
		const step = 10 * time.Second
		start := time.Now()
		periods := make([]audio.Period, 180)
		for i, buf := range silence(len(periods)) {
			at := start.Add(time.Duration(i+1) * step)
			if i%2 == 0 {
				at = at.Add(-5 * time.Second)
			}
			periods[i] = audio.Period{Buf: buf, Frames: opusPacketSamples(1), Captured: at}
		}
		gate := func() (bool, uint64) {
			time.Sleep(step) // the gate is asked once per period
			return true, 1
		}
		st, enc := countingStage(t)
		if err := st.Run(audio.NewPeriodSource(48000, 1, periods), gate, func(Frame) error { return nil }); err != nil {
			t.Fatalf("Run: got error %v, want none", err)
		}
		if len(enc.asked) != len(periods) {
			t.Fatalf("got %d switches, want one per period (%d)", len(enc.asked), len(periods))
		}
	})
	down, back := strings.Count(out.String(), "lowering"), strings.Count(out.String(), "back to")
	if down != 3 || back != 3 {
		t.Errorf("30 minutes of switching logged %d switches down and %d back, want 3 and 3:\n%s", down, back, out.String())
	}
	// The third is logged 20 minutes after the first, 60 switches down later.
	if !strings.Contains(out.String(), "total: 61") {
		t.Errorf("log does not count the switches it left out, want a total of 61:\n%s", out.String())
	}
}
