package status

import (
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/pterm/pterm"
)

// spinnerDelay is how long each frame of spinnerSequence shows.
const spinnerDelay = 200 * time.Millisecond

// spinner redraws one line in place until it is resolved. Its frames
// and its final line go through one lock, and resolving it waits for
// the drawing goroutine to exit, so no frame lands after the final
// line. (pterm's SpinnerPrinter reads its active flag without a lock
// and can draw a frame after it stops.)
type spinner struct {
	w     io.Writer
	start time.Time
	stop  chan struct{}
	done  chan struct{}

	mu   sync.Mutex
	text string
}

func startSpinner(w io.Writer, text string) *spinner {
	s := &spinner{
		w:     w,
		start: time.Now(),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
		text:  text,
	}
	go s.run()
	return s
}

func (s *spinner) run() {
	defer close(s.done)
	tick := time.NewTicker(spinnerDelay)
	defer tick.Stop()
	for frame := 0; ; frame++ {
		s.draw(spinnerSequence[frame%len(spinnerSequence)])
		select {
		case <-s.stop:
			return
		case <-tick.C:
		}
	}
}

func (s *spinner) draw(seq string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	timer := " (" + time.Since(s.start).Round(time.Second).String() + ")"
	fmt.Fprint(s.w, "\r\033[K"+pterm.FgLightCyan.Sprint(seq)+" "+pterm.FgLightWhite.Sprint(s.text)+pterm.FgGray.Sprint(timer))
}

// setText changes the label the next frame shows.
func (s *spinner) setText(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.text = text
}

// resolve stops the spinner and replaces its line with p's rendering
// of msg.
func (s *spinner) resolve(p pterm.PrefixPrinter, msg string) {
	close(s.stop)
	<-s.done
	fmt.Fprint(s.w, "\r\033[K"+p.Sprint(msg)+"\n")
}
