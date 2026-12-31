package filesource

import (
	"bytes"
	"io"
	"testing"
	"testing/synctest"
)

type panickingReader struct{}

func (panickingReader) Read(p []byte) (int, error) {
	// Leave garbage behind as a decoder that panics partway through a
	// period might. The next file must overwrite it.
	for i := range p {
		p[i] = 0xff
	}
	panic("/private/recording.wav")
}

func TestReadContinuesAfterDecoderPanic(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first := ramp(periodFrames/2, 1)
	next := noise(periodFrames, 1)
	writeFile(t, dir, "a.wav", wavBytes(t, testRate, 1, 16, first))
	writeFile(t, dir, "b.wav", wavBytes(t, testRate, 1, 16, next))

	synctest.Test(t, func(t *testing.T) {
		var rec recorder
		s, err := Open(cfgFor(dir, &rec))
		if err != nil {
			t.Fatal(err)
		}
		defer closeQuiet(s)
		if s.cur == nil || s.primed != len(first) {
			t.Fatalf("got decoder %T and %d primed bytes, want an active decoder and %d bytes", s.cur, s.primed, len(first))
		}
		old := s.dec.wav
		s.cur = panickingReader{}
		if got := readN(t, s, 1); !bytes.Equal(got, append(first, next[:len(first)]...)) {
			t.Fatal("want the primed samples followed by the start of b.wav")
		}
		if s.dec.wav == old {
			t.Fatal("reused the decoder after a panic")
		}
		if lines := rec.all(); len(lines) != 1 || lines[0] != "filesource: a.wav: decoder panicked" {
			t.Fatalf("logged %q, want one line naming only the skipped file and reason", lines)
		}
	})
}

func TestDecoderPanicDuringOpen(t *testing.T) {
	t.Parallel()
	wav := wavBytes(t, testRate, 1, 16, ramp(periodFrames, 1))
	var d decoders
	// Exercise both construction and Reset with a reader that panics
	// while the WAV decoder parses the header.
	for _, reset := range []bool{false, true} {
		if reset {
			if _, _, _, err := d.open("good.wav", bytes.NewReader(wav)); err != nil {
				t.Fatal(err)
			}
		}
		r, rate, channels, err := d.open("bad.wav", panickingReader{})
		if err == nil || err.Error() != "decoder panicked" || r != nil || rate != 0 || channels != 0 || d.wav != nil {
			t.Fatalf("reset=%t: got (%T, %d, %d, %v), cached=%t, want only a decoder panic error", reset, r, rate, channels, err, d.wav != nil)
		}
	}
}

func TestPrimingPanicSkipsFileBeforeFixingChannels(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pcm := ramp(periodFrames, 1)
	wav := wavBytes(t, testRate, 1, 16, pcm)
	path := writeFile(t, dir, "bad.wav", wav)
	f, err := openFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	// Supply a complete header, then panic on the first audio read.
	src := &Source{cfg: cfgFor(dir, &recorder{}), periodFrames: periodFrames, name: "bad.wav", file: f}
	header := io.LimitReader(f, int64(len(wav)-len(pcm)))
	sk, played, err := src.tryDecode(io.MultiReader(header, panickingReader{}))
	if err != nil || played || sk != (Skip{Name: "bad.wav", Reason: "decoder panicked", Class: SkipUndecodable}) {
		t.Fatalf("got (%+v, %t, %v), want an undecodable skip", sk, played, err)
	}
	if src.channels != 0 || src.primed != 0 || src.cur != nil || src.dec.wav != nil || src.file != nil {
		t.Fatal("priming panic left geometry, audio, decoder or file behind")
	}
	if _, err := f.Stat(); err == nil {
		t.Fatal("skipped file still open")
	}
}
