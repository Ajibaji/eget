package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A fake child for TestRunChild: when the test binary is run by runChild with
// EGET_FAKE_CHILD set, it behaves like an eget child reporting progress.
func TestMain(m *testing.M) {
	switch os.Getenv("EGET_FAKE_CHILD") {
	case "":
		os.Exit(m.Run())
	case "ok":
		r := &childReporter{w: os.Stderr}
		r.Phase("downloading")
		r.Total(300)
		r.Write(make([]byte, 100))
		r.flush()
		r.Write(make([]byte, 200))
		fmt.Fprintln(os.Stderr, "a warning")
		choice := userSelect("pick one", []string{"a", "b"})
		r.Done(fmt.Sprintf("picked %d", choice))
	case "skip":
		(&childReporter{w: os.Stderr}).Skip("up to date")
	case "fail":
		fmt.Fprintln(os.Stderr, "some context")
		fatal("it broke")
	}
	os.Exit(0)
}

type sink struct {
	total int64
	n     atomic.Int64
}

func (s *sink) Total(n int64)               { s.total = n }
func (s *sink) Write(b []byte) (int, error) { s.n.Add(int64(len(b))); return len(b), nil }

func randomData(t *testing.T, n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// rangeServer serves data with range support, counting requests. If dropAt
// is non-zero, the first maxSegments responses (one per segment) are cut off
// after dropAt bytes, to exercise resuming.
func rangeServer(t *testing.T, data []byte, dropAt int) (*httptest.Server, *atomic.Int32) {
	var reqs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqs.Add(1)
		if dropAt > 0 && n <= maxSegments {
			w = &truncatingWriter{ResponseWriter: w, left: dropAt}
		}
		http.ServeContent(w, r, "asset", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(srv.Close)
	return srv, &reqs
}

type truncatingWriter struct {
	http.ResponseWriter
	left int
}

func (w *truncatingWriter) Write(b []byte) (int, error) {
	if w.left <= 0 {
		panic(http.ErrAbortHandler) // drop the connection
	}
	if len(b) > w.left {
		b = b[:w.left]
	}
	w.left -= len(b)
	return w.ResponseWriter.Write(b)
}

func TestDownloadSegmented(t *testing.T) {
	data := randomData(t, 20<<20)
	srv, reqs := rangeServer(t, data, 0)

	var out bytes.Buffer
	s := &sink{}
	if err := Download(srv.URL, &out, s); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), data) {
		t.Fatal("downloaded data differs")
	}
	if s.total != int64(len(data)) || s.n.Load() != int64(len(data)) {
		t.Errorf("progress total=%d bytes=%d, want %d", s.total, s.n.Load(), len(data))
	}
	if n := reqs.Load(); n != 2 {
		t.Errorf("%d requests, want 2 segments", n)
	}
}

func TestDownloadResumesDroppedSegments(t *testing.T) {
	data := randomData(t, 32<<20)
	srv, _ := rangeServer(t, data, 1<<20)

	var out bytes.Buffer
	s := &sink{}
	if err := Download(srv.URL, &out, s); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), data) {
		t.Fatal("downloaded data differs")
	}
	if s.n.Load() != int64(len(data)) {
		t.Errorf("progress counted %d bytes, want %d", s.n.Load(), len(data))
	}
}

func TestDownloadSmallFileSingleRequest(t *testing.T) {
	data := randomData(t, 1<<20)
	srv, reqs := rangeServer(t, data, 0)

	var out bytes.Buffer
	if err := Download(srv.URL, &out, &sink{}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), data) || reqs.Load() != 1 {
		t.Fatalf("got %d bytes in %d requests", out.Len(), reqs.Load())
	}
}

func TestDownloadWithoutRangeSupport(t *testing.T) {
	data := randomData(t, 20<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		w.Write(data)
	}))
	defer srv.Close()

	var out bytes.Buffer
	s := &sink{}
	if err := Download(srv.URL, &out, s); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), data) || s.total != int64(len(data)) {
		t.Fatal("plain download failed")
	}
}

func TestDownloadHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	err := Download(srv.URL, io.Discard, &sink{})
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("expected a 404 error, got %v", err)
	}
}

func TestRunPoolLimitsConcurrency(t *testing.T) {
	var cur, peak atomic.Int32
	var ran atomic.Int32
	runPool(3, 20, func(int) {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		cur.Add(-1)
		ran.Add(1)
	})
	if ran.Load() != 20 || peak.Load() != 3 {
		t.Errorf("ran %d, peak concurrency %d", ran.Load(), peak.Load())
	}
}

// Parallel installs all record themselves without losing each other's entries.
func TestConcurrentRecordInstallation(t *testing.T) {
	dir := isolate(t)
	runPool(8, 40, func(i int) {
		f := fmt.Sprintf("%s/tool%d", dir, i)
		touch(t, f)
		if err := recordInstallation(fmt.Sprintf("o/tool%d", i), "https://example.com/x", "", Flags{}, []string{f}, nil); err != nil {
			t.Error(err)
		}
	})
	cfg, err := loadInstalledConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Installed) != 40 {
		t.Fatalf("recorded %d packages, want 40", len(cfg.Installed))
	}
}

func runFake(t *testing.T, mode, answer string) (*Task, childResult, error, string) {
	t.Helper()
	t.Setenv("EGET_FAKE_CHILD", mode)
	old := stdinReader
	stdinReader = bufio.NewReader(strings.NewReader(answer))
	defer func() { stdinReader = old }()

	var out bytes.Buffer
	p := &Progress{out: &out, Verbs: [3]string{"done", "skipped", "failed"}}
	task := p.Add("pkg")
	res, err := runChild(p, task, nil)
	return task, res, err, out.String()
}

func TestRunChild(t *testing.T) {
	task, res, err, _ := runFake(t, "ok", "2\n")
	if err != nil {
		t.Fatal(err)
	}
	if res.skipped || res.msg != "picked 2" {
		t.Errorf("result = %+v", res)
	}
	if task.total != 300 || task.done != 300 || task.phase != "downloading" {
		t.Errorf("task total=%d done=%d phase=%q", task.total, task.done, task.phase)
	}
	if len(task.notes) != 1 || task.notes[0] != "a warning" {
		t.Errorf("notes = %q", task.notes)
	}
}

func TestRunChildSkip(t *testing.T) {
	_, res, err, _ := runFake(t, "skip", "")
	if err != nil || !res.skipped || res.msg != "up to date" {
		t.Errorf("result = %+v, err = %v", res, err)
	}
}

func TestRunChildFailure(t *testing.T) {
	task, _, err, _ := runFake(t, "fail", "")
	if err == nil || err.Error() != "it broke" {
		t.Fatalf("err = %v", err)
	}
	if task.state != taskFailed || task.msg != "it broke" {
		t.Errorf("task state=%v msg=%q", task.state, task.msg)
	}
	if len(task.notes) != 1 || task.notes[0] != "some context" {
		t.Errorf("notes = %q", task.notes)
	}
}

// Without a terminal, each task is printed once when it finishes, followed by
// a summary; no escape sequences are written.
func TestProgressPlainOutput(t *testing.T) {
	var out bytes.Buffer
	p := &Progress{out: &out, Verbs: [3]string{"installed", "up to date", "failed"}}
	a, b, c := p.Add("alpha"), p.Add("beta"), p.Add("gamma")
	p.Start()
	a.Phase("downloading")
	a.Total(2048)
	a.Write(make([]byte, 2048))
	a.Note("bin/alpha → /tmp/alpha")
	a.Done("→ /tmp/alpha")
	b.Skip("up to date (v1)")
	c.Failf("not found")
	p.Stop()

	got := out.String()
	if strings.Contains(got, "\x1b") {
		t.Errorf("escape sequences in plain output: %q", got)
	}
	for _, want := range []string{
		"✓ alpha  → /tmp/alpha  2.0 KiB in",
		"    bin/alpha → /tmp/alpha",
		"• beta   up to date (v1)",
		"✗ gamma  not found",
		"1 installed · 1 up to date · 1 failed in",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	if p.Failed() != 1 {
		t.Errorf("Failed() = %d", p.Failed())
	}
}

// Quiet mode only reports failures.
func TestProgressQuiet(t *testing.T) {
	var out bytes.Buffer
	p := &Progress{out: &out, quiet: true}
	p.Add("a").Done("ok")
	p.Add("b").Failf("broken")
	p.Log("info")
	p.Stop()
	if got := out.String(); got != "✗ b  broken\n" {
		t.Errorf("output = %q", got)
	}
}

func TestProgressBarAndFormatting(t *testing.T) {
	p := &Progress{}
	for frac, want := range map[float64]string{
		0:    "──────────",
		0.42: "━━━━──────",
		0.47: "━━━━╸─────",
		0.5:  "━━━━━─────",
		1:    "━━━━━━━━━━",
		1.2:  "━━━━━━━━━━",
	} {
		if got := p.bar(frac, 10); got != want {
			t.Errorf("bar(%v) = %q, want %q", frac, got, want)
		}
	}
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1536: "1.5 KiB", 5 << 20: "5.0 MiB"} {
		if got := humanBytes(n); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", n, got, want)
		}
	}
	if got := visibleLen("\x1b[32m✓\x1b[0m ok"); got != 4 {
		t.Errorf("visibleLen = %d", got)
	}
	if got := (&Progress{color: true}).truncate("\x1b[32mabcdef\x1b[0m", 4); got != "\x1b[32mabc…\x1b[0m" {
		t.Errorf("truncate = %q", got)
	}
	for d, want := range map[time.Duration]string{300 * time.Millisecond: "<1s", 13500 * time.Millisecond: "13s", 65 * time.Second: "1m05s"} {
		if got := etaString(d); got != want {
			t.Errorf("etaString(%v) = %q, want %q", d, got, want)
		}
	}
	if got := pad("abcdef", 4); got != "abc…" {
		t.Errorf("pad = %q", got)
	}
}

// stallingWriter sends `after` bytes, then hangs until the request is cancelled.
type stallingWriter struct {
	http.ResponseWriter
	r     *http.Request
	after int
}

func (w *stallingWriter) Write(b []byte) (int, error) {
	if w.after <= 0 {
		w.ResponseWriter.(http.Flusher).Flush()
		<-w.r.Context().Done()
		return 0, w.r.Context().Err()
	}
	if len(b) > w.after {
		b = b[:w.after]
	}
	w.after -= len(b)
	return w.ResponseWriter.Write(b)
}

func withStallTimeout(t *testing.T, d time.Duration) {
	old, oldClient := stallTimeout, client
	stallTimeout, client = d, nil
	t.Cleanup(func() { stallTimeout, client = old, oldClient })
}

// A connection that stops sending data is dropped and the download resumes.
func TestDownloadResumesStalledConnection(t *testing.T) {
	withStallTimeout(t, 200*time.Millisecond)
	data := randomData(t, 20<<20)
	var reqs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reqs.Add(1) == 1 {
			w = &stallingWriter{ResponseWriter: w, r: r, after: 1 << 20}
		}
		http.ServeContent(w, r, "asset", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()

	var out bytes.Buffer
	start := time.Now()
	if err := Download(srv.URL, &out, &sink{}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), data) {
		t.Fatal("downloaded data differs")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v to recover from the stall", d)
	}
}

// Without range support a stalled download cannot be resumed and fails
// with a clear error instead of hanging.
func TestDownloadStallWithoutRanges(t *testing.T) {
	withStallTimeout(t, 200*time.Millisecond)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000000")
		sw := &stallingWriter{ResponseWriter: w, r: r, after: 1000}
		for {
			if _, err := sw.Write(make([]byte, 4096)); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	err := Download(srv.URL, io.Discard, &sink{})
	if !errors.Is(err, errStalled) {
		t.Fatalf("err = %v, want a stall error", err)
	}
}
