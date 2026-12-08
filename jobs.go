package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Packages are installed in parallel by running one eget child process per
// package. Children started with EGET_PROGRESS=1 do not draw anything
// themselves; they report progress to the parent as event lines on stderr,
// and the parent draws every package in a single display. Interactive
// selections are forwarded to the parent too, which asks them one at a time
// and writes the answer to the child's stdin.

const (
	progressEnv = "EGET_PROGRESS"
	eventPrefix = "\x1f@eget "
)

type event struct {
	E       string   `json:"e"`
	V       string   `json:"v,omitempty"`
	N       int64    `json:"n,omitempty"`
	Choices []string `json:"choices,omitempty"`
}

// childMode reports whether this process reports progress to a parent eget.
func childMode() bool {
	return os.Getenv(progressEnv) == "1"
}

// reporter receives the progress of a single install.
type reporter interface {
	Phase(phase string)
	Total(n int64)
	io.Writer // downloaded bytes
	Note(msg string)
	Done(msg string)
	Skip(msg string)
}

// childReporter sends progress events to the parent process.
type childReporter struct {
	mu      sync.Mutex
	w       io.Writer
	pending int64
	last    time.Time
}

func (c *childReporter) emit(ev event) {
	b, _ := json.Marshal(ev)
	fmt.Fprintf(c.w, "%s%s\n", eventPrefix, b)
}

func (c *childReporter) flush() {
	if c.pending > 0 {
		c.emit(event{E: "bytes", N: c.pending})
		c.pending = 0
	}
	c.last = time.Now()
}

func (c *childReporter) Phase(phase string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flush()
	c.emit(event{E: "phase", V: phase})
}

func (c *childReporter) Total(n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.emit(event{E: "total", N: n})
}

func (c *childReporter) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending += int64(len(b))
	if time.Since(c.last) >= 100*time.Millisecond {
		c.flush()
	}
	return len(b), nil
}

func (c *childReporter) Note(msg string) { c.send("note", msg) }
func (c *childReporter) Done(msg string) { c.send("done", msg) }
func (c *childReporter) Skip(msg string) { c.send("skip", msg) }

func (c *childReporter) send(e, msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flush()
	c.emit(event{E: e, V: msg})
}

// askChoice prints the choices and reads a selection (1-based) from r.
func askChoice(w io.Writer, r *bufio.Reader, choices []string) (int, error) {
	for i, c := range choices {
		fmt.Fprintf(w, "(%d) %s\n", i+1, c)
	}
	for {
		fmt.Fprint(w, "Enter selection number: ")
		line, err := r.ReadString('\n')
		if line == "" && err != nil {
			fmt.Fprintln(w)
			return 0, fmt.Errorf("error reading selection")
		}
		choice, err := strconv.Atoi(strings.TrimSpace(line))
		if err == nil && (choice <= 0 || choice > len(choices)) {
			err = fmt.Errorf("%d is out of bounds", choice)
		}
		if err == nil {
			return choice, nil
		}
		fmt.Fprintf(w, "Invalid selection: %v\n", err)
	}
}

// promptMu ensures only one forwarded prompt is shown at a time.
var promptMu sync.Mutex

type childResult struct {
	skipped bool
	msg     string
}

// runChild runs eget with args as a child of the display p, reporting its
// progress on t. On success the caller is responsible for finishing t.
func runChild(p *Progress, t *Task, args []string, env ...string) (childResult, error) {
	var res childResult
	t.Phase("starting")

	bin, err := os.Executable()
	if err != nil {
		bin = os.Args[0]
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = append(append(os.Environ(), progressEnv+"=1"), env...)
	cmd.Stdout = p.LogWriter()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return res, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return res, err
	}
	if err := cmd.Start(); err != nil {
		return res, err
	}

	var lines []string
	scanLines(stderr, func(line string) {
		if !strings.HasPrefix(line, eventPrefix) {
			if strings.TrimSpace(line) != "" {
				lines = append(lines, line)
			}
			return
		}
		var ev event
		if json.Unmarshal([]byte(line[len(eventPrefix):]), &ev) != nil {
			return
		}
		switch ev.E {
		case "phase":
			t.Phase(ev.V)
		case "total":
			t.Total(ev.N)
		case "bytes":
			t.update(func() { t.done += ev.N })
		case "note":
			t.Note(ev.V)
		case "done":
			res.msg = ev.V
		case "skip":
			res.skipped, res.msg = true, ev.V
		case "select":
			promptMu.Lock()
			p.Pause()
			fmt.Fprintf(os.Stderr, "%s: %s\n", t.name, ev.V)
			choice, err := askChoice(os.Stderr, stdinReader, ev.Choices)
			p.Resume()
			promptMu.Unlock()
			if err != nil {
				stdin.Close()
			} else {
				fmt.Fprintf(stdin, "%d\n", choice)
			}
		}
	})
	stdin.Close()

	if err := cmd.Wait(); err != nil {
		msg := err.Error()
		if len(lines) > 0 {
			msg = lines[len(lines)-1]
			lines = lines[:len(lines)-1]
		}
		for _, l := range lines {
			t.Note(l)
		}
		t.Failf(msg)
		return res, fmt.Errorf("%s", msg)
	}
	for _, l := range lines {
		t.Note(l)
	}
	return res, nil
}

// finish completes t with the outcome reported by a child.
func (res childResult) finish(t *Task) {
	if res.skipped {
		t.Skip(res.msg)
	} else {
		t.Done(res.msg)
	}
}

// runPool calls fn(i) for i in [0, n), running at most jobs at a time.
func runPool(jobs, n int, fn func(i int)) {
	if jobs < 1 {
		jobs = 1
	}
	sem := make(chan struct{}, jobs)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer func() { <-sem; wg.Done() }()
			fn(i)
		}(i)
	}
	wg.Wait()
}
