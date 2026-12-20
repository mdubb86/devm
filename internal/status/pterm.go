package status

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/pterm/pterm"
)

// PtermReporter renders a single-line spinner that replaces in place,
// with ✓/✗ checkmarks on step completion. Uses pterm for colours and
// the finished rows' prefixes.
type PtermReporter struct {
	out io.Writer
	// spinnerOut is where the spinner renders: os.Stdout (see Clear).
	spinnerOut io.Writer

	mu       sync.Mutex
	spinner  *spinner
	curLabel string    // label of the active spinner (for finalize)
	curStart time.Time // when the active spinner began
	total    int       // total counted steps (set via SetTotal)
	count    int       // index of the most recent counted step
}

func newPtermReporter(out io.Writer) *PtermReporter {
	return &PtermReporter{out: out, spinnerOut: os.Stdout}
}

// Prefix text is the bare glyph — no leading space. pterm's
// PrefixPrinter wraps it with one space on each side ("  PREFIX  "),
// which puts the glyph at the same column as the spinnerSequence char
// (which itself has one leading space). With a leading space in the
// prefix text, pterm rendered `  ✓  ` (5 chars) while the spinner
// rendered ` ⠋ ` (3 chars) — labels visibly shifted between running
// and finalized rows.
var (
	successPrefix = pterm.PrefixPrinter{
		MessageStyle: pterm.NewStyle(pterm.FgDefault),
		Prefix: pterm.Prefix{
			Style: pterm.NewStyle(pterm.FgGreen),
			Text:  "✓",
		},
	}
	failPrefix = pterm.PrefixPrinter{
		MessageStyle: pterm.NewStyle(pterm.FgDefault),
		Prefix: pterm.Prefix{
			Style: pterm.NewStyle(pterm.FgRed),
			Text:  "✗",
		},
	}
	// leftPrefix is a blank glyph: a row Leave ends, neither done nor
	// failed, still lines up with the others.
	leftPrefix = pterm.PrefixPrinter{
		MessageStyle: pterm.NewStyle(pterm.FgDefault),
		Prefix:       pterm.Prefix{Style: pterm.NewStyle(pterm.FgDefault), Text: " "},
	}
)

// One leading + one trailing space per spinner frame so BOTH the
// glyph column AND the message column line up with what pterm's
// PrefixPrinter emits on finished rows:
//
//	PrefixPrinter.Sprint → " " + glyph + " " + " " + message
//	                       = " ✓  message"   (glyph col 2, msg col 5)
//	spinner frame        → " ⠋ " + " " + message
//	                       = " ⠋  message"   (glyph col 2, msg col 5)
//
// so the running ⠋ doesn't visually jump as it resolves to ✓/✗.
var spinnerSequence = []string{" ⠋ ", " ⠙ ", " ⠹ ", " ⠸ ", " ⠼ ", " ⠴ ", " ⠦ ", " ⠧ ", " ⠇ ", " ⠏ "}

// finalizeLocked resolves the active spinner as ✓ with elapsed time
// (only for steps that took >= 1s — sub-second times are noise).
func (r *PtermReporter) finalizeLocked() {
	if r.spinner == nil {
		return
	}
	elapsed := time.Since(r.curStart)
	final := r.curLabel
	if elapsed >= time.Second {
		final += " " + pterm.FgGray.Sprintf("(%s)", formatElapsed(elapsed))
	}
	r.spinner.resolve(successPrefix, final)
	r.spinner = nil
}

// startSpinnerLocked finalizes any active spinner with ✓ and starts a new one.
func (r *PtermReporter) startSpinnerLocked(label string) {
	r.finalizeLocked()
	r.curLabel = label
	r.curStart = time.Now()
	r.spinner = startSpinner(r.spinnerOut, label)
}

func (r *PtermReporter) Start(msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.spinner != nil {
		// Already running — just update text. Timer keeps ticking.
		r.curLabel = msg
		r.spinner.setText(msg)
		return
	}
	r.startSpinnerLocked(msg)
}

func (r *PtermReporter) SetTotal(total int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total = total
}

func (r *PtermReporter) Step(desc string, counted bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var label string
	if counted {
		r.count++
		label = fmt.Sprintf("[%d/%d] %s", r.count, r.total, desc)
	} else {
		label = desc
	}
	r.startSpinnerLocked(label)
}

func (r *PtermReporter) Fail() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.spinner == nil {
		return
	}
	elapsed := time.Since(r.curStart)
	final := r.curLabel
	if elapsed >= time.Second {
		final += " " + pterm.FgGray.Sprintf("(%s)", formatElapsed(elapsed))
	}
	r.spinner.resolve(failPrefix, final)
	r.spinner = nil
}

// Leave ends the active spinner with its label and no mark.
func (r *PtermReporter) Leave() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.spinner == nil {
		return
	}
	r.spinner.resolve(leftPrefix, r.curLabel)
	r.spinner = nil
}

func (r *PtermReporter) Info(msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finalizeLocked()
	pterm.FgGray.Println("[devm] " + msg)
}

func (r *PtermReporter) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finalizeLocked()
}

// Clear emits ANSI escape codes to clear the visible terminal region
// and home the cursor. Scrollback is preserved (use \033[3J if you
// ever want to wipe scrollback too).
//
//	\033[H — cursor home
//	\033[2J — erase entire display (visible region)
//
// Writes to os.Stdout, where the spinner renders, rather than
// os.Stderr: the kernel doesn't order writes across separate fds.
func (r *PtermReporter) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finalizeLocked()
	fmt.Fprint(os.Stdout, "\033[H\033[2J")
}

// formatElapsed renders a duration in the format we want for the UX:
//
//	< 60s  → "12.3s"
//	>= 60s → "1m23s"
func formatElapsed(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	m := int(d / time.Minute)
	s := int((d % time.Minute) / time.Second)
	return fmt.Sprintf("%dm%02ds", m, s)
}
