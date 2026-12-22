package pipeline

import (
	"log"
	"time"
)

// A stream whose encoder gets too little CPU falls behind until the queue in
// front of its stage is full and audio is lost. The Opus stage lowers the
// encoder's complexity before that, since slightly lower quality for a while is
// better than a gap.
const (
	// opusComplexity is what every play session starts at, opusComplexityBehind
	// what a stream that is behind is encoded at.
	opusComplexity       = 10
	opusComplexityBehind = 4
	// opusBehind is how far behind a stream has to be to switch down. After a
	// gap in delivery a capture stamp can be early by one capture buffer, about
	// 2 s for the largest the appliance asks for, and that alone must not switch
	// a stream that keeps up.
	opusBehind = 3 * time.Second
	// opusCaughtUp is how close behind a stream has to be to switch back.
	opusCaughtUp = 500 * time.Millisecond
	// complexityLogEvery is the least time between two logged switches down of
	// one stream. A load that only the lower complexity can carry switches a
	// stream back and forth, seconds apart, for as long as it lasts.
	complexityLogEvery = 10 * time.Minute
)

// complexitySwitch lowers the complexity of one running encoder while its
// stream is behind. Only the stage's goroutine uses it.
type complexitySwitch struct {
	enc     opusEncoder
	name    string // the stream, for the log
	current int    // the complexity last asked for
	lowered int    // how often it asked for the lower one
	// logAt is when a switch down was last logged. logged reports whether the
	// latest one was, so the switch back is logged with it or not at all.
	logAt  time.Time
	logged bool
}

// follow sets the complexity for a period read behind after it was captured.
// Between opusCaughtUp and opusBehind it stays as it is, except that the first
// period of a new play session does not keep an earlier session's lower one.
func (c *complexitySwitch) follow(behind time.Duration, newSession bool) {
	want := c.current
	switch {
	case behind > opusBehind:
		want = opusComplexityBehind
	case behind < opusCaughtUp || newSession:
		want = opusComplexity
	}
	if want == c.current {
		return
	}
	// Noted even if the encoder refuses it: the stream goes on at the complexity
	// it had, and the refusal is not repeated every period.
	c.current = want
	if err := c.enc.SetComplexity(want); err != nil {
		log.Printf("%s: cannot change the Opus complexity to %d: %v", c.name, want, err)
		return
	}
	behind = behind.Round(100 * time.Millisecond)
	if want == opusComplexityBehind {
		c.lowered++
		now := time.Now()
		c.logged = now.Sub(c.logAt) >= complexityLogEvery
		if c.logged {
			c.logAt = now
			log.Printf("%s: %v behind, lowering the Opus complexity to %d until it has caught up (total: %d, logged at most every %v)", c.name, behind, want, c.lowered, complexityLogEvery)
		}
	} else if c.logged {
		log.Printf("%s: %v behind, Opus complexity back to %d", c.name, behind, want)
	}
}
