package pipeline

import (
	"log"
	"time"
)

// A stream whose encoder gets too little CPU falls behind until the queue in
// front of its stage is full and audio is lost. The Opus stage lowers the
// encoder's complexity once a stream is well behind, since slightly lower
// quality for a while is better than a gap.
const (
	// opusComplexity is what a stream that keeps up is encoded at,
	// opusComplexityBehind what one that is behind is encoded at.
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
	current int    // the encoder's complexity
	lowered int    // how often it was lowered
	// logged reports whether the log has the stream at the lower complexity, and
	// logAt when it last said so.
	logged bool
	logAt  time.Time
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
	// go-opus takes any complexity from 1 to 10. If it refused one, a later period
	// would ask again.
	if want != c.current && c.enc.SetComplexity(want) == nil {
		c.current = want
		if want == opusComplexityBehind {
			c.lowered++
		}
	}
	c.logState(behind)
}

// logState logs that the stream is at the lower complexity, at most once per
// complexityLogEvery, and its return from there if that was logged. One that the
// limit held back is logged later if the stream is still there.
func (c *complexitySwitch) logState(behind time.Duration) {
	low := c.current == opusComplexityBehind
	if low == c.logged {
		return
	}
	if !low {
		c.logged = false
		log.Printf("%s: %v behind, Opus complexity back to %d", c.name, behind.Round(100*time.Millisecond), c.current)
		return
	}
	now := time.Now()
	if now.Sub(c.logAt) < complexityLogEvery {
		return
	}
	c.logged, c.logAt = true, now
	log.Printf("%s: %v behind, Opus complexity at %d until it has caught up (total: %d, logged at most every %v)", c.name, behind.Round(100*time.Millisecond), c.current, c.lowered, complexityLogEvery)
}
