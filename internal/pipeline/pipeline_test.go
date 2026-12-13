package pipeline_test

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/tphakala/go-opus/opus"

	"github.com/tphakala/birdnet-go-remote-mic/internal/audio"
	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
	"github.com/tphakala/birdnet-go-remote-mic/internal/pipeline"
)

func TestPCMStageRoundTrip(t *testing.T) {
	t.Parallel()
	const rate, ch = 48000, 1
	periodFrames := rate / 50 // 960

	mk := func(start int) []byte {
		b := make([]byte, periodFrames*2)
		for i := range periodFrames {
			binary.LittleEndian.PutUint16(b[i*2:], uint16(int16(start+i)))
		}
		return b
	}
	p0, p1 := mk(0), mk(1000)
	src := audio.NewFakeSource(rate, ch, [][]byte{p0, p1})

	var got []byte
	var totalDur uint32
	err := pipeline.NewPCM().Run(src, nil, func(f pipeline.Frame) error {
		le := make([]byte, len(f.Payload))
		for i := 0; i+1 < len(f.Payload); i += 2 {
			binary.LittleEndian.PutUint16(le[i:i+2], binary.BigEndian.Uint16(f.Payload[i:i+2]))
		}
		got = append(got, le...)
		totalDur += f.Duration
		return nil
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := append(append([]byte{}, p0...), p1...)
	if !bytes.Equal(got, want) {
		t.Error("reassembled PCM differs from source")
	}
	if totalDur != uint32(2*periodFrames) {
		t.Errorf("duration sum = %d, want %d", totalDur, 2*periodFrames)
	}
}

// TestPCMStagePacketAndBatchCaps pins how the PCM stage cuts a period into
// batch frames: every packet is whole sample frames and at most 15360 bytes,
// a frame holds at most pipeline.MaxBatchPackets packets, and PacketTicks is
// the packet's length in frames, so the writer accepts every frame and sends
// packets of the size the stage meant.
func TestPCMStagePacketAndBatchCaps(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                  string
		rate, ch, frames      int
		wantPacket, wantCount int
	}{
		// 60 ms is 92160 bytes: one full batch of 4 packets, then 2 packets.
		{"384 kHz stereo spans two batches", 384000, 2, 23040, 15360, 2},
		// 15360 is not a multiple of 14, so packets round down to 1097 frames.
		{"384 kHz with 7 channels rounds to whole frames", 384000, 7, 4388, 15358, 1},
		// 60 ms of 48 kHz mono is one frame of three 20 ms packets.
		{"48 kHz mono 60 ms period is one batch", 48000, 1, 2880, 1920, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			frameBytes := 2 * tc.ch
			src := audio.NewFakeSource(tc.rate, tc.ch, [][]byte{make([]byte, tc.frames*frameBytes)})
			count, total := 0, 0
			err := pipeline.NewPCM().Run(src, nil, func(f pipeline.Frame) error {
				count++
				total += len(f.Payload)
				if int(f.PacketBytes) != tc.wantPacket {
					t.Errorf("frame %d: got PacketBytes %d, want %d", count, f.PacketBytes, tc.wantPacket)
				}
				if int(f.PacketBytes)%frameBytes != 0 || f.PacketBytes > 15360 {
					t.Errorf("frame %d: PacketBytes %d is not whole frames within 15360", count, f.PacketBytes)
				}
				if got := int(f.PacketTicks) * frameBytes; got != int(f.PacketBytes) {
					t.Errorf("frame %d: got PacketTicks %d (%d bytes), want %d bytes", count, f.PacketTicks, got, f.PacketBytes)
				}
				if len(f.Payload) > pipeline.MaxBatchPackets*int(f.PacketBytes) || len(f.Payload)%frameBytes != 0 {
					t.Errorf("frame %d: payload %d bytes is not whole frames within %d packets", count, len(f.Payload), pipeline.MaxBatchPackets)
				}
				if got := int(f.Duration) * frameBytes; got != len(f.Payload) {
					t.Errorf("frame %d: got Duration %d, want %d", count, f.Duration, len(f.Payload)/frameBytes)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if count != tc.wantCount || total != tc.frames*frameBytes {
				t.Errorf("got %d frames of %d bytes in all, want %d of %d", count, total, tc.wantCount, tc.frames*frameBytes)
			}
		})
	}
}

// TestPCMStageRejectsUnservableChannelCount pins that the PCM stage refuses a
// source whose channel count gives no valid packet (none, or a frame above the
// 15360-byte packet cap, whose size would also wrap Frame.PacketBytes) before
// it reads, rather than dividing by zero or emitting frames the writer rejects.
func TestPCMStageRejectsUnservableChannelCount(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		ch     int
		refuse bool
	}{{0, true}, {1, false}, {7680, false}, {7681, true}} {
		err := pipeline.NewPCM().Run(audio.NewFakeSource(48000, tc.ch, nil), nil, func(pipeline.Frame) error { return nil })
		if (err != nil) != tc.refuse {
			t.Errorf("%d channels: got error %v, want refused %v", tc.ch, err, tc.refuse)
		}
	}
}

// TestBurstFrames runs each burst through the real stage and checks that
// BurstFrames predicts the frames it emits, so the subscriber queues sized from
// it cannot drift from what the stages do. carry frames are fed first as their
// own period, standing in for samples an Opus stage still holds from before
// the burst; they emit nothing on their own.
func TestBurstFrames(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                                string
		mode                                config.Mode
		rate, ch, carry, periodFrames, nper int
		want                                int
	}{
		{"pcm remainder splits per period", config.ModePCM, 48000, 1, 0, 4000, 3, 6},
		{"pcm at the l16 payload cap", config.ModePCM, 384000, 8, 0, 7680, 2, 4},
		{"opus accumulates short periods", config.ModeOpus, 48000, 1, 0, 240, 132, 11},
		{"opus frames straddle period boundaries", config.ModeOpus, 48000, 1, 0, 1024, 45, 16},
		{"opus carried samples round the burst up", config.ModeOpus, 48000, 1, 2879, 3000, 1, 2},
		{"stereo opus counts 40 ms packets", config.ModeOpus, 48000, 2, 0, 960, 6, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := config.Stream{Mode: tc.mode}
			var periods [][]byte
			if tc.carry > 0 {
				periods = append(periods, make([]byte, tc.carry*tc.ch*2))
			}
			for range tc.nper {
				periods = append(periods, make([]byte, tc.periodFrames*tc.ch*2))
			}
			stage := pipeline.NewPCM()
			if tc.mode == config.ModeOpus {
				stage = pipeline.NewOpus(s.Opus)
			}
			emitted := 0
			if err := stage.Run(audio.NewFakeSource(tc.rate, tc.ch, periods), nil, func(pipeline.Frame) error {
				emitted++
				return nil
			}); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if emitted != tc.want {
				t.Fatalf("stage emitted %d frames, want %d (fix the table first)", emitted, tc.want)
			}
			if got := pipeline.BurstFrames(&s, tc.rate, tc.ch, tc.periodFrames, tc.nper); got != tc.want {
				t.Errorf("BurstFrames = %d, want %d (what the stage emitted)", got, tc.want)
			}
		})
	}
}

// TestBurstFramesSaturates pins BurstFrames on values its signature accepts but
// no capture produces: the result saturates at math.MaxInt32 rather than wrap
// when narrowed to int, and a channel count whose frame size overflows still
// counts one sample frame per packet. The expected values are the same on 32-bit
// and 64-bit int.
func TestBurstFramesSaturates(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                         string
		mode                         config.Mode
		rate, ch, periodFrames, nper int
		want                         int
	}{
		{"opus burst beyond int32", config.ModeOpus, 48000, 1, math.MaxInt, math.MaxInt, math.MaxInt32},
		{"pcm burst beyond int32", config.ModePCM, 48000, 1, math.MaxInt, math.MaxInt, math.MaxInt32},
		{"pcm frame size that overflows int", config.ModePCM, 48000, math.MaxInt/2 + 1, 960, 2, 480},
		{"pcm rate whose 20 ms of frames overflows int", config.ModePCM, math.MaxInt, 30, 4096, 1, 4},
	}
	for _, tc := range cases {
		s := config.Stream{Mode: tc.mode}
		if got := pipeline.BurstFrames(&s, tc.rate, tc.ch, tc.periodFrames, tc.nper); got != tc.want {
			t.Errorf("%s: BurstFrames = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestSubscriberDepth pins the subscriber queue depth: the burst a full
// capture backlog makes, except that a PCM queue holds at most 8 MiB of
// payload, and unknown geometry (a file source) leaves the feed's default.
func TestSubscriberDepth(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                         string
		mode                         config.Mode
		rate, ch, periodFrames, nper int
		want                         int
	}{
		{"48 kHz mono pcm is the burst", config.ModePCM, 48000, 1, 2880, 9, 9},
		// 6 batches of 61440 bytes per period would make 204; 8 MiB holds 136.
		{"384 kHz 8 ch pcm is capped at 8 MiB", config.ModePCM, 384000, 8, 23040, 34, 136},
		// A period shorter than a batch makes frames of the period's 15360
		// bytes, so 8 MiB holds 546 of them, not 136.
		{"short pcm periods cap by period bytes", config.ModePCM, 384000, 8, 960, 1000, 546},
		{"opus is not capped", config.ModeOpus, 48000, 1, 48000, 512, 8534},
		{"unknown geometry keeps the default", config.ModePCM, 48000, 1, 0, 0, 0},
	}
	for _, tc := range cases {
		s := config.Stream{Mode: tc.mode}
		if got := pipeline.SubscriberDepth(&s, tc.rate, tc.ch, tc.periodFrames, tc.nper); got != tc.want {
			t.Errorf("%s: SubscriberDepth = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestOpusStageFraming(t *testing.T) {
	t.Parallel()
	const rate, ch = 48000, 1
	// Four half-packet periods => two 60 ms (2880-sample) Opus packets.
	half := opusPacketFrames(ch) / 2
	periods := make([][]byte, 4)
	for k := range periods {
		b := make([]byte, half*2)
		for i := range half {
			v := int16(8000 * math.Sin(2*math.Pi*440*float64(k*half+i)/rate))
			binary.LittleEndian.PutUint16(b[i*2:], uint16(v))
		}
		periods[k] = b
	}
	src := audio.NewFakeSource(rate, ch, periods)

	dec, err := opus.NewDecoder(48000, 1)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	pcm := make([]int16, opusPacketFrames(ch))
	frames := 0
	err = pipeline.NewOpus(config.Opus{Bitrate: 64000}).Run(src, nil, func(f pipeline.Frame) error {
		frames++
		if f.Duration != 2880 {
			t.Errorf("frame %d duration = %d, want 2880", frames, f.Duration)
		}
		n, derr := dec.Decode(f.Payload, pcm)
		if derr != nil {
			t.Fatalf("Decode: %v", derr)
		}
		if n != 2880 {
			t.Errorf("decoded %d samples, want 2880", n)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if frames != 2 {
		t.Errorf("emitted %d frames, want 2", frames)
	}
}

func TestOpusStageStereo(t *testing.T) {
	t.Parallel()
	const rate, ch = 48000, 2
	// Four half-packet stereo periods => two 40 ms (1920-frame) Opus packets.
	// Each packet carries opusPacketFrames(ch)*ch interleaved samples.
	half := opusPacketFrames(ch) / 2
	periods := make([][]byte, 4)
	for k := range periods {
		b := make([]byte, half*ch*2) // half frames, 2 channels, S16LE
		for i := range half {
			// Distinct tones per channel (left louder than right); the per-channel
			// energy asserted after the loop pins interleaved stereo, not a doubled
			// mono, and catches a dropped or swapped channel.
			l := int16(8000 * math.Sin(2*math.Pi*440*float64(k*half+i)/rate))
			r := int16(6000 * math.Sin(2*math.Pi*660*float64(k*half+i)/rate))
			binary.LittleEndian.PutUint16(b[(i*ch+0)*2:], uint16(l))
			binary.LittleEndian.PutUint16(b[(i*ch+1)*2:], uint16(r))
		}
		periods[k] = b
	}
	src := audio.NewFakeSource(rate, ch, periods)

	dec, err := opus.NewDecoder(48000, ch)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	pcm := make([]int16, opusPacketFrames(ch)*ch)
	frames := 0
	var sumL2, sumR2 float64 // decoded per-channel energy (left vs right)
	err = pipeline.NewOpus(config.Opus{Bitrate: 96000}).Run(src, nil, func(f pipeline.Frame) error {
		frames++
		if f.Duration != 1920 {
			t.Errorf("frame %d duration = %d, want 1920", frames, f.Duration)
		}
		n, derr := dec.Decode(f.Payload, pcm)
		if derr != nil {
			t.Fatalf("Decode: %v", derr)
		}
		if n != 1920 {
			t.Errorf("decoded %d samples per channel, want 1920", n)
		}
		for i := range n {
			l, r := float64(pcm[i*2]), float64(pcm[i*2+1])
			sumL2 += l * l
			sumR2 += r * r
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if frames != 2 {
		t.Errorf("emitted %d frames, want 2", frames)
	}
	// The channels carry different tones (left ~8000, right ~6000), so a correct
	// interleaved-stereo encode decodes to two non-trivial channels with the left
	// clearly louder. A mono-collapsed encode (identical channels), a dropped
	// channel, or a swapped pair would fail left energy > right energy > 0.
	if sumR2 <= 0 {
		t.Errorf("right channel is silent (sumR2=%v): channel dropped or collapsed", sumR2)
	}
	if sumL2 <= sumR2 {
		t.Errorf("left energy %v should exceed right %v: interleaved stereo not preserved", sumL2, sumR2)
	}
}

// TestOpusStageEmitsFullPacketsAtMaxBitrate pins that the stage's encode
// buffer never constrains a packet at the configured bitrate cap. go-opus does
// not fail on a short buffer: it lowers the bitrate until the packet fits, so
// a clipping buffer shows only as packets that differ from those of an
// encoder with room to spare. White noise at 510 kbps gives packets of about
// 2800 bytes (60 ms mono) and 2500 bytes (40 ms stereo).
func TestOpusStageEmitsFullPacketsAtMaxBitrate(t *testing.T) {
	t.Parallel()
	cfg := config.Opus{Bitrate: config.OpusMaxBitrate}
	for _, ch := range []int{1, 2} {
		r := rand.New(rand.NewPCG(1, 2))
		noise := make([]byte, 4*opusPacketFrames(ch)*ch*2)
		for i := 0; i < len(noise); i += 2 {
			binary.LittleEndian.PutUint16(noise[i:], uint16(int16(r.IntN(60000)-30000)))
		}
		want := referenceOpus(t, cfg, noise, ch)
		got := runOpus(t, cfg, [][]byte{noise}, ch, nil)
		if len(got) != len(want) {
			t.Fatalf("%d ch: emitted %d packets, want %d", ch, len(got), len(want))
		}
		for i := range want {
			if !bytes.Equal(got[i], want[i]) {
				t.Errorf("%d ch: packet %d is %d bytes, want the %d-byte packet of an unconstrained encoder", ch, i, len(got[i]), len(want[i]))
			}
		}
	}
}

func TestOpusStageRejectsTooManyChannels(t *testing.T) {
	t.Parallel()
	// The config layer already forbids more than two Opus channels; the stage
	// guards independently, so a 3-channel source is rejected, not encoded.
	src := audio.NewFakeSource(48000, 3, [][]byte{make([]byte, 960*3*2)})
	err := pipeline.NewOpus(config.Opus{Bitrate: 96000}).Run(src, nil, func(pipeline.Frame) error { return nil })
	if err == nil {
		t.Fatal("Run accepted a 3-channel source, want an error")
	}
	// Pin the stage's own guard rather than only go-opus rejecting 3 channels: the
	// guard names the 1-or-2 constraint, which the encoder-construction error does not.
	if !strings.Contains(err.Error(), "1 or 2 channels") {
		t.Errorf("error %q should name the stage's 1-or-2-channel guard", err)
	}
}

// opusPacketFrames is the Opus stage's packet length in frames: 60 ms for
// mono, 40 ms for stereo. Tests derive input sizes from it so each feeds whole
// packets.
func opusPacketFrames(ch int) int {
	if ch == 2 {
		return 1920
	}
	return 2880
}

// gateStep is one gate answer: whether a client plays, and its session.
type gateStep struct {
	on      bool
	session uint64
}

// gateSteps returns a gate that answers from steps, one entry per call, and a
// pointer to the call count. A call past the steps fails the test: the Stage
// contract is exactly one gate call per period read.
func gateSteps(t *testing.T, steps ...gateStep) (gate pipeline.Gate, calls *int) {
	t.Helper()
	n := 0
	return func() (bool, uint64) {
		if n >= len(steps) {
			t.Errorf("gate called %d times, want one call per period (%d)", n+1, len(steps))
			return false, 0
		}
		s := steps[n]
		n++
		return s.on, s.session
	}, &n
}

// gateSeq returns a gate that answers from pattern as a real feed would: each
// run of true is one play session, numbered from 1 as Feed numbers them.
func gateSeq(t *testing.T, pattern ...bool) (gate pipeline.Gate, calls *int) {
	t.Helper()
	steps := make([]gateStep, len(pattern))
	var session uint64
	for i, on := range pattern {
		if on && (i == 0 || !pattern[i-1]) {
			session++
		}
		steps[i] = gateStep{on: on, session: session}
	}
	return gateSteps(t, steps...)
}

// tonePCM returns the given number of frames of interleaved S16LE PCM at 48
// kHz with ch channels, a different sweeping tone per channel, so a dropped,
// shifted or swapped sample changes the encoded packets.
func tonePCM(frames, ch int) []byte {
	b := make([]byte, frames*ch*2)
	for i := range frames {
		n := float64(i)
		for c := range ch {
			v := int16(7000 * math.Sin(2*math.Pi*(300+150*float64(c)+n/40)*n/48000))
			binary.LittleEndian.PutUint16(b[(i*ch+c)*2:], uint16(v))
		}
	}
	return b
}

// splitPeriods cuts pcm (ch channels) into periods holding the given number of
// frames each; a short tail becomes the last period.
func splitPeriods(pcm []byte, frames, ch int) [][]byte {
	size := frames * ch * 2
	var out [][]byte
	for len(pcm) > 0 {
		n := min(size, len(pcm))
		out = append(out, pcm[:n])
		pcm = pcm[n:]
	}
	return out
}

// referenceOpus encodes pcm with a freshly built encoder in consecutive whole
// packets (opusPacketFrames), dropping a partial tail, exactly as a stage fed
// the same audio must. It fails the test on fewer than two packets, since a
// comparison with an empty or one-packet reference would pass without
// exercising the stage's framing.
func referenceOpus(t *testing.T, cfg config.Opus, pcm []byte, ch int) [][]byte {
	t.Helper()
	enc, err := opus.NewEncoder(opus.EncoderConfig{SampleRate: 48000, Channels: ch, Bitrate: cfg.EffectiveBitrate(ch)})
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	frame := make([]int16, opusPacketFrames(ch)*ch)
	buf := make([]byte, 16000) // never constrains a packet, even at the bitrate cap
	chunk := opusPacketFrames(ch) * ch * 2
	out := make([][]byte, 0, len(pcm)/chunk)
	for ; len(pcm) >= chunk; pcm = pcm[chunk:] {
		for i := range frame {
			frame[i] = int16(binary.LittleEndian.Uint16(pcm[i*2:]))
		}
		n, err := enc.Encode(frame, buf)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		out = append(out, append([]byte(nil), buf[:n]...))
	}
	if len(out) < 2 {
		t.Fatalf("reference run made %d packets, want at least 2 (feed more audio)", len(out))
	}
	return out
}

// runOpus runs an Opus stage over periods and returns copies of the payloads.
func runOpus(t *testing.T, cfg config.Opus, periods [][]byte, ch int, gate pipeline.Gate) [][]byte {
	t.Helper()
	var out [][]byte
	err := pipeline.NewOpus(cfg).Run(audio.NewFakeSource(48000, ch, periods), gate, func(f pipeline.Frame) error {
		out = append(out, append([]byte(nil), f.Payload...))
		return nil
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return out
}

// TestOpusStageArbitraryPeriodSizes pins the accumulate loop on the periods
// real capture delivers, whose size the driver negotiates: a period can end
// mid-frame, carry the rest of one frame and the start of the next, or hold
// several whole frames. For each size the stage must emit exactly what a fresh
// encoder emits for the same audio cut into whole packets.
func TestOpusStageArbitraryPeriodSizes(t *testing.T) {
	t.Parallel()
	cfg := config.Opus{Bitrate: 64000}
	for _, ch := range []int{1, 2} {
		for _, frames := range []int{441, 1024, 1500, 2881, 5761} {
			// At least three packets of audio, plus a partial tail.
			pcm := tonePCM((3*opusPacketFrames(ch)/frames+2)*frames, ch)
			want := referenceOpus(t, cfg, pcm, ch)
			got := runOpus(t, cfg, splitPeriods(pcm, frames, ch), ch, nil)
			if len(got) != len(want) {
				t.Errorf("%d ch, %d-frame periods: emitted %d frames, want %d", ch, frames, len(got), len(want))
				continue
			}
			for i := range want {
				if !bytes.Equal(got[i], want[i]) {
					t.Errorf("%d ch, %d-frame periods: frame %d differs from a fresh encoder's", ch, frames, i)
					break
				}
			}
		}
	}
}

// TestOpusStageStartsIdleThenPlays pins the usual path for a real client: the
// stream starts with no client, so the first periods are drained unencoded, and
// once a client plays the stage emits exactly what a fresh encoder emits for the
// audio from that point on. Stereo, with periods that straddle frame
// boundaries, so the channel interleave survives the idle stretch too.
func TestOpusStageStartsIdleThenPlays(t *testing.T) {
	t.Parallel()
	const ch, frames = 2, 1024
	cfg := config.Opus{Bitrate: 96000}
	periods := splitPeriods(tonePCM(8*frames, ch), frames, ch)
	gate, calls := gateSeq(t, false, false, true, true, true, true, true, true)

	got := runOpus(t, cfg, periods, ch, gate)
	if *calls != len(periods) {
		t.Errorf("gate called %d times, want %d (once per period)", *calls, len(periods))
	}
	var played []byte
	for _, p := range periods[2:] {
		played = append(played, p...)
	}
	want := referenceOpus(t, cfg, played, ch)
	if len(got) != len(want) {
		t.Fatalf("emitted %d frames, want %d (only the audio after the client started)", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("frame %d after the client started differs from a fresh encoder's", i)
		}
	}
}

// TestPCMStageSkipsInactivePeriods pins the idle gate on the L16 path: a period
// read while the gate is closed is drained (the source still reaches EOF) but
// emits nothing, and the periods read while it is open pass through intact.
func TestPCMStageSkipsInactivePeriods(t *testing.T) {
	t.Parallel()
	const rate, ch = 48000, 1
	periods := make([][]byte, 4)
	for k := range periods {
		b := make([]byte, 960*2)
		for i := range 960 {
			binary.LittleEndian.PutUint16(b[i*2:], uint16(int16(k*1000+i)))
		}
		periods[k] = b
	}
	gate, calls := gateSeq(t, false, true, false, true)

	var got []byte
	err := pipeline.NewPCM().Run(audio.NewFakeSource(rate, ch, periods), gate, func(f pipeline.Frame) error {
		for i := 0; i+1 < len(f.Payload); i += 2 {
			got = binary.LittleEndian.AppendUint16(got, binary.BigEndian.Uint16(f.Payload[i:i+2]))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if *calls != len(periods) {
		t.Errorf("gate called %d times, want %d (once per period)", *calls, len(periods))
	}
	want := append(append([]byte{}, periods[1]...), periods[3]...)
	if !bytes.Equal(got, want) {
		t.Errorf("emitted %d bytes, want exactly the two active periods (%d bytes)", len(got), len(want))
	}
}

// TestOpusStageIdleEmitsNothing pins that a stream nobody plays encodes nothing:
// with the gate closed throughout, every period is drained and no frame is
// emitted.
func TestOpusStageIdleEmitsNothing(t *testing.T) {
	t.Parallel()
	periods := splitPeriods(tonePCM(8*480, 1), 480, 1)
	gate, calls := gateSeq(t, false, false, false, false, false, false, false, false)
	frames := 0
	err := pipeline.NewOpus(config.Opus{Bitrate: 64000}).Run(audio.NewFakeSource(48000, 1, periods), gate, func(pipeline.Frame) error {
		frames++
		return nil
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if frames != 0 {
		t.Errorf("emitted %d frames with the gate closed, want 0", frames)
	}
	if *calls != len(periods) {
		t.Errorf("gate called %d times, want %d (every period drained)", *calls, len(periods))
	}
}

// TestStagesIgnoreEmptyPeriodWhileActive pins what an active stage does with
// an empty period (a zero-frame read): nothing. The fan-out sends none, but a
// Source may still return one, and a stage must not treat it as a frame
// boundary. Each stage's output must equal its output for the real
// periods alone.
func TestStagesIgnoreEmptyPeriodWhileActive(t *testing.T) {
	t.Parallel()
	t.Run("pcm", func(t *testing.T) {
		t.Parallel()
		const rate, ch, frames = 48000, 1, 960
		audioPeriods := splitPeriods(tonePCM(2*frames, ch), frames, ch)
		periods := [][]byte{audioPeriods[0], nil, audioPeriods[1]}
		var got []byte
		var dur uint32
		err := pipeline.NewPCM().Run(audio.NewFakeSource(rate, ch, periods), nil, func(f pipeline.Frame) error {
			if len(f.Payload) == 0 || f.Duration == 0 {
				t.Errorf("got an empty frame (%d bytes, duration %d), want none", len(f.Payload), f.Duration)
			}
			for i := 0; i+1 < len(f.Payload); i += 2 {
				got = binary.LittleEndian.AppendUint16(got, binary.BigEndian.Uint16(f.Payload[i:]))
			}
			dur += f.Duration
			return nil
		})
		if err != nil {
			t.Fatalf("Run: got error %v, want none", err)
		}
		if want := append(append([]byte{}, audioPeriods[0]...), audioPeriods[1]...); !bytes.Equal(got, want) {
			t.Errorf("got %d bytes of PCM, want exactly the %d bytes of the real periods", len(got), len(want))
		}
		if dur != 2*frames {
			t.Errorf("got total duration %d, want %d", dur, 2*frames)
		}
	})
	t.Run("opus", func(t *testing.T) {
		t.Parallel()
		// Half-packet periods, two per packet, with an empty period in the
		// middle of each packet: a stage that treated it as a boundary would
		// encode a partial packet.
		cfg := config.Opus{Bitrate: 64000}
		half := opusPacketFrames(1) / 2
		audioPeriods := splitPeriods(tonePCM(4*half, 1), half, 1)
		periods := [][]byte{audioPeriods[0], nil, audioPeriods[1], audioPeriods[2], nil, audioPeriods[3]}
		got := runOpus(t, cfg, periods, 1, nil)
		var all []byte
		for _, p := range audioPeriods {
			all = append(all, p...)
		}
		want := referenceOpus(t, cfg, all, 1)
		if len(got) != len(want) {
			t.Fatalf("got %d frames, want %d (the real periods alone)", len(got), len(want))
		}
		for i := range want {
			if !bytes.Equal(got[i], want[i]) {
				t.Errorf("frame %d differs from the frame for the real periods alone", i)
			}
		}
	})
}

// TestOpusStageResumesWithFreshEncoder pins the resume contract: after an idle
// stretch, the stage emits exactly what a freshly built encoder emits for the
// same post-activation PCM. That fails if the encoder is not reset (its history
// from before the gap shapes the packets) or if the partial frame accumulated
// before the gap is kept (the frame boundaries shift).
func TestOpusStageResumesWithFreshEncoder(t *testing.T) {
	t.Parallel()
	// Half-packet periods: two make one packet. Periods 0-2 are active (one
	// full packet plus a half packet left in the accumulator), 3-4 idle, and
	// 5-10 active again (three packets).
	half := opusPacketFrames(1) / 2
	periods := splitPeriods(tonePCM(11*half, 1), half, 1)
	pattern := []bool{true, true, true, false, false, true, true, true, true, true, true}
	cfg := config.Opus{Bitrate: 64000}

	gate, _ := gateSeq(t, pattern...)
	got := runOpus(t, cfg, periods, 1, gate)
	if len(got) != 4 {
		t.Fatalf("emitted %d frames, want 4 (1 before the gap, 3 after)", len(got))
	}
	var resumed []byte
	for _, p := range periods[5:] {
		resumed = append(resumed, p...)
	}
	want := referenceOpus(t, cfg, resumed, 1)
	if len(want) != 3 {
		t.Fatalf("reference run emitted %d frames, want 3", len(want))
	}
	for i, w := range want {
		if !bytes.Equal(got[1+i], w) {
			t.Errorf("frame %d after resume differs from a fresh encoder's frame %d", i+1, i+1)
		}
	}
}

// TestOpusStageNewSessionWithoutIdleGetsFreshEncoder pins the splice case: a
// teardown and the next client's PLAY can both land between two period reads,
// so the stage never sees the stream idle, only the session change. The new
// client must still get exactly what a freshly built encoder emits for the
// audio from its first period, with neither the old client's encoder history
// nor its half-filled frame.
func TestOpusStageNewSessionWithoutIdleGetsFreshEncoder(t *testing.T) {
	t.Parallel()
	// Half-packet periods: two make one packet. Periods 0-2 play in session 1
	// (one full packet plus a half packet left in the accumulator) and periods
	// 3-8 in session 2 (three packets).
	half := opusPacketFrames(1) / 2
	periods := splitPeriods(tonePCM(9*half, 1), half, 1)
	steps := make([]gateStep, len(periods))
	for i := range steps {
		steps[i] = gateStep{on: true, session: 1}
		if i >= 3 {
			steps[i].session = 2
		}
	}
	cfg := config.Opus{Bitrate: 64000}

	gate, calls := gateSteps(t, steps...)
	got := runOpus(t, cfg, periods, 1, gate)
	if *calls != len(periods) {
		t.Errorf("gate called %d times, want %d (once per period)", *calls, len(periods))
	}
	if len(got) != 4 {
		t.Fatalf("emitted %d frames, want 4 (1 in the first session, 3 in the second)", len(got))
	}
	var second []byte
	for _, p := range periods[3:] {
		second = append(second, p...)
	}
	want := referenceOpus(t, cfg, second, 1)
	if len(want) != 3 {
		t.Fatalf("reference run emitted %d frames, want 3", len(want))
	}
	for i, w := range want {
		if !bytes.Equal(got[1+i], w) {
			t.Errorf("frame %d of the second session differs from a fresh encoder's frame %d", i+1, i+1)
		}
	}
}

// TestNilGateAdmitsTaggedPeriods pins that a stage given no gate encodes
// every period it is fed, tagged with a play session or not, carrying each
// period's session and the capture time of its first sample (one period
// before the period's stamp, which marks its end) onto its first frame: a nil
// gate is no trap that silently drops a gated fan-out's audio. Each period is
// one mono Opus packet long, since a session change discards a partial packet.
func TestNilGateAdmitsTaggedPeriods(t *testing.T) {
	t.Parallel()
	base := time.Unix(1700000000, 0)
	frames := opusPacketFrames(1)
	periodDur := time.Duration(frames) * time.Second / 48000
	raw := splitPeriods(tonePCM(3*frames, 1), frames, 1)
	periods := func() []audio.Period {
		out := make([]audio.Period, len(raw))
		for i, b := range raw {
			out[i] = audio.Period{Buf: b, Frames: frames, Session: uint64(i), Captured: base.Add(time.Duration(i) * time.Second)}
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		stage pipeline.Stage
	}{
		{pipeline.CodecName(config.ModePCM), pipeline.NewPCM()},
		{pipeline.CodecName(config.ModeOpus), pipeline.NewOpus(config.Opus{Bitrate: 64000})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			seen := map[uint64]time.Time{}
			err := tc.stage.Run(audio.NewPeriodSource(48000, 1, periods()), nil, func(f pipeline.Frame) error {
				if _, ok := seen[f.Session]; !ok {
					seen[f.Session] = f.Captured
				}
				return nil
			})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			for i := range raw {
				got, ok := seen[uint64(i)]
				if !ok {
					t.Errorf("period %d (session %d): no frame emitted, want it admitted", i, i)
					continue
				}
				if want := base.Add(time.Duration(i)*time.Second - periodDur); !got.Equal(want) {
					t.Errorf("period %d: got Captured %v, want %v", i, got, want)
				}
			}
		})
	}
}

// TestStagesDropPeriodsQueuedForEarlierSession pins the fix for a stage that
// fell behind across a teardown and the next PLAY: periods the fan-out queued
// for the earlier session are dropped unencoded, so the new session starts
// with its own audio (for Opus, exactly as a fresh encoder would), and
// every frame emitted carries the gate's session and the capture time of its
// first sample (derived from its period's stamp) rather than the stage's read
// time.
func TestStagesDropPeriodsQueuedForEarlierSession(t *testing.T) {
	t.Parallel()
	// Half-packet mono periods (30 ms), two per Opus packet: periods 0-2 were
	// queued for session 1 and periods 3-8 for session 2, and the gate reports
	// session 2 for every read (the stage caught up only after the second PLAY).
	half := opusPacketFrames(1) / 2
	raw := splitPeriods(tonePCM(9*half, 1), half, 1)
	base := time.Unix(1700000000, 0)
	tagged := func() []audio.Period {
		out := make([]audio.Period, len(raw))
		for i, b := range raw {
			out[i] = audio.Period{Buf: b, Frames: half, Pos: uint64(i * half), Session: 1, Captured: base.Add(time.Duration(i) * 30 * time.Millisecond)}
			if i >= 3 {
				out[i].Session = 2
			}
		}
		return out
	}
	allOn := func() pipeline.Gate { return func() (bool, uint64) { return true, 2 } }
	type got struct {
		payloads [][]byte
		frames   []pipeline.Frame
	}
	run := func(stage pipeline.Stage) got {
		var g got
		err := stage.Run(audio.NewPeriodSource(48000, 1, tagged()), allOn(), func(f pipeline.Frame) error {
			g.payloads = append(g.payloads, append([]byte(nil), f.Payload...))
			g.frames = append(g.frames, f)
			return nil
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		return g
	}
	checkTags := func(name string, frames []pipeline.Frame) {
		t.Helper()
		// Period 3 is the first admitted; its stamp marks its end, so its first
		// sample was captured 30 ms (one period) earlier. Frame 0 must start there
		// exactly: a dropped earlier-session period contributes no frame start.
		first := base.Add(2 * 30 * time.Millisecond)
		for i, f := range frames {
			if f.Session != 2 {
				t.Errorf("%s frame %d: got session %d, want 2", name, i, f.Session)
			}
			if f.Captured.Before(first) || f.Captured.After(base.Add(time.Second)) {
				t.Errorf("%s frame %d: got Captured %v, want a queued period's capture time (from %v)", name, i, f.Captured, first)
			}
		}
		if len(frames) > 0 && !frames[0].Captured.Equal(first) {
			t.Errorf("%s frame 0: got Captured %v, want %v", name, frames[0].Captured, first)
		}
	}

	var second []byte
	for _, p := range raw[3:] {
		second = append(second, p...)
	}
	cfg := config.Opus{Bitrate: 64000}
	opusGot := run(pipeline.NewOpus(cfg))
	want := referenceOpus(t, cfg, second, 1)
	if len(opusGot.payloads) != len(want) {
		t.Fatalf("opus: emitted %d frames, want %d (only the second session's audio)", len(opusGot.payloads), len(want))
	}
	for i, w := range want {
		if !bytes.Equal(opusGot.payloads[i], w) {
			t.Errorf("opus frame %d differs from a fresh encoder's frame over the second session's audio", i)
		}
	}
	checkTags("opus", opusGot.frames)

	pcmGot := run(pipeline.NewPCM())
	var pcm []byte
	for _, p := range pcmGot.payloads {
		for i := 0; i+1 < len(p); i += 2 {
			pcm = binary.LittleEndian.AppendUint16(pcm, binary.BigEndian.Uint16(p[i:i+2]))
		}
	}
	if !bytes.Equal(pcm, second) {
		t.Errorf("pcm: emitted %d bytes, want exactly the second session's %d bytes", len(pcm), len(second))
	}
	checkTags("pcm", pcmGot.frames)
}

// TestStagesStampFramesContiguously pins that each frame's Captured and Pos
// are those of its own first sample: they advance by exactly the durations of
// the frames before it, across PCM batch splits (including an uneven last
// batch, and a period longer than one batch), Opus frames that straddle
// periods, and a period size that changes mid-stream.
func TestStagesStampFramesContiguously(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1700000000, 0)
	const base = 5000 // a stream position that is not zero
	framesDur := func(frames, rate int) time.Duration { return time.Duration(frames) * time.Second / time.Duration(rate) }
	periods := func(rate, ch int, sizes []int) []audio.Period {
		total := 0
		for _, n := range sizes {
			total += n
		}
		pcm := tonePCM(total, ch)
		out := make([]audio.Period, 0, len(sizes))
		done := 0
		for _, n := range sizes {
			pos := uint64(base + done)
			done += n
			out = append(out, audio.Period{Buf: pcm[:n*ch*2], Frames: n, Pos: pos, Captured: t0.Add(framesDur(done, rate))})
			pcm = pcm[n*ch*2:]
		}
		return out
	}
	// Sizes are multiples of 48 frames at 48 kHz and of 384 at 384 kHz, so
	// every duration is an exact number of nanoseconds.
	mixed := []int{2016, 480, 1440, 960, 336, 2016, 4032}
	for _, tc := range []struct {
		name     string
		stage    pipeline.Stage
		rate, ch int
		sizes    []int
		want     int // frames expected, or 0 for any
	}{
		{pipeline.CodecName(config.ModePCM), pipeline.NewPCM(), 48000, 2, mixed, 0},
		// A 60 ms period at 384 kHz stereo is two batches: the second starts
		// 15360 frames (one full batch) into the period.
		{pipeline.CodecName(config.ModePCM) + " 384 kHz", pipeline.NewPCM(), 384000, 2, []int{23040, 7680, 23040}, 5},
		{pipeline.CodecName(config.ModeOpus), pipeline.NewOpus(config.Opus{Bitrate: 64000}), 48000, 2, mixed, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var elapsed uint32
			frames := 0
			err := tc.stage.Run(audio.NewPeriodSource(tc.rate, tc.ch, periods(tc.rate, tc.ch, tc.sizes)), nil, func(f pipeline.Frame) error {
				if want := t0.Add(framesDur(int(elapsed), tc.rate)); !f.Captured.Equal(want) {
					t.Errorf("frame %d: got Captured %v, want %v", frames, f.Captured, want)
				}
				if want := uint64(base) + uint64(elapsed); f.Pos != want {
					t.Errorf("frame %d: got Pos %d, want %d", frames, f.Pos, want)
				}
				elapsed += f.Duration
				frames++
				return nil
			})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if tc.want > 0 && frames != tc.want {
				t.Fatalf("got %d frames, want %d", frames, tc.want)
			}
			if frames == 0 {
				t.Fatal("no frames emitted")
			}
		})
	}
}

// TestStagesLeavePositionGapAfterDroppedPeriod pins that audio the fan-out
// dropped shows up as a gap in the frames' Pos and Captured, and that an Opus
// frame never splices samples across it: the partial frame before the gap is
// discarded and the encoder carries on, as the decoder holds the last frame it
// produced.
func TestStagesLeavePositionGapAfterDroppedPeriod(t *testing.T) {
	t.Parallel()
	const rate, ch = 48000, 1
	const base = 1000 // a stream position that is not zero
	t0 := time.Unix(1700000000, 0)
	dur := func(frames int) time.Duration { return time.Duration(frames) * time.Second / rate }
	// p0 holds one whole Opus packet and half of the next; p1 (half a packet)
	// was dropped by the fan-out; p2..p5 follow, half a packet each.
	pkt := opusPacketFrames(ch)
	half := pkt / 2
	postGap := pkt + 2*half // first frame after the dropped period
	pcm := tonePCM(postGap+4*half, ch)
	periods := make([]audio.Period, 0, 5)
	for _, r := range [][2]int{{0, pkt + half}, {postGap, half}, {postGap + half, half}, {postGap + 2*half, half}, {postGap + 3*half, half}} {
		at, n := r[0], r[1]
		periods = append(periods, audio.Period{
			Buf: pcm[at*2 : (at+n)*2], Frames: n, Pos: uint64(base + at), Captured: t0.Add(dur(at + n)),
		})
	}

	run := func(t *testing.T, stage pipeline.Stage) []pipeline.Frame {
		t.Helper()
		var out []pipeline.Frame
		err := stage.Run(audio.NewPeriodSource(rate, ch, periods), nil, func(f pipeline.Frame) error {
			f.Payload = append([]byte(nil), f.Payload...)
			out = append(out, f)
			return nil
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		return out
	}
	t.Run(pipeline.CodecName(config.ModePCM), func(t *testing.T) {
		t.Parallel()
		var found bool
		for _, f := range run(t, pipeline.NewPCM()) {
			if f.Pos != uint64(base+postGap) {
				continue
			}
			found = true
			if want := t0.Add(dur(postGap)); !f.Captured.Equal(want) {
				t.Errorf("first payload after the gap: got Captured %v, want %v", f.Captured, want)
			}
		}
		if !found {
			t.Errorf("no payload at Pos %d (the first sample after the gap)", base+postGap)
		}
	})
	t.Run(pipeline.CodecName(config.ModeOpus), func(t *testing.T) {
		t.Parallel()
		cfg := config.Opus{Bitrate: 64000}
		got := run(t, pipeline.NewOpus(cfg))
		// Frame 0 is p0's first packet; the half packet after it is discarded;
		// the post-gap audio (p2..p5) is two whole packets.
		wantPos := []uint64{base, uint64(base + postGap), uint64(base + postGap + pkt)}
		wantAt := []time.Time{t0, t0.Add(dur(postGap)), t0.Add(dur(postGap + pkt))}
		if len(got) != len(wantPos) {
			t.Fatalf("got %d frames, want %d", len(got), len(wantPos))
		}
		for i, f := range got {
			if f.Pos != wantPos[i] {
				t.Errorf("frame %d: got Pos %d, want %d", i, f.Pos, wantPos[i])
			}
			if !f.Captured.Equal(wantAt[i]) {
				t.Errorf("frame %d: got Captured %v, want %v", i, f.Captured, wantAt[i])
			}
		}
		// One encoder run over the audio that was sent, no reset at the gap.
		sent := append(append([]byte(nil), pcm[:pkt*2]...), pcm[postGap*2:]...)
		for i, w := range referenceOpus(t, cfg, sent, ch) {
			if !bytes.Equal(got[i].Payload, w) {
				t.Errorf("frame %d differs from the encoder's output over the audio that was sent", i)
			}
		}
	})
}

// TestStageRunAllocsPerPeriod pins that a stage allocates nothing per period:
// a run over many more periods allocates no more than a short one. The short
// run is long enough to pass the encoder's one-time lazy allocation. Not
// parallel: AllocsPerRun counts allocations process-wide.
func TestStageRunAllocsPerPeriod(t *testing.T) {
	const rate = 48000
	gate := pipeline.Gate(func() (bool, uint64) { return true, 1 })
	emit := func(pipeline.Frame) error { return nil }
	for _, tc := range []struct {
		name       string
		stage      pipeline.Stage
		ch, frames int
	}{
		{pipeline.CodecName(config.ModePCM), pipeline.NewPCM(), 2, 2016},
		{pipeline.CodecName(config.ModeOpus) + " stereo", pipeline.NewOpus(config.Opus{Bitrate: 64000}), 2, 1440},
		{pipeline.CodecName(config.ModeOpus) + " mono", pipeline.NewOpus(config.Opus{Bitrate: 64000}), 1, 1440},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := tonePCM(tc.frames, tc.ch)
			base := time.Unix(1700000000, 0)
			mk := func(n int) []audio.Period {
				out := make([]audio.Period, n)
				for i := range out {
					out[i] = audio.Period{Buf: buf, Frames: tc.frames, Pos: uint64(i * tc.frames), Session: 1, Captured: base}
				}
				return out
			}
			run := func(periods []audio.Period) float64 {
				return testing.AllocsPerRun(10, func() {
					if err := tc.stage.Run(audio.NewPeriodSource(rate, tc.ch, periods), gate, emit); err != nil {
						t.Fatalf("Run: %v", err)
					}
				})
			}
			short, long := run(mk(20)), run(mk(120))
			if long != short {
				t.Errorf("per-period allocations: got %v extra over 100 periods, want 0", long-short)
			}
		})
	}
}

// TestPCMStageSurvivesNonPositiveRate pins that a source reporting no rate costs the
// PCM stage only the back-dating: it neither panics (a divide by zero on the
// capture goroutine) nor shifts the stamp, which stays the period's.
func TestPCMStageSurvivesNonPositiveRate(t *testing.T) {
	t.Parallel()
	stamp := time.Unix(1700000000, 0)
	var got []time.Time
	periods := []audio.Period{{Buf: tonePCM(960, 1), Frames: 960, Captured: stamp}}
	err := pipeline.NewPCM().Run(audio.NewPeriodSource(0, 1, periods), nil, func(f pipeline.Frame) error {
		got = append(got, f.Captured)
		return nil
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("no frames emitted")
	}
	for i, c := range got {
		if !c.Equal(stamp) {
			t.Errorf("frame %d: got Captured %v, want the period stamp %v", i, c, stamp)
		}
	}
}

// TestOpusStageSessionChangeRederivesFrameStart pins that a frame started
// before a session change takes no part in the new session: its first frame is
// stamped from its own first sample, not from the discarded partial frame.
func TestOpusStageSessionChangeRederivesFrameStart(t *testing.T) {
	t.Parallel()
	t1 := time.Unix(1700000000, 0)
	t2 := t1.Add(time.Second)
	pkt := opusPacketFrames(1)
	first := pkt + pkt/2
	dur := func(frames int) time.Duration { return time.Duration(frames) * time.Second / 48000 }
	pcm := tonePCM(first+pkt, 1)
	periods := []audio.Period{
		// One whole packet, then half of the next: the second is left partial.
		{Buf: pcm[:first*2], Frames: first, Session: 1, Captured: t1},
		{Buf: pcm[first*2:], Frames: pkt, Session: 2, Captured: t2},
	}
	var got []time.Time
	err := pipeline.NewOpus(config.Opus{Bitrate: 64000}).Run(audio.NewPeriodSource(48000, 1, periods), nil, func(f pipeline.Frame) error {
		got = append(got, f.Captured)
		return nil
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// The first period yields a packet stamped at its start, the second one
	// whole packet stamped at its own start.
	want := []time.Time{t1.Add(-dur(first)), t2.Add(-dur(pkt))}
	if len(got) != len(want) {
		t.Fatalf("got %d frames, want %d", len(got), len(want))
	}
	for i := range want {
		if !got[i].Equal(want[i]) {
			t.Errorf("frame %d: got Captured %v, want %v", i, got[i], want[i])
		}
	}
}

func TestSDPSpec(t *testing.T) {
	t.Parallel()
	pcm := pipeline.SDPSpec(&config.Stream{Mode: config.ModePCM}, "m", 256000, 1)
	if pcm.EncodingName != "L16" || pcm.ClockRate != 256000 || pcm.Channels != 1 || pcm.PayloadType != 96 || pcm.Ptime != 20 {
		t.Errorf("PCM spec unexpected: %+v", pcm)
	}

	op := pipeline.SDPSpec(&config.Stream{Mode: config.ModeOpus, Opus: config.Opus{Bitrate: 64000}}, "m", 48000, 1)
	if op.EncodingName != "opus" || op.ClockRate != 48000 || op.Channels != 2 || op.PayloadType != 97 {
		t.Errorf("Opus spec unexpected: %+v", op)
	}
	// ptime names the packet length the stage emits: 60 ms mono, 40 ms stereo.
	if op.Ptime != 60 {
		t.Errorf("mono Opus ptime = %d, want 60", op.Ptime)
	}
	if !strings.Contains(op.FMTP, "sprop-stereo=0") {
		t.Errorf("Opus fmtp missing sprop-stereo=0: %q", op.FMTP)
	}
	if !strings.Contains(op.FMTP, "maxaveragebitrate=64000") {
		t.Errorf("Opus fmtp missing maxaveragebitrate: %q", op.FMTP)
	}

	// A two-channel selection is signalled with sprop-stereo=1 while the rtpmap
	// stays opus/48000/2 (RFC 7587).
	stereo := pipeline.SDPSpec(&config.Stream{Mode: config.ModeOpus, Channels: []int{1, 2}}, "s", 48000, 2)
	if stereo.Channels != 2 || !strings.Contains(stereo.FMTP, "sprop-stereo=1") {
		t.Errorf("stereo Opus spec should carry sprop-stereo=1: %+v", stereo)
	}
	if strings.Contains(stereo.FMTP, "sprop-stereo=0") {
		t.Errorf("stereo Opus fmtp must not contain sprop-stereo=0: %q", stereo.FMTP)
	}
	if stereo.Ptime != 40 {
		t.Errorf("stereo Opus ptime = %d, want 40", stereo.Ptime)
	}
}

// TestPayloadTypeAndCodecName pins the centralized mode mappings and, crucially,
// asserts that SDPSpec derives its payload type and encoding name from the same
// helpers the RTP writer wiring and mDNS advertisement use, so a DESCRIBE can
// never announce a payload type or codec the stream does not actually send.
func TestPayloadTypeAndCodecName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		mode    config.Mode
		payload int
		codec   string
	}{
		{config.ModePCM, 96, "L16"},
		{config.ModeOpus, 97, "opus"},
	} {
		if got := pipeline.PayloadType(tc.mode); got != tc.payload {
			t.Errorf("PayloadType(%q) = %d, want %d", tc.mode, got, tc.payload)
		}
		if got := pipeline.CodecName(tc.mode); got != tc.codec {
			t.Errorf("CodecName(%q) = %q, want %q", tc.mode, got, tc.codec)
		}
		spec := pipeline.SDPSpec(&config.Stream{Mode: tc.mode}, "m", 48000, 1)
		if spec.PayloadType != pipeline.PayloadType(tc.mode) {
			t.Errorf("SDPSpec payload %d != PayloadType %d for %q", spec.PayloadType, pipeline.PayloadType(tc.mode), tc.mode)
		}
		if spec.EncodingName != pipeline.CodecName(tc.mode) {
			t.Errorf("SDPSpec encoding %q != CodecName %q for %q", spec.EncodingName, pipeline.CodecName(tc.mode), tc.mode)
		}
	}
}

// TestSDPSpecOpusDefaultBitrate asserts a stream with no configured bitrate
// advertises the per-channel default (128 kbps per channel) rather than none.
func TestSDPSpecOpusDefaultBitrate(t *testing.T) {
	t.Parallel()
	mono := pipeline.SDPSpec(&config.Stream{Mode: config.ModeOpus, Channels: []int{1}}, "m", 48000, 1)
	if !strings.Contains(mono.FMTP, "maxaveragebitrate=128000") {
		t.Errorf("mono fmtp = %q, want maxaveragebitrate=128000", mono.FMTP)
	}
	stereo := pipeline.SDPSpec(&config.Stream{Mode: config.ModeOpus, Channels: []int{1, 2}}, "m", 48000, 2)
	if !strings.Contains(stereo.FMTP, "maxaveragebitrate=256000") {
		t.Errorf("stereo fmtp = %q, want maxaveragebitrate=256000", stereo.FMTP)
	}
}
