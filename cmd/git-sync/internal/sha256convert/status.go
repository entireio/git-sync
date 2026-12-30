package sha256convert

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

// ANSI styles for the status lines. They are written only when status.color
// is set, which requires a terminal.
const (
	styleGreen  = "\x1b[32m"
	styleRed    = "\x1b[31m"
	styleYellow = "\x1b[33m"
	styleDim    = "\x1b[2m"
	styleReset  = "\x1b[0m"
)

// quickPhase is how long a phase may take before its line shows the time.
const quickPhase = 100 * time.Millisecond

// spinnerFrames animate the line of the running phase on a terminal.
var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// status prints one line per phase of a conversion. On a terminal the
// running phase is redrawn in place with a spinner and the time so far,
// and replaced by its outcome line when it ends. Elsewhere only outcome
// lines are written, so logs stay free of control sequences.
type status struct {
	out io.Writer
	// live redraws the running phase in place. It needs a terminal that
	// nothing else writes to, so verbose runs turn it off.
	live  bool
	color bool
	// counts adds the live object counts of --progress to the running line.
	counts bool
	now    func() time.Time
	// width returns the terminal's width in columns, or 0 when unknown.
	// The running line is cut to fit, since clearing it rewrites only the
	// last screen row of a line that wrapped.
	width func() int

	mu      sync.Mutex
	current *phase
}

// newStatus returns a status writing to out. Live redraws are on when out
// is a terminal that handles cursor control, so not when TERM is dumb.
// Colour also needs NO_COLOR unset.
func newStatus(out io.Writer, counts bool) *status {
	capable := isTTY(out) && os.Getenv("TERM") != "dumb"
	return &status{
		out:    out,
		live:   capable,
		color:  capable && os.Getenv("NO_COLOR") == "",
		counts: counts,
		now:    time.Now,
		width:  func() int { return terminalWidth(out) },
	}
}

// terminalWidth returns the width of the terminal out writes to, or 0.
func terminalWidth(out io.Writer) int {
	f, ok := out.(*os.File)
	if !ok {
		return 0
	}
	w, _, err := term.GetSize(int(f.Fd()))
	if err != nil {
		return 0
	}
	return w
}

// phase is one step of the conversion, reported with a single line.
type phase struct {
	s     *status
	label string
	start time.Time
	stop  func()
}

// begin starts a phase. label describes it while it runs. counts, when
// not nil and --progress is set, renders the live object counts shown
// beside it.
func (s *status) begin(label string, counts func() string) *phase {
	p := &phase{s: s, label: label, start: s.now()}
	s.mu.Lock()
	s.current = p
	s.mu.Unlock()
	if s.live {
		if !s.counts {
			counts = nil
		}
		p.stop = s.spin(p, counts)
	}
	return p
}

// beginQuiet starts a phase with no live line, for a step that may hand
// the terminal to another program, such as gpg asking for a passphrase.
func (s *status) beginQuiet(label string) *phase {
	p := &phase{s: s, label: label, start: s.now()}
	s.mu.Lock()
	s.current = p
	s.mu.Unlock()
	return p
}

// done ends the phase with a success line.
func (p *phase) done(msg string) {
	p.end(p.s.paint(styleGreen, "✓"), msg)
}

// fail ends the phase with a failure line.
func (p *phase) fail(msg string) {
	p.end(p.s.paint(styleRed, "✗"), msg)
}

func (p *phase) end(mark, msg string) {
	if p.stop != nil {
		p.stop()
		p.stop = nil
	}
	s := p.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != p {
		return
	}
	s.current = nil
	line := mark + " " + msg
	if elapsed := s.now().Sub(p.start); elapsed >= quickPhase {
		line += " " + s.paint(styleDim, "("+formatElapsed(elapsed)+")")
	}
	fmt.Fprintln(s.out, line)
}

// abort marks the running phase, if any, as failed. Run calls it on every
// return, so a phase an error cut short does not leave a spinner behind.
func (s *status) abort(err error) {
	s.mu.Lock()
	p := s.current
	s.mu.Unlock()
	if p == nil || err == nil {
		return
	}
	p.fail(p.label)
}

// note prints a plain line under the running phase, for a step that has no
// live line, such as each tag signed before gpg may ask for a passphrase.
func (s *status) note(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprintln(s.out, "    "+msg)
}

// checks lists verification results under the phase line that ran them.
// A detail spanning several lines keeps its continuation lines aligned.
func (s *status) checks(checks []Check) {
	width := 0
	for _, c := range checks {
		width = max(width, len(c.Name))
	}
	indent := strings.Repeat(" ", 4+2+width+2)
	for _, c := range checks {
		mark := s.paint(styleGreen, "✓")
		switch {
		case !c.OK:
			mark = s.paint(styleRed, "✗")
		case c.Skipped:
			mark = s.paint(styleYellow, "○")
		}
		detail := strings.ReplaceAll(strings.TrimRight(c.Detail, "\n"), "\n", "\n"+indent)
		fmt.Fprintf(s.out, "    %s %-*s  %s\n", mark, width, c.Name, detail)
	}
}

// spin redraws p's line until the returned function is called.
func (s *status) spin(p *phase, counts func() string) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	render := func(frame int) {
		text := ""
		if counts != nil {
			text = counts()
		}
		line := s.runningLine(spinnerFrames[frame%len(spinnerFrames)], p.label, text, s.now().Sub(p.start))
		fmt.Fprintf(s.out, "\r\x1b[K%s", line)
	}
	go func() {
		defer close(done)
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for frame := 0; ; frame++ {
			select {
			case <-stop:
				fmt.Fprint(s.out, "\r\x1b[K")
				return
			case <-t.C:
				render(frame)
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// runningLine renders the line of a running phase: the spinner frame, the
// label, the counts when there are any, and the time so far. The label and
// counts are cut short so the line fits on one terminal row.
func (s *status) runningLine(frame, label, counts string, elapsed time.Duration) string {
	body := label
	if counts != "" {
		body += ": " + counts
	}
	suffix := "(" + formatElapsed(elapsed) + ")"
	if width := s.width(); width > 0 {
		// The frame, two spaces and the suffix are fixed. The last column
		// stays free, since some terminals wrap on writing to it.
		avail := width - 1 - utf8.RuneCountInString(frame) - 2 - len(suffix)
		if runes := []rune(body); len(runes) > avail {
			body = ""
			if avail > 1 {
				body = string(runes[:avail-1]) + "…"
			}
		}
	}
	return s.paint(styleYellow, frame) + " " + body + " " + s.paint(styleDim, suffix)
}

func (s *status) paint(style, text string) string {
	if !s.color {
		return text
	}
	return style + text + styleReset
}

// formatElapsed renders d with one decimal under ten seconds and in whole
// seconds above, the precision a person reading a progress line can use.
func formatElapsed(d time.Duration) string {
	switch {
	case d < 10*time.Second:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Round(time.Second).Seconds()))
	case d < time.Hour:
		d = d.Round(time.Second)
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		d = d.Round(time.Second)
		return fmt.Sprintf("%dh%02dm%02ds", int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60)
	}
}

// formatCount renders n with thousands separators.
func formatCount(n int) string {
	digits := strconv.Itoa(n)
	if n < 0 || len(digits) <= 3 {
		return digits
	}
	var b strings.Builder
	lead := len(digits) % 3
	if lead > 0 {
		b.WriteString(digits[:lead])
	}
	for i := lead; i < len(digits); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(digits[i : i+3])
	}
	return b.String()
}

// plural renders n followed by the singular or plural noun.
func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return formatCount(n) + " " + many
}
