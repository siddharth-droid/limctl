package claudelimits

import (
	"io"
	"os"
	"time"
)

const (
	// patience bounds the wait for input that never comes. It does not apply with -pass: the user's own status
	// line would have waited too, and must not be given half a document.
	patience = 2 * time.Second
	// recording bounds the work that is not part of the user's own status line. It normally takes a few
	// milliseconds. On Windows a virus scanner can hold up a new file for much longer. Only the status line
	// waits for it, not Claude Code.
	recording = 2 * time.Second
)

// testRecordDelay stands in for a disk that does not answer.
var testRecordDelay time.Duration

// Tap is what the status line command runs: `limctl statusline [-pass] FILE`. With -pass it first hands its
// input on, byte for byte, to the user's own status line. Whatever goes wrong, it says nothing and succeeds,
// because its output and its result would show up in Claude Code.
func Tap(args []string, in io.Reader, out io.WriteCloser) {
	defer func() { _ = recover() }()
	ignoreBrokenPipe()
	pass := len(args) > 0 && args[0] == "-pass"
	if pass {
		args = args[1:]
	} else {
		time.AfterFunc(patience, func() { os.Exit(0) })
	}
	keep := &head{}
	var to io.Writer = keep
	if pass {
		to = io.MultiWriter(keep, &carryOn{w: out})
	}
	_, _ = io.Copy(to, in)
	_ = out.Close() // the user's status line need not wait for the rest
	if len(args) != 1 || keep.over {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		time.Sleep(testRecordDelay)
		_ = record(args[0], keep.b, time.Now())
	}()
	select {
	case <-done:
	case <-time.After(recording):
	}
}

// head keeps the input, up to a limit.
type head struct {
	b    []byte
	over bool
}

func (h *head) Write(p []byte) (int, error) {
	if len(h.b)+len(p) > maxInput {
		h.over = true
	} else {
		h.b = append(h.b, p...)
	}
	return len(p), nil
}

// carryOn stops writing after the first error, but lets the reading go on.
type carryOn struct {
	w      io.Writer
	broken bool
}

func (c *carryOn) Write(p []byte) (int, error) {
	if !c.broken {
		_, err := c.w.Write(p)
		c.broken = err != nil
	}
	return len(p), nil
}
