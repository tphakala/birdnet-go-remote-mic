//go:build linux

package main

import (
	"strings"
	"testing"
	"time"

	"github.com/tphakala/birdnet-go-remote-mic/internal/audio"
	"github.com/tphakala/birdnet-go-remote-mic/internal/config"
	"github.com/tphakala/birdnet-go-remote-mic/internal/pipeline"
	"github.com/tphakala/birdnet-go-remote-mic/internal/rtspserver"
)

// TestFanoutStreamsWiresFeedAndDrops pins the production fan-out wiring: each
// stream's consumer carries that stream's path for the drop log, counts drops
// into that stream's counter and follows that stream's own feed, so an idle
// stream is gated and a playing one is not.
func TestFanoutStreamsWiresFeedAndDrops(t *testing.T) {
	t.Parallel()
	streams := []*streamRuntime{
		{stream: config.Stream{Path: "/one"}, frames: rtspserver.NewFeed()},
		{stream: config.Stream{Path: "/two"}, frames: rtspserver.NewFeed()},
	}
	out := fanoutStreams(streams)
	if len(out) != len(streams) {
		t.Fatalf("got %d fan-out streams, want %d", len(out), len(streams))
	}
	for i := range out {
		if got, want := out[i].Path, streams[i].stream.Path; got != want {
			t.Errorf("stream %d: got Path %q, want %q", i, got, want)
		}
		if got, want := out[i].Dropped, &streams[i].stageDropped; got != want {
			t.Errorf("stream %d: got Dropped %p, want the stream's own counter %p", i, got, want)
		}
		if out[i].Gate == nil {
			t.Fatalf("stream %d: got a nil Gate, want the stream feed's", i)
		}
		if got, _ := out[i].Gate(); got {
			t.Errorf("stream %d: got an active Gate with no client playing, want inactive", i)
		}
	}
	sub, err := streams[1].frames.Subscribe()
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()
	on0, _ := out[0].Gate()
	on1, s1 := out[1].Gate()
	if _, want := streams[1].frames.Session(); on0 || !on1 || s1 != want {
		t.Errorf("after stream 1 plays: got Gate() %v, (%v, %d), want false, (true, %d)", on0, on1, s1, want)
	}
}

// TestBuildStagePayloadType locks the RTP payload type buildStage assigns to the
// track to the same pipeline.PayloadType the SDP is built from, so the writer
// and the DESCRIBE response cannot drift apart per mode.
func TestBuildStagePayloadType(t *testing.T) {
	for _, mode := range []config.Mode{config.ModePCM, config.ModeOpus} {
		_, payloadType := buildStage("mic", &config.Stream{Mode: mode, Opus: config.Opus{Bitrate: 64000}})
		if want := pipeline.PayloadType(mode); payloadType != want {
			t.Errorf("buildStage(%q) payloadType = %d, want %d", mode, payloadType, want)
		}
	}
}

// TestBuildStageNamesStreamInLog pins that the Opus stage's complexity log
// names the device and the stream as the other per-stream log lines do.
func TestBuildStageNamesStreamInLog(t *testing.T) {
	// Not parallel: it swaps the process-wide log output.
	out := captureLog(t)
	stage, _ := buildStage("mic", &config.Stream{Path: "/bird", Mode: config.ModeOpus})
	late := audio.Period{Buf: make([]byte, 5760), Frames: 2880, Captured: time.Now().Add(-time.Minute)}
	if err := stage.Run(audio.NewPeriodSource(48000, 1, []audio.Period{late}), nil, func(pipeline.Frame) error { return nil }); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if want := "mic (/bird): "; !strings.Contains(out.String(), want) {
		t.Errorf("got log %q, want it to name the device and the stream as %q", out.String(), want)
	}
}
