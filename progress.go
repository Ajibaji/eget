package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

// Progress renders the state of one or more concurrent tasks. On a terminal,
// running tasks are drawn as a live area of spinners and progress bars that
// is redrawn in place; when a task finishes it is printed once as a permanent
// line above the live area. Elsewhere only the permanent lines are printed.
type Progress struct {
	mu      sync.Mutex
	out     io.Writer
	tty     bool
	color   bool
	quiet   bool // only report failures
	tasks   []*Task
	drawn   int // lines currently occupied by the live area
	paused  bool
	frame   int
	started time.Time
	stop    chan struct{}
	done    chan struct{}

	// Verbs name the outcomes in the summary: done, skipped, failed.
	Verbs [3]string
}

type taskState int

const (
	taskWaiting taskState = iota
	taskRunning
	taskDone
	taskSkipped
	taskFailed
)

// Task is a unit of work shown by a Progress. All methods are safe to call
// from multiple goroutines.
type Task struct {
	p         *Progress
	name      string
	state     taskState
	committed bool
	phase     string
	msg       string
	notes     []string
	total     int64
	done      int64
	start     time.Time
	end       time.Time
	dlStart   time.Time
	dlEnd     time.Time

	// download rate, smoothed across redraws
	rate     float64
	lastDone int64
	lastTime time.Time
}

var spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func NewProgress(f *os.File, quiet bool) *Progress {
	tty := term.IsTerminal(int(f.Fd()))
	return &Progress{
		out:   f,
		tty:   tty && !quiet,
		color: tty && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb",
		quiet: quiet,
		Verbs: [3]string{"done", "skipped", "failed"},
	}
}

// Start begins redrawing the live area. Stop must be called when done.
func (p *Progress) Start() {
	p.started = time.Now()
	if !p.tty {
		return
	}
	p.stop = make(chan struct{})
	p.done = make(chan struct{})
	fmt.Fprint(p.out, "\x1b[?25l") // hide the cursor

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() {
		defer close(p.done)
		defer signal.Stop(sig)
		tick := time.NewTicker(80 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				p.mu.Lock()
				p.frame++
				p.render()
				p.mu.Unlock()
			case <-sig:
				p.mu.Lock()
				p.clear()
				fmt.Fprint(p.out, "\x1b[?25h")
				p.mu.Unlock()
				os.Exit(130)
			case <-p.stop:
				return
			}
		}
	}()
}

// Stop draws the final state and, with more than one task, a summary line.
func (p *Progress) Stop() {
	if p.stop != nil {
		close(p.stop)
		<-p.done
		p.stop = nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.render()
	p.clear()
	if p.tty {
		fmt.Fprint(p.out, "\x1b[?25h")
	}
	if len(p.tasks) > 1 && !p.quiet {
		fmt.Fprintln(p.out, p.summary(true))
	}
}

// Abort removes the live area without committing running tasks, so that a
// fatal error message can be printed in its place.
func (p *Progress) Abort() {
	if p.stop != nil {
		close(p.stop)
		<-p.done
		p.stop = nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clear()
	if p.tty {
		fmt.Fprint(p.out, "\x1b[?25h")
	}
}

func (p *Progress) Add(name string) *Task {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := &Task{p: p, name: name}
	p.tasks = append(p.tasks, t)
	return t
}

// Log prints a permanent line above the live area.
func (p *Progress) Log(format string, args ...interface{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.quiet {
		return
	}
	p.clear()
	fmt.Fprintf(p.out, strings.TrimSuffix(format, "\n")+"\n", args...)
	p.render()
}

// LogWriter returns a writer whose lines are printed with Log.
func (p *Progress) LogWriter() io.Writer {
	return &lineWriter{fn: func(s string) { p.Log("%s", s) }}
}

// Pause clears the live area and stops redrawing until Resume, so that the
// terminal can be used for a prompt.
func (p *Progress) Pause() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.render() // commit anything that finished
	p.clear()
	p.paused = true
}

func (p *Progress) Resume() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.paused = false
	p.render()
}

// Failed reports how many tasks have failed.
func (p *Progress) Failed() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, t := range p.tasks {
		if t.state == taskFailed {
			n++
		}
	}
	return n
}

func (t *Task) update(fn func()) {
	t.p.mu.Lock()
	defer t.p.mu.Unlock()
	fn()
}

// Phase sets what the task is doing, e.g. "downloading", and marks it running.
func (t *Task) Phase(phase string) {
	t.update(func() {
		if t.state == taskWaiting {
			t.state = taskRunning
			t.start = time.Now()
		}
		if phase == "downloading" && t.dlStart.IsZero() {
			t.dlStart = time.Now()
			t.lastTime = t.dlStart
		} else if phase != "downloading" && !t.dlStart.IsZero() && t.dlEnd.IsZero() {
			t.dlEnd = time.Now()
		}
		t.phase = phase
	})
}

// Total sets the number of bytes to download; -1 means unknown.
func (t *Task) Total(n int64) {
	t.update(func() { t.total = n })
}

// Write counts downloaded bytes.
func (t *Task) Write(b []byte) (int, error) {
	t.update(func() { t.done += int64(len(b)) })
	return len(b), nil
}

// Note attaches a message that is printed below the task once it finishes.
func (t *Task) Note(msg string) {
	t.update(func() { t.notes = append(t.notes, msg) })
}

func (t *Task) finish(state taskState, msg string) {
	t.update(func() {
		if t.state >= taskDone {
			return
		}
		if t.start.IsZero() {
			t.start = time.Now()
		}
		t.state, t.msg, t.end = state, msg, time.Now()
		if !t.dlStart.IsZero() && t.dlEnd.IsZero() {
			t.dlEnd = t.end
		}
	})
}

func (t *Task) Done(msg string)  { t.finish(taskDone, msg) }
func (t *Task) Skip(msg string)  { t.finish(taskSkipped, msg) }
func (t *Task) Fail(err error)   { t.finish(taskFailed, err.Error()) }
func (t *Task) Failf(msg string) { t.finish(taskFailed, msg) }

// clear erases the live area. Must hold p.mu.
func (p *Progress) clear() {
	if p.tty && p.drawn > 0 {
		fmt.Fprintf(p.out, "\x1b[%dA\r\x1b[J", p.drawn)
		p.drawn = 0
	}
}

// render commits finished tasks and redraws the live area. Must hold p.mu.
func (p *Progress) render() {
	// move to the top of the old live area and erase it; finished tasks and
	// the new live area are written in its place
	var buf bytes.Buffer
	if p.tty && p.drawn > 0 {
		fmt.Fprintf(&buf, "\x1b[%dA\r", p.drawn)
	}
	if p.tty {
		buf.WriteString("\x1b[J")
	}

	width := 80
	if p.tty {
		if f, ok := p.out.(*os.File); ok {
			if w, _, err := term.GetSize(int(f.Fd())); err == nil && w > 0 {
				width = w
			}
		}
	}
	namew := 0
	for _, t := range p.tasks {
		if n := utf8.RuneCountInString(t.name); n > namew {
			namew = n
		}
	}
	if namew > 28 {
		namew = 28
	}

	// finished tasks are printed once, above the live area
	for _, t := range p.tasks {
		if t.state < taskDone || t.committed {
			continue
		}
		t.committed = true
		if p.quiet && t.state != taskFailed {
			continue
		}
		buf.WriteString(p.finishedLine(t, namew))
		buf.WriteByte('\n')
		for _, n := range t.notes {
			buf.WriteString("    " + p.style(dim, n) + "\n")
		}
	}

	lines := 0
	if p.tty && !p.paused {
		now := time.Now()
		for _, t := range p.tasks {
			if t.state != taskRunning {
				continue
			}
			t.sampleRate(now)
			// live lines must not wrap, or redrawing would land on the wrong row
			buf.WriteString(p.truncate(p.runningLine(t, namew, width), width-1))
			buf.WriteByte('\n')
			lines++
		}
		if len(p.tasks) > 1 {
			buf.WriteString(p.truncate(p.summary(false), width-1) + "\n")
			lines++
		}
	}
	p.drawn = lines
	p.out.Write(buf.Bytes())
}

func (t *Task) sampleRate(now time.Time) {
	if t.dlStart.IsZero() || !t.dlEnd.IsZero() {
		return
	}
	dt := now.Sub(t.lastTime).Seconds()
	if dt < 0.25 {
		return
	}
	inst := float64(t.done-t.lastDone) / dt
	if t.rate == 0 {
		t.rate = inst
	} else {
		t.rate = 0.7*t.rate + 0.3*inst
	}
	t.lastDone, t.lastTime = t.done, now
}

func (p *Progress) runningLine(t *Task, namew, width int) string {
	head := p.style(cyan, spinner[p.frame%len(spinner)]) + " " + pad(t.name, namew) + "  " + p.style(dim, pad(t.phase, 11))
	used := 2 + namew + 2 + 11

	if t.phase != "downloading" || t.dlStart.IsZero() || (t.done == 0 && t.total <= 0) {
		return head
	}

	stats := " " + humanBytes(t.done)
	if t.total > 0 {
		stats = " " + humanBytes(t.done) + "/" + humanBytes(t.total)
	}
	if t.rate > 0 {
		stats += "  " + humanBytes(int64(t.rate)) + "/s"
		if t.total > 0 && t.done < t.total {
			eta := time.Duration(float64(t.total-t.done) / t.rate * float64(time.Second))
			stats += "  " + p.style(dim, "eta "+etaString(eta))
		}
	}

	if t.total <= 0 {
		return head + stats
	}
	barw := width - used - 2 - visibleLen(stats) - 1
	if barw > 40 {
		barw = 40
	}
	if barw < 10 {
		return head + stats
	}
	return head + " " + p.bar(float64(t.done)/float64(t.total), barw) + stats
}

func (p *Progress) bar(frac float64, width int) string {
	if frac < 0 {
		frac = 0
	} else if frac > 1 {
		frac = 1
	}
	cells := frac * float64(width)
	full := int(cells)
	var b strings.Builder
	b.WriteString(strings.Repeat("━", full))
	if full < width && cells-float64(full) >= 0.5 {
		b.WriteString("╸")
		full++
	}
	empty := strings.Repeat("━", width-full)
	if !p.color {
		empty = strings.Repeat("─", width-full)
	}
	return p.style(magenta, b.String()) + p.style(gray, empty)
}

func (p *Progress) finishedLine(t *Task, namew int) string {
	var icon, msg string
	switch t.state {
	case taskDone:
		icon, msg = p.style(green, "✓"), t.msg
		if !t.dlStart.IsZero() && t.done > 0 {
			d := t.dlEnd.Sub(t.dlStart)
			msg += p.style(dim, fmt.Sprintf("  %s in %s", humanBytes(t.done), humanDuration(d)))
		}
	case taskSkipped:
		icon, msg = p.style(dim, "•"), p.style(dim, t.msg)
	case taskFailed:
		icon, msg = p.style(red, "✗"), p.style(red, t.msg)
	}
	name := pad(t.name, namew)
	if t.state != taskSkipped {
		name = p.style(bold, name)
	}
	return icon + " " + name + "  " + msg
}

func (p *Progress) summary(final bool) string {
	var waiting, running, done, skipped, failed int
	var rate float64
	for _, t := range p.tasks {
		switch t.state {
		case taskWaiting:
			waiting++
		case taskRunning:
			running++
			if t.phase == "downloading" {
				rate += t.rate
			}
		case taskDone:
			done++
		case taskSkipped:
			skipped++
		case taskFailed:
			failed++
		}
	}
	var parts []string
	add := func(n int, label string, c string) {
		if n > 0 {
			parts = append(parts, p.style(c, fmt.Sprintf("%d %s", n, label)))
		}
	}
	add(done, p.Verbs[0], green)
	add(skipped, p.Verbs[1], "")
	add(failed, p.Verbs[2], red)
	if final {
		if len(parts) == 0 {
			parts = append(parts, "nothing to do")
		}
		return strings.Join(parts, " · ") + p.style(dim, " in "+humanDuration(time.Since(p.started)))
	}
	add(running, "running", cyan)
	add(waiting, "queued", "")
	s := fmt.Sprintf("%d/%d", done+skipped+failed, len(p.tasks))
	if len(parts) > 0 {
		s += "  " + strings.Join(parts, " · ")
	}
	if rate > 0 {
		s += "  " + humanBytes(int64(rate)) + "/s"
	}
	return p.style(dim, "  ") + s
}

const (
	bold    = "1"
	dim     = "2"
	red     = "31"
	green   = "32"
	magenta = "35"
	cyan    = "36"
	gray    = "90"
)

func (p *Progress) style(code, s string) string {
	if !p.color || code == "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func pad(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s + strings.Repeat(" ", n-utf8.RuneCountInString(s))
}

// visibleLen is the length of s on screen, ignoring ANSI escapes.
func visibleLen(s string) int {
	n, esc := 0, false
	for _, r := range s {
		switch {
		case r == '\x1b':
			esc = true
		case esc:
			esc = r != 'm'
		default:
			n++
		}
	}
	return n
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func humanDuration(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return d.Round(time.Minute).String()
}

func etaString(d time.Duration) string {
	switch {
	case d < time.Second:
		return "<1s"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return d.Round(time.Minute).String()
}

// truncate shortens s to at most n visible characters, keeping ANSI escapes.
func (p *Progress) truncate(s string, n int) string {
	if visibleLen(s) <= n {
		return s
	}
	var b strings.Builder
	count, esc := 0, false
	for _, r := range s {
		switch {
		case r == '\x1b':
			esc = true
		case esc:
			esc = r != 'm'
		default:
			if count == n-1 {
				b.WriteString("…")
				if p.color {
					b.WriteString("\x1b[0m")
				}
				return b.String()
			}
			count++
		}
		b.WriteRune(r)
	}
	return b.String()
}

// lineWriter calls fn for each complete line written to it.
type lineWriter struct {
	mu  sync.Mutex
	buf []byte
	fn  func(string)
}

func (w *lineWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, b...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.fn(string(w.buf[:i]))
		w.buf = w.buf[i+1:]
	}
	return len(b), nil
}

// scanLines calls fn for each line read from r.
func scanLines(r io.Reader, fn func(string)) {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64*1024), 1024*1024)
	for s.Scan() {
		fn(s.Text())
	}
}
